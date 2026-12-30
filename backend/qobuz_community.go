package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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

const arcodDefaultBaseURL = "https://arcod.xyz"

// arcodBaseURL is replaceable by tests. Arcod serves Qobuz FLACs through
// plain HTTPS JSON; there is no login, Turnstile challenge or local pacer.
// Its shared account pool is still operated by someone else, so a temporary
// server limit or outage can never be guaranteed away.
var arcodBaseURL = arcodDefaultBaseURL

// dabBaseURL is replaceable by tests. DAB serves Qobuz FLACs using the same
// public track ID; neither its stream endpoint nor the audio ticket requires
// a Kazoo login or browser challenge.
const dabDefaultBaseURL = "https://dabmusic.xyz"

var dabBaseURL = dabDefaultBaseURL

const (
	// A working gateway answers well within this. A song waits this long when
	// it is down, so each failed check doubles the time until the next one.
	dabLookupTimeout  = 4 * time.Second
	dabBreakerTimeout = 5 * time.Minute
	dabBreakerLongest = 80 * time.Minute
)

var dabCircuit = struct {
	sync.Mutex
	until time.Time
	pause time.Duration // the last pause; zero while it works
}{}

// The browserless gateways should fail quickly without becoming a queue-wide
// cooldown. One unhealthy DAB response buys five minutes for Arcod and Zarz
// (longer when it keeps failing), then a single new lookup tests whether DAB
// has recovered.
func (q *QobuzDownloader) getQobuzDABDownloadURL(trackID int64, quality string) (string, error) {
	dabCircuit.Lock()
	if time.Now().Before(dabCircuit.until) {
		dabCircuit.Unlock()
		return "", fmt.Errorf("DAB gateway health breaker open")
	}
	dabCircuit.Unlock()
	streamURL, err := q.resolveQobuzDABDownloadURL(trackID, quality)
	if err != nil && !IsDownloadCancelledError(err) {
		dabCircuit.Lock()
		dabCircuit.pause = min(max(dabBreakerTimeout, 2*dabCircuit.pause), dabBreakerLongest)
		dabCircuit.until = time.Now().Add(dabCircuit.pause)
		dabCircuit.Unlock()
	} else if err == nil {
		dabCircuit.Lock()
		dabCircuit.pause = 0
		dabCircuit.Unlock()
	}
	return streamURL, err
}

type dabStreamResponse struct {
	URL       string `json:"url"`
	StreamURL string `json:"streamUrl"`
}

func (q *QobuzDownloader) resolveQobuzDABDownloadURL(trackID int64, quality string) (string, error) {
	switch quality {
	case "5", "6", "7", "27":
	default:
		quality = "27"
	}
	endpoint := fmt.Sprintf("%s/api/stream?trackId=%d&quality=%s", strings.TrimRight(dabBaseURL, "/"), trackID, url.QueryEscape(quality))
	req, err := NewRequestWithDefaultHeaders(http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ActiveDownloadContext(), dabLookupTimeout)
	defer cancel()
	req = req.WithContext(ctx)
	req.Header.Set("Accept", "application/json")
	resp, err := q.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("DAB stream lookup failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, zarzMaxResponseBody))
	if err != nil {
		return "", fmt.Errorf("failed to read DAB stream response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("DAB stream lookup returned status %d: %s", resp.StatusCode, previewQobuzResponseBody(body, 200))
	}
	var stream dabStreamResponse
	if err := json.Unmarshal(body, &stream); err != nil {
		return "", fmt.Errorf("failed to decode DAB stream response: %w", err)
	}
	streamURL := strings.TrimSpace(stream.StreamURL)
	if streamURL == "" {
		streamURL = strings.TrimSpace(stream.URL)
	}
	if !qobuzURLLooksStreamable(streamURL) {
		return "", fmt.Errorf("DAB returned no streamable URL")
	}
	return streamURL, nil
}

// errQobuzEditionBlocked: this track can't be streamed from this release.
var errQobuzEditionBlocked = errors.New("not available from this release")

// Arcod allows so many songs an hour. Once it says that is reached, it is left
// alone for a while and the next source is asked at once.
const arcodLimitPause = 10 * time.Minute

var arcodLimitUntil atomic.Int64 // unix milliseconds

type arcodStreamResponse struct {
	URL      string `json:"url"`
	MimeType string `json:"mimeType"`
	Quality  int    `json:"quality"`
	TrackID  string `json:"trackId"`
}

func (q *QobuzDownloader) getQobuzArcodDownloadURL(trackID int64, quality string) (string, error) {
	switch quality {
	case "5", "6", "7", "27":
	default:
		quality = "27"
	}

	if time.Now().UnixMilli() < arcodLimitUntil.Load() {
		return "", errArcodPaused
	}
	endpoint := fmt.Sprintf("%s/api/player/stream/%d?quality=%s", strings.TrimRight(arcodBaseURL, "/"), trackID, url.QueryEscape(quality))
	req, err := NewRequestWithDefaultHeaders(http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req = req.WithContext(ActiveDownloadContext())
	req.Header.Set("Accept", "application/json")

	noteArcodUse(time.Now())
	resp, err := q.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("arcod stream lookup failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, zarzMaxResponseBody))
	if err != nil {
		return "", fmt.Errorf("failed to read arcod stream response: %w", err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		noteArcodLimit(resp.Header, body, time.Now())
		return "", fmt.Errorf("arcod: %w: %s", errArcodPaused, previewQobuzResponseBody(body, 200))
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("arcod stream lookup: %w: %s", errQobuzEditionBlocked, previewQobuzResponseBody(body, 200))
	}
	if arcodStatusDependsOnQuality(resp.StatusCode) {
		return "", fmt.Errorf("arcod stream lookup returned status %d (%w): %s", resp.StatusCode, errArcodQuality, previewQobuzResponseBody(body, 200))
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("arcod stream lookup returned status %d: %s", resp.StatusCode, previewQobuzResponseBody(body, 200))
	}

	var stream arcodStreamResponse
	if err := json.Unmarshal(body, &stream); err != nil {
		return "", fmt.Errorf("failed to decode arcod stream response: %w", err)
	}
	if !qobuzURLLooksStreamable(stream.URL) {
		return "", fmt.Errorf("arcod returned no streamable URL (%w)", errArcodQuality)
	}
	if quality != "5" && !strings.EqualFold(strings.TrimSpace(stream.MimeType), "audio/flac") {
		return "", fmt.Errorf("arcod returned %q, not a FLAC stream (%w)", stream.MimeType, errArcodQuality)
	}
	return strings.TrimSpace(stream.URL), nil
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
