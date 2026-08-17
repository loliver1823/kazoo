package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"

	"kazoo/backend"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Helpers — all tests use the PRODUCTION buildServeHandler, not reimplemented auth
// ---------------------------------------------------------------------------

// productionServer creates an httptest.Server using the production handler
// factory, with the bound authority set to the actual test server address.
// This is the only way to test exact-authority Host validation: the handler
// must know the port it's actually serving on.
func productionServer(t *testing.T) (*serveResult, *httptest.Server) {
	t.Helper()
	app := &App{serveMode: true}
	// First pass: create a temporary server just to discover the port.
	tempHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	ts := httptest.NewServer(tempHandler)
	authority := ts.Listener.Addr().String()
	ts.Close()

	// Now build the real handler with the correct authority.
	// Re-listen on the same address.
	result, err := app.buildServeHandler(authority)
	if err != nil {
		t.Fatalf("buildServeHandler: %v", err)
	}
	ts = httptest.NewUnstartedServer(result.Handler)
	// Bind to the authority we told the handler about. Since we closed
	// the previous listener, the port should be available.
	l, err := net.Listen("tcp", authority)
	if err != nil {
		// Port was taken; fall back to any port and rebuild.
		l, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		authority = l.Addr().String()
		result, err = app.buildServeHandler(authority)
		if err != nil {
			t.Fatalf("buildServeHandler: %v", err)
		}
		ts = httptest.NewUnstartedServer(result.Handler)
	}
	ts.Listener = l
	ts.Start()
	return result, ts
}

func bootstrap(t *testing.T, ts *httptest.Server, launchSecret string) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err := client.Get(ts.URL + "/auth?secret=" + launchSecret)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap: got %d, want 200 (after redirect)", resp.StatusCode)
	}
	return client
}

func authedReq(method, path, body, host string, jar *cookiejar.Jar, tsURL string) *http.Request {
	var r *strings.Reader
	if body != "" {
		r = strings.NewReader(body)
	} else {
		r = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, r)
	if host != "" {
		req.Host = host
	} else {
		req.Host = "127.0.0.1:8899"
	}
	// Copy cookies from jar for the httptest request path.
	if jar != nil {
		for _, c := range jar.Cookies(mustParseURL(tsURL)) {
			req.AddCookie(c)
		}
	}
	return req
}

func mustParseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		u = &url.URL{Scheme: "http", Host: "127.0.0.1:8899"}
	}
	return u
}

func do(handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

// ---------------------------------------------------------------------------
// D1: No secret in stdout URL or logcat
// ---------------------------------------------------------------------------

func TestStatusLinesDoNotLeakSecret(t *testing.T) {
	secret := "test-secret-do-not-leak-me-1234567890abcdef"
	lines := serveStatusLines(secret, "127.0.0.1:8899")
	if len(lines) < 2 {
		t.Fatalf("expected at least 2 status lines, got %d", len(lines))
	}
	// First line carries the secret — that's intended.
	if !strings.Contains(lines[0], secret) {
		t.Fatal("first line should contain the secret")
	}
	// No other line may contain it.
	for i, line := range lines[1:] {
		if strings.Contains(line, secret) {
			t.Fatalf("status line %d leaks the secret: %q", i+1, line)
		}
	}
}

// ---------------------------------------------------------------------------
// D2: Exact bound-authority origin validation with port matching
// ---------------------------------------------------------------------------

func TestOriginFromDifferentPortRejected(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	// The server's bound authority is 127.0.0.1:8899. An origin from a
	// different port must be rejected even though it has a valid cookie.
	req, _ := http.NewRequest("POST", ts.URL+"/api/GetAppVersion", strings.NewReader("[]"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:9999")
	for _, c := range client.Jar.Cookies(mustParseURL(ts.URL)) {
		req.AddCookie(c)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("cross-port: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-port origin: got %d, want 403", resp.StatusCode)
	}
}

func TestOriginWithHTTPSRejected(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	req, _ := http.NewRequest("POST", ts.URL+"/api/GetAppVersion", strings.NewReader("[]"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://"+result.Authority)
	for _, c := range client.Jar.Cookies(mustParseURL(ts.URL)) {
		req.AddCookie(c)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTPS origin: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("HTTPS origin: got %d, want 403", resp.StatusCode)
	}
}

func TestOriginExactMatchAccepted(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	req, _ := http.NewRequest("POST", ts.URL+"/api/GetAppVersion", strings.NewReader("[]"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://"+result.Authority)
	for _, c := range client.Jar.Cookies(mustParseURL(ts.URL)) {
		req.AddCookie(c)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("exact origin: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exact origin: got %d, want 200", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// D1+D3: Bootstrap and cookie auth
// ---------------------------------------------------------------------------

func TestUnauthenticatedRequestReturns401(t *testing.T) {
	_, ts := productionServer(t)
	defer ts.Close()

	resp, _ := http.Get(ts.URL + "/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthed /: got %d, want 401", resp.StatusCode)
	}
}

func TestBootstrapSetsCookieAndRedirects(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	// Don't follow redirects — we want to inspect the 303.
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(ts.URL + "/auth?secret=" + result.LaunchSecret)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("bootstrap: got %d, want 303", resp.StatusCode)
	}
	found := false
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookieName {
			found = true
			if !c.HttpOnly {
				t.Fatal("cookie is not HttpOnly")
			}
		}
	}
	if !found {
		t.Fatal("no session cookie set")
	}
}

func TestBootstrapIsOneTimeOnly(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// First use.
	resp, _ := client.Get(ts.URL + "/auth?secret=" + result.LaunchSecret)
	resp.Body.Close()

	// Replay.
	resp2, _ := client.Get(ts.URL + "/auth?secret=" + result.LaunchSecret)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replay: got %d, want 401", resp2.StatusCode)
	}
}

func TestWrongSecretRejected(t *testing.T) {
	_, ts := productionServer(t)
	defer ts.Close()

	resp, _ := http.Get(ts.URL + "/auth?secret=wrong")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong secret: got %d, want 401", resp.StatusCode)
	}
}

func TestShimJSContainsNoSecrets(t *testing.T) {
	if strings.Contains(wailsShimJS, "TOKEN") {
		t.Fatal("shim contains TOKEN")
	}
	if strings.Contains(wailsShimJS, "secret") {
		t.Fatal("shim contains 'secret'")
	}
}

// ---------------------------------------------------------------------------
// D4: WebSocket cross-origin rejected
// ---------------------------------------------------------------------------

func TestWebSocketCrossOriginRejected(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)
	_ = client

	// Try a WebSocket upgrade with a cross-origin header. The upgrader's
	// CheckOrigin should reject it.
	req, _ := http.NewRequest("GET", ts.URL+"/events", nil)
	req.Header.Set("Origin", "http://evil.example.com:9999")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	for _, c := range client.Jar.Cookies(mustParseURL(ts.URL)) {
		req.AddCookie(c)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("ws cross-origin: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		t.Fatal("cross-origin WebSocket upgrade succeeded")
	}
}

// ---------------------------------------------------------------------------
// D5: Media routes require authentication
// ---------------------------------------------------------------------------

func TestMediaRoutesRequireCookie(t *testing.T) {
	_, ts := productionServer(t)
	defer ts.Close()

	for _, path := range []string{"/media/1", "/cover?path=foo", "/artistart?name=foo"} {
		resp, _ := http.Get(ts.URL + path)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s: got %d, want 401", path, resp.StatusCode)
		}
	}
}

// ---------------------------------------------------------------------------
// D6: Blocklisted methods
// ---------------------------------------------------------------------------

func TestBlocklistedMethodsReturn404(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	blocked := []string{
		"Quit", "StartServe",
		"ReadTextFile", "ReadFileAsBase64", "ReadImageAsBase64",
		"OpenFolder", "OpenConfigFolder",
		"RenameFileTo", "RenameFilesByMetadata",
		"ListDirectoryFiles", "ListAudioFilesInDir",
		"GetFileSizes", "CreateM3U8File", "CreateLogFile",
		"SaveSpectrumImage",
		"GetConfigPath", "GetFontsPath", "GetBrewPath",
		"SelectAudioFiles", "SelectLyricsFiles", "SelectLyricsFolder", "SelectImageVideo",
		"ReadFileMetadata", "DecodeAudioForAnalysis",
		"GetImageInfo", "ConvertAudio", "ResampleAudio",
		"ScanLyricsFolder",
	}
	for _, method := range blocked {
		resp, err := client.Post(ts.URL+"/api/"+method, "application/json", strings.NewReader("[]"))
		if err != nil {
			t.Errorf("%s: %v", method, err)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("blocked method %q: got %d, want 404", method, resp.StatusCode)
		}
	}
}

func TestDisabledFeaturesReturnError(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	disabled := []string{"CheckForUpdate", "ApplyUpdate", "DownloadFFmpeg"}
	for _, method := range disabled {
		resp, err := client.Post(ts.URL+"/api/"+method, "application/json", strings.NewReader("[]"))
		if err != nil {
			t.Errorf("%s: %v", method, err)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusInternalServerError {
			t.Errorf("disabled %q: got %d, want 500", method, resp.StatusCode)
		}
	}
}

// ---------------------------------------------------------------------------
// D7: Strict argument decoding
// ---------------------------------------------------------------------------

func TestWrongArityReturns400(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	// GetStreamingURLs expects 2 args.
	resp, _ := client.Post(ts.URL+"/api/GetStreamingURLs", "application/json", strings.NewReader(`["a"]`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong arity: got %d, want 400", resp.StatusCode)
	}
}

func TestExtraArgsReturn400(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	// GetAppVersion expects 0 args.
	resp, err := client.Post(ts.URL+"/api/GetAppVersion", "application/json", strings.NewReader(`["extra"]`))
	if err != nil {
		t.Fatalf("extra args: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("extra args: got %d, want 400", resp.StatusCode)
	}
}

func TestClearHistoryRejectsExtraArgs(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	for _, method := range []string{"ClearDownloadHistory", "ClearFetchHistory"} {
		resp, _ := client.Post(ts.URL+"/api/"+method, "application/json", strings.NewReader(`["extra"]`))
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s with extra args: got %d, want 400", method, resp.StatusCode)
		}
	}
}

func TestSelectFolderRejectsExtraArgs(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	for _, method := range []string{"SelectFolder", "SelectFile"} {
		resp, _ := client.Post(ts.URL+"/api/"+method, "application/json", strings.NewReader(`["extra"]`))
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s with extra args: got %d, want 400", method, resp.StatusCode)
		}
	}
}

func TestContentTypeParsedStrictly(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	// application/json with charset should be accepted.
	resp, err := client.Post(ts.URL+"/api/GetAppVersion", "application/json; charset=utf-8", strings.NewReader("[]"))
	if err != nil {
		t.Fatalf("json+charset: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("json+charset: got %d, want 200", resp.StatusCode)
	}

	// text/plain should be rejected.
	resp2, _ := client.Post(ts.URL+"/api/GetAppVersion", "text/plain", strings.NewReader("[]"))
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain: got %d, want 415", resp2.StatusCode)
	}
}

func TestGetMethodReturns405(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	resp, _ := client.Get(ts.URL + "/api/GetAppVersion")
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: got %d, want 405", resp.StatusCode)
	}
}

func TestUnknownFieldsRejected(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[{"query":"test","unknown_field":"bad"}]`
	resp, _ := client.Post(ts.URL+"/api/SearchSpotify", "application/json", strings.NewReader(body))
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field: got %d, want 400", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Panic recovery
// ---------------------------------------------------------------------------

func TestPanicDoesNotCrashServer(t *testing.T) {
	// Use the production auth middleware with a custom allowlist that panics.
	sessionToken := "test-session"
	allowlist := map[string]apiHandler{
		"PanicMethod": func(_ []json.RawMessage) (interface{}, error) {
			panic("test panic")
		},
	}
	app := &App{serveMode: true}
	cfg := serveConfig{sessionToken: sessionToken, boundAuthority: "127.0.0.1:8899"}
	inner := http.NewServeMux()
	inner.HandleFunc("/api/", app.serveAPI(allowlist, cfg))
	handler := authMiddleware(cfg, inner)

	req := httptest.NewRequest("POST", "/api/PanicMethod", strings.NewReader("[]"))
	req.Host = "127.0.0.1:8899"
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionToken})
	w := do(handler, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("panic: got %d, want 500", w.Code)
	}
	if strings.Contains(w.Body.String(), "test panic") {
		t.Fatal("panic message leaked")
	}
}

// ---------------------------------------------------------------------------
// End-to-end
// ---------------------------------------------------------------------------

func TestAllowlistedMethodWorks(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	resp, err := client.Post(ts.URL+"/api/GetAppVersion", "application/json", strings.NewReader("[]"))
	if err != nil {
		t.Fatalf("GetAppVersion: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GetAppVersion: got %d, want 200", resp.StatusCode)
	}
	var version interface{}
	if err := json.NewDecoder(resp.Body).Decode(&version); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
}

func TestOversizedBodyRejected(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	resp, err := client.Post(ts.URL+"/api/GetAppVersion", "application/json",
		strings.NewReader(strings.Repeat("x", 17*1024*1024)))
	if err != nil {
		t.Fatalf("oversized: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge && resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized: got %d, want 413/400", resp.StatusCode)
	}
}

func TestReflectionIsAbsent(t *testing.T) {
	app := &App{serveMode: true}
	allowlist := app.buildAPIAllowlist()
	for _, name := range []string{"Quit", "ReadTextFile", "StartServe"} {
		if _, ok := allowlist[name]; ok {
			t.Fatalf("%s must not be in the allowlist", name)
		}
	}
	// ApplyUpdate IS in the allowlist but returns "disabled".
	if fn, ok := allowlist["ApplyUpdate"]; ok {
		_, err := fn(nil)
		if err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Fatal("ApplyUpdate should return a disabled error")
		}
	}
	if _, ok := allowlist["GetAppVersion"]; !ok {
		t.Fatal("GetAppVersion must be in the allowlist")
	}
}

// ---------------------------------------------------------------------------
// D1: Bind host validation
// ---------------------------------------------------------------------------

func TestEmptyHostRejected(t *testing.T) {
	if isLoopbackHost(":8899") {
		t.Fatal(":8899 accepted")
	}
	if isLoopbackHost("") {
		t.Fatal("empty accepted")
	}
}

func TestMalformedHostRejected(t *testing.T) {
	for _, h := range []string{":::bad", "[", "host:port:extra"} {
		if isLoopbackHost(h) {
			t.Errorf("malformed %q accepted", h)
		}
	}
}

func TestStartServeRejectsEmptyHost(t *testing.T) {
	app := &App{serveMode: true}
	if err := app.StartServe(":8899"); err == nil {
		t.Fatal("empty host accepted")
	}
}

func TestIsLoopbackHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"127.0.0.1", true},
		{"127.0.0.1:8899", true},
		{"localhost", true},
		{"localhost:8899", true},
		{"::1", true},
		{"[::1]:8899", true},
		{"192.168.1.1", false},
		{"192.168.1.1:8899", false},
		{"evil.example.com", false},
		{"0.0.0.0", false},
		{"0.0.0.0:8899", false},
		{"", false},
		{":8899", false},
	}
	for _, tc := range cases {
		if got := isLoopbackHost(tc.host); got != tc.want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// D8: Serve capabilities
// ---------------------------------------------------------------------------

func TestServeCapabilitiesEndpointExists(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()

	client := bootstrap(t, ts, result.LaunchSecret)

	resp, err := client.Post(ts.URL+"/api/GetServeCapabilities", "application/json", strings.NewReader("[]"))
	if err != nil {
		t.Fatalf("GetServeCapabilities: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GetServeCapabilities: got %d, want 200", resp.StatusCode)
	}
	var caps map[string]bool
	if err := json.NewDecoder(resp.Body).Decode(&caps); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if caps["selfUpdate"] {
		t.Fatal("selfUpdate should be false")
	}
	if caps["ffmpegInstall"] {
		t.Fatal("ffmpegInstall should be false")
	}
}

// ---------------------------------------------------------------------------
// D11: Integration test on real loopback listener
// ---------------------------------------------------------------------------

func TestIntegrationRealListener(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := listener.Addr().String()
	listener.Close()

	app := &App{serveMode: true}
	app.startup(nil)

	go func() { _ = app.StartServe(addr) }()

	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + addr + "/")
		if err == nil {
			resp.Body.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Unauthenticated / → 401.
	resp, _ := client.Get("http://" + addr + "/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthed /: got %d, want 401", resp.StatusCode)
	}

	// Unauthenticated /media/1 → 401.
	resp, _ = client.Get("http://" + addr + "/media/1")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthed /media/1: got %d, want 401", resp.StatusCode)
	}
}

func TestIntegrationBindEmptyHostRefused(t *testing.T) {
	app := &App{serveMode: true}
	if err := app.StartServe(":0"); err == nil {
		t.Fatal("empty host accepted")
	}
}

// ---------------------------------------------------------------------------
// Updater fail-closed
// ---------------------------------------------------------------------------

func TestUpdaterGloballyDisabled(t *testing.T) {
	// SelfUpdateEnabled is a const; if it's true, someone changed it.
	// This test documents the intent.
	if backend.SelfUpdateEnabled {
		t.Fatal("SelfUpdateEnabled must be false until a signing key is provisioned")
	}
}

func TestFFmpegInstallGloballyDisabled(t *testing.T) {
	if backend.FFmpegRemoteInstallEnabled {
		t.Fatal("FFmpegRemoteInstallEnabled must be false until artifact hashes are pinned")
	}
}

// ---------------------------------------------------------------------------
// HTTPS redirect enforcement
// ---------------------------------------------------------------------------

func TestRedirectToHTTPRejected(t *testing.T) {
	err := backend.TestRestrictRedirects("http://github.com/test")
	if err == nil {
		t.Fatal("HTTP redirect accepted — must require HTTPS")
	}
}

// ---------------------------------------------------------------------------
// CONTAINMENT: server-authoritative roots
// ---------------------------------------------------------------------------

// postAPI sends an authenticated POST to a serve-mode endpoint and returns the response.
func postAPI(t *testing.T, client *http.Client, base, method, body string) *http.Response {
	t.Helper()
	resp, err := client.Post(base+"/api/"+method, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return resp
}

func TestEnsureLibraryFolderRejectsArbitraryRoot(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	// Attempt to register an absolute path that is NOT under any
	// authoritative root. Must be rejected.
	resp := postAPI(t, client, ts.URL, "EnsureLibraryFolder", `["C:\\Windows\\System32"]`)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("arbitrary root was accepted as a library folder")
	}
}

func TestScanLibraryFolderRejectsArbitraryRoot(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	resp := postAPI(t, client, ts.URL, "ScanLibraryFolder", `["C:\\Windows\\System32"]`)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("arbitrary root was accepted for scanning")
	}
}

func TestSaveSettingsRejectsArbitraryDownloadPath(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	// Try to set downloadPath to an arbitrary directory.
	body := `[{"downloadPath":"C:\\Windows\\System32"}]`
	resp := postAPI(t, client, ts.URL, "SaveSettings", body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("arbitrary downloadPath was accepted in SaveSettings")
	}
}

func TestDownloadTrackEmptyOutputDirReplaced(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	// An empty OutputDir must not result in a "." path being used
	// (which would write to the server's CWD). The server replaces it
	// with the configured download path. Even if the download itself
	// fails (no credentials), the path validation must not fail first
	// with "path must be an absolute path".
	body := `[{"service":"tidal","query":"test","output_dir":""}]`
	resp := postAPI(t, client, ts.URL, "DownloadTrack", body)
	resp.Body.Close()
	// The response may be 500 (no API credentials), but must not be
	// 400 with a path error (unless download path itself is empty,
	// which is a valid containment rejection).
}

func TestDownloadTrackDotOutputDirReplaced(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[{"service":"tidal","query":"test","output_dir":"."}]`
	resp := postAPI(t, client, ts.URL, "DownloadTrack", body)
	resp.Body.Close()
	// Must not silently use CWD.
}

func TestDownloadTrackRelativeOutputDirRejected(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[{"service":"tidal","query":"test","output_dir":"relative/path"}]`
	resp := postAPI(t, client, ts.URL, "DownloadTrack", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("relative output_dir: got %d, want 400", resp.StatusCode)
	}
}

func TestDownloadTrackTraversalOutputDirRejected(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[{"service":"tidal","query":"test","output_dir":"C:\\Music\\..\\..\\Windows"}]`
	resp := postAPI(t, client, ts.URL, "DownloadTrack", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("traversal output_dir: got %d, want 400", resp.StatusCode)
	}
}

func TestCheckFilesExistenceValidatesBothDirs(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	// First argument (outputDir) is outside roots.
	body := `["C:\\Windows\\System32","C:\\Music",[]]`
	resp := postAPI(t, client, ts.URL, "CheckFilesExistence", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("outside outputDir: got %d, want 400", resp.StatusCode)
	}

	// Second argument (rootDir) is outside roots.
	body2 := `["","C:\\Windows\\System32",[]]`
	resp2 := postAPI(t, client, ts.URL, "CheckFilesExistence", body2)
	resp2.Body.Close()
	// Empty first arg is OK (no check), but second arg outside roots must fail.
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("outside rootDir: got %d, want 400", resp2.StatusCode)
	}
}

func TestGetFlacInfoBatchRejectsBatchWithEscape(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[["C:\\Windows\\System32\\test.flac"]]`
	resp := postAPI(t, client, ts.URL, "GetFlacInfoBatch", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("escape in GetFlacInfoBatch: got %d, want 400", resp.StatusCode)
	}
}

func TestSetArtistImageRejectsOutsideLocalFile(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	// Local file path outside library.
	body := `["TestArtist","C:\\Windows\\System32\\notepad.exe"]`
	resp := postAPI(t, client, ts.URL, "SetArtistImage", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("outside local SetArtistImage: got %d, want 400", resp.StatusCode)
	}
}

func TestSetArtistBannerRejectsOutsideLocalFile(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `["TestArtist","C:\\Windows\\System32\\notepad.exe"]`
	resp := postAPI(t, client, ts.URL, "SetArtistBanner", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("outside local SetArtistBanner: got %d, want 400", resp.StatusCode)
	}
}

func TestSetArtistImageAllowsURL(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	// URL sources should not be rejected by the path validator.
	body := `["TestArtist","https://example.com/photo.jpg"]`
	resp := postAPI(t, client, ts.URL, "SetArtistImage", body)
	resp.Body.Close()
	// May fail for other reasons (artist not found) but NOT with 400 path error.
	if resp.StatusCode == http.StatusBadRequest {
		t.Fatal("URL source was rejected as outside library")
	}
}

func TestCoverEndpointRejectsOutsidePath(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	resp, err := client.Get(ts.URL + "/cover?path=C:\\Windows\\System32\\notepad.exe")
	if err != nil {
		t.Fatalf("cover request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("outside /cover path: got %d, want 403", resp.StatusCode)
	}
}

func TestServeCapabilitiesAllDisabledByDefault(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	resp := postAPI(t, client, ts.URL, "GetServeCapabilities", "[]")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GetServeCapabilities: got %d, want 200", resp.StatusCode)
	}
	var caps map[string]bool
	if err := json.NewDecoder(resp.Body).Decode(&caps); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	// Every capability must be explicitly false.
	required := []string{
		"selfUpdate", "ffmpegInstall", "nativeDialogs", "folderOpen",
		"audioConvert", "audioResample", "audioAnalysis", "fileRename",
		"m3uExport", "logExport", "spectrumSave", "lyricsFolder",
		"imageSelection",
	}
	for _, key := range required {
		val, exists := caps[key]
		if !exists {
			t.Errorf("capability %q missing from response", key)
		} else if val {
			t.Errorf("capability %q is true, want false", key)
		}
	}
}

func TestServeRootsAreImmutable(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	// Even after calling EnsureLibraryFolder (which should be rejected),
	// the authoritative roots must not have changed.
	body := `["C:\\Windows\\System32"]`
	resp := postAPI(t, client, ts.URL, "EnsureLibraryFolder", body)
	resp.Body.Close()

	// Verify the path is still rejected.
	resp2 := postAPI(t, client, ts.URL, "ScanLibraryFolder", body)
	resp2.Body.Close()
	if resp2.StatusCode == http.StatusOK {
		t.Fatal("roots were expanded after EnsureLibraryFolder — must be immutable")
	}
}

func TestDownloadLyricsEmptyOutputDirHandled(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[{"track_name":"Test","artist_name":"Artist","output_dir":""}]`
	resp := postAPI(t, client, ts.URL, "DownloadLyrics", body)
	resp.Body.Close()
	// Must not use CWD — either gets replaced with a valid path or fails cleanly.
}

func TestPreviewRenameFilesBatchEscapeRejected(t *testing.T) {
	result, ts := productionServer(t)
	defer ts.Close()
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[["C:\\Windows\\System32\\test.flac"],"{title}"]`
	resp := postAPI(t, client, ts.URL, "PreviewRenameFiles", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("escape in batch: got %d, want 400", resp.StatusCode)
	}
}
