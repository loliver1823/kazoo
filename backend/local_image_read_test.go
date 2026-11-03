package backend

// Blocker 3 (AUD-004/AUD-019): local image reads must use one descriptor
// and a LimitReader bound, never a Stat-then-ReadFile pair.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// An endless stream is cut off at limit+1 and rejected, whatever size the
// caller was told to expect: the bound does not depend on Stat.
func TestReadAllLimited_EndlessStreamRejectedAtLimit(t *testing.T) {
	for _, hint := range []int64{0, 10, 1 << 40} {
		data, err := readAllLimited(neverEndingReader{}, 1<<20, hint)
		if err == nil || !strings.Contains(err.Error(), "byte limit") {
			t.Fatalf("hint %d: err = %v, want byte-limit rejection", hint, err)
		}
		if data != nil {
			t.Fatalf("hint %d: returned %d bytes alongside the error", hint, len(data))
		}
	}
}

// growFileHook makes ReadLocalImageBytes's test hook append extra bytes to
// path after the file is opened and stat'ed, i.e. in the window where the
// old os.Stat + os.ReadFile code trusted a stale size.
func growFileHook(t *testing.T, extra int) {
	t.Helper()
	afterLocalImageOpen = func(path string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Errorf("grow: %v", err)
			return
		}
		defer f.Close()
		if _, err := f.Write(bytes.Repeat([]byte{0xAB}, extra)); err != nil {
			t.Errorf("grow: %v", err)
		}
	}
	t.Cleanup(func() { afterLocalImageOpen = nil })
}

func TestReadLocalImageBytes_FileGrowingPastLimitAfterOpenIsRejected(t *testing.T) {
	const limit = 4096
	p := filepath.Join(t.TempDir(), "cover.jpg")
	if err := os.WriteFile(p, make([]byte, limit-100), 0o644); err != nil {
		t.Fatal(err)
	}
	growFileHook(t, 64<<10) // passes the Stat check, then grows to ~68 KiB

	data, err := ReadLocalImageBytes(p, limit)
	if err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("err = %v, want byte-limit rejection after growth", err)
	}
	if data != nil {
		t.Fatalf("returned %d bytes (limit %d)", len(data), limit)
	}
}

func TestReadLocalImageBytes_FileGrowingUpToLimitIsReadFromSameDescriptor(t *testing.T) {
	const limit = 4096
	p := filepath.Join(t.TempDir(), "cover.jpg")
	if err := os.WriteFile(p, make([]byte, limit-100), 0o644); err != nil {
		t.Fatal(err)
	}
	growFileHook(t, 100) // ends exactly at the limit

	data, err := ReadLocalImageBytes(p, limit)
	if err != nil {
		t.Fatalf("growth to exactly the limit: %v", err)
	}
	if len(data) != limit {
		t.Fatalf("read %d bytes, want %d (the grown file, same descriptor)", len(data), limit)
	}
}

func TestReadLocalImageBytes_ExactLimitAcceptedOneOverRejected(t *testing.T) {
	dir := t.TempDir()
	exact := filepath.Join(dir, "exact.png")
	over := filepath.Join(dir, "over.png")
	if err := os.WriteFile(exact, make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(over, make([]byte, 2049), 0o644); err != nil {
		t.Fatal(err)
	}
	if data, err := ReadLocalImageBytes(exact, 2048); err != nil || len(data) != 2048 {
		t.Fatalf("exact: %d bytes, err %v", len(data), err)
	}
	if data, err := ReadLocalImageBytes(over, 2048); err == nil || data != nil {
		t.Fatalf("one over: %d bytes, err %v; want rejection", len(data), err)
	}
}

func TestReadLocalImageBytes_RejectsNonRegularFiles(t *testing.T) {
	for _, p := range []string{t.TempDir(), os.DevNull} {
		if data, err := ReadLocalImageBytes(p, 1<<20); err == nil {
			t.Fatalf("%s: read %d bytes from a non-regular file", p, len(data))
		}
	}
}

// A server that declares a body over the limit is refused before the body
// is read.
func TestDownloadAndValidateImage_DeclaredLengthOverLimitRejected(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Length", strconv.FormatInt(MaxImageDownloadBytes+1, 10))
		w.WriteHeader(http.StatusOK)
		w.Write(makeJPEG(8, 8)) // short body; the client must not wait for the rest
	}))
	defer ts.Close()

	dir := t.TempDir()
	_, err := DownloadAndValidateImage(ts.Client(), ts.URL, filepath.Join(dir, "cover.jpg"))
	if err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("err = %v, want declared-length rejection", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("files left behind: %v", entries)
	}
}
