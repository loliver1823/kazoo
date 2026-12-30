package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type QobuzDownloader struct {
	client      *http.Client
	customURL   string
	noBrowser   bool
	SourceURL   string
	SourceLabel string
	// ExpectedDurationSec is the requested track's length (Spotify, whole
	// seconds; 0 = unknown). A text-search candidate further off than
	// RecordingDurationTolerance is a different recording.
	ExpectedDurationSec int
	// sameRecording are other Qobuz ids of the track being downloaded, for
	// when its own release is blocked.
	sameRecording []int64
	owner         string // artist and label, see arcodOwner
}

func (q *QobuzDownloader) SetCustomAPIURL(apiURL string) {
	q.customURL = strings.TrimRight(strings.TrimSpace(apiURL), "/")
}

type QobuzTrack struct {
	ID                  int64   `json:"id"`
	Title               string  `json:"title"`
	Version             string  `json:"version"`
	Duration            int     `json:"duration"`
	TrackNumber         int     `json:"track_number"`
	MediaNumber         int     `json:"media_number"`
	ISRC                string  `json:"isrc"`
	Copyright           string  `json:"copyright"`
	MaximumBitDepth     int     `json:"maximum_bit_depth"`
	MaximumSamplingRate float64 `json:"maximum_sampling_rate"`
	Hires               bool    `json:"hires"`
	HiresStreamable     bool    `json:"hires_streamable"`
	ParentalWarning     bool    `json:"parental_warning"`
	ReleaseDateOriginal string  `json:"release_date_original"`
	Performer           struct {
		Name string `json:"name"`
		ID   int64  `json:"id"`
	} `json:"performer"`
	Album struct {
		Title       string `json:"title"`
		ID          string `json:"id"`
		TracksCount int    `json:"tracks_count"`
		MediaCount  int    `json:"media_count"`
		Image       struct {
			Small     string `json:"small"`
			Thumbnail string `json:"thumbnail"`
			Large     string `json:"large"`
		} `json:"image"`
		Artist struct {
			Name string `json:"name"`
			ID   int64  `json:"id"`
		} `json:"artist"`
		Label struct {
			Name string `json:"name"`
		} `json:"label"`
	} `json:"album"`
}

type qobuzPublicSearchResponse struct {
	Tracks struct {
		Total int          `json:"total"`
		Items []QobuzTrack `json:"items"`
	} `json:"tracks"`
}

var qobuzStreamingURLPattern = regexp.MustCompile(`https?://[^\s"'<>\\)]+`)

func NewQobuzDownloader() *QobuzDownloader {
	return &QobuzDownloader{
		client: &http.Client{
			Timeout: 60 * time.Second,
		},
		noBrowser: true,
	}
}

func previewQobuzResponseBody(body []byte, maxLen int) string {
	preview := strings.TrimSpace(string(body))
	if len(preview) > maxLen {
		return preview[:maxLen] + "..."
	}
	return preview
}

func firstNonEmptyQobuzValue(values ...string) string {
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func normalizeQobuzSearchValue(value string) string {
	replacer := strings.NewReplacer(
		"&", " and ",
		"feat.", " ",
		"ft.", " ",
		"/", " ",
		"-", " ",
		"_", " ",
	)
	normalized := strings.ToLower(strings.TrimSpace(matchCharFolder.Replace(value)))
	normalized = replacer.Replace(normalized)
	return strings.Join(strings.Fields(normalized), " ")
}

func qobuzTrackDisplayArtist(track QobuzTrack) string {
	return firstNonEmptyQobuzValue(track.Performer.Name, track.Album.Artist.Name)
}

func qobuzTrackSupportsHiRes(track QobuzTrack) bool {
	if track.Hires || track.HiresStreamable {
		return true
	}
	return track.MaximumBitDepth >= 24 || track.MaximumSamplingRate > 48
}

// clampQobuzQuality lowers a requested quality code to what this track
// actually offers. Asking for hi-res on a CD-quality track earns an HTTP
// 400, and those wasted calls are what trips the community API's rate
// limiter — costing ~30s of backoff per track. Track metadata is already in
// hand here, so the doomed attempts are simply never made. Codes: 5 = MP3,
// 6 = 16-bit lossless, 7 = 24-bit ≤96 kHz, 27 = 24-bit >96 kHz. Unknown
// metadata (all zero) keeps the request as-is so nothing regresses.
func clampQobuzQuality(requested string, track QobuzTrack) string {
	if requested != "7" && requested != "27" {
		return requested
	}
	if track.MaximumBitDepth == 0 && track.MaximumSamplingRate == 0 &&
		!track.Hires && !track.HiresStreamable {
		return requested
	}
	if !qobuzTrackSupportsHiRes(track) {
		return "6"
	}
	if requested == "27" && track.MaximumSamplingRate > 0 && track.MaximumSamplingRate <= 96 {
		return "7"
	}
	return requested
}

func scoreQobuzSearchCandidate(track QobuzTrack, spotifyTrackName string, spotifyArtistName string, spotifyAlbumName string) int {
	score := 0

	titleNeedle := normalizeQobuzSearchValue(spotifyTrackName)
	titleHaystack := normalizeQobuzSearchValue(track.Title)
	switch {
	case titleNeedle != "" && titleHaystack == titleNeedle:
		score += 1000
	case titleNeedle != "" && (strings.Contains(titleHaystack, titleNeedle) || strings.Contains(titleNeedle, titleHaystack)):
		score += 500
	}

	artistNeedle := normalizeQobuzSearchValue(spotifyArtistName)
	artistHaystack := normalizeQobuzSearchValue(qobuzTrackDisplayArtist(track))
	artistMatched := false
	switch {
	case artistNeedle != "" && artistHaystack == artistNeedle:
		score += 300
		artistMatched = true
	case artistNeedle != "" && artistHaystack != "" && (strings.Contains(artistHaystack, artistNeedle) || strings.Contains(artistNeedle, artistHaystack)):
		score += 180
		artistMatched = true
	}

	if artistNeedle != "" && !artistMatched {
		needleTokens := strings.Fields(artistNeedle)
		haystackTokens := strings.Fields(artistHaystack)
		matchCount := 0
		for _, nt := range needleTokens {
			for _, ht := range haystackTokens {
				if nt == ht {
					matchCount++
					break
				}
			}
		}
		if matchCount > 0 {
			score += 50
			artistMatched = true
		} else {
			score -= 2000
		}
	}

	albumNeedle := normalizeQobuzSearchValue(spotifyAlbumName)
	albumHaystack := normalizeQobuzSearchValue(track.Album.Title)
	switch {
	case albumNeedle != "" && albumHaystack == albumNeedle:
		score += 150
	case albumNeedle != "" && albumHaystack != "" && (strings.Contains(albumHaystack, albumNeedle) || strings.Contains(albumNeedle, albumHaystack)):
		score += 90
	}

	if qobuzTrackSupportsHiRes(track) {
		score += 40
	} else if track.MaximumBitDepth >= 16 {
		score += 20
	}

	for _, kw := range qobuzSubstituteKeywords {
		if strings.Contains(titleHaystack, kw) && !strings.Contains(titleNeedle, kw) {
			score -= 2000
		}
		if strings.Contains(artistHaystack, kw) && !strings.Contains(artistNeedle, kw) {
			score -= 2000
		}
	}

	return score
}

func qobuzURLLooksStreamable(raw string) bool {
	candidate := strings.TrimSpace(raw)
	if candidate == "" {
		return false
	}

	parsed, err := url.Parse(candidate)
	if err != nil {
		return false
	}

	return (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

func findQobuzStreamingURLInPayload(payload interface{}) string {
	switch value := payload.(type) {
	case string:
		candidate := strings.ReplaceAll(strings.TrimSpace(value), `\/`, `/`)
		if qobuzURLLooksStreamable(candidate) {
			return candidate
		}
	case []interface{}:
		for _, item := range value {
			if url := findQobuzStreamingURLInPayload(item); url != "" {
				return url
			}
		}
	case map[string]interface{}:
		for _, key := range []string{"download_url", "url", "play_url", "stream_url", "link", "file"} {
			if nested, ok := value[key]; ok {
				if url := findQobuzStreamingURLInPayload(nested); url != "" {
					return url
				}
			}
		}
		for _, nested := range value {
			if url := findQobuzStreamingURLInPayload(nested); url != "" {
				return url
			}
		}
	}

	return ""
}

func extractQobuzStreamingURL(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}

	var directResp struct {
		URL         string `json:"url"`
		DownloadURL string `json:"download_url"`
		Data        struct {
			URL         string `json:"url"`
			DownloadURL string `json:"download_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &directResp); err == nil {
		for _, candidate := range []string{
			directResp.DownloadURL,
			directResp.URL,
			directResp.Data.DownloadURL,
			directResp.Data.URL,
		} {
			if qobuzURLLooksStreamable(candidate) {
				return candidate
			}
		}
	}

	var genericPayload interface{}
	if err := json.Unmarshal(body, &genericPayload); err == nil {
		if streamURL := findQobuzStreamingURLInPayload(genericPayload); streamURL != "" {
			return streamURL
		}
	}

	if openIdx := strings.Index(trimmed, "("); openIdx >= 0 {
		if closeIdx := strings.LastIndex(trimmed, ")"); closeIdx > openIdx+1 {
			callbackBody := strings.TrimSpace(trimmed[openIdx+1 : closeIdx])
			if streamURL := extractQobuzStreamingURL([]byte(callbackBody)); streamURL != "" {
				return streamURL
			}
		}
	}

	for _, match := range qobuzStreamingURLPattern.FindAllString(trimmed, -1) {
		candidate := strings.ReplaceAll(match, `\/`, `/`)
		if qobuzURLLooksStreamable(candidate) {
			return candidate
		}
	}

	return ""
}

func (q *QobuzDownloader) searchByISRC(isrc string, spotifyTrackName string, spotifyArtistName string, spotifyAlbumName string) (*QobuzTrack, error) {
	if strings.HasPrefix(isrc, "qobuz_") {
		trackID := strings.TrimSpace(strings.TrimPrefix(isrc, "qobuz_"))
		resp, err := doQobuzSignedRequest(http.MethodGet, "track/get", url.Values{"track_id": {trackID}}, q.client)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch track from Qobuz public API: %w", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return nil, fmt.Errorf("Qobuz public API track/get returned status %d: %s", resp.StatusCode, previewQobuzResponseBody(body, 256))
		}

		var trackResp QobuzTrack
		if err := json.NewDecoder(resp.Body).Decode(&trackResp); err != nil {
			return nil, fmt.Errorf("failed to decode Qobuz public track/get response: %w", err)
		}

		return &trackResp, nil
	}

	isrc = strings.TrimSpace(isrc)
	var lastErr error

	// The ISRC names one recording. Only a result carrying that exact ISRC
	// counts: the search is full-text and returns other tracks too.
	if isrc != "" {
		items, err := searchQobuzTracks(isrc)
		if err != nil {
			lastErr = err
		} else if t := pickQobuzISRCMatch(items, isrc, spotifyTrackName, spotifyArtistName, spotifyAlbumName); t != nil {
			return t, nil
		}
	}

	// Qobuz may carry the recording under a different ISRC, so search by
	// name — but accept only a candidate that is verifiably the same
	// recording (qobuzSameRecording). The best-scoring result of a name
	// search used to be taken unconditionally; that filed studio takes under
	// live tags and live takes on studio albums.
	if strings.TrimSpace(spotifyTrackName) != "" && strings.TrimSpace(spotifyArtistName) != "" {
		items, err := searchQobuzTracks(strings.TrimSpace(spotifyTrackName + " " + spotifyArtistName))
		if err != nil {
			lastErr = err
		} else if t := pickQobuzTextMatch(items, spotifyTrackName, spotifyArtistName, spotifyAlbumName, q.ExpectedDurationSec); t != nil {
			return t, nil
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("track not found on Qobuz: no track with ISRC %s and no verified match for %q", isrc, strings.TrimSpace(spotifyTrackName+" - "+spotifyArtistName))
}

func searchQobuzTracks(query string) ([]QobuzTrack, error) {
	return searchQobuzTracksLimit(query, 10)
}

var qobuzSearches = newRecentLookups[[]QobuzTrack](30*time.Minute, 300)

func searchQobuzTracksLimit(query string, limit int) ([]QobuzTrack, error) {
	items, err := qobuzSearches.get(context.Background(), strconv.Itoa(limit)+" "+query, func() ([]QobuzTrack, bool, error) {
		items, err := askQobuzTracks(query, limit)
		return items, len(items) > 0, err
	})
	return slices.Clone(items), err
}

func askQobuzTracks(query string, limit int) ([]QobuzTrack, error) {
	var searchResp qobuzPublicSearchResponse
	if err := doQobuzSignedJSONRequest("track/search", url.Values{
		"query": {query},
		"limit": {strconv.Itoa(limit)},
	}, &searchResp); err != nil {
		return nil, fmt.Errorf("failed to search Qobuz public API: %w", err)
	}
	return searchResp.Tracks.Items, nil
}

func (q *QobuzDownloader) GetDownloadURL(trackID int64, quality string, allowFallback bool) (string, error) {
	qualityCode := quality
	if qualityCode == "" || qualityCode == "5" {
		qualityCode = "6"
	}

	Dbgf("Getting download URL for track ID: %d with requested quality: %s\n", trackID, qualityCode)

	if strings.TrimSpace(q.customURL) != "" {
		Dbgf("Trying custom Qobuz instance...\n")
		url, err := q.getQobuzCustomDownloadURL(trackID, qualityCode)
		if err == nil {
			Dbgf("Success (custom Qobuz instance)\n")
			return url, nil
		}
		if IsDownloadCancelledError(err) {
			return "", err
		}
		Dbgf("Custom Qobuz instance failed: %v\n", err)
		if !allowFallback {
			return "", err
		}

	}

	copiesTried := false
	var arcodErr error // why arcod had nothing at the quality before
	downloadFunc := func(qual string, skipZarz bool) (string, error) {
		if q.noBrowser {
			streamURL, err := q.getQobuzDABDownloadURL(trackID, qual)
			if err == nil {
				if probeErr := q.probeQobuzFLACStream(streamURL); probeErr == nil {
					Dbgln("Success (DAB, no browser check)")
					return streamURL, nil
				} else {
					err = probeErr
				}
			}
			if IsDownloadCancelledError(err) {
				return "", err
			}
			Dbgf("DAB browserless stream failed: %v; trying Arcod\n", err)

			// Every request counts against arcod's allowance.
			if arcodErr == nil && arcodBlocks(q.owner, time.Now()) {
				arcodErr, copiesTried = errQobuzEditionBlocked, true
			}
			if err = arcodErr; arcodAgain(arcodErr, qual) {
				streamURL, err = q.arcodStream(trackID, qual)
				if err == nil {
					Dbgln("Success (Arcod, no browser check)")
					return streamURL, nil
				}
				arcodErr = err
			}
			if IsDownloadCancelledError(err) {
				return "", err
			}
			// Labels block some editions of a recording and not others.
			if errors.Is(err, errQobuzEditionBlocked) && !copiesTried {
				copiesTried = true
				blocked := true
				for _, id := range q.sameRecording[:min(len(q.sameRecording), arcodOtherReleases)] {
					copyURL, copyErr := q.arcodStream(id, qual)
					if copyErr == nil {
						Dbgf("Success (Arcod, same recording on another edition: %d)\n", id)
						return copyURL, nil
					}
					if IsDownloadCancelledError(copyErr) {
						return "", copyErr
					}
					blocked = blocked && errors.Is(copyErr, errQobuzEditionBlocked)
				}
				if blocked {
					noteArcodBlocked(q.owner, time.Now())
				}
			}
			Dbgf("Arcod browserless stream failed: %v; trying zarz\n", err)
		}

		if skipZarz {
			return "", fmt.Errorf("browserless gateways unavailable at quality %s", qual)
		}
		SetCurrentItemNote("Only a slower source has this song, so it takes a little longer")
		streamURL, err := q.getQobuzZarzDownloadURL(trackID, qual)
		if err == nil {
			Dbgln("Success (zarz qbz fallback)")
			return streamURL, nil
		}
		if !IsDownloadCancelledError(err) {
			Dbgf("zarz qbz failed: %v\n", err)
		}
		return "", err
	}

	// No verified session, a rate limit Kazoo gave up waiting out, or a
	// cancellation is not a quality problem: stepping down and asking again
	// only spends another request to be refused the same way (or another
	// verification prompt), and makes the log read as though hi-res were
	// unavailable.
	fatal := func(err error) bool {
		return isZarzTerminal(err) || IsCommunityCooldownError(err)
	}

	url, err := downloadFunc(qualityCode, false)
	if err == nil {
		return url, nil
	}
	if IsDownloadCancelledError(err) {
		return "", err
	}
	skipZarz, terminalErr := fatal(err), err

	currentQuality := qualityCode

	if currentQuality == "27" && allowFallback {
		Dbgf("Download with quality 27 failed, trying fallback to 7 (24-bit Standard)...\n")
		url, err = downloadFunc("7", skipZarz)
		if err == nil {
			Dbgln("Success with fallback quality 7")
			return url, nil
		}
		if IsDownloadCancelledError(err) {
			return "", err
		}
		// Keep the first terminal reason: later tiers only add that the
		// browserless gateways failed too.
		if !skipZarz && fatal(err) {
			skipZarz, terminalErr = true, err
		}

		currentQuality = "7"
	}

	if currentQuality == "7" && allowFallback {
		Dbgf("Download with quality 7 failed, trying fallback to 6 (16-bit Lossless)...\n")
		url, err = downloadFunc("6", skipZarz)
		if err == nil {
			Dbgln("Success with fallback quality 6")
			return url, nil
		}
		if IsDownloadCancelledError(err) {
			return "", err
		}
		// Keep the first terminal reason: later tiers only add that the
		// browserless gateways failed too.
		if !skipZarz && fatal(err) {
			skipZarz, terminalErr = true, err
		}
	}
	if skipZarz {
		return "", terminalErr
	}

	return "", fmt.Errorf("all APIs and fallbacks failed. Last error: %v", err)
}

// probeQobuzFLACStream distinguishes a usable audio ticket from an HTML
// error or an exhausted upstream account pool without downloading it twice.
// A full-file server may ignore Range; closing after the header is enough.
func (q *QobuzDownloader) probeQobuzFLACStream(streamURL string) error {
	req, err := newDownloadRequest(streamURL)
	if err != nil {
		return fmt.Errorf("failed to create FLAC stream probe: %w", err)
	}
	req.Header.Set("Range", "bytes=0-3")
	req.Header.Set("Accept", "audio/flac,audio/*;q=0.9,*/*;q=0.1")

	resp, err := q.client.Do(req)
	if err != nil {
		return fmt.Errorf("FLAC stream probe failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("FLAC stream returned status %d", resp.StatusCode)
	}

	header := make([]byte, 4)
	if _, err := io.ReadFull(resp.Body, header); err != nil {
		return fmt.Errorf("failed to read FLAC stream header: %w", err)
	}
	if string(header) != "fLaC" {
		return fmt.Errorf("stream did not start with a FLAC header")
	}
	return nil
}

func (q *QobuzDownloader) DownloadFile(url, filepath string) error {
	Dbgln("Starting file download...")

	downloadClient := &http.Client{
		Timeout: 5 * time.Minute,
	}

	req, err := newDownloadRequest(url)
	if err != nil {
		return fmt.Errorf("failed to create download request: %w", err)
	}

	resp, err := downloadClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to download file: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Errorf("download failed with status %d", resp.StatusCode)
	}

	Dbgf("Creating file: %s\n", filepath)
	out, err := os.Create(filepath)
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}
	defer out.Close()

	Dbgln("Downloading...")

	pw := NewProgressWriter(out)
	pw.SetTotalBytes(resp.ContentLength)
	_, err = io.Copy(pw, resp.Body)
	if err != nil {
		// Never leave a half-downloaded file behind (cancel or network error).
		out.Close()
		os.Remove(filepath)
		return fmt.Errorf("failed to write file: %w", err)
	}

	Dbgf("\rDownloaded: %.2f MB (Complete)\n", float64(pw.GetTotal())/(1024*1024))
	return nil
}

func buildQobuzFilename(title, artist, album, albumArtist, releaseDate string, trackNumber, discNumber, totalDiscs int, format string, includeTrackNumber bool, position int, useAlbumTrackNumber bool, extra ...string) string {
	isrc := ""
	if len(extra) > 0 {
		isrc = extra[0]
	}
	return buildSourceFilename(title, artist, album, albumArtist, releaseDate, trackNumber, discNumber, totalDiscs, format, includeTrackNumber, position, useAlbumTrackNumber, isrc)
}

// qobuzRealISRC swaps the "qobuz_<id>" pseudo-ISRC of a Qobuz-native item for
// the recording's own, which is what belongs in tags, filenames and the
// MusicBrainz lookup. A track Qobuz lists without one gets none.
func qobuzRealISRC(isrc string, track QobuzTrack) string {
	if strings.HasPrefix(strings.ToLower(isrc), "qobuz_") {
		return strings.ToUpper(strings.TrimSpace(track.ISRC))
	}
	return isrc
}

// PrepareQobuzDownload looks up ahead of time what DownloadTrackWithISRC asks
// for: the Qobuz track and its uncensored copy. The answers are remembered, so
// the download finds them ready. It returns the genre lookup, to be run in
// queue order because MusicBrainz takes one request a second, or nil.
func PrepareQobuzDownload(isrc, title, artist, album string, durationSec int, useSingleGenre, embedGenre bool) (genre func()) {
	q := NewQobuzDownloader()
	q.ExpectedDurationSec = durationSec
	track, err := q.searchByISRC(isrc, title, artist, album)
	if err != nil {
		return nil
	}
	isrc = qobuzRealISRC(isrc, *track)
	if uncensored := findUncensoredTwin(*track); uncensored != nil {
		isrc = qobuzRealISRC("qobuz_", *uncensored)
	}
	if !embedGenre || isrc == "" || ShouldSkipMusicBrainzMetadataFetch() {
		return nil
	}
	return func() {
		_, _ = FetchMusicBrainzMetadata(isrc, title, artist, album, useSingleGenre, embedGenre)
	}
}

func (q *QobuzDownloader) DownloadTrackWithISRC(isrc, outputDir, quality, filenameFormat string, includeTrackNumber bool, position int, spotifyTrackName, spotifyArtistName, spotifyAlbumName, spotifyAlbumArtist, spotifyReleaseDate string, useAlbumTrackNumber bool, spotifyCoverURL string, embedMaxQualityCover bool, spotifyTrackNumber, spotifyDiscNumber, spotifyTotalTracks int, spotifyTotalDiscs int, spotifyCopyright, spotifyPublisher, spotifyComposer, metadataSeparator, spotifyURL string, allowFallback bool, useFirstArtistOnly bool, useSingleGenre bool, embedGenre bool) (string, error) {
	Dbgf("Fetching track info for ISRC: %s\n", isrc)

	if outputDir != "." {
		if err := os.MkdirAll(outputDir, 0755); err != nil {
			return "", fmt.Errorf("failed to create output directory: %w", err)
		}
	}

	track, err := q.searchByISRC(isrc, spotifyTrackName, spotifyArtistName, spotifyAlbumName)
	if err != nil {
		return "", err
	}
	isrc = qobuzRealISRC(isrc, *track)
	if uncensored := findUncensoredTwin(*track); uncensored != nil {
		Dbgf("Track %d has no explicit label; using the explicit copy %d (%s)\n", track.ID, uncensored.ID, uncensored.ISRC)
		track = uncensored
		isrc = qobuzRealISRC("qobuz_", *track)
	}

	genre := startGenreLookup(isrc, spotifyTrackName, spotifyArtistName, spotifyAlbumName, useSingleGenre, embedGenre)

	matchedTitle := qobuzFullTitle(*track)
	q.SourceURL = fmt.Sprintf("https://open.qobuz.com/track/%d", track.ID)
	q.SourceLabel = strings.TrimSpace(fmt.Sprintf("%s - %s", qobuzTrackDisplayArtist(*track), matchedTitle))

	artists := spotifyArtistName
	trackTitle := spotifyTrackName
	albumTitle := spotifyAlbumName

	Dbgf("Found track: %s - %s\n", artists, trackTitle)
	Dbgf("Album: %s\n", albumTitle)

	qualityInfo := "Standard"
	if track.Hires {
		if track.MaximumBitDepth > 0 && track.MaximumSamplingRate > 0 {
			qualityInfo = fmt.Sprintf("Hi-Res (%d-bit / %.1f kHz)", track.MaximumBitDepth, track.MaximumSamplingRate)
		} else if track.MaximumBitDepth > 0 {
			qualityInfo = fmt.Sprintf("Hi-Res available (%d-bit)", track.MaximumBitDepth)
		} else {
			qualityInfo = "Hi-Res available"
		}
	}
	Dbgf("Quality: %s\n", qualityInfo)

	Dbgln("Getting download URL...")
	if clamped := clampQobuzQuality(quality, *track); clamped != quality {
		Dbgf("Quality %s unavailable for this track — requesting %s directly\n", quality, clamped)
		quality = clamped
	}
	q.sameRecording, q.owner = nil, arcodOwner(*track)
	if copies, err := searchQobuzTracks(isrc); err == nil {
		q.sameRecording = otherQobuzEditions(*track, copies)
	}
	downloadURL, err := q.GetDownloadURL(track.ID, quality, allowFallback)
	if err != nil {
		return "", fmt.Errorf("failed to get download URL: %w", err)
	}

	if downloadURL == "" {
		return "", fmt.Errorf("received empty download URL")
	}

	urlPreview := downloadURL
	if len(downloadURL) > 60 {
		urlPreview = downloadURL[:60] + "..."
	}
	Dbgf("Download URL obtained: %s\n", urlPreview)

	safeArtist := sanitizeFilename(artists)
	safeAlbumArtist := sanitizeFilename(spotifyAlbumArtist)

	if useFirstArtistOnly {
		safeArtist = sanitizeFilename(GetFirstArtist(artists))
		safeAlbumArtist = sanitizeFilename(GetFirstArtist(spotifyAlbumArtist))
	}

	safeTitle := sanitizeFilename(trackTitle)
	safeAlbum := sanitizeFilename(albumTitle)

	filename := buildQobuzFilename(safeTitle, safeArtist, safeAlbum, safeAlbumArtist, spotifyReleaseDate, spotifyTrackNumber, spotifyDiscNumber, spotifyTotalDiscs, filenameFormat, includeTrackNumber, position, useAlbumTrackNumber, isrc)
	filepath := filepath.Join(outputDir, filename)
	filepath, alreadyExists := ResolveOutputPathForDownload(filepath, GetRedownloadWithSuffixSetting())
	if alreadyExists {
		Dbgf("File already exists: %s (%.2f MB)\n", filepath, float64(mustFileSize(filepath))/(1024*1024))
		return "EXISTS:" + filepath, nil
	}

	Dbgf("Downloading FLAC file to: %s\n", filepath)
	if err := q.DownloadFile(downloadURL, filepath); err != nil {
		return "", fmt.Errorf("failed to download file: %w", err)
	}

	Dbgf("Downloaded: %s\n", filepath)

	coverPath := ""

	if spotifyCoverURL != "" {
		// The saved extension follows the validated format (.cover.jpg,
		// .cover.png, ...); use the returned path.
		coverClient := NewCoverClient()
		saved, err := coverClient.DownloadCoverToPath(spotifyCoverURL, filepath+".cover.jpg", embedMaxQualityCover)
		if err != nil {
			Dbgf("Warning: Failed to download Spotify cover: %v\n", err)
			coverPath = ""
		} else {
			coverPath = saved
			defer os.Remove(coverPath)
			Dbgln("Spotify cover downloaded")
		}
	}

	Dbgln("Embedding metadata and cover art...")

	trackNumberToEmbed := spotifyTrackNumber
	if trackNumberToEmbed == 0 {
		trackNumberToEmbed = 1
	}

	upc := ""
	if identifiers, err := GetSpotifyTrackIdentifiersDirect(spotifyURL); err == nil || identifiers.ISRC != "" || identifiers.UPC != "" {
		if strings.TrimSpace(isrc) == "" && strings.TrimSpace(identifiers.ISRC) != "" {
			isrc = strings.TrimSpace(identifiers.ISRC)
		}
		upc = strings.TrimSpace(identifiers.UPC)
	}

	metadata := Metadata{
		Title:       trackTitle,
		Artist:      artists,
		Album:       albumTitle,
		AlbumArtist: spotifyAlbumArtist,
		Date:        spotifyReleaseDate,
		TrackNumber: trackNumberToEmbed,
		TotalTracks: spotifyTotalTracks,
		DiscNumber:  spotifyDiscNumber,
		TotalDiscs:  spotifyTotalDiscs,
		URL:         spotifyURL,
		Comment:     spotifyURL,
		Copyright:   spotifyCopyright,
		Publisher:   spotifyPublisher,
		Composer:    spotifyComposer,
		Separator:   metadataSeparator,
		Description: "Kazoo Music Manager",
		ISRC:        isrc,
		UPC:         upc,
		Genre:       genre.forFile(filepath),
	}

	if err := EmbedMetadata(filepath, metadata, coverPath); err != nil {
		return "", fmt.Errorf("failed to embed metadata: %w", err)
	}

	Dbgln("Metadata embedded successfully!")
	return filepath, nil
}
