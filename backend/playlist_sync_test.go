package backend

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func snapshotRefs(prefix string, n int) []SpotifyTrackRef {
	refs := make([]SpotifyTrackRef, n)
	for i := range refs {
		refs[i] = SpotifyTrackRef{
			SpotifyID:   fmt.Sprintf("%s%d", prefix, i),
			Name:        fmt.Sprintf("Song %d", i),
			ArtistNames: []string{"Chunk! No, Captain Chunk!"},
			Album:       "Album",
			DurationMs:  1000,
		}
	}
	return refs
}

type storedSnapshot struct {
	name, url        string
	total, have      int
	lastSynced       int64
	synced           int
	trackSpotifyIDs  []string
	trackArtistsJSON []string
}

func loadStoredSnapshot(t *testing.T, spotifyID string) (storedSnapshot, bool) {
	t.Helper()
	var s storedSnapshot
	var id int64
	err := libDB.QueryRow(`SELECT id, name, url, total, have_count, last_synced, synced
		FROM synced_playlists WHERE spotify_id = ?`, spotifyID).
		Scan(&id, &s.name, &s.url, &s.total, &s.have, &s.lastSynced, &s.synced)
	if err != nil {
		return s, false
	}
	rows, err := libDB.Query("SELECT spotify_id, artists FROM synced_playlist_tracks WHERE playlist_id = ? ORDER BY pos", id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var sid, artists string
		if err := rows.Scan(&sid, &artists); err != nil {
			t.Fatal(err)
		}
		s.trackSpotifyIDs = append(s.trackSpotifyIDs, sid)
		s.trackArtistsJSON = append(s.trackArtistsJSON, artists)
	}
	return s, true
}

func TestPersistPlaylistSnapshotReplacesAtomically(t *testing.T) {
	openTestLibrary(t)
	first, err := persistPlaylistSnapshot(LocalPerson, "PL1", "https://open.spotify.com/playlist/PL1", "Old", "me", "", snapshotRefs("a", 3), 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == 0 || first.Total != 3 || first.HaveCount != 1 || !first.Synced {
		t.Fatalf("first snapshot = %+v", first)
	}
	// A browse-cache refresh with fewer tracks replaces the list entirely
	// and keeps the explicit pin.
	second, err := persistPlaylistSnapshot(LocalPerson, "PL1", "https://open.spotify.com/playlist/PL1", "New", "me", "", snapshotRefs("b", 2), 2, false)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.Total != 2 || second.HaveCount != 2 || !second.Synced {
		t.Fatalf("second snapshot = %+v", second)
	}
	got, ok := loadStoredSnapshot(t, "PL1")
	if !ok {
		t.Fatal("snapshot missing")
	}
	if got.name != "New" || got.total != 2 || got.have != 2 || got.synced != 1 ||
		!reflect.DeepEqual(got.trackSpotifyIDs, []string{"b0", "b1"}) {
		t.Fatalf("stored snapshot = %+v", got)
	}
	if got.trackArtistsJSON[0] != `["Chunk! No, Captain Chunk!"]` {
		t.Fatalf("artists stored as %s; the comma name must stay one artist", got.trackArtistsJSON[0])
	}
}

// Each injected failure must leave the previous snapshot — parent row,
// counts and track list — exactly as it was, and report an error instead
// of a playlist.
func TestPersistPlaylistSnapshotFailureKeepsPreviousSnapshot(t *testing.T) {
	cases := []struct {
		name   string
		inject string
		want   string
	}{
		{"parent upsert fails", `CREATE TRIGGER inject_fail BEFORE UPDATE ON synced_playlists
			BEGIN SELECT RAISE(ABORT, 'injected failure'); END`, "saving playlist"},
		{"child delete fails", `CREATE TRIGGER inject_fail BEFORE DELETE ON synced_playlist_tracks
			BEGIN SELECT RAISE(ABORT, 'injected failure'); END`, "replacing playlist tracks"},
		{"third child insert fails", `CREATE TRIGGER inject_fail BEFORE INSERT ON synced_playlist_tracks
			WHEN NEW.pos = 2 BEGIN SELECT RAISE(ABORT, 'injected failure'); END`, "saving playlist track 3"},
		// A deferred foreign-key violation passes every statement and only
		// surfaces at COMMIT: a real commit failure.
		{"commit fails", `CREATE TABLE guard_parent (id INTEGER PRIMARY KEY);
			CREATE TABLE guard (ref INTEGER REFERENCES guard_parent(id) DEFERRABLE INITIALLY DEFERRED);
			CREATE TRIGGER inject_fail AFTER INSERT ON synced_playlist_tracks
			BEGIN INSERT INTO guard(ref) VALUES (-1); END`, "committing playlist snapshot"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			openTestLibrary(t)
			if _, err := persistPlaylistSnapshot(LocalPerson, "PL1", "u1", "Old", "me", "", snapshotRefs("a", 3), 1, false); err != nil {
				t.Fatal(err)
			}
			before, _ := loadStoredSnapshot(t, "PL1")
			mustExec(t, libDB, tc.inject)

			got, err := persistPlaylistSnapshot(LocalPerson, "PL1", "u2", "New", "me", "", snapshotRefs("b", 4), 4, true)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one mentioning %q", err, tc.want)
			}
			if got != (SyncedPlaylist{}) {
				t.Fatalf("a failed save returned a playlist: %+v", got)
			}
			after, _ := loadStoredSnapshot(t, "PL1")
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("snapshot changed by a failed save:\nbefore %+v\nafter  %+v", before, after)
			}

			// The connection is clean afterwards (not stuck inside the
			// failed transaction): a later save succeeds and commits.
			mustExec(t, libDB, "DROP TRIGGER inject_fail")
			if _, err := persistPlaylistSnapshot(LocalPerson, "PL1", "u3", "Later", "me", "", snapshotRefs("c", 2), 0, false); err != nil {
				t.Fatalf("save after failure: %v", err)
			}
			later, _ := loadStoredSnapshot(t, "PL1")
			if later.name != "Later" || len(later.trackSpotifyIDs) != 2 {
				t.Fatalf("later snapshot = %+v", later)
			}
		})
	}
}

// A brand-new playlist whose first save fails must leave no parent row
// behind (previously the parent was committed before the tracks).
func TestPersistPlaylistSnapshotFailureLeavesNoNewParent(t *testing.T) {
	openTestLibrary(t)
	mustExec(t, libDB, `CREATE TRIGGER inject_fail BEFORE INSERT ON synced_playlist_tracks
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	if _, err := persistPlaylistSnapshot(LocalPerson, "PL9", "u", "Fresh", "me", "", snapshotRefs("a", 2), 0, true); err == nil {
		t.Fatal("expected an error")
	}
	if _, ok := loadStoredSnapshot(t, "PL9"); ok {
		t.Fatal("a failed first save left a playlist row behind")
	}
	if n := mustCount(t, libDB, "SELECT COUNT(*) FROM synced_playlist_tracks"); n != 0 {
		t.Fatalf("%d orphan track rows", n)
	}
}
