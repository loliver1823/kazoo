package backend

// Getting a verification grant back into Kazoo when the challenge page
// cannot call the localhost callback.
//
// The zarz server keeps only mornye:// callbacks (Mornye's own scheme) and
// renders any other cb as empty, so its page never returns to Kazoo; in the
// 2026-11-03 test run it finished at "Copy this link and paste it into
// Mornye". Two ways back, both for the verification that is waiting:
//   - pollChallengePage reads the grant off the challenge page once the user
//     has passed the check (the page's self-heal path embeds it), so nothing
//     needs to be copied;
//   - SubmitVerificationGrant takes what the user pastes (the bare grant,
//     "grant=…", or the whole link), the fallback Mornye itself relies on.

import (
	"context"
	"crypto/hmac"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// When a waiting verification looks at its challenge page: soon at first, then
// less and less often. Every look loads the page from the address the person's
// browser uses, and the server limits that: looking every 4 seconds brought
// "too many attempts" within a minute (2026-12-31), before a slower person had
// finished.
var (
	challengePagePollInterval = 5 * time.Second
	challengePagePollMax      = 30 * time.Second
)

var redeliverGrantPattern = regexp.MustCompile(`var redeliverGrant = "([^"\\]*)"`)

// pollChallengePage watches the challenge page for the grant until it
// appears or stop is called (the verification ended).
func (s *signedSession) pollChallengePage(pageURL string, pending *pendingVerification) (stop func()) {
	ctx, cancel := context.WithCancel(ActiveDownloadContext())
	done := make(chan struct{})
	go func() {
		defer close(done)
		wait := challengePagePollInterval
		for looks := 1; ; looks++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			wait = min(wait*3/2, challengePagePollMax)
			grant, refused := s.grantFromChallengePage(ctx, pageURL)
			if refused != nil {
				Notef("the %s check page was refused at look %d, to be left alone for %v", s.cfg.name, looks, refused.wait)
				pending.refuse(refused)
				return
			}
			if grant != "" {
				Dbgf("%s verification: check passed, grant collected from the page\n", s.cfg.name)
				select {
				case pending.grants <- grant:
				default:
				}
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// grantFromChallengePage returns the grant a solved challenge's page
// embeds, or "" while the check is still open (or the page is unreachable).
// refused is set when the server wants no more checks for a while.
func (s *signedSession) grantFromChallengePage(ctx context.Context, pageURL string) (grant string, refused *checkRefusedError) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return "", nil
	}
	req.Header.Set("Accept", "text/html")
	req.Header.Set("User-Agent", communityUserAgent())
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return "", nil
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return "", newCheckRefused(resp.Header)
	}
	if resp.StatusCode != http.StatusOK {
		return "", nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	m := redeliverGrantPattern.FindSubmatch(body)
	if m == nil || !grantTokenPattern.Match(m[1]) {
		return "", nil
	}
	return string(m[1]), nil
}

// A pasted grant is exchanged even after the verification that asked for it
// gave up waiting, as long as it is this recent; the server decides whether
// the grant itself is still good.
const pastedGrantWindow = 15 * time.Minute

// How long a paste waits for the waiting verification to report back.
const pastedGrantResultTimeout = 45 * time.Second

type pendingVerification struct {
	session *signedSession
	state   string
	url     string
	grants  chan string
	refused chan *checkRefusedError

	done    chan struct{}
	outcome error
}

var (
	verifyMu      sync.Mutex
	verifyPending *pendingVerification
	// The session whose challenge opened last, for a paste that arrives
	// after its wait ended.
	verifyLast   *signedSession
	verifyLastAt time.Time
)

func beginPendingVerification(s *signedSession, state, challengeURL string) *pendingVerification {
	p := &pendingVerification{session: s, state: state, url: challengeURL, grants: make(chan string, 1), refused: make(chan *checkRefusedError, 1), done: make(chan struct{})}
	verifyMu.Lock()
	verifyPending = p
	verifyLast, verifyLastAt = s, time.Now()
	verifyMu.Unlock()
	return p
}

// refuse ends the wait because the server wants no more checks for a while.
func (p *pendingVerification) refuse(err *checkRefusedError) {
	select {
	case p.refused <- err:
	default:
	}
}

// finish records how the verification ended and releases a waiting paste.
func (p *pendingVerification) finish(outcome error) {
	verifyMu.Lock()
	if verifyPending == p {
		verifyPending = nil
	}
	verifyMu.Unlock()
	p.outcome = outcome
	close(p.done)
}

// PendingVerificationURL is the check a verification is waiting on, or "".
// A frontend that connects after the check opened (serve mode starts the
// queue before any browser tab is attached) asks for it on load, since it
// missed the community:verify event.
func PendingVerificationURL() string {
	verifyMu.Lock()
	defer verifyMu.Unlock()
	if verifyPending == nil {
		return ""
	}
	return verifyPending.url
}

var grantTokenPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{8,512}$`)

// parseVerificationGrant reads a grant out of whatever the user pasted: the
// bare token, "grant=…" (with or without other parameters), or a full
// callback link with the grant in its query or fragment. state is the
// link's own state, when it carries one.
func parseVerificationGrant(input string) (grant, state string, ok bool) {
	text := strings.TrimSpace(input)
	if text == "" {
		return "", "", false
	}
	if !strings.Contains(text, "grant=") {
		if grantTokenPattern.MatchString(text) {
			return text, "", true
		}
		return "", "", false
	}
	var candidates []string
	if u, err := url.Parse(text); err == nil {
		candidates = append(candidates, u.RawQuery, u.EscapedFragment())
	}
	candidates = append(candidates, strings.TrimLeft(text, "?#"))
	for _, c := range candidates {
		values, err := url.ParseQuery(c)
		if err != nil {
			continue
		}
		if g := strings.TrimSpace(values.Get("grant")); grant == "" && grantTokenPattern.MatchString(g) {
			grant = g
		}
		if s := strings.TrimSpace(values.Get("state")); state == "" && s != "" {
			state = s
		}
	}
	return grant, state, grant != ""
}

// SubmitVerificationGrant completes a verification from a pasted grant. It
// returns once the grant has been exchanged for a session (nil) or refused.
func SubmitVerificationGrant(input string) error {
	grant, state, ok := parseVerificationGrant(input)
	if !ok {
		return fmt.Errorf("that isn't a verification link: use Copy link on the verification page and paste it here")
	}

	verifyMu.Lock()
	pending := verifyPending
	last, lastAt := verifyLast, verifyLastAt
	verifyMu.Unlock()

	if pending != nil {
		if state != "" && !hmac.Equal([]byte(state), []byte(pending.state)) {
			return fmt.Errorf("that link is from an earlier verification: use the newest verification tab")
		}
		select {
		case pending.grants <- grant:
		default: // a grant is already on its way
		}
		select {
		case <-pending.done:
			return pending.outcome
		case <-time.After(pastedGrantResultTimeout):
			return fmt.Errorf("verification is still finishing; downloads continue once it does")
		}
	}

	if last == nil || time.Since(lastAt) > pastedGrantWindow {
		return fmt.Errorf("no verification is waiting: Kazoo opens one when a download needs it")
	}
	return last.redeemGrant(grant)
}

// redeemGrant exchanges a grant whose verification already stopped waiting.
func (s *signedSession) redeemGrant(grant string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if err != nil {
		return err
	}
	exchanged, err := s.exchange(record, grant)
	if err != nil {
		return err
	}
	record.apply(*exchanged)
	s.lastRefresh = time.Time{}
	if err := s.saveLocked(record); err != nil {
		return err
	}
	s.verifySucceededLocked()
	Dbgf("%s verification complete (pasted grant)\n", s.cfg.name)
	notifyVerified()
	return nil
}

var (
	verificationFailedMu      sync.RWMutex
	verificationFailedHandler func(string)
)

// SetCommunityVerificationFailedHandler wires how the app hears that a
// verification was not completed (the frontend closes its paste prompt).
func SetCommunityVerificationFailedHandler(failed func(string)) {
	verificationFailedMu.Lock()
	verificationFailedHandler = failed
	verificationFailedMu.Unlock()
}

func notifyVerificationFailed(name string, err error, cooldown time.Duration) {
	verificationFailedMu.RLock()
	failed := verificationFailedHandler
	verificationFailedMu.RUnlock()
	if failed != nil {
		failed(fmt.Sprintf("%s verification was not completed (%v). Other sources are used meanwhile; Kazoo asks again in %d minutes.",
			name, err, int(cooldown.Minutes())))
	}
}

// notifyVerified brings the app back and tells the frontend that downloads
// are unlocked.
func notifyVerified() {
	ResumeAfterCheck()
	communityBrowserMu.RLock()
	foreground := communityWindowForeground
	communityBrowserMu.RUnlock()
	if foreground != nil {
		foreground()
	}
}
