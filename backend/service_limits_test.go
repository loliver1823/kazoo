package backend

import (
	"net/http"
	"testing"
	"time"
)

func resetLimits(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	reset := func() {
		limitsMu.Lock()
		limits, limitsPass, limitsLoaded = serviceLimitState{}, 0, false
		limitsMu.Unlock()
		arcodLimitUntil.Store(0)
	}
	reset()
	t.Cleanup(reset)
}

func TestArcodAllowanceIsCountedAndSurvivesARestart(t *testing.T) {
	useFakeZarz(t, newFakeZarz(t))
	resetLimits(t)
	LoadServiceLimits()
	now := time.Now()
	noteArcodUse(now.Add(-25 * time.Hour))
	noteArcodUse(now.Add(-2 * time.Hour))
	first := now.Add(-40 * time.Minute)
	noteArcodUse(first)
	noteArcodUse(now)
	noteArcodUse(now)

	got := GetServiceLimits(now)
	if got.HourUsed != 3 || got.DayUsed != 4 || got.HourLimit != 120 || got.DayLimit != 0 || got.FreesAt != first.Unix()+3600 {
		t.Fatalf("%+v", got)
	}

	// The refusal names the limit and the wait; it is no song.
	pause := noteArcodLimit(http.Header{"Retry-After": {"900"}}, []byte(`{"error":"Hourly stream limit reached (100/hour)."}`), now)
	if got = GetServiceLimits(now); pause != 15*time.Minute || got.HourLimit != 100 || got.HourUsed != 2 || got.BlockedTo-now.Unix() < 899 {
		t.Fatalf("pause %v, %+v", pause, got)
	}
	arcodLimitUntil.Store(0)
	LoadServiceLimits()
	if after := GetServiceLimits(now); after.HourUsed != 2 || after.HourLimit != 100 || after.BlockedTo != got.BlockedTo {
		t.Fatalf("after a restart: %+v", after)
	}

	// A daily limit, should there ever be one, may last longer than an hour.
	pause = noteArcodLimit(http.Header{"Retry-After": {"36000"}}, []byte(`{"error":"Daily stream limit reached (500/day)."}`), now)
	if got = GetServiceLimits(now); pause != 10*time.Hour || got.DayLimit != 500 || got.HourLimit != 100 {
		t.Fatalf("daily: pause %v, %+v", pause, got)
	}
}

func TestZarzTimesAreShownAndSurviveARestart(t *testing.T) {
	resetVerificationState(t)
	f := newFakeZarz(t)
	f.bootstrapStatus = http.StatusTooManyRequests
	useFakeZarz(t, f)
	resetLimits(t)
	LoadServiceLimits()
	if _, err := zarzSession.ensure(); err == nil {
		t.Fatal("no refusal")
	}
	want := GetServiceLimits(time.Now()).RefusedUntil
	if left := time.Until(time.Unix(want, 0)); left < 29*time.Minute || left > 31*time.Minute {
		t.Fatalf("refused for %v", left)
	}
	zarzSession.mu.Lock()
	zarzSession.refusedUntil = time.Time{}
	zarzSession.mu.Unlock()
	LoadServiceLimits()
	if _, err := zarzSession.ensure(); err == nil || len(f.bootstrapQueries) != 1 {
		t.Fatalf("asked again after a restart: %v, %d", err, len(f.bootstrapQueries))
	}

	zarzSession.mu.Lock()
	zarzSession.refusedUntil, zarzSession.verifyFailedAt = time.Time{}, time.Time{}
	zarzSession.mu.Unlock()
	f.mu.Lock()
	f.bootstrapStatus, f.bootstrapSession = 0, true
	f.mu.Unlock()
	if _, err := zarzSession.ensure(); err != nil {
		t.Fatal(err)
	}
	if got := GetServiceLimits(time.Now()); got.PassUntil <= time.Now().Unix() || got.RefusedUntil != 0 {
		t.Fatalf("with a pass: %+v", got)
	}
	zarzSession.invalidate(nil)
	if got := GetServiceLimits(time.Now()); got.PassUntil != 0 {
		t.Fatalf("without the pass: %+v", got)
	}
}
