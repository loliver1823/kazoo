package backend

// Signed-session client shared by the community download backends.
//
// Both backends speak one protocol family: a bootstrap call, a Turnstile
// challenge the user completes in their own browser, a grant that comes back
// to a localhost callback, a grant -> session exchange, then HMAC-signed
// requests keyed by a rolling key that changes every time window. What
// differs per backend (scheme label, header prefix, identity, refresh
// support, how the challenge URL is built) lives in signedSessionConfig, so
// the spotbye session (community_session.go) and the zarz session
// (zarz_session.go) run the same code.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// A session this close to expiry is treated as gone, so a request is
	// never signed with credentials that lapse while it is in flight.
	signedSessionSkew = 5 * time.Minute
	// How long a challenge waits for the user. The zarz challenge itself
	// expires after 300 s (bootstrap "expires_in").
	signedSessionVerifyTimeout = 5 * time.Minute
	// Renew well before the advertised expiry. Zarz can invalidate a session
	// early, so waiting for the final hour lets unattended batches fall back
	// into another Cloudflare challenge unnecessarily.
	signedSessionRefreshWindow = 4 * time.Hour
	// While a session still works, prepare its replacement, at most once per
	// window. The gateway can revoke a session before its advertised expiry.
	signedSessionPreverifyWindow = 30 * time.Minute
	// A failed refresh is not retried on every request.
	signedSessionRefreshBackoff = 5 * time.Minute
	// A verification that was not completed is not reopened for this long;
	// downloads use other sources meanwhile. Each further unfinished one in
	// a row doubles it, up to the cap, so an unattended queue opens a tab
	// about once an hour rather than every quarter hour.
	signedSessionVerifyCooldown    = 10 * time.Minute
	signedSessionVerifyCooldownMax = time.Hour
	// Bodies the session endpoints return are small JSON objects.
	signedSessionMaxBody = 64 * 1024
)

type signedSessionConfig struct {
	// name labels logs and errors ("community", "zarz").
	name string
	// fileName is the session record inside dir.
	fileName string
	// dir resolves the directory holding the record (the app dir).
	dir func() (string, error)
	// baseURL is where /bootstrap and /session/* live.
	baseURL    func() string
	appVersion func() string
	platform   string
	// schemeLabel is the first line of the signing input; headerPrefix
	// prefixes Session, Timestamp, Nonce, Body-SHA256, Signature,
	// App-Version and Platform.
	schemeLabel   string
	headerPrefix  string
	windowSeconds int64
	// challengePath turns a bare challenge_id into the server's hosted
	// challenge page (<base><challengePath>?id=…&cb=…). Empty means the
	// bootstrap must return the challenge URL itself.
	challengePath string
	// callbackVersion, when set, is sent to the challenge page inside the
	// callback URL as cb_version.
	callbackVersion string
	// refreshPath enables proactive refresh of a session close to expiry.
	refreshPath string
	// textRollingKey keys the request signature with the base64url text of
	// the rolling HMAC rather than its raw 32 bytes.
	textRollingKey bool
	// scoped binds the stored session to baseURL, appVersion and platform:
	// a session minted for another identity is dropped, not replayed.
	scoped bool
	// onCleared runs after credentials are dropped.
	onCleared func()
	// grantFromPage collects the grant from the challenge page itself once
	// the user has passed the check. The zarz server keeps only mornye://
	// callbacks (measured 2026-11-03: it renders any other cb as empty), so
	// its page can never call Kazoo back; a solved challenge's page carries
	// the grant for whoever holds the link (its self-heal "redeliverGrant").
	grantFromPage bool
}

type signedSession struct {
	cfg signedSessionConfig

	mu          sync.Mutex
	lastRefresh time.Time
	// verifyFailedAt starts the cooldown after a verification that was not
	// completed (timed out, refused, or the server failed); zero otherwise.
	// verifyFailures counts those in a row, verifyErr is why the last one
	// failed, and verifyPrompted whether it got as far as showing the check.
	verifyFailedAt time.Time
	verifyFailures int
	verifyErr      error
	verifyPrompted bool
	// refusedUntil: the server said there were too many checks. Asking again
	// before then, even when the user wants to, only makes it longer.
	refusedUntil time.Time
	// goneUntil: the address answers with an ordinary web page, so the service
	// is no longer there. askedAt is when a home server last looked for itself.
	goneUntil, askedAt time.Time
	// lastPreverify is when the last early replacement check started.
	lastPreverify time.Time
	// personPassedAt is when someone last completed a check. A pass refused
	// soon after says the service won't have us, however often they try.
	// One refusal may be a hiccup and is checked again (passRefusals); a
	// second one is not worth asking anyone for a third time.
	personPassedAt time.Time
	passRefusals   int
	passRefused    bool
	// given counts the songs that came with the current or last pass. A
	// service may end a pass after a batch: then it worked, and the next check
	// is worth asking for at once.
	given atomic.Int32
}

const (
	passFreshFor     = 10 * time.Minute
	passRefusedText  = "the check was passed, but the service then refused"
	passRefusedPause = 30 * time.Minute
)

// verifyCooldownLocked is how long the current run of unfinished
// verifications keeps the next one from opening.
func (s *signedSession) verifyCooldownLocked() time.Duration {
	cooldown := signedSessionVerifyCooldown
	for i := 1; i < s.verifyFailures && cooldown < signedSessionVerifyCooldownMax; i++ {
		cooldown *= 2
	}
	return min(cooldown, signedSessionVerifyCooldownMax)
}

// verifySucceededLocked ends the cooldown.
func (s *signedSession) verifySucceededLocked() {
	s.verifyFailedAt, s.verifyFailures = time.Time{}, 0
	s.passRefused = false
	s.given.Store(0)
	if s.verifyPrompted {
		s.personPassedAt = time.Now()
	}
}

type signedSessionRecord struct {
	InstallID     string `json:"install_id"`
	SessionID     string `json:"session_id,omitempty"`
	SessionSecret string `json:"session_secret,omitempty"`
	ExpiresAt     string `json:"expires_at,omitempty"`
	BaseURL       string `json:"base_url,omitempty"`
	AppVersion    string `json:"app_version,omitempty"`
	Platform      string `json:"platform,omitempty"`
}

// signedSessionCredentials is the session part of bootstrap, exchange and
// refresh responses.
type signedSessionCredentials struct {
	SessionID     string `json:"session_id"`
	SessionSecret string `json:"session_secret"`
	ExpiresAt     string `json:"expires_at"`
}

func (c signedSessionCredentials) complete() bool {
	return c.SessionID != "" && c.SessionSecret != "" && c.ExpiresAt != ""
}

// signedSessionError means no session could be established: the bootstrap
// failed, the user did not finish the challenge, or the exchange was
// refused. Retrying the same download at a lower quality cannot fix it.
type signedSessionError struct {
	name string
	err  error
	// unprompted is set when it failed before any check was shown: the
	// server was down, so the user has not left a prompt unanswered.
	unprompted bool
}

func (e *signedSessionError) Error() string { return e.err.Error() }
func (e *signedSessionError) Unwrap() error { return e.err }

// IsSignedSessionError reports whether err means a community backend could
// not establish a verified session.
func IsSignedSessionError(err error) bool {
	var target *signedSessionError
	return errors.As(err, &target)
}

// leftPromptUnanswered reports whether err means a check was shown and not
// completed, so opening another backend's check now would nag.
func leftPromptUnanswered(err error) bool {
	var target *signedSessionError
	return errors.As(err, &target) && !target.unprompted
}

var (
	communityBrowserMu        sync.RWMutex
	communityBrowserOpen      func(string)
	communityWindowForeground func()
)

// SetCommunityVerificationHandlers wires how a verification challenge URL is
// opened (Wails BrowserOpenURL, OS shell, plus a frontend event in serve
// mode) and how the app window is brought back after the user completes it.
// Every signed-session backend shares these handlers.
func SetCommunityVerificationHandlers(openBrowser func(string), foreground func()) {
	communityBrowserMu.Lock()
	communityBrowserOpen = openBrowser
	communityWindowForeground = foreground
	communityBrowserMu.Unlock()
}

func (s *signedSession) path() (string, error) {
	dirFn := s.cfg.dir
	if dirFn == nil {
		dirFn = EnsureAppDir
	}
	dir, err := dirFn()
	if err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0700)
	return filepath.Join(dir, s.cfg.fileName), nil
}

func (s *signedSession) loadLocked() (*signedSessionRecord, error) {
	path, err := s.path()
	if err != nil {
		return nil, err
	}
	record := &signedSessionRecord{}
	if data, readErr := os.ReadFile(path); readErr == nil {
		_ = json.Unmarshal(data, record)
	}
	changed := false
	if strings.TrimSpace(record.InstallID) == "" {
		// AUD-029: no entropy, no install ID — and nothing is written, so
		// a predictable ID can never be persisted.
		installID, err := communityRandomHex(16)
		if err != nil {
			return nil, err
		}
		record.InstallID = installID
		changed = true
	}
	if s.cfg.scoped {
		base, version, platform := strings.TrimSpace(s.cfg.baseURL()), s.cfg.appVersion(), s.cfg.platform
		if record.BaseURL != base || record.AppVersion != version || record.Platform != platform {
			if record.BaseURL != "" || record.AppVersion != "" || record.Platform != "" {
				Dbgf("%s session was issued for %s %s; it will be verified again\n", s.cfg.name, record.AppVersion, record.Platform)
				record.clearCredentials()
			}
			record.BaseURL, record.AppVersion, record.Platform = base, version, platform
			changed = true
		}
	}
	if changed {
		if err := s.saveLocked(record); err != nil {
			return nil, err
		}
	}
	s.notePass(record)
	return record, nil
}

func (s *signedSession) saveLocked(record *signedSessionRecord) error {
	path, err := s.path()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	tempPath := path + ".tmp"
	if err := os.WriteFile(tempPath, data, 0600); err != nil {
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	s.notePass(record)
	return os.Chmod(path, 0600)
}

func (r *signedSessionRecord) clearCredentials() {
	r.SessionID = ""
	r.SessionSecret = ""
	r.ExpiresAt = ""
}

func (r *signedSessionRecord) apply(c signedSessionCredentials) {
	r.SessionID = c.SessionID
	r.SessionSecret = c.SessionSecret
	r.ExpiresAt = c.ExpiresAt
}

func (r *signedSessionRecord) sameSession(other *signedSessionRecord) bool {
	return r != nil && other != nil && r.SessionID != "" &&
		r.SessionID == other.SessionID && r.SessionSecret == other.SessionSecret
}

// parseSessionExpiry reads expires_at. ok is false when it does not parse.
func parseSessionExpiry(value string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	return t, err == nil
}

// usable reports whether the record can sign requests now. An expiry that
// does not parse does not expire the session (protocol.rs usable); the
// server says so with SESSION_INVALID when it does lapse.
func (s *signedSession) usable(record *signedSessionRecord, now time.Time) bool {
	if record == nil || strings.TrimSpace(record.SessionID) == "" || strings.TrimSpace(record.SessionSecret) == "" {
		return false
	}
	expiresAt, ok := parseSessionExpiry(record.ExpiresAt)
	return !ok || expiresAt.Sub(now) > signedSessionSkew
}

func (s *signedSession) refreshDueLocked(record *signedSessionRecord, now time.Time) bool {
	if s.cfg.refreshPath == "" || !s.usable(record, now) {
		return false
	}
	expiresAt, ok := parseSessionExpiry(record.ExpiresAt)
	if !ok || expiresAt.Sub(now) > signedSessionRefreshWindow {
		return false
	}
	return s.lastRefresh.IsZero() || now.Sub(s.lastRefresh) >= signedSessionRefreshBackoff
}

func (s *signedSession) preverifyDueLocked(record *signedSessionRecord, now time.Time) bool {
	if ChecksNeedAPerson.Load() {
		return false // an early check there would only hold up the queue
	}
	if now.Sub(s.lastPreverify) < signedSessionPreverifyWindow || !s.usable(record, now) {
		return false
	}
	expiresAt, ok := parseSessionExpiry(record.ExpiresAt)
	return ok && expiresAt.Sub(now) <= signedSessionPreverifyWindow
}

// preverifyNextLocked prepares the next session while the current one remains
// usable. The caller keeps the current one; later callers wait for the check
// and go on with the current session if it fails. A failed check is not
// repeated for every track that follows.
func (s *signedSession) preverifyNextLocked() {
	s.lastPreverify = time.Now()
	go func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		record, err := s.loadLocked()
		if err != nil || !s.usable(record, time.Now()) {
			return
		}
		if err := s.establishLocked(record); err != nil {
			Dbgf("%s replacement verification not ready: %v\n", s.cfg.name, err)
			return
		}
		s.lastRefresh = time.Time{}
		Dbgf("%s replacement verification prepared before expiry\n", s.cfg.name)
	}()
}

// current returns the stored record without verifying anything.
func (s *signedSession) current() (*signedSessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

// hasUsableSession reports whether a verified session is stored, so asking
// this backend costs no human verification.
func (s *signedSession) hasUsableSession() bool {
	record, err := s.current()
	return err == nil && s.usable(record, time.Now())
}

// ensure returns a usable session, refreshing one close to expiry and
// running the browser verification when there is none. Concurrent callers
// wait on the same verification.
func (s *signedSession) ensure() (*signedSessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if err != nil {
		return nil, &signedSessionError{name: s.cfg.name, err: err}
	}
	if s.refreshDueLocked(record, time.Now()) {
		s.refreshLocked(record)
	}
	if s.usable(record, time.Now()) {
		if s.preverifyDueLocked(record, time.Now()) {
			s.preverifyNextLocked()
		}
		return record, nil
	}
	if s.cfg.name == "community" {
		// Nobody is asked to do a check for a service that is gone.
		if ChecksNeedAPerson.Load() && !checkWanted.Load() && time.Since(s.askedAt) > time.Hour && time.Now().After(s.goneUntil) {
			s.askedAt = time.Now()
			_, _ = s.bootstrap(record)
		}
		if time.Now().Before(s.goneUntil) {
			return nil, &signedSessionError{name: s.cfg.name, err: errServiceGone, unprompted: true}
		}
	}
	if err := checkPostponed(); err != nil {
		return nil, &signedSessionError{name: s.cfg.name, err: err, unprompted: true}
	}
	if wait := time.Until(s.refusedUntil); wait > 0 {
		reason := checkRefusedText
		if s.passRefused {
			reason = passRefusedText
		}
		return nil, &signedSessionError{name: s.cfg.name, unprompted: true, err: fmt.Errorf(
			"%s; asking again in %d min", reason, int(math.Ceil(wait.Minutes())))}
	}
	// After a verification that was not completed, the callers queued
	// behind it (and the rest of the queue) fall back to other sources for
	// a while instead of each opening another browser tab.
	if !s.verifyFailedAt.IsZero() {
		if wait := s.verifyCooldownLocked() - time.Since(s.verifyFailedAt); wait > 0 {
			// Callers wrap this as "<name> verification failed: …".
			reason := "browser check not completed"
			if !s.verifyPrompted {
				reason = s.verifyErr.Error()
			}
			return nil, &signedSessionError{name: s.cfg.name, unprompted: !s.verifyPrompted, err: fmt.Errorf(
				"%s; asking again in %d min", reason, int(wait.Minutes())+1)}
		}
	}
	s.verifyPrompted = false
	if err := s.establishLocked(record); err != nil {
		if !errors.Is(err, ErrDownloadCancelled) && !errors.Is(err, errServiceGone) {
			Notef("check for %s not completed: %v", s.cfg.name, err)
			s.verifyFailedAt, s.verifyErr = time.Now(), err
			s.verifyFailures++
			cooldown := s.verifyCooldownLocked()
			var refused *checkRefusedError
			if errors.As(err, &refused) {
				cooldown = max(cooldown, refused.wait)
				s.refusedUntil, s.passRefused = time.Now().Add(cooldown), false
				s.noteRefusal()
				err = fmt.Errorf("%w; asking again in %d min", err, int(cooldown.Minutes()))
			}
			notifyVerificationFailed(s.cfg.name, s.verifyErr, cooldown)
		}
		return nil, &signedSessionError{name: s.cfg.name, err: err, unprompted: !s.verifyPrompted}
	}
	s.verifySucceededLocked()
	Notef("check for %s passed (by a person: %v), pass lasts until %s", s.cfg.name, s.verifyPrompted, record.ExpiresAt)
	return record, nil
}

// ChecksNeedAPerson is set on a home server. A browser there has no screen, and
// a check it tries by itself only uses up the tries of whoever is asked next.
var ChecksNeedAPerson atomic.Bool

// checkPostponed is the reason not to ask for a check yet, or nil. While the
// source without a check only has its hourly limit reached, waiting for it
// beats calling someone to the screen. A check is only good for a few minutes
// and each one counts as a try, so a home server opens none until somebody
// says they are there (StartVerification).
func checkPostponed() error {
	if !ChecksNeedAPerson.Load() || checkWanted.Load() {
		return nil
	}
	if left := time.Until(time.UnixMilli(arcodLimitUntil.Load())); left > 0 {
		return fmt.Errorf("%s, trying again in about %d minutes", hourlyLimitText, int(left.Minutes())+1)
	}
	return errors.New("browser check not completed, " + waitForPersonText + "; asking again in 60 min")
}

const (
	serviceGoneText = "this service is no longer there"
	serviceGoneFor  = 24 * time.Hour
)

var errServiceGone = errors.New(serviceGoneText)

const waitForPersonText = "waiting for someone to start it"

// checkRefusedError: the server wants no more checks for a while.
type checkRefusedError struct{ wait time.Duration }

func (e *checkRefusedError) Error() string { return checkRefusedText }

const (
	checkRefusedText = "too many check attempts"
	// How long to leave the server alone when it doesn't say.
	checkRefusedWait = 30 * time.Minute
	// A longer Retry-After than this is not waited out with the queue on hold.
	checkRetryInline = 20 * time.Second
)

// newCheckRefused reads how long from Retry-After, if the server gave one.
func newCheckRefused(header http.Header) *checkRefusedError {
	if secs := retryAfterSeconds(header); secs > 0 {
		return &checkRefusedError{wait: min(time.Duration(secs)*time.Second+time.Minute, 6*time.Hour)}
	}
	return &checkRefusedError{wait: checkRefusedWait}
}

const hourlyLimitText = "hourly limit cooldown"

// checkWanted is set when the user asked for the check: it is shown at once
// instead of after the hidden browser had its try. It lapses, so that a check
// no song needed just then does not open later with nobody there.
var checkWanted checkRequest

const checkRequestLasts = 3 * time.Minute

type checkRequest struct{ atMs atomic.Int64 }

func (r *checkRequest) Load() bool {
	at := r.atMs.Load()
	return at != 0 && getCurrentTimeMillis()-at < checkRequestLasts.Milliseconds()
}

func (r *checkRequest) Store(wanted bool) { r.Swap(wanted) }

func (r *checkRequest) Swap(wanted bool) (was bool) {
	was = r.Load()
	if wanted {
		r.atMs.Store(getCurrentTimeMillis())
	} else {
		r.atMs.Store(0)
	}
	return was
}

// StartVerification opens the browser check again, now, for the tracks that
// wait for it.
func StartVerification() {
	for _, s := range []*signedSession{zarzSession, communitySession} {
		if !s.mu.TryLock() {
			continue // a check is open already
		}
		s.verifyFailedAt = time.Time{}
		s.mu.Unlock()
	}
	// A refusal (refusedUntil) stands: asking sooner would only be refused.
	checkWanted.Store(true)
	ResumeAfterCheck()
}

// clearCredentials drops the stored session (keeping the install id).
func (s *signedSession) clearCredentials() {
	s.invalidate(nil)
}

// invalidate drops the stored session. With used set, it only drops it if
// it is still the one used, so a session another download just verified is
// not thrown away because an older request failed.
func (s *signedSession) invalidate(used *signedSessionRecord) {
	s.mu.Lock()
	cleared := false
	record, err := s.loadLocked()
	if err == nil && (used == nil || record.sameSession(used)) {
		record.clearCredentials()
		_ = s.saveLocked(record)
		cleared = true
		if n := s.given.Load(); n > 0 {
			s.passRefusals = 0 // used up, not refused
			if !s.personPassedAt.IsZero() {
				Notef("the %s pass ended after %d songs in %v", s.cfg.name, n, time.Since(s.personPassedAt).Round(time.Second))
			}
		} else if s.personPassedAt.IsZero() || time.Since(s.personPassedAt) > passFreshFor {
			s.passRefusals = 0
		} else if s.passRefusals++; s.passRefusals >= 2 {
			s.refusedUntil, s.passRefused, s.passRefusals = time.Now().Add(passRefusedPause), true, 0
			s.noteRefusal()
		}
	}
	s.mu.Unlock()
	if cleared && s.cfg.onCleared != nil {
		s.cfg.onCleared()
	}
}

// httpClient carries the session's own requests (bootstrap, exchange,
// refresh). Each request is bound to the executing download's context, so
// removing or cancelling that queue row aborts it at once.
func (s *signedSession) httpClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second}
}

func (s *signedSession) endpoint(path string) string {
	return strings.TrimRight(strings.TrimSpace(s.cfg.baseURL()), "/") + "/" + strings.TrimLeft(path, "/")
}

func (s *signedSession) establishLocked(record *signedSessionRecord) error {
	base := strings.TrimSpace(s.cfg.baseURL())
	if base == "" {
		return fmt.Errorf("verification endpoint is unavailable")
	}

	// AUD-029: a guessable state would let any local page forge the grant
	// callback, so without entropy the verification stops here, before a
	// listener is opened or anything is sent.
	callbackState, err := communityRandomHex(16)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("failed to start verification callback: %w", err)
	}
	defer listener.Close()
	callback := url.URL{
		Scheme: "http",
		Host:   fmt.Sprintf("127.0.0.1:%d", listener.Addr().(*net.TCPAddr).Port),
		Path:   "/session-grant",
	}
	callbackQuery := url.Values{}
	if s.cfg.callbackVersion != "" {
		callbackQuery.Set("cb_version", s.cfg.callbackVersion)
	}
	callbackQuery.Set("state", callbackState)
	callback.RawQuery = callbackQuery.Encode()

	grants, stop := serveSessionGrantCallback(listener, callbackState)
	defer stop()

	boot, err := s.bootstrap(record)
	if err != nil {
		return err
	}
	if boot.complete() {
		// The server trusted this install without a challenge.
		record.apply(boot.signedSessionCredentials)
		return s.saveLocked(record)
	}
	challengeURL, err := s.challengeURL(boot, callback.String())
	if err != nil {
		return err
	}

	communityBrowserMu.RLock()
	openBrowser := installVisibleVerificationHandler(communityBrowserOpen)
	communityBrowserMu.RUnlock()
	if openBrowser == nil {
		return fmt.Errorf("browser integration is not ready")
	}
	// The grant comes back to the callback, or is pasted into Kazoo when the
	// page stops at "copy this link" (SubmitVerificationGrant).
	pending := beginPendingVerification(s, callbackState, challengeURL.String())
	outcome := fmt.Errorf("verification did not finish")
	defer func() {
		pending.finish(outcome)
		CloseVisibleVerificationBrowser(challengeURL.String())
	}()

	Dbgf("%s verification required — opening %s\n", s.cfg.name, challengeURL.Host)
	s.verifyPrompted = true
	SetCurrentItemNote("Waiting for a quick check that a person is asking")
	openVerificationBrowser(challengeURL.String(), pending, openBrowser)
	if s.cfg.grantFromPage {
		stopPolling := s.pollChallengePage(challengeURL.String(), pending)
		defer stopPolling()
	}

	grant, err := waitForSessionGrant(grants, pending, signedSessionVerifyTimeout)
	if err != nil {
		outcome = err
		return err
	}
	exchanged, err := s.exchange(record, grant)
	if err != nil {
		outcome = err
		return err
	}
	record.apply(*exchanged)
	s.lastRefresh = time.Time{}
	if err := s.saveLocked(record); err != nil {
		outcome = err
		return err
	}
	outcome = nil
	Dbgf("%s verification complete\n", s.cfg.name)
	notifyVerified()
	return nil
}

type signedSessionBootstrap struct {
	signedSessionCredentials
	AuthURL      string `json:"auth_url"`
	ChallengeURL string `json:"challenge_url"`
	ChallengeID  string `json:"challenge_id"`
}

func (s *signedSession) bootstrap(record *signedSessionRecord) (*signedSessionBootstrap, error) {
	bootstrapURL, err := url.Parse(s.endpoint("/bootstrap"))
	if err != nil {
		return nil, err
	}
	query := bootstrapURL.Query()
	query.Set("install_id", record.InstallID)
	query.Set("app_version", s.cfg.appVersion())
	query.Set("platform", s.cfg.platform)
	bootstrapURL.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ActiveDownloadContext(), http.MethodGet, bootstrapURL.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", communityUserAgent())
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("verification bootstrap failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, signedSessionMaxBody))
	if resp.StatusCode == http.StatusTooManyRequests {
		refused := newCheckRefused(resp.Header)
		Notef("%s refused to start a check, to be left alone for %v", s.cfg.name, refused.wait)
		return nil, refused
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("verification bootstrap returned HTTP %d%s", resp.StatusCode, signedSessionErrorDetail(resp, body))
	}
	var result signedSessionBootstrap
	if err := json.Unmarshal(body, &result); err != nil {
		if s.cfg.name == "community" {
			Notef("%s answers with a web page, leaving it alone for a day", s.cfg.name)
			s.goneUntil = time.Now().Add(serviceGoneFor)
			return nil, errServiceGone
		}
		return nil, fmt.Errorf("verification bootstrap response is not valid JSON: %w", err)
	}
	return &result, nil
}

// challengeURL is the page the user completes. A ready-made URL from the
// server (spotbye) gets the callback appended; a bare challenge_id (zarz)
// becomes the server's hosted challenge page (protocol.rs challenge_url).
func (s *signedSession) challengeURL(boot *signedSessionBootstrap, callback string) (*url.URL, error) {
	var target *url.URL
	if raw := strings.TrimSpace(firstNonEmptyQobuzValue(boot.AuthURL, boot.ChallengeURL)); raw != "" {
		parsed, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("verification service returned an invalid challenge URL")
		}
		target = parsed
	} else if id := strings.TrimSpace(boot.ChallengeID); id != "" && s.cfg.challengePath != "" {
		parsed, err := url.Parse(s.endpoint(s.cfg.challengePath))
		if err != nil {
			return nil, fmt.Errorf("verification challenge URL is invalid: %w", err)
		}
		query := parsed.Query()
		query.Set("id", id)
		parsed.RawQuery = query.Encode()
		target = parsed
	} else {
		return nil, fmt.Errorf("verification bootstrap returned neither a session nor a challenge")
	}
	if !safeChallengeURL(target) {
		return nil, fmt.Errorf("verification service returned an invalid challenge URL")
	}
	query := target.Query()
	query.Set("cb", callback)
	target.RawQuery = query.Encode()
	return target, nil
}

// safeChallengeURL only lets the verification open an https page (or a
// loopback http one), never another scheme in the user's browser.
func safeChallengeURL(u *url.URL) bool {
	if u == nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}

func (s *signedSession) exchange(record *signedSessionRecord, grant string) (*signedSessionCredentials, error) {
	payload, _ := json.Marshal(map[string]string{
		"grant": grant, "install_id": record.InstallID,
		"app_version": s.cfg.appVersion(), "platform": s.cfg.platform,
	})
	// A 429 here is retried twice after a short Retry-After (exchange.rs
	// exchange_owned); a long one would hold up the whole queue.
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ActiveDownloadContext(), http.MethodPost, s.endpoint("/session/exchange"), bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", communityUserAgent())
		resp, err := s.httpClient().Do(req)
		if err != nil {
			return nil, fmt.Errorf("session exchange failed: %w", err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, signedSessionMaxBody))
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			wait := time.Duration(max(retryAfterSeconds(resp.Header), 1)) * time.Second
			if attempt >= 2 || wait > checkRetryInline {
				Notef("%s took the check but refused to exchange it, to be left alone for %v", s.cfg.name, wait)
				return nil, newCheckRefused(resp.Header)
			}
			if err := SleepWithDownloadContext(wait); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return nil, fmt.Errorf("session exchange returned HTTP %d%s", resp.StatusCode, signedSessionErrorDetail(resp, body))
		}
		var result signedSessionCredentials
		if err := json.Unmarshal(body, &result); err != nil {
			return nil, fmt.Errorf("session exchange response is not valid JSON: %w", err)
		}
		if !result.complete() {
			return nil, fmt.Errorf("session exchange response is incomplete")
		}
		return &result, nil
	}
}

// refreshLocked renews a session close to expiry (exchange.rs refresh).
// Failure is not fatal: the current session stays in use until it lapses.
func (s *signedSession) refreshLocked(record *signedSessionRecord) {
	s.lastRefresh = time.Now()
	payload, _ := json.Marshal(map[string]string{"install_id": record.InstallID})
	req, err := http.NewRequestWithContext(ActiveDownloadContext(), http.MethodPost, s.endpoint(s.cfg.refreshPath), bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", communityUserAgent())
	if err := s.sign(req, record); err != nil {
		return
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		Dbgf("%s session refresh failed: %v\n", s.cfg.name, err)
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, signedSessionMaxBody))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		Dbgf("%s session refresh returned HTTP %d%s\n", s.cfg.name, resp.StatusCode, signedSessionErrorDetail(resp, body))
		return
	}
	var refreshed signedSessionCredentials
	if err := json.Unmarshal(body, &refreshed); err != nil {
		Dbgf("%s session refresh response is not valid JSON: %v\n", s.cfg.name, err)
		return
	}
	changed := false
	for _, field := range []struct {
		dst *string
		val string
	}{
		{&record.SessionID, refreshed.SessionID},
		{&record.SessionSecret, refreshed.SessionSecret},
		{&record.ExpiresAt, refreshed.ExpiresAt},
	} {
		if field.val != "" && *field.dst != field.val {
			*field.dst = field.val
			changed = true
		}
	}
	if changed {
		if err := s.saveLocked(record); err != nil {
			Dbgf("%s session refresh could not be saved: %v\n", s.cfg.name, err)
		}
	}
}

// signedHeaders computes the request signature (protocol.rs signed_headers):
//
//	rolling   = HMAC-SHA256(session_secret, "<unix/window>:<session_id>")
//	signature = base64url(HMAC-SHA256(key, input)), no padding
//	input     = scheme, METHOD, escaped path, "" (query), hex SHA-256 of
//	            body, timestamp, nonce, session_id, app_version, platform,
//	            joined by "\n"
//
// key is the rolling digest itself, or its base64url text when
// textRollingKey is set.
func (s *signedSession) signedHeaders(record *signedSessionRecord, method, escapedPath string, body []byte, now time.Time, nonce string) map[string]string {
	bodySum := sha256.Sum256(body)
	bodyHash := hex.EncodeToString(bodySum[:])
	now = now.UTC()
	timestamp := now.Format("2006-01-02T15:04:05.000Z")
	window := s.cfg.windowSeconds
	if window <= 0 {
		window = 300
	}
	rolling := communityHMAC([]byte(record.SessionSecret), []byte(fmt.Sprintf("%d:%s", now.Unix()/window, record.SessionID)))
	key := rolling
	if s.cfg.textRollingKey {
		key = []byte(base64.RawURLEncoding.EncodeToString(rolling))
	}
	appVersion := s.cfg.appVersion()
	signingInput := strings.Join([]string{
		s.cfg.schemeLabel, strings.ToUpper(method), escapedPath, "", bodyHash,
		timestamp, nonce, record.SessionID, appVersion, s.cfg.platform,
	}, "\n")
	signature := base64.RawURLEncoding.EncodeToString(communityHMAC(key, []byte(signingInput)))
	prefix := s.cfg.headerPrefix
	return map[string]string{
		prefix + "Session":     record.SessionID,
		prefix + "Timestamp":   timestamp,
		prefix + "Nonce":       nonce,
		prefix + "Body-SHA256": bodyHash,
		prefix + "Signature":   signature,
		prefix + "App-Version": appVersion,
		prefix + "Platform":    s.cfg.platform,
	}
}

// sign adds the signature headers to req, reading (and restoring) its body.
// AUD-029: without entropy for the nonce it sets no header and returns an
// error, and every caller then drops the request rather than send it.
func (s *signedSession) sign(req *http.Request, record *signedSessionRecord) error {
	nonce, err := communityRandomHex(12)
	if err != nil {
		return err
	}
	body := []byte{}
	if req.Body != nil {
		body, err = io.ReadAll(req.Body)
		if err != nil {
			return err
		}
		req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	for name, value := range s.signedHeaders(record, req.Method, req.URL.EscapedPath(), body, time.Now(), nonce) {
		req.Header.Set(name, value)
	}
	return nil
}

// serveSessionGrantCallback answers the browser's redirect back from the
// challenge page and hands the grant to the waiting verification.
func serveSessionGrantCallback(listener net.Listener, state string) (<-chan string, func()) {
	grantCh := make(chan string, 1)
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second}
	mux := http.NewServeMux()
	mux.HandleFunc("/session-grant", func(w http.ResponseWriter, req *http.Request) {
		req.Body = http.MaxBytesReader(w, req.Body, 64*1024)
		_ = req.ParseForm() // query and, for a form POST, the body
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if !hmac.Equal([]byte(req.Form.Get("state")), []byte(state)) {
			http.Error(w, "Invalid verification callback state", http.StatusBadRequest)
			return
		}
		grant := strings.TrimSpace(req.Form.Get("grant"))
		if grant == "" {
			// A grant in the URL fragment never reaches a server; move it
			// into the query once so this handler can read it.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, sessionGrantFragmentPage)
			return
		}
		_, _ = io.WriteString(w, sessionGrantVerifiedPage)
		select {
		case grantCh <- grant:
		default:
		}
		// The app window comes back (community:verified) once the grant
		// has been exchanged, not here: an exchange can still fail.
	})
	server.Handler = mux
	go func() { _ = server.Serve(listener) }()
	return grantCh, func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}
}

// waitForSessionGrant waits for the user to finish the challenge. Stopping
// the downloads stops the wait, and so does a refusal: no use waiting for it.
func waitForSessionGrant(grants <-chan string, pending *pendingVerification, timeout time.Duration) (string, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case grant := <-grants:
		return grant, nil
	case grant := <-pending.grants:
		return grant, nil
	case refused := <-pending.refused:
		return "", refused
	case <-timer.C:
		return "", fmt.Errorf("verification timed out")
	case <-ActiveDownloadContext().Done():
		return "", ErrDownloadCancelled
	}
}

const sessionGrantVerifiedPage = `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Verified</title><style>*{box-sizing:border-box}body{margin:0;min-height:100vh;display:grid;place-items:center;padding:20px;background:#000;background-image:radial-gradient(circle,rgba(255,255,255,.2) 1.5px,transparent 1.5px);background-size:30px 30px;color:#f5f5f5;font:14px/1.5 Inter,sans-serif}main{text-align:center}.icon{width:48px;height:48px;margin:0 auto 20px;display:grid;place-items:center;border-radius:50%;background:#fff;color:#000;font-size:22px}h1{margin:0 0 6px;font-size:24px;letter-spacing:-.035em}p{margin:0;color:#888}</style></head><body><main><div class="icon">&#10003;</div><h1>Verified</h1><p>Returning to Kazoo...</p></main><script>setTimeout(()=>window.close(),700)</script></body></html>`

const sessionGrantFragmentPage = `<!doctype html><html><head><meta charset="utf-8"><title>Verification</title></head><body style="font:14px sans-serif;background:#000;color:#f5f5f5;padding:20px"><p id="m">Missing verification grant.</p><script>(function(){var h=new URLSearchParams(location.hash.slice(1)),g=h.get("grant");if(!g)return;var q=new URLSearchParams(location.search);if(q.get("grant"))return;q.set("grant",g);document.getElementById("m").textContent="Finishing verification...";location.replace(location.pathname+"?"+q.toString());})();</script></body></html>`

// signedSessionErrorDetail renders a failed session response for an error
// message: the server's own explanation when it gave one, and Retry-After.
func signedSessionErrorDetail(resp *http.Response, body []byte) string {
	detail := ""
	var parsed struct {
		Error   string `json:"error"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		detail = firstNonEmptyQobuzValue(parsed.Error, parsed.Message)
		if code := strings.TrimSpace(parsed.Code); code != "" {
			detail = strings.TrimSpace(detail + " (" + code + ")")
		}
	}
	if detail == "" {
		detail = previewQobuzResponseBody(body, 160)
	}
	if detail != "" {
		detail = ": " + detail
	}
	if secs := retryAfterSeconds(resp.Header); secs > 0 {
		detail += fmt.Sprintf("; retry after %ds", secs)
	}
	return detail
}

// retryAfterSeconds reads Retry-After as seconds or an HTTP date; 0 when
// absent or in the past.
func retryAfterSeconds(header http.Header) int {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if secs, err := strconv.Atoi(value); err == nil {
		return max(secs, 0)
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(int(time.Until(at).Seconds()), 0)
	}
	return 0
}
