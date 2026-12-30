package backend

// Local music library (MediaMonkey-style). Scans folders into a SQLite
// catalog, modelling
// multiple artists per track WITH ROLES (primary/featuring/album_artist/
// collaboration) to match the KMP shared/Models.Track contract — so songs can
// appear on multiple artist pages ("Appears on", feat/collab). Pure-Go SQLite.

import (
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	gosort "sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"
	"kazoo/backend/internal/taglib"
	_ "modernc.org/sqlite"
)

var libDB *sql.DB

// CloseLibraryDB closes the library database connection. Exported for
// test cleanup so hermetic tests can delete t.TempDir without file locks.
// On SQLite, closing the last connection removes -wal and -shm files.
func CloseLibraryDB() {
	if libDB != nil {
		// Force a checkpoint before close to flush the WAL and release
		// all file handles, preventing Windows file-lock issues.
		libDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		libDB.Close()
		libDB = nil
	}
}

// Artist roles — mirror com.musicplayer.shared.model.ArtistRole.
const (
	RolePrimary     = "primary"
	RoleFeaturing   = "featuring"
	RoleAlbumArtist = "album_artist"
	RoleCollab      = "collaboration"
)

type TrackArtist struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type LibraryTrack struct {
	ID          int64         `json:"id"`
	Path        string        `json:"path"`
	Title       string        `json:"title"`
	Artist      string        `json:"artist"` // display: joined primaries
	Artists     []TrackArtist `json:"artists"`
	AlbumArtist string        `json:"albumArtist"`
	Album       string        `json:"album"`
	AlbumID     string        `json:"albumId"`
	Genre       string        `json:"genre"`
	Year        int           `json:"year"`
	TrackNo     int           `json:"trackNo"`
	DiscNo      int           `json:"discNo"`
	Duration    int           `json:"duration"`   // seconds
	Bitrate     int           `json:"bitrate"`    // kbit/s
	SampleRate  int           `json:"sampleRate"` // Hz
	Codec       string        `json:"codec"`
	Size        int64         `json:"size"`
	Rating      int           `json:"rating"`
	PlayCount   int           `json:"playCount"`
	DateAdded   int64         `json:"dateAdded"`
	ISRC        string        `json:"isrc"`
	// Borrowed: this row belongs to another album's folder and is shown here
	// via an album_refs link (cross-album recording dedup).
	Borrowed bool `json:"borrowed,omitempty"`
}

type ScanResult struct {
	Added   int `json:"added"`
	Updated int `json:"updated"`
	Skipped int `json:"skipped"`
	Removed int `json:"removed"`
	Total   int `json:"total"`
	// Errors describes folders and files the scan could not read (at most
	// maxScanErrors entries); ErrorCount is the full number. A scan with
	// errors indexed everything it could reach but is not a clean success.
	Errors     []string `json:"errors,omitempty"`
	ErrorCount int      `json:"errorCount,omitempty"`
}

const maxScanErrors = 20

// walkLibraryDir is filepath.WalkDir; a variable so tests can inject the
// directory-listing failures a real disk produces (permissions, an offline
// share) on any platform.
var walkLibraryDir = filepath.WalkDir

func (r *ScanResult) noteError(format string, args ...any) {
	r.ErrorCount++
	if len(r.Errors) < maxScanErrors {
		r.Errors = append(r.Errors, fmt.Sprintf(format, args...))
	}
}

func (r *ScanResult) merge(o ScanResult) {
	r.Added += o.Added
	r.Updated += o.Updated
	r.Skipped += o.Skipped
	r.Removed += o.Removed
	r.Total += o.Total
	r.ErrorCount += o.ErrorCount
	for _, e := range o.Errors {
		if len(r.Errors) >= maxScanErrors {
			break
		}
		r.Errors = append(r.Errors, e)
	}
}

type Facet struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

type LibStats struct {
	Tracks        int   `json:"tracks"`
	Albums        int   `json:"albums"`
	Artists       int   `json:"artists"`
	TotalSize     int64 `json:"totalSize"`
	TotalDuration int64 `json:"totalDuration"`
}

type LibraryQuery struct {
	Search  string            `json:"search"`
	Filters map[string]string `json:"filters"`
	Sort    string            `json:"sort"`
	Desc    bool              `json:"desc"`
	Limit   int               `json:"limit"`
	Offset  int               `json:"offset"`
	// Mine limits the result to the person's saved tracks ("My library").
	Mine bool `json:"mine"`
	// Person is set by the app, never by a caller over the network.
	Person PersonID `json:"-"`
}

var audioExts = map[string]bool{
	".flac": true, ".mp3": true, ".m4a": true, ".opus": true, ".ogg": true, ".oga": true,
	".wav": true, ".aac": true, ".wma": true, ".aiff": true, ".aif": true, ".alac": true,
	".ape": true, ".dsf": true, ".wv": true, ".mpc": true,
}

var sortable = map[string]bool{
	"title": true, "artist": true, "album_artist": true, "album": true, "genre": true,
	"year": true, "duration": true, "bitrate": true, "sample_rate": true, "rating": true,
	"play_count": true, "date_added": true, "track_no": true,
}

// Filters applied directly on the tracks table.
var trackFilterable = map[string]bool{"album": true, "genre": true, "year": true, "album_artist": true}

func InitLibraryDB() error {
	dir, err := EnsureAppDir()
	if err != nil {
		return err
	}
	return initLibraryDBAt(filepath.Join(dir, "library.db"))
}

// libraryDSN turns a database file path into the driver DSN. The _pragma
// parameter is applied by the driver to EVERY connection it opens, so
// foreign-key enforcement (and with it the ON DELETE CASCADE cleanup of
// dependent rows) can't silently lapse when the pool reconnects.
func libraryDSN(path string) (string, error) {
	if strings.ContainsRune(path, '?') {
		// The driver splits the DSN at '?'; such a path would be misparsed.
		return "", fmt.Errorf("library database path contains '?': %s", path)
	}
	// Wait briefly for another Kazoo process (kazoo home-code) instead of failing.
	return path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", nil
}

// initLibraryDBAt opens (creating if needed) the library database at path,
// applies the schema and migrations, and installs it as libDB. Tests use it
// with a temporary file so they never touch the real ~/.spindle library.
func initLibraryDBAt(path string) error {
	dsn, err := libraryDSN(path)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1) // sqlite: serialize writes
	var fk int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		db.Close()
		if err == nil {
			err = fmt.Errorf("foreign_keys=%d", fk)
		}
		return fmt.Errorf("library database: foreign key enforcement unavailable: %w", err)
	}
	schema := `
	CREATE TABLE IF NOT EXISTS tracks (
		id INTEGER PRIMARY KEY,
		path TEXT UNIQUE NOT NULL,
		title TEXT, artist TEXT, album_artist TEXT, album TEXT, album_id TEXT, genre TEXT,
		year INTEGER DEFAULT 0, track_no INTEGER DEFAULT 0, disc_no INTEGER DEFAULT 0,
		duration INTEGER DEFAULT 0, bitrate INTEGER DEFAULT 0, sample_rate INTEGER DEFAULT 0,
		codec TEXT, size INTEGER DEFAULT 0,
		rating INTEGER DEFAULT 0, play_count INTEGER DEFAULT 0,
		date_added INTEGER DEFAULT 0, last_played INTEGER DEFAULT 0, mtime INTEGER DEFAULT 0,
		isrc TEXT DEFAULT '',
		total_tracks INTEGER DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS album_refs (` + albumRefsCols + `);
	CREATE TABLE IF NOT EXISTS track_artists (` + trackArtistsCols + `);
	CREATE TABLE IF NOT EXISTS library_folders (
		path TEXT PRIMARY KEY,
		added_at INTEGER DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS playlists (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		created_at INTEGER DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS playlist_tracks (` + playlistTracksCols + `);
	CREATE TABLE IF NOT EXISTS artist_art (
		name TEXT PRIMARY KEY,
		path TEXT NOT NULL,
		bio TEXT DEFAULT '',
		banner TEXT DEFAULT '',
		updated_at INTEGER DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS synced_playlists (
		id INTEGER PRIMARY KEY,
		spotify_id TEXT UNIQUE NOT NULL,
		url TEXT NOT NULL,
		name TEXT DEFAULT '',
		owner TEXT DEFAULT '',
		cover TEXT DEFAULT '',
		total INTEGER DEFAULT 0,
		have_count INTEGER DEFAULT 0,
		last_synced INTEGER DEFAULT 0,
		synced INTEGER DEFAULT 1
	);
	CREATE TABLE IF NOT EXISTS artist_sp_playlists (
		artist TEXT NOT NULL, pos INTEGER NOT NULL,
		spid TEXT, url TEXT, name TEXT, image TEXT,
		PRIMARY KEY(artist, pos)
	);
	CREATE TABLE IF NOT EXISTS artist_sp_playlists_meta (
		artist TEXT PRIMARY KEY,
		checked_at INTEGER DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS track_match_overrides (` + trackMatchOverridesCols + `);
	CREATE TABLE IF NOT EXISTS synced_playlist_tracks (` + syncedPlaylistTracksCols + `);
	CREATE TABLE IF NOT EXISTS waveforms (` + waveformsCols + `);
	CREATE INDEX IF NOT EXISTS idx_pt_playlist ON playlist_tracks(playlist_id);
	CREATE INDEX IF NOT EXISTS idx_albumartist ON tracks(album_artist);
	CREATE INDEX IF NOT EXISTS idx_album ON tracks(album);
	CREATE INDEX IF NOT EXISTS idx_genre ON tracks(genre);
	CREATE INDEX IF NOT EXISTS idx_year ON tracks(year);
	CREATE INDEX IF NOT EXISTS idx_ta_name ON track_artists(name);
	CREATE INDEX IF NOT EXISTS idx_ta_track ON track_artists(track_id);
	CREATE INDEX IF NOT EXISTS idx_ar_track ON album_refs(track_id);`
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return err
	}
	// Migrations: CREATE TABLE IF NOT EXISTS won't add columns to a pre-existing
	// table, so ALTER in any newer columns (error ignored if already present).
	for _, m := range []string{
		"ALTER TABLE tracks ADD COLUMN album_id TEXT",
		"ALTER TABLE tracks ADD COLUMN release_type TEXT DEFAULT ''",
		"ALTER TABLE artist_art ADD COLUMN bio TEXT DEFAULT ''",
		"ALTER TABLE artist_art ADD COLUMN banner TEXT DEFAULT ''",
		"ALTER TABLE artist_art ADD COLUMN locked TEXT DEFAULT ''",
		"ALTER TABLE artist_art ADD COLUMN spotify_id TEXT DEFAULT ''",
		"ALTER TABLE artist_art ADD COLUMN checked_at INTEGER DEFAULT 0",
		"ALTER TABLE synced_playlist_tracks ADD COLUMN album_id TEXT DEFAULT ''",
		"ALTER TABLE synced_playlist_tracks ADD COLUMN artist_id TEXT DEFAULT ''",
		"ALTER TABLE tracks ADD COLUMN isrc TEXT DEFAULT ''",
		// Index depends on the migrated column, so it must come after.
		"CREATE INDEX IF NOT EXISTS idx_isrc ON tracks(isrc)",
		"ALTER TABLE tracks ADD COLUMN total_tracks INTEGER DEFAULT 0",
		"ALTER TABLE synced_playlists ADD COLUMN synced INTEGER DEFAULT 1",
		"ALTER TABLE album_refs ADD COLUMN release_date TEXT DEFAULT ''",
		"ALTER TABLE waveforms ADD COLUMN ver INTEGER NOT NULL DEFAULT 0",
	} {
		db.Exec(m)
	}
	// Rebuild pre-v1.3 dependent tables with foreign keys. Fails closed: a
	// library whose references can't be made consistent isn't opened.
	if err := migrateIntegrity(db); err != nil {
		db.Close()
		return fmt.Errorf("library database integrity migration: %w", err)
	}
	if err := migratePeople(db); err != nil {
		db.Close()
		return fmt.Errorf("library database people migration: %w", err)
	}
	if err := migrateReleaseTypes(db); err != nil {
		db.Close()
		return fmt.Errorf("library database release type migration: %w", err)
	}
	backfillFolders(db)
	libDB = db
	rekeyAlbumRefs()
	// Windows filesystems are case-insensitive but UNIQUE(path) wasn't:
	// tag-cased vs disk-cased spellings of one file could become two rows.
	// Merge any such phantoms, then enforce uniqueness case-insensitively.
	dedupeCaseVariantPaths()
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_path_nocase ON tracks(path COLLATE NOCASE)")
	return nil
}

// dedupeCaseVariantPaths merges track rows whose paths differ only by case
// (the same physical file on Windows). The kept row absorbs the best rating
// / play stats and any playlist memberships.
func dedupeCaseVariantPaths() {
	rows, err := libDB.Query("SELECT id, path FROM tracks ORDER BY id")
	if err != nil {
		return
	}
	keep := map[string]int64{}
	drop := map[int64]int64{} // dup id -> kept id
	for rows.Next() {
		var id int64
		var p string
		if rows.Scan(&id, &p) != nil {
			continue
		}
		key := strings.ToLower(p)
		if first, ok := keep[key]; ok {
			drop[id] = first
		} else {
			keep[key] = id
		}
	}
	rows.Close()
	for dup, kept := range drop {
		libDB.Exec(`UPDATE tracks SET
			rating = MAX(rating, (SELECT rating FROM tracks WHERE id=?)),
			play_count = MAX(play_count, (SELECT play_count FROM tracks WHERE id=?))
			WHERE id=?`, dup, dup, kept)
		libDB.Exec("UPDATE OR IGNORE playlist_tracks SET track_id=? WHERE track_id=?", kept, dup)
		libDB.Exec("DELETE FROM playlist_tracks WHERE track_id=?", dup)
		libDB.Exec("UPDATE OR REPLACE album_refs SET track_id=? WHERE track_id=?", kept, dup)
		libDB.Exec("UPDATE track_match_overrides SET track_id=? WHERE track_id=?", kept, dup)
		libDB.Exec("DELETE FROM track_artists WHERE track_id=?", dup)
		libDB.Exec("DELETE FROM tracks WHERE id=?", dup)
	}
	if len(drop) > 0 {
		Dbgf("merged %d case-variant duplicate track rows\n", len(drop))
	}
}

// backfillFolders seeds library_folders for libraries scanned before folder
// tracking existed, by deriving the common root directory of all track paths.
func backfillFolders(db *sql.DB) {
	var fc int
	db.QueryRow("SELECT COUNT(*) FROM library_folders").Scan(&fc)
	if fc > 0 {
		return
	}
	rows, err := db.Query("SELECT path FROM tracks")
	if err != nil {
		return
	}
	root := ""
	first := true
	for rows.Next() {
		var p string
		if rows.Scan(&p) != nil {
			continue
		}
		dir := filepath.Dir(p)
		if first {
			root = dir
			first = false
		} else {
			root = commonDir(root, dir)
		}
	}
	rows.Close()
	if !first && root != "" {
		db.Exec("INSERT OR IGNORE INTO library_folders(path, added_at) VALUES(?, ?)", root, time.Now().Unix())
	}
}

func commonDir(a, b string) string {
	sep := string(os.PathSeparator)
	as, bs := strings.Split(a, sep), strings.Split(b, sep)
	n := len(as)
	if len(bs) < n {
		n = len(bs)
	}
	var out []string
	for i := 0; i < n; i++ {
		if as[i] == bs[i] {
			out = append(out, as[i])
		} else {
			break
		}
	}
	common := strings.Join(out, sep)
	// Two folders on different top-level directories of one drive share
	// only "C:", which on Windows means "the current directory on C:" — the
	// common root is the drive root, C:\.
	if v := filepath.VolumeName(common); v != "" && v == common && len(v) == 2 && v[1] == ':' {
		common += sep
	}
	return common
}

func tagFirst(m map[string][]string, key string) string {
	if v, ok := m[key]; ok && len(v) > 0 {
		return strings.TrimSpace(v[0])
	}
	return ""
}

// tagAll joins every value of a multi-value tag with "; ". Vorbis comments
// repeat the field once per value (GENRE=Rock, GENRE=Punk, …), so reading
// only the first silently discarded the rest — an album tagged with the same
// five genres indexed as whichever one happened to be listed first, making a
// uniformly tagged album look inconsistent.
func tagAll(m map[string][]string, key string) string {
	values, ok := m[key]
	if !ok {
		return ""
	}
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || seen[strings.ToLower(v)] {
			continue
		}
		seen[strings.ToLower(v)] = true
		out = append(out, v)
	}
	return strings.Join(out, "; ")
}

func parseIntPrefix(s string) int {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "/-"); i > 0 {
		s = s[:i]
	}
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func parseYear(date string) int {
	date = strings.TrimSpace(date)
	if len(date) >= 4 {
		if y, err := strconv.Atoi(date[:4]); err == nil {
			return y
		}
	}
	return 0
}

func normKey(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// Featured-artist detection. We catch an explicit "feat."/"ft."/"featuring"
// credit either bracketed "(feat. X)" anywhere, or trailing "… feat. X". We do
// NOT match "with" — too many band/track names contain it ("Sleeping With Sirens").
var featBracketRe = regexp.MustCompile(`(?i)[\(\[]\s*(?:feat\.?|ft\.?|featuring)\s+([^\)\]]+?)\s*[\)\]]`)
var featTrailRe = regexp.MustCompile(`(?i)(?:^|\s)(?:feat\.?|ft\.?|featuring)\s+([^\(\)\[\]]+)`)

// multiArtistSep only splits the PRIMARY artist string on the standard multi-value
// separator ";" — never on &, /, +, x, vs or commas, which break real names like
// "AC/DC", "Earth, Wind & Fire", "Florence + The Machine".
var multiArtistSep = regexp.MustCompile(`\s*[;；]\s*`)

// featuredSep splits a FEATURED-artist list aggressively — inside a "feat. …"
// clause the separators unambiguously delimit guests: "feat. A, B & C".
var featuredSep = regexp.MustCompile(`(?i)\s*(?:,|;|/|&|\+|\sand\s|\sx\s)\s*`)

// extractFeatured pulls featured-artist names out of a title or artist string.
func extractFeatured(s string) []string {
	if m := featBracketRe.FindStringSubmatch(s); m != nil {
		return splitFeatured(m[1])
	}
	if m := featTrailRe.FindStringSubmatch(s); m != nil {
		return splitFeatured(m[1])
	}
	return nil
}

func splitFeatured(s string) []string {
	out := []string{}
	for _, p := range featuredSep.Split(strings.TrimSpace(s), -1) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// stripFeatured removes a "feat. …" clause from an artist string.
func stripFeatured(s string) string {
	s = featBracketRe.ReplaceAllString(s, "")
	s = featTrailRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// splitArtists splits a raw artist string into individual names, conservatively
// (avoids breaking names like "Tyler, The Creator" or "AC/DC").
func splitArtists(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := multiArtistSep.Split(raw, -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseArtists derives roled artists from tags + title (feat. extraction),
// mirroring TagData.toArtistsList() in the KMP shared module.
func parseArtists(tags map[string][]string, title, albumArtist string) (display string, artists []TrackArtist) {
	seen := map[string]bool{}
	add := func(name, role string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		key := normKey(name) + "|" + role
		if seen[key] {
			return
		}
		seen[key] = true
		artists = append(artists, TrackArtist{Name: name, Role: role})
	}

	// Featured artists come from the title ("Song (feat. X)") AND from any "feat."
	// embedded in the artist field — so guests are credited even when the artist
	// tag never lists them.
	feat := extractFeatured(title)

	var primaries []string
	rawArtists := tags[taglib.Artist]
	if len(rawArtists) == 0 {
		rawArtists = tags["ARTISTS"]
	}
	var all []string
	for _, raw := range rawArtists {
		if f := extractFeatured(raw); len(f) > 0 {
			feat = append(feat, f...)
			raw = stripFeatured(raw)
		}
		all = append(all, splitArtists(raw)...)
	}
	featSet := map[string]bool{}
	for _, f := range feat {
		featSet[normKey(f)] = true
	}

	// Only the FIRST artist in the tag is the primary credit. Later artists
	// named in the title's feat clause are guests; the rest are collaborators
	// — co-owners of the song, not features. "State Champs; Simple Plan" with
	// title "… (feat. We The Kings)" keeps Simple Plan a collaborator and
	// We The Kings a feature; both classify as Appears On for the album shelf.
	var collabs []string
	if len(all) > 0 {
		primaries = all[:1]
		for _, extra := range all[1:] {
			if !featSet[normKey(extra)] {
				collabs = append(collabs, extra)
			}
		}
	}

	// A "(feat. X)" credit in the title outranks the artist tag: X is a guest
	// even when listed first, else their page claims the album as own.
	kept := primaries[:0]
	for _, p := range primaries {
		if !featSet[normKey(p)] {
			kept = append(kept, p)
		}
	}
	primaries = kept

	primarySet := map[string]bool{}
	for _, p := range primaries {
		primarySet[normKey(p)] = true
		add(p, RolePrimary)
	}
	for _, c := range collabs {
		if !primarySet[normKey(c)] {
			add(c, RoleCollab)
		}
	}
	// Every artist named in the album-artist tag owns the release — a joint
	// single or split EP tagged "State Champs; Simple Plan" shows under BOTH
	// bands' own releases instead of Appears On.
	for _, aa := range splitArtists(albumArtist) {
		if !primarySet[normKey(aa)] {
			add(aa, RoleAlbumArtist)
		}
	}
	for _, f := range feat {
		// don't double-credit a guest who is already a primary artist
		if !primarySet[normKey(f)] {
			add(f, RoleFeaturing)
		}
	}

	display = strings.Join(append(append([]string{}, primaries...), collabs...), ", ")
	if display == "" {
		display = albumArtist
	}
	return display, artists
}

// Release type is stored in different tags by different apps, so we read them
// ALL. When metadata editing lands, the editor writes the chosen type back to
// every key in releaseTypeWriteKeys so the file is compatible across players.
//
//   - "open" keys are dedicated release-type fields → accept any value.
//   - "guarded" keys (CONTENTGROUP=TIT1, GROUPING=GRP1, scene "RELEASE TYPE")
//     are shared with work-grouping / playlist / scene text, so we only accept
//     recognized type words to avoid junk sections.
var releaseTypeKeysOpen = []string{"RELEASETYPE", "MUSICBRAINZ_ALBUMTYPE", "MUSICBRAINZ_RELEASETYPE", "ALBUMTYPE"}
var releaseTypeKeysGuarded = []string{"CONTENTGROUP", "GROUPING", "RELEASE TYPE"}
var releaseTypeWriteKeys = []string{"RELEASETYPE", "MUSICBRAINZ_ALBUMTYPE", "CONTENTGROUP", "GROUPING"} // for the future editor
var releaseTokenSep = regexp.MustCompile(`\s*[;,/]\s*`)

var knownReleaseTypes = map[string]bool{
	"album": true, "single": true, "ep": true, "demo": true, "live": true,
	"compilation": true, "soundtrack": true, "remix": true, "mixtape": true,
	"mixtape/street": true, "street": true, "dj-mix": true, "djmix": true,
	"broadcast": true, "spokenword": true, "interview": true, "audiobook": true,
	"audio drama": true, "audiodrama": true, "field recording": true, "other": true,
}

// fixExploded rejoins a value that taglib returned char-by-char (["a","l","b"]).
func fixExploded(vals []string) []string {
	if len(vals) > 1 {
		allSingle := true
		for _, v := range vals {
			if len([]rune(v)) != 1 {
				allSingle = false
				break
			}
		}
		if allSingle {
			return []string{strings.Join(vals, "")}
		}
	}
	return vals
}

// releaseTokens gathers the set of release-type tokens for a track (lowercased),
// reading every known tag field so the type is found wherever a tagger put it.
func releaseTokens(tags map[string][]string) []string {
	seen := map[string]bool{}
	var toks []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" || s == "normal release" || seen[s] {
			return
		}
		seen[s] = true
		toks = append(toks, s)
	}
	addParts := func(vals []string, guarded bool) {
		for _, v := range fixExploded(vals) {
			for _, part := range releaseTokenSep.Split(v, -1) {
				if guarded && !knownReleaseTypes[strings.ToLower(strings.TrimSpace(part))] {
					continue
				}
				add(part)
			}
		}
	}
	for _, key := range releaseTypeKeysOpen {
		if vals, ok := tags[key]; ok {
			addParts(vals, false)
		}
	}
	for _, key := range releaseTypeKeysGuarded {
		if vals, ok := tags[key]; ok {
			addParts(vals, true)
		}
	}
	if v, ok := tags["COMPILATION"]; ok && len(v) > 0 {
		s := strings.TrimSpace(v[0])
		if s == "1" || strings.EqualFold(s, "true") || strings.EqualFold(s, "yes") {
			add("compilation")
		}
	}
	return toks
}

func titleCaseWords(s string) string {
	parts := strings.Fields(s)
	for i, p := range parts {
		r := []rune(p)
		if len(r) > 0 {
			parts[i] = strings.ToUpper(string(r[0])) + string(r[1:])
		}
	}
	return strings.Join(parts, " ")
}

// releaseBucket maps a track's release-type tags to a section label. Secondary
// types (live/compilation/demo/…) take priority over the primary. Without any
// type it is "".
func releaseBucket(tags map[string][]string) string {
	toks := releaseTokens(tags)
	has := func(opts ...string) bool {
		for _, t := range toks {
			for _, o := range opts {
				if t == o {
					return true
				}
			}
		}
		return false
	}
	switch {
	case has("demo"):
		return "Demos"
	case has("live"):
		return "Live"
	case has("soundtrack"):
		return "Soundtracks"
	case has("compilation"):
		return "Compilations"
	case has("remix"):
		return "Remixes"
	case has("dj-mix", "djmix"):
		return "DJ-Mixes"
	case has("mixtape", "mixtape/street", "street"):
		return "Mixtapes"
	case has("spokenword", "interview", "audiobook", "audio drama", "audiodrama"):
		return "Spoken Word"
	case has("broadcast"):
		return "Broadcasts"
	case has("field recording"):
		return "Field Recordings"
	case has("ep"):
		return "EPs"
	case has("single"):
		return "Singles"
	case has("other"):
		return "Other"
	case has("album"):
		return "Albums"
	case len(toks) > 0:
		return titleCaseWords(toks[0]) // unknown type → its own section
	default:
		return ""
	}
}

// albumKey identifies an album by (album artist, album), folded via
// normalizeMatch so Unicode punctuation variants (blink‐182 vs blink-182,
// curly vs straight apostrophes) land on one album entry no matter which
// source tagged the files.
func albumKey(albumArtist, album string) string {
	if strings.TrimSpace(album) == "" {
		return ""
	}
	a := albumArtist
	if strings.TrimSpace(a) == "" {
		a = "various"
	}
	return normalizeMatch(a) + "\x00" + normalizeMatch(album)
}

// ScanLibraryFolder walks root, reads tags+properties for each audio file, and
// upserts into the library. Unchanged files (same mtime) are skipped.
//
// The root must exist, be a folder and be listable, or the scan fails with
// an error and nothing is recorded: a folder is registered only once a valid
// scan state exists. Subfolders or files that can't be read don't abort the
// scan; they are reported in ScanResult.Errors, and indexed tracks beneath
// an unreadable subfolder are kept rather than pruned.
func ScanLibraryFolder(root string, force bool, onProgress func(done, total int, current string)) (ScanResult, error) {
	var res ScanResult
	if libDB == nil {
		return res, fmt.Errorf("library not initialized")
	}
	if strings.TrimSpace(root) == "" {
		return res, fmt.Errorf("no library folder given")
	}
	root = filepath.Clean(root)
	st, err := os.Stat(root)
	if err != nil {
		return res, fmt.Errorf("library folder unavailable: %w", err)
	}
	if !st.IsDir() {
		return res, fmt.Errorf("library folder is not a folder: %s", root)
	}
	var files []string
	var unreadable []string // subfolders whose contents are unknown
	walkErr := walkLibraryDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err // the root itself can't be listed: no valid scan
			}
			res.noteError("%s: %v", p, err)
			if d == nil || d.IsDir() {
				unreadable = append(unreadable, p)
				if d != nil {
					return fs.SkipDir
				}
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if audioExts[strings.ToLower(filepath.Ext(p))] {
			files = append(files, p)
		}
		return nil
	})
	if walkErr != nil {
		return ScanResult{}, fmt.Errorf("cannot read library folder %s: %w", root, walkErr)
	}
	res.Total = len(files)
	if _, err := libDB.Exec("INSERT OR IGNORE INTO library_folders(path, added_at) VALUES(?, ?)", root, time.Now().Unix()); err != nil {
		return res, fmt.Errorf("registering library folder: %w", err)
	}

	stmt, err := libDB.Prepare(trackUpsertSQL)
	if err != nil {
		return res, err
	}
	defer stmt.Close()

	now := time.Now().Unix()
	for i, p := range files {
		outcome, ferr := indexTrackFile(stmt, p, now, force)
		if ferr != nil {
			res.noteError("%s: %v", p, ferr)
		}
		switch outcome {
		case fileSkipped:
			res.Skipped++
			if onProgress != nil && i%50 == 0 {
				onProgress(i+1, res.Total, p)
			}
			continue
		case fileAdded:
			res.Added++
		case fileUpdated:
			res.Updated++
		}
		if onProgress != nil && i%25 == 0 {
			onProgress(i+1, res.Total, p)
		}
	}
	if onProgress != nil {
		onProgress(res.Total, res.Total, "")
	}

	// Prune rows whose files vanished from this root (moved or renamed
	// outside the app) — stale rows double up tracks and break album art,
	// which reads from the album's first path. Skipped entirely when the
	// root itself is gone (e.g. a disconnected drive) so a missing mount
	// never wipes its library entries.
	if st, err := os.Stat(root); err == nil && st.IsDir() {
		present := make(map[string]bool, len(files))
		for _, p := range files {
			present[norm.NFC.String(p)] = true
		}
		cands, err := trackRowsUnder(libDB, root)
		if err != nil {
			return res, err
		}
		var gone []int64
	cand:
		for _, c := range cands {
			if present[c.path] {
				continue
			}
			for _, u := range unreadable {
				if pathWithin(u, c.path) {
					continue cand // its folder couldn't be listed: unknown, keep
				}
			}
			// Double-check on disk: deleting a live row is far worse than
			// keeping a stale one.
			if _, err := os.Stat(c.path); os.IsNotExist(err) {
				gone = append(gone, c.id)
			}
		}
		n, err := deleteTrackRows(gone)
		if err != nil {
			return res, err
		}
		res.Removed = n
	}
	return res, nil
}

const (
	fileError = iota
	fileSkipped
	fileAdded
	fileUpdated
)

// parseTrackTotal reads the release's official track count from tags:
// TRACKTOTAL (Vorbis/FLAC) or the "n/N" TRACKNUMBER form (ID3/MP4).
func parseTrackTotal(tags map[string][]string) int {
	if n := parseIntPrefix(tagFirst(tags, "TRACKTOTAL")); n > 0 {
		return n
	}
	if tn := tagFirst(tags, taglib.TrackNumber); strings.Contains(tn, "/") {
		return parseIntPrefix(strings.SplitN(tn, "/", 2)[1])
	}
	return 0
}

// upsertTrackFile scans one audio file into the tracks table.
func upsertTrackFile(stmt *sql.Stmt, p string, now int64, force bool) int {
	outcome, _ := indexTrackFile(stmt, p, now, force)
	return outcome
}

// indexTrackFile is upsertTrackFile reporting why a file couldn't be
// indexed. A file that vanished since it was listed is fileError with a nil
// error (nothing to report: it is simply gone).
func indexTrackFile(stmt *sql.Stmt, p string, now int64, force bool) (int, error) {
	np := norm.NFC.String(p)
	st, err := os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return fileError, nil
		}
		return fileError, err
	}
	mtime := st.ModTime().Unix()
	var existing int64 = -1
	var artistCount int
	libDB.QueryRow(
		"SELECT mtime, (SELECT COUNT(*) FROM track_artists WHERE track_id=tracks.id) FROM tracks WHERE path=?",
		np).Scan(&existing, &artistCount)
	if !force && existing == mtime && artistCount > 0 {
		return fileSkipped, nil
	}
	// If the track has no embedded art but a folder cover exists, embed it so
	// the art travels with the file. (Only writes when art is missing.)
	if embedded, _ := EmbedFolderCover(p); embedded {
		if st2, e2 := os.Stat(p); e2 == nil {
			mtime = st2.ModTime().Unix()
		}
	}
	tags, _ := taglib.ReadTags(np)
	props, _ := taglib.ReadProperties(np)
	title := tagFirst(tags, taglib.Title)
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
	}
	albumArtist := stripFeatured(tagFirst(tags, taglib.AlbumArtist))
	display, artists := parseArtists(tags, title, albumArtist)
	if albumArtist == "" && len(artists) > 0 {
		albumArtist = artists[0].Name
	}
	album := tagFirst(tags, taglib.Album)
	codec := strings.TrimPrefix(strings.ToLower(filepath.Ext(p)), ".")
	if _, err := stmt.Exec(np, title, display, albumArtist, album, albumKey(albumArtist, album),
		tagAll(tags, taglib.Genre), parseYear(tagFirst(tags, taglib.Date)),
		parseIntPrefix(tagFirst(tags, taglib.TrackNumber)),
		parseIntPrefix(tagFirst(tags, taglib.DiscNumber)),
		int(props.Length.Seconds()), int(props.Bitrate), int(props.SampleRate),
		codec, st.Size(), releaseBucket(tags),
		strings.ToUpper(strings.TrimSpace(tagFirst(tags, taglib.ISRC))),
		parseTrackTotal(tags), now, mtime); err != nil {
		return fileError, fmt.Errorf("saving to library: %w", err)
	}
	var tid int64
	if libDB.QueryRow("SELECT id FROM tracks WHERE path=?", np).Scan(&tid) == nil {
		if _, err := libDB.Exec("DELETE FROM track_artists WHERE track_id=?", tid); err != nil {
			return fileError, fmt.Errorf("saving artists: %w", err)
		}
		for _, a := range artists {
			if _, err := libDB.Exec("INSERT INTO track_artists(track_id,name,role) VALUES(?,?,?)", tid, a.Name, a.Role); err != nil {
				return fileError, fmt.Errorf("saving artists: %w", err)
			}
		}
	}
	if existing == -1 {
		return fileAdded, nil
	}
	return fileUpdated, nil
}

// ImportDownloadedFile makes a fresh download appear in the library right away:
// it registers the download root as a library folder (so rescans cover it) and
// upserts just the one file — no full folder walk.
func ImportDownloadedFile(root, path string) {
	if libDB == nil || strings.TrimSpace(path) == "" {
		return
	}
	if !audioExts[strings.ToLower(filepath.Ext(path))] {
		return
	}
	if strings.TrimSpace(root) != "" && root != "." {
		// Nesting-aware: never registers a root already covered by a folder.
		if added, err := EnsureLibraryFolder(root); err == nil && added {
			// Brand-new download root — extend the realtime watcher to it.
			go RefreshLibraryWatcher()
		}
	}
	stmt, err := libDB.Prepare(trackUpsertSQL)
	if err != nil {
		return
	}
	defer stmt.Close()
	upsertTrackFile(stmt, path, time.Now().Unix(), true)
}

const trackUpsertSQL = `INSERT INTO tracks
	(path,title,artist,album_artist,album,album_id,genre,year,track_no,disc_no,duration,bitrate,sample_rate,codec,size,release_type,isrc,total_tracks,date_added,mtime)
	VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(path COLLATE NOCASE) DO UPDATE SET
	  path=excluded.path,
	  title=excluded.title, artist=excluded.artist, album_artist=excluded.album_artist,
	  album=excluded.album, album_id=excluded.album_id, genre=excluded.genre, year=excluded.year,
	  track_no=excluded.track_no, disc_no=excluded.disc_no, duration=excluded.duration,
	  bitrate=excluded.bitrate, sample_rate=excluded.sample_rate, codec=excluded.codec,
	  size=excluded.size, release_type=excluded.release_type, isrc=excluded.isrc,
	  total_tracks=excluded.total_tracks, mtime=excluded.mtime`

const trackCols = `id,path,title,artist,album_artist,album,album_id,genre,year,track_no,disc_no,
	duration,bitrate,sample_rate,codec,size,rating,play_count,date_added,isrc`

func scanTrack(rows *sql.Rows) (LibraryTrack, error) {
	var t LibraryTrack
	err := rows.Scan(&t.ID, &t.Path, &t.Title, &t.Artist, &t.AlbumArtist, &t.Album, &t.AlbumID,
		&t.Genre, &t.Year, &t.TrackNo, &t.DiscNo, &t.Duration, &t.Bitrate, &t.SampleRate,
		&t.Codec, &t.Size, &t.Rating, &t.PlayCount, &t.DateAdded, &t.ISRC)
	t.Artists = []TrackArtist{}
	return t, err
}

func QueryLibrary(q LibraryQuery) ([]LibraryTrack, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	var where []string
	var args []any
	if s := strings.TrimSpace(q.Search); s != "" {
		where = append(where, "(title LIKE ? OR artist LIKE ? OR album LIKE ? OR album_artist LIKE ?)")
		like := "%" + s + "%"
		args = append(args, like, like, like, like)
	}
	for f, v := range q.Filters {
		if v == "" {
			continue
		}
		if f == "artist" {
			// "appears on": any role in track_artists; folded-duplicate
			// spellings (Unicode hyphens) all count.
			variants := artistNameVariants(v)
			where = append(where, "id IN (SELECT track_id FROM track_artists WHERE name IN ("+inPlaceholders(len(variants))+"))")
			args = append(args, artistArgs(variants)...)
		} else if f == "genre" {
			// A genre filter must match one entry of a multi-genre list, not
			// the whole tag, or "Rock; Punk" disappears from "Rock".
			where = append(where, genreMatchExpr)
			args = append(args, v)
		} else if trackFilterable[f] {
			where = append(where, f+"=?")
			args = append(args, v)
		}
	}
	if q.Mine && q.Person != LocalPerson {
		where = append(where, "id IN "+savedTracks(q.Person))
	}
	sqlStr := "SELECT " + trackCols + " FROM tracks"
	if len(where) > 0 {
		sqlStr += " WHERE " + strings.Join(where, " AND ")
	}
	sortCol := "album_artist"
	if sortable[q.Sort] {
		sortCol = q.Sort
	}
	dir := "ASC"
	if q.Desc {
		dir = "DESC"
	}
	textSort := map[string]bool{"title": true, "artist": true, "album_artist": true, "album": true, "genre": true, "codec": true}
	orderCol := sortCol
	if textSort[sortCol] {
		orderCol = noArticle(sortCol)
	}
	sqlStr += fmt.Sprintf(" ORDER BY %s %s, %s ASC, disc_no ASC, track_no ASC", orderCol, dir, noArticle("album"))
	limit := q.Limit
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	sqlStr += " LIMIT ? OFFSET ?"
	args = append(args, limit, q.Offset)

	rows, err := libDB.Query(sqlStr, args...)
	if err != nil {
		return nil, err
	}
	out := []LibraryTrack{}
	byID := map[int64]int{}
	for rows.Next() {
		t, err := scanTrack(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		byID[t.ID] = len(out)
		out = append(out, t)
	}
	rows.Close()
	if len(out) > 0 {
		loadArtistsInto(out, byID)
	}
	return out, nil
}

// loadArtistsInto fills each track's Artists via one query over track_artists.
func loadArtistsInto(tracks []LibraryTrack, byID map[int64]int) {
	ids := make([]string, 0, len(tracks))
	args := make([]any, 0, len(tracks))
	for _, t := range tracks {
		ids = append(ids, "?")
		args = append(args, t.ID)
	}
	rows, err := libDB.Query(
		"SELECT track_id,name,role FROM track_artists WHERE track_id IN ("+strings.Join(ids, ",")+")", args...)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var tid int64
		var ta TrackArtist
		if rows.Scan(&tid, &ta.Name, &ta.Role) == nil {
			if idx, ok := byID[tid]; ok {
				tracks[idx].Artists = append(tracks[idx].Artists, ta)
			}
		}
	}
}

// The lists below take the person whose "My library" to show; LocalPerson
// lists the whole library.
func LibraryFacets(field string, mine PersonID) ([]Facet, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	if field == "genre" {
		return genreFacets(mine)
	}
	var query string
	switch field {
	case "artist":
		query = "SELECT name, COUNT(DISTINCT track_id) FROM track_artists WHERE name != ''" + onlySaved(mine, "track_id") + " GROUP BY name ORDER BY 2 DESC, 1 ASC LIMIT 2000"
	case "album", "year", "album_artist":
		query = fmt.Sprintf("SELECT %s, COUNT(*) FROM tracks WHERE %s IS NOT NULL AND %s != ''%s GROUP BY %s ORDER BY 2 DESC, 1 ASC LIMIT 2000",
			field, field, field, onlySaved(mine, "id"), field)
	default:
		return nil, fmt.Errorf("invalid facet field: %s", field)
	}
	rows, err := libDB.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Facet{}
	for rows.Next() {
		var f Facet
		if err := rows.Scan(&f.Value, &f.Count); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// AlbumKeyFor exposes the library's album key so callers outside the package
// can address an album the same way its rows and refs are keyed.
func AlbumKeyFor(albumArtist, album string) string {
	return albumKey(albumArtist, album)
}

// splitGenres splits a multi-genre tag. Only ";" separates values — the
// same rule artist fields follow — because real genre names contain the
// other candidates ("Pop/Rock", "Punk / New Wave", "Alternative & Indie").
func splitGenres(genre string) []string {
	out := []string{}
	for _, part := range strings.Split(genre, ";") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// genreFacets lists each genre separately, so a track tagged "Rock; Punk"
// counts under both rather than creating a bucket per combination.
func genreFacets(mine PersonID) ([]Facet, error) {
	rows, err := libDB.Query("SELECT genre, COUNT(*) FROM tracks WHERE genre IS NOT NULL AND genre != ''" + onlySaved(mine, "id") + " GROUP BY genre")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	display := map[string]string{}
	for rows.Next() {
		var genre string
		var n int
		if rows.Scan(&genre, &n) != nil {
			continue
		}
		for _, g := range splitGenres(genre) {
			key := strings.ToLower(g)
			if _, seen := display[key]; !seen {
				display[key] = g
			}
			counts[key] += n
		}
	}
	out := make([]Facet, 0, len(counts))
	for key, n := range counts {
		out = append(out, Facet{Value: display[key], Count: n})
	}
	gosort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Value < out[j].Value
	})
	if len(out) > 2000 {
		out = out[:2000]
	}
	return out, nil
}

// genreMatchExpr matches one genre inside a ";"-separated list, tolerating
// the spacing variations tags carry ("Rock; Punk", "Rock;Punk").
const genreMatchExpr = `(';' || REPLACE(REPLACE(genre, '; ', ';'), ' ;', ';') || ';') LIKE ('%;' || ? || ';%')`

func LibraryStatsInfo(mine PersonID) (LibStats, error) {
	var s LibStats
	if libDB == nil {
		return s, fmt.Errorf("library not initialized")
	}
	libDB.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT album_id), COALESCE(SUM(size),0), COALESCE(SUM(duration),0) FROM tracks WHERE 1`+onlySaved(mine, "id")).
		Scan(&s.Tracks, &s.Albums, &s.TotalSize, &s.TotalDuration)
	libDB.QueryRow(`SELECT COUNT(DISTINCT name) FROM track_artists WHERE 1`+onlySaved(mine, "track_id")).Scan(&s.Artists)
	return s, nil
}

func SetTrackRating(id int64, rating int) error {
	if libDB == nil {
		return fmt.Errorf("library not initialized")
	}
	if rating < 0 {
		rating = 0
	}
	if rating > 5 {
		rating = 5
	}
	_, err := libDB.Exec("UPDATE tracks SET rating=? WHERE id=?", rating, id)
	return err
}

// ---- Spotify-style browse: albums, artists, embedded cover art -------------

type LibraryAlbum struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	AlbumArtist string `json:"albumArtist"`
	Year        int    `json:"year"`
	TrackCount  int    `json:"trackCount"`
	CoverPath   string `json:"coverPath"`
	ReleaseType string `json:"releaseType"`
	// TypeTagged: the files say what kind of release this is. Otherwise
	// ReleaseType is a guess from the title and size.
	TypeTagged bool `json:"typeTagged"`
	// Quality stamp, aggregated from the album's tracks at scan time
	// ("Mixed" codec when tracks disagree).
	Codec      string `json:"codec"`
	SampleRate int    `json:"sampleRate"`
	Bitrate    int    `json:"bitrate"`
	// TotalTracks: the release's official track count (from TRACKTOTAL / the
	// "n/N" TRACKNUMBER form). TrackCount < TotalTracks = incomplete album.
	TotalTracks int `json:"totalTracks"`
}

type ArtistReleases struct {
	Own       []LibraryAlbum `json:"own"`
	AppearsOn []LibraryAlbum `json:"appearsOn"`
}

// albumSort maps a UI sort key to an ORDER BY clause over the grouped album
// query. Text columns use COLLATE NOCASE so "blink-182" sorts with the B's.
// noArticle wraps a text column so ORDER BY ignores a leading "The " —
// "The Car" files under C, matching the artist grids and every library
// manager users come from. LIKE is case-insensitive for ASCII in SQLite.
func noArticle(col string) string {
	return "(CASE WHEN " + col + " LIKE 'the %' THEN SUBSTR(" + col + ", 5) ELSE " + col + " END) COLLATE NOCASE"
}

func albumSort(sort string, desc bool) string {
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	switch sort {
	case "name":
		return noArticle("album") + " " + dir + ", " + noArticle("album_artist") + " ASC"
	case "year":
		return "MAX(year) " + dir + ", " + noArticle("album_artist") + " ASC, " + noArticle("album") + " ASC"
	case "added":
		return "MAX(date_added) " + dir + ", " + noArticle("album_artist") + " ASC, " + noArticle("album") + " ASC"
	default: // artist / album_artist
		return noArticle("album_artist") + " " + dir + ", year ASC, " + noArticle("album") + " ASC"
	}
}

type LibraryArtist struct {
	Name       string `json:"name"`
	TrackCount int    `json:"trackCount"`
	CoverPath  string `json:"coverPath"`
}

const albumCols = `album_id, album, album_artist, MAX(year), COUNT(*), MIN(path), MAX(release_type), MIN(codec), MAX(codec), MAX(sample_rate), MAX(bitrate), MAX(total_tracks), SUM(duration)`

func scanAlbums(rows *sql.Rows) ([]LibraryAlbum, error) {
	out := []LibraryAlbum{}
	for rows.Next() {
		var a LibraryAlbum
		var rt, c1, c2 sql.NullString
		var seconds int
		if err := rows.Scan(&a.ID, &a.Title, &a.AlbumArtist, &a.Year, &a.TrackCount, &a.CoverPath, &rt, &c1, &c2, &a.SampleRate, &a.Bitrate, &a.TotalTracks, &seconds); err != nil {
			return nil, err
		}
		a.ReleaseType, a.TypeTagged = rt.String, rt.String != ""
		if !a.TypeTagged {
			// Only a complete release says something by its size.
			songs := 0
			if a.TotalTracks > 0 && a.TrackCount >= a.TotalTracks {
				songs = a.TrackCount
			}
			a.ReleaseType = releaseSection(a.Title, "", songs, seconds)
		}
		if c1.String == c2.String {
			a.Codec = c1.String
		} else {
			a.Codec = "Mixed"
		}
		out = append(out, a)
	}
	return out, nil
}

func GetLibraryAlbums(search, sort string, desc bool, mine PersonID) ([]LibraryAlbum, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	where := "album_id != ''" + onlySaved(mine, "id")
	var args []any
	if s := strings.TrimSpace(search); s != "" {
		where += " AND (album LIKE ? OR album_artist LIKE ? OR artist LIKE ?)"
		like := "%" + s + "%"
		args = append(args, like, like, like)
	}
	rows, err := libDB.Query("SELECT "+albumCols+" FROM tracks WHERE "+where+
		" GROUP BY album_id ORDER BY "+albumSort(sort, desc)+" LIMIT 5000", args...)
	if err != nil {
		return nil, err
	}
	out, err := scanAlbums(rows)
	rows.Close()
	if err != nil {
		return nil, err
	}
	// Fold in virtual memberships: albums whose tracks (partly or wholly)
	// live in other albums' folders via album_refs.
	refRows, err := libDB.Query(`SELECT r.album_id, r.album, r.album_artist, MAX(r.year), COUNT(*), MIN(t.path)
		FROM album_refs r JOIN tracks t ON t.id = r.track_id WHERE 1` + onlySaved(mine, "t.id") + ` GROUP BY r.album_id`)
	if err == nil {
		index := map[string]int{}
		for i := range out {
			index[out[i].ID] = i
		}
		needle := strings.ToLower(strings.TrimSpace(search))
		for refRows.Next() {
			var a LibraryAlbum
			if refRows.Scan(&a.ID, &a.Title, &a.AlbumArtist, &a.Year, &a.TrackCount, &a.CoverPath) != nil {
				continue
			}
			if i, ok := index[a.ID]; ok {
				out[i].TrackCount += a.TrackCount
				continue
			}
			if needle != "" && !strings.Contains(strings.ToLower(a.Title), needle) &&
				!strings.Contains(strings.ToLower(a.AlbumArtist), needle) {
				continue
			}
			a.ReleaseType = "Albums"
			out = append(out, a)
		}
		refRows.Close()
	}
	return out, nil
}

// GetArtistReleases splits an artist's releases into the ones they're the main
// artist on (Own — grouped client-side by ReleaseType) and the ones they only
// guest on (AppearsOn).
// artistFoldKey groups artist spellings that differ only in Unicode
// punctuation or case - "blink‐182" (U+2010 hyphen) and "blink-182" are the
// same artist to every human, but tags from different sources disagree.
func artistFoldKey(name string) string {
	return normalizeMatch(name)
}

// artistNameVariants returns every spelling in the library that folds to the
// same artist as name, so lookups from a merged grid card cover all of them.
func artistNameVariants(name string) []string {
	out := []string{name}
	if libDB == nil {
		return out
	}
	key := artistFoldKey(name)
	seen := map[string]bool{name: true}
	rows, err := libDB.Query("SELECT DISTINCT name FROM track_artists WHERE name != ''")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil && !seen[n] && artistFoldKey(n) == key {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func artistArgs(names []string) []any {
	args := make([]any, len(names))
	for i, n := range names {
		args[i] = n
	}
	return args
}

func GetArtistReleases(name, sort string, desc bool) (ArtistReleases, error) {
	var out ArtistReleases
	if libDB == nil {
		return out, fmt.Errorf("library not initialized")
	}
	// "Own" = albums where the artist is a primary/album-artist credit OR is the
	// album-artist field value — so editing the album-artist field actually drives
	// the grouping (matches by the corrected data, exact case).
	variants := artistNameVariants(name)
	ph := inPlaceholders(len(variants))
	ownSub := "(SELECT t.album_id FROM tracks t JOIN track_artists ta ON ta.track_id=t.id WHERE ta.name IN (" + ph + ") AND ta.role IN ('primary','album_artist') UNION SELECT album_id FROM tracks WHERE album_artist IN (" + ph + "))"
	featSub := "(SELECT t.album_id FROM tracks t JOIN track_artists ta ON ta.track_id=t.id WHERE ta.name IN (" + ph + ") AND ta.role IN ('featuring','collaboration'))"
	order := " GROUP BY album_id ORDER BY " + albumSort(sort, desc) + " LIMIT 5000"

	va := artistArgs(variants)
	rows, err := libDB.Query("SELECT "+albumCols+" FROM tracks WHERE album_id != '' AND album_id IN "+ownSub+order, append(append([]any{}, va...), va...)...)
	if err != nil {
		return out, err
	}
	own, err := scanAlbums(rows)
	rows.Close()
	if err != nil {
		return out, err
	}
	out.Own = own

	rows, err = libDB.Query("SELECT "+albumCols+" FROM tracks WHERE album_id != '' AND album_id IN "+featSub+" AND album_id NOT IN "+ownSub+order, append(append(append([]any{}, va...), va...), va...)...)
	if err != nil {
		return out, err
	}
	appears, err := scanAlbums(rows)
	rows.Close()
	if err != nil {
		return out, err
	}
	out.AppearsOn = appears
	return out, nil
}

// GetTracksByIDs returns tracks in the same order as the given ids
// (used by the artist page's Popular list to build a play queue).
func GetTracksByIDs(ids []int64) ([]LibraryTrack, error) {
	out := []LibraryTrack{}
	if libDB == nil || len(ids) == 0 {
		return out, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := libDB.Query("SELECT "+trackCols+" FROM tracks WHERE id IN ("+placeholders+")", args...)
	if err != nil {
		return out, err
	}
	byID := map[int64]LibraryTrack{}
	for rows.Next() {
		t, err := scanTrack(rows)
		if err == nil {
			byID[t.ID] = t
		}
	}
	rows.Close()
	idx := map[int64]int{}
	for _, id := range ids {
		if t, ok := byID[id]; ok {
			idx[t.ID] = len(out)
			out = append(out, t)
		}
	}
	if len(out) > 0 {
		loadArtistsInto(out, idx)
	}
	return out, nil
}

// FindTrackByISRC returns the library track that carries this recording, or
// nil. The cross-album dedup key: the same ISRC on two albums is the same
// recording; remixes/live/re-records carry different ISRCs.
func FindTrackByISRC(isrc string) *LibraryTrack {
	isrc = strings.ToUpper(strings.TrimSpace(isrc))
	if libDB == nil || isrc == "" || strings.HasPrefix(strings.ToLower(isrc), "qobuz_") {
		return nil
	}
	rows, err := libDB.Query("SELECT "+trackCols+" FROM tracks WHERE isrc=? LIMIT 1", isrc)
	if err != nil {
		return nil
	}
	defer rows.Close()
	if rows.Next() {
		if t, err := scanTrack(rows); err == nil {
			return &t
		}
	}
	return nil
}

// AddAlbumRef links an existing library track into another album's view —
// the virtual membership behind cross-album dedup. Refs are keyed by the
// library's own album key (not the store's album id) so they merge with the
// album's real entry in the grid and track list even when the album is only
// partly virtual. No-op when the track already belongs to that album.
func AddAlbumRef(albumID, album, albumArtist, releaseDate string, trackNo, discNo int, trackID int64) {
	if libDB == nil || trackID <= 0 {
		return
	}
	key := albumKey(albumArtist, album)
	if key == "" {
		key = strings.TrimSpace(albumID)
	}
	if key == "" {
		return
	}
	var own string
	if libDB.QueryRow("SELECT album_id FROM tracks WHERE id=?", trackID).Scan(&own) == nil && own == key {
		return
	}
	libDB.Exec(`INSERT OR REPLACE INTO album_refs(album_id, album, album_artist, year, release_date, track_no, disc_no, track_id)
		VALUES(?,?,?,?,?,?,?,?)`, key, album, albumArtist, parseYear(releaseDate), strings.TrimSpace(releaseDate), trackNo, discNo, trackID)
}

// DeleteAlbumRefs removes an album's virtual memberships (used when the
// album itself is deleted; the referenced files belong to other albums and
// are never touched).
func DeleteAlbumRefs(albumID string) error {
	if libDB == nil {
		return fmt.Errorf("library not initialized")
	}
	_, err := libDB.Exec("DELETE FROM album_refs WHERE album_id=?", albumID)
	return err
}

// DeleteAlbumRef drops a single virtual membership (album, track) pair.
func DeleteAlbumRef(albumID string, trackID int64) {
	if libDB != nil {
		libDB.Exec("DELETE FROM album_refs WHERE album_id=? AND track_id=?", albumID, trackID)
	}
}

// PurgeArtistArt removes an artist's cached metadata (thumbnail, banner,
// bio, Spotify match) after the artist is deleted from the library.
// Fold-aware, so Unicode spelling variants purge together; image files are
// only removed when no other artist row still references them.
func PurgeArtistArt(name string) {
	if libDB == nil || strings.TrimSpace(name) == "" {
		return
	}
	key := artistFoldKey(name)
	rows, err := libDB.Query("SELECT name, path, banner FROM artist_art")
	if err != nil {
		return
	}
	type hit struct{ name, img, banner string }
	hits := []hit{}
	for rows.Next() {
		var n, img, banner string
		if rows.Scan(&n, &img, &banner) == nil && artistFoldKey(n) == key {
			hits = append(hits, hit{n, img, banner})
		}
	}
	rows.Close()
	for _, h := range hits {
		libDB.Exec("DELETE FROM artist_art WHERE name=?", h.name)
		for _, f := range []string{strings.TrimSpace(h.img), strings.TrimSpace(h.banner)} {
			if f == "" {
				continue
			}
			var shared int
			libDB.QueryRow("SELECT COUNT(*) FROM artist_art WHERE path=? OR banner=?", f, f).Scan(&shared)
			if shared == 0 {
				os.Remove(f)
			}
		}
	}
}

// OrganizeTrackRow is the minimal slice of a track the folder organizer
// needs to compute and apply its correct location.
type OrganizeTrackRow struct {
	ID          int64
	Path        string
	Album       string
	AlbumArtist string
	Year        int
	// Filename fields: the organizer renames as well as moves, so an edited
	// track number reaches the file name and not just the tag.
	Title       string
	Artist      string
	TrackNo     int
	DiscNo      int
	TotalDiscs  int
	ISRC        string
	ReleaseDate string
}

// TracksForOrganize returns every track's location + album identity.
func TracksForOrganize() ([]OrganizeTrackRow, error) {
	return organizeRowsQuery(`SELECT t.id, t.path, t.album, t.album_artist, t.year,
	COALESCE(t.title,''), COALESCE(t.artist,''), COALESCE(t.track_no,0), COALESCE(t.disc_no,0),
	COALESCE((SELECT MAX(d.disc_no) FROM tracks d WHERE d.album_id=t.album_id),0),
	COALESCE(t.isrc,'') FROM tracks t`)
}

// TracksForOrganizeByIDs is TracksForOrganize for a specific set of tracks —
// used to re-file just what an edit touched.
func TracksForOrganizeByIDs(ids []int64) ([]OrganizeTrackRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return organizeRowsQuery(`SELECT t.id, t.path, t.album, t.album_artist, t.year,
	COALESCE(t.title,''), COALESCE(t.artist,''), COALESCE(t.track_no,0), COALESCE(t.disc_no,0),
	COALESCE((SELECT MAX(d.disc_no) FROM tracks d WHERE d.album_id=t.album_id),0),
	COALESCE(t.isrc,'') FROM tracks t`+" WHERE t.id IN ("+inPlaceholders(len(ids))+")", args...)
}

// TrackIDsForPaths maps file paths back to library row ids (case-insensitive,
// matching the filesystem).
func TrackIDsForPaths(paths []string) []int64 {
	out := []int64{}
	if libDB == nil {
		return out
	}
	for _, p := range paths {
		var id int64
		if libDB.QueryRow("SELECT id FROM tracks WHERE path=? COLLATE NOCASE", p).Scan(&id) == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

func organizeRowsQuery(q string, args ...any) ([]OrganizeTrackRow, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	rows, err := libDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OrganizeTrackRow{}
	for rows.Next() {
		var t OrganizeTrackRow
		if rows.Scan(&t.ID, &t.Path, &t.Album, &t.AlbumArtist, &t.Year,
			&t.Title, &t.Artist, &t.TrackNo, &t.DiscNo, &t.TotalDiscs, &t.ISRC) == nil {
			out = append(out, t)
		}
	}
	return out, nil
}

// ExistingFileRow is one indexed file, for "do I already have this?" checks.
type ExistingFileRow struct {
	Path string
	ISRC string
	Size int64

	Artist, AlbumArtist, Album string
}

// SameRelease reports whether the file's tags name one of artists and the
// album. File names alone say little: "10. Radio Silence.flac" is a song of
// more than one band. A tag that is missing says nothing against it.
func (r ExistingFileRow) SameRelease(album string, artists ...string) bool {
	if a, b := normalizeMatch(r.Album), normalizeMatch(album); a != "" && b != "" && a != b {
		return false
	}
	names := func(fields ...string) map[string]bool {
		out := map[string]bool{}
		// Tags join artists with either sign. A name with a comma of its own
		// is cut the same way on both sides.
		for _, name := range strings.FieldsFunc(strings.Join(fields, ";"), func(r rune) bool { return r == ';' || r == ',' }) {
			if key := normalizeMatch(name); key != "" {
				out[key] = true
			}
		}
		return out
	}
	have, want := names(r.Artist, r.AlbumArtist), names(artists...)
	for name := range want {
		if have[name] {
			return true
		}
	}
	return len(have) == 0 || len(want) == 0
}

// TracksForExistenceCheck lists indexed tracks under root (all of them when
// root is empty). The library database already knows every path and ISRC, so
// existence checks read from it instead of walking the filesystem. "Under"
// is cleaned, volume-aware containment: a file in a sibling folder that
// merely shares the prefix (C:\Music2 for C:\Music) is not "already there".
func TracksForExistenceCheck(root string) []ExistingFileRow {
	out := []ExistingFileRow{}
	if libDB == nil {
		return out
	}
	rows, err := libDB.Query(`SELECT path, isrc, size, COALESCE(artist, ''), COALESCE(album_artist, ''), COALESCE(album, '') FROM tracks`)
	if err != nil {
		return out
	}
	defer rows.Close()
	scoped := strings.TrimSpace(root) != ""
	rootKey := pathKey(root)
	for rows.Next() {
		var r ExistingFileRow
		if rows.Scan(&r.Path, &r.ISRC, &r.Size, &r.Artist, &r.AlbumArtist, &r.Album) != nil {
			continue
		}
		if scoped && (strings.TrimSpace(r.Path) == "" || !keyWithin(rootKey, pathKey(r.Path))) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// UpdateTrackPath points an existing library row at a file's new location —
// a move, not a delete+re-add, so ratings/play counts/date-added survive.
func UpdateTrackPath(id int64, newPath string) {
	if libDB != nil {
		libDB.Exec("UPDATE tracks SET path=? WHERE id=?", newPath, id)
	}
}

// FinishAlbumDirMove carries album-level art sidecars (cover.jpg etc.) from
// an emptied album folder to its successor, then removes the leftover folder
// (and its artist folder when that empties too).
func FinishAlbumDirMove(oldDir, newDir string) {
	for _, base := range []string{"cover", "folder", "front"} {
		for _, ext := range []string{".jpg", ".jpeg", ".png"} {
			src := filepath.Join(oldDir, base+ext)
			if _, err := os.Stat(src); err != nil {
				continue
			}
			dst := filepath.Join(newDir, base+ext)
			if _, err := os.Stat(dst); err == nil {
				continue // destination already has one
			}
			os.Rename(src, dst)
		}
	}
	if removeDirIfDisposable(oldDir) {
		removeDirIfDisposable(filepath.Dir(oldDir))
	}
}

// rekeyAlbumRefs migrates refs stored under the store's album id (v1.2.9 —
// v1.2.12) to the library album key, so old virtual memberships merge with
// real album entries like new ones do.
func rekeyAlbumRefs() {
	rows, err := libDB.Query("SELECT DISTINCT album_id, album, album_artist FROM album_refs")
	if err != nil {
		return
	}
	type rk struct{ old, new string }
	todo := []rk{}
	for rows.Next() {
		var id, al, aa string
		if rows.Scan(&id, &al, &aa) == nil {
			if key := albumKey(aa, al); key != "" && key != id {
				todo = append(todo, rk{id, key})
			}
		}
	}
	rows.Close()
	for _, r := range todo {
		libDB.Exec("UPDATE OR REPLACE album_refs SET album_id=? WHERE album_id=?", r.new, r.old)
	}
}

func GetAlbumTracks(albumID string) ([]LibraryTrack, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	rows, err := libDB.Query("SELECT "+trackCols+" FROM tracks WHERE album_id=? ORDER BY disc_no ASC, track_no ASC", albumID)
	if err != nil {
		return nil, err
	}
	out := []LibraryTrack{}
	byID := map[int64]int{}
	for rows.Next() {
		t, err := scanTrack(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		byID[t.ID] = len(out)
		out = append(out, t)
	}
	rows.Close()
	// Borrowed tracks: recordings that live in another album's folder but are
	// members of this album via album_refs.
	if refRows, err := libDB.Query("SELECT track_id, track_no, disc_no FROM album_refs WHERE album_id=?", albumID); err == nil {
		type refPos struct{ trackNo, discNo int }
		refs := map[int64]refPos{}
		ids := []int64{}
		for refRows.Next() {
			var id int64
			var tn, dn int
			if refRows.Scan(&id, &tn, &dn) == nil {
				refs[id] = refPos{tn, dn}
				ids = append(ids, id)
			}
		}
		refRows.Close()
		if len(ids) > 0 {
			if borrowed, err := GetTracksByIDs(ids); err == nil {
				for _, b := range borrowed {
					if p, ok := refs[b.ID]; ok {
						b.TrackNo, b.DiscNo = p.trackNo, p.discNo
					}
					b.Borrowed = true
					byID[b.ID] = len(out)
					out = append(out, b)
				}
				gosort.SliceStable(out, func(i, j int) bool {
					if out[i].DiscNo != out[j].DiscNo {
						return out[i].DiscNo < out[j].DiscNo
					}
					return out[i].TrackNo < out[j].TrackNo
				})
				byID = map[int64]int{}
				for i := range out {
					byID[out[i].ID] = i
				}
			}
		}
	}
	if len(out) > 0 {
		loadArtistsInto(out, byID)
	}
	return out, nil
}

func GetLibraryArtistsList(search, sort string, desc bool, mine PersonID) ([]LibraryArtist, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	where := "name != ''" + onlySaved(mine, "track_id")
	var args []any
	if s := strings.TrimSpace(search); s != "" {
		where += " AND name LIKE ?"
		args = append(args, "%"+s+"%")
	}
	order := "2 DESC, ta.name COLLATE NOCASE ASC"
	if sort == "name" {
		if desc {
			order = "ta.name COLLATE NOCASE DESC"
		} else {
			order = "ta.name COLLATE NOCASE ASC"
		}
	} else if (sort == "count" || sort == "added") && !desc {
		order = "2 ASC, ta.name COLLATE NOCASE ASC"
	}
	rows, err := libDB.Query(`SELECT ta.name, COUNT(DISTINCT ta.track_id),
		(SELECT t.path FROM track_artists t2 JOIN tracks t ON t.id=t2.track_id WHERE t2.name=ta.name LIMIT 1)
		FROM track_artists ta WHERE `+where+`
		GROUP BY ta.name ORDER BY `+order+` LIMIT 5000`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Fold spellings that differ only in Unicode punctuation into one card;
	// the most common spelling is the display name.
	out := []LibraryArtist{}
	index := map[string]int{}
	best := []int{}
	for rows.Next() {
		var a LibraryArtist
		if err := rows.Scan(&a.Name, &a.TrackCount, &a.CoverPath); err != nil {
			return nil, err
		}
		key := artistFoldKey(a.Name)
		if i, ok := index[key]; ok {
			out[i].TrackCount += a.TrackCount
			if a.TrackCount > best[i] {
				out[i].Name = a.Name
				out[i].CoverPath = a.CoverPath
				best[i] = a.TrackCount
			}
			continue
		}
		index[key] = len(out)
		best = append(best, a.TrackCount)
		out = append(out, a)
	}
	resortArtists(out, sort, desc)
	return out, nil
}

type LibraryFolder struct {
	Path       string `json:"path"`
	AddedAt    int64  `json:"addedAt"`
	TrackCount int    `json:"trackCount"`
}

// RescanAllFolders walks every library folder incrementally (Plex-style):
// unchanged files are skipped by modification time, so only new files and
// files whose tags were edited get re-read.
// roleSchemaVersion bumps whenever artist-role derivation changes (e.g. the
// first-artist-is-primary rule). A mismatch forces one full tag re-read so
// existing rows pick up the new rules; unchanged files are skipped otherwise.
// v7: album keys fold Unicode punctuation (albumKey via normalizeMatch).
// v8: multi-value GENRE tags are kept whole instead of first-value-only.
const roleSchemaVersion = 8

func RescanAllFolders(onProgress func(done, total int, current string)) (ScanResult, error) {
	var agg ScanResult
	if libDB == nil {
		return agg, fmt.Errorf("library not initialized")
	}
	force := false
	var uv int
	if libDB.QueryRow("PRAGMA user_version").Scan(&uv) == nil && uv < roleSchemaVersion {
		force = true
		Dbgf("role schema %d -> %d: forcing full rescan\n", uv, roleSchemaVersion)
	}
	folders, err := GetLibraryFolders()
	if err != nil {
		return agg, err
	}
	// One unavailable folder (an unplugged drive, an offline share) must
	// neither stop the others nor pass as an empty success: it is reported
	// in agg.Errors, and only when no folder could be scanned at all does
	// the rescan fail outright.
	failed := 0
	var firstErr error
	for _, f := range folders {
		r, err := ScanLibraryFolder(f.Path, force, onProgress)
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			agg.noteError("%s: %v", f.Path, err)
			continue
		}
		agg.merge(r)
	}
	if len(folders) > 0 && failed == len(folders) {
		return agg, fmt.Errorf("no library folder could be scanned: %w", firstErr)
	}
	// The forced re-parse only counts as done when it reached every folder;
	// otherwise the next rescan forces it again.
	if force && failed == 0 {
		if _, err := libDB.Exec(fmt.Sprintf("PRAGMA user_version = %d", roleSchemaVersion)); err != nil {
			return agg, err
		}
	}
	return agg, nil
}

// GetArtistAlbums returns the albums an artist appears on (any role).
func GetArtistAlbums(name string) ([]LibraryAlbum, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	rows, err := libDB.Query(`SELECT album_id, album, album_artist, MAX(year), COUNT(*), MIN(path)
		FROM tracks WHERE album_id != '' AND id IN (SELECT track_id FROM track_artists WHERE name=?)
		GROUP BY album_id ORDER BY year DESC, album ASC LIMIT 2000`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LibraryAlbum{}
	for rows.Next() {
		var a LibraryAlbum
		if err := rows.Scan(&a.ID, &a.Title, &a.AlbumArtist, &a.Year, &a.TrackCount, &a.CoverPath); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func GetLibraryFolders() ([]LibraryFolder, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	rows, err := libDB.Query("SELECT path, added_at FROM library_folders ORDER BY path ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LibraryFolder{}
	for rows.Next() {
		var f LibraryFolder
		if err := rows.Scan(&f.Path, &f.AddedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	// A root nested inside another root is redundant (the parent already
	// covers its files) — drop such rows so stray registrations can't pile up.
	pruned := make([]LibraryFolder, 0, len(out))
	for _, f := range out {
		nested := false
		for _, other := range out {
			if samePath(other.Path, f.Path) {
				continue
			}
			if pathWithin(other.Path, f.Path) {
				nested = true
				break
			}
		}
		if nested {
			libDB.Exec("DELETE FROM library_folders WHERE path=?", f.Path)
			continue
		}
		pruned = append(pruned, f)
	}
	out = pruned
	// Count by path containment, not LIKE: a root named "Music_" must not
	// count "MusicX", and C:\Music must not count C:\Music2.
	if len(out) > 0 {
		keys := make([]string, len(out))
		for i := range out {
			keys[i] = pathKey(out[i].Path)
		}
		trows, err := libDB.Query("SELECT path FROM tracks")
		if err != nil {
			return nil, err
		}
		defer trows.Close()
		for trows.Next() {
			var p string
			if err := trows.Scan(&p); err != nil {
				return nil, err
			}
			if strings.TrimSpace(p) == "" {
				continue
			}
			pk := pathKey(p)
			for i := range out {
				if strings.TrimSpace(out[i].Path) != "" && keyWithin(keys[i], pk) {
					out[i].TrackCount++
					break
				}
			}
		}
		if err := trows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FindLibraryArtistName returns the library's spelling of an artist name
// (case- and punctuation-insensitive, so Spotify's "blink-182" matches a
// library tag of "blink‐182"), or "" if the artist isn't in the library.
func FindLibraryArtistName(name string) (string, error) {
	if libDB == nil || strings.TrimSpace(name) == "" {
		return "", nil
	}
	var exact string
	if err := libDB.QueryRow("SELECT name FROM track_artists WHERE name = ? COLLATE NOCASE LIMIT 1", name).Scan(&exact); err == nil && exact != "" {
		return exact, nil
	}
	want := normArtistName(name)
	if want == "" {
		return "", nil
	}
	rows, err := libDB.Query("SELECT DISTINCT name FROM track_artists")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil && normArtistName(n) == want {
			return n, nil
		}
	}
	return "", nil
}

// FindLibraryAlbum locates a library album by title, preferring one whose
// album artist matches the given artist. Returns nil if not found.
func FindLibraryAlbum(album, artist string) (*LibraryAlbum, error) {
	if libDB == nil || strings.TrimSpace(album) == "" {
		return nil, nil
	}
	rows, err := libDB.Query(`SELECT album_id, album, album_artist, MAX(year), COUNT(*), MIN(path)
		FROM tracks WHERE album = ? COLLATE NOCASE AND album_id != ''
		GROUP BY album_id`, album)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []LibraryAlbum
	for rows.Next() {
		var a LibraryAlbum
		if rows.Scan(&a.ID, &a.Title, &a.AlbumArtist, &a.Year, &a.TrackCount, &a.CoverPath) == nil {
			candidates = append(candidates, a)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if want := normArtistName(artist); want != "" {
		for i := range candidates {
			if normArtistName(candidates[i].AlbumArtist) == want {
				return &candidates[i], nil
			}
		}
	}
	return &candidates[0], nil
}

// RefreshTracks force re-reads tags and audio properties from disk for the
// given track ids — the targeted "Refresh metadata" action, vs a full rescan.
func RefreshTracks(ids []int64) (int, error) {
	if libDB == nil {
		return 0, fmt.Errorf("library not initialized")
	}
	stmt, err := libDB.Prepare(trackUpsertSQL)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	now := time.Now().Unix()
	refreshed := 0
	for _, id := range ids {
		var path string
		if err := libDB.QueryRow("SELECT path FROM tracks WHERE id = ?", id).Scan(&path); err != nil {
			continue
		}
		switch upsertTrackFile(stmt, path, now, true) {
		case fileAdded, fileUpdated:
			refreshed++
		}
	}
	return refreshed, nil
}

// TrackDetails is the Plex-style "Get Info" payload: the library row plus
// everything the file itself says.
type TrackDetails struct {
	Track    LibraryTrack        `json:"track"`
	FileSize int64               `json:"fileSize"`
	Modified int64               `json:"modified"` // unix seconds
	Tags     map[string][]string `json:"tags"`     // raw tag dump from the file
}

func GetTrackDetails(id int64) (TrackDetails, error) {
	var out TrackDetails
	tracks, err := GetTracksByIDs([]int64{id})
	if err != nil {
		return out, err
	}
	if len(tracks) == 0 {
		return out, fmt.Errorf("track not found")
	}
	out.Track = tracks[0]
	np := norm.NFC.String(out.Track.Path)
	if st, err := os.Stat(np); err == nil {
		out.FileSize = st.Size()
		out.Modified = st.ModTime().Unix()
	}
	if tags, err := taglib.ReadTags(np); err == nil {
		out.Tags = tags
	} else {
		out.Tags = map[string][]string{}
	}
	return out, nil
}

// DeleteLibraryTracks removes tracks from the library AND deletes their files
// from disk. Emptied album folders (and their emptied artist folders) are
// cleaned up. A file that can't be deleted keeps its DB row so the library
// never lies about what's on disk.
func DeleteLibraryTracks(ids []int64) (int, error) {
	if libDB == nil {
		return 0, fmt.Errorf("library not initialized")
	}
	deleted := 0
	var dbErr error
	dirs := map[string]bool{}
	for _, id := range ids {
		var path string
		if err := libDB.QueryRow("SELECT path FROM tracks WHERE id = ?", id).Scan(&path); err != nil {
			continue
		}
		if path != "" {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				continue
			}
			// Same-stem sidecars (lyrics) were written for this file and are
			// junk without it — a protected root never gets folder cleanup,
			// so orphans there would linger forever otherwise.
			os.Remove(strings.TrimSuffix(path, filepath.Ext(path)) + ".lrc")
			dirs[filepath.Dir(path)] = true
		}
		// The cascade takes the track's artists, playlist entries, album
		// links, match overrides and waveform with it.
		if _, err := deleteTrackRows([]int64{id}); err != nil {
			if dbErr == nil {
				dbErr = err
			}
			continue
		}
		deleted++
	}
	for d := range dirs {
		// Remove the album folder if nothing but sidecar junk remains, then
		// try the artist folder above it.
		if removeDirIfDisposable(d) {
			removeDirIfDisposable(filepath.Dir(d))
		}
	}
	return deleted, dbErr
}

// removeDirIfDisposable deletes a directory when it's empty or contains only
// non-audio leftovers (covers, logs, lyrics), including in subfolders — an
// empty album folder from a failed download must not keep an artist folder
// alive. Registered library roots are never removed. Returns true if removed.
func removeDirIfDisposable(dir string) bool {
	if isLibraryRoot(dir) {
		return false
	}
	if !dirIsDisposable(dir) {
		return false
	}
	return os.RemoveAll(dir) == nil
}

func isLibraryRoot(dir string) bool {
	folders, err := libraryFolderPaths()
	if err != nil {
		return false
	}
	for _, f := range folders {
		if samePath(f, dir) {
			return true
		}
	}
	return false
}

func dirIsDisposable(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			if !dirIsDisposable(filepath.Join(dir, e.Name())) {
				return false
			}
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		switch ext {
		case ".jpg", ".jpeg", ".png", ".webp", ".txt", ".lrc", ".nfo", ".m3u8", ".m3u",
			".cue", ".log", ".accurip", ".sfv", ".md5", ".pdf",
			".reapeaks", ".pkf", ".asd": // DAW waveform caches
			// disposable sidecars
		default:
			return false
		}
	}
	return true
}

// EnsureLibraryFolder registers a path as a library folder unless it's equal
// to or nested inside an existing one. Returns whether it was newly added.
// Used to keep the download folder part of the library automatically.
func EnsureLibraryFolder(path string) (bool, error) {
	if libDB == nil {
		return false, fmt.Errorf("library not initialized")
	}
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." {
		return false, fmt.Errorf("empty path")
	}
	folders, err := libraryFolderPaths()
	if err != nil {
		return false, err
	}
	for _, f := range folders {
		if pathWithin(f, clean) {
			return false, nil // already covered by this folder
		}
	}
	_, err = libDB.Exec("INSERT OR IGNORE INTO library_folders(path, added_at) VALUES(?, ?)", clean, time.Now().Unix())
	return err == nil, err
}

// RemoveLibraryFolder forgets a registered library folder and deletes its
// tracks from the library (files on disk are untouched). Returns the number
// of tracks removed. One transaction: the folder row, the track rows and
// (through the cascades) every dependent row go together or not at all.
// Which tracks belong to the folder is decided by cleaned-path containment,
// so wildcard characters in the name and sibling folders that merely share
// a prefix (C:\Music2 for C:\Music) are never touched.
func RemoveLibraryFolder(path string) (int, error) {
	if libDB == nil {
		return 0, fmt.Errorf("library not initialized")
	}
	if strings.TrimSpace(path) == "" {
		return 0, fmt.Errorf("empty path")
	}
	folders, err := libraryFolderPaths()
	if err != nil {
		return 0, err
	}
	// The folder itself, plus any redundant registration nested inside it
	// (its tracks are removed with the folder's, so it must not linger as
	// an empty root).
	var registered []string
	found := false
	for _, f := range folders {
		if samePath(f, path) {
			found = true
		}
		if pathWithin(path, f) {
			registered = append(registered, f)
		}
	}
	if !found {
		return 0, fmt.Errorf("not a library folder: %s", path)
	}
	tx, err := libDB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() // no-op after a successful commit
	rows, err := trackRowsUnder(tx, path)
	if err != nil {
		return 0, err
	}
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.id
	}
	n, err := deleteTrackRowsTx(tx, ids)
	if err != nil {
		return 0, err
	}
	for _, f := range registered {
		if _, err := tx.Exec("DELETE FROM library_folders WHERE path=?", f); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// GetLibraryAlbumArtists lists the distinct album-artist field values (the main
// credited artist per release) — distinct from GetLibraryArtistsList, which
// includes every featuring/guest credit.
func GetLibraryAlbumArtists(search, sort string, desc bool, mine PersonID) ([]LibraryArtist, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	where := "album_artist != ''" + onlySaved(mine, "id")
	var args []any
	if s := strings.TrimSpace(search); s != "" {
		where += " AND album_artist LIKE ?"
		args = append(args, "%"+s+"%")
	}
	order := "2 DESC, album_artist COLLATE NOCASE ASC"
	if sort == "name" {
		if desc {
			order = "album_artist COLLATE NOCASE DESC"
		} else {
			order = "album_artist COLLATE NOCASE ASC"
		}
	} else if (sort == "count" || sort == "added") && !desc {
		order = "2 ASC, album_artist COLLATE NOCASE ASC"
	}
	rows, err := libDB.Query("SELECT album_artist, COUNT(*), MIN(path) FROM tracks WHERE "+where+
		" GROUP BY album_artist ORDER BY "+order+" LIMIT 5000", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Joint releases tag several owners ("Simple Plan; State Champs") — split
	// and attribute the tracks to EACH artist instead of showing a phantom
	// combined artist card. Merged counts keep the grid's requested order.
	out := []LibraryArtist{}
	index := map[string]int{}
	best := []int{}
	for rows.Next() {
		var a LibraryArtist
		if err := rows.Scan(&a.Name, &a.TrackCount, &a.CoverPath); err != nil {
			return nil, err
		}
		for _, name := range splitArtists(a.Name) {
			// Folded key also merges Unicode-punctuation spelling variants
			// ("blink‐182" vs "blink-182") into one card.
			key := artistFoldKey(name)
			if i, ok := index[key]; ok {
				out[i].TrackCount += a.TrackCount
				if a.TrackCount > best[i] {
					out[i].Name = name
					out[i].CoverPath = a.CoverPath
					best[i] = a.TrackCount
				}
				continue
			}
			index[key] = len(out)
			best = append(best, a.TrackCount)
			out = append(out, LibraryArtist{Name: name, TrackCount: a.TrackCount, CoverPath: a.CoverPath})
		}
	}
	// Merging can change counts/positions - re-apply the requested order.
	resortArtists(out, sort, desc)
	return out, nil
}

// resortArtists re-applies a grid's requested order after merge passes.
// A leading "The " is ignored when alphabetizing — The Blues Brothers files
// under B, like every library manager users come from.
func resortArtists(out []LibraryArtist, sort string, desc bool) {
	sortName := func(n string) string {
		l := strings.ToLower(n)
		if strings.HasPrefix(l, "the ") {
			return l[4:]
		}
		return l
	}
	nameLess := func(i, j int) bool {
		return sortName(out[i].Name) < sortName(out[j].Name)
	}
	if sort == "name" {
		gosort.SliceStable(out, func(i, j int) bool {
			if desc {
				return nameLess(j, i)
			}
			return nameLess(i, j)
		})
	} else {
		asc := (sort == "count" || sort == "added") && !desc
		gosort.SliceStable(out, func(i, j int) bool {
			if out[i].TrackCount != out[j].TrackCount {
				if asc {
					return out[i].TrackCount < out[j].TrackCount
				}
				return out[i].TrackCount > out[j].TrackCount
			}
			return nameLess(i, j)
		})
	}
}

var (
	coverCache = map[string]string{}
	coverMu    sync.Mutex
)

// GetEmbeddedCover returns a track's embedded cover art as a data URL ("" if
// none). Results are cached by path so grid scrolling stays cheap.
func GetEmbeddedCover(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	coverMu.Lock()
	if v, ok := coverCache[path]; ok {
		coverMu.Unlock()
		return v, nil
	}
	coverMu.Unlock()

	data, err := readEmbeddedImage(path)
	url := ""
	if err == nil && len(data) > 0 && int64(len(data)) <= MaxImageFileBytes {
		// Validate the embedded image before serving it; the data URL's MIME
		// type is the validated format's (AUD-004/AUD-019).
		if _, format, verr := ValidateImageBytes(data); verr == nil {
			url = imageDataURL(format, data)
		}
	}
	if url == "" {
		if cover := folderCoverPath(path); cover != "" {
			// no embedded art — fall back to a sidecar cover.jpg/folder.jpg
			if fdata, ferr := ReadLocalImageBytes(cover, MaxImageFileBytes); ferr == nil && len(fdata) > 0 {
				if _, format, verr := ValidateImageBytes(fdata); verr == nil {
					url = imageDataURL(format, fdata)
				}
			}
		}
	}
	coverMu.Lock()
	coverCache[path] = url
	coverMu.Unlock()
	return url, nil
}

type Credit struct {
	Role string `json:"role"`
	Name string `json:"name"`
}

// creditSources maps a display role to the tag keys that may hold it. Order here
// is the display order in the credits dialog.
var creditSources = []struct {
	role string
	keys []string
}{
	{"Composer", []string{"COMPOSER"}},
	{"Lyricist", []string{"LYRICIST"}},
	{"Writer", []string{"WRITER", "SONGWRITER"}},
	{"Producer", []string{"PRODUCER"}},
	{"Co-Producer", []string{"COPRODUCER", "CO-PRODUCER"}},
	{"Mixer", []string{"MIXER", "MIXENGINEER", "MIX"}},
	{"Engineer", []string{"ENGINEER"}},
	{"Mastering", []string{"MASTERING", "MASTERINGENGINEER"}},
	{"Arranger", []string{"ARRANGER"}},
	{"Remixer", []string{"REMIXER", "MIXARTIST"}},
	{"Conductor", []string{"CONDUCTOR"}},
	{"Performer", []string{"PERFORMER"}},
}

// GetTrackCredits reads songwriting/production credits straight from the file's
// tags (composer, lyricist, writer, producer, mixer, engineer, …), so it's
// always current and needs no DB column.
func GetTrackCredits(path string) ([]Credit, error) {
	out := []Credit{}
	if path == "" {
		return out, nil
	}
	tags, err := taglib.ReadTags(norm.NFC.String(path))
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	for _, src := range creditSources {
		for _, key := range src.keys {
			vals, ok := tags[key]
			if !ok {
				continue
			}
			for _, v := range fixExploded(vals) {
				for _, name := range splitFeatured(v) {
					name = strings.TrimSpace(name)
					k := src.role + "|" + strings.ToLower(name)
					if name == "" || seen[k] {
						continue
					}
					seen[k] = true
					out = append(out, Credit{Role: src.role, Name: name})
				}
			}
		}
	}
	return out, nil
}

func RemoveMissingTracks() (int, error) {
	if libDB == nil {
		return 0, fmt.Errorf("library not initialized")
	}
	rows, err := libDB.Query("SELECT id, path FROM tracks")
	if err != nil {
		return 0, err
	}
	var gone []int64
	for rows.Next() {
		var id int64
		var p string
		if rows.Scan(&id, &p) == nil {
			if _, err := os.Stat(p); os.IsNotExist(err) {
				gone = append(gone, id)
			}
		}
	}
	rows.Close()
	return deleteTrackRows(gone)
}

// MaxDiscForAlbum is how many discs an album actually has on disk. Used to
// decide whether a disc number belongs in a filename: on a single-disc album
// every track is disc 1 and saying so adds nothing.
func MaxDiscForAlbum(albumID string) int {
	if libDB == nil || strings.TrimSpace(albumID) == "" {
		return 0
	}
	var max int
	if libDB.QueryRow("SELECT COALESCE(MAX(disc_no),0) FROM tracks WHERE album_id=?", albumID).Scan(&max) != nil {
		return 0
	}
	return max
}

// isContainedIn reports whether resolved is inside root after both are cleaned
// and symlinks resolved. The precise check rejects ".." and "../*" without
// rejecting a legitimate component that happens to start with "..".
func isContainedIn(root, resolved string) bool {
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// resolveForContainment resolves a path through symlinks for containment
// checking. For existing paths, EvalSymlinks resolves the full chain. For
// paths that don't exist yet (new files), it resolves the nearest existing
// parent and appends the remaining components — a symlink in the parent
// directory is still caught.
func resolveForContainment(path string) string {
	cleaned := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err == nil {
		return resolved
	}
	// Path doesn't exist. Walk up to find the nearest existing ancestor.
	dir := filepath.Dir(cleaned)
	base := filepath.Base(cleaned)
	for dir != cleaned {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(resolved, base)
		}
		base = filepath.Join(filepath.Base(dir), base)
		cleaned = dir
		dir = filepath.Dir(dir)
	}
	return filepath.Clean(path)
}

// ResolveForContainment is the exported form of resolveForContainment.
// Used by the serve-mode authoritative root system.
func ResolveForContainment(path string) string { return resolveForContainment(path) }

// IsContainedIn is the exported form of isContainedIn.
// Used by the serve-mode authoritative root system.
func IsContainedIn(root, resolved string) bool { return isContainedIn(root, resolved) }

// PathIsUnderLibraryRoot reports whether path is inside one of the registered
// library folders. Uses filepath.EvalSymlinks + filepath.Rel for symlink-safe,
// volume-aware containment — a symlink or junction under a library root that
// resolves outside it is caught. C:\Music2 is not inside C:\Music. Returns the
// matching root if contained, "" otherwise.
func PathIsUnderLibraryRoot(path string) string {
	if libDB == nil || strings.TrimSpace(path) == "" {
		return ""
	}
	resolved := resolveForContainment(path)
	rows, err := libDB.Query("SELECT path FROM library_folders")
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var root string
		if rows.Scan(&root) != nil {
			continue
		}
		rootResolved := resolveForContainment(root)
		if isContainedIn(rootResolved, resolved) {
			return root
		}
	}
	return ""
}

// PathIsUnderConfiguredRoot reports whether a path is inside a library root
// or the app's config directory. Symlink/junction-safe.
func PathIsUnderConfiguredRoot(path string) bool {
	if PathIsUnderLibraryRoot(path) != "" {
		return true
	}
	appDir, err := GetAppDir()
	if err != nil {
		return false
	}
	return isContainedIn(resolveForContainment(appDir), resolveForContainment(path))
}
