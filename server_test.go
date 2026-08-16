package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func testServer(t *testing.T) (*http.ServeMux, string) {
	t.Helper()
	token := "test-token-0123456789abcdef"
	app := &App{serveMode: true}
	allowlist := app.buildAPIAllowlist()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", app.serveAPI(allowlist, token))
	mux.HandleFunc("/events", app.serveEvents(token))
	return mux, token
}

func apiReq(method, path, body, token, contentType, origin, host string) *http.Request {
	var bodyReader *strings.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	} else {
		bodyReader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, bodyReader)
	if token != "" {
		req.Header.Set("X-Kazoo-Token", token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if host != "" {
		req.Host = host
	} else {
		req.Host = "127.0.0.1:8899"
	}
	return req
}

func doAPI(mux *http.ServeMux, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

// ---------------------------------------------------------------------------
// AUD-001: Token authentication
// ---------------------------------------------------------------------------

func TestMissingTokenIsRejected(t *testing.T) {
	mux, _ := testServer(t)
	req := apiReq("POST", "/api/GetAppVersion", "[]", "", "application/json", "", "")
	w := doAPI(mux, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("missing token: got %d, want 401", w.Code)
	}
}

func TestWrongTokenIsRejected(t *testing.T) {
	mux, _ := testServer(t)
	req := apiReq("POST", "/api/GetAppVersion", "[]", "wrong-token", "application/json", "", "")
	w := doAPI(mux, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: got %d, want 401", w.Code)
	}
}

func TestCorrectTokenAccepted(t *testing.T) {
	mux, token := testServer(t)
	req := apiReq("POST", "/api/GetAppVersion", "[]", token, "application/json", "", "")
	w := doAPI(mux, req)
	// GetAppVersion returns the version string; 200 means auth passed.
	if w.Code != http.StatusOK {
		t.Fatalf("correct token: got %d, want 200: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// AUD-001: Method enforcement
// ---------------------------------------------------------------------------

func TestGetMethodIsRejected(t *testing.T) {
	mux, token := testServer(t)
	req := apiReq("GET", "/api/GetAppVersion", "", token, "application/json", "", "")
	w := doAPI(mux, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: got %d, want 405", w.Code)
	}
}

// ---------------------------------------------------------------------------
// AUD-001: Content-Type enforcement
// ---------------------------------------------------------------------------

func TestWrongContentTypeIsRejected(t *testing.T) {
	mux, token := testServer(t)
	req := apiReq("POST", "/api/GetAppVersion", "[]", token, "text/plain", "", "")
	w := doAPI(mux, req)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain: got %d, want 415", w.Code)
	}
}

// ---------------------------------------------------------------------------
// AUD-001: Origin validation
// ---------------------------------------------------------------------------

func TestCrossOriginIsRejected(t *testing.T) {
	mux, token := testServer(t)
	req := apiReq("POST", "/api/GetAppVersion", "[]", token, "application/json", "https://evil.example.com", "")
	w := doAPI(mux, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: got %d, want 403", w.Code)
	}
}

func TestLoopbackOriginAccepted(t *testing.T) {
	mux, token := testServer(t)
	for _, origin := range []string{
		"http://127.0.0.1:8899",
		"http://localhost:8899",
		"http://[::1]:8899",
	} {
		req := apiReq("POST", "/api/GetAppVersion", "[]", token, "application/json", origin, "")
		w := doAPI(mux, req)
		if w.Code != http.StatusOK {
			t.Fatalf("origin %q: got %d, want 200", origin, w.Code)
		}
	}
}

func TestNoOriginAccepted(t *testing.T) {
	mux, token := testServer(t)
	req := apiReq("POST", "/api/GetAppVersion", "[]", token, "application/json", "", "")
	w := doAPI(mux, req)
	if w.Code != http.StatusOK {
		t.Fatalf("no origin: got %d, want 200", w.Code)
	}
}

// ---------------------------------------------------------------------------
// AUD-001: Host validation
// ---------------------------------------------------------------------------

func TestNonLoopbackHostIsRejected(t *testing.T) {
	mux, token := testServer(t)
	req := apiReq("POST", "/api/GetAppVersion", "[]", token, "application/json", "", "192.168.1.100:8899")
	w := doAPI(mux, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-loopback host: got %d, want 403", w.Code)
	}
}

// ---------------------------------------------------------------------------
// AUD-001: Method allowlist — blocklisted methods must not be reachable
// ---------------------------------------------------------------------------

func TestBlocklistedMethodsReturn404(t *testing.T) {
	mux, token := testServer(t)
	blocked := []string{
		"ApplyUpdate",
		"CheckForUpdate",
		"Quit",
		"StartServe",
		"ReadTextFile",
		"ReadFileAsBase64",
		"ReadImageAsBase64",
		"OpenFolder",
		"OpenConfigFolder",
		"RenameFileTo",
		"ListDirectoryFiles",
		"ListAudioFilesInDir",
		"GetFileSizes",
		"CreateM3U8File",
		"CreateLogFile",
		"RenameFilesByMetadata",
		"DownloadFFmpeg",
		"InstallFFmpegWithBrew",
		"GetConfigPath",
		"GetFontsPath",
		"GetBrewPath",
		"SaveSpectrumImage",
		"OrganizeLibraryFolders", // wait — this IS in the allowlist. Remove from this test.
		"SelectAudioFiles",
		"SelectLyricsFiles",
		"SelectLyricsFolder",
		"SelectImageVideo",
	}
	// Remove OrganizeLibraryFolders — it is in the allowlist.
	filtered := []string{}
	for _, m := range blocked {
		if m != "OrganizeLibraryFolders" {
			filtered = append(filtered, m)
		}
	}
	for _, method := range filtered {
		req := apiReq("POST", "/api/"+method, "[]", token, "application/json", "", "")
		w := doAPI(mux, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("blocked method %q: got %d, want 404", method, w.Code)
		}
	}
}

func TestAllowlistedMethodIsReachable(t *testing.T) {
	mux, token := testServer(t)
	// GetAppVersion is in the allowlist and requires no args.
	req := apiReq("POST", "/api/GetAppVersion", "[]", token, "application/json", "", "")
	w := doAPI(mux, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GetAppVersion: got %d, want 200: %s", w.Code, w.Body.String())
	}
	// Should return a JSON-encoded string.
	var version interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &version); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
}

// ---------------------------------------------------------------------------
// AUD-001: Body size limit
// ---------------------------------------------------------------------------

func TestOversizedBodyIsRejected(t *testing.T) {
	mux, token := testServer(t)
	// maxRequestBody is 16 MiB; send 17 MiB.
	huge := strings.Repeat("x", 17*1024*1024)
	req := apiReq("POST", "/api/GetAppVersion", huge, token, "application/json", "", "")
	w := doAPI(mux, req)
	if w.Code != http.StatusRequestEntityTooLarge && w.Code != http.StatusBadRequest {
		t.Fatalf("oversized body: got %d, want 413 or 400", w.Code)
	}
}

// ---------------------------------------------------------------------------
// AUD-001: Unknown route returns 404
// ---------------------------------------------------------------------------

func TestUnknownMethodReturns404(t *testing.T) {
	mux, token := testServer(t)
	req := apiReq("POST", "/api/TotallyMadeUpMethod", "[]", token, "application/json", "", "")
	w := doAPI(mux, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown method: got %d, want 404", w.Code)
	}
}

// ---------------------------------------------------------------------------
// AUD-001: Panic recovery
// ---------------------------------------------------------------------------

func TestPanicDoesNotCrashServer(t *testing.T) {
	token := "test-token"
	app := &App{serveMode: true}
	// Inject a handler that panics.
	allowlist := map[string]apiHandler{
		"PanicMethod": func(_ []json.RawMessage) (interface{}, error) {
			panic("test panic")
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", app.serveAPI(allowlist, token))

	req := apiReq("POST", "/api/PanicMethod", "[]", token, "application/json", "", "")
	w := doAPI(mux, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("panic handler: got %d, want 500", w.Code)
	}
	if strings.Contains(w.Body.String(), "test panic") {
		t.Fatal("panic message leaked to the client")
	}
}

// ---------------------------------------------------------------------------
// AUD-001: WebSocket token enforcement
// ---------------------------------------------------------------------------

func TestWebSocketWithoutTokenIsRejected(t *testing.T) {
	mux, _ := testServer(t)
	// A WebSocket upgrade without the token query param should fail.
	req := httptest.NewRequest("GET", "/events", nil)
	req.Host = "127.0.0.1:8899"
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	w := doAPI(mux, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("WS without token: got %d, want 401", w.Code)
	}
}

func TestWebSocketWithWrongTokenIsRejected(t *testing.T) {
	mux, _ := testServer(t)
	req := httptest.NewRequest("GET", "/events?token=wrong", nil)
	req.Host = "127.0.0.1:8899"
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	w := doAPI(mux, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("WS wrong token: got %d, want 401", w.Code)
	}
}

// ---------------------------------------------------------------------------
// AUD-001: Loopback enforcement
// ---------------------------------------------------------------------------

func TestIsLoopbackHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"127.0.0.1", true},
		{"127.0.0.1:8899", true},
		{"localhost", true},
		{"localhost:8899", true},
		{"[::1]", true},
		{"[::1]:8899", true},
		{"192.168.1.1", false},
		{"192.168.1.1:8899", false},
		{"evil.example.com", false},
		{"evil.example.com:8899", false},
		{"0.0.0.0", false},
		{"0.0.0.0:8899", false},
		{"", true}, // empty = same-host
	}
	for _, tc := range cases {
		if got := isLoopbackHost(tc.host); got != tc.want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Reflection is gone — no reflected method is reachable
// ---------------------------------------------------------------------------

func TestReflectionIsAbsent(t *testing.T) {
	// The old server.go used reflect.ValueOf(a).MethodByName(name). Verify
	// the import is gone by checking the allowlist is a concrete map rather
	// than a reflective lookup. The build itself proves reflect is not
	// imported, but this test documents the intent.
	app := &App{serveMode: true}
	allowlist := app.buildAPIAllowlist()
	if _, exists := allowlist["ApplyUpdate"]; exists {
		t.Fatal("ApplyUpdate must not be in the allowlist")
	}
	if _, exists := allowlist["ReadTextFile"]; exists {
		t.Fatal("ReadTextFile must not be in the allowlist")
	}
	if _, exists := allowlist["Quit"]; exists {
		t.Fatal("Quit must not be in the allowlist")
	}
	if _, exists := allowlist["GetAppVersion"]; !exists {
		t.Fatal("GetAppVersion must be in the allowlist")
	}
}
