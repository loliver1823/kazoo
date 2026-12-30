// Package releasesig signs and verifies Kazoo release checksum manifests.
//
// A release carries SHA256SUMS (sha256sum format: "<hex>  <file>") and
// SHA256SUMS.sig: the base64 Ed25519 signature over the exact SHA256SUMS
// bytes. The private key exists only as the GitHub Actions secret
// KAZOO_RELEASE_SIGNING_KEY (base64 32-byte seed) and the owner's offline
// copy; the public key below is compiled into every build. A compromised
// GitHub release can replace both files but cannot produce a signature that
// verifies, so the updater refuses it (AUD-002).
package releasesig

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// PublicKey is the release-signing public key (base64, 32 bytes).
const PublicKey = "A/wktWTZgIK6+K1U+JRrXvU77o1hdjID1sPya93oZRE="

// ManifestName and SignatureName are the release asset names.
const (
	ManifestName  = "SHA256SUMS"
	SignatureName = "SHA256SUMS.sig"
)

func decodeKey(b64 string, size int) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("key is not base64: %w", err)
	}
	if len(raw) != size {
		return nil, fmt.Errorf("key is %d bytes, want %d", len(raw), size)
	}
	return raw, nil
}

// Sign returns the signature text for a manifest, from a base64 seed.
func Sign(seedB64 string, manifest []byte) (string, error) {
	seed, err := decodeKey(seedB64, ed25519.SeedSize)
	if err != nil {
		return "", err
	}
	sig := ed25519.Sign(ed25519.NewKeyFromSeed(seed), manifest)
	return base64.StdEncoding.EncodeToString(sig) + "\n", nil
}

// Verify checks a manifest's signature text against a base64 public key.
func Verify(publicKeyB64 string, manifest, sigText []byte) error {
	pub, err := decodeKey(publicKeyB64, ed25519.PublicKeySize)
	if err != nil {
		return err
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigText)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("signature is malformed")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), manifest, sig) {
		return errors.New("signature does not match the release manifest")
	}
	return nil
}

// ParseManifest maps file name → lowercase hex SHA-256. Lines that are not
// "<64 hex>  <name>" are ignored; a "*" binary-mode marker is stripped.
func ParseManifest(manifest []byte) map[string]string {
	sums := map[string]string{}
	for _, line := range strings.Split(string(manifest), "\n") {
		parts := strings.Fields(line)
		if len(parts) < 2 || len(parts[0]) != 64 {
			continue
		}
		if _, err := hex.DecodeString(parts[0]); err != nil {
			continue
		}
		name := strings.TrimPrefix(parts[len(parts)-1], "*")
		sums[name] = strings.ToLower(parts[0])
	}
	return sums
}
