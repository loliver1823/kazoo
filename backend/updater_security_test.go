package backend

import "testing"

// ---------------------------------------------------------------------------
// AUD-002: Download URL validation
// ---------------------------------------------------------------------------

func TestValidateDownloadURLAcceptsTrustedHosts(t *testing.T) {
	urls := []string{
		"https://github.com/loliver1823/kazoo/releases/download/v1.2.13/Kazoo.exe",
		"https://objects.githubusercontent.com/github-production-release-asset/abc123",
	}
	for _, u := range urls {
		if err := validateDownloadURL(u); err != nil {
			t.Errorf("trusted URL rejected: %s: %v", u, err)
		}
	}
}

func TestValidateDownloadURLRejectsUntrustedHost(t *testing.T) {
	if err := validateDownloadURL("https://evil.example.com/Kazoo.exe"); err == nil {
		t.Fatal("untrusted host accepted")
	}
}

func TestValidateDownloadURLRejectsHTTP(t *testing.T) {
	if err := validateDownloadURL("http://github.com/loliver1823/kazoo/releases/download/v1/Kazoo.exe"); err == nil {
		t.Fatal("HTTP accepted — must require HTTPS")
	}
}

func TestValidateDownloadURLRejectsEmpty(t *testing.T) {
	if err := validateDownloadURL(""); err == nil {
		t.Fatal("empty URL accepted")
	}
}

func TestValidateDownloadURLRejectsCallerControlled(t *testing.T) {
	// The old ApplyUpdate accepted assetURL from the caller. An attacker
	// who could reach the API (AUD-001) could supply any URL to execute
	// arbitrary code. This test documents the fix: the URL is no longer
	// caller-controlled, and even if it were, non-GitHub hosts are rejected.
	if err := validateDownloadURL("https://attacker.com/payload.exe"); err == nil {
		t.Fatal("attacker-controlled URL accepted")
	}
}

// ---------------------------------------------------------------------------
// AUD-002: ApplyUpdate no longer accepts a URL parameter
// ---------------------------------------------------------------------------

func TestApplyUpdateSignatureHasNoURLParameter(t *testing.T) {
	// This is a compile-time check. If ApplyUpdate's signature changes to
	// accept a string again, this file will fail to compile because the
	// call below passes no arguments. The test is intentionally trivial —
	// the value is in the compilation, not the assertion.
	//
	// We can't call ApplyUpdate() in a unit test (it would try to fetch
	// a real release), but we can verify the function exists with this
	// signature at compile time.
	var fn func() (bool, string, error) = ApplyUpdate
	_ = fn
}

// ---------------------------------------------------------------------------
// AUD-002: Version comparison
// ---------------------------------------------------------------------------

func TestVersionNewerComprehensive(t *testing.T) {
	cases := []struct {
		latest, current string
		want            bool
	}{
		{"v1.2.13", "v1.2.12", true},
		{"v1.2.12", "v1.2.12", false},
		{"v1.2.11", "v1.2.12", false},
		{"v2.0.0", "v1.99.99", true},
		{"v1.3.0", "v1.2.99", true},
		{"not-a-version", "v1.0.0", false},
		{"v1.0.0", "not-a-version", false},
	}
	for _, tc := range cases {
		if got := versionNewer(tc.latest, tc.current); got != tc.want {
			t.Errorf("versionNewer(%q, %q) = %v, want %v", tc.latest, tc.current, got, tc.want)
		}
	}
}
