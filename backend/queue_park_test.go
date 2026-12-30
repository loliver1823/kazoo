package backend

import (
	"net/http"
	"testing"
	"time"
)

func TestSourceBreakWait(t *testing.T) {
	t.Cleanup(func() { ClearServiceCooldown("Tidal") })
	cases := []struct {
		msg  string
		want time.Duration
		ok   bool
	}{
		{"The server is taking a scheduled short break. Please try again in about 12 minute(s).", 12*time.Minute + 15*time.Second, true},
		{"on cooldown, 30 seconds left", 45 * time.Second, true},
		{"The server is taking a scheduled short break.", 0, true},
		{"track not found on Qobuz", 0, false},
		{"zarz verification failed: browser check not completed; asking again in 9 min", 9 * time.Minute, true},
		{"zarz verification failed: verification timed out", signedSessionVerifyCooldown, true},
		{"zarz verification failed: too many check attempts; asking again in 42 min", 42 * time.Minute, true},
		{"community verification failed: verification bootstrap returned HTTP 500", signedSessionVerifyCooldown, true},
		{"zarz verification failed: hourly limit cooldown, trying again in about 7 minutes", 7*time.Minute + 15*time.Second, true},
	}
	for _, c := range cases {
		if got, ok := SourceBreakWait("qobuz", c.msg); got != c.want || ok != c.ok {
			t.Errorf("%q: got %v %v, want %v %v", c.msg, got, ok, c.want, c.ok)
		}
	}
	// The recorded break counts even when a later provider's error hides it.
	SetServiceCooldown("Tidal", 600, "break")
	if got, ok := SourceBreakWait("tidal", "zarz: HTTP 429"); !ok || got < 590*time.Second || got > 600*time.Second {
		t.Errorf("recorded break: got %v %v", got, ok)
	}
	if _, ok := SourceBreakWait("qobuz", "HTTP 404"); ok {
		t.Error("Tidal's break was applied to Qobuz")
	}
}

// During a break the server isn't asked again for every queued track.
func TestCommunityRequestSkipsAServerOnABreak(t *testing.T) {
	SetServiceCooldown("Tidal", 600, "back soon")
	t.Cleanup(func() { ClearServiceCooldown("Tidal") })
	_, err := doCommunityRequest(http.DefaultClient, "Tidal", func() (*http.Request, error) {
		t.Fatal("a request was built during the break")
		return nil, nil
	})
	if !IsCommunityCooldownError(err) || err.Error() != "back soon" {
		t.Fatalf("err = %v, want the recorded break", err)
	}
}
