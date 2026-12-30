package backend

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// hifiDefaultBaseURLs are public community Tidal gateways. They are tried in
// order; no login, browser challenge or local API credentials are required.
//
// The qqdl.site and kinoplus.online instances were dropped on 2026-12-30:
// both domains now sit on parking nameservers, so whoever buys them next
// would decide which file Kazoo downloads.
var hifiDefaultBaseURLs = []string{
	"https://tidal-api.binimum.org",
	"https://triton.squid.wtf",
}

var hifiBaseURLs = append([]string(nil), hifiDefaultBaseURLs...)

const (
	hifiLookupTimeout  = 10 * time.Second
	hifiBreakerTimeout = 5 * time.Minute
)

// hifiCircuit rests each unhealthy gateway on its own, so a dead instance
// costs one lookup per window instead of one per track and quality.
var hifiCircuit = struct {
	sync.Mutex
	until map[string]time.Time
}{until: map[string]time.Time{}}

// Some instances request TLS renegotiation more than once per request.
// Go disables client renegotiation by default; certificates remain verified.
var hifiClient = &http.Client{
	Timeout: hifiLookupTimeout,
	Transport: &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		TLSClientConfig:   &tls.Config{Renegotiation: tls.RenegotiateFreelyAsClient, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true,
	},
}

type hifiSearchResponse struct {
	Data struct {
		Items []hifiTrack `json:"items"`
	} `json:"data"`
}

type hifiTrack struct {
	ID           int64  `json:"id"`
	ISRC         string `json:"isrc"`
	Duration     int    `json:"duration"`
	AudioQuality string `json:"audioQuality"`
}

// HifiTrack identifies an exact Tidal recording and its advertised quality.
type HifiTrack struct {
	ID           int64
	ISRC         string
	Duration     int
	AudioQuality string
}

// hifiStatusError is a gateway answer other than 200.
type hifiStatusError struct {
	status int
	body   string
}

func (e *hifiStatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.status, e.body)
}

// hifiLookup asks one gateway, unless its breaker is open. A 400 or 404 is an
// answer about the track; any other failure rests the gateway.
func hifiLookup(client *http.Client, base, path string, target any) error {
	hifiCircuit.Lock()
	resting := time.Now().Before(hifiCircuit.until[base])
	hifiCircuit.Unlock()
	if resting {
		return fmt.Errorf("gateway health breaker open")
	}
	err := hifiGet(client, strings.TrimRight(base, "/")+path, target)
	if err == nil || IsDownloadCancelledError(err) {
		return err
	}
	var status *hifiStatusError
	if errors.As(err, &status) && (status.status == http.StatusBadRequest || status.status == http.StatusNotFound) {
		return err
	}
	hifiCircuit.Lock()
	hifiCircuit.until[base] = time.Now().Add(hifiBreakerTimeout)
	hifiCircuit.Unlock()
	return err
}

func hifiGet(client *http.Client, endpoint string, target any) error {
	req, err := NewRequestWithDefaultHeaders(http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req = req.WithContext(ActiveDownloadContext())
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, zarzMaxResponseBody))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &hifiStatusError{status: resp.StatusCode, body: previewQobuzResponseBody(body, 160)}
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

// FindHifiTrackByISRC returns only the exact recording. A text or service
// match is never silently accepted in place of the requested ISRC.
func FindHifiTrackByISRC(isrc string) (HifiTrack, error) {
	isrc = strings.ToUpper(strings.TrimSpace(isrc))
	if isrc == "" {
		return HifiTrack{}, fmt.Errorf("Tidal ISRC lookup requires an ISRC")
	}
	var errs []string
	for _, base := range hifiBaseURLs {
		var response hifiSearchResponse
		if err := hifiLookup(hifiClient, base, fmt.Sprintf("/search/?i=%s&limit=25", url.QueryEscape(isrc)), &response); err != nil {
			if IsDownloadCancelledError(err) {
				return HifiTrack{}, err
			}
			errs = append(errs, fmt.Sprintf("%s: %v", base, err))
			continue
		}
		for _, item := range response.Data.Items {
			if item.ID > 0 && strings.EqualFold(strings.TrimSpace(item.ISRC), isrc) {
				return HifiTrack{ID: item.ID, ISRC: item.ISRC, Duration: item.Duration, AudioQuality: item.AudioQuality}, nil
			}
		}
		return HifiTrack{}, fmt.Errorf("Tidal found no track with ISRC %s", isrc)
	}
	if len(errs) == 0 {
		return HifiTrack{}, fmt.Errorf("no Tidal gateways configured")
	}
	return HifiTrack{}, fmt.Errorf("Tidal gateways unavailable: %s", strings.Join(errs, "; "))
}

func getHifiDownloadURL(client *http.Client, trackID int64, quality string) (string, error) {
	if !isTidalHiResQuality(quality) {
		quality = "LOSSLESS"
	} else {
		quality = "HI_RES_LOSSLESS"
	}
	var errs []string
	for _, base := range hifiBaseURLs {
		var response TidalAPIResponseV2
		if err := hifiLookup(client, base, fmt.Sprintf("/track/?id=%d&quality=%s", trackID, url.QueryEscape(quality)), &response); err != nil {
			if IsDownloadCancelledError(err) {
				return "", err
			}
			errs = append(errs, fmt.Sprintf("%s: %v", base, err))
			continue
		}
		if response.Data.TrackID != trackID {
			errs = append(errs, fmt.Sprintf("%s: returned track %d", base, response.Data.TrackID))
			continue
		}
		if !strings.EqualFold(response.Data.AssetPresentation, "FULL") {
			errs = append(errs, fmt.Sprintf("%s: not the full track (%q)", base, response.Data.AssetPresentation))
			continue
		}
		if response.Data.Manifest != "" {
			return "MANIFEST:" + response.Data.Manifest, nil
		}
		errs = append(errs, fmt.Sprintf("%s: no audio manifest", base))
	}
	if len(errs) == 0 {
		return "", fmt.Errorf("no Tidal gateways configured")
	}
	return "", fmt.Errorf("Tidal gateways unavailable: %s", strings.Join(errs, "; "))
}

// SetHifiFirst selects the independent Tidal gateways before spotbye and
// Zarz, avoiding their shared-service cooldown and browser check.
func (t *TidalDownloader) SetHifiFirst(enabled bool) {
	t.hifiFirst = enabled
}

// HifiFirst reports whether the independent gateways are asked first.
func (t *TidalDownloader) HifiFirst() bool {
	return t.hifiFirst
}
