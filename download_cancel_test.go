package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kazoo/backend"
)

// downloadHarness isolates the home directory, writes a config whose
// download path is a temp music folder, and starts from an empty queue.
// Sources are replaced by test doubles — nothing touches the network
// beyond loopback test servers.
func downloadHarness(t *testing.T, extraSettings map[string]any) (*App, string) {
	t.Helper()
	home := hermeticHome(t, "")
	music := filepath.Join(home, "Music")
	if err := os.MkdirAll(music, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := map[string]any{"downloadPath": music, "downloader": "auto"}
	for k, v := range extraSettings {
		settings[k] = v
	}
	cfg, _ := json.Marshal(settings)
	if err := os.WriteFile(filepath.Join(home, ".spindle", "config.json"), cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := backend.ClearAllDownloads(); err != nil {
		t.Fatal(err)
	}
	a := &App{}
	t.Cleanup(func() {
		// Leave nothing queued or pending a write once the redirected home
		// is restored. A download's history entry is written 2 s later.
		a.libraryWork.Wait()
		backend.CloseHistoryDB()
		_ = backend.ClearAllDownloads()
		_ = backend.FlushDownloadQueue()
	})
	return a, music
}

func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func within(t *testing.T, d time.Duration, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(d):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// startLongProcess starts the test binary as a stand-in for a long FFmpeg
// run, through the same DownloadCommand the sources use, and waits until it
// is running.
func startLongProcess(t *testing.T) func() error {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "started")
	cmd := backend.DownloadCommand(os.Args[0], "-test.run=^TestHelperLongProcessMain$")
	cmd.Env = append(os.Environ(), "KAZOO_HELPER_LONG_PROCESS="+marker)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("helper process did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cmd.Wait
}

func TestHelperLongProcessMain(t *testing.T) {
	marker := os.Getenv("KAZOO_HELPER_LONG_PROCESS")
	if marker == "" {
		return
	}
	_ = os.WriteFile(marker, nil, 0o644)
	time.Sleep(60 * time.Second)
}

// Removing a row while DownloadTrack is in each stage must cancel the work,
// wait for DownloadTrack to finish stopping, leave no file behind, and only
// then remove the row — the download can never complete unowned.
func TestRemoveCancelsDownloadAtEveryStage(t *testing.T) {
	type stage struct {
		name string
		// source is the source double; it closes reached once the stage is
		// under way.
		source func(t *testing.T, reached chan struct{}, release <-chan struct{}) sourceDownloadFunc
		hook   func(reached chan struct{}) func(itemID, stage string)
		// mustWait: the stage cannot be interrupted, so the removal has to
		// wait for it rather than return early.
		mustWait bool
	}

	stallServer := func(t *testing.T, reached chan struct{}) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "50000000")
			w.WriteHeader(http.StatusOK)
			w.Write(make([]byte, 512*1024))
			w.(http.Flusher).Flush()
			close(reached)
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	stages := []stage{
		{
			name: "network",
			source: func(t *testing.T, reached chan struct{}, _ <-chan struct{}) sourceDownloadFunc {
				srv := stallServer(t, reached)
				return func(ctx context.Context, req *DownloadRequest, _, _ string, _ <-chan string) (string, string, string, error) {
					out := filepath.Join(req.OutputDir, "Song.flac")
					err := backend.NewTidalDownloader("").DownloadFile(srv.URL, out, "LOSSLESS")
					return out, "", "", err
				}
			},
		},
		{
			name: "transcode",
			source: func(t *testing.T, reached chan struct{}, _ <-chan struct{}) sourceDownloadFunc {
				return func(ctx context.Context, req *DownloadRequest, _, _ string, _ <-chan string) (string, string, string, error) {
					out := filepath.Join(req.OutputDir, "Song.flac")
					os.MkdirAll(req.OutputDir, 0o755)
					os.WriteFile(out, make([]byte, 4096), 0o644) // partial transcode output
					wait := startLongProcess(t)
					close(reached)
					return out, "", "", wait()
				}
			},
		},
		{
			name:     "tagging",
			mustWait: true,
			source: func(t *testing.T, reached chan struct{}, release <-chan struct{}) sourceDownloadFunc {
				return func(ctx context.Context, req *DownloadRequest, _, _ string, _ <-chan string) (string, string, string, error) {
					out := filepath.Join(req.OutputDir, "Song.flac")
					os.MkdirAll(req.OutputDir, 0o755)
					os.WriteFile(out, make([]byte, 200*1024), 0o644)
					close(reached)
					<-release // in-process tag write: not interruptible
					return out, "", "", nil
				}
			},
		},
		{
			name: "finalization",
			source: func(t *testing.T, reached chan struct{}, _ <-chan struct{}) sourceDownloadFunc {
				return func(ctx context.Context, req *DownloadRequest, _, _ string, _ <-chan string) (string, string, string, error) {
					out := filepath.Join(req.OutputDir, "Song.flac")
					os.MkdirAll(req.OutputDir, 0o755)
					os.WriteFile(out, make([]byte, 200*1024), 0o644)
					return out, "", "", nil
				}
			},
			hook: func(reached chan struct{}) func(string, string) {
				return func(_ string, stage string) {
					if stage != "finalizing" {
						return
					}
					close(reached)
					// Hold here until the removal has cancelled the item:
					// the commit that follows must then be refused.
					deadline := time.Now().Add(5 * time.Second)
					for backend.ActiveDownloadContext().Err() == nil && time.Now().Before(deadline) {
						time.Sleep(2 * time.Millisecond)
					}
				}
			},
		},
	}

	for _, st := range stages {
		t.Run(st.name, func(t *testing.T) {
			a, music := downloadHarness(t, nil)
			reached := make(chan struct{})
			release := make(chan struct{})
			a.sourceDownloader = st.source(t, reached, release)
			if st.hook != nil {
				a.stageHook = st.hook(reached)
			}

			id := "item-" + st.name
			backend.AddToQueueEx(backend.DownloadItem{ID: id, TrackName: "Song", ArtistName: "Artist", Service: "qobuz", ISRC: "QZTEST000001"})

			var mu sync.Mutex
			var events []string
			note := func(e string) { mu.Lock(); events = append(events, e); mu.Unlock() }

			respCh := make(chan DownloadResponse, 1)
			go func() {
				resp, _ := a.DownloadTrack(DownloadRequest{
					Service: "qobuz", ItemID: id, TrackName: "Song", ArtistName: "Artist",
					ISRC: "QZTEST000001", OutputDir: music, FilenameFormat: "{title}",
				})
				note("download returned")
				respCh <- resp
			}()
			within(t, 10*time.Second, "the "+st.name+" stage", reached)

			removeCh := make(chan error, 1)
			go func() {
				err := backend.RemoveDownloadItems([]string{id})
				note("remove returned")
				removeCh <- err
			}()

			if st.mustWait {
				time.Sleep(150 * time.Millisecond)
				mu.Lock()
				early := len(events) > 0
				mu.Unlock()
				if early {
					t.Fatalf("removal or download finished while the %s stage was still running: %v", st.name, events)
				}
				close(release)
			}

			var resp DownloadResponse
			select {
			case resp = <-respCh:
			case <-time.After(10 * time.Second):
				t.Fatal("DownloadTrack did not stop after the row was removed")
			}
			var removeErr error
			select {
			case removeErr = <-removeCh:
			case <-time.After(10 * time.Second):
				t.Fatal("RemoveDownloadItems did not return")
			}

			if !resp.Cancelled || resp.Success {
				t.Fatalf("DownloadTrack = %+v, want a cancelled result", resp)
			}
			if removeErr != nil {
				t.Fatalf("RemoveDownloadItems: %v", removeErr)
			}
			mu.Lock()
			order := append([]string(nil), events...)
			mu.Unlock()
			if len(order) != 2 || order[0] != "download returned" {
				t.Fatalf("event order %v: the row must be removed only after the download stopped", order)
			}
			if backend.QueueItemExists(id) {
				t.Fatal("row still in the queue")
			}
			if left := filesUnder(t, music); len(left) != 0 {
				t.Fatalf("files left behind by a removed download: %v", left)
			}
		})
	}
}

// The runner registers an item when it claims it, before any download
// starts: a removal at that point is honoured and nothing is fetched.
func TestRemoveClaimedItemBeforeItStarts(t *testing.T) {
	a, music := downloadHarness(t, nil)
	var calls atomic.Int32
	a.sourceDownloader = func(ctx context.Context, req *DownloadRequest, _, _ string, _ <-chan string) (string, string, string, error) {
		calls.Add(1)
		return "", "", "", nil
	}
	backend.AddToQueueEx(backend.DownloadItem{ID: "claimed", TrackName: "Song", ArtistName: "Artist", Service: "qobuz", ISRC: "qobuz_1"})
	item, ctx, end, ok := backend.ClaimNextQueued()
	if !ok {
		t.Fatal("nothing to claim")
	}
	removeCh := make(chan error, 1)
	go func() { removeCh <- backend.RemoveDownloadItems([]string{"claimed"}) }()
	deadline := time.Now().Add(5 * time.Second)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}

	a.processQueueItem(ctx, item)
	end()
	if err := <-removeCh; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatalf("source called %d times for a removed item", calls.Load())
	}
	if backend.QueueItemExists("claimed") {
		t.Fatal("row still present")
	}
	if left := filesUnder(t, music); len(left) != 0 {
		t.Fatalf("files written for a removed item: %v", left)
	}
}

// Through the runner: the runner's claim and DownloadTrack share one
// registration, and removal waits for the runner's flow — not just
// DownloadTrack — to end. Clear All behaves the same and also drops the
// queued rows before they can start.
func TestRunnerRemovalAndClearAllWaitForTheWholeFlow(t *testing.T) {
	for _, op := range []string{"remove", "clear-all"} {
		t.Run(op, func(t *testing.T) {
			a, music := downloadHarness(t, nil)
			reached := make(chan struct{})
			var calls atomic.Int32
			a.sourceDownloader = func(ctx context.Context, req *DownloadRequest, _, _ string, _ <-chan string) (string, string, string, error) {
				calls.Add(1)
				out := filepath.Join(req.OutputDir, "partial.flac")
				os.MkdirAll(req.OutputDir, 0o755)
				os.WriteFile(out, make([]byte, 1024), 0o644)
				close(reached)
				<-ctx.Done()
				return out, "", "", ctx.Err()
			}
			// qobuz_ pseudo-ISRC: an explicit pin, so no source walk or probe.
			backend.AddToQueueEx(backend.DownloadItem{ID: "run", TrackName: "Song", ArtistName: "Artist", Service: "qobuz", ISRC: "qobuz_42"})
			backend.AddToQueueEx(backend.DownloadItem{ID: "next1", TrackName: "Next", ArtistName: "Artist", Service: "qobuz", ISRC: "qobuz_43"})

			item, ctx, end, ok := backend.ClaimNextQueued()
			if !ok || item.ID != "run" {
				t.Fatalf("claimed %q", item.ID)
			}
			var flowOver atomic.Bool
			go func() {
				a.processQueueItem(ctx, item)
				time.Sleep(30 * time.Millisecond) // runner bookkeeping after the download
				flowOver.Store(true)
				end()
			}()
			within(t, 10*time.Second, "the download to start", reached)

			var err error
			if op == "remove" {
				err = backend.RemoveDownloadItems([]string{"run"})
			} else {
				err = backend.ClearAllDownloads()
			}
			if err != nil {
				t.Fatal(err)
			}
			if !flowOver.Load() {
				t.Fatal("returned before the runner's flow for the item ended")
			}
			if backend.QueueItemExists("run") {
				t.Fatal("removed row still present")
			}
			if left := filesUnder(t, music); len(left) != 0 {
				t.Fatalf("files left behind: %v", left)
			}
			if op == "clear-all" {
				if _, _, _, ok := backend.ClaimNextQueued(); ok {
					t.Fatal("a queued row survived Clear All")
				}
				if info := backend.GetDownloadQueue(); len(info.Queue) != 0 || info.TotalDownloaded != 0 {
					t.Fatalf("after Clear All: %d rows, total %v", len(info.Queue), info.TotalDownloaded)
				}
			} else if !backend.QueueItemExists("next1") {
				t.Fatal("an unrelated queued row was removed")
			}
			if calls.Load() != 1 {
				t.Fatalf("source called %d times, want 1", calls.Load())
			}
		})
	}
}
