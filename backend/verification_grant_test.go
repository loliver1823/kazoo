package backend

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func resetVerificationState(t *testing.T) {
	t.Helper()
	reset := func() {
		verifyMu.Lock()
		verifyPending, verifyLast, verifyLastAt = nil, nil, time.Time{}
		verifyMu.Unlock()
		SetCommunityVerificationFailedHandler(nil)
	}
	reset()
	t.Cleanup(reset)
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestParseVerificationGrant(t *testing.T) {
	cases := []struct {
		name, in, grant, state string
	}{
		{"bare grant", "gr_1XJzVYJJ4KBTKUCnAZg5", "gr_1XJzVYJJ4KBTKUCnAZg5", ""},
		{"as the zarz page shows it", "  grant=gr_abcdefgh123\n", "gr_abcdefgh123", ""},
		{"Kazoo callback link", "http://127.0.0.1:64491/session-grant?cb_version=v2grant&state=abc123&grant=gr_abcdefgh123", "gr_abcdefgh123", "abc123"},
		{"grant in the fragment", "mornye://session-grant?cb_version=v2grant&state=s1#grant=gr_abcdefgh123", "gr_abcdefgh123", "s1"},
		{"query string only", "?state=s2&grant=gr_abcdefgh123", "gr_abcdefgh123", "s2"},
		{"empty", "   ", "", ""},
		{"prose", "I clicked the button", "", ""},
		{"markup", "grant=<script>alert(1)</script>", "", ""},
		{"too short", "gr_1", "", ""},
	}
	for _, c := range cases {
		grant, state, ok := parseVerificationGrant(c.in)
		if grant != c.grant || state != c.state || ok != (c.grant != "") {
			t.Errorf("%s: got (%q, %q, %v), want (%q, %q, %v)", c.name, grant, state, ok, c.grant, c.state, c.grant != "")
		}
	}
}

// Found in the 2026-11-03 test run: the zarz page finished at "Copy this link
// and paste it into Mornye" and never called Kazoo's localhost callback, so
// the verification waited out its five minutes. Pasting the link into Kazoo
// must finish it.
func TestPastedGrantFinishesAWaitingVerification(t *testing.T) {
	resetVerificationState(t)
	f := newFakeZarz(t)
	browser, _ := useFakeZarz(t, f)
	browser.ignore = true // the page never returns to Kazoo
	verified := make(chan struct{}, 1)
	SetCommunityVerificationHandlers(browser.open, func() { verified <- struct{}{} })

	done := make(chan error, 1)
	go func() {
		_, err := zarzSession.ensure()
		done <- err
	}()
	waitUntil(t, "the challenge to open", func() bool { return browser.count() == 1 })

	browser.mu.Lock()
	opened := browser.opened[0]
	browser.mu.Unlock()
	// A frontend that connects now (it missed community:verify) can find it.
	if got := PendingVerificationURL(); got != opened {
		t.Fatalf("PendingVerificationURL() = %q, want the opened check %q", got, opened)
	}
	page, _ := url.Parse(opened)
	callback := page.Query().Get("cb")

	// A link from another (older) verification is refused, and the
	// verification keeps waiting.
	stale, _ := url.Parse(callback)
	q := stale.Query()
	q.Set("state", "someone-elses-state")
	q.Set("grant", "grant-stale-link")
	stale.RawQuery = q.Encode()
	if err := SubmitVerificationGrant(stale.String()); err == nil || !strings.Contains(err.Error(), "earlier verification") {
		t.Fatalf("stale link: err = %v", err)
	}

	// The page's own link (the callback with the grant added) finishes it.
	if err := SubmitVerificationGrant(callback + "&grant=grant-pasted"); err != nil {
		t.Fatalf("pasted link refused: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("verification failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the verification did not finish after the paste")
	}
	select {
	case <-verified:
	default:
		t.Fatal("the app was not told the verification finished")
	}
	if got := PendingVerificationURL(); got != "" {
		t.Fatalf("PendingVerificationURL() = %q after the verification finished", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.exchangeBodies) != 1 || f.exchangeBodies[0]["grant"] != "grant-pasted" {
		t.Fatalf("exchanges = %v, want the pasted grant once", f.exchangeBodies)
	}
	if !zarzSession.hasUsableSession() {
		t.Fatal("no usable session after the paste")
	}
}

func pollFast(t *testing.T) {
	t.Helper()
	first, longest := challengePagePollInterval, challengePagePollMax
	challengePagePollInterval, challengePagePollMax = 20*time.Millisecond, 40*time.Millisecond
	t.Cleanup(func() { challengePagePollInterval, challengePagePollMax = first, longest })
}

// Someone who needs a minute for the check must not find it refused because
// Kazoo kept loading the page meanwhile.
func TestTheCheckPageIsLookedAtSparingly(t *testing.T) {
	looks, at := 0, time.Duration(0)
	for wait := challengePagePollInterval; at+wait <= signedSessionVerifyTimeout; wait = min(wait*3/2, challengePagePollMax) {
		at += wait
		looks++
		if at <= time.Minute && looks > 5 {
			t.Fatalf("%d looks in the first minute", looks)
		}
	}
	if looks > 15 {
		t.Fatalf("%d looks during one check", looks)
	}
}

// The zarz page cannot call Kazoo back (the server keeps only mornye://
// callbacks), but once the user passes the check the page embeds the grant.
// The waiting verification must collect it from there, with no paste.
func TestVerificationCollectsTheGrantFromTheSolvedPage(t *testing.T) {
	resetVerificationState(t)
	pollFast(t)

	f := newFakeZarz(t)
	var mu sync.Mutex
	solved, pageViews := false, 0
	f.srv.Config.Handler.(*http.ServeMux).HandleFunc("/v2/challenge", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		pageViews++
		if r.URL.Query().Get("id") != "chl_test" {
			http.NotFound(w, r)
			return
		}
		grant, used := "", ""
		if solved {
			grant, used = "grant-from-page", "1"
		}
		fmt.Fprintf(w, "<script>\nvar challengeId = %q;\nvar callbackUrl = \"\";\nvar challengeUsed = %q === \"1\";\nvar redeliverGrant = %q;\n</script>", "chl_test", used, grant)
	})
	browser, _ := useFakeZarz(t, f)
	browser.ignore = true // the page never calls the localhost callback

	done := make(chan error, 1)
	go func() {
		_, err := zarzSession.ensure()
		done <- err
	}()
	waitUntil(t, "the page to be watched", func() bool { mu.Lock(); defer mu.Unlock(); return pageViews >= 2 })
	select {
	case err := <-done:
		t.Fatalf("verification ended before the check was passed: %v", err)
	default:
	}

	mu.Lock()
	solved = true // the user passes the check in the browser
	mu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("verification failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the grant on the solved page was not collected")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.exchangeBodies) != 1 || f.exchangeBodies[0]["grant"] != "grant-from-page" {
		t.Fatalf("exchanges = %v, want the page's grant once", f.exchangeBodies)
	}

	// Polling stops with the verification.
	mu.Lock()
	views := pageViews
	mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if pageViews != views {
		t.Fatalf("the page was polled %d more times after the verification ended", pageViews-views)
	}
}

// A grant pasted after the verification stopped waiting is still exchanged.
func TestPastedGrantAfterTheWaitEnded(t *testing.T) {
	resetVerificationState(t)
	f := newFakeZarz(t)
	useFakeZarz(t, f)

	if err := SubmitVerificationGrant("grant=grant-no-verification"); err == nil || !strings.Contains(err.Error(), "no verification is waiting") {
		t.Fatalf("with nothing opened: err = %v", err)
	}

	verifyMu.Lock()
	verifyLast, verifyLastAt = zarzSession, time.Now().Add(-pastedGrantWindow-time.Minute)
	verifyMu.Unlock()
	if err := SubmitVerificationGrant("grant=grant-too-old"); err == nil {
		t.Fatal("a paste long after the verification was accepted")
	}

	verifyMu.Lock()
	verifyLastAt = time.Now()
	verifyMu.Unlock()
	zarzSession.mu.Lock()
	zarzSession.verifyFailedAt, zarzSession.verifyFailures = time.Now(), 2
	zarzSession.mu.Unlock()
	if err := SubmitVerificationGrant("grant=grant-late-paste"); err != nil {
		t.Fatalf("late paste: %v", err)
	}
	if !zarzSession.hasUsableSession() {
		t.Fatal("no usable session after the late paste")
	}
	zarzSession.mu.Lock()
	cooling := !zarzSession.verifyFailedAt.IsZero() || zarzSession.verifyFailures != 0
	zarzSession.mu.Unlock()
	if cooling {
		t.Fatal("a pasted grant must end the cooldown")
	}
	if len(f.exchangeBodies) != 1 || f.exchangeBodies[0]["grant"] != "grant-late-paste" {
		t.Fatalf("exchanges = %v", f.exchangeBodies)
	}
}

// A verification that was not completed must not reopen for every queued
// track (one browser tab each); the queue falls back to other sources until
// the cooldown ends.
func TestUnfinishedVerificationIsNotReopenedPerTrack(t *testing.T) {
	resetVerificationState(t)
	f := newFakeZarz(t)
	f.bootstrapStatus = http.StatusInternalServerError
	useFakeZarz(t, f)
	var notices []string
	SetCommunityVerificationFailedHandler(func(message string) { notices = append(notices, message) })

	if _, err := zarzSession.ensure(); err == nil {
		t.Fatal("expected the first verification to fail")
	}
	_, err := zarzSession.ensure()
	if err == nil || !IsSignedSessionError(err) || !strings.Contains(err.Error(), "asking again") {
		t.Fatalf("second track: err = %v, want the cooldown", err)
	}
	// No check was ever shown, so the message names the outage and other
	// backends may still ask.
	if leftPromptUnanswered(err) || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("second track: err = %v, want the server failure", err)
	}
	if len(f.bootstrapQueries) != 1 {
		t.Fatalf("bootstraps = %d, want 1 during the cooldown", len(f.bootstrapQueries))
	}
	if len(notices) != 1 {
		t.Fatalf("failure notices = %d, want 1", len(notices))
	}

	// A second unfinished verification in a row doubles the cooldown.
	zarzSession.mu.Lock()
	zarzSession.verifyFailedAt = time.Now().Add(-signedSessionVerifyCooldown - time.Second)
	zarzSession.mu.Unlock()
	if _, err := zarzSession.ensure(); err == nil {
		t.Fatal("expected the second verification to fail")
	}
	zarzSession.mu.Lock()
	inRow, cooldown := zarzSession.verifyFailures, zarzSession.verifyCooldownLocked()
	zarzSession.verifyFailedAt = time.Now().Add(-signedSessionVerifyCooldown - time.Second)
	zarzSession.mu.Unlock()
	if inRow != 2 || cooldown != 2*signedSessionVerifyCooldown {
		t.Fatalf("after two unfinished verifications: in a row %d, cooldown %v", inRow, cooldown)
	}
	if _, err := zarzSession.ensure(); err == nil || !strings.Contains(err.Error(), "asking again") {
		t.Fatalf("ten minutes into a doubled cooldown: err = %v", err)
	}
	if len(f.bootstrapQueries) != 2 {
		t.Fatalf("bootstraps = %d, want 2", len(f.bootstrapQueries))
	}

	// After the cooldown it asks again, and success resets the count.
	zarzSession.mu.Lock()
	zarzSession.verifyFailedAt = time.Now().Add(-2*signedSessionVerifyCooldown - time.Second)
	zarzSession.mu.Unlock()
	f.mu.Lock()
	f.bootstrapStatus, f.bootstrapSession = 0, true
	f.mu.Unlock()
	if _, err := zarzSession.ensure(); err != nil {
		t.Fatalf("after the cooldown: %v", err)
	}
	if len(f.bootstrapQueries) != 3 {
		t.Fatalf("bootstraps = %d, want a new verification after the cooldown", len(f.bootstrapQueries))
	}
	zarzSession.mu.Lock()
	inRow = zarzSession.verifyFailures
	zarzSession.mu.Unlock()
	if inRow != 0 {
		t.Fatalf("unfinished in a row = %d after a verified session, want 0", inRow)
	}
}

func TestVerifyCooldownDoublesUpToTheCap(t *testing.T) {
	s := &signedSession{}
	want := []time.Duration{10 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour, time.Hour}
	for failures, w := range want {
		s.verifyFailures = failures
		if got := s.verifyCooldownLocked(); got != w {
			t.Errorf("after %d failures: cooldown %v, want %v", failures, got, w)
		}
	}
	s.verifyFailures = 1000
	if got := s.verifyCooldownLocked(); got != time.Hour {
		t.Errorf("after 1000 failures: cooldown %v, want the cap", got)
	}
}
