package backend

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"unicode"

	"kazoo/backend/internal/taglib"
)

// What kind of release something is: the headings of an artist page. Files
// carry it in their tags. Without a tag, and for releases found online, it is
// worked out here from the title, Spotify's type and the size of the release.

const (
	sectionAlbums       = "Albums"
	sectionEPs          = "EPs"
	sectionSingles      = "Singles"
	sectionDemos        = "Demos"
	sectionCompilations = "Compilations"
	sectionLive         = "Live"
	sectionRemixes      = "Remixes"
)

// sectionTags is the tag written for each section.
var sectionTags = map[string]string{
	sectionAlbums: "album", sectionEPs: "ep", sectionSingles: "single", sectionDemos: "demo",
	sectionCompilations: "compilation", sectionLive: "live", sectionRemixes: "remix",
}

// Spotify files live records, demos and remixes under album or single, so the
// title decides those. Words that are also ordinary titles only count in a
// phrase, in brackets or after a dash: "Live at Wembley" is a live album,
// "Live Forever" is not.
var (
	remixTitleRe       = regexp.MustCompile(`(?i)\bremix(es|ed)?\b|([(\[]| - )[^)\]]*\b(mix|rework|sped up|slowed)\b`)
	demoTitleRe        = regexp.MustCompile(`(?i)\bdemos?\b`)
	liveTitleRe        = regexp.MustCompile(`(?i)\blive (at|from|around)\b|\blive in \w|\blive on \w|\blive (&|and) (rare|loud|acoustic|unplugged)\b|([(\[]| - )[^)\]]*\blive\b|\bunplugged\b|\bsessions?\b`)
	liveSongRe         = regexp.MustCompile(`(?i)\blive in the moment\b|\blive (at|from|in|on) (my|your)\b`)
	endsLiveRe         = regexp.MustCompile(`(?i)(\S+)\s+live$`)
	compilationTitleRe = regexp.MustCompile(`(?i)\b(greatest|gold|super) ?hits\b|^hits$|\b(the|very) best of\b|\banthology\b|\brarities\b|\ba collection of\b|^the essential\b`)
	// Spotify files many a composer's own soundtrack under compilations.
	soundtrackTitleRe = regexp.MustCompile(`(?i)\bsoundtrack\b|\boriginal (motion picture |television |game |series )?score\b`)
	epTitleRe         = regexp.MustCompile(`(?i)\be\.?p\b\.?`)
)

// Before a final "live" these make it a verb: "The Way We Live".
var beforeLiveVerb = map[string]bool{"long": true, "to": true, "we": true, "i": true, "you": true, "they": true, "us": true,
	"let": true, "and": true, "both": true, "people": true, "must": true, "will": true, "where": true, "how": true}

// titleSection is the section a title gives away, or "".
func titleSection(title string) string {
	title = strings.TrimSpace(title)
	switch {
	case remixTitleRe.MatchString(title):
		return sectionRemixes
	case demoTitleRe.MatchString(title):
		return sectionDemos
	case liveTitleRe.MatchString(title) && !liveSongRe.MatchString(title):
		return sectionLive
	case compilationTitleRe.MatchString(title) && !strings.Contains(strings.ToLower(title), "best of luck"):
		return sectionCompilations
	}
	if m := endsLiveRe.FindStringSubmatch(title); m != nil {
		word := strings.TrimFunc(strings.ToLower(m[1]), func(r rune) bool { return !unicode.IsLetter(r) })
		if !beforeLiveVerb[word] {
			return sectionLive
		}
	}
	return ""
}

// titledAfterSong reports whether a release is named after a song on it.
func titledAfterSong(title string, songs []string) bool {
	key := recordingKey(title)
	for _, s := range songs {
		if key != "" && recordingKey(s) == key {
			return true
		}
	}
	return false
}

// onlineSection sorts a release found on Spotify, which calls some EPs
// singles. A real single with that many songs is named after one of them.
func onlineSection(title, spotifyType string, count int, songs []string) string {
	s := releaseSection(title, spotifyType, count, 0)
	if s == sectionSingles && count >= 4 && !titledAfterSong(title, songs) {
		return sectionEPs
	}
	return s
}

// releaseSection sorts a release by its title and Spotify type ("" when
// unknown) with its number of songs and length in seconds (0 when unknown).
func releaseSection(title, spotifyType string, songs, seconds int) string {
	if s := titleSection(title); s != "" {
		return s
	}
	switch strings.ToLower(spotifyType) {
	case "compilation":
		if soundtrackTitleRe.MatchString(title) {
			return sectionAlbums
		}
		return sectionCompilations
	case "ep":
		return sectionEPs
	case "album":
		return sectionAlbums
	case "single":
		return sectionSingles
	}
	switch {
	case epTitleRe.MatchString(title):
		return sectionEPs
	case songs >= 1 && songs <= 3 && seconds < 30*60:
		return sectionSingles
	case songs >= 4 && songs <= 6 && seconds > 0 && seconds < 30*60:
		return sectionEPs
	}
	return sectionAlbums
}

// TagReleaseType writes what kind of release a downloaded song is from, unless
// the file says so already.
func TagReleaseType(ctx context.Context, path, spotifyTrackID string) {
	if spotifyTrackID == "" {
		return
	}
	track, err := NewSpotifyMetadataClient().fetchTrack(ctx, spotifyTrackID)
	if err != nil || track.Album.Type == "" {
		return
	}
	tags, err := taglib.ReadTags(path)
	if err != nil || releaseBucket(tags) != "" {
		return
	}
	kind := sectionTags[onlineSection(track.Album.Name, track.Album.Type, len(track.Album.Songs), track.Album.Songs)]
	if err := taglib.WriteTags(path, map[string][]string{taglib.ReleaseType: {kind}}, 0); err != nil {
		Dbgf("Could not write the release type to %s: %v\n", path, err)
	}
}

// migrateReleaseTypes undoes what versions before 1.5.1 saved for files
// without a release type: they were all called albums.
func migrateReleaseTypes(db *sql.DB) error {
	var have int
	err := db.QueryRow("SELECT version FROM schema_versions WHERE component = 'release_types'").Scan(&have)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if have >= 1 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE tracks SET release_type = '' WHERE release_type = 'Albums'"); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT OR REPLACE INTO schema_versions(component, version) VALUES('release_types', 1)"); err != nil {
		return err
	}
	return tx.Commit()
}
