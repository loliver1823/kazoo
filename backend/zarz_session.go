package backend

// zarz community backend (api.zarz.moe/v2), the live successor of the
// retired spotbye Qobuz and Amazon hosts. Same signed-session protocol
// family as spotbye (signed_session.go) with its own identity: namespace
// zarz-v2, ZARZ-HMAC-V1 signatures, X-Zarz- headers, a hosted /challenge
// page built from the bootstrap's challenge_id, and /session/refresh.
//
// Kazoo presents the official Qobuz extension identity (qobuz-web,
// platform extension) and keeps its own install id and session file.
//
// Downloads take a one-use ticket first: POST /tickets with
// sha256("<provider>:track:<lowercased resource>"), then the provider's
// /dl/<provider> call carries it in X-Zarz-Ticket. Failures come back as an
// error contract (error, code, origin, action, retryable, retry_mode,
// retry_after_seconds) that says whether to verify again, retry the same
// operation, or retry with a new ticket.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const zarzDefaultBaseURL = "https://api.zarz.moe/v2"

// zarzBaseURL is a variable so tests can point the backend at a local
// server.
var zarzBaseURL = zarzDefaultBaseURL

const (
	zarzTicketHeader = "X-Zarz-Ticket"
	// Responses are JSON: a URL, or a Tidal manifest of a few KB.
	zarzMaxResponseBody = 4 << 20
	// Per-request provider retries the gateway asks for (fetch.rs).
	zarzProviderRetries = 2
	// Cap on a provider-retry wait (protocol.rs provider_delay).
	zarzProviderMaxDelay = 120 * time.Second
)

// Pacer keys of the zarz routes, kept apart from spotbye's "Tidal" meter.
const (
	zarzQobuzService  = "Qobuz"
	zarzAmazonService = "Amazon"
	zarzTidalService  = "Tidal (zarz)"

	zarzAmazonProvider = "amazeamazeamaze"
)

// zarzProviders are the providers a pass for this identity (qobuz-web) covers.
// For the others the gateway answers 403 on Amazon tickets and 428
// VERIFY_REQUIRED on Tidal ones. The 428 reads as "the pass is gone", so asking
// for a Tidal song threw away the check someone had just done (measured
// 2026-12-31).
var zarzProviders = map[string]bool{"qbz": true}

const notWithThisPassText = "zarz only gives Qobuz songs"

var errNotWithThisPass = errors.New(notWithThisPassText)

func zarzAppVersion() string {
	return "qobuz-web@1.2.21"
}

var zarzSession = newZarzSession()

func newZarzSession() *signedSession {
	return &signedSession{cfg: signedSessionConfig{
		name:            "zarz",
		fileName:        "zarz_session.json",
		dir:             EnsureAppDir,
		baseURL:         func() string { return zarzBaseURL },
		appVersion:      zarzAppVersion,
		platform:        "extension",
		schemeLabel:     "ZARZ-HMAC-V1",
		headerPrefix:    "X-Zarz-",
		windowSeconds:   300,
		challengePath:   "/challenge",
		callbackVersion: "v2grant",
		refreshPath:     "/session/refresh",
		textRollingKey:  true,
		scoped:          true,
		grantFromPage:   true,
		onCleared: func() {
			resetCommunityPaceFor(zarzQobuzService, zarzAmazonService, zarzTidalService)
		},
	}}
}

// GetZarzHealthURL is the zarz gateway health check ({"status":"ok"}).
func GetZarzHealthURL() string {
	return strings.TrimRight(zarzBaseURL, "/") + "/health"
}

// IsZarzHealthURL reports whether target is the zarz health check.
func IsZarzHealthURL(target string) bool {
	return strings.TrimSpace(target) == GetZarzHealthURL()
}

type zarzErrorContract struct {
	Error             string `json:"error"`
	Code              string `json:"code"`
	Origin            string `json:"origin"`
	Action            string `json:"action"`
	Retryable         bool   `json:"retryable"`
	RetryMode         string `json:"retry_mode"`
	RetryAfterSeconds int    `json:"retry_after_seconds"`
}

// parseZarzErrorContract reads the error contract of a response body. A body
// that is not a contract yields the zero value (protocol.rs ErrorContract).
func parseZarzErrorContract(body []byte) zarzErrorContract {
	var c zarzErrorContract
	if json.Unmarshal(body, &c) != nil {
		return zarzErrorContract{}
	}
	c.Error = strings.TrimSpace(c.Error)
	c.Code = strings.ToUpper(strings.TrimSpace(c.Code))
	c.Origin = strings.ToLower(strings.TrimSpace(c.Origin))
	c.Action = strings.ToLower(strings.TrimSpace(c.Action))
	c.RetryMode = strings.ToLower(strings.TrimSpace(c.RetryMode))
	c.RetryAfterSeconds = max(c.RetryAfterSeconds, 0)
	return c
}

// gatewayAction is "bootstrap_session" (the session is gone) or "verify"
// (the session must pass a new challenge), else "".
func (c zarzErrorContract) gatewayAction(status int) string {
	switch {
	case status == http.StatusUnauthorized && c.Origin == "gateway" && c.Code == "SESSION_INVALID" && c.Action == "bootstrap_session":
		return "bootstrap_session"
	case status == http.StatusPreconditionRequired && c.Origin == "gateway" && c.Code == "VERIFY_REQUIRED" && c.Action == "verify":
		return "verify"
	}
	return ""
}

// providerRetry: the provider is briefly unavailable and the same request
// (same ticket) should be sent again.
func (c zarzErrorContract) providerRetry(status int) bool {
	return status == http.StatusServiceUnavailable && c.Origin == "provider" &&
		c.Code == "PROVIDER_UNAVAILABLE" && c.Retryable && c.RetryMode == "same_operation"
}

// requestAuthInvalid: the gateway rejected this request's signature.
func (c zarzErrorContract) requestAuthInvalid(status int) bool {
	return status == http.StatusForbidden && c.Origin == "gateway" &&
		c.Code == "REQUEST_AUTH_INVALID" && c.Action == ""
}

type zarzResponse struct {
	Status   int
	Header   http.Header
	Body     []byte
	Contract zarzErrorContract
}

// errZarzSessionRenewed: the session was replaced while a ticketed request
// was in flight. The ticket belongs to the old session, so the caller mints
// a new one rather than replaying it.
var errZarzSessionRenewed = errors.New("zarz session was renewed")

// zarzRetryExhaustedError: the server kept answering "try again later"
// until Kazoo stopped asking.
type zarzRetryExhaustedError struct{ err error }

func (e *zarzRetryExhaustedError) Error() string { return e.err.Error() }
func (e *zarzRetryExhaustedError) Unwrap() error { return e.err }

// isZarzTerminal reports whether a zarz failure would recur for every
// quality tier of the same track (no session, rate-limited, cancelled), so
// stepping down a tier would only spend another request.
func isZarzTerminal(err error) bool {
	var exhausted *zarzRetryExhaustedError
	return IsDownloadCancelledError(err) || IsSignedSessionError(err) || errors.As(err, &exhausted)
}

// send makes one signed request to the zarz gateway, applying the
// session-level contract (fetch.rs signed_fetch):
//   - 503 PROVIDER_UNAVAILABLE same_operation: resend, at most twice;
//   - 403 REQUEST_AUTH_INVALID: resend once if another request has since
//     replaced the session, else return the response;
//   - 401 SESSION_INVALID / 428 VERIFY_REQUIRED: drop the session and verify
//     again, once. A ticketed request returns errZarzSessionRenewed instead
//     of resending.
//
// Any other response is returned for the caller to judge.
func (s *signedSession) send(client *http.Client, method, path string, body []byte, headers map[string]string) (*zarzResponse, error) {
	renewed := false
	authRetried := false
	providerRetries := 0
	for {
		if err := CheckDownloadCancelled(); err != nil {
			return nil, err
		}
		record, err := s.ensure()
		if err != nil {
			return nil, fmt.Errorf("zarz verification failed: %w", err)
		}
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		// Bound to the executing download: removing or cancelling its queue
		// row aborts the request in flight, not just the next retry.
		req, err := http.NewRequestWithContext(ActiveDownloadContext(), method, s.endpoint(path), reader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", communityUserAgent())
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		if err := s.sign(req, record); err != nil {
			// Nothing unsigned is ever sent (AUD-029), and no quality tier
			// would sign any better.
			return nil, &signedSessionError{name: "zarz", err: fmt.Errorf("failed to sign zarz request: %w", err)}
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, zarzMaxResponseBody))
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		r := &zarzResponse{Status: resp.StatusCode, Header: resp.Header, Body: data, Contract: parseZarzErrorContract(data)}

		if r.Contract.providerRetry(r.Status) {
			if providerRetries >= zarzProviderRetries {
				return r, nil
			}
			providerRetries++
			delay := zarzProviderDelay(r)
			Dbgf("zarz provider unavailable, retrying the same request in %.0fs\n", delay.Seconds())
			if err := SleepWithDownloadContext(delay); err != nil {
				return nil, err
			}
			continue
		}
		if r.Contract.requestAuthInvalid(r.Status) {
			if latest, err := s.current(); err == nil && !authRetried &&
				s.usable(latest, time.Now()) && !latest.sameSession(record) {
				authRetried = true
				continue
			}
			return r, nil
		}
		action := r.Contract.gatewayAction(r.Status)
		if action == "" || renewed {
			return r, nil
		}
		renewed = true
		Notef("zarz refused the pass at %s: status %d, %s", path, r.Status, r.Contract.Code)
		s.invalidate(record)
		if _, ticketed := headers[zarzTicketHeader]; ticketed {
			return nil, errZarzSessionRenewed
		}
	}
}

// zarzProviderDelay is how long to wait before resending a request the
// provider asked for again: Retry-After, else retry_after_seconds, else 1 s,
// capped at 120 s.
func zarzProviderDelay(r *zarzResponse) time.Duration {
	if secs := retryAfterSeconds(r.Header); secs > 0 {
		return min(time.Duration(secs)*time.Second, zarzProviderMaxDelay)
	}
	if r.Contract.RetryAfterSeconds > 0 {
		return min(time.Duration(r.Contract.RetryAfterSeconds)*time.Second, zarzProviderMaxDelay)
	}
	return time.Second
}

// zarzResourceHash is the ticket's resource_hash. The server derives the same
// hash from the download body at consume time (url for Qobuz, asin for
// Amazon, id for Tidal), so the resource here must be that exact value.
func zarzResourceHash(provider, resource string) string {
	sum := sha256.Sum256([]byte(provider + ":track:" + strings.ToLower(strings.TrimSpace(resource))))
	return hex.EncodeToString(sum[:])
}

func parseZarzTicket(body []byte) (string, error) {
	var parsed struct {
		TicketID string `json:"ticket_id"`
		Ticket   string `json:"ticket"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("zarz ticket response is not valid JSON: %w", err)
	}
	ticket := firstNonEmptyQobuzValue(parsed.TicketID, parsed.Ticket)
	if ticket == "" {
		return "", fmt.Errorf("zarz ticket response is missing ticket_id")
	}
	return ticket, nil
}

// zarzProviderRequest mints a download ticket and posts payload to the
// provider route, retrying what the server says is retryable. A response it
// does not retry is returned as is, for the caller to read or report.
func zarzProviderRequest(client *http.Client, service, provider, resource, path string, payload []byte) (*zarzResponse, error) {
	if !zarzProviders[provider] {
		return nil, errNotWithThisPass // before anyone is asked for a check
	}
	ticketBody, err := json.Marshal(map[string]string{
		"capability":    "download_ticket",
		"provider":      provider,
		"resource_hash": zarzResourceHash(provider, resource),
	})
	if err != nil {
		return nil, err
	}

	ticket := ""
	renewals := 0
	var lastErr error
	for attempt := 0; attempt <= communityRateLimitMaxRetries; attempt++ {
		// Wait out the learned meter first (community_pacer.go).
		if delay := communityPaceDelay(service); delay > 0 {
			Dbgf("%s pacing: next download in %.0fs\n", service, delay.Seconds())
			SetRateLimitCooldown(delay.Seconds())
			sleepErr := SleepWithDownloadContext(delay)
			ClearRateLimitCooldown()
			if sleepErr != nil {
				return nil, sleepErr
			}
		}

		stage := service + " zarz download"
		var r *zarzResponse
		if ticket == "" {
			stage = service + " zarz ticket"
			r, err = zarzSession.send(client, http.MethodPost, "/tickets", ticketBody, nil)
			if err != nil {
				return nil, err
			}
			if r.Status == http.StatusOK {
				if ticket, err = parseZarzTicket(r.Body); err != nil {
					return nil, err
				}
				r = nil
				stage = service + " zarz download"
			}
		}
		if r == nil {
			r, err = zarzSession.send(client, http.MethodPost, path, payload, map[string]string{zarzTicketHeader: ticket})
			if errors.Is(err, errZarzSessionRenewed) {
				ticket = ""
				renewals++
				if renewals > 1 {
					// Verifying yet again would only prompt the user again.
					return nil, &signedSessionError{name: "zarz", err: fmt.Errorf("%s: zarz refused the session again right after verification", stage)}
				}
				attempt-- // a renewed session is not a retry
				continue
			}
			if err != nil {
				return nil, err
			}
		}

		wait, retry := zarzRetryWait(r, attempt)
		if !retry {
			ClearRateLimitCooldown()
			if r.Status != http.StatusTooManyRequests {
				noteCommunityAccepted(service)
			}
			if stage != service+" zarz download" {
				return nil, zarzStatusError(stage, r)
			}
			if r.Status == http.StatusOK {
				zarzSession.given.Add(1)
			}
			return r, nil
		}
		if r.Status == http.StatusTooManyRequests {
			noteCommunityRefused(service, wait)
		}
		lastErr = zarzStatusError(stage, r)
		// A ticket is single use; only poll_existing keeps the one that owns
		// the provider operation.
		if r.Contract.RetryMode != "poll_existing" {
			ticket = ""
		}
		if attempt == communityRateLimitMaxRetries {
			break
		}
		Dbgf("%s: %v; waiting %.0fs before retry (%d/%d)\n", service, lastErr, wait.Seconds(), attempt+1, communityRateLimitMaxRetries)
		SetRateLimitCooldown(wait.Seconds())
		// A daily gateway quota must not leave a large unattended batch
		// sleeping on its first track. Preserve the cooldown, record this
		// track as a retryable failure and let the next pass try it later.
		if wait > 10*time.Minute {
			return nil, &zarzRetryExhaustedError{err: lastErr}
		}
		if sleepErr := SleepWithDownloadContext(wait); sleepErr != nil {
			ClearRateLimitCooldown()
			return nil, sleepErr
		}
		ClearRateLimitCooldown()
	}
	return nil, &zarzRetryExhaustedError{err: lastErr}
}

// zarzRetryWait decides whether a failed response is worth asking again and
// how long to wait first (qobuz-web fetchProviderDownloadInfo). 429 and
// gateway errors are retried unless the error contract says otherwise: a
// contract code without retryable, or a retry_mode other than new_ticket /
// poll_existing (same_operation was already retried by send), ends it.
func zarzRetryWait(r *zarzResponse, attempt int) (time.Duration, bool) {
	if r.Status >= 200 && r.Status <= 299 {
		return 0, false
	}
	c := r.Contract
	retryable := c.Retryable
	switch r.Status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		retryable = true
	}
	switch c.RetryMode {
	case "", "new_ticket", "poll_existing":
	default:
		retryable = false
	}
	if c.Code != "" && !c.Retryable {
		retryable = false
	}
	if !retryable {
		return 0, false
	}
	if r.Status == http.StatusTooManyRequests {
		if retryAfterSeconds(r.Header) == 0 && c.RetryAfterSeconds > 0 {
			return time.Duration(c.RetryAfterSeconds)*time.Second + communityPaceGuard, true
		}
		return communityRetryAfter(&http.Response{Header: r.Header}), true
	}
	backoff := time.Duration(attempt+1) * 5 * time.Second
	return max(backoff, time.Duration(retryAfterSeconds(r.Header))*time.Second,
		time.Duration(c.RetryAfterSeconds)*time.Second), true
}

// zarzErrorMessage is the server's explanation of a failed response.
func zarzErrorMessage(r *zarzResponse) string {
	message := r.Contract.Error
	if message == "" {
		var parsed struct {
			Message string `json:"message"`
			Detail  string `json:"detail"`
		}
		if json.Unmarshal(r.Body, &parsed) == nil {
			message = firstNonEmptyQobuzValue(parsed.Message, parsed.Detail)
		}
	}
	if message == "" {
		message = previewQobuzResponseBody(r.Body, 200)
	}
	if r.Contract.Code != "" && !strings.Contains(message, r.Contract.Code) {
		message = strings.TrimSpace(message + " (" + r.Contract.Code + ")")
	}
	return message
}

func zarzStatusError(what string, r *zarzResponse) error {
	return fmt.Errorf("%s returned status %d: %s", what, r.Status, zarzErrorMessage(r))
}

// zarzPayloadError reports an error a 200 response carries in its body.
func zarzPayloadError(body []byte) string {
	var parsed struct {
		Error   string `json:"error"`
		Detail  string `json:"detail"`
		Success *bool  `json:"success"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return ""
	}
	if msg := firstNonEmptyQobuzValue(parsed.Error, parsed.Detail); msg != "" {
		return msg
	}
	if parsed.Success != nil && !*parsed.Success {
		return firstNonEmptyQobuzValue(parsed.Message, "provider returned success=false")
	}
	return ""
}
