package backend

// Community API session auth (v7.2.0 protocol, *.spotbye.qzz.io): a
// one-time browser verification issues a session id/secret, and every
// community request is then HMAC-signed. Replaces the old static x-api-key
// scheme. The protocol code is shared with the zarz backend
// (signed_session.go); this file holds the spotbye identity.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// communitySession is the spotbye session. Its record format, file name and
// signing (raw rolling key, X-Sig- headers, bare app version) are what the
// server has accepted since v7.2.0; changing any of them invalidates every
// stored session.
var communitySession = &signedSession{cfg: signedSessionConfig{
	name:          "community",
	fileName:      "community_session.json",
	dir:           EnsureAppDir,
	baseURL:       GetCommunityVerifyURL,
	appVersion:    communityAppVersion,
	platform:      "desktop",
	schemeLabel:   "SPOTIFLAC-HMAC-V1",
	headerPrefix:  "X-Sig-",
	windowSeconds: 300,
	// The rate-limit budget belongs to the session; a new one starts
	// fresh, so carrying the old meter period over would stall it.
	onCleared: resetCommunityPace,
}}

func ensureCommunitySession() (*signedSessionRecord, error) {
	return communitySession.ensure()
}

func clearCommunitySessionCredentials() {
	communitySession.clearCredentials()
}

func signCommunityRequest(req *http.Request, record *signedSessionRecord) error {
	return communitySession.sign(req, record)
}

func communityAppVersion() string {
	version := strings.TrimSpace(AppVersion)
	if version == "" || version == "Unknown" {
		return "unknown"
	}
	return version
}

func communityRandomHex(size int) string {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func communityHMAC(key, message []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(message)
	return mac.Sum(nil)
}
