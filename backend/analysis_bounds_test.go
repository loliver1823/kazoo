package backend

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// AUD-017: analysis inputs are bounded before they are read or decoded, and
// the decoder child process is killed once its output passes the cap.

const analysisHelperEnv = "KAZOO_ANALYSIS_DECODE_HELPER"

// TestAnalysisDecodeHelperProcess is not a real test: runAnalysisDecode tests
// re-execute the test binary as a stand-in for ffmpeg (no ffmpeg needed).
func TestAnalysisDecodeHelperProcess(t *testing.T) {
	mode := os.Getenv(analysisHelperEnv)
	if mode == "" {
		return
	}
	switch mode {
	case "pcm":
		n, _ := strconv.Atoi(os.Getenv("KAZOO_ANALYSIS_DECODE_BYTES"))
		_, _ = os.Stdout.Write(analysisTestPattern(n))
		os.Exit(0)
	case "endless":
		chunk := analysisTestPattern(64 << 10)
		for {
			if _, err := os.Stdout.Write(chunk); err != nil {
				os.Exit(3)
			}
		}
	case "fail":
		_, _ = os.Stderr.WriteString("Invalid data found when processing input\n")
		_, _ = os.Stderr.Write(bytes.Repeat([]byte("x"), 1<<20))
		os.Exit(1)
	case "empty":
		os.Exit(0)
	case "hang":
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	os.Exit(2)
}

func analysisTestPattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}

func runHelperDecode(t *testing.T, ctx context.Context, mode string, maxBytes int64) (string, error, time.Duration) {
	t.Helper()
	t.Setenv(analysisHelperEnv, mode)
	args := []string{"-test.run=^TestAnalysisDecodeHelperProcess$"}
	start := time.Now()
	out, err := runAnalysisDecode(ctx, os.Args[0], args, maxBytes, 0)
	return out, err, time.Since(start)
}

func TestReadFileBase64BoundedReadsSmallFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.flac")
	data := analysisTestPattern(10_000)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readFileBase64Bounded(path, 10_000)
	if err != nil {
		t.Fatalf("readFileBase64Bounded: %v", err)
	}
	if got != base64.StdEncoding.EncodeToString(data) {
		t.Fatal("base64 output does not round-trip the file")
	}
}

func TestReadFileBase64BoundedRejectsOversizeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.flac")
	if err := os.WriteFile(path, analysisTestPattern(10_001), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := readFileBase64Bounded(path, 10_000)
	if !errors.Is(err, ErrAnalysisInputTooLarge) {
		t.Fatalf("expected ErrAnalysisInputTooLarge, got %v", err)
	}
}

func TestReadFileBase64BoundedRejectsDirectoryAndMissing(t *testing.T) {
	dir := t.TempDir()
	if _, err := readFileBase64Bounded(dir, 1<<20); err == nil {
		t.Fatal("expected an error for a directory")
	}
	if _, err := readFileBase64Bounded(filepath.Join(dir, "missing.flac"), 1<<20); err == nil {
		t.Fatal("expected an error for a missing file")
	}
}

func TestReadFileForAnalysisUsesTheGlobalCap(t *testing.T) {
	if MaxAnalysisFileBytes <= 0 || MaxAnalysisFileBytes > 512<<20 {
		t.Fatalf("MaxAnalysisFileBytes = %d; must stay a few hundred MiB so base64 fits a JS string", MaxAnalysisFileBytes)
	}
	// A sparse file one byte over the cap is refused from its size alone.
	path := filepath.Join(t.TempDir(), "huge.flac")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MaxAnalysisFileBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if _, err := ReadFileForAnalysisBase64(path); !errors.Is(err, ErrAnalysisInputTooLarge) {
		t.Fatalf("expected ErrAnalysisInputTooLarge, got %v", err)
	}
}

func TestEstimatedAnalysisPCMBytes(t *testing.T) {
	cases := []struct {
		duration float64
		rate     uint32
		want     int64
	}{
		{0, 44100, 0},
		{180, 0, 0},
		{1, 48000, 96000},
		{600, 192000, 600 * 192000 * 2},
	}
	for _, c := range cases {
		if got := estimatedAnalysisPCMBytes(c.duration, c.rate); got != c.want {
			t.Errorf("estimatedAnalysisPCMBytes(%v, %d) = %d, want %d", c.duration, c.rate, got, c.want)
		}
	}
	// 20 minutes of 192 kHz decodes past the cap and is refused before ffmpeg runs.
	if estimatedAnalysisPCMBytes(1200, 192000) <= MaxAnalysisPCMBytes {
		t.Fatal("20 min at 192 kHz should exceed MaxAnalysisPCMBytes")
	}
	// A typical 5 minute 96 kHz track stays well inside it.
	if estimatedAnalysisPCMBytes(300, 96000) > MaxAnalysisPCMBytes {
		t.Fatal("5 min at 96 kHz should fit MaxAnalysisPCMBytes")
	}
}

func TestRunAnalysisDecodeReturnsPCMWithinCap(t *testing.T) {
	t.Setenv("KAZOO_ANALYSIS_DECODE_BYTES", "4096")
	out, err, _ := runHelperDecode(t, context.Background(), "pcm", 4096)
	if err != nil {
		t.Fatalf("runAnalysisDecode: %v", err)
	}
	if out != base64.StdEncoding.EncodeToString(analysisTestPattern(4096)) {
		t.Fatal("decoded PCM does not round-trip")
	}
}

func TestRunAnalysisDecodeRejectsOutputOneBytePastCap(t *testing.T) {
	t.Setenv("KAZOO_ANALYSIS_DECODE_BYTES", "4097")
	_, err, _ := runHelperDecode(t, context.Background(), "pcm", 4096)
	if !errors.Is(err, ErrAnalysisInputTooLarge) {
		t.Fatalf("expected ErrAnalysisInputTooLarge, got %v", err)
	}
}

func TestRunAnalysisDecodeKillsEndlessDecoder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err, elapsed := runHelperDecode(t, ctx, "endless", 1<<20)
	if !errors.Is(err, ErrAnalysisInputTooLarge) {
		t.Fatalf("expected ErrAnalysisInputTooLarge, got %v", err)
	}
	if ctx.Err() != nil || elapsed > 30*time.Second {
		t.Fatalf("decoder was not stopped at the cap (elapsed %v)", elapsed)
	}
}

func TestRunAnalysisDecodeTimesOutHungDecoder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err, elapsed := runHelperDecode(t, ctx, "hang", 1<<20)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected a timeout error, got %v", err)
	}
	if elapsed > 20*time.Second {
		t.Fatalf("hung decoder was not killed promptly (elapsed %v)", elapsed)
	}
}

func TestRunAnalysisDecodeReportsBoundedStderrOnFailure(t *testing.T) {
	_, err, _ := runHelperDecode(t, context.Background(), "fail", 1<<20)
	if err == nil {
		t.Fatal("expected an error for a failing decoder")
	}
	msg := err.Error()
	if !strings.Contains(msg, "Invalid data found when processing input") {
		t.Fatalf("stderr was not reported: %.200s", msg)
	}
	if len(msg) > analysisStderrLimit+512 {
		t.Fatalf("stderr capture is unbounded: error is %d bytes", len(msg))
	}
}

func TestRunAnalysisDecodeRejectsEmptyOutput(t *testing.T) {
	_, err, _ := runHelperDecode(t, context.Background(), "empty", 1<<20)
	if err == nil || !strings.Contains(err.Error(), "empty PCM output") {
		t.Fatalf("expected empty-output error, got %v", err)
	}
}

func TestCappedBufferKeepsOnlyTheLimit(t *testing.T) {
	c := &cappedBuffer{limit: 8}
	for i := 0; i < 4; i++ {
		n, err := fmt.Fprint(c, "abcdef")
		if err != nil || n != 6 {
			t.Fatalf("Write = %d, %v; want 6, nil", n, err)
		}
	}
	if c.String() != "abcdefab" {
		t.Fatalf("got %q", c.String())
	}
}
