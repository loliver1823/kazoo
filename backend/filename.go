package backend

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

func ApplyExtraFilenameTokens(template, artists string, totalTracks, totalDiscs int) string {
	template = strings.ReplaceAll(template, "{track_number}", "{track}")
	template = strings.ReplaceAll(template, "{disc_number}", "{disc}")
	template = strings.ReplaceAll(template, "{artists}", SanitizeOptionalFilename(artists))
	if totalTracks > 0 {
		template = strings.ReplaceAll(template, "{total_tracks}", fmt.Sprintf("%d", totalTracks))
	} else {
		template = strings.ReplaceAll(template, "{total_tracks}", "")
	}
	if totalDiscs > 0 {
		template = strings.ReplaceAll(template, "{total_discs}", fmt.Sprintf("%d", totalDiscs))
	} else {
		template = strings.ReplaceAll(template, "{total_discs}", "")
	}
	return template
}

func ApplyFilenameContextTokens(template, category, playlist, creator, upc string) string {
	template = strings.ReplaceAll(template, "{category}", SanitizeOptionalFilename(category))
	template = strings.ReplaceAll(template, "{creator}", SanitizeOptionalFilename(creator))
	template = strings.ReplaceAll(template, "{upc}", SanitizeOptionalFilename(upc))
	return template
}

// showDiscNumber decides whether a disc belongs in the filename.
//
// A disc number is only information when there is more than one disc: every
// single-disc album is disc 1, and prefixing all of them with "1-" is noise.
// But disc 1 OF THREE does belong there, so the count is what decides, not
// the number. When the count is unknown, a disc above the first is still
// worth showing — that much is unambiguous on its own.
func showDiscNumber(discNumber, totalDiscs int) bool {
	if discNumber <= 0 {
		return false
	}
	if totalDiscs > 0 {
		return totalDiscs > 1
	}
	return discNumber > 1
}

// dropToken removes a template token along with whatever separator trails it,
// so a blank disc leaves "05. Title" and not "-05. Title".
func dropToken(template, token string) string {
	quoted := regexp.QuoteMeta(token)
	for _, pattern := range []string{
		quoted + `\s*[-–—.]\s*`, // "{disc}-", "{disc}. ", "{disc} — "
		quoted + `\s+`,
		quoted,
	} {
		template = regexp.MustCompile(pattern).ReplaceAllString(template, "")
	}
	return template
}

func buildFormattedFilenameBase(trackName, artistName, albumName, albumArtist, releaseDate, filenameFormat, playlistName, playlistOwner, isrc string, includeTrackNumber bool, position, discNumber, totalDiscs int, useAlbumTrackNumber bool) string {
	safeTitle := SanitizeFilename(trackName)
	safeArtist := SanitizeFilename(artistName)
	safeAlbum := SanitizeFilename(albumName)
	safeAlbumArtist := SanitizeFilename(albumArtist)
	safeISRC := SanitizeOptionalFilename(isrc)

	safePlaylist := SanitizeFilename(playlistName)
	safeCreator := SanitizeFilename(playlistOwner)

	year := ""
	if len(releaseDate) >= 4 {
		year = releaseDate[:4]
	}

	var filename string

	if strings.Contains(filenameFormat, "{") {
		filename = filenameFormat
		filename = strings.ReplaceAll(filename, "{title}", safeTitle)
		filename = strings.ReplaceAll(filename, "{artist}", safeArtist)
		filename = strings.ReplaceAll(filename, "{album}", safeAlbum)
		filename = strings.ReplaceAll(filename, "{album_artist}", safeAlbumArtist)
		filename = strings.ReplaceAll(filename, "{year}", year)
		filename = strings.ReplaceAll(filename, "{date}", SanitizeFilename(releaseDate))
		filename = strings.ReplaceAll(filename, "{playlist}", safePlaylist)
		filename = strings.ReplaceAll(filename, "{creator}", safeCreator)
		filename = strings.ReplaceAll(filename, "{isrc}", safeISRC)

		if showDiscNumber(discNumber, totalDiscs) {
			filename = strings.ReplaceAll(filename, "{disc}", fmt.Sprintf("%d", discNumber))
		} else {
			filename = dropToken(filename, "{disc}")
		}

		if position > 0 {
			filename = strings.ReplaceAll(filename, "{track}", fmt.Sprintf("%02d", position))
		} else {
			filename = dropToken(filename, "{track}")
		}
	} else {

		switch filenameFormat {
		case "artist-title":
			filename = fmt.Sprintf("%s - %s", safeArtist, safeTitle)
		case "title":
			filename = safeTitle
		default:
			filename = fmt.Sprintf("%s - %s", safeTitle, safeArtist)
		}

		if includeTrackNumber && position > 0 {
			filename = fmt.Sprintf("%02d. %s", position, filename)
		}
	}

	return filename
}

// buildSourceFilename names a track as a source downloader writes it. It
// renders through buildFormattedFilenameBase, the same renderer as
// BuildExpectedFilename, so the downloaded file lands exactly where the
// existence check looks, and {disc} follows the disc-count rule (shown only
// on multi-disc releases). The per-source builders used to render {disc}
// whenever a disc number existed, naming single-disc tracks "1-01. Title".
// Playlist tokens are filled before the sources run (App.downloadFromSource).
func buildSourceFilename(title, artist, album, albumArtist, releaseDate string, trackNumber, discNumber, totalDiscs int, format string, includeTrackNumber bool, position int, useAlbumTrackNumber bool, isrc string) string {
	numberToUse := position
	if useAlbumTrackNumber && trackNumber > 0 {
		numberToUse = trackNumber
	}
	return buildFormattedFilenameBase(title, artist, album, albumArtist, releaseDate, format, "", "", isrc, includeTrackNumber, numberToUse, discNumber, totalDiscs, useAlbumTrackNumber) + ".flac"
}

func BuildExpectedFilename(trackName, artistName, albumName, albumArtist, releaseDate, filenameFormat, playlistName, playlistOwner string, includeTrackNumber bool, position, discNumber, totalDiscs int, useAlbumTrackNumber bool, extra ...string) string {
	isrc := ""
	if len(extra) > 0 {
		isrc = extra[0]
	}

	return buildFormattedFilenameBase(trackName, artistName, albumName, albumArtist, releaseDate, filenameFormat, playlistName, playlistOwner, isrc, includeTrackNumber, position, discNumber, totalDiscs, useAlbumTrackNumber) + ".flac"
}

// BuildExpectedFilenameBase is BuildExpectedFilename without the extension,
// for callers that supply their own (the organizer keeps whatever the file
// already is rather than assuming FLAC).
func BuildExpectedFilenameBase(trackName, artistName, albumName, albumArtist, releaseDate, filenameFormat, isrc string, includeTrackNumber bool, position, discNumber, totalDiscs int) string {
	return buildFormattedFilenameBase(trackName, artistName, albumName, albumArtist, releaseDate,
		filenameFormat, "", "", isrc, includeTrackNumber, position, discNumber, totalDiscs, true)
}

func ResolveOutputPathForDownload(path string, redownloadWithSuffix bool) (string, bool) {
	if !redownloadWithSuffix {
		if info, err := os.Stat(path); err == nil && info.Size() > 0 {
			return path, true
		}
		return path, false
	}

	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		return path, false
	}

	ext := filepath.Ext(path)
	base := strings.TrimSuffix(path, ext)

	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s_%02d%s", base, i, ext)
		if info, err := os.Stat(candidate); err != nil || info.Size() == 0 {
			return candidate, false
		}
	}
}

func mustFileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func SanitizeFilename(name string) string {

	sanitized := strings.ReplaceAll(name, "/", " ")

	re := regexp.MustCompile(`[<>:"\\|?*]`)
	sanitized = re.ReplaceAllString(sanitized, " ")

	var result strings.Builder
	for _, r := range sanitized {

		if r < 0x20 && r != 0x09 && r != 0x0A && r != 0x0D {
			continue
		}
		if r == 0x7F {
			continue
		}

		if unicode.IsControl(r) && r != 0x09 && r != 0x0A && r != 0x0D {
			continue
		}

		result.WriteRune(r)
	}

	sanitized = result.String()
	sanitized = strings.TrimSpace(sanitized)

	sanitized = strings.Trim(sanitized, ". ")

	re = regexp.MustCompile(`\s+`)
	sanitized = re.ReplaceAllString(sanitized, " ")

	re = regexp.MustCompile(`_+`)
	sanitized = re.ReplaceAllString(sanitized, "_")

	sanitized = strings.Trim(sanitized, "_ ")

	if sanitized == "" {
		return "Unknown"
	}

	if !utf8.ValidString(sanitized) {

		sanitized = strings.ToValidUTF8(sanitized, "_")
	}

	return sanitized
}

// GetFirstArtist returns the primary (first) credited artist of a
// serialized artist field, for "use first artist only" and for folders.
// Only ";" separates artists (SplitArtistField): "Chunk! No, Captain Chunk!",
// "Simon & Garfunkel" and "AC/DC" are each one artist and come back whole.
func GetFirstArtist(artistString string) string {
	if parts := SplitArtistField(artistString); len(parts) > 0 {
		return parts[0]
	}
	return strings.TrimSpace(artistString)
}

func NormalizePath(folderPath string) string {
	return strings.ReplaceAll(folderPath, "/", string(filepath.Separator))
}

func GetSeparator() string {
	settings, err := LoadConfigSettings()
	if err != nil || settings == nil {
		return "; "
	}

	if sep, ok := settings["separator"].(string); ok {
		if sep == "comma" {
			return ", "
		}
		if sep == "semicolon" {
			return "; "
		}
	}
	return "; "
}

// SanitizeFolderPath makes every folder name in a path safe to create while
// leaving the path's anchor alone. The volume (C:, \\server\share,
// \\?\C:, \\?\UNC\server\share, \\.\device) and a leading separator are
// kept verbatim; only the relative components after them are sanitized.
// Empty and "." components (doubled or trailing separators) carry no name
// and are dropped rather than turned into "Unknown" folders; ".." is still
// sanitized like any other name, so it can never climb out of the anchor.
func SanitizeFolderPath(folderPath string) string {
	sep := string(filepath.Separator)
	normalizedPath := folderPath
	if filepath.Separator != '/' {
		normalizedPath = strings.ReplaceAll(folderPath, "/", sep)
	}

	volume := filepath.VolumeName(normalizedPath)
	rest := normalizedPath[len(volume):]

	var b strings.Builder
	b.WriteString(volume)
	if strings.HasPrefix(rest, sep) {
		b.WriteString(sep) // absolute: C:\..., \\server\share\..., /...
	}

	first := true
	for _, part := range strings.Split(rest, sep) {
		if part == "" || part == "." {
			continue
		}
		if !first {
			b.WriteString(sep)
		}
		b.WriteString(sanitizeFolderName(part))
		first = false
	}

	if b.Len() == 0 && folderPath != "" {
		return "." // only "." / separators: the current directory, as Clean says
	}
	return b.String()
}

func sanitizeFolderName(name string) string { return SanitizeFilename(name) }

func sanitizeFilename(name string) string {
	return SanitizeFilename(name)
}

func SanitizeOptionalFilename(name string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	return SanitizeFilename(name)
}
