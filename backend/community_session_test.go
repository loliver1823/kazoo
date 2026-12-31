package backend

// AUD-029: identity, callback-state and nonce generation must fail closed
// when the cryptographic random source fails — never fall back to a
// predictable timestamp. Both signed sessions (spotbye and zarz) draw from
// the same source, so both are held to it. These tests never touch the
// network beyond local httptest servers.

import (
	"bytes"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("entropy source down") }

// withCommunityRand swaps the community entropy source for one test.
func withCommunityRand(t *testing.T, r io.Reader) {
	t.Helper()
	prev := communityRandReader
	communityRandReader = r
	t.Cleanup(func() { communityRandReader = prev })
}

func communityHermeticHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	return home
}

var signatureHeaderNames = []string{"Session", "Timestamp", "Nonce", "Body-SHA256", "Signature", "App-Version", "Platform"}

func TestCommunityRandomHexFailsClosed(t *testing.T) {
	for name, r := range map[string]io.Reader{
		"error":      failingReader{},
		"short read": bytes.NewReader([]byte{1, 2, 3}), // 3 of 16 bytes, then EOF
	} {
		withCommunityRand(t, r)
		got, err := communityRandomHex(16)
		if err == nil {
			t.Errorf("%s: got %q and no error; must fail closed", name, got)
		}
		if got != "" {
			t.Errorf("%s: returned %q alongside the error", name, got)
		}
	}
}

func TestCommunityRandomHexReadsRandomSource(t *testing.T) {
	src := []byte{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02}
	withCommunityRand(t, bytes.NewReader(src))
	got, err := communityRandomHex(len(src))
	if err != nil || got != hex.EncodeToString(src) {
		t.Fatalf("got %q, %v; want %q", got, err, hex.EncodeToString(src))
	}

	withCommunityRand(t, cryptorand.Reader)
	a, errA := communityRandomHex(16)
	b, errB := communityRandomHex(16)
	if errA != nil || errB != nil || len(a) != 32 || a == b {
		t.Fatalf("crypto/rand output: %q (%v), %q (%v)", a, errA, b, errB)
	}
}

// No install ID is minted or persisted without entropy; an existing one
// keeps working because it needs no new randomness.
func TestLoadCommunitySessionFailsClosedWithoutEntropy(t *testing.T) {
	home := communityHermeticHome(t)
	sessionFile := filepath.Join(home, ".spindle", "community_session.json")

	withCommunityRand(t, failingReader{})
	if rec, err := communitySession.current(); err == nil {
		t.Fatalf("minted an install ID without entropy: %+v", rec)
	}
	if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
		t.Fatalf("session file written without entropy (stat err %v)", err)
	}

	withCommunityRand(t, cryptorand.Reader)
	rec, err := communitySession.current()
	if err != nil {
		t.Fatalf("load with entropy: %v", err)
	}
	if _, err := hex.DecodeString(rec.InstallID); err != nil || len(rec.InstallID) != 32 {
		t.Fatalf("install ID %q is not 16 random bytes in hex", rec.InstallID)
	}

	withCommunityRand(t, failingReader{})
	again, err := communitySession.current()
	if err != nil || again.InstallID != rec.InstallID {
		t.Fatalf("existing install ID: got %+v, %v; want %q", again, err, rec.InstallID)
	}
}

// The zarz session keeps its own install ID under the same rule.
func TestLoadZarzSessionFailsClosedWithoutEntropy(t *testing.T) {
	dir := t.TempDir()
	session := newZarzSession()
	session.cfg.dir = func() (string, error) { return dir, nil }
	sessionFile := filepath.Join(dir, "zarz_session.json")

	withCommunityRand(t, failingReader{})
	if rec, err := session.current(); err == nil {
		t.Fatalf("minted a zarz install ID without entropy: %+v", rec)
	}
	if _, err := session.ensure(); err == nil {
		t.Fatal("ensure() produced a zarz session without entropy")
	}
	if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
		t.Fatalf("zarz_session.json written without entropy (stat err %v)", err)
	}

	withCommunityRand(t, cryptorand.Reader)
	rec, err := session.current()
	if err != nil {
		t.Fatalf("load with entropy: %v", err)
	}
	if _, err := hex.DecodeString(rec.InstallID); err != nil || len(rec.InstallID) != 32 {
		t.Fatalf("zarz install ID %q is not 16 random bytes in hex", rec.InstallID)
	}

	withCommunityRand(t, failingReader{})
	again, err := session.current()
	if err != nil || again.InstallID != rec.InstallID {
		t.Fatalf("existing zarz install ID: got %+v, %v; want %q", again, err, rec.InstallID)
	}
}

// A request is not signed (and so not sent) with a predictable nonce.
func TestSignCommunityRequestFailsClosedWithoutEntropy(t *testing.T) {
	record := &signedSessionRecord{SessionID: "sid", SessionSecret: "secret"}

	withCommunityRand(t, failingReader{})
	req := httptest.NewRequest("POST", "https://community.invalid/v1/x", strings.NewReader(`{"a":1}`))
	if err := signCommunityRequest(req, record); err == nil {
		t.Fatal("signed a request without entropy")
	}
	for _, h := range []string{"X-Sig-Nonce", "X-Sig-Signature", "X-Sig-Session"} {
		if v := req.Header.Get(h); v != "" {
			t.Errorf("%s set to %q on a request that failed to sign", h, v)
		}
	}

	withCommunityRand(t, cryptorand.Reader)
	req = httptest.NewRequest("POST", "https://community.invalid/v1/x", strings.NewReader(`{"a":1}`))
	if err := signCommunityRequest(req, record); err != nil {
		t.Fatalf("sign with entropy: %v", err)
	}
	if n := req.Header.Get("X-Sig-Nonce"); len(n) != 24 {
		t.Fatalf("nonce %q is not 12 random bytes in hex", n)
	}
	if body, _ := io.ReadAll(req.Body); string(body) != `{"a":1}` {
		t.Fatalf("body not restored after signing: %q", body)
	}
}

func TestSignZarzRequestFailsClosedWithoutEntropy(t *testing.T) {
	record := &signedSessionRecord{SessionID: "sid", SessionSecret: "secret"}
	session := newZarzSession()

	withCommunityRand(t, failingReader{})
	req := httptest.NewRequest("POST", "https://api.zarz.invalid/v2/dl/qbz", strings.NewReader(`{"a":1}`))
	if err := session.sign(req, record); err == nil {
		t.Fatal("signed a zarz request without entropy")
	}
	for _, name := range signatureHeaderNames {
		if v := req.Header.Get("X-Zarz-" + name); v != "" {
			t.Errorf("X-Zarz-%s set to %q on a request that failed to sign", name, v)
		}
	}

	withCommunityRand(t, cryptorand.Reader)
	req = httptest.NewRequest("POST", "https://api.zarz.invalid/v2/dl/qbz", strings.NewReader(`{"a":1}`))
	if err := session.sign(req, record); err != nil {
		t.Fatalf("sign with entropy: %v", err)
	}
	if n := req.Header.Get("X-Zarz-Nonce"); len(n) != 24 {
		t.Fatalf("nonce %q is not 12 random bytes in hex", n)
	}
	if body, _ := io.ReadAll(req.Body); string(body) != `{"a":1}` {
		t.Fatalf("body not restored after signing: %q", body)
	}
}

// With a usable session but no entropy for the nonce, nothing reaches the
// gateway: no ticket request, no download request.
func TestZarzSendsNothingUnsignedWithoutEntropy(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	useFakeZarz(t, f)
	if _, err := zarzSession.ensure(); err != nil {
		t.Fatalf("ensure: %v", err)
	}

	withCommunityRand(t, failingReader{})
	_, err := NewQobuzDownloader().getQobuzZarzDownloadURL(1, "27")
	if err == nil || !strings.Contains(err.Error(), "secure random source unavailable") {
		t.Fatalf("error = %v", err)
	}
	if len(f.ticketBodies) != 0 || len(f.dlBodies) != 0 {
		t.Fatalf("sent %d ticket and %d download requests without a nonce", len(f.ticketBodies), len(f.dlBodies))
	}
}

// Without entropy for the callback state the verification stops before it
// opens a listener: the gateway is never asked for a challenge and no
// browser opens, for either backend.
func TestVerificationStopsWithoutEntropy(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)
	if _, err := zarzSession.current(); err != nil { // install ID minted with entropy
		t.Fatal(err)
	}

	withCommunityRand(t, failingReader{})
	if _, err := zarzSession.ensure(); err == nil || !strings.Contains(err.Error(), "secure random source unavailable") {
		t.Fatalf("zarz ensure error = %v", err)
	}
	if len(f.bootstrapQueries) != 0 || browser.count() != 0 {
		t.Fatalf("zarz verification went ahead without entropy (bootstraps %d, challenges %d)", len(f.bootstrapQueries), browser.count())
	}

	bootstraps := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bootstraps++
		http.Error(w, "unexpected", http.StatusTeapot)
	}))
	defer srv.Close()
	dir := t.TempDir()
	cfg := communitySession.cfg
	cfg.dir = func() (string, error) { return dir, nil }
	cfg.baseURL = func() string { return srv.URL }
	spotbye := &signedSession{cfg: cfg}
	withCommunityRand(t, cryptorand.Reader)
	if _, err := spotbye.current(); err != nil {
		t.Fatal(err)
	}
	withCommunityRand(t, failingReader{})
	if _, err := spotbye.ensure(); err == nil || !strings.Contains(err.Error(), "secure random source unavailable") {
		t.Fatalf("spotbye ensure error = %v", err)
	}
	if bootstraps != 0 || browser.count() != 0 {
		t.Fatalf("spotbye verification went ahead without entropy (bootstraps %d, challenges %d)", bootstraps, browser.count())
	}
}

// The old host now shows a web page: a home server finds out by itself, and
// nobody is asked to do a check for it.
func TestAServiceThatIsGoneIsLeftAlone(t *testing.T) {
	resetVerificationState(t)
	browser, _ := useFakeZarz(t, newFakeZarz(t))
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		_, _ = w.Write([]byte("<!DOCTYPE html><title>Support us</title>"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	cfg := communitySession.cfg
	cfg.dir = func() (string, error) { return dir, nil }
	cfg.baseURL = func() string { return srv.URL }
	for _, home := range []bool{true, false} {
		ChecksNeedAPerson.Store(home)
		t.Cleanup(func() { ChecksNeedAPerson.Store(false) })
		asked = 0
		s := &signedSession{cfg: cfg}
		for range 3 {
			_, err := s.ensure()
			if !errors.Is(err, errServiceGone) {
				t.Fatalf("home %v: err = %v", home, err)
			}
			if _, waits := SourceBreakWait("tidal", "community verification failed: "+err.Error()); waits {
				t.Fatal("songs wait for a service that is gone")
			}
		}
		if asked != 1 || browser.count() != 0 {
			t.Fatalf("home %v: asked %d times, %d checks", home, asked, browser.count())
		}
	}
}
