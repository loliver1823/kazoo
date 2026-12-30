package backend

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const savedLinksFile = "source-links.json"

type savedTrackLinks struct {
	TidalURL  string `json:"tidal_url,omitempty"`
	AmazonURL string `json:"amazon_url,omitempty"`
}

// applySavedTrackLinks fills in the links kept for this song in
// source-links.json (Spotify track ID -> links). The lookup sites miss
// some songs and refuse some computers; a link given by hand still works.
func applySavedTrackLinks(links *resolvedTrackLinks, spotifyTrackID string) {
	trackID, err := extractSpotifyTrackID(spotifyTrackID)
	if err != nil {
		return
	}
	dir, err := GetAppDir()
	if err != nil {
		return
	}
	data, err := os.ReadFile(filepath.Join(dir, savedLinksFile))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			Dbgf("Saved links not read: %v\n", err)
		}
		return
	}
	var saved map[string]savedTrackLinks
	if err := json.Unmarshal(data, &saved); err != nil {
		Dbgf("Saved links not read: %v\n", err)
		return
	}
	entry := saved[trackID]
	if link := strings.TrimSpace(entry.TidalURL); link != "" {
		links.TidalURL = link
	}
	if link := normalizeAmazonMusicURL(entry.AmazonURL); link != "" {
		links.AmazonURL = link
	}
}
