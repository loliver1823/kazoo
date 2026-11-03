package main

// Library folder organizer: moves every track into the folder the current
// folder template says it belongs in — the same renderer downloads use, so
// organizing and downloading always agree. Files nested deeper than the
// template (disc subfolders like "Disc 1 - ...") keep their substructure
// under the normalized album folder.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kazoo/backend"
)

type OrganizeResult struct {
	Moved   int      `json:"moved"`
	Skipped int      `json:"skipped"` // already in the right place
	Deep    int      `json:"deep"`    // kept a disc-subfolder substructure
	Errors  []string `json:"errors,omitempty"`
}

// libraryRootFor returns the registered library root containing path ("" if
// none). Longest match wins so nested roots resolve to the closest one.
// Containment is cleaned and volume-aware (backend.PathWithin), so a sibling
// root that merely shares a prefix (C:\Music2 for C:\Music) never claims a
// track, and a root never "contains" itself.
func libraryRootFor(roots []string, path string) string {
	best := ""
	for _, r := range roots {
		if strings.TrimSpace(r) == "" {
			continue
		}
		if !backend.PathWithin(r, path) || backend.PathWithin(path, r) {
			continue
		}
		if best == "" || len(filepath.Clean(r)) > len(filepath.Clean(best)) {
			best = r
		}
	}
	return best
}

// OrganizeLibraryFolders files every library track into its template folder.
// Rows are re-pointed in place (ratings/play counts survive), lyric sidecars
// ride along, album art follows when a folder empties, and emptied folders
// are removed.
func (a *App) OrganizeLibraryFolders() (OrganizeResult, error) {
	tracks, err := backend.TracksForOrganize()
	if err != nil {
		return OrganizeResult{}, err
	}
	return a.organizeRows(tracks)
}

// PreviewLibraryOrganize reports what a full organize would rename, without
// touching anything. Renaming thousands of files off a template is not
// something to find out about afterwards.
func (a *App) PreviewLibraryOrganize(limit int) ([]string, error) {
	tracks, err := backend.TracksForOrganize()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 40
	}
	rs := a.loadRunnerSettings()
	out := []string{}
	for _, t := range tracks {
		oldBase := filepath.Base(t.Path)
		newBase := renamedBase(rs, t, filepath.Ext(t.Path))
		if oldBase == newBase {
			continue
		}
		out = append(out, oldBase+"  ->  "+newBase)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// organizeTrackIDs re-files just the given tracks — the auto-trigger after
// metadata edits, so a renamed album's files follow it immediately.
func (a *App) organizeTrackIDs(ids []int64) {
	rows, err := backend.TracksForOrganizeByIDs(ids)
	if err != nil || len(rows) == 0 {
		return
	}
	if _, err := a.organizeRows(rows); err != nil {
		backend.Dbgf("auto-organize failed: %v\n", err)
	}
}

// renamedBase renders a track's file name from the current filename template,
// keeping the extension it already has. Falls back to the existing name when
// the template yields nothing usable — an unnamed file is worse than an
// inconsistently named one.
func renamedBase(rs runnerSettings, t backend.OrganizeTrackRow, ext string) string {
	// Library tracks are always in an album, so the album template applies
	// whenever it is switched on — same rule the queue uses, or organizing
	// would rename a track to something a download would never produce.
	format := strings.TrimSpace(rs.filenameTemplate)
	if rs.useSeparateAlbumFile && strings.TrimSpace(rs.albumFilenameTemplate) != "" {
		format = strings.TrimSpace(rs.albumFilenameTemplate)
	}
	if format == "" {
		return filepath.Base(t.Path)
	}
	format = backend.ApplyExtraFilenameTokens(format, t.Artist, 0, t.TotalDiscs)
	format = backend.ApplyFilenameContextTokens(format, "", "", "", "")

	artist := t.Artist
	albumArtist := t.AlbumArtist
	if rs.useFirstArtistOnly {
		artist = firstArtist(artist)
		albumArtist = firstArtist(albumArtist)
	}
	year := ""
	if t.Year > 0 {
		year = fmt.Sprintf("%d", t.Year)
	}
	name := backend.BuildExpectedFilenameBase(t.Title, artist, t.Album, albumArtist, year,
		format, t.ISRC, rs.trackNumber, t.TrackNo, t.DiscNo, t.TotalDiscs)
	if strings.TrimSpace(name) == "" {
		return filepath.Base(t.Path)
	}
	return name + ext
}

func (a *App) organizeRows(tracks []backend.OrganizeTrackRow) (OrganizeResult, error) {
	res := OrganizeResult{}
	rs := a.loadRunnerSettings()
	if strings.TrimSpace(rs.folderTemplate) == "" {
		return res, fmt.Errorf("no folder structure configured in Settings")
	}
	rootList, err := backend.GetLibraryFolders()
	if err != nil {
		return res, err
	}
	roots := make([]string, 0, len(rootList))
	for _, f := range rootList {
		roots = append(roots, f.Path)
	}

	// old album dir -> the dir its tracks moved to (for art carry + cleanup).
	movedDirs := map[string]string{}
	for _, t := range tracks {
		root := libraryRootFor(roots, t.Path)
		if root == "" {
			res.Skipped++
			continue
		}
		rel, err := filepath.Rel(root, t.Path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			// Never compute a destination from a path that climbs out of
			// its root.
			res.Skipped++
			continue
		}
		// Anything deeper than artist/album/file keeps its substructure:
		// "Album/Disc 1/01.flac" normalizes the album folder but the file
		// stays inside its "Disc 1". srcAlbumDir is the folder that empties
		// (and donates cover art) when the album moves.
		subPath := filepath.Base(t.Path)
		srcAlbumDir := filepath.Dir(t.Path)
		if relSegs := strings.Split(rel, string(filepath.Separator)); len(relSegs) > 3 {
			subPath = filepath.Join(relSegs[2:]...)
			srcAlbumDir = filepath.Join(root, relSegs[0], relSegs[1])
			res.Deep++
		}
		year := ""
		if t.Year > 0 {
			year = fmt.Sprintf("%d", t.Year)
		}
		segs := renderFolderTemplate(rs.folderTemplate, map[string]string{
			"artist": t.AlbumArtist, "artists": t.AlbumArtist,
			"album": t.Album, "album_artist": t.AlbumArtist,
			"year": year, "date": year,
			"title": "", "isrc": "", "track": "", "total_tracks": "", "total_discs": "", "playlist": "",
		})
		if len(segs) == 0 {
			res.Skipped++
			continue
		}
		destDir := filepath.Join(append([]string{root}, segs...)...)
		// Rename as well as move. A track or disc number corrected in the
		// metadata editor has to reach the file name too, or the tag and the
		// name disagree and sorting a folder by name stops matching the album.
		subPath = filepath.Join(filepath.Dir(subPath), renamedBase(rs, t, filepath.Ext(t.Path)))
		dest := filepath.Join(destDir, subPath)
		if strings.EqualFold(dest, t.Path) {
			res.Skipped++
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", t.Path, err))
			continue
		}
		if _, err := os.Stat(dest); err == nil {
			res.Errors = append(res.Errors, "already exists, not moved: "+dest)
			continue
		}
		if err := os.Rename(t.Path, dest); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", t.Path, err))
			continue
		}
		if stem := strings.TrimSuffix(t.Path, filepath.Ext(t.Path)); stem != t.Path {
			if _, err := os.Stat(stem + ".lrc"); err == nil {
				os.Rename(stem+".lrc", strings.TrimSuffix(dest, filepath.Ext(dest))+".lrc")
			}
		}
		backend.UpdateTrackPath(t.ID, dest)
		movedDirs[srcAlbumDir] = destDir
		res.Moved++
	}
	for oldDir, newDir := range movedDirs {
		backend.FinishAlbumDirMove(oldDir, newDir)
	}
	if res.Moved > 0 {
		a.emit("library:changed", map[string]any{"kind": "organize"})
	}
	backend.Dbgf("organize: moved %d, skipped %d, deep %d, errors %d\n", res.Moved, res.Skipped, res.Deep, len(res.Errors))
	return res, nil
}
