package backend

// People, devices and pairing codes of a home server. The music files are
// shared by everyone; playlists and the personal "My library" belong to a
// person. A Kazoo that isn't a home server has exactly one: LocalPerson.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/scrypt"
)

// PersonID identifies whose playlists and saved music a call works on.
type PersonID int64

// LocalPerson owns everything in a Kazoo used on its own.
const LocalPerson PersonID = 0

const peopleSchemaVersion = 1

// migratePeople adds the per-person tables and gives every playlist an
// owner. Existing playlists stay with LocalPerson. It runs once per
// database and is all-or-nothing.
func migratePeople(db *sql.DB) error {
	var have int
	err := db.QueryRow("SELECT version FROM schema_versions WHERE component = 'people'").Scan(&have)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if have >= peopleSchemaVersion {
		return nil
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// synced_playlists is rebuilt, because one Spotify playlist may now be
	// followed by several people. Enforcement is off while it is swapped, or
	// dropping the old table would cascade to its tracks.
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	migErr := createPeopleTables(ctx, conn)
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return fmt.Errorf("re-enabling foreign keys: %w", err)
	}
	return migErr
}

func createPeopleTables(ctx context.Context, conn *sql.Conn) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, s := range []string{
		// AUTOINCREMENT: the id of a removed person is never handed out again.
		`CREATE TABLE people (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE COLLATE NOCASE,
			owner INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		)`,
		`CREATE TABLE people_devices (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			created_at INTEGER NOT NULL,
			last_seen INTEGER NOT NULL DEFAULT 0
		)`,
		// person_id 0: the code creates a new person called name.
		`CREATE TABLE people_invites (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			person_id INTEGER NOT NULL DEFAULT 0,
			name TEXT NOT NULL,
			owner INTEGER NOT NULL DEFAULT 0,
			pair_key TEXT NOT NULL,
			failures INTEGER NOT NULL DEFAULT 0,
			expires_at INTEGER NOT NULL
		)`,
		`CREATE TABLE person_tracks (
			person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
			track_id INTEGER NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
			saved_at INTEGER NOT NULL,
			PRIMARY KEY(person_id, track_id)
		) WITHOUT ROWID`,
		"CREATE INDEX idx_person_tracks_track ON person_tracks(track_id)",
		"ALTER TABLE playlists ADD COLUMN person_id INTEGER NOT NULL DEFAULT 0",
		`CREATE TABLE synced_playlists_new (
			id INTEGER PRIMARY KEY,
			person_id INTEGER NOT NULL DEFAULT 0,
			spotify_id TEXT NOT NULL,
			url TEXT NOT NULL,
			name TEXT DEFAULT '',
			owner TEXT DEFAULT '',
			cover TEXT DEFAULT '',
			total INTEGER DEFAULT 0,
			have_count INTEGER DEFAULT 0,
			last_synced INTEGER DEFAULT 0,
			synced INTEGER DEFAULT 1,
			UNIQUE(person_id, spotify_id)
		)`,
		`INSERT INTO synced_playlists_new(id, spotify_id, url, name, owner, cover, total, have_count, last_synced, synced)
			SELECT id, spotify_id, url, name, owner, cover, total, have_count, last_synced, synced FROM synced_playlists`,
		"DROP TABLE synced_playlists",
		"ALTER TABLE synced_playlists_new RENAME TO synced_playlists",
	} {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	violation := rows.Next()
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if violation {
		return errors.New("foreign_key_check reports violations after rebuild")
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT OR REPLACE INTO schema_versions(component, version) VALUES('people', ?)", peopleSchemaVersion); err != nil {
		return err
	}
	return tx.Commit()
}

// ── People and devices ──────────────────────────────────────────────────

type HomePerson struct {
	ID    PersonID `json:"id"`
	Name  string   `json:"name"`
	Owner bool     `json:"owner"`
}

type HomeDevice struct {
	ID       int64    `json:"id"`
	PersonID PersonID `json:"personId"`
	Name     string   `json:"name"`
	LastSeen int64    `json:"lastSeen"`
}

func ListHomePeople() ([]HomePerson, error) {
	if libDB == nil {
		return nil, errors.New("library not initialized")
	}
	rows, err := libDB.Query("SELECT id, name, owner FROM people ORDER BY owner DESC, name COLLATE NOCASE")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HomePerson{}
	for rows.Next() {
		var p HomePerson
		if err := rows.Scan(&p.ID, &p.Name, &p.Owner); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func ListHomeDevices() ([]HomeDevice, error) {
	if libDB == nil {
		return nil, errors.New("library not initialized")
	}
	rows, err := libDB.Query("SELECT id, person_id, name, last_seen FROM people_devices ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HomeDevice{}
	for rows.Next() {
		var d HomeDevice
		if err := rows.Scan(&d.ID, &d.PersonID, &d.Name, &d.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func hashDeviceToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// AuthenticateHomeDevice returns the device and person a token belongs to.
func AuthenticateHomeDevice(token string) (HomeDevice, HomePerson, bool) {
	var d HomeDevice
	var p HomePerson
	if libDB == nil || token == "" {
		return d, p, false
	}
	err := libDB.QueryRow(`SELECT d.id, d.person_id, d.name, d.last_seen, p.id, p.name, p.owner
		FROM people_devices d JOIN people p ON p.id = d.person_id WHERE d.token_hash = ?`, hashDeviceToken(token)).
		Scan(&d.ID, &d.PersonID, &d.Name, &d.LastSeen, &p.ID, &p.Name, &p.Owner)
	if err != nil {
		return HomeDevice{}, HomePerson{}, false
	}
	// Minute precision is plenty and saves a write per request.
	if now := time.Now().Unix(); now-d.LastSeen > 60 {
		libDB.Exec("UPDATE people_devices SET last_seen = ? WHERE id = ?", now, d.ID)
		d.LastSeen = now
	}
	return d, p, true
}

// RemoveHomeDevice signs a device out for good.
func RemoveHomeDevice(id int64) error {
	if libDB == nil {
		return errors.New("library not initialized")
	}
	r, err := libDB.Exec("DELETE FROM people_devices WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err == nil && n == 0 {
		return errors.New("device not found")
	}
	return nil
}

// RemoveHomePerson deletes a person with their devices, playlists and "My
// library". Music files are shared and stay. The owner cannot be removed.
func RemoveHomePerson(id PersonID) error {
	if libDB == nil {
		return errors.New("library not initialized")
	}
	tx, err := libDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner bool
	if err := tx.QueryRow("SELECT owner FROM people WHERE id = ?", id).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("person not found")
		}
		return err
	}
	if owner {
		return errors.New("the owner of the home library can't be removed")
	}
	for _, s := range []string{
		"DELETE FROM playlists WHERE person_id = ?",
		"DELETE FROM synced_playlists WHERE person_id = ?",
		"DELETE FROM people_invites WHERE person_id = ?",
		"DELETE FROM people WHERE id = ?", // devices and saved tracks cascade
	} {
		if _, err := tx.Exec(s, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ── Pairing ─────────────────────────────────────────────────────────────
//
// A new device proves it knows the code, and the server proves the same
// back, without either sending it. Both proofs use a key derived from the
// code AND the certificate fingerprint the device sees, so a machine in the
// middle with its own certificate can neither relay the exchange nor answer
// for the server. The slow derivation keeps the 40-bit code out of reach of
// guessing from an observed proof during the code's short life.

const (
	pairCodeAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ" // no I, L, O or U
	pairCodeLength   = 8
	pairCodeLife     = 10 * time.Minute
	pairMaxFailures  = 10
	pairNonceLength  = 64 // hex characters
	maxHomeNameRunes = 40
)

// ErrPairingRefused covers a wrong, used and expired code alike.
var ErrPairingRefused = errors.New("that code is wrong or has expired")

func cleanHomeName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return "", errors.New("a name is required")
	}
	if utf8.RuneCountInString(name) > maxHomeNameRunes {
		return "", fmt.Errorf("the name is longer than %d characters", maxHomeNameRunes)
	}
	return name, nil
}

// normalizePairCode accepts a code however it was typed: spaces, dashes,
// lower case, and the letters the alphabet leaves out for their lookalikes.
func normalizePairCode(code string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-':
			return -1
		case 'O':
			return '0'
		case 'I', 'L':
			return '1'
		}
		return r
	}, strings.ToUpper(code))
}

// PairKey derives the pairing key from a code and the hex SHA-256
// fingerprint of the server's certificate.
func PairKey(code, certFingerprint string) ([]byte, error) {
	return scrypt.Key([]byte(normalizePairCode(code)), []byte("kazoo-home-pair-1|"+certFingerprint), 1<<15, 8, 1, 32)
}

func pairProof(key []byte, side string, parts ...string) string {
	m := hmac.New(sha256.New, key)
	for _, p := range append([]string{side}, parts...) {
		fmt.Fprintf(m, "%d:%s|", len(p), p)
	}
	return hex.EncodeToString(m.Sum(nil))
}

// PairClientProof shows the server that a device knows the code.
func PairClientProof(key []byte, nonce, device string) string {
	return pairProof(key, "device", nonce, device)
}

// PairServerProof shows the device that it reached the server that issued
// the code. It covers the token, so the token can't be swapped.
func PairServerProof(key []byte, nonce, token string) string {
	return pairProof(key, "server", nonce, token)
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func newPairCode() (string, error) {
	b := make([]byte, pairCodeLength)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = pairCodeAlphabet[int(b[i])%len(pairCodeAlphabet)] // 256 is a multiple of 32
	}
	return string(b), nil
}

// CreateHomeInvite issues a pairing code. person 0 invites someone new under
// name; otherwise the code adds a device to that person. The first person of
// a home server becomes its owner. Codes read "ABCD-EFGH".
func CreateHomeInvite(person PersonID, name, certFingerprint string) (string, error) {
	if libDB == nil {
		return "", errors.New("library not initialized")
	}
	owner := false
	if person == 0 {
		var err error
		if name, err = cleanHomeName(name); err != nil {
			return "", err
		}
		var taken, people int
		if err := libDB.QueryRow("SELECT COUNT(*), COALESCE(SUM(name = ? COLLATE NOCASE), 0) FROM people", name).Scan(&people, &taken); err != nil {
			return "", err
		}
		if taken > 0 {
			return "", fmt.Errorf("%s already uses this home library", name)
		}
		owner = people == 0
	} else if err := libDB.QueryRow("SELECT name FROM people WHERE id = ?", person).Scan(&name); err != nil {
		return "", errors.New("person not found")
	}
	code, err := newPairCode()
	if err != nil {
		return "", err
	}
	key, err := PairKey(code, certFingerprint)
	if err != nil {
		return "", err
	}
	now := time.Now()
	tx, err := libDB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// A new code replaces an unused one for the same person.
	if _, err := tx.Exec("DELETE FROM people_invites WHERE expires_at <= ? OR (person_id = ? AND name = ? COLLATE NOCASE)",
		now.Unix(), person, name); err != nil {
		return "", err
	}
	if _, err := tx.Exec("INSERT INTO people_invites(person_id, name, owner, pair_key, expires_at) VALUES(?,?,?,?,?)",
		person, name, owner, hex.EncodeToString(key), now.Add(pairCodeLife).Unix()); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return code[:4] + "-" + code[4:], nil
}

type HomePairing struct {
	Token       string     `json:"token"`
	ServerProof string     `json:"serverProof"`
	Person      HomePerson `json:"person"`
}

// RedeemHomeInvite pairs a device whose proof matches a live code. The code
// is used up in the same transaction that creates the device.
func RedeemHomeInvite(device, nonce, proof string) (HomePairing, error) {
	var out HomePairing
	if libDB == nil {
		return out, errors.New("library not initialized")
	}
	clean, err := cleanHomeName(device)
	if err != nil {
		return out, err
	}
	if len(nonce) != pairNonceLength {
		return out, ErrPairingRefused
	}
	token, err := randomHex(32)
	if err != nil {
		return out, err
	}
	now := time.Now().Unix()
	tx, err := libDB.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()

	type invite struct {
		id, person int64
		name       string
		owner      bool
		key        []byte
	}
	rows, err := tx.Query("SELECT id, person_id, name, owner, pair_key FROM people_invites WHERE expires_at > ? AND failures < ?", now, pairMaxFailures)
	if err != nil {
		return out, err
	}
	var match *invite
	for rows.Next() {
		var i invite
		var key string
		if err := rows.Scan(&i.id, &i.person, &i.name, &i.owner, &key); err != nil {
			rows.Close()
			return out, err
		}
		if i.key, err = hex.DecodeString(key); err != nil {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(PairClientProof(i.key, nonce, device)), []byte(proof)) == 1 {
			match = &i
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows.Close()
	if match == nil {
		if _, err := tx.Exec("UPDATE people_invites SET failures = failures + 1"); err != nil {
			return out, err
		}
		if err := tx.Commit(); err != nil {
			return out, err
		}
		return out, ErrPairingRefused
	}
	if _, err := tx.Exec("DELETE FROM people_invites WHERE id = ?", match.id); err != nil {
		return out, err
	}
	if match.person == 0 {
		// The owner is whoever pairs first, even if two codes were issued.
		if err := tx.QueryRow("SELECT COUNT(*) = 0 FROM people").Scan(&match.owner); err != nil {
			return out, err
		}
		r, err := tx.Exec("INSERT INTO people(name, owner, created_at) VALUES(?,?,?)", match.name, match.owner, now)
		if err != nil {
			return out, err
		}
		if match.person, err = r.LastInsertId(); err != nil {
			return out, err
		}
		if match.owner {
			// A library that already existed was the owner's own.
			for _, s := range []string{
				"UPDATE playlists SET person_id = ?1 WHERE person_id = 0",
				"UPDATE synced_playlists SET person_id = ?1 WHERE person_id = 0",
				"INSERT INTO person_tracks(person_id, track_id, saved_at) SELECT ?1, id, date_added FROM tracks",
			} {
				if _, err := tx.Exec(s, match.person); err != nil {
					return out, err
				}
			}
		}
	} else if err := tx.QueryRow("SELECT owner FROM people WHERE id = ?", match.person).Scan(&match.owner); err != nil {
		return out, ErrPairingRefused
	}
	if _, err := tx.Exec("INSERT INTO people_devices(person_id, name, token_hash, created_at, last_seen) VALUES(?,?,?,?,?)",
		match.person, clean, hashDeviceToken(token), now, now); err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, err
	}
	return HomePairing{
		Token:       token,
		ServerProof: PairServerProof(match.key, nonce, token),
		Person:      HomePerson{ID: PersonID(match.person), Name: match.name, Owner: match.owner},
	}, nil
}

// ── My library ──────────────────────────────────────────────────────────

// savedTracks is a subquery of a person's saved track ids. The id is an
// integer, so writing it into the SQL is safe and keeps argument order
// simple for the many queries that share it.
func savedTracks(person PersonID) string {
	return fmt.Sprintf("(SELECT track_id FROM person_tracks WHERE person_id = %d)", int64(person))
}

// onlySaved is an extra WHERE condition on a track id column, or nothing
// when the whole library is wanted.
func onlySaved(mine PersonID, idCol string) string {
	if mine == LocalPerson {
		return ""
	}
	return " AND " + idCol + " IN " + savedTracks(mine)
}

func SavedTrackIDs(person PersonID) ([]int64, error) {
	if libDB == nil {
		return nil, errors.New("library not initialized")
	}
	rows, err := libDB.Query("SELECT track_id FROM person_tracks WHERE person_id = ?", person)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func SetTracksSaved(person PersonID, ids []int64, saved bool) error {
	if libDB == nil {
		return errors.New("library not initialized")
	}
	if person == LocalPerson {
		return errors.New("My library is part of a home library")
	}
	tx, err := libDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Selecting from tracks skips ids that have been deleted meanwhile.
	query := "INSERT OR IGNORE INTO person_tracks(person_id, track_id, saved_at) SELECT ?1, id, ?3 FROM tracks WHERE id = ?2"
	if !saved {
		query = "DELETE FROM person_tracks WHERE person_id = ?1 AND track_id = ?2 AND ?3 > 0"
	}
	now := time.Now().Unix()
	for _, id := range ids {
		if _, err := tx.Exec(query, person, id, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SaveDownloadedTrack puts a fresh download in the "My library" of everyone
// who asked for it, indexing the file first if the library hasn't yet.
func SaveDownloadedTrack(people []PersonID, path string) error {
	if len(TrackIDsForPaths([]string{path})) == 0 {
		ImportDownloadedFile("", path)
	}
	ids := TrackIDsForPaths([]string{path})
	if len(ids) == 0 {
		return fmt.Errorf("%s is not in the library", path)
	}
	for _, person := range people {
		if err := SetTracksSaved(person, ids, true); err != nil {
			return err
		}
	}
	return nil
}
