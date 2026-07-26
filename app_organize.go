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
func libraryRootFor(roots []string, path string) string {
	best := ""
	lower := strings.ToLower(path)
	for _, r := range roots {
		r = strings.TrimRight(r, `\/`)
		if r == "" {
			continue
		}
		if strings.HasPrefix(lower, strings.ToLower(r)+string(filepath.Separator)) && len(r) > len(best) {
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
		if err != nil {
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
