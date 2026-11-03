package backend

// Referential integrity for the library database. Every table that points
// at a track or playlist row id declares a foreign key with ON DELETE
// CASCADE, and every connection runs with foreign_keys=ON (see libraryDSN),
// so deleting a track removes its artists, playlist entries, album links,
// match overrides and waveform in the same statement. Without that, SQLite
// reuses the highest freed row id and a new, unrelated track would inherit
// the old track's playlist entries and overrides.

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Column definitions shared by the base schema (fresh databases) and the
// integrity migration (rebuilding tables created before foreign keys), so
// both always produce the same table.
const (
	trackArtistsCols = `
		track_id INTEGER NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		role TEXT NOT NULL`
	playlistTracksCols = `
		playlist_id INTEGER NOT NULL REFERENCES playlists(id) ON DELETE CASCADE,
		track_id INTEGER NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
		position INTEGER DEFAULT 0`
	albumRefsCols = `
		album_id TEXT NOT NULL,
		album TEXT NOT NULL,
		album_artist TEXT DEFAULT '',
		year INTEGER DEFAULT 0,
		release_date TEXT DEFAULT '',
		track_no INTEGER DEFAULT 0,
		disc_no INTEGER DEFAULT 0,
		track_id INTEGER NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
		PRIMARY KEY(album_id, track_id)`
	trackMatchOverridesCols = `
		spotify_id TEXT PRIMARY KEY,
		track_id INTEGER NOT NULL REFERENCES tracks(id) ON DELETE CASCADE`
	syncedPlaylistTracksCols = `
		playlist_id INTEGER NOT NULL REFERENCES synced_playlists(id) ON DELETE CASCADE,
		pos INTEGER NOT NULL,
		spotify_id TEXT, name TEXT, artists TEXT, album TEXT,
		duration_ms INTEGER DEFAULT 0,
		album_id TEXT DEFAULT '', artist_id TEXT DEFAULT '',
		PRIMARY KEY(playlist_id, pos)`
	waveformsCols = `
		track_id INTEGER PRIMARY KEY REFERENCES tracks(id) ON DELETE CASCADE,
		mtime INTEGER NOT NULL,
		ver INTEGER NOT NULL DEFAULT 0,
		peaks TEXT NOT NULL`
)

// integritySchemaVersion is recorded in schema_versions under "integrity".
// It is separate from PRAGMA user_version, which tracks the tag-parsing
// schema and forces rescans (roleSchemaVersion).
const integritySchemaVersion = 1

// integrityTable describes one dependent table the migration rebuilds.
type integrityTable struct {
	name    string
	cols    string // new column definitions (with foreign keys)
	copy    string // columns carried over from the old table
	keep    string // rows whose references resolve; the rest are orphans
	indexes []string
}

var integrityTables = []integrityTable{
	{"track_artists", trackArtistsCols, "track_id, name, role",
		"track_id IN (SELECT id FROM tracks)",
		[]string{
			"CREATE INDEX IF NOT EXISTS idx_ta_name ON track_artists(name)",
			"CREATE INDEX IF NOT EXISTS idx_ta_track ON track_artists(track_id)",
		}},
	{"playlist_tracks", playlistTracksCols, "playlist_id, track_id, position",
		"track_id IN (SELECT id FROM tracks) AND playlist_id IN (SELECT id FROM playlists)",
		[]string{
			"CREATE INDEX IF NOT EXISTS idx_pt_playlist ON playlist_tracks(playlist_id)",
			"CREATE INDEX IF NOT EXISTS idx_pt_track ON playlist_tracks(track_id)",
		}},
	{"album_refs", albumRefsCols,
		"album_id, album, album_artist, year, release_date, track_no, disc_no, track_id",
		"track_id IN (SELECT id FROM tracks)",
		[]string{"CREATE INDEX IF NOT EXISTS idx_ar_track ON album_refs(track_id)"}},
	{"track_match_overrides", trackMatchOverridesCols, "spotify_id, track_id",
		"track_id IN (SELECT id FROM tracks)",
		[]string{"CREATE INDEX IF NOT EXISTS idx_tmo_track ON track_match_overrides(track_id)"}},
	{"synced_playlist_tracks", syncedPlaylistTracksCols,
		"playlist_id, pos, spotify_id, name, artists, album, duration_ms, album_id, artist_id",
		"playlist_id IN (SELECT id FROM synced_playlists)", nil},
	{"waveforms", waveformsCols, "track_id, mtime, ver, peaks",
		"track_id IN (SELECT id FROM tracks)", nil},
}

// migrateIntegrity rebuilds the dependent tables with foreign keys, dropping
// rows that already point at deleted tracks or playlists. It runs once per
// database (versioned in schema_versions) and is all-or-nothing: on any
// failure the transaction rolls back and the database is left untouched.
func migrateIntegrity(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_versions (
		component TEXT PRIMARY KEY,
		version INTEGER NOT NULL
	)`); err != nil {
		return err
	}
	var have int
	err := db.QueryRow("SELECT version FROM schema_versions WHERE component = 'integrity'").Scan(&have)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if have >= integritySchemaVersion {
		return nil
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// SQLite's documented table-rebuild procedure: enforcement off while
	// tables are swapped (the pragma is a no-op inside a transaction), then
	// foreign_key_check proves the result consistent before commit.
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	migErr := rebuildIntegrityTables(ctx, conn)
	// Restore enforcement before the connection returns to the pool. A
	// failure here fails the open, which closes the whole pool.
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return fmt.Errorf("re-enabling foreign keys: %w", err)
	}
	return migErr
}

func rebuildIntegrityTables(ctx context.Context, conn *sql.Conn) (err error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tx.Rollback()
		}
	}()
	orphans := int64(0)
	for _, t := range integrityTables {
		var before int64
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+t.name).Scan(&before); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		stmts := []string{
			"DROP TABLE IF EXISTS " + t.name + "_new",
			"CREATE TABLE " + t.name + "_new (" + t.cols + ")",
		}
		for _, s := range stmts {
			if _, err = tx.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("%s: %w", t.name, err)
			}
		}
		r, cerr := tx.ExecContext(ctx, "INSERT INTO "+t.name+"_new("+t.copy+") SELECT "+t.copy+
			" FROM "+t.name+" WHERE "+t.keep)
		if cerr != nil {
			return fmt.Errorf("%s: copy: %w", t.name, cerr)
		}
		if kept, kerr := r.RowsAffected(); kerr == nil {
			orphans += before - kept
		}
		stmts = append([]string{
			"DROP TABLE " + t.name,
			"ALTER TABLE " + t.name + "_new RENAME TO " + t.name,
		}, t.indexes...)
		for _, s := range stmts {
			if _, err = tx.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("%s: %w", t.name, err)
			}
		}
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	violation := rows.Next()
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return rerr
	}
	if violation {
		return fmt.Errorf("foreign_key_check reports violations after rebuild")
	}
	if _, err = tx.ExecContext(ctx,
		"INSERT OR REPLACE INTO schema_versions(component, version) VALUES('integrity', ?)",
		integritySchemaVersion); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if orphans > 0 {
		Dbgf("library integrity migration: dropped %d orphaned rows\n", orphans)
	}
	return nil
}

// trackPathRow is one indexed track's id and stored path.
type trackPathRow struct {
	id   int64
	path string
}

type rowQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// trackRowsUnder lists indexed tracks at or beneath root. Containment is
// decided in Go by pathWithin (cleaned, volume-aware), never by SQL LIKE:
// '_' and '%' are legal in folder names and are LIKE wildcards, and a bare
// prefix would also take in sibling roots (C:\Music2 under C:\Music).
func trackRowsUnder(q rowQueryer, root string) ([]trackPathRow, error) {
	if strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("empty library root")
	}
	rootKey := pathKey(root)
	rows, err := q.Query("SELECT id, path FROM tracks")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []trackPathRow{}
	for rows.Next() {
		var r trackPathRow
		if err := rows.Scan(&r.id, &r.path); err != nil {
			return nil, err
		}
		if strings.TrimSpace(r.path) != "" && keyWithin(rootKey, pathKey(r.path)) {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}

// deleteTrackRowsTx deletes track rows inside tx; ON DELETE CASCADE removes
// every dependent row with them. Returns how many track rows were deleted.
func deleteTrackRowsTx(tx *sql.Tx, ids []int64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	stmt, err := tx.Prepare("DELETE FROM tracks WHERE id = ?")
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	n := 0
	for _, id := range ids {
		r, err := stmt.Exec(id)
		if err != nil {
			return 0, err
		}
		k, err := r.RowsAffected()
		if err != nil {
			return 0, err
		}
		n += int(k)
	}
	return n, nil
}

// deleteTrackRows deletes track rows (and, through the cascades, all their
// dependent rows) in one transaction: either every row goes or none does.
func deleteTrackRows(ids []int64) (int, error) {
	if libDB == nil {
		return 0, fmt.Errorf("library not initialized")
	}
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := libDB.Begin()
	if err != nil {
		return 0, err
	}
	n, err := deleteTrackRowsTx(tx, ids)
	if err != nil {
		tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// libraryFolderPaths returns the registered library roots as stored, with
// no track counting or pruning — the cheap form for containment checks.
func libraryFolderPaths() ([]string, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	rows, err := libDB.Query("SELECT path FROM library_folders")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
