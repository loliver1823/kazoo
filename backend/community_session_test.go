package backend

// AUD-029: identity, callback-state and nonce generation must fail closed
// when the cryptographic random source fails — never fall back to a
// predictable timestamp. These tests never touch the network.

import (
	"bytes"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"io"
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
	if rec, err := loadCommunitySession(); err == nil {
		t.Fatalf("minted an install ID without entropy: %+v", rec)
	}
	if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
		t.Fatalf("session file written without entropy (stat err %v)", err)
	}

	withCommunityRand(t, cryptorand.Reader)
	rec, err := loadCommunitySession()
	if err != nil {
		t.Fatalf("load with entropy: %v", err)
	}
	if _, err := hex.DecodeString(rec.InstallID); err != nil || len(rec.InstallID) != 32 {
		t.Fatalf("install ID %q is not 16 random bytes in hex", rec.InstallID)
	}

	withCommunityRand(t, failingReader{})
	again, err := loadCommunitySession()
	if err != nil || again.InstallID != rec.InstallID {
		t.Fatalf("existing install ID: got %+v, %v; want %q", again, err, rec.InstallID)
	}
}

// A request is not signed (and so not sent) with a predictable nonce.
func TestSignCommunityRequestFailsClosedWithoutEntropy(t *testing.T) {
	record := &communitySessionRecord{SessionID: "sid", SessionSecret: "secret"}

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
