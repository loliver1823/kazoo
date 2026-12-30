package backend

import "testing"

// The vocabulary the real audit downloads from MusicBrainz, trimmed to what
// these cases need. "trance" is deliberately present: it is a real genre, so
// the not-a-genre check must NOT be what catches it on a metalcore record.
var testVocab = func() map[string]bool {
	v := map[string]bool{}
	for _, g := range []string{
		"rock", "pop punk", "metalcore", "post-hardcore", "easycore",
		"trance", "dance", "alternative rock", "folk",
	} {
		v[normalizeMatch(g)] = true
	}
	return v
}()

func at(id int64, album, genre string) auditTrack {
	return auditTrack{
		id: id, path: "/m/" + album + "/" + string(rune('a'+id)) + ".flac",
		title: "t", artist: "A Day To Remember", album: album,
		albumKey: album, isrc: "ISRC", genre: genre,
	}
}

func issueFor(rows []GenreAuditRow, id int64) (string, string) {
	for _, r := range rows {
		if r.TrackID == id {
			return r.Issue, r.Proposed
		}
	}
	return "", ""
}

func TestClassifyFlagsMissingGenre(t *testing.T) {
	rows := classifyGenres([]auditTrack{at(1, "Homesick", "")}, testVocab)
	if got, _ := issueFor(rows, 1); got != GenreIssueMissing {
		t.Fatalf("issue = %q, want %q", got, GenreIssueMissing)
	}
}

func TestClassifyFlagsChartBookkeeping(t *testing.T) {
	// The real regression: free-tag-cloud values reached the genre field.
	// Non-genres are dropped and the genuine genre survives.
	tracks := []auditTrack{at(1, "Common Courtesy", "1-4 Wochen; Metalcore; Offizielle Charts; English")}
	rows := classifyGenres(tracks, testVocab)
	issue, proposed := issueFor(rows, 1)
	if issue != GenreIssueNotGenre {
		t.Fatalf("issue = %q, want %q", issue, GenreIssueNotGenre)
	}
	if proposed != "Metalcore" {
		t.Fatalf("proposed = %q, want only the real genre kept", proposed)
	}
}

func TestClassifyFlagsAlbumOutlier(t *testing.T) {
	// "Resentment" carried Rock; Trance while every sibling on the album
	// agreed on something else. Both values are real genres, so only the
	// disagreement with the album can catch this.
	album := "You're Welcome"
	tracks := []auditTrack{
		at(1, album, "Metalcore; Pop Punk; Rock"),
		at(2, album, "Metalcore; Pop Punk; Rock"),
		at(3, album, "Metalcore; Pop Punk; Rock"),
		at(4, album, "Rock; Trance"),
	}
	rows := classifyGenres(tracks, testVocab)
	issue, proposed := issueFor(rows, 4)
	if issue != GenreIssueOutlier {
		t.Fatalf("issue = %q, want %q", issue, GenreIssueOutlier)
	}
	if proposed != "Metalcore; Pop Punk; Rock" {
		t.Fatalf("proposed = %q, want the album's genre", proposed)
	}
	// The agreeing majority must not be flagged.
	for _, id := range []int64{1, 2, 3} {
		if got, _ := issueFor(rows, id); got != "" {
			t.Fatalf("track %d flagged %q, want clean", id, got)
		}
	}
}

func TestClassifyLeavesConsistentAlbumsAlone(t *testing.T) {
	album := "Homesick"
	var tracks []auditTrack
	for i := int64(1); i <= 5; i++ {
		tracks = append(tracks, at(i, album, "Metalcore; Pop Punk"))
	}
	if rows := classifyGenres(tracks, testVocab); len(rows) != 0 {
		t.Fatalf("flagged %d rows on a consistent album, want 0: %+v", len(rows), rows)
	}
}

func TestDominantAlbumGenreNeedsARealMajority(t *testing.T) {
	// Too small to draw a conclusion from.
	if got := dominantAlbumGenre([]string{"Rock", "Trance"}); got != "" {
		t.Fatalf("two tracks: got %q, want no verdict", got)
	}
	// A genuine split is not a majority — an album where everyone disagrees
	// must not have one track's genre imposed on the rest.
	if got := dominantAlbumGenre([]string{"Rock", "Trance", "Folk", "Dance"}); got != "" {
		t.Fatalf("even split: got %q, want no verdict", got)
	}
	if got := dominantAlbumGenre([]string{"Rock", "Rock", "Rock", "Trance"}); got != "Rock" {
		t.Fatalf("clear majority: got %q, want Rock", got)
	}
	// Exactly half is not a majority.
	if got := dominantAlbumGenre([]string{"Rock", "Rock", "Trance", "Trance"}); got != "" {
		t.Fatalf("tie: got %q, want no verdict", got)
	}
}

func TestOutlierCheckIsScopedToOneAlbum(t *testing.T) {
	// Two albums, each internally consistent. Neither may be judged against
	// the other, or every album whose genre differs would be "wrong".
	var tracks []auditTrack
	for i := int64(1); i <= 3; i++ {
		tracks = append(tracks, at(i, "Homesick", "Metalcore"))
	}
	for i := int64(4); i <= 6; i++ {
		tracks = append(tracks, at(i, "Trance Anthems", "Trance"))
	}
	if rows := classifyGenres(tracks, testVocab); len(rows) != 0 {
		t.Fatalf("flagged %d rows across separate albums, want 0: %+v", len(rows), rows)
	}
}

func TestClassifyWithoutVocabularySkipsTheNotGenreCheck(t *testing.T) {
	// If the genre list could not be downloaded, everything would be
	// "not a genre". Missing genres must still be reported; nothing else
	// may be condemned on no evidence.
	tracks := []auditTrack{
		at(1, "Common Courtesy", "1-4 Wochen; Metalcore"),
		at(2, "Common Courtesy", ""),
	}
	rows := classifyGenres(tracks, nil)
	if got, _ := issueFor(rows, 1); got != "" {
		t.Fatalf("track 1 flagged %q with no vocabulary, want clean", got)
	}
	if got, _ := issueFor(rows, 2); got != GenreIssueMissing {
		t.Fatalf("track 2 = %q, want %q", got, GenreIssueMissing)
	}
}

// fakeGenreServer mimics MusicBrainz: it caps every page at 100 entries no
// matter what limit is requested. That cap is what broke the first version
// of the pager, which advanced the offset by the size it asked for and so
// loaded 500 of 2177 genres — then reported Metalcore as "not a genre".
func fakeGenreServer(total, cap int) (func(offset, limit int) ([]string, int, bool), *int) {
	calls := 0
	return func(offset, limit int) ([]string, int, bool) {
		calls++
		if limit > cap {
			limit = cap
		}
		if offset >= total {
			return nil, total, true
		}
		end := offset + limit
		if end > total {
			end = total
		}
		names := make([]string, 0, end-offset)
		for i := offset; i < end; i++ {
			names = append(names, "genre-"+string(rune('a'+i%26))+string(rune('a'+(i/26)%26))+string(rune('a'+(i/676)%26)))
		}
		return names, total, true
	}, &calls
}

func TestCollectGenreVocabularyHandlesTheServersPageCap(t *testing.T) {
	fetch, calls := fakeGenreServer(2177, 100)
	vocab := collectGenreVocabulary(fetch)
	if vocab == nil {
		t.Fatal("vocabulary was rejected as incomplete despite a full load")
	}
	if len(vocab) != 2177 {
		t.Fatalf("loaded %d genres, want all 2177", len(vocab))
	}
	if *calls < 22 {
		t.Fatalf("made %d requests, want at least 22 for 2177 entries at 100/page", *calls)
	}
}

func TestCollectGenreVocabularyRefusesAPartialLoad(t *testing.T) {
	// The server dies partway through. Returning what loaded would make every
	// genre in the missing pages look invalid and get stripped from files.
	served := 0
	fetch := func(offset, limit int) ([]string, int, bool) {
		if served >= 300 {
			return nil, 0, false
		}
		names := make([]string, 0, limit)
		for i := 0; i < limit; i++ {
			names = append(names, "g"+string(rune('a'+(offset+i)%26))+string(rune('0'+(offset+i)/26%10)))
		}
		served += limit
		return names, 2177, true
	}
	if vocab := collectGenreVocabulary(fetch); vocab != nil {
		t.Fatalf("partial load returned %d genres, want nil so the check is skipped", len(vocab))
	}
}

func TestCollectGenreVocabularyRefusesATotallyFailedLoad(t *testing.T) {
	if vocab := collectGenreVocabulary(func(int, int) ([]string, int, bool) {
		return nil, 0, false
	}); vocab != nil {
		t.Fatalf("failed load returned %d genres, want nil", len(vocab))
	}
}

func TestClassifyToleratesRealPerTrackGenreDepth(t *testing.T) {
	// Alkaline Trio's "Damnesia": MusicBrainz tags several recordings
	// "Alternative Rock" where the rest of the album says "Rock". That is a
	// genuine difference in tagging depth, not a fault, and flagging it would
	// have overwritten five correct files with the album's coarser genre.
	album := "Damnesia"
	var tracks []auditTrack
	for i := int64(1); i <= 5; i++ {
		tracks = append(tracks, at(i, album, "Rock; Alternative Rock; Folk"))
	}
	for i := int64(6); i <= 12; i++ {
		tracks = append(tracks, at(i, album, "Rock; Folk"))
	}
	for _, r := range classifyGenres(tracks, testVocab) {
		if r.Issue == GenreIssueOutlier {
			t.Fatalf("track %d flagged as an outlier for a genre 5 tracks share", r.TrackID)
		}
	}
}

func TestOutlierNeedsAGenreNoOtherTrackHas(t *testing.T) {
	album := "You're Welcome"
	var tracks []auditTrack
	for i := int64(1); i <= 13; i++ {
		tracks = append(tracks, at(i, album, "Metalcore; Pop Punk; Rock"))
	}
	tracks = append(tracks, at(14, album, "Rock; Trance"))

	rows := classifyGenres(tracks, testVocab)
	if got, _ := issueFor(rows, 14); got != GenreIssueOutlier {
		t.Fatalf("the one Trance track = %q, want %q", got, GenreIssueOutlier)
	}
	for i := int64(1); i <= 13; i++ {
		if got, _ := issueFor(rows, i); got != "" {
			t.Fatalf("track %d flagged %q, want clean", i, got)
		}
	}
}

func TestOutlierNotFlaggedOnATinyAlbum(t *testing.T) {
	// Three tracks that all differ is a short EP, not an anomaly.
	tracks := []auditTrack{
		at(1, "EP", "Rock"),
		at(2, "EP", "Trance"),
		at(3, "EP", "Folk"),
	}
	for _, r := range classifyGenres(tracks, testVocab) {
		if r.Issue == GenreIssueOutlier {
			t.Fatalf("flagged an outlier on a %d-track release", 3)
		}
	}
}
