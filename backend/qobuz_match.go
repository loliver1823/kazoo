package backend

import (
	"math"
	"regexp"
	"sort"
	"strings"
)

// Choosing which Qobuz track to download for a Spotify track.
//
// A wrong pick files one recording under another's tags: a studio take as
// "Calling All Skeletons (Live)", or the live take on the studio album. The
// file is valid FLAC with correct-looking tags, so nothing downstream notices.
// Measured on the owner's library (2026-11-03): both directions happened,
// across nine Alkaline Trio albums. Every rule here therefore errs toward
// "not found" — the queue then asks the next source.

// normalizeISRC compares ISRCs as defined: 12 characters, case-insensitive,
// with the hyphens of the printed form ("US-SM1-08-01241") removed.
func normalizeISRC(s string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(s)))
}

// qobuzFullTitle is the title as Qobuz shows it. Qobuz keeps the version
// ("Live", "2016 Remaster") in its own field, so Title alone makes a live take
// and the studio original look identical.
func qobuzFullTitle(t QobuzTrack) string {
	title := strings.TrimSpace(t.Title)
	if v := strings.TrimSpace(t.Version); v != "" {
		title += " (" + v + ")"
	}
	return title
}

var reNonWord = regexp.MustCompile(`[^\p{L}\p{N}]+`)

// matchWords reduces a title or name to lower-case words, folding Unicode
// punctuation first (blink‐182, curly apostrophes).
func matchWords(s string) string {
	return strings.TrimSpace(reNonWord.ReplaceAllString(normalizeQobuzSearchValue(s), " "))
}

func containsWords(hay, needle string) bool {
	return hay != "" && needle != "" && strings.Contains(" "+hay+" ", " "+needle+" ")
}

// Album-level markers of a different recording. Tracks on "Agony & Irony
// (Past Live)" or "Goddamnit (Redux)" don't always say so in their titles.
var reAlbumVariantWords = regexp.MustCompile(`\b(live|unplugged|acoustic|redux|re ?recorded|remix(?:es|ed)?|demos?|instrumentals?|karaoke|orchestral|stripped|taylor s version)\b`)

func albumVariantSignature(album string) string {
	found := reAlbumVariantWords.FindAllString(matchWords(album), -1)
	if len(found) == 0 {
		return ""
	}
	canon := map[string]bool{}
	for _, w := range found {
		w = strings.ReplaceAll(w, " ", "")
		switch {
		case strings.HasPrefix(w, "remix"):
			w = "remix"
		case w == "demos":
			w = "demo"
		case w == "instrumentals":
			w = "instrumental"
		}
		canon[w] = true
	}
	out := make([]string, 0, len(canon))
	for w := range canon {
		out = append(out, w)
	}
	sort.Strings(out)
	return strings.Join(out, "|")
}

var reYearToken = regexp.MustCompile(`^(19|20)\d\d$`)

// leftoverIsVersionOnly reports whether `full` is `core` plus only version
// words ("remastered", "2016", "live", a feat clause). "Anthem Part Two" is
// not "Anthem": "part"/"two" are another song's words.
func leftoverIsVersionOnly(core, full string) bool {
	rest := strings.Replace(full, core, " ", 1)
	for _, tok := range strings.Fields(rest) {
		switch {
		case tok == "feat" || tok == "ft" || tok == "featuring":
			return true
		case versionCruftTokens[tok], reVariantWords.MatchString(tok), reYearToken.MatchString(tok):
		default:
			return false
		}
	}
	return true
}

func qobuzTitleMatches(spotifyTitle string, t QobuzTrack) bool {
	want := matchWords(spotifyTitle)
	if want == "" {
		return false
	}
	full := matchWords(qobuzFullTitle(t))
	if want == full || want == matchWords(t.Title) {
		return true
	}
	core := matchWords(stripVersionTail(spotifyTitle))
	if core == "" || core != matchWords(stripVersionTail(t.Title)) {
		return false
	}
	return leftoverIsVersionOnly(core, want) && leftoverIsVersionOnly(core, full)
}

// qobuzArtistMatches requires the requested primary artist (first of a
// ";"-separated list — the only artist separator) to appear as whole words in
// the candidate's performer or album artist, or the reverse.
func qobuzArtistMatches(t QobuzTrack, spotifyArtist string) bool {
	primary := spotifyArtist
	if i := strings.Index(primary, ";"); i >= 0 {
		primary = primary[:i]
	}
	needle := matchWords(primary)
	if needle == "" {
		return false
	}
	for _, name := range []string{t.Performer.Name, t.Album.Artist.Name} {
		hay := matchWords(name)
		if containsWords(hay, needle) || containsWords(needle, hay) {
			return true
		}
	}
	return false
}

// Words that mark a substitute product rather than the recording itself.
var qobuzSubstituteKeywords = []string{"karaoke", "instrumental", "cover", "tribute", "as made famous by", "in the style of", "lullaby", "8 bit", "8-bit", "16 bit", "16-bit", "chill"}

// qobuzSameRecording decides whether a text-search candidate (one whose ISRC
// differs from the requested one) is the requested recording.
func qobuzSameRecording(t QobuzTrack, title, artist, album string, expectedSec int) bool {
	if !qobuzTitleMatches(title, t) {
		return false
	}
	if variantSignature(title) != variantSignature(qobuzFullTitle(t)) {
		return false
	}
	if albumVariantSignature(album) != albumVariantSignature(t.Album.Title) {
		return false
	}
	if !qobuzArtistMatches(t, artist) {
		return false
	}
	reqText := strings.ToLower(title + " " + artist)
	candText := strings.ToLower(qobuzFullTitle(t) + " " + qobuzTrackDisplayArtist(t))
	for _, kw := range qobuzSubstituteKeywords {
		if strings.Contains(candText, kw) && !strings.Contains(reqText, kw) {
			return false
		}
	}
	if expectedSec > 0 && t.Duration > 0 && math.Abs(float64(t.Duration-expectedSec)) > RecordingDurationTolerance {
		return false
	}
	return true
}

// pickQobuzISRCMatch returns the candidate carrying exactly the requested
// ISRC. Qobuz search is full-text, so an ISRC query can return other tracks;
// those never count. Among several releases of the recording, the scorer's
// album and quality preferences decide.
func pickQobuzISRCMatch(items []QobuzTrack, isrc, title, artist, album string) *QobuzTrack {
	want := normalizeISRC(isrc)
	if want == "" {
		return nil
	}
	var best *QobuzTrack
	bestScore := 0
	for i := range items {
		if normalizeISRC(items[i].ISRC) != want {
			continue
		}
		s := scoreQobuzSearchCandidate(items[i], title, artist, album)
		if best == nil || s > bestScore {
			t := items[i]
			best, bestScore = &t, s
		}
	}
	return best
}

// pickQobuzTextMatch returns the best candidate that is the same recording,
// or nil. Without a title and artist there is nothing to verify against.
func pickQobuzTextMatch(items []QobuzTrack, title, artist, album string, expectedSec int) *QobuzTrack {
	if strings.TrimSpace(title) == "" || strings.TrimSpace(artist) == "" {
		return nil
	}
	var best *QobuzTrack
	bestScore := 0
	for i := range items {
		if !qobuzSameRecording(items[i], title, artist, album, expectedSec) {
			continue
		}
		s := scoreQobuzSearchCandidate(items[i], title, artist, album)
		if best == nil || s > bestScore {
			t := items[i]
			best, bestScore = &t, s
		}
	}
	return best
}

// Labels sell a clean edit beside the original, with the same title, length
// and often the same album name, so nothing above tells them apart. Only the
// explicit label does.

// pickUncensoredTwin returns the explicit copy of a track that isn't labelled
// explicit itself: the same recording on the same album (any edition). Another
// album isn't enough, because short generic titles ("Intro") repeat.
func pickUncensoredTwin(track QobuzTrack, items []QobuzTrack) *QobuzTrack {
	album := matchWords(stripVersionTail(track.Album.Title))
	if track.ParentalWarning || track.Duration <= 0 || album == "" {
		return nil
	}
	var twins []QobuzTrack
	for _, c := range items {
		if c.ParentalWarning && c.Duration > 0 && matchWords(stripVersionTail(c.Album.Title)) == album {
			twins = append(twins, c)
		}
	}
	return pickQobuzTextMatch(twins, qobuzFullTitle(track), qobuzPrimaryArtist(track), track.Album.Title, track.Duration)
}

// otherQobuzEditions returns the ids of the same recording on other releases:
// the same ISRC, length, quality and explicit label.
func otherQobuzEditions(track QobuzTrack, items []QobuzTrack) []int64 {
	isrc := normalizeISRC(track.ISRC)
	if isrc == "" || track.Duration <= 0 {
		return nil
	}
	var ids []int64
	for _, c := range items {
		if c.ID != track.ID && normalizeISRC(c.ISRC) == isrc && max(c.Duration-track.Duration, track.Duration-c.Duration) <= 1 &&
			c.MaximumBitDepth == track.MaximumBitDepth && c.MaximumSamplingRate == track.MaximumSamplingRate &&
			c.ParentalWarning == track.ParentalWarning && len(ids) < 3 {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

func qobuzPrimaryArtist(t QobuzTrack) string {
	if a := strings.TrimSpace(t.Performer.Name); a != "" {
		return a
	}
	return strings.TrimSpace(t.Album.Artist.Name)
}

// findUncensoredTwin looks the track up by name. A failed search keeps the
// track that was found.
func findUncensoredTwin(track QobuzTrack) *QobuzTrack {
	artist := qobuzPrimaryArtist(track)
	if track.ParentalWarning || track.Title == "" || artist == "" {
		return nil
	}
	items, err := searchQobuzTracksLimit(track.Title+" "+artist, 50)
	if err != nil {
		Dbgf("Explicit copy lookup failed: %v\n", err)
		return nil
	}
	return pickUncensoredTwin(track, items)
}
