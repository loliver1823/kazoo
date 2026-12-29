package backend

// Opt-in live integration check. Run with KAZOO_LIVE_BROWSER_TEST=1 and
// KAZOO_LIVE_ZARZ_TEST=1. It uses a temporary .spindle home, never the real
// one, and downloads no music or records no session secrets in test output.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

func TestLiveZarzHeadlessVerification(t *testing.T) {
	if os.Getenv("KAZOO_LIVE_BROWSER_TEST") != "1" || os.Getenv("KAZOO_LIVE_ZARZ_TEST") != "1" {
		t.Skip("opt in with KAZOO_LIVE_BROWSER_TEST=1 and KAZOO_LIVE_ZARZ_TEST=1")
	}
	home := t.TempDir()
	if os.Getenv("KAZOO_LIVE_REAL_WINDOWS_HOME") == "1" {
		t.Setenv("USERPROFILE", `C:\Users\lachl`)
	} else {
		t.Setenv("USERPROFILE", home)
	}
	t.Setenv("HOME", home)
	if source := os.Getenv("KAZOO_ZARZ_SESSION_COPY"); source != "" {
		dir := filepath.Join(home, ".spindle")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		var stored signedSessionRecord
		if err := json.Unmarshal(body, &stored); err != nil {
			t.Fatal(err)
		}
		stored.clearCredentials()
		body, err = json.Marshal(stored)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "zarz_session.json"), body, 0600); err != nil {
			t.Fatal(err)
		}
	}

	oldSession, oldBase := zarzSession, zarzBaseURL
	communityBrowserMu.RLock()
	oldOpen, oldForeground := communityBrowserOpen, communityWindowForeground
	communityBrowserMu.RUnlock()
	t.Cleanup(func() {
		zarzSession, zarzBaseURL = oldSession, oldBase
		SetCommunityVerificationHandlers(oldOpen, oldForeground)
	})
	zarzSession = newZarzSession()
	sessionDir := filepath.Join(home, ".spindle")
	if err := os.MkdirAll(sessionDir, 0700); err != nil {
		t.Fatal(err)
	}
	zarzSession.cfg.dir = func() (string, error) { return sessionDir, nil }
	zarzBaseURL = zarzDefaultBaseURL
	SetCommunityVerificationHandlers(func(target string) {
		// Do not make the test dependent on a desktop session. The production
		// app uses its real visible-browser handler here.
		if os.Getenv("KAZOO_LIVE_VISIBLE_FALLBACK") == "1" {
			_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", target).Start()
		}
	}, nil)

	oldNewPage := verificationBrowserNewPage
	t.Cleanup(func() { verificationBrowserNewPage = oldNewPage })
	var diagnosticPage *rod.Page
	verificationBrowserNewPage = func(ctx context.Context, target, profile string) (headlessVerificationPage, error) {
		page, err := oldNewPage(ctx, target, filepath.Join(profile, "profile"))
		if managed, ok := page.(*managedVerificationPage); ok {
			diagnosticPage = managed.page
		}
		return page, err
	}
	diagnosticsDone := make(chan struct{})
	t.Cleanup(func() { close(diagnosticsDone) })
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-diagnosticsDone:
				return
			case <-ticker.C:
			}
			if diagnosticPage == nil {
				continue
			}
			result, err := proto.RuntimeEvaluate{Expression: `({url:location.href,html:document.documentElement.outerHTML})`, ReturnByValue: true}.Call(diagnosticPage)
			if err != nil {
				t.Logf("diagnostic: %v", err)
				continue
			}
			t.Logf("diagnostic: %.3000s", result.Result.Value.String())
		}
	}()
	start := time.Now()
	record, err := zarzSession.ensure()
	if err != nil {
		t.Fatal(err)
	}
	if !zarzSession.usable(record, time.Now()) {
		t.Fatal("returned session is not usable")
	}
	t.Logf("live Zarz session usable after %.1fs", time.Since(start).Seconds())
}
