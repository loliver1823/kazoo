package backend

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBrowser stands in for the user: it checks the challenge page Kazoo
// opened, then follows the page's redirect back to the callback with a grant.
type fakeBrowser struct {
	mu     sync.Mutex
	opened []string
	// ignore leaves challenges unanswered.
	ignore bool
}

func (b *fakeBrowser) open(target string) {
	b.mu.Lock()
	b.opened = append(b.opened, target)
	n := len(b.opened)
	ignore := b.ignore
	b.mu.Unlock()
	if ignore {
		return
	}
	go func() {
		page, err := url.Parse(target)
		if err != nil {
			return
		}
		callback, err := url.Parse(page.Query().Get("cb"))
		if err != nil {
			return
		}
		query := callback.Query()
		query.Set("grant", fmt.Sprintf("grant-%d", n))
		callback.RawQuery = query.Encode()
		if resp, err := http.Get(callback.String()); err == nil {
			resp.Body.Close()
		}
	}()
}

func (b *fakeBrowser) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.opened)
}

// The spotbye session now runs on the shared signed-session code. Its wire
// behaviour must be what the spotbye server has accepted since v7.2.0: the
// server's own challenge URL with only cb added, a plain state callback,
// X-Sig- headers, and the four-field record in community_session.json.
func TestSpotbyeSessionKeepsItsProtocol(t *testing.T) {
	var mu sync.Mutex
	var bootstrap url.Values
	var exchange map[string]string
	mux := http.NewServeMux()
	mux.HandleFunc("/bootstrap", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		bootstrap = r.URL.Query()
		mu.Unlock()
		_, _ = io.WriteString(w, `{"challenge_id":"c1","challenge_url":"https://verify.example.test/challenge?ticket=abc"}`)
	})
	mux.HandleFunc("/session/exchange", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		_ = json.NewDecoder(r.Body).Decode(&exchange)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"session_id":"sid","session_secret":"sec","expires_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)+`"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	cfg := communitySession.cfg
	cfg.dir = func() (string, error) { return dir, nil }
	cfg.baseURL = func() string { return srv.URL }
	cfg.onCleared = nil
	session := &signedSession{cfg: cfg}

	oldVersion := AppVersion
	AppVersion = "1.3.0"
	communityBrowserMu.RLock()
	oldOpen, oldForeground := communityBrowserOpen, communityWindowForeground
	communityBrowserMu.RUnlock()
	t.Cleanup(func() {
		AppVersion = oldVersion
		SetCommunityVerificationHandlers(oldOpen, oldForeground)
	})
	stubVerificationBrowsers(t)
	browser := &fakeBrowser{}
	SetCommunityVerificationHandlers(browser.open, nil)

	record, err := session.ensure()
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if bootstrap.Get("app_version") != "1.3.0" || bootstrap.Get("platform") != "desktop" {
		t.Fatalf("bootstrap query = %v", bootstrap)
	}
	page, _ := url.Parse(browser.opened[0])
	if page.Host != "verify.example.test" || page.Query().Get("ticket") != "abc" || page.Query().Has("id") {
		t.Fatalf("challenge page = %s", browser.opened[0])
	}
	callback, _ := url.Parse(page.Query().Get("cb"))
	if callback.Hostname() != "127.0.0.1" || callback.Path != "/session-grant" ||
		callback.Query().Has("cb_version") || len(callback.Query().Get("state")) != 32 {
		t.Fatalf("callback = %s", callback)
	}
	if exchange["grant"] != "grant-1" || exchange["app_version"] != "1.3.0" || exchange["install_id"] != record.InstallID {
		t.Fatalf("exchange body = %v", exchange)
	}

	data, err := os.ReadFile(filepath.Join(dir, "community_session.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	_ = json.Unmarshal(data, &stored)
	keys := make([]string, 0, len(stored))
	for k := range stored {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "expires_at,install_id,session_id,session_secret" {
		t.Fatalf("community_session.json keys = %v", keys)
	}

	req, _ := http.NewRequest(http.MethodPost, "https://tdl.example.test/api/dl", strings.NewReader(`{}`))
	if err := session.sign(req, record); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Session", "Timestamp", "Nonce", "Body-SHA256", "Signature", "App-Version", "Platform"} {
		if req.Header.Get("X-Sig-"+name) == "" {
			t.Errorf("missing X-Sig-%s", name)
		}
		if req.Header.Get("X-Zarz-"+name) != "" {
			t.Errorf("spotbye request carries X-Zarz-%s", name)
		}
	}
	body, _ := io.ReadAll(req.Body)
	if string(body) != `{}` {
		t.Fatalf("signing consumed the body: %q", body)
	}
}

func TestSessionGrantCallback(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	grants, stop := serveSessionGrantCallback(listener, "good-state")
	defer stop()
	base := "http://" + listener.Addr().String() + "/session-grant"

	resp, err := http.Get(base + "?state=bad&grant=g0")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong state answered %d", resp.StatusCode)
	}

	// A grant the page put in the URL fragment never reaches the server; the
	// callback answers with a page that moves it into the query.
	resp, err = http.Get(base + "?state=good-state&cb_version=v2grant")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(page), "location.hash") {
		t.Fatalf("missing grant answered %d: %s", resp.StatusCode, page)
	}

	// A form POST works as well as the redirect.
	resp, err = http.PostForm(base+"?state=good-state", url.Values{"grant": {"g1"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid callback answered %d", resp.StatusCode)
	}
	select {
	case grant := <-grants:
		if grant != "g1" {
			t.Fatalf("grant = %q", grant)
		}
	case <-time.After(time.Second):
		t.Fatal("grant was not delivered")
	}
}

func TestChallengeURLOnlyOpensWebPages(t *testing.T) {
	session := &signedSession{cfg: signedSessionConfig{baseURL: func() string { return "https://api.example.test/v2" }, challengePath: "/challenge"}}
	for _, raw := range []string{"javascript:alert(1)", "file:///C:/x", "http://evil.example.test/c"} {
		if _, err := session.challengeURL(&signedSessionBootstrap{ChallengeURL: raw}, "http://127.0.0.1:1/session-grant"); err == nil {
			t.Errorf("%s was accepted as a challenge page", raw)
		}
	}
	got, err := session.challengeURL(&signedSessionBootstrap{ChallengeID: "chl_1"}, "http://127.0.0.1:1/session-grant?state=s")
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != "https://api.example.test/v2/challenge?cb=http%3A%2F%2F127.0.0.1%3A1%2Fsession-grant%3Fstate%3Ds&id=chl_1" {
		t.Fatalf("challenge URL = %s", got)
	}
	if _, err := session.challengeURL(&signedSessionBootstrap{}, "http://127.0.0.1:1/"); err == nil {
		t.Error("a bootstrap with neither session nor challenge was accepted")
	}
}

func TestSessionUsability(t *testing.T) {
	s := &signedSession{}
	now := time.Now()
	cases := []struct {
		expires string
		want    bool
	}{
		{now.Add(time.Hour).Format(time.RFC3339), true},
		{now.Add(2 * time.Minute).Format(time.RFC3339), false}, // inside the skew
		{now.Add(-time.Minute).Format(time.RFC3339), false},
		{"not a time", true}, // the gateway decides (SESSION_INVALID)
	}
	for _, c := range cases {
		r := &signedSessionRecord{SessionID: "s", SessionSecret: "k", ExpiresAt: c.expires}
		if got := s.usable(r, now); got != c.want {
			t.Errorf("usable(expires %q) = %v, want %v", c.expires, got, c.want)
		}
	}
	if s.usable(&signedSessionRecord{SessionID: "s"}, now) {
		t.Error("a session without a secret is usable")
	}
}

func TestSessionRefreshesBeforeExpiry(t *testing.T) {
	s := &signedSession{cfg: signedSessionConfig{refreshPath: "/session/refresh"}}
	now := time.Now()
	record := &signedSessionRecord{SessionID: "s", SessionSecret: "k"}
	for _, test := range []struct {
		name    string
		expires time.Duration
		want    bool
	}{
		{"renew early", 3 * time.Hour, true},
		{"not yet due", 5 * time.Hour, false},
		{"inside refresh window", 4 * time.Hour, true},
		{"expired", -time.Minute, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			record.ExpiresAt = now.Add(test.expires).Format(time.RFC3339)
			s.lastRefresh = time.Time{}
			if got := s.refreshDueLocked(record, now); got != test.want {
				t.Errorf("refreshDueLocked() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestSessionPreparesReplacementNearExpiry(t *testing.T) {
	s := &signedSession{}
	now := time.Now()
	record := &signedSessionRecord{SessionID: "s", SessionSecret: "k"}
	for _, test := range []struct {
		name    string
		expires time.Duration
		want    bool
	}{
		{"prepare replacement", 20 * time.Minute, true},
		{"keep current session", time.Hour, false},
		{"already expired", -time.Minute, false},
		{"unknown expiry is gateway controlled", 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			record.ExpiresAt = now.Add(test.expires).Format(time.RFC3339)
			if test.name == "unknown expiry is gateway controlled" {
				record.ExpiresAt = "unknown"
			}
			if got := s.preverifyDueLocked(record, now); got != test.want {
				t.Errorf("preverifyDueLocked() = %v, want %v", got, test.want)
			}
		})
	}
	s.lastPreverify = now.Add(-time.Minute)
	record.ExpiresAt = now.Add(20 * time.Minute).Format(time.RFC3339)
	if s.preverifyDueLocked(record, now) {
		t.Error("a second replacement check would open for the next track")
	}
	s.lastPreverify = now.Add(-signedSessionPreverifyWindow)
	if !s.preverifyDueLocked(record, now) {
		t.Error("a later session gets no replacement check")
	}
}
