package releasesig

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
)

func testKeys(t *testing.T) (seedB64, pubB64 string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(priv.Seed()), base64.StdEncoding.EncodeToString(pub)
}

const manifest = "32ce843a699eb08ac4efc3d6b794c3e3fa4cf499d2d0e72473043576a2b0d56e  Kazoo.exe\n" +
	"1caa5994a439d36cc148861ae354c542c2d27530fcdcbdf47fff59311a94c7c0 *Kazoo.dmg\n"

func TestSignVerifyRoundTrip(t *testing.T) {
	seed, pub := testKeys(t)
	sig, err := Sign(seed, []byte(manifest))
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(pub, []byte(manifest), []byte(sig)); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
}

func TestVerifyRejectsTamperedManifest(t *testing.T) {
	seed, pub := testKeys(t)
	sig, _ := Sign(seed, []byte(manifest))
	tampered := strings.Replace(manifest, "32ce", "42ce", 1)
	if err := Verify(pub, []byte(tampered), []byte(sig)); err == nil {
		t.Fatal("a manifest with a substituted hash verified")
	}
}

func TestVerifyRejectsOtherKey(t *testing.T) {
	seed, _ := testKeys(t)
	_, otherPub := testKeys(t)
	sig, _ := Sign(seed, []byte(manifest))
	if err := Verify(otherPub, []byte(manifest), []byte(sig)); err == nil {
		t.Fatal("a signature from a different key verified")
	}
}

func TestVerifyRejectsMalformedSignature(t *testing.T) {
	_, pub := testKeys(t)
	for _, sig := range []string{"", "not base64!!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if err := Verify(pub, []byte(manifest), []byte(sig)); err == nil {
			t.Fatalf("malformed signature %q verified", sig)
		}
	}
}

func TestEmbeddedPublicKeyIsWellFormed(t *testing.T) {
	if _, err := decodeKey(PublicKey, ed25519.PublicKeySize); err != nil {
		t.Fatalf("embedded public key: %v", err)
	}
}

func TestParseManifest(t *testing.T) {
	sums := ParseManifest([]byte(manifest + "garbage line\n" + strings.Repeat("z", 64) + "  bad.hex\n"))
	if len(sums) != 2 {
		t.Fatalf("got %d entries, want 2: %v", len(sums), sums)
	}
	if sums["Kazoo.dmg"] != "1caa5994a439d36cc148861ae354c542c2d27530fcdcbdf47fff59311a94c7c0" {
		t.Fatalf("binary-mode marker not stripped: %v", sums)
	}
}
