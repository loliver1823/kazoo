package backend

// Materializing a virtual album membership: the linked recording already
// lives on disk under another album, so "getting" it for this album is a
// local copy + retag — never a re-download.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"kazoo/backend/internal/taglib"
)

type AlbumRef struct {
	Album       string `json:"album"`
	AlbumArtist string `json:"albumArtist"`
	Year        int    `json:"year"`
	// ReleaseDate: the full date when known. The copy should carry the same
	// precision as its downloaded siblings, not be truncated to a year.
	ReleaseDate string `json:"releaseDate"`
	TrackNo     int    `json:"trackNo"`
	DiscNo      int    `json:"discNo"`
}

// ReleaseDateOrYear is the release date a materialized copy is named, filed
// and tagged with: the album's full date when known, else its year. A fresh
// download into the album passes the full date, so {date} in a folder or
// filename template must see the full date here too — not just the year.
func (r *AlbumRef) ReleaseDateOrYear() string {
	if d := strings.TrimSpace(r.ReleaseDate); d != "" {
		return d
	}
	if r.Year > 0 {
		return strconv.Itoa(r.Year)
	}
	return ""
}

// MaterializedFilename is the file name a materialized copy gets: exactly
// what BuildExpectedFilename gives a fresh download into this album (and
// the existence check before one), with the source file's own extension.
// The full release date is what makes {date} agree across the two paths.
func MaterializedFilename(src LibraryTrack, ref *AlbumRef, filenameFormat string, includeTrackNumber bool, totalDiscs int) string {
	name := BuildExpectedFilename(src.Title, src.Artist, ref.Album, ref.AlbumArtist, ref.ReleaseDateOrYear(),
		filenameFormat, "", "", includeTrackNumber && ref.TrackNo > 0, ref.TrackNo, ref.DiscNo,
		totalDiscs, true, src.ISRC)
	return strings.TrimSuffix(name, ".flac") + filepath.Ext(src.Path)
}

// GetAlbumRef looks up one virtual membership row.
func GetAlbumRef(albumID string, trackID int64) (*AlbumRef, error) {
	if libDB == nil {
		return nil, fmt.Errorf("library not initialized")
	}
	r := &AlbumRef{}
	err := libDB.QueryRow(
		"SELECT album, album_artist, year, COALESCE(release_date,''), track_no, disc_no FROM album_refs WHERE album_id=? AND track_id=?",
		albumID, trackID).Scan(&r.Album, &r.AlbumArtist, &r.Year, &r.ReleaseDate, &r.TrackNo, &r.DiscNo)
	if err != nil {
		return nil, fmt.Errorf("this track isn't linked into that album")
	}
	return r, nil
}

// MaterializeAlbumRef copies the linked track's file into the album's own
// folder, retags the copy with this album's identity, indexes it, and drops
// the link. fallbackDir is used when the album has no real files yet;
// downloadRoot registers that folder as a library root when needed.
func MaterializeAlbumRef(albumID string, trackID int64, fallbackDir, downloadRoot, filenameFormat string, includeTrackNumber bool) (string, error) {
	ref, err := GetAlbumRef(albumID, trackID)
	if err != nil {
		return "", err
	}
	srcRows, err := GetTracksByIDs([]int64{trackID})
	if err != nil || len(srcRows) == 0 {
		return "", fmt.Errorf("source track not found in library")
	}
	src := srcRows[0]
	if _, err := os.Stat(src.Path); err != nil {
		return "", fmt.Errorf("source file is missing: %s", src.Path)
	}

	// Destination folder: next to the album's real files when it has any,
	// else the folder a download into this album would have used.
	destDir := ""
	var sibling string
	if libDB.QueryRow("SELECT path FROM tracks WHERE album_id=? LIMIT 1", albumID).Scan(&sibling) == nil {
		destDir = filepath.Dir(sibling)
	} else {
		destDir = strings.TrimSpace(fallbackDir)
	}
	if destDir == "" {
		return "", fmt.Errorf("couldn't determine the album folder")
	}
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return "", err
	}

	// Prefer the full release date so the copy matches its siblings — in
	// the DATE tag and in the file name ({date}) alike.
	dateTag := ref.ReleaseDateOrYear()
	name := MaterializedFilename(src, ref, filenameFormat, includeTrackNumber, MaxDiscForAlbum(albumID))
	destPath := filepath.Join(destDir, name)
	if _, err := os.Stat(destPath); err == nil {
		return "", fmt.Errorf("a file named %q already exists in the album folder", name)
	}

	if err := copyFileContents(src.Path, destPath); err != nil {
		return "", err
	}

	// The copy's album identity must become THIS album, or the scanner
	// would file it straight back under the source album. Track/disc totals
	// belong to the source release — cleared rather than wrong. An empty
	// album artist is cleared too; the scanner then falls back to the
	// primary artist, matching how a fresh download would index.
	changes := map[string][]string{
		taglib.Album:       {ref.Album},
		taglib.AlbumArtist: {},
		"TRACKTOTAL":       {},
		"DISCTOTAL":        {},
		"TRACKNUMBER":      {},
		"DISCNUMBER":       {},
	}
	if ref.AlbumArtist != "" {
		changes[taglib.AlbumArtist] = []string{ref.AlbumArtist}
	}
	if ref.TrackNo > 0 {
		changes[taglib.TrackNumber] = []string{strconv.Itoa(ref.TrackNo)}
	}
	if ref.DiscNo > 0 {
		changes[taglib.DiscNumber] = []string{strconv.Itoa(ref.DiscNo)}
	}
	if dateTag != "" {
		changes[taglib.Date] = []string{dateTag}
	}
	if err := taglib.WriteTags(destPath, changes, 0); err != nil {
		os.Remove(destPath)
		return "", fmt.Errorf("failed to retag the copy: %w", err)
	}

	ImportDownloadedFile(downloadRoot, destPath)
	DeleteAlbumRef(albumID, trackID)
	Dbgf("materialized album ref: %s -> %s\n", src.Path, destPath)
	return destPath, nil
}

func copyFileContents(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}
