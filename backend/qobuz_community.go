package backend

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// mapQobuzQualityToZarz maps Kazoo's Qobuz format ids to the zarz quality
// names (qobuz-web mapMusicDLQuality).
func mapQobuzQualityToZarz(quality string) string {
	switch strings.TrimSpace(quality) {
	case "27":
		return "hi-res-max"
	case "7":
		return "hi-res"
	default:
		return "cd"
	}
}

// qobuzZarzTrackURL is the track reference the zarz /dl/qbz route hashes
// for its ticket check, so the ticket must be minted for the same string.
func qobuzZarzTrackURL(trackID int64) string {
	return fmt.Sprintf("https://open.qobuz.com/track/%d", trackID)
}

func (q *QobuzDownloader) getQobuzZarzDownloadURL(trackID int64, quality string) (string, error) {
	trackURL := qobuzZarzTrackURL(trackID)
	payload, err := json.Marshal(struct {
		Quality    string `json:"quality"`
		UploadToR2 bool   `json:"upload_to_r2"`
		ID         string `json:"id"`
		Type       string `json:"type"`
		URL        string `json:"url"`
	}{
		Quality: mapQobuzQualityToZarz(quality),
		ID:      fmt.Sprintf("%d", trackID),
		Type:    "track",
		URL:     trackURL,
	})
	if err != nil {
		return "", err
	}

	resp, err := zarzProviderRequest(q.client, zarzQobuzService, "qbz", trackURL, "/dl/qbz", payload)
	if err != nil {
		return "", err
	}
	if resp.Status != http.StatusOK {
		// The server explains itself in the body ("not available in this
		// region", a quality complaint, …); keep it in the message.
		return "", zarzStatusError("qobuz zarz API", resp)
	}
	if message := zarzPayloadError(resp.Body); message != "" {
		return "", fmt.Errorf("qobuz zarz API error: %s", message)
	}

	downloadURL := extractQobuzStreamingURL(resp.Body)
	if downloadURL == "" {
		return "", fmt.Errorf("no streamable URL in qobuz zarz response: %s", previewQobuzResponseBody(resp.Body, 200))
	}
	return downloadURL, nil
}

func (q *QobuzDownloader) getQobuzCustomDownloadURL(trackID int64, quality string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(q.customURL), "/")
	if base == "" {
		return "", fmt.Errorf("no custom Qobuz instance configured")
	}

	qualityCode := strings.TrimSpace(quality)
	switch qualityCode {
	case "5", "6", "7", "27":
	default:
		qualityCode = "27"
	}

	endpoint := fmt.Sprintf("%s/api/download-music?track_id=%d&quality=%s", base, trackID, url.QueryEscape(qualityCode))
	req, err := NewRequestWithDefaultHeaders(http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := q.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("qobuz custom instance returned status %d", resp.StatusCode)
	}

	var parsed struct {
		Success bool `json:"success"`
		Data    struct {
			URL string `json:"url"`
		} `json:"data"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("failed to decode qobuz custom response: %w", err)
	}
	if !parsed.Success || strings.TrimSpace(parsed.Data.URL) == "" {
		if strings.TrimSpace(parsed.Error) != "" {
			return "", fmt.Errorf("qobuz custom instance error: %s", parsed.Error)
		}
		return "", fmt.Errorf("no download URL in qobuz custom response")
	}
	return strings.TrimSpace(parsed.Data.URL), nil
}
