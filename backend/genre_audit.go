package backend

// Genre audit and repair.
//
// Genres arrive from MusicBrainz at download time, and older versions of that
// lookup wrote things a genre field should never hold: chart bookkeeping
// scraped from the free tag cloud ("1-4 Wochen", "Offizielle Charts",
// "English"), and genres borrowed from a same-titled record by a completely
// different artist. Fixing the lookup stops new files being wrong; it does
// nothing for the ones already on disk. This finds those and repairs them.
//
// Three signals, none of which needs a request per track:
//
//   missing        — no genre at all, usually a release group MusicBrainz
//                    never tagged (early records, live albums, B-sides)
//   not-a-genre    — a value outside MusicBrainz's controlled genre
//                    vocabulary, which is what chart bookkeeping looks like
//   album-outlier  — disagrees with the rest of its own album, which is what
//                    a genre borrowed from a stranger's record looks like
//
// Repair re-derives from MusicBrainz through the same path a download uses,
// so it inherits the release-group → recording → artist fallback. When
// MusicBrainz has nothing to say, an outlier still adopts its album's
// genre and a non-genre value is stripped rather than left in place.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"kazoo/backend/internal/taglib"
)

const (
	GenreIssueMissing  = "missing"
	GenreIssueNotGenre = "not-a-genre"
	GenreIssueOutlier  = "album-outlier"
)

// GenreAuditMode selects how much of the library to re-derive.
const (
	// GenreModeGaps repairs only what the local signals flag. No request is
	// made for a track that already looks fine.
	GenreModeGaps = "gaps"
	// GenreModeAll re-derives every track with an ISRC. Thorough, and costs
	// one MusicBrainz request per distinct ISRC — hours for a large library.
	GenreModeAll = "all"
)

type GenreAuditRow struct {
	TrackID     int64  `json:"trackId"`
	Path        string `json:"path"`
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	AlbumArtist string `json:"albumArtist"`
	Album       string `json:"album"`
	ISRC        string `json:"isrc"`
	Current     string `json:"current"`
	Proposed    string `json:"proposed"`
	Issue       string `json:"issue"`
}

type GenreAuditReport struct {
	Scanned  int             `json:"scanned"`
	Flagged  int             `json:"flagged"`
	Repaired int             `json:"repaired"`
	Cleared  int             `json:"cleared"`
	Unfixed  int             `json:"unfixed"`
	ByIssue  map[string]int  `json:"byIssue"`
	Rows     []GenreAuditRow `json:"rows"`
}

type auditTrack struct {
	id          int64
	path        string
	title       string
	artist      string
	albumArtist string
	album       string
	// albumKey groups by the album identity the library uses, so two albums
	// with the same title by different artists are not compared to each other.
	albumKey string
	isrc     string
	genre    string
}

// ---------------------------------------------------------------------------
// MusicBrainz controlled genre vocabulary

var (
	genreVocabOnce sync.Once
	genreVocab     map[string]bool
)

// musicBrainzGenreVocabulary is the full controlled list of genre names,
// folded for comparison. Anything outside it is not a genre — which is
// exactly how the chart-bookkeeping values are recognised. Fetched once;
// an empty result disables the not-a-genre check rather than condemning
// every value in the library.
func musicBrainzGenreVocabulary(client *http.Client) map[string]bool {
	genreVocabOnce.Do(func() {
		if cached := loadCachedGenreVocabulary(); cached != nil {
			genreVocab = cached
			Dbgf("genre audit: %d genres from cache\n", len(cached))
			return
		}
		genreVocab = collectGenreVocabulary(func(offset, limit int) ([]string, int, bool) {
			return fetchGenrePage(client, offset, limit)
		})
		if genreVocab != nil {
			saveCachedGenreVocabulary(genreVocab)
		}
	})
	return genreVocab
}

// fetchGenrePage reads one page of the controlled genre list. The whole list
// takes ~22 requests and MusicBrainz starts refusing partway through, so a
// 503 is retried rather than truncating the vocabulary.
func fetchGenrePage(client *http.Client, offset, limit int) ([]string, int, bool) {
	reqURL := fmt.Sprintf("%s/genre/all?fmt=json&limit=%d&offset=%d", musicBrainzAPIBase, limit, offset)
	for attempt := 0; attempt < musicBrainzRequestRetries; attempt++ {
		req, err := http.NewRequest(http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, 0, false
		}
		req.Header.Set("User-Agent", fmt.Sprintf("Kazoo Music Manager/%s ( https://github.com/loliver1823 )", AppVersion))
		req.Header.Set("Accept", "application/json")

		waitForMusicBrainzRequestSlot()
		resp, err := client.Do(req)
		if err != nil {
			time.Sleep(musicBrainzRequestRetryWait)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			if resp.StatusCode == http.StatusServiceUnavailable {
				noteMusicBrainzThrottle()
			}
			resp.Body.Close()
			time.Sleep(musicBrainzRequestRetryWait)
			continue
		}
		var parsed struct {
			Genres []struct {
				Name string `json:"name"`
			} `json:"genres"`
			Count int `json:"genre-count"`
		}
		decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&parsed)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, 0, false
		}
		names := make([]string, 0, len(parsed.Genres))
		for _, g := range parsed.Genres {
			names = append(names, g.Name)
		}
		return names, parsed.Count, true
	}
	return nil, 0, false
}

// The vocabulary changes about as often as MusicBrainz adds a genre, so it is
// cached rather than costing 22 requests on every audit.
const genreVocabCacheTTL = 30 * 24 * time.Hour

type genreVocabCache struct {
	FetchedAt time.Time `json:"fetchedAt"`
	Genres    []string  `json:"genres"`
}

func genreVocabCachePath() string {
	dir, err := GetAppDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "musicbrainz-genres.json")
}

func loadCachedGenreVocabulary() map[string]bool {
	path := genreVocabCachePath()
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cache genreVocabCache
	if json.Unmarshal(raw, &cache) != nil || len(cache.Genres) == 0 {
		return nil
	}
	if time.Since(cache.FetchedAt) > genreVocabCacheTTL {
		return nil
	}
	vocab := map[string]bool{}
	for _, g := range cache.Genres {
		if n := normalizeMatch(g); n != "" {
			vocab[n] = true
		}
	}
	return vocab
}

func saveCachedGenreVocabulary(vocab map[string]bool) {
	path := genreVocabCachePath()
	if path == "" {
		return
	}
	names := make([]string, 0, len(vocab))
	for g := range vocab {
		names = append(names, g)
	}
	sort.Strings(names)
	raw, err := json.Marshal(genreVocabCache{FetchedAt: time.Now(), Genres: names})
	if err == nil {
		_ = os.WriteFile(path, raw, 0644)
	}
}

// collectGenreVocabulary pages through the controlled genre list. fetch
// returns one page, the total count, and whether the call worked.
//
// MusicBrainz caps limit at 100 however much is asked for, so the offset has
// to advance by what actually came back — advancing by the requested page
// size samples a fraction of the vocabulary, and every genuine genre that
// fell in the gaps then reads as "not a genre" and gets stripped from a file.
// Returns nil unless the whole list loaded: a partial vocabulary is worse
// than none, because none simply disables the check.
func collectGenreVocabulary(fetch func(offset, limit int) ([]string, int, bool)) map[string]bool {
	const page = 100
	vocab := map[string]bool{}
	total := 0
	for offset := 0; offset < 100000; {
		names, count, ok := fetch(offset, page)
		if !ok || len(names) == 0 {
			break
		}
		for _, n := range names {
			if folded := normalizeMatch(n); folded != "" {
				vocab[folded] = true
			}
		}
		offset += len(names)
		total = count
		if count > 0 && offset >= count {
			break
		}
	}
	if total <= 0 || len(vocab) < total {
		Dbgf("genre audit: only %d of %d genres loaded, skipping the not-a-genre check\n", len(vocab), total)
		return nil
	}
	Dbgf("genre audit: loaded %d MusicBrainz genres\n", len(vocab))
	return vocab
}

// ---------------------------------------------------------------------------
// Classification

// dominantAlbumGenre is the genre most of an album agrees on. Requires a
// real majority on an album big enough for one to mean something, so a
// three-track EP where every track differs produces no verdict.
func dominantAlbumGenre(genres []string) string {
	counts := map[string]int{}
	total := 0
	for _, g := range genres {
		if g = strings.TrimSpace(g); g != "" {
			counts[g]++
			total++
		}
	}
	if total < 3 {
		return ""
	}
	best, bestN := "", 0
	for g, n := range counts {
		if n > bestN || (n == bestN && g < best) {
			best, bestN = g, n
		}
	}
	if bestN*2 > total {
		return best
	}
	return ""
}

// nonGenreValues returns the values in a genre field that are not genres.
func nonGenreValues(genre string, vocab map[string]bool) []string {
	if len(vocab) == 0 {
		return nil
	}
	var bad []string
	for _, part := range splitGenres(genre) {
		if !vocab[normalizeMatch(part)] {
			bad = append(bad, part)
		}
	}
	return bad
}

// keepOnlyGenres drops the values that are not genres, preserving order.
func keepOnlyGenres(genre string, vocab map[string]bool) string {
	if len(vocab) == 0 {
		return genre
	}
	var kept []string
	for _, part := range splitGenres(genre) {
		if vocab[normalizeMatch(part)] {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, GetSeparator())
}

// minOutlierAlbumTracks is how many genre-carrying tracks an album needs
// before one track standing alone means anything.
const minOutlierAlbumTracks = 4

// classifyGenres flags every track worth a second look. Pure: the caller
// supplies the vocabulary, so this is testable without a network.
func classifyGenres(tracks []auditTrack, vocab map[string]bool) []GenreAuditRow {
	// Per album: how many tracks carry each individual genre value, and the
	// genre the album mostly agrees on.
	tokenTracks := map[string]map[string]int{}
	byAlbum := map[string][]string{}
	for _, t := range tracks {
		if t.albumKey == "" || strings.TrimSpace(t.genre) == "" {
			continue
		}
		byAlbum[t.albumKey] = append(byAlbum[t.albumKey], t.genre)
		if tokenTracks[t.albumKey] == nil {
			tokenTracks[t.albumKey] = map[string]int{}
		}
		seen := map[string]bool{}
		for _, g := range splitGenres(t.genre) {
			if folded := normalizeMatch(g); folded != "" && !seen[folded] {
				seen[folded] = true
				tokenTracks[t.albumKey][folded]++
			}
		}
	}
	dominant := map[string]string{}
	for key, genres := range byAlbum {
		if d := dominantAlbumGenre(genres); d != "" {
			dominant[key] = d
		}
	}

	var rows []GenreAuditRow
	for _, t := range tracks {
		row := GenreAuditRow{
			TrackID: t.id, Path: t.path, Title: t.title,
			Artist: t.artist, AlbumArtist: t.albumArtist,
			Album: t.album, ISRC: t.isrc, Current: t.genre,
		}
		switch {
		case strings.TrimSpace(t.genre) == "":
			row.Issue = GenreIssueMissing
		case len(nonGenreValues(t.genre, vocab)) > 0:
			row.Issue = GenreIssueNotGenre
			row.Proposed = keepOnlyGenres(t.genre, vocab)
		case isAlbumOutlier(t, tokenTracks[t.albumKey], len(byAlbum[t.albumKey])):
			row.Issue = GenreIssueOutlier
			// Informational only. An album disagreeing is evidence that
			// something is odd, not evidence of what is right — see
			// RepairLibraryGenres, which will not write this.
			row.Proposed = dominant[t.albumKey]
		default:
			continue
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Issue != rows[j].Issue {
			return rows[i].Issue < rows[j].Issue
		}
		return rows[i].Path < rows[j].Path
	})
	return rows
}

// isAlbumOutlier reports whether a track carries a genre no other track on
// its album has. That is what a genre borrowed from a stranger's record
// looks like: "Trance" alone among thirteen metalcore tracks.
//
// Merely differing from the album is not enough. MusicBrainz genuinely tags
// recordings at different depths, so half an album listing "Alternative
// Rock" where the rest says "Rock" is a real difference, not a fault.
func isAlbumOutlier(t auditTrack, tokenCounts map[string]int, albumTracks int) bool {
	if albumTracks < minOutlierAlbumTracks || len(tokenCounts) == 0 {
		return false
	}
	for _, g := range splitGenres(t.genre) {
		if folded := normalizeMatch(g); folded != "" && tokenCounts[folded] == 1 {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Audit + repair

func loadAuditTracks() ([]auditTrack, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	rows, err := libDB.Query(`SELECT id, path, COALESCE(title,''), COALESCE(artist,''),
		COALESCE(album_artist,''), COALESCE(album,''), COALESCE(album_id,''),
		COALESCE(isrc,''), COALESCE(genre,'') FROM tracks ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []auditTrack
	for rows.Next() {
		var t auditTrack
		if err := rows.Scan(&t.id, &t.path, &t.title, &t.artist, &t.albumArtist,
			&t.album, &t.albumKey, &t.isrc, &t.genre); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// AuditLibraryGenres reports what is wrong without touching a file.
func AuditLibraryGenres() (GenreAuditReport, error) {
	report := GenreAuditReport{ByIssue: map[string]int{}}
	tracks, err := loadAuditTracks()
	if err != nil {
		return report, err
	}
	report.Scanned = len(tracks)

	client := &http.Client{Timeout: musicBrainzRequestTimeout}
	rows := classifyGenres(tracks, musicBrainzGenreVocabulary(client))
	report.Flagged = len(rows)
	for _, r := range rows {
		report.ByIssue[r.Issue]++
	}
	report.Rows = rows
	return report, nil
}

// RepairLibraryGenres re-derives genres and writes them back. Every write
// goes to the file first and the index second, so the tags on disk stay the
// source of truth. progress may be nil.
func RepairLibraryGenres(ctx context.Context, mode string, useSingleGenre bool, progress func(done, total int, note string)) (GenreAuditReport, error) {
	report := GenreAuditReport{ByIssue: map[string]int{}}
	tracks, err := loadAuditTracks()
	if err != nil {
		return report, err
	}
	report.Scanned = len(tracks)

	client := &http.Client{Timeout: musicBrainzRequestTimeout}
	vocab := musicBrainzGenreVocabulary(client)

	var work []GenreAuditRow
	if mode == GenreModeAll {
		for _, t := range tracks {
			work = append(work, GenreAuditRow{
				TrackID: t.id, Path: t.path, Title: t.title,
				Artist: t.artist, AlbumArtist: t.albumArtist,
				Album: t.album, ISRC: t.isrc,
				Current: t.genre, Issue: GenreModeAll,
			})
		}
	} else {
		work = classifyGenres(tracks, vocab)
	}
	report.Flagged = len(work)
	for _, r := range work {
		report.ByIssue[r.Issue]++
	}

	for i := range work {
		select {
		case <-ctx.Done():
			report.Rows = work[:i]
			return report, ctx.Err()
		default:
		}
		row := &work[i]
		if progress != nil {
			progress(i, len(work), row.Title)
		}

		// MusicBrainz first — it is the same path a download takes, so a
		// repaired file ends up tagged exactly as a fresh download would be.
		fresh := ""
		if row.ISRC != "" {
			if meta, err := FetchMusicBrainzMetadata(row.ISRC, row.Title, row.Artist, row.Album, useSingleGenre, true); err == nil {
				fresh = strings.TrimSpace(meta.Genre)
			}
		}
		// No ISRC at all, or nothing on the recording. A track that was
		// imported rather than downloaded usually has no ISRC — 82% of the
		// ones still wearing a streaming service's shelf label here — and
		// for those the artist is the only handle left. Not for outliers:
		// an artist's genres are broader than a track's, so adopting them
		// over a specific value that merely looks odd is a downgrade.
		if fresh == "" && row.Issue != GenreIssueOutlier {
			// Track artist first, album artist second. Not a nicety: only ";"
			// splits an artist field — a comma is part of the name, or
			// "Chunk! No, Captain Chunk!" becomes two artists — so a track
			// imported with comma-separated credits arrives as one
			// unsearchable string ("Bring Me the Horizon, JJ Peters"). The
			// album artist is the clean handle in exactly that case.
			for _, name := range []string{row.Artist, row.AlbumArtist} {
				if strings.TrimSpace(name) == "" {
					continue
				}
				if fresh = strings.TrimSpace(ArtistGenresByName(name, useSingleGenre)); fresh != "" {
					break
				}
			}
		}
		if fresh == "" && row.Issue == GenreIssueNotGenre {
			// Nothing from MusicBrainz, but dropping a value that is not a
			// genre is safe on its own evidence. An outlier is not: the
			// album disagreeing does not establish what the track should be,
			// and imposing the album's genre would flatten the per-track
			// differences MusicBrainz records on purpose. Missing stays
			// missing rather than being guessed at.
			fresh = strings.TrimSpace(row.Proposed)
		}
		if fresh == "" || fresh == row.Current {
			report.Unfixed++
			row.Proposed = ""
			continue
		}

		row.Proposed = fresh
		if err := writeGenreTag(row.Path, fresh); err != nil {
			Dbgf("genre repair: %s: %v\n", row.Path, err)
			report.Unfixed++
			continue
		}
		if strings.TrimSpace(row.Current) == "" {
			report.Repaired++
		} else {
			report.Cleared++
		}
	}

	if progress != nil {
		progress(len(work), len(work), "")
	}
	report.Rows = work
	return report, nil
}

// ReconcileGenresByISRC makes every copy of a recording agree.
//
// The same ISRC can sit on five albums — a single, the album, a deluxe
// edition, a live record. The audit is album-scoped, so it flags the copy
// whose album has enough siblings to expose it and leaves the other four
// alone. Fixing one in five is not a fix.
//
// A majority vote is exactly wrong here: the four unflagged copies of
// "Resentment" all carried the same bad genre and would have outvoted the
// repaired one. So a disagreeing group is re-derived from MusicBrainz once
// and the answer applied to every copy. One request per disagreement, not
// per track, and no answer means nothing is touched.
func ReconcileGenresByISRC(ctx context.Context, useSingleGenre bool, progress func(done, total int, note string)) (int, error) {
	tracks, err := loadAuditTracks()
	if err != nil {
		return 0, err
	}
	groups := map[string][]auditTrack{}
	for _, t := range tracks {
		if isrc := strings.TrimSpace(t.isrc); isrc != "" {
			groups[isrc] = append(groups[isrc], t)
		}
	}

	var split [][]auditTrack
	for _, group := range groups {
		if len(group) < 2 {
			continue
		}
		first := group[0].genre
		for _, t := range group[1:] {
			if t.genre != first {
				split = append(split, group)
				break
			}
		}
	}
	// Stable order so a re-run does the same work in the same sequence.
	sort.SliceStable(split, func(i, j int) bool { return split[i][0].isrc < split[j][0].isrc })

	fixed := 0
	for i, group := range split {
		select {
		case <-ctx.Done():
			return fixed, ctx.Err()
		default:
		}
		if progress != nil {
			progress(i, len(split), group[0].title)
		}
		meta, err := FetchMusicBrainzMetadata(group[0].isrc, group[0].title, group[0].artist, group[0].album, useSingleGenre, true)
		if err != nil {
			continue
		}
		genre := strings.TrimSpace(meta.Genre)
		if genre == "" {
			continue
		}
		for _, t := range group {
			if t.genre == genre {
				continue
			}
			if err := writeGenreTag(t.path, genre); err != nil {
				Dbgf("genre reconcile: %s: %v\n", t.path, err)
				continue
			}
			fixed++
		}
	}
	if progress != nil {
		progress(len(split), len(split), "")
	}
	Dbgf("genre reconcile: %d copies brought into line across %d recordings\n", fixed, len(split))
	return fixed, nil
}

// writeGenreTag writes one value per genre, which is how Vorbis comments
// carry a list and how a fresh download tags the field. Writing the joined
// string as a single value would round-trip but reads as one long genre
// anywhere the file is opened outside this app.
func writeGenreTag(path, genre string) error {
	values := splitGenres(genre)
	if len(values) == 0 {
		values = []string{}
	}
	if err := taglib.WriteTags(path, map[string][]string{taglib.Genre: values}, 0); err != nil {
		return err
	}
	return ReindexFile(path)
}

// GenreRepairETA is how long a full re-derive would take, for a UI that has
// to warn before starting one: MusicBrainz allows roughly one request per
// second and a repair costs one per distinct ISRC.
func GenreRepairETA(trackCount int) time.Duration {
	return time.Duration(trackCount) * musicBrainzMinRequestInterval
}
