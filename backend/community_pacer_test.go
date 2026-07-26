package backend

import (
	"testing"
	"time"
)

func TestPacerStaysOutOfTheWayUntilRefused(t *testing.T) {
	resetCommunityPace()
	// Nothing learned yet: a fresh session must run at full speed.
	if d := communityPaceDelay("qobuz"); d != 0 {
		t.Fatalf("delay before any refusal = %v, want 0", d)
	}
	noteCommunityAccepted("qobuz")
	if d := communityPaceDelay("qobuz"); d != 0 {
		t.Fatalf("delay after a plain success = %v, want 0", d)
	}
}

func TestPacerLearnsTheMeterPeriod(t *testing.T) {
	resetCommunityPace()
	noteCommunityAccepted("qobuz")
	// We were away ~0s and are told to wait 20s, so the period is ~20s.
	noteCommunityRefused("qobuz", 20*time.Second)

	d := communityPaceDelay("qobuz")
	if d < 19*time.Second || d > 21*time.Second {
		t.Fatalf("delay = %v, want ~20s", d)
	}
}

func TestPacerCountsTimeAlreadySpentWorking(t *testing.T) {
	resetCommunityPace()
	noteCommunityAccepted("qobuz")
	noteCommunityRefused("qobuz", 20*time.Second)

	// A later accepted request restarts the meter; the wait is measured from
	// then, not from when we learned the period.
	noteCommunityAccepted("qobuz")
	first := communityPaceDelay("qobuz")
	time.Sleep(60 * time.Millisecond)
	second := communityPaceDelay("qobuz")
	if second >= first {
		t.Fatalf("delay did not shrink while time passed: %v then %v", first, second)
	}
}

func TestPacerIgnoresBreakLengthWaits(t *testing.T) {
	resetCommunityPace()
	noteCommunityAccepted("qobuz")
	// A 48-minute wait is a scheduled break, not a meter. Adopting it would
	// stall every download for the rest of the hour; the 503 path owns this.
	noteCommunityRefused("qobuz", 48*time.Minute)
	if d := communityPaceDelay("qobuz"); d != 0 {
		t.Fatalf("delay = %v, want 0 — a break must not become the meter", d)
	}
}

func TestPacerIsPerService(t *testing.T) {
	resetCommunityPace()
	noteCommunityAccepted("qobuz")
	noteCommunityRefused("qobuz", 20*time.Second)
	// Tidal has its own budget and must not inherit Qobuz's.
	if d := communityPaceDelay("tidal"); d != 0 {
		t.Fatalf("tidal delay = %v, want 0", d)
	}
}

func TestPacerResetsWithTheSession(t *testing.T) {
	resetCommunityPace()
	noteCommunityAccepted("qobuz")
	noteCommunityRefused("qobuz", 20*time.Second)
	if communityPaceDelay("qobuz") == 0 {
		t.Fatal("expected a learned delay before reset")
	}
	resetCommunityPace()
	if d := communityPaceDelay("qobuz"); d != 0 {
		t.Fatalf("delay after reset = %v, want 0", d)
	}
}
