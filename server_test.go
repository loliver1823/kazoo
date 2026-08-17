package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"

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
	// Redirect USERPROFILE so tests never read or write the real ~/.spindle.
	hermeticHome(t, "")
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

// hermeticHome sets USERPROFILE to a new temporary directory with a
// .spindle subfolder and optional config.json. All backend calls to
// GetAppDir, LoadConfigSettings, and GetDefaultMusicPath read from this
// isolated tree. Returns the temp home directory.
func hermeticHome(t *testing.T, configJSON string) string {
	t.Helper()
	tmpHome := t.TempDir()
	spindleDir := filepath.Join(tmpHome, ".spindle")
	if err := os.MkdirAll(spindleDir, 0755); err != nil {
		t.Fatal(err)
	}
	if configJSON != "" {
		if err := os.WriteFile(filepath.Join(spindleDir, "config.json"), []byte(configJSON), 0644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("HOME", tmpHome) // for os.UserHomeDir on non-Windows
	// Isolate KAZOO_DEFAULT_MUSIC_DIR so an externally-set value
	// cannot leak a real path into the authority roots.
	t.Setenv("KAZOO_DEFAULT_MUSIC_DIR", filepath.Join(tmpHome, "Music"))
	return tmpHome
}

// hermeticServer creates an isolated test server. It sets USERPROFILE to
// a temp dir containing .spindle/config.json with the given downloadPath,
// so buildAuthorityRoots sees only that path (plus ~/.spindle and ~/Music).
// No real user data is read or written.
func hermeticServer(t *testing.T, downloadPath string) (tmpHome string, result *serveResult, ts *httptest.Server) {
	t.Helper()
	cfg := "{}"
	if downloadPath != "" {
		escaped, _ := json.Marshal(downloadPath)
		cfg = fmt.Sprintf(`{"downloadPath":%s}`, string(escaped))
	}
	tmpHome = hermeticHome(t, cfg)

	// Ensure the download path directory exists so ResolveForContainment
	// can resolve it.
	if downloadPath != "" {
		os.MkdirAll(downloadPath, 0755)
	}
	// Also ensure ~/Music exists.
	os.MkdirAll(filepath.Join(tmpHome, "Music"), 0755)

	// Initialize the library database so handlers like EnsureLibraryFolder
	// that require libDB can work. Close it after the test so t.TempDir
	// cleanup can delete the file.
	if err := backend.InitLibraryDB(); err != nil {
		t.Fatalf("InitLibraryDB: %v", err)
	}
	t.Cleanup(backend.CloseLibraryDB)

	app := &App{serveMode: true}
	tempHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	ts = httptest.NewServer(tempHandler)
	authority := ts.Listener.Addr().String()
	ts.Close()

	result, err := app.buildServeHandler(authority)
	if err != nil {
		t.Fatalf("buildServeHandler: %v", err)
	}
	ts = httptest.NewUnstartedServer(result.Handler)
	l, err := net.Listen("tcp", authority)
	if err != nil {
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
	t.Cleanup(ts.Close)
	return tmpHome, result, ts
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
	// pathValidator needs at least one root; use a harmless dummy.
	validate := pathValidator([]string{`C:\Music`})
	allowlist := app.buildAPIAllowlist(validate)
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
	// Test the production handler on a real net.Listener without calling
	// app.startup — that would initialise databases, start background
	// workers, and touch the user profile.
	hermeticHome(t, "")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := listener.Addr().String()

	app := &App{serveMode: true}
	result, err := app.buildServeHandler(addr)
	if err != nil {
		listener.Close()
		t.Fatalf("buildServeHandler: %v", err)
	}

	srv := &http.Server{Handler: result.Handler}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { srv.Close() })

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

// mustJSON returns s as a JSON-encoded string literal for embedding in test payloads.
func mustJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// HERMETIC CONTAINMENT TESTS — all use hermeticServer, never touch ~/.spindle
// ---------------------------------------------------------------------------

// F1: Default music path as authority root (hermetic)
func TestDefaultMusicPathIsAuthorityRoot(t *testing.T) {
	tmpHome, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	// ~/Music is an authoritative root even with no downloadPath configured.
	musicDir := filepath.Join(tmpHome, "Music")
	body := `[{"downloadPath":` + mustJSON(t, musicDir) + `}]`
	resp := postAPI(t, client, ts.URL, "SaveSettings", body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SaveSettings to ~/Music: got %d, want 200", resp.StatusCode)
	}
}

func TestCleanInstallDefaultPathUsable(t *testing.T) {
	tmpHome, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	musicDir := filepath.Join(tmpHome, "Music")
	// EnsureLibraryFolder must accept ~/Music on a clean install.
	resp := postAPI(t, client, ts.URL, "EnsureLibraryFolder", `[`+mustJSON(t, musicDir)+`]`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("EnsureLibraryFolder ~/Music: got %d, want 200", resp.StatusCode)
	}

	// An unrelated path must still be rejected.
	resp2 := postAPI(t, client, ts.URL, "EnsureLibraryFolder", `["C:\\Windows\\System32"]`)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("unrelated path accepted: got %d, want 400", resp2.StatusCode)
	}
}

// F2: Roots are immutable per handler (hermetic)
func TestEnsureLibraryFolderRejectsArbitraryRoot(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	resp := postAPI(t, client, ts.URL, "EnsureLibraryFolder", `["C:\\Windows\\System32"]`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("arbitrary root: got %d, want 400", resp.StatusCode)
	}
}

func TestScanLibraryFolderRejectsArbitraryRoot(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	resp := postAPI(t, client, ts.URL, "ScanLibraryFolder", `["C:\\Windows\\System32"]`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("arbitrary root for scan: got %d, want 400", resp.StatusCode)
	}
}

func TestSaveSettingsRejectsArbitraryDownloadPath(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[{"downloadPath":"C:\\Windows\\System32"}]`
	resp := postAPI(t, client, ts.URL, "SaveSettings", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("arbitrary downloadPath: got %d, want 400", resp.StatusCode)
	}
}

func TestServeRootsAreImmutablePerHandler(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `["C:\\Windows\\System32"]`
	resp := postAPI(t, client, ts.URL, "EnsureLibraryFolder", body)
	resp.Body.Close()

	// Same path still rejected — roots did not expand.
	resp2 := postAPI(t, client, ts.URL, "ScanLibraryFolder", body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("roots expanded after EnsureLibraryFolder: got %d, want 400", resp2.StatusCode)
	}
}

func TestTwoHandlersHaveDifferentRoots(t *testing.T) {
	// Two handlers built with genuinely different download paths. Each must
	// accept its own root (200) and reject the other's (400).
	//
	// Uses CheckFilesExistence with an empty track list (non-mutating) so
	// no config is written by the test. Each handler's environment is set
	// via t.Setenv — never raw os.Setenv — so Go's test cleanup restores
	// everything.

	// Set up two isolated homes with different download paths.
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	dlPath1 := filepath.Join(dir1, "downloads")
	dlPath2 := filepath.Join(dir2, "downloads")
	home1 := filepath.Join(dir1, "home")
	home2 := filepath.Join(dir2, "home")
	for _, d := range []string{dlPath1, dlPath2,
		filepath.Join(home1, ".spindle"), filepath.Join(home1, "Music"),
		filepath.Join(home2, ".spindle"), filepath.Join(home2, "Music")} {
		os.MkdirAll(d, 0755)
	}

	cfg1, _ := json.Marshal(dlPath1)
	cfg2, _ := json.Marshal(dlPath2)
	os.WriteFile(filepath.Join(home1, ".spindle", "config.json"),
		[]byte(fmt.Sprintf(`{"downloadPath":%s}`, string(cfg1))), 0644)
	os.WriteFile(filepath.Join(home2, ".spindle", "config.json"),
		[]byte(fmt.Sprintf(`{"downloadPath":%s}`, string(cfg2))), 0644)

	// Build handler 1 under home1's environment.
	t.Setenv("USERPROFILE", home1)
	t.Setenv("HOME", home1)
	t.Setenv("KAZOO_DEFAULT_MUSIC_DIR", filepath.Join(home1, "Music"))
	app1 := &App{serveMode: true}
	tmp1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	authority1 := tmp1.Listener.Addr().String()
	tmp1.Close()
	r1, err := app1.buildServeHandler(authority1)
	if err != nil {
		t.Fatalf("handler 1: %v", err)
	}
	ts1 := httptest.NewUnstartedServer(r1.Handler)
	l1, err := net.Listen("tcp", authority1)
	if err != nil {
		l1, _ = net.Listen("tcp", "127.0.0.1:0")
		authority1 = l1.Addr().String()
		r1, _ = app1.buildServeHandler(authority1)
		ts1 = httptest.NewUnstartedServer(r1.Handler)
	}
	ts1.Listener = l1
	ts1.Start()
	defer ts1.Close()

	// Build handler 2 under home2's environment.
	t.Setenv("USERPROFILE", home2)
	t.Setenv("HOME", home2)
	t.Setenv("KAZOO_DEFAULT_MUSIC_DIR", filepath.Join(home2, "Music"))
	app2 := &App{serveMode: true}
	tmp2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	authority2 := tmp2.Listener.Addr().String()
	tmp2.Close()
	r2, err := app2.buildServeHandler(authority2)
	if err != nil {
		t.Fatalf("handler 2: %v", err)
	}
	ts2 := httptest.NewUnstartedServer(r2.Handler)
	l2, err := net.Listen("tcp", authority2)
	if err != nil {
		l2, _ = net.Listen("tcp", "127.0.0.1:0")
		authority2 = l2.Addr().String()
		r2, _ = app2.buildServeHandler(authority2)
		ts2 = httptest.NewUnstartedServer(r2.Handler)
	}
	ts2.Listener = l2
	ts2.Start()
	defer ts2.Close()

	c1 := bootstrap(t, ts1, r1.LaunchSecret)
	c2 := bootstrap(t, ts2, r2.LaunchSecret)

	// Helper: CheckFilesExistence with empty track list — non-mutating.
	// The endpoint validates outputDir (arg 0) against the handler's
	// frozen roots: 200 if contained, 400 if outside.
	checkDir := func(client *http.Client, tsURL, dir string) int {
		t.Helper()
		body := `[` + mustJSON(t, dir) + `,"", []]`
		resp := postAPI(t, client, tsURL, "CheckFilesExistence", body)
		resp.Body.Close()
		return resp.StatusCode
	}

	// Handler 1 accepts dlPath1 → exactly 200.
	if s := checkDir(c1, ts1.URL, dlPath1); s != http.StatusOK {
		t.Fatalf("handler 1 own root: got %d, want 200", s)
	}
	// Handler 1 rejects dlPath2 → exactly 400.
	if s := checkDir(c1, ts1.URL, dlPath2); s != http.StatusBadRequest {
		t.Fatalf("handler 1 other root: got %d, want 400", s)
	}
	// Handler 2 accepts dlPath2 → exactly 200.
	if s := checkDir(c2, ts2.URL, dlPath2); s != http.StatusOK {
		t.Fatalf("handler 2 own root: got %d, want 200", s)
	}
	// Handler 2 rejects dlPath1 → exactly 400.
	if s := checkDir(c2, ts2.URL, dlPath1); s != http.StatusBadRequest {
		t.Fatalf("handler 2 other root: got %d, want 400", s)
	}
}

// F3: Validate exact effective paths (hermetic)

// TestServeDownloadPathReturnsConfigured verifies the path resolution
// contract: after saving a downloadPath, that exact path is accepted by
// the endpoint's frozen validator (200), while an unrelated absolute path
// is rejected (400). This proves the roots captured at handler-build time
// include the configured downloadPath.
func TestServeDownloadPathReturnsConfigured(t *testing.T) {
	tmpHome, result, ts := hermeticServer(t, "")
	dlPath := filepath.Join(tmpHome, "Music")
	client := bootstrap(t, ts, result.LaunchSecret)

	// Set downloadPath via SaveSettings — must return exactly 200.
	resp := postAPI(t, client, ts.URL, "SaveSettings", `[{"downloadPath":`+mustJSON(t, dlPath)+`}]`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SaveSettings: got %d, want 200", resp.StatusCode)
	}

	// The configured downloadPath must be accepted by CheckFilesExistence → exactly 200.
	resp = postAPI(t, client, ts.URL, "CheckFilesExistence", `[`+mustJSON(t, dlPath)+`,"", []]`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("configured downloadPath: got %d, want 200", resp.StatusCode)
	}

	// An unrelated absolute path must be rejected → exactly 400.
	resp = postAPI(t, client, ts.URL, "CheckFilesExistence", `["C:\\Windows\\System32","", []]`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unrelated path: got %d, want 400", resp.StatusCode)
	}
}

// TestEmptyDotOutputDirResolvedByDownloadTrack verifies that empty and "."
// OutputDir values in DownloadTrack are NOT rejected as bad paths — they
// are replaced with the configured downloadPath before validation. We
// accept 500 (credential failure) or 200 as proof the path resolved;
// only 400 indicates a bug.
func TestEmptyDotOutputDirResolvedByDownloadTrack(t *testing.T) {
	tmpHome, result, ts := hermeticServer(t, "")
	dlPath := filepath.Join(tmpHome, "Music")
	client := bootstrap(t, ts, result.LaunchSecret)

	resp := postAPI(t, client, ts.URL, "SaveSettings", `[{"downloadPath":`+mustJSON(t, dlPath)+`}]`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SaveSettings: got %d, want 200", resp.StatusCode)
	}

	for _, dir := range []string{"", "."} {
		body := `[{"service":"tidal","query":"test","output_dir":` + mustJSON(t, dir) + `}]`
		resp = postAPI(t, client, ts.URL, "DownloadTrack", body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusBadRequest {
			t.Fatalf("output_dir=%q was rejected as bad path; should resolve to %s", dir, dlPath)
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("output_dir=%q: got unexpected %d", dir, resp.StatusCode)
		}
	}
}

func TestDownloadTrackRelativeOutputDirRejected(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[{"service":"tidal","query":"test","output_dir":"relative/path"}]`
	resp := postAPI(t, client, ts.URL, "DownloadTrack", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("relative output_dir: got %d, want 400", resp.StatusCode)
	}
}

func TestDownloadTrackTraversalOutputDirRejected(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[{"service":"tidal","query":"test","output_dir":"C:\\Music\\..\\..\\Windows"}]`
	resp := postAPI(t, client, ts.URL, "DownloadTrack", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("traversal output_dir: got %d, want 400", resp.StatusCode)
	}
}

func TestDownloadTrackPlaylistFolderValidated(t *testing.T) {
	tmpHome, result, ts := hermeticServer(t, "")
	dlPath := filepath.Join(tmpHome, "Music")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[{"service":"tidal","query":"test","output_dir":` +
		mustJSON(t, dlPath) + `,"playlist_name":"My Playlist"}]`
	resp := postAPI(t, client, ts.URL, "DownloadTrack", body)
	resp.Body.Close()
	// A 400 would mean the playlist subfolder was rejected as outside roots.
	// 500 is expected (no credentials). Both 200 and 500 prove path validation passed.
	if resp.StatusCode == http.StatusBadRequest {
		t.Fatal("valid playlist subfolder was rejected as outside roots")
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("playlist subfolder: got unexpected %d", resp.StatusCode)
	}
}

func TestDownloadLyricsEmptyOutputDirHandled(t *testing.T) {
	tmpHome, result, ts := hermeticServer(t, "")
	dlPath := filepath.Join(tmpHome, "Music")
	client := bootstrap(t, ts, result.LaunchSecret)

	resp := postAPI(t, client, ts.URL, "SaveSettings", `[{"downloadPath":`+mustJSON(t, dlPath)+`}]`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SaveSettings: got %d, want 200", resp.StatusCode)
	}

	body := `[{"track_name":"Test","artist_name":"Artist","output_dir":""}]`
	resp = postAPI(t, client, ts.URL, "DownloadLyrics", body)
	resp.Body.Close()
	// A 400 would mean the path was rejected. 500 means the path resolved
	// correctly but the lyrics download itself failed (expected). 200 would
	// mean it completed.
	if resp.StatusCode == http.StatusBadRequest {
		t.Fatal("empty output_dir in DownloadLyrics was rejected — should resolve to downloadPath")
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("DownloadLyrics empty dir: got unexpected %d", resp.StatusCode)
	}
}

func TestCheckFilesExistenceValidatesBothDirs(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	// outputDir outside roots → 400.
	body := `["C:\\Windows\\System32","C:\\Music",[]]`
	resp := postAPI(t, client, ts.URL, "CheckFilesExistence", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("outside outputDir: got %d, want 400", resp.StatusCode)
	}

	// rootDir outside roots → 400.
	body2 := `["","C:\\Windows\\System32",[]]`
	resp2 := postAPI(t, client, ts.URL, "CheckFilesExistence", body2)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("outside rootDir: got %d, want 400", resp2.StatusCode)
	}
}

func TestCheckFilesExistenceAbsoluteRelativePathRejected(t *testing.T) {
	tmpHome, result, ts := hermeticServer(t, "")
	musicDir := filepath.Join(tmpHome, "Music")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[` + mustJSON(t, musicDir) + `,"",` +
		`[{"spotify_id":"x","track_name":"a","artist_name":"b","relative_path":"C:\\Windows\\System32"}]]`
	resp := postAPI(t, client, ts.URL, "CheckFilesExistence", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("absolute relative_path: got %d, want 400", resp.StatusCode)
	}
}

func TestCheckFilesExistenceTraversalRelativePathRejected(t *testing.T) {
	tmpHome, result, ts := hermeticServer(t, "")
	musicDir := filepath.Join(tmpHome, "Music")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[` + mustJSON(t, musicDir) + `,"",` +
		`[{"spotify_id":"x","track_name":"a","artist_name":"b","relative_path":"..\\..\\Windows"}]]`
	resp := postAPI(t, client, ts.URL, "CheckFilesExistence", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("traversal relative_path: got %d, want 400", resp.StatusCode)
	}
}

func TestCheckFilesExistenceEmptyOutputDirWithRelativePathRejected(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	// Empty outputDir + nonempty RelativePath → must be rejected.
	body := `["","",` +
		`[{"spotify_id":"x","track_name":"a","artist_name":"b","relative_path":"subdir"}]]`
	resp := postAPI(t, client, ts.URL, "CheckFilesExistence", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty outputDir + nonempty relative_path: got %d, want 400", resp.StatusCode)
	}
}

func TestCheckFilesExistenceSymlinkEscapeRejected(t *testing.T) {
	tmpHome, result, ts := hermeticServer(t, "")
	musicDir := filepath.Join(tmpHome, "Music")
	client := bootstrap(t, ts, result.LaunchSecret)

	// Create a symlink inside Music that points outside the trusted roots.
	outsideDir := t.TempDir() // separate temp dir, NOT under tmpHome
	linkPath := filepath.Join(musicDir, "escape-link")
	if err := os.Symlink(outsideDir, linkPath); err != nil {
		t.Skipf("cannot create symlink (permissions): %v", err)
	}

	// Use "escape-link" as the RelativePath. After filepath.Join and
	// ResolveForContainment, it resolves to outsideDir — outside roots.
	body := `[` + mustJSON(t, musicDir) + `,"",` +
		`[{"spotify_id":"x","track_name":"a","artist_name":"b","relative_path":"escape-link"}]]`
	resp := postAPI(t, client, ts.URL, "CheckFilesExistence", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("symlink escape via relative_path: got %d, want 400", resp.StatusCode)
	}
}

func TestGetFlacInfoBatchRejectsBatchWithEscape(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[["C:\\Windows\\System32\\test.flac"]]`
	resp := postAPI(t, client, ts.URL, "GetFlacInfoBatch", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("escape in GetFlacInfoBatch: got %d, want 400", resp.StatusCode)
	}
}

func TestSetArtistImageRejectsOutsideLocalFile(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `["TestArtist","C:\\Windows\\System32\\notepad.exe"]`
	resp := postAPI(t, client, ts.URL, "SetArtistImage", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("outside local SetArtistImage: got %d, want 400", resp.StatusCode)
	}
}

func TestSetArtistBannerRejectsOutsideLocalFile(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `["TestArtist","C:\\Windows\\System32\\notepad.exe"]`
	resp := postAPI(t, client, ts.URL, "SetArtistBanner", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("outside local SetArtistBanner: got %d, want 400", resp.StatusCode)
	}
}

func TestSetArtistImageAllowsLocalURL(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	// Use a local httptest server instead of contacting example.com.
	imgServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("fake-image-data"))
	}))
	defer imgServer.Close()

	body := `["TestArtist",` + mustJSON(t, imgServer.URL+"/photo.jpg") + `]`
	resp := postAPI(t, client, ts.URL, "SetArtistImage", body)
	resp.Body.Close()
	// A 400 would mean the URL was incorrectly rejected as a local path
	// outside the library. 500 is expected (artist not found in empty DB).
	// Only 200 or 500 are acceptable; 400 proves a bug.
	if resp.StatusCode == http.StatusBadRequest {
		t.Fatal("URL source was rejected as outside library")
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("URL source: got unexpected %d", resp.StatusCode)
	}
}

func TestCoverEndpointRejectsOutsidePath(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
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

func TestPreviewRenameFilesBatchEscapeRejected(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
	client := bootstrap(t, ts, result.LaunchSecret)

	body := `[["C:\\Windows\\System32\\test.flac"],"{title}"]`
	resp := postAPI(t, client, ts.URL, "PreviewRenameFiles", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("escape in batch: got %d, want 400", resp.StatusCode)
	}
}

// Capabilities: all disabled by default
func TestServeCapabilitiesAllDisabledByDefault(t *testing.T) {
	_, result, ts := hermeticServer(t, "")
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

// ---------------------------------------------------------------------------
// Pure unit tests (no server, no filesystem, no network)
// ---------------------------------------------------------------------------

func TestValidateRelativePathAcceptsNormal(t *testing.T) {
	for _, p := range []string{"subdir", "Artist/Album", ""} {
		if err := validateRelativePath(p); err != nil {
			t.Fatalf("validateRelativePath(%q) rejected: %v", p, err)
		}
	}
}

func TestValidateRelativePathRejectsAbsolute(t *testing.T) {
	for _, p := range []string{`C:\Windows`, `D:\Data`} {
		if err := validateRelativePath(p); err == nil {
			t.Fatalf("validateRelativePath(%q) accepted absolute path", p)
		}
	}
}

func TestValidateRelativePathRejectsTraversal(t *testing.T) {
	for _, p := range []string{"..", `../../etc`, `subdir/../../escape`} {
		if err := validateRelativePath(p); err == nil {
			t.Fatalf("validateRelativePath(%q) accepted traversal", p)
		}
	}
}

func TestPathValidatorRejectsEmptyDotRelative(t *testing.T) {
	validate := pathValidator([]string{`C:\Music`})
	for _, p := range []string{"", ".", "relative/path"} {
		if err := validate(p); err == nil {
			t.Fatalf("pathValidator accepted %q", p)
		}
	}
}

func TestPathValidatorAcceptsContained(t *testing.T) {
	validate := pathValidator([]string{`C:\Music`})
	if err := validate(`C:\Music\test.flac`); err != nil {
		t.Fatalf("contained path rejected: %v", err)
	}
}

func TestPathValidatorRejectsOutside(t *testing.T) {
	validate := pathValidator([]string{`C:\Music`})
	if err := validate(`C:\Windows\System32`); err == nil {
		t.Fatal("outside path accepted")
	}
}

func TestPathValidatorFrozenCopy(t *testing.T) {
	roots := []string{`C:\Music`}
	validate := pathValidator(roots)
	roots[0] = `C:\Windows`
	if err := validate(`C:\Music\test.flac`); err != nil {
		t.Fatalf("mutation affected frozen roots: %v", err)
	}
}

// serveDownloadPath effective dir resolution
func TestEffectiveOutputDirResolution(t *testing.T) {
	// Empty or "." OutputDir must be replaced with a valid absolute path.
	// The DownloadTrack handler does: if "" or "." → serveDownloadPath().
	// This is a design contract, tested via hermeticServer integration above.
	// Here we verify the pure validator rejects "." and "" directly.
	validate := pathValidator([]string{`C:\Music`})
	if err := validate(""); err == nil {
		t.Fatal("empty passed validation — handler must substitute before calling")
	}
	if err := validate("."); err == nil {
		t.Fatal("dot passed validation — handler must substitute before calling")
	}
}
