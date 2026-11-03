package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// stallServer answers nothing until the client gives up; active counts the
// requests still being held open.
func stallServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var active atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer active.Add(-1)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv, &active
}

func shortenCheckTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	orig := checkOperationTimeout
	checkOperationTimeout = d
	t.Cleanup(func() { checkOperationTimeout = orig })
}

// A timeout cancels the work it wraps and returns only once the work has
// unwound — nothing keeps running behind the caller.
func TestRunWithTimeoutCancelsTheWork(t *testing.T) {
	var stopped atomic.Bool
	start := time.Now()
	_, err := runWithTimeout(30*time.Millisecond, func(ctx context.Context) (int, error) {
		<-ctx.Done()
		stopped.Store(true)
		return 0, ctx.Err()
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if !stopped.Load() {
		t.Fatal("runWithTimeout returned while the wrapped work was still running")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v", d)
	}

	v, err := runWithTimeout(time.Second, func(ctx context.Context) (int, error) {
		if ctx.Err() != nil {
			return 0, errors.New("context cancelled before the deadline")
		}
		return 42, nil
	})
	if err != nil || v != 42 {
		t.Fatalf("fast path = %v, %v", v, err)
	}
}

// Repeated timeouts of the real status checks against a server that never
// answers: every call returns at the deadline, every request is released
// (the server sees each client go away), and goroutines do not pile up.
// Before the fix each call left a goroutine holding a request for the 4 s
// client timeout.
func TestRepeatedStatusCheckTimeoutsLeaveNothingRunning(t *testing.T) {
	hermeticHome(t, "")
	srv, active := stallServer(t)
	shortenCheckTimeout(t, 40*time.Millisecond)
	a := &App{}

	// Warm-up so lazily started runtime/transport goroutines are counted
	// in the baseline.
	a.CheckAPIStatus("custom", srv.URL)
	waitUntil(t, "warm-up request released", func() bool { return active.Load() == 0 })
	runtime.GC()
	baseline := runtime.NumGoroutine()

	const rounds = 20
	for i := 0; i < rounds; i++ {
		start := time.Now()
		if a.CheckAPIStatus("custom", srv.URL) {
			t.Fatal("a server that never answered was reported online")
		}
		report := a.CheckAPIStatusReport("custom", srv.URL)
		if report.Online || len(report.Details) != 1 || !strings.Contains(report.Details[0].Message, "timed out") {
			t.Fatalf("report = %+v, want offline with a timeout", report)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("round %d took %v; the deadline did not cancel the probes", i, d)
		}
	}

	// Promptly: a client timeout would also release them, but only after
	// seconds — that is the leak this guards against.
	waitWithin(t, time.Second, "every stalled request to be released", func() bool { return active.Load() == 0 })
	waitWithin(t, time.Second, "goroutines to return to the baseline", func() bool {
		return runtime.NumGoroutine() <= baseline+3
	})
}

func TestFetchKazooStatusPayloadStopsAtTheDeadline(t *testing.T) {
	srv, active := stallServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := fetchKazooStatusPayload(ctx, srv.URL); err == nil {
		t.Fatal("expected an error from a server that never answered")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v; the request ignored its context", d)
	}
	waitWithin(t, time.Second, "the request to be released", func() bool { return active.Load() == 0 })
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitWithin(t, 5*time.Second, what, cond)
}

func waitWithin(t *testing.T, budget time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
