package backend

import (
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// openTestLibrary installs a fresh library database in a temporary
// directory as libDB. The home directory is redirected as well, so nothing
// reached through GetAppDir can touch the real ~/.spindle.
func openTestLibrary(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	prev := libDB
	libDB = nil
	dbPath := filepath.Join(t.TempDir(), "library.db")
	if err := initLibraryDBAt(dbPath); err != nil {
		t.Fatalf("initLibraryDBAt: %v", err)
	}
	t.Cleanup(func() {
		CloseLibraryDB()
		libDB = prev
	})
	return dbPath
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) sql.Result {
	t.Helper()
	r, err := db.Exec(q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return r
}

func mustCount(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// insertTrackSQL adds a track row with every text column the track
// readers scan populated.
const insertTrackSQL = `INSERT INTO tracks(path, title, artist, album_artist, album, album_id, genre, codec)
	VALUES(?, ?, 'Artist', 'Artist', 'Album', 'artist-album', '', 'flac')`

// insertTrackRow adds a bare track row plus one row in every table that
// depends on it, and returns its id.
func insertTrackRow(t *testing.T, path string, playlistID int64) int64 {
	t.Helper()
	r := mustExec(t, libDB, insertTrackSQL, path, filepath.Base(path))
	id, err := r.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, libDB, "INSERT INTO track_artists(track_id, name, role) VALUES(?, 'Artist', 'primary')", id)
	mustExec(t, libDB, "INSERT INTO playlist_tracks(playlist_id, track_id, position) VALUES(?, ?, 0)", playlistID, id)
	mustExec(t, libDB, "INSERT INTO album_refs(album_id, album, track_id) VALUES('other-album', 'Album', ?)", id)
	mustExec(t, libDB, "INSERT INTO track_match_overrides(spotify_id, track_id) VALUES(?, ?)", "sp-"+filepath.Base(path), id)
	mustExec(t, libDB, "INSERT INTO waveforms(track_id, mtime, ver, peaks) VALUES(?, 1, 2, '[0.5]')", id)
	return id
}

// dependentRows counts rows in every table that references a track id.
func dependentRows(t *testing.T, id int64) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, tbl := range []string{"track_artists", "playlist_tracks", "album_refs", "track_match_overrides", "waveforms"} {
		out[tbl] = mustCount(t, libDB, "SELECT COUNT(*) FROM "+tbl+" WHERE track_id = ?", id)
	}
	return out
}

func assertNoDependents(t *testing.T, id int64) {
	t.Helper()
	for tbl, n := range dependentRows(t, id) {
		if n != 0 {
			t.Errorf("track %d: %d stale rows left in %s", id, n, tbl)
		}
	}
}

func assertAllDependents(t *testing.T, id int64) {
	t.Helper()
	for tbl, n := range dependentRows(t, id) {
		if n != 1 {
			t.Errorf("track %d: %s has %d rows, want 1 (must be untouched)", id, tbl, n)
		}
	}
}

func assertForeignKeysConsistent(t *testing.T) {
	t.Helper()
	rows, err := libDB.Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		var tbl string
		var rowid sql.NullInt64
		var parent string
		var fkid int
		rows.Scan(&tbl, &rowid, &parent, &fkid)
		t.Fatalf("foreign_key_check: %s row %v references missing %s", tbl, rowid, parent)
	}
}

func newPlaylist(t *testing.T) int64 {
	t.Helper()
	id, err := CreatePlaylist(LocalPerson, "Test")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Every connection the pool opens must enforce foreign keys, or cascades
// silently stop working after a reconnect.
func TestLibraryForeignKeysOnEveryConnection(t *testing.T) {
	openTestLibrary(t)
	var fk int
	if err := libDB.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("libDB foreign_keys = %d (err %v), want 1", fk, err)
	}

	dsn, err := libraryDSN(filepath.Join(t.TempDir(), "pool.db"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(4)
	var conns []*sql.Conn
	for i := 0; i < 4; i++ {
		c, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	for i, c := range conns {
		var on int
		if err := c.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&on); err != nil || on != 1 {
			t.Errorf("connection %d: foreign_keys = %d (err %v), want 1", i, on, err)
		}
		c.Close()
	}

	if _, err := libraryDSN(`C:\a?b\library.db`); err == nil {
		t.Error("a path containing '?' must be rejected, not misparsed as DSN parameters")
	}
}

// RemoveLibraryFolder must delete exactly the folder's tracks and all of
// their dependent rows — never a sibling folder that shares a prefix or
// matches the folder name read as a LIKE pattern.
func TestRemoveLibraryFolderWildcardAndSiblingPaths(t *testing.T) {
	openTestLibrary(t)
	base := t.TempDir()
	root := filepath.Join(base, "Mu_ic 100%")
	pl := newPlaylist(t)

	inside := []string{
		filepath.Join(root, "a.flac"),
		filepath.Join(root, "Artist", "Album", "b.flac"),
	}
	outside := []string{
		filepath.Join(base, "MuXic 100%", "c.flac"),          // "_" read as a wildcard
		filepath.Join(base, "Mu_ic 100% extra", "d.flac"),    // "%" read as a wildcard
		filepath.Join(base, "Mu_ic 100%2", "e.flac"),         // sibling sharing the prefix
		filepath.Join(base, "Mu_ic 100%", "..", "f.flac"),    // lexically outside after cleaning
		filepath.Join(base, "Other", "Mu_ic 100%", "g.flac"), // same name, different parent
	}
	mustExec(t, libDB, "INSERT INTO library_folders(path, added_at) VALUES(?, 0)", root)
	var inIDs, outIDs []int64
	for _, p := range inside {
		inIDs = append(inIDs, insertTrackRow(t, p, pl))
	}
	for _, p := range outside {
		outIDs = append(outIDs, insertTrackRow(t, filepath.Clean(p), pl))
	}

	folders, err := GetLibraryFolders()
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 1 || folders[0].TrackCount != len(inside) {
		t.Fatalf("GetLibraryFolders = %+v, want one folder counting %d tracks", folders, len(inside))
	}

	n, err := RemoveLibraryFolder(root)
	if err != nil {
		t.Fatalf("RemoveLibraryFolder: %v", err)
	}
	if n != len(inside) {
		t.Fatalf("removed %d tracks, want %d", n, len(inside))
	}
	for _, id := range inIDs {
		if mustCount(t, libDB, "SELECT COUNT(*) FROM tracks WHERE id = ?", id) != 0 {
			t.Errorf("track %d inside the folder was not removed", id)
		}
		assertNoDependents(t, id)
	}
	for i, id := range outIDs {
		if mustCount(t, libDB, "SELECT COUNT(*) FROM tracks WHERE id = ?", id) != 1 {
			t.Errorf("track outside the folder was deleted: %s", outside[i])
		}
		assertAllDependents(t, id)
	}
	if c := mustCount(t, libDB, "SELECT COUNT(*) FROM library_folders"); c != 0 {
		t.Errorf("library_folders still has %d rows", c)
	}
	assertForeignKeysConsistent(t)
}

// Nested registrations (normally pruned, but possible in old databases):
// removing the inner root touches only its tracks; removing the outer root
// takes the inner registration with it instead of leaving an empty root.
func TestRemoveLibraryFolderNestedRoots(t *testing.T) {
	openTestLibrary(t)
	base := t.TempDir()
	outer := filepath.Join(base, "Music")
	inner := filepath.Join(outer, "Downloads")
	sibling := filepath.Join(base, "Music Downloads")
	for _, root := range []string{outer, inner} {
		mustExec(t, libDB, "INSERT INTO library_folders(path, added_at) VALUES(?, 0)", root)
	}
	pl := newPlaylist(t)
	outerTrack := insertTrackRow(t, filepath.Join(outer, "a.flac"), pl)
	innerTrack := insertTrackRow(t, filepath.Join(inner, "b.flac"), pl)
	siblingTrack := insertTrackRow(t, filepath.Join(sibling, "c.flac"), pl)

	if n, err := RemoveLibraryFolder(inner); err != nil || n != 1 {
		t.Fatalf("RemoveLibraryFolder(inner) = %d, %v; want 1", n, err)
	}
	assertNoDependents(t, innerTrack)
	assertAllDependents(t, outerTrack)
	assertAllDependents(t, siblingTrack)

	innerTrack = insertTrackRow(t, filepath.Join(inner, "b2.flac"), pl)
	mustExec(t, libDB, "INSERT INTO library_folders(path, added_at) VALUES(?, 0)", inner)
	if n, err := RemoveLibraryFolder(outer); err != nil || n != 2 {
		t.Fatalf("RemoveLibraryFolder(outer) = %d, %v; want 2", n, err)
	}
	assertNoDependents(t, outerTrack)
	assertNoDependents(t, innerTrack)
	assertAllDependents(t, siblingTrack)
	if c := mustCount(t, libDB, "SELECT COUNT(*) FROM library_folders"); c != 0 {
		t.Errorf("library_folders still has %d rows (the nested registration lingered)", c)
	}
	assertForeignKeysConsistent(t)
}

func TestRemoveLibraryFolderRejectsUnregisteredPath(t *testing.T) {
	openTestLibrary(t)
	base := t.TempDir()
	pl := newPlaylist(t)
	id := insertTrackRow(t, filepath.Join(base, "Music", "a.flac"), pl)
	if _, err := RemoveLibraryFolder(base); err == nil {
		t.Fatal("removing a folder that isn't registered must fail, not wipe what lies beneath it")
	}
	if mustCount(t, libDB, "SELECT COUNT(*) FROM tracks WHERE id = ?", id) != 1 {
		t.Fatal("track deleted by a rejected folder removal")
	}
}

func TestRemoveLibraryFolderMatchesRegisteredSpelling(t *testing.T) {
	if !pathCaseInsensitive {
		t.Skip("case-insensitive filesystems only")
	}
	openTestLibrary(t)
	root := filepath.Join(t.TempDir(), "Music")
	mustExec(t, libDB, "INSERT INTO library_folders(path, added_at) VALUES(?, 0)", root)
	pl := newPlaylist(t)
	id := insertTrackRow(t, filepath.Join(root, "a.flac"), pl)
	n, err := RemoveLibraryFolder(strings.ToUpper(root) + string(filepath.Separator))
	if err != nil || n != 1 {
		t.Fatalf("RemoveLibraryFolder(upper-case spelling) = %d, %v; want 1, nil", n, err)
	}
	assertNoDependents(t, id)
	if c := mustCount(t, libDB, "SELECT COUNT(*) FROM library_folders"); c != 0 {
		t.Errorf("library_folders still has %d rows", c)
	}
}

// A failure part-way through must leave the folder, its tracks and their
// dependent rows exactly as they were.
func TestRemoveLibraryFolderRollsBack(t *testing.T) {
	openTestLibrary(t)
	root := filepath.Join(t.TempDir(), "Music")
	mustExec(t, libDB, "INSERT INTO library_folders(path, added_at) VALUES(?, 0)", root)
	pl := newPlaylist(t)
	a := insertTrackRow(t, filepath.Join(root, "a.flac"), pl)
	b := insertTrackRow(t, filepath.Join(root, "b.flac"), pl)
	// The folder row is deleted after the tracks: failing it proves the
	// track deletions (and their cascades) are undone too.
	mustExec(t, libDB, `CREATE TRIGGER inject_fail BEFORE DELETE ON library_folders
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)

	if _, err := RemoveLibraryFolder(root); err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("RemoveLibraryFolder err = %v, want the injected failure", err)
	}
	for _, id := range []int64{a, b} {
		if mustCount(t, libDB, "SELECT COUNT(*) FROM tracks WHERE id = ?", id) != 1 {
			t.Errorf("track %d deleted despite rollback", id)
		}
		assertAllDependents(t, id)
	}
	if c := mustCount(t, libDB, "SELECT COUNT(*) FROM library_folders"); c != 1 {
		t.Errorf("library_folders has %d rows, want 1", c)
	}
}

// SQLite reuses the highest freed row id. A track added after a deletion
// must not inherit the deleted track's playlist entries, overrides, album
// links, artists or waveform.
func TestDeletedTrackIDReuseInheritsNothing(t *testing.T) {
	openTestLibrary(t)
	dir := filepath.Join(t.TempDir(), "Music")
	pl := newPlaylist(t)
	keep := insertTrackRow(t, filepath.Join(dir, "keep.flac"), pl)

	deleters := map[string]func(id int64) error{
		"DeleteLibraryTracks": func(id int64) error {
			_, err := DeleteLibraryTracks([]int64{id})
			return err
		},
		"RemoveMissingTracks": func(int64) error {
			_, err := RemoveMissingTracks()
			return err
		},
	}
	names := []string{"DeleteLibraryTracks", "RemoveMissingTracks"}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			// The file doesn't exist, so RemoveMissingTracks treats it as
			// gone; the kept track's file is created so it survives.
			os.MkdirAll(dir, 0o755)
			os.WriteFile(filepath.Join(dir, "keep.flac"), []byte("x"), 0o644)
			old := insertTrackRow(t, filepath.Join(dir, name+"-old.flac"), pl)
			if err := deleters[name](old); err != nil {
				t.Fatal(err)
			}
			assertNoDependents(t, old)
			r := mustExec(t, libDB, insertTrackSQL, filepath.Join(dir, name+"-new.flac"), "new")
			reused, _ := r.LastInsertId()
			if reused != old {
				t.Fatalf("test setup: expected SQLite to reuse id %d, got %d", old, reused)
			}
			assertNoDependents(t, reused)
			tracks, err := GetPlaylistTracks(LocalPerson, pl)
			if err != nil {
				t.Fatal(err)
			}
			for _, tr := range tracks {
				if tr.ID == reused {
					t.Fatalf("new track %d inherited the deleted track's playlist entry", reused)
				}
			}
			if id, ok := lookupTrackMatchOverride("sp-" + name + "-old.flac"); ok {
				t.Fatalf("override for the deleted track still resolves to %d", id)
			}
			mustExec(t, libDB, "DELETE FROM tracks WHERE id = ?", reused)
		})
	}
	assertAllDependents(t, keep)
	assertForeignKeysConsistent(t)
}

// legacySchema is the library schema as shipped before foreign keys were
// enforced (v1.2.x): dependent tables carry no references, album_refs
// predates release_date and waveforms predates ver.
const legacySchema = `
CREATE TABLE tracks (
	id INTEGER PRIMARY KEY, path TEXT UNIQUE NOT NULL,
	title TEXT, artist TEXT, album_artist TEXT, album TEXT, album_id TEXT, genre TEXT,
	year INTEGER DEFAULT 0, track_no INTEGER DEFAULT 0, disc_no INTEGER DEFAULT 0,
	duration INTEGER DEFAULT 0, bitrate INTEGER DEFAULT 0, sample_rate INTEGER DEFAULT 0,
	codec TEXT, size INTEGER DEFAULT 0, rating INTEGER DEFAULT 0, play_count INTEGER DEFAULT 0,
	date_added INTEGER DEFAULT 0, last_played INTEGER DEFAULT 0, mtime INTEGER DEFAULT 0
);
CREATE TABLE album_refs (
	album_id TEXT NOT NULL, album TEXT NOT NULL, album_artist TEXT DEFAULT '',
	year INTEGER DEFAULT 0, track_no INTEGER DEFAULT 0, disc_no INTEGER DEFAULT 0,
	track_id INTEGER NOT NULL, PRIMARY KEY(album_id, track_id)
);
CREATE TABLE track_artists (
	track_id INTEGER NOT NULL, name TEXT NOT NULL, role TEXT NOT NULL,
	FOREIGN KEY(track_id) REFERENCES tracks(id) ON DELETE CASCADE
);
CREATE TABLE library_folders (path TEXT PRIMARY KEY, added_at INTEGER DEFAULT 0);
CREATE TABLE playlists (id INTEGER PRIMARY KEY, name TEXT NOT NULL, created_at INTEGER DEFAULT 0);
CREATE TABLE playlist_tracks (playlist_id INTEGER NOT NULL, track_id INTEGER NOT NULL, position INTEGER DEFAULT 0);
CREATE TABLE synced_playlists (
	id INTEGER PRIMARY KEY, spotify_id TEXT UNIQUE NOT NULL, url TEXT NOT NULL,
	name TEXT DEFAULT '', owner TEXT DEFAULT '', cover TEXT DEFAULT '',
	total INTEGER DEFAULT 0, have_count INTEGER DEFAULT 0, last_synced INTEGER DEFAULT 0
);
CREATE TABLE track_match_overrides (spotify_id TEXT PRIMARY KEY, track_id INTEGER NOT NULL);
CREATE TABLE synced_playlist_tracks (
	playlist_id INTEGER NOT NULL, pos INTEGER NOT NULL,
	spotify_id TEXT, name TEXT, artists TEXT, album TEXT, duration_ms INTEGER DEFAULT 0,
	PRIMARY KEY(playlist_id, pos)
);
CREATE TABLE waveforms (track_id INTEGER PRIMARY KEY, mtime INTEGER NOT NULL, peaks TEXT NOT NULL);
CREATE INDEX idx_pt_playlist ON playlist_tracks(playlist_id);
CREATE INDEX idx_ar_track ON album_refs(track_id);
`

// Upgrading a pre-foreign-key library keeps every valid row, drops rows
// that already point at deleted tracks or playlists, installs cascading
// foreign keys, and is idempotent.
func TestIntegrityMigrationFromLegacySchema(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	dbPath := filepath.Join(t.TempDir(), "library.db")
	legacy, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	music := filepath.Join(t.TempDir(), "Music")
	sqlPath := func(name string) string {
		return "'" + strings.ReplaceAll(filepath.Join(music, name), "'", "''") + "'"
	}
	seed := legacySchema + `
	INSERT INTO tracks(id, path, title, rating) VALUES (1, ` + sqlPath("a.flac") + `, 'A', 5), (2, ` + sqlPath("b.flac") + `, 'B', 3);
	INSERT INTO track_artists VALUES (1, 'Chunk! No, Captain Chunk!', 'primary'), (2, 'B', 'primary'), (99, 'Ghost', 'primary');
	INSERT INTO playlists(id, name) VALUES (1, 'Mix');
	INSERT INTO playlist_tracks VALUES (1, 1, 0), (1, 2, 1), (1, 99, 2), (7, 1, 0);
	INSERT INTO album_refs(album_id, album, track_id) VALUES ('k1', 'Other', 2), ('k2', 'Gone', 99);
	INSERT INTO track_match_overrides VALUES ('sp1', 1), ('sp-ghost', 99);
	INSERT INTO synced_playlists(id, spotify_id, url) VALUES (1, 'P1', 'u');
	INSERT INTO synced_playlist_tracks(playlist_id, pos, spotify_id) VALUES (1, 0, 's0'), (1, 1, 's1'), (5, 0, 'orphan');
	INSERT INTO waveforms VALUES (1, 10, '[1]'), (99, 10, '[0]');
	PRAGMA user_version = 8;`
	if _, err := legacy.Exec(seed); err != nil {
		t.Fatalf("seed legacy db: %v", err)
	}
	legacy.Close()

	prev := libDB
	libDB = nil
	t.Cleanup(func() {
		CloseLibraryDB()
		libDB = prev
	})
	if err := initLibraryDBAt(dbPath); err != nil {
		t.Fatalf("open legacy library: %v", err)
	}

	check := func(stage string) {
		t.Helper()
		want := map[string]int{
			"tracks": 2, "track_artists": 2, "playlist_tracks": 2, "album_refs": 1,
			"track_match_overrides": 1, "synced_playlist_tracks": 2, "waveforms": 1,
		}
		for tbl, n := range want {
			if got := mustCount(t, libDB, "SELECT COUNT(*) FROM "+tbl); got != n {
				t.Errorf("%s: %s has %d rows, want %d", stage, tbl, got, n)
			}
		}
		var name string
		var rating int
		if err := libDB.QueryRow("SELECT t.title, t.rating FROM tracks t WHERE id = 1").Scan(&name, &rating); err != nil || name != "A" || rating != 5 {
			t.Errorf("%s: track 1 = %q/%d (%v), want A/5", stage, name, rating, err)
		}
		if got := mustCount(t, libDB, "SELECT COUNT(*) FROM track_artists WHERE name = 'Chunk! No, Captain Chunk!'"); got != 1 {
			t.Errorf("%s: artist credit lost or split (%d rows)", stage, got)
		}
		var uv int
		libDB.QueryRow("PRAGMA user_version").Scan(&uv)
		if uv != 8 {
			t.Errorf("%s: user_version = %d, want 8 (the tag schema version is not this migration's)", stage, uv)
		}
		if v := mustCount(t, libDB, "SELECT version FROM schema_versions WHERE component = 'integrity'"); v != integritySchemaVersion {
			t.Errorf("%s: integrity version = %d", stage, v)
		}
		for _, fk := range []struct{ table, parent string }{
			{"track_artists", "tracks"}, {"playlist_tracks", "tracks"}, {"playlist_tracks", "playlists"},
			{"album_refs", "tracks"}, {"track_match_overrides", "tracks"},
			{"synced_playlist_tracks", "synced_playlists"}, {"waveforms", "tracks"},
		} {
			if got := mustCount(t, libDB, "SELECT COUNT(*) FROM pragma_foreign_key_list(?) WHERE \"table\" = ? AND on_delete = 'CASCADE'", fk.table, fk.parent); got != 1 {
				t.Errorf("%s: %s lacks ON DELETE CASCADE to %s", stage, fk.table, fk.parent)
			}
		}
		assertForeignKeysConsistent(t)
	}
	check("first open")

	CloseLibraryDB()
	if err := initLibraryDBAt(dbPath); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	check("reopen")

	if _, err := DeleteLibraryTracks([]int64{1}); err != nil {
		t.Fatal(err)
	}
	assertNoDependents(t, 1)
	if got := mustCount(t, libDB, "SELECT COUNT(*) FROM playlist_tracks"); got != 1 {
		t.Errorf("playlist_tracks has %d rows after deleting track 1, want 1", got)
	}
	if err := DeletePlaylist(LocalPerson, 1); err != nil {
		t.Fatal(err)
	}
	if got := mustCount(t, libDB, "SELECT COUNT(*) FROM playlist_tracks"); got != 0 {
		t.Errorf("deleting the playlist left %d entries", got)
	}
	if err := RemoveSyncedPlaylist(LocalPerson, 1); err != nil {
		t.Fatal(err)
	}
	if got := mustCount(t, libDB, "SELECT COUNT(*) FROM synced_playlist_tracks"); got != 0 {
		t.Errorf("deleting the synced playlist left %d tracks", got)
	}
}

// A migration that can't establish consistent references must roll back
// completely and refuse to open, rather than leave a half-rebuilt schema.
func TestIntegrityMigrationRollsBackOnFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	dbPath := filepath.Join(t.TempDir(), "library.db")
	legacy, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// A NULL mtime can't be copied into the NOT NULL column of the
	// rebuilt table: the copy fails half-way through the migration.
	if _, err := legacy.Exec(legacySchema + `
	DROP TABLE waveforms;
	CREATE TABLE waveforms (track_id INTEGER, mtime INTEGER, peaks TEXT);
	INSERT INTO tracks(id, path) VALUES (1, 'a.flac');
	INSERT INTO playlists(id, name) VALUES (1, 'Mix');
	INSERT INTO playlist_tracks VALUES (1, 1, 0), (1, 42, 1);
	INSERT INTO waveforms VALUES (1, NULL, '[1]');`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	legacy.Close()

	prev := libDB
	libDB = nil
	t.Cleanup(func() {
		CloseLibraryDB()
		libDB = prev
	})
	if err := initLibraryDBAt(dbPath); err == nil {
		t.Fatal("open succeeded although the migration could not complete")
	}
	if libDB != nil {
		t.Fatal("libDB installed after a failed migration")
	}

	check, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	// The orphaned playlist entry (track 42) is still there: the cleanup
	// was rolled back with the rest of the migration.
	if n := mustCount(t, check, "SELECT COUNT(*) FROM playlist_tracks"); n != 2 {
		t.Errorf("playlist_tracks has %d rows after a rolled-back migration, want 2", n)
	}
	if n := mustCount(t, check, "SELECT COUNT(*) FROM pragma_foreign_key_list('playlist_tracks')"); n != 0 {
		t.Errorf("playlist_tracks was rebuilt despite the rollback")
	}
	var leftovers []string
	rows, err := check.Query("SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE '%!_new' ESCAPE '!'")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		rows.Scan(&n)
		leftovers = append(leftovers, n)
	}
	rows.Close()
	sort.Strings(leftovers)
	if len(leftovers) > 0 {
		t.Errorf("migration left temporary tables: %v", leftovers)
	}
	if n := mustCount(t, check, "SELECT COUNT(*) FROM sqlite_master WHERE name = 'schema_versions'"); n == 1 {
		if v := mustCount(t, check, "SELECT COUNT(*) FROM schema_versions WHERE component = 'integrity'"); v != 0 {
			t.Errorf("integrity version recorded for a failed migration")
		}
	}
}
