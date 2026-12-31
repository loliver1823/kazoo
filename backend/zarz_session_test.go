package backend

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeZarz is a local stand-in for api.zarz.moe/v2. It checks every signed
// request the way the gateway must (ZARZ-HMAC-V1 over the full /v2 path,
// base64url-text rolling key) and plays a scripted /dl response.
type fakeZarz struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	sessions map[string]string // session id -> secret
	// sessionTTL is the lifetime of issued sessions.
	sessionTTL time.Duration
	// bootstrapSession makes /bootstrap hand out a session directly.
	bootstrapSession bool
	// bootstrapStatus, when set, fails /bootstrap with that status.
	bootstrapStatus int

	bootstrapQueries []url.Values
	exchangeBodies   []map[string]string
	refreshes        int
	ticketBodies     []map[string]string
	tickets          []string
	dlTickets        []string
	dlBodies         [][]byte
	dlPaths          []string
	signedAppVersion []string
	badSignatures    []string

	// dl answers the n-th (1-based) provider call.
	dl func(w http.ResponseWriter, n int)
}

func newFakeZarz(t *testing.T) *fakeZarz {
	f := &fakeZarz{t: t, sessions: map[string]string{}, sessionTTL: 24 * time.Hour}
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/bootstrap", f.handleBootstrap)
	mux.HandleFunc("/v2/session/exchange", f.handleExchange)
	mux.HandleFunc("/v2/session/refresh", f.handleRefresh)
	mux.HandleFunc("/v2/tickets", f.handleTicket)
	mux.HandleFunc("/v2/dl/", f.handleDownload)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeZarz) issueSession() signedSessionCredentials {
	n := len(f.sessions) + 1
	creds := signedSessionCredentials{
		SessionID:     fmt.Sprintf("sess-%d", n),
		SessionSecret: fmt.Sprintf("secret-%d", n),
		ExpiresAt:     time.Now().Add(f.sessionTTL).UTC().Format(time.RFC3339),
	}
	f.sessions[creds.SessionID] = creds.SessionSecret
	return creds
}

func (f *fakeZarz) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bootstrapQueries = append(f.bootstrapQueries, r.URL.Query())
	if f.bootstrapStatus != 0 {
		w.WriteHeader(f.bootstrapStatus)
		_, _ = io.WriteString(w, `{"error":"bootstrap is down"}`)
		return
	}
	if f.bootstrapSession {
		_ = json.NewEncoder(w).Encode(f.issueSession())
		return
	}
	// Shape measured live on 2026-11-03: no challenge URL, only an id.
	_, _ = io.WriteString(w, `{"challenge_id":"chl_test","server_nonce":"nonce","expires_in":300,"turnstile_site_key":"site-key"}`)
}

func (f *fakeZarz) handleExchange(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	f.exchangeBodies = append(f.exchangeBodies, body)
	if !strings.HasPrefix(body["grant"], "grant-") {
		http.Error(w, `{"error":"invalid grant"}`, http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(f.issueSession())
}

// verify checks the request signature like the gateway; it returns the
// session id, or "" after answering 403 REQUEST_AUTH_INVALID.
func (f *fakeZarz) verify(w http.ResponseWriter, r *http.Request, body []byte) string {
	h := r.Header
	sessionID := h.Get("X-Zarz-Session")
	secret, ok := f.sessions[sessionID]
	fail := func(reason string) string {
		f.badSignatures = append(f.badSignatures, r.URL.Path+": "+reason)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":"bad signature","code":"REQUEST_AUTH_INVALID","origin":"gateway"}`)
		return ""
	}
	if !ok {
		return fail("unknown session " + sessionID)
	}
	sum := sha256.Sum256(body)
	if h.Get("X-Zarz-Body-SHA256") != hex.EncodeToString(sum[:]) {
		return fail("body hash")
	}
	ts, err := time.Parse("2006-01-02T15:04:05.000Z", h.Get("X-Zarz-Timestamp"))
	if err != nil || time.Since(ts).Abs() > time.Minute {
		return fail("timestamp")
	}
	if h.Get("X-Zarz-Platform") != "extension" {
		return fail("platform")
	}
	mac := func(key []byte, msg string) []byte {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(msg))
		return m.Sum(nil)
	}
	rolling := base64.RawURLEncoding.EncodeToString(mac([]byte(secret), fmt.Sprintf("%d:%s", ts.Unix()/300, sessionID)))
	input := strings.Join([]string{"ZARZ-HMAC-V1", r.Method, r.URL.EscapedPath(), "", h.Get("X-Zarz-Body-SHA256"),
		h.Get("X-Zarz-Timestamp"), h.Get("X-Zarz-Nonce"), sessionID, h.Get("X-Zarz-App-Version"), "extension"}, "\n")
	if h.Get("X-Zarz-Signature") != base64.RawURLEncoding.EncodeToString(mac([]byte(rolling), input)) {
		return fail("signature")
	}
	f.signedAppVersion = append(f.signedAppVersion, h.Get("X-Zarz-App-Version"))
	return sessionID
}

func (f *fakeZarz) handleRefresh(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	sessionID := f.verify(w, r, body)
	if sessionID == "" {
		return
	}
	f.refreshes++
	secret := fmt.Sprintf("refreshed-%d", f.refreshes)
	f.sessions[sessionID] = secret
	_ = json.NewEncoder(w).Encode(signedSessionCredentials{
		SessionSecret: secret,
		ExpiresAt:     time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	})
}

func (f *fakeZarz) handleTicket(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	if f.verify(w, r, body) == "" {
		return
	}
	var parsed map[string]string
	_ = json.Unmarshal(body, &parsed)
	f.ticketBodies = append(f.ticketBodies, parsed)
	ticket := fmt.Sprintf("tkt-%d", len(f.ticketBodies))
	f.tickets = append(f.tickets, ticket)
	_, _ = fmt.Fprintf(w, `{"ticket_id":%q}`, ticket)
}

func (f *fakeZarz) handleDownload(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	body, _ := io.ReadAll(r.Body)
	if f.verify(w, r, body) == "" {
		f.mu.Unlock()
		return
	}
	f.dlTickets = append(f.dlTickets, r.Header.Get("X-Zarz-Ticket"))
	f.dlBodies = append(f.dlBodies, body)
	f.dlPaths = append(f.dlPaths, r.URL.Path)
	n := len(f.dlBodies)
	dl := f.dl
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	dl(w, n)
}

// stubVerificationBrowsers keeps a fake-server test off the installed
// browser: the hidden check reports no browser, so the fake visible one is
// opened at once instead of after the 90-second fallback delay.
func stubVerificationBrowsers(t *testing.T) {
	t.Helper()
	oldNewPage, oldLauncher := verificationBrowserNewPage, visibleVerificationLauncher
	t.Cleanup(func() { verificationBrowserNewPage, visibleVerificationLauncher = oldNewPage, oldLauncher })
	verificationBrowserNewPage = func(context.Context, string, string) (headlessVerificationPage, error) {
		return nil, errors.New("no browser in this test")
	}
	visibleVerificationLauncher = func(string) (func(), error) { return func() {}, nil }
}

// useFakeZarz points the zarz backend at f with a throwaway session dir and
// app version 1.3.0, and restores everything afterwards.
func useFakeZarz(t *testing.T, f *fakeZarz) (*fakeBrowser, string) {
	t.Helper()
	dir := t.TempDir()
	oldSession, oldBase, oldArcodBase, oldDABBase, oldVersion := zarzSession, zarzBaseURL, arcodBaseURL, dabBaseURL, AppVersion
	communityBrowserMu.RLock()
	oldOpen, oldForeground := communityBrowserOpen, communityWindowForeground
	communityBrowserMu.RUnlock()
	t.Cleanup(func() {
		zarzSession, zarzBaseURL, arcodBaseURL, dabBaseURL, AppVersion = oldSession, oldBase, oldArcodBase, oldDABBase, oldVersion
		SetCommunityVerificationHandlers(oldOpen, oldForeground)
		resetCommunityPace()
	})

	zarzSession = newZarzSession()
	zarzSession.cfg.dir = func() (string, error) { return dir, nil }
	zarzBaseURL = f.srv.URL + "/v2"
	// The old Zarz-only tests exercise their own fake server, not the live
	// browserless Arcod route that GetDownloadURL now prefers.
	arcodBaseURL = f.srv.URL + "/arcod-offline"
	dabBaseURL = f.srv.URL + "/dab-offline"
	resetDABCircuit()
	AppVersion = "1.3.0"
	resetCommunityPace()
	stubVerificationBrowsers(t)
	browser := &fakeBrowser{}
	SetCommunityVerificationHandlers(browser.open, nil)
	return browser, dir
}

// allowZarz lets a test use the routes the live gateway refuses this identity.
func allowZarz(t *testing.T, provider string) {
	t.Helper()
	old := zarzProviders
	zarzProviders = map[string]bool{"qbz": true, provider: true}
	t.Cleanup(func() { zarzProviders = old })
}

// A song from Tidal or Amazon must not use up, or ask for, the check that the
// Qobuz songs need.
func TestThePassIsKeptForQobuz(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)

	_, tidalErr := (&TidalDownloader{}).getTidalZarzDownloadURL(1, "LOSSLESS")
	_, amazonErr := NewAmazonDownloader().resolveAmazonZarzStream("B0ABCDEFGH", "24")
	for _, err := range []error{tidalErr, amazonErr} {
		if !errors.Is(err, errNotWithThisPass) {
			t.Fatalf("err = %v", err)
		}
		if _, waits := SourceBreakWait("tidal", err.Error()); waits {
			t.Fatal("a song waits for a source that will not have it")
		}
	}
	if len(f.bootstrapQueries) != 0 || len(f.ticketBodies) != 0 || browser.count() != 0 {
		t.Fatalf("asked zarz anyway: %d checks, %d tickets", len(f.bootstrapQueries), len(f.ticketBodies))
	}
	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27"); err != nil || len(f.ticketBodies) != 1 {
		t.Fatalf("Qobuz: %v, %d tickets", err, len(f.ticketBodies))
	}
}

func qobuzOK(w http.ResponseWriter, _ int) {
	_, _ = io.WriteString(w, `{"success":true,"data":{"url":"https://streaming-qobuz-std.akamaized.net/file?id=1","bit_depth":24,"sampling_rate":96}}`)
}

func TestZarzSignatureMatchesReferenceVectors(t *testing.T) {
	// Vectors computed by an independent Python port of
	// mornye-ss/protocol.rs signed_headers (zarz) and of the SpotiFLAC
	// extension signer (spotbye), with the same fixed inputs.
	now := time.Date(2026, 11, 3, 7, 27, 50, 123000000, time.UTC)
	record := &signedSessionRecord{SessionID: "sess_test", SessionSecret: "secret-test-value"}
	body := []byte(`{"a":1}`)
	const nonce = "00112233445566778899aabb"
	const bodyHash = "015abd7f5cc57a2dd94b7590f04ad8084273905ee33ec5cebeae62276a97f862"

	oldVersion := AppVersion
	AppVersion = "1.3.0"
	t.Cleanup(func() { AppVersion = oldVersion })

	zarz := newZarzSession().signedHeaders(record, http.MethodPost, "/v2/dl/qbz", body, now, nonce)
	want := map[string]string{
		"X-Zarz-Session":     "sess_test",
		"X-Zarz-Timestamp":   "2026-11-03T07:27:50.123Z",
		"X-Zarz-Nonce":       nonce,
		"X-Zarz-Body-SHA256": bodyHash,
		"X-Zarz-Signature":   "z4oXLDpNb-Ew8AyKsoWBZMA5xSRulNREcCD071TEvLw",
		"X-Zarz-App-Version": "qobuz-web@1.2.21",
		"X-Zarz-Platform":    "extension",
	}
	for name, value := range want {
		if zarz[name] != value {
			t.Errorf("zarz %s = %q, want %q", name, zarz[name], value)
		}
	}
	if len(zarz) != len(want) {
		t.Errorf("zarz headers = %v, want exactly %v", zarz, want)
	}

	spotbye := communitySession.signedHeaders(record, http.MethodPost, "/api/dl", body, now, nonce)
	if got := spotbye["X-Sig-Signature"]; got != "hNJd071cLQYI__KuzrBwIdIRDyopOQ7wwL9LOjbrKC8" {
		t.Errorf("spotbye signature = %q; the spotbye signer must not change", got)
	}
	if got := spotbye["X-Sig-App-Version"]; got != "1.3.0" {
		t.Errorf("spotbye app version = %q, want the bare version", got)
	}
}

func TestZarzVerificationUsesHostedChallengeAndOfficialExtensionIdentity(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	browser, dir := useFakeZarz(t, f)

	got, err := NewQobuzDownloader().getQobuzZarzDownloadURL(123456, "27")
	if err != nil {
		t.Fatalf("download URL: %v", err)
	}
	if got != "https://streaming-qobuz-std.akamaized.net/file?id=1" {
		t.Fatalf("download URL = %q", got)
	}

	// Bootstrap: the identity expected by the official Qobuz extension.
	if len(f.bootstrapQueries) != 1 {
		t.Fatalf("bootstraps = %d, want 1", len(f.bootstrapQueries))
	}
	boot := f.bootstrapQueries[0]
	installID := boot.Get("install_id")
	if len(installID) != 32 || boot.Get("app_version") != "qobuz-web@1.2.21" || boot.Get("platform") != "extension" {
		t.Fatalf("bootstrap query = %v", boot)
	}

	// The challenge is the server's hosted page for the challenge id, with
	// the localhost callback (cb_version=v2grant + state) as cb.
	if browser.count() != 1 {
		t.Fatalf("challenges opened = %d, want 1", browser.count())
	}
	page, _ := url.Parse(browser.opened[0])
	if page.Scheme+"://"+page.Host+page.Path != f.srv.URL+"/v2/challenge" || page.Query().Get("id") != "chl_test" {
		t.Fatalf("challenge page = %s", browser.opened[0])
	}
	callback, _ := url.Parse(page.Query().Get("cb"))
	if callback.Hostname() != "127.0.0.1" || callback.Path != "/session-grant" ||
		callback.Query().Get("cb_version") != "v2grant" || len(callback.Query().Get("state")) != 32 {
		t.Fatalf("callback = %s", callback)
	}

	// Exchange: the grant from the callback, same identity and install id.
	if len(f.exchangeBodies) != 1 {
		t.Fatalf("exchanges = %d, want 1", len(f.exchangeBodies))
	}
	wantExchange := map[string]string{"grant": "grant-1", "install_id": installID, "app_version": "qobuz-web@1.2.21", "platform": "extension"}
	for k, v := range wantExchange {
		if f.exchangeBodies[0][k] != v {
			t.Fatalf("exchange body = %v, want %v", f.exchangeBodies[0], wantExchange)
		}
	}

	// Ticket: sha256("qbz:track:<open.qobuz.com track URL>"), the value the
	// gateway derives from the download body's url.
	if len(f.ticketBodies) != 1 {
		t.Fatalf("tickets = %d, want 1", len(f.ticketBodies))
	}
	wantTicket := map[string]string{
		"capability":    "download_ticket",
		"provider":      "qbz",
		"resource_hash": "2c1c87a75d7d31ae9d27571552f1350a087cefe2162e41b5fb2844ac85a73064",
	}
	for k, v := range wantTicket {
		if f.ticketBodies[0][k] != v {
			t.Fatalf("ticket body = %v, want %v", f.ticketBodies[0], wantTicket)
		}
	}

	// Download: ticket header, quality name and the track URL the hash used.
	if f.dlPaths[0] != "/v2/dl/qbz" || f.dlTickets[0] != f.tickets[0] {
		t.Fatalf("download path %s ticket %q, want /v2/dl/qbz with %q", f.dlPaths[0], f.dlTickets[0], f.tickets[0])
	}
	var dlBody map[string]any
	_ = json.Unmarshal(f.dlBodies[0], &dlBody)
	if dlBody["quality"] != "hi-res-max" || dlBody["id"] != "123456" || dlBody["type"] != "track" ||
		dlBody["url"] != "https://open.qobuz.com/track/123456" || dlBody["upload_to_r2"] != false {
		t.Fatalf("download body = %s", f.dlBodies[0])
	}
	if len(f.badSignatures) != 0 {
		t.Fatalf("gateway rejected signatures: %v", f.badSignatures)
	}

	// The session lives in its own file next to (not inside) spotbye's.
	data, err := os.ReadFile(filepath.Join(dir, "zarz_session.json"))
	if err != nil {
		t.Fatalf("zarz session file: %v", err)
	}
	var stored signedSessionRecord
	_ = json.Unmarshal(data, &stored)
	if stored.InstallID != installID || stored.SessionID != "sess-1" || stored.AppVersion != "qobuz-web@1.2.21" || stored.Platform != "extension" {
		t.Fatalf("stored session = %s", data)
	}
	if _, err := os.Stat(filepath.Join(dir, "community_session.json")); !os.IsNotExist(err) {
		t.Fatalf("zarz must not touch the spotbye session file (stat err %v)", err)
	}

	// A second download reuses the session: no new challenge.
	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(654321, "6"); err != nil {
		t.Fatalf("second download URL: %v", err)
	}
	if browser.count() != 1 || len(f.bootstrapQueries) != 1 {
		t.Fatalf("second download verified again (challenges %d, bootstraps %d)", browser.count(), len(f.bootstrapQueries))
	}
	_ = json.Unmarshal(f.dlBodies[1], &dlBody)
	if dlBody["quality"] != "cd" {
		t.Fatalf("quality 6 sent as %v, want cd", dlBody["quality"])
	}
}

func TestZarzQualityNames(t *testing.T) {
	for in, want := range map[string]string{"27": "hi-res-max", "7": "hi-res", "6": "cd", "5": "cd", "": "cd"} {
		if got := mapQobuzQualityToZarz(in); got != want {
			t.Errorf("mapQobuzQualityToZarz(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestZarzReverifiesOnceWhenSessionIsInvalid(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"session expired","code":"SESSION_INVALID","origin":"gateway","action":"bootstrap_session"}`)
			return
		}
		qobuzOK(w, n)
	}
	browser, _ := useFakeZarz(t, f)

	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27"); err != nil {
		t.Fatalf("download URL: %v", err)
	}
	if browser.count() != 2 || len(f.exchangeBodies) != 2 {
		t.Fatalf("challenges %d exchanges %d, want 2 each (one re-verification)", browser.count(), len(f.exchangeBodies))
	}
	// The ticket belonged to the dropped session, so a new one was minted.
	if len(f.tickets) != 2 || f.dlTickets[1] != f.tickets[1] {
		t.Fatalf("tickets %v, download tickets %v", f.tickets, f.dlTickets)
	}
	if got := f.signedAppVersion[len(f.signedAppVersion)-1]; got != "qobuz-web@1.2.21" {
		t.Fatalf("signed app version = %q", got)
	}
}

func TestZarzGivesUpWhenVerificationKeepsBeingDemanded(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = func(w http.ResponseWriter, _ int) {
		w.WriteHeader(http.StatusPreconditionRequired)
		_, _ = io.WriteString(w, `{"error":"verification required","code":"VERIFY_REQUIRED","origin":"gateway","action":"verify"}`)
	}
	browser, _ := useFakeZarz(t, f)

	_, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27")
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "refused the session again") {
		t.Fatalf("error = %v", err)
	}
	if browser.count() != 2 {
		t.Fatalf("challenges = %d, want 2 (first verification + one re-verification)", browser.count())
	}
	if !isZarzTerminal(err) {
		t.Fatal("a refused session must stop the quality ladder, or each tier prompts again")
	}
}

func TestZarzRateLimitRetriesWithFreshTicket(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"slow down"}`)
			return
		}
		qobuzOK(w, n)
	}
	useFakeZarz(t, f)

	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27"); err != nil {
		t.Fatalf("download URL: %v", err)
	}
	if len(f.dlBodies) != 2 || len(f.tickets) != 2 || f.dlTickets[0] == f.dlTickets[1] {
		t.Fatalf("downloads %d tickets %v used %v; a 429 retry needs a fresh one-use ticket", len(f.dlBodies), f.tickets, f.dlTickets)
	}
	communityPaceMu.Lock()
	learned := communityPace[zarzQobuzService]
	communityPaceMu.Unlock()
	if learned == nil || learned.interval <= 0 {
		t.Fatal("the pacer did not learn from the 429")
	}
}

func TestZarzPollExistingKeepsTheTicket(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"still preparing","code":"OPERATION_PENDING","origin":"provider","retryable":true,"retry_mode":"poll_existing"}`)
			return
		}
		qobuzOK(w, n)
	}
	useFakeZarz(t, f)

	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27"); err != nil {
		t.Fatalf("download URL: %v", err)
	}
	if len(f.tickets) != 1 || len(f.dlTickets) != 2 || f.dlTickets[1] != f.tickets[0] {
		t.Fatalf("tickets %v used %v; poll_existing must reuse the ticket", f.tickets, f.dlTickets)
	}
}

func TestZarzProviderUnavailableResendsTheSameOperation(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"provider busy","code":"PROVIDER_UNAVAILABLE","origin":"provider","retryable":true,"retry_mode":"same_operation","retry_after_seconds":1}`)
			return
		}
		qobuzOK(w, n)
	}
	useFakeZarz(t, f)

	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27"); err != nil {
		t.Fatalf("download URL: %v", err)
	}
	if len(f.tickets) != 1 || len(f.dlTickets) != 2 || f.dlTickets[0] != f.dlTickets[1] {
		t.Fatalf("tickets %v used %v; same_operation resends the same request", f.tickets, f.dlTickets)
	}
}

func TestZarzSurfacesTheServersExplanation(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = func(w http.ResponseWriter, _ int) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"Track not available in this region","code":"TRACK_UNAVAILABLE","origin":"provider","retryable":false}`)
	}
	useFakeZarz(t, f)

	_, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27")
	if err == nil || !strings.Contains(err.Error(), "404") ||
		!strings.Contains(err.Error(), "Track not available in this region") || !strings.Contains(err.Error(), "TRACK_UNAVAILABLE") {
		t.Fatalf("error = %v", err)
	}
	if len(f.dlBodies) != 1 {
		t.Fatalf("a terminal answer was retried %d times", len(f.dlBodies)-1)
	}
	if isZarzTerminal(err) {
		t.Fatal("a per-track answer must still let the quality ladder step down")
	}
}

func TestZarzQualityLadderStopsWhenVerificationFails(t *testing.T) {
	f := newFakeZarz(t)
	f.bootstrapStatus = http.StatusInternalServerError
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)

	_, err := NewQobuzDownloader().GetDownloadURL(1, "27", true)
	if err == nil || !strings.Contains(err.Error(), "bootstrap is down") {
		t.Fatalf("error = %v", err)
	}
	if len(f.bootstrapQueries) != 1 || browser.count() != 0 {
		t.Fatalf("bootstraps %d challenges %d; a missing session must not be retried per quality tier",
			len(f.bootstrapQueries), browser.count())
	}
}

func TestZarzBootstrapSessionNeedsNoChallenge(t *testing.T) {
	f := newFakeZarz(t)
	f.bootstrapSession = true
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)

	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27"); err != nil {
		t.Fatalf("download URL: %v", err)
	}
	if browser.count() != 0 || len(f.exchangeBodies) != 0 {
		t.Fatalf("challenges %d exchanges %d, want none", browser.count(), len(f.exchangeBodies))
	}
}

func TestZarzRefreshesASessionCloseToExpiry(t *testing.T) {
	f := newFakeZarz(t)
	f.sessionTTL = 30 * time.Minute
	f.dl = qobuzOK
	useFakeZarz(t, f)

	if _, err := zarzSession.ensure(); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if f.refreshes != 0 {
		t.Fatalf("refreshed a session that was just issued")
	}
	// Within an hour of expiry: the next request refreshes first and signs
	// with the refreshed secret.
	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27"); err != nil {
		t.Fatalf("download URL: %v", err)
	}
	if f.refreshes != 1 {
		t.Fatalf("refreshes = %d, want 1", f.refreshes)
	}
	record, _ := zarzSession.current()
	if record.SessionSecret != "refreshed-1" {
		t.Fatalf("stored secret = %q, want the refreshed one", record.SessionSecret)
	}
	if len(f.badSignatures) != 0 {
		t.Fatalf("gateway rejected signatures: %v", f.badSignatures)
	}
	// A refresh is not attempted again on every request.
	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(2, "27"); err != nil {
		t.Fatalf("download URL: %v", err)
	}
	if f.refreshes != 1 {
		t.Fatalf("refreshes = %d after a fresh 24h session, want 1", f.refreshes)
	}
}

func TestZarzSessionIsBoundToTheOfficialExtensionIdentity(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)

	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27"); err != nil {
		t.Fatalf("download URL: %v", err)
	}
	oldVersion := zarzSession.cfg.appVersion
	zarzSession.cfg.appVersion = func() string { return "qobuz-web@1.2.22" }
	t.Cleanup(func() { zarzSession.cfg.appVersion = oldVersion })
	if _, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27"); err != nil {
		t.Fatalf("download URL after extension identity update: %v", err)
	}
	if browser.count() != 2 {
		t.Fatalf("challenges = %d; changing the official extension identity must reverify", browser.count())
	}
	if got := f.exchangeBodies[1]["app_version"]; got != "qobuz-web@1.2.22" {
		t.Fatalf("second exchange app_version = %q", got)
	}
	if got := f.signedAppVersion[len(f.signedAppVersion)-1]; got != "qobuz-web@1.2.22" {
		t.Fatalf("signed app version = %q", got)
	}
}

func TestAmazonZarzStream(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = func(w http.ResponseWriter, _ int) {
		_, _ = io.WriteString(w, `[{"audio":{"url":"https://example.cloudfront.net/a.mp4","key":"00112233445566778899aabbccddeeff","codec":"flac","sampleRate":96000,"bitDepth":24}}]`)
	}
	useFakeZarz(t, f)

	allowZarz(t, zarzAmazonProvider)
	stream, err := NewAmazonDownloader().resolveAmazonZarzStream("B0ABCDEFGH", "24")
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if stream.URL != "https://example.cloudfront.net/a.mp4" || stream.Codec != "flac" ||
		len(stream.KeySpecs) != 1 || stream.KeySpecs[0] != "00112233445566778899aabbccddeeff" {
		t.Fatalf("stream = %+v", stream)
	}
	sum := sha256.Sum256([]byte("amazeamazeamaze:track:b0abcdefgh"))
	if f.ticketBodies[0]["provider"] != "amazeamazeamaze" || f.ticketBodies[0]["resource_hash"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("ticket body = %v", f.ticketBodies[0])
	}
	if f.dlPaths[0] != "/v2/dl/amazeamazeamaze" || string(f.dlBodies[0]) != `{"asin":"B0ABCDEFGH","codec":"flac"}` {
		t.Fatalf("download %s %s", f.dlPaths[0], f.dlBodies[0])
	}
}

func TestTidalZarzManifest(t *testing.T) {
	presentation := "FULL"
	f := newFakeZarz(t)
	f.dl = func(w http.ResponseWriter, _ int) {
		_, _ = fmt.Fprintf(w, `{"data":{"assetPresentation":%q,"audioQuality":"HI_RES_LOSSLESS","bitDepth":24,"manifestMimeType":"application/dash+xml","manifest":"PE1QRD4="}}`, presentation)
	}
	useFakeZarz(t, f)

	allowZarz(t, "tid")
	got, err := (&TidalDownloader{}).getTidalZarzDownloadURL(441821360, "HI_RES_LOSSLESS")
	if err != nil {
		t.Fatalf("download URL: %v", err)
	}
	if got != "MANIFEST:PE1QRD4=" {
		t.Fatalf("download URL = %q", got)
	}
	sum := sha256.Sum256([]byte("tid:track:441821360"))
	if f.ticketBodies[0]["provider"] != "tid" || f.ticketBodies[0]["resource_hash"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("ticket body = %v", f.ticketBodies[0])
	}
	if f.dlPaths[0] != "/v2/dl/tid" || string(f.dlBodies[0]) != `{"id":"441821360","quality":"HI_RES_LOSSLESS"}` {
		t.Fatalf("download %s %s", f.dlPaths[0], f.dlBodies[0])
	}

	presentation = "PREVIEW"
	if _, err := (&TidalDownloader{}).getTidalZarzDownloadURL(441821360, "LOSSLESS"); err == nil || !strings.Contains(err.Error(), "preview") {
		t.Fatalf("preview asset accepted (err %v)", err)
	}
}

func TestTidalCommunityFallback(t *testing.T) {
	ok := func(v string) func() (string, error) { return func() (string, error) { return v, nil } }
	fail := func(err error) func() (string, error) { return func() (string, error) { return "", err } }
	ready := func() bool { return true }
	notReady := func() bool { return false }
	sessionErr := fmt.Errorf("community verification failed: %w", &signedSessionError{name: "community", err: fmt.Errorf("verification timed out")})

	if got, err := tidalCommunityWithFallback(ok("primary"), ok("zarz"), ready); err != nil || got != "primary" {
		t.Fatalf("healthy primary: %q %v", got, err)
	}
	if got, err := tidalCommunityWithFallback(fail(fmt.Errorf("tidal community API returned status 500")), ok("zarz"), notReady); err != nil || got != "zarz" {
		t.Fatalf("server failure must fall back: %q %v", got, err)
	}
	if _, err := tidalCommunityWithFallback(fail(ErrDownloadCancelled), ok("zarz"), ready); err != ErrDownloadCancelled {
		t.Fatalf("cancel must not fall back: %v", err)
	}
	if _, err := tidalCommunityWithFallback(fail(sessionErr), ok("zarz"), notReady); err == nil {
		t.Fatal("an unanswered spotbye verification must not open a second (zarz) one")
	}
	outage := fmt.Errorf("community verification failed: %w", &signedSessionError{name: "community", unprompted: true, err: fmt.Errorf("verification bootstrap returned HTTP 502")})
	if got, err := tidalCommunityWithFallback(fail(outage), ok("zarz"), notReady); err != nil || got != "zarz" {
		t.Fatalf("a spotbye outage showed no check, so zarz may ask: %q %v", got, err)
	}
	if got, err := tidalCommunityWithFallback(fail(sessionErr), ok("zarz"), ready); err != nil || got != "zarz" {
		t.Fatalf("a verified zarz session costs no prompt, so use it: %q %v", got, err)
	}
	_, err := tidalCommunityWithFallback(fail(fmt.Errorf("spotbye down")), fail(fmt.Errorf("zarz down")), ready)
	if err == nil || !strings.Contains(err.Error(), "spotbye down") || !strings.Contains(err.Error(), "zarz down") {
		t.Fatalf("both failures must be reported: %v", err)
	}
}

// Removing or cancelling the queue row aborts a zarz request that is already
// in flight, not just the next retry (AUD-009 cancellation contract).
func TestCancellingTheDownloadAbortsAZarzRequestInFlight(t *testing.T) {
	f := newFakeZarz(t)
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	f.dl = func(w http.ResponseWriter, _ int) {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
		qobuzOK(w, 1)
	}
	useFakeZarz(t, f)
	t.Cleanup(func() { close(release) }) // runs before the server closes

	const itemID = "zarz-inflight"
	_, endItem := BeginItemDownload(itemID)
	done := make(chan error, 1)
	go func() {
		defer endItem()
		_, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27")
		done <- err
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the download request never reached the gateway")
	}

	start := time.Now()
	stopped := cancelItemDownload(itemID)
	select {
	case err := <-done:
		if !IsDownloadCancelledError(err) {
			t.Fatalf("error = %v, want a cancellation", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("took %v to abort; the request was not bound to the download", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelling the download did not abort the zarz request")
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the download flow never reported that it stopped")
	}
}

// A verification waiting on the user ends when its download is cancelled,
// and its callback listener closes with it.
func TestCancellingTheDownloadEndsAPendingVerification(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)
	browser.ignore = true

	const itemID = "zarz-verify"
	_, endItem := BeginItemDownload(itemID)
	done := make(chan error, 1)
	go func() {
		defer endItem()
		_, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27")
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for browser.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if browser.count() == 0 {
		t.Fatal("no challenge was opened")
	}

	stopped := cancelItemDownload(itemID)
	select {
	case err := <-done:
		if !IsDownloadCancelledError(err) {
			t.Fatalf("error = %v, want a cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelling the download did not end the verification wait")
	}
	<-stopped

	browser.mu.Lock()
	page, _ := url.Parse(browser.opened[0])
	browser.mu.Unlock()
	if resp, err := http.Get(page.Query().Get("cb") + "&grant=late"); err == nil {
		resp.Body.Close()
		t.Fatal("the callback listener outlived the cancelled verification")
	}
	if len(f.exchangeBodies) != 0 || len(f.tickets) != 0 {
		t.Fatalf("a cancelled verification went on to exchange %d / ticket %d", len(f.exchangeBodies), len(f.tickets))
	}
}
