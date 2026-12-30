package backend

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type tidalCommunityResponse struct {
	Quality string `json:"quality"`
	URL     string `json:"url"`
	Lyric   string `json:"lyric"`
}

var tidalCommunityClient = &http.Client{Timeout: 60 * time.Second}

func mapTidalQualityToCommunity(quality string) string {
	switch strings.ToUpper(strings.TrimSpace(quality)) {
	case "HI_RES_LOSSLESS", "HI_RES", "24":
		return "24"
	default:
		return "16"
	}
}

func (t *TidalDownloader) getTidalCommunityDownloadURL(trackID int64, quality string) (string, error) {
	payload, err := json.Marshal(map[string]string{
		"id":      fmt.Sprintf("%d", trackID),
		"quality": mapTidalQualityToCommunity(quality),
	})
	if err != nil {
		return "", err
	}

	resp, err := doCommunityRequest(tidalCommunityClient, "Tidal", func() (*http.Request, error) {
		req, err := NewRequestWithDefaultHeaders(http.MethodPost, GetTidalCommunityDownloadURL(), bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if err := setCommunityRequestHeaders(req); err != nil {
			return nil, err
		}
		return req, nil
	})
	if err != nil {
		Dbgf("Tidal community request failed: %v\n", err)
		return "", fmt.Errorf("failed to get download URL: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	if resp.StatusCode != http.StatusOK {
		preview := string(body)
		if len(preview) > 200 {
			preview = preview[:200]
		}
		Dbgf("Tidal community API status %d: %s\n", resp.StatusCode, preview)
		return "", fmt.Errorf("tidal community API returned status %d: %s", resp.StatusCode, preview)
	}

	var parsed tidalCommunityResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("failed to decode tidal community response: %w", err)
	}
	if strings.TrimSpace(parsed.URL) == "" {
		return "", fmt.Errorf("no download URL in tidal community response")
	}
	Dbgf("Tidal community URL found (quality %s)\n", parsed.Quality)
	return parsed.URL, nil
}

// mapTidalQualityToZarz maps Kazoo's Tidal quality to the zarz /dl/tid tier
// names (tidal-web normalizeDownloadQuality).
func mapTidalQualityToZarz(quality string) string {
	switch strings.ToUpper(strings.TrimSpace(quality)) {
	case "HI_RES_LOSSLESS", "HI_RES", "HIRES", "MASTER", "24":
		return "HI_RES_LOSSLESS"
	default:
		return "LOSSLESS"
	}
}

// getTidalZarzDownloadURL asks the zarz Tidal route (ticketed POST /dl/tid
// {id, quality}) for the track. It answers like a Tidal playback-info call:
// data.manifest is a base64 BTS (direct URL) or DASH manifest, which
// DownloadFile already handles through the MANIFEST: prefix.
func (t *TidalDownloader) getTidalZarzDownloadURL(trackID int64, quality string) (string, error) {
	id := strconv.FormatInt(trackID, 10)
	payload, err := json.Marshal(map[string]string{
		"id":      id,
		"quality": mapTidalQualityToZarz(quality),
	})
	if err != nil {
		return "", err
	}

	resp, err := zarzProviderRequest(tidalCommunityClient, zarzTidalService, "tid", id, "/dl/tid", payload)
	if err != nil {
		return "", err
	}
	if resp.Status != http.StatusOK {
		return "", zarzStatusError("tidal zarz API", resp)
	}

	var parsed TidalAPIResponseV2
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return "", fmt.Errorf("failed to decode tidal zarz response: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(parsed.Data.AssetPresentation), "PREVIEW") {
		return "", fmt.Errorf("tidal zarz API returned a preview, not the full track")
	}
	if strings.TrimSpace(parsed.Data.Manifest) == "" {
		if message := zarzPayloadError(resp.Body); message != "" {
			return "", fmt.Errorf("tidal zarz API error: %s", message)
		}
		return "", fmt.Errorf("no manifest in tidal zarz response")
	}
	Dbgf("Tidal zarz manifest found (%s, %d-bit)\n", parsed.Data.AudioQuality, parsed.Data.BitDepth)
	return "MANIFEST:" + parsed.Data.Manifest, nil
}

// tidalCommunityWithFallback asks the spotbye Tidal host first and the zarz
// Tidal route only when that fails. An unfinished spotbye check only falls
// through when zarz already holds a session, so one unanswered verification
// prompt is not followed by a second one. A spotbye server that could not
// start a check at all falls through like any other outage.
func tidalCommunityWithFallback(primary, fallback func() (string, error), fallbackReady func() bool) (string, error) {
	url, err := primary()
	if err == nil || IsDownloadCancelledError(err) {
		return url, err
	}
	if leftPromptUnanswered(err) && !fallbackReady() {
		return "", err
	}
	Dbgf("Tidal community host failed (%v); trying the zarz Tidal route\n", err)
	url, fallbackErr := fallback()
	if fallbackErr == nil {
		return url, nil
	}
	if IsDownloadCancelledError(fallbackErr) {
		return "", fallbackErr
	}
	return "", fmt.Errorf("%w; zarz fallback: %v", err, fallbackErr)
}
