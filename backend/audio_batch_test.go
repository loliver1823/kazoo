package backend

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The exact option sets the converter and resampler pages offer. Every
// combination the UI can send must keep validating.
var (
	uiConvertFormats  = []string{"mp3", "m4a", "wav", "aiff", "opus"}
	uiConvertBitrates = []string{"320k", "256k", "192k", "128k"}
	uiSampleRates     = []string{"44100", "48000", "96000", "192000"}
	uiBitDepths       = []string{"16", "24"}
)

func TestValidateConvertRequestAcceptsEveryUICombination(t *testing.T) {
	in := []string{"unused-by-enum-validation"}
	for _, f := range uiConvertFormats {
		codecs := []string{""}
		if f == "m4a" {
			codecs = []string{"aac", "alac"}
		}
		for _, c := range codecs {
			for _, b := range uiConvertBitrates {
				req := ConvertAudioRequest{InputFiles: in, OutputFormat: f, Bitrate: b, Codec: c}
				if err := validateConvertRequest(req); err != nil {
					t.Errorf("UI request %+v rejected: %v", req, err)
				}
			}
		}
	}
	// Bitrate-less requests where the codec does not use one.
	for _, req := range []ConvertAudioRequest{
		{InputFiles: in, OutputFormat: "wav"},
		{InputFiles: in, OutputFormat: "aiff"},
		{InputFiles: in, OutputFormat: "m4a", Codec: "alac"},
		{InputFiles: in, OutputFormat: "opus"}, // defaults to 192k
		{InputFiles: make([]string, MaxAudioBatchInputs), OutputFormat: "mp3", Bitrate: "320k"},
	} {
		if err := validateConvertRequest(req); err != nil {
			t.Errorf("request %q/%q/%q (%d inputs) rejected: %v", req.OutputFormat, req.Codec, req.Bitrate, len(req.InputFiles), err)
		}
	}
}

func TestValidateConvertRequestRejectsBadInput(t *testing.T) {
	in := []string{"x"}
	cases := []struct {
		name string
		req  ConvertAudioRequest
	}{
		{"traversal format", ConvertAudioRequest{InputFiles: in, OutputFormat: "../../evil", Bitrate: "320k"}},
		{"separator format", ConvertAudioRequest{InputFiles: in, OutputFormat: `mp3\..\..`, Bitrate: "320k"}},
		{"unsupported format", ConvertAudioRequest{InputFiles: in, OutputFormat: "flac", Bitrate: "320k"}},
		{"case variant", ConvertAudioRequest{InputFiles: in, OutputFormat: "MP3", Bitrate: "320k"}},
		{"empty format", ConvertAudioRequest{InputFiles: in, Bitrate: "320k"}},
		{"bad m4a codec", ConvertAudioRequest{InputFiles: in, OutputFormat: "m4a", Codec: "opus", Bitrate: "256k"}},
		{"codec on mp3", ConvertAudioRequest{InputFiles: in, OutputFormat: "mp3", Codec: "aac", Bitrate: "320k"}},
		{"mp3 without bitrate", ConvertAudioRequest{InputFiles: in, OutputFormat: "mp3"}},
		{"aac without bitrate", ConvertAudioRequest{InputFiles: in, OutputFormat: "m4a", Codec: "aac"}},
		{"bitrate too high", ConvertAudioRequest{InputFiles: in, OutputFormat: "mp3", Bitrate: "1000k"}},
		{"bitrate too low", ConvertAudioRequest{InputFiles: in, OutputFormat: "opus", Bitrate: "16k"}},
		{"bitrate just over", ConvertAudioRequest{InputFiles: in, OutputFormat: "opus", Bitrate: "321k"}},
		{"bitrate without unit", ConvertAudioRequest{InputFiles: in, OutputFormat: "mp3", Bitrate: "320"}},
		{"bitrate is an option", ConvertAudioRequest{InputFiles: in, OutputFormat: "mp3", Bitrate: "-filter_complex"}},
		{"bad bitrate on wav", ConvertAudioRequest{InputFiles: in, OutputFormat: "wav", Bitrate: "lots"}},
		{"no inputs", ConvertAudioRequest{OutputFormat: "mp3", Bitrate: "320k"}},
		{"too many inputs", ConvertAudioRequest{InputFiles: make([]string, MaxAudioBatchInputs+1), OutputFormat: "mp3", Bitrate: "320k"}},
	}
	for _, c := range cases {
		if err := validateConvertRequest(c.req); err == nil {
			t.Errorf("%s: accepted %+v", c.name, c.req)
		}
	}
}

func TestValidateResampleRequest(t *testing.T) {
	in := []string{"x"}
	for _, sr := range uiSampleRates {
		for _, bd := range uiBitDepths {
			if err := validateResampleRequest(ResampleRequest{InputFiles: in, SampleRate: sr, BitDepth: bd}); err != nil {
				t.Errorf("UI request %s/%s rejected: %v", sr, bd, err)
			}
		}
	}
	for _, ok := range []ResampleRequest{
		{InputFiles: in, SampleRate: "88200"},
		{InputFiles: in, BitDepth: "24"},
		{InputFiles: make([]string, MaxAudioBatchInputs), SampleRate: "44100"},
	} {
		if err := validateResampleRequest(ok); err != nil {
			t.Errorf("request %+v rejected: %v", ok.SampleRate+"/"+ok.BitDepth, err)
		}
	}
	for _, bad := range []ResampleRequest{
		{InputFiles: in, SampleRate: "../../evil"},
		{InputFiles: in, SampleRate: "8000"},
		{InputFiles: in, SampleRate: "44.1"},
		{InputFiles: in, SampleRate: "-ar"},
		{InputFiles: in, BitDepth: "32"},
		{InputFiles: in, BitDepth: "24bit"},
		{InputFiles: in, SampleRate: "44100", BitDepth: "8"},
		{InputFiles: in},
		{SampleRate: "44100"},
		{InputFiles: make([]string, MaxAudioBatchInputs+1), SampleRate: "44100"},
	} {
		if err := validateResampleRequest(bad); err == nil {
			t.Errorf("accepted sample rate %q bit depth %q with %d inputs", bad.SampleRate, bad.BitDepth, len(bad.InputFiles))
		}
	}
}

// The public entry points validate before resolving or running ffmpeg, so
// a malformed request never creates directories or spawns a process.
func TestConvertAndResampleValidateBeforeFFmpeg(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	_, err := ConvertAudio(ConvertAudioRequest{InputFiles: []string{"x"}, OutputFormat: "../../evil", Bitrate: "320k"})
	if err == nil || !strings.Contains(err.Error(), "unsupported output format") {
		t.Fatalf("ConvertAudio: got %v, want an output-format validation error", err)
	}
	_, err = ResampleAudio(ResampleRequest{InputFiles: []string{"x"}, SampleRate: "../../evil"})
	if err == nil || !strings.Contains(err.Error(), "unsupported sample rate") {
		t.Fatalf("ResampleAudio: got %v, want a sample-rate validation error", err)
	}
}

func writeAudioFixture(t *testing.T, p string) {
	t.Helper()
	if err := os.WriteFile(p, []byte("not really audio"), 0644); err != nil {
		t.Fatal(err)
	}
}

// Only absolute paths to existing regular files with an allowed extension
// reach ffmpeg, and no two inputs may write the same output.
func TestPlanAudioBatchPathOwnership(t *testing.T) {
	dir := t.TempDir()
	flac := filepath.Join(dir, "a.flac")
	mp3 := filepath.Join(dir, "a.mp3")
	other := filepath.Join(dir, "b.flac")
	txt := filepath.Join(dir, "notes.txt")
	sub := filepath.Join(dir, "folder.flac")
	writeAudioFixture(t, flac)
	writeAudioFixture(t, mp3)
	writeAudioFixture(t, other)
	writeAudioFixture(t, txt)
	if err := os.Mkdir(sub, 0755); err != nil {
		t.Fatal(err)
	}

	inputs := []string{
		flac,                                    // 0 accepted
		"a.flac",                                // 1 relative
		"http://example.invalid/a.flac",         // 2 URL
		"concat:" + flac + "|" + flac,           // 3 ffmpeg protocol
		filepath.Join(dir, "missing.flac"),      // 4 missing
		sub,                                     // 5 directory
		txt,                                     // 6 disallowed extension
		"",                                      // 7 empty
		flac,                                    // 8 exact duplicate
		filepath.Join(dir, "x", "..", "a.flac"), // 9 duplicate after cleaning
		mp3,                                     // 10 a.mp3 -> M4A/a.m4a collides with a.flac
		other,                                   // 11 accepted
		flac + "\x00.flac",                      // 12 NUL byte
	}
	accepted := map[int]bool{0: true, 11: true}
	if runtime.GOOS == "windows" {
		inputs = append(inputs, filepath.Join(dir, "A.flac")) // 13 M4A\A.m4a case-folds onto M4A.m4a
	}

	items := planAudioBatch(inputs, convertInputExts, func(c string) (string, error) {
		return convertOutputPath(c, "m4a")
	})
	if len(items) != len(inputs) {
		t.Fatalf("got %d items for %d inputs", len(items), len(inputs))
	}
	for i, it := range items {
		if accepted[i] {
			if it.err != nil {
				t.Errorf("input %d (%q) rejected: %v", i, inputs[i], it.err)
			}
			continue
		}
		if it.err == nil {
			t.Errorf("input %d (%q) accepted; want rejection", i, inputs[i])
		}
		if it.input != "" || it.output != "" {
			t.Errorf("rejected input %d still has a plan: %+v", i, it)
		}
	}
	if want := filepath.Join(dir, "M4A", "a.m4a"); items[0].output != want {
		t.Errorf("output = %q, want %q", items[0].output, want)
	}

	// Same-format conversion is a per-item rejection, as before.
	same := planAudioBatch([]string{mp3}, convertInputExts, func(c string) (string, error) {
		return convertOutputPath(c, "mp3")
	})
	if same[0].err == nil || same[0].err.Error() != "Input and output formats are the same" {
		t.Errorf("mp3 -> mp3: got %v", same[0].err)
	}

	// The resampler only accepts FLAC.
	rs := planAudioBatch([]string{flac, mp3}, resampleInputExts, func(c string) (string, error) {
		return resampleOutputPath(c, buildFolderLabel("192000", "24")), nil
	})
	if rs[0].err != nil || rs[0].output != filepath.Join(dir, "24bit 192kHz", "a.flac") {
		t.Errorf("resample flac: %+v", rs[0])
	}
	if rs[1].err == nil {
		t.Error("resampler accepted an mp3 input")
	}
}

// With validated enums every output lands exactly one fixed-name folder
// below its input's directory — never outside it.
func TestAudioOutputsStayBesideInput(t *testing.T) {
	in := filepath.Join(t.TempDir(), "Album", "01 Track.flac")
	inDir := filepath.Dir(in)
	for f := range convertOutputFormats {
		out, err := convertOutputPath(in, f)
		if err != nil {
			continue // same format
		}
		if got := filepath.Dir(filepath.Dir(out)); got != inDir {
			t.Errorf("format %s: output %q escapes %q", f, out, inDir)
		}
	}
	for sr := range resampleSampleRates {
		for bd := range resampleBitDepths {
			for _, pair := range [][2]string{{sr, bd}, {sr, ""}, {"", bd}} {
				out := resampleOutputPath(in, buildFolderLabel(pair[0], pair[1]))
				if got := filepath.Dir(filepath.Dir(out)); got != inDir {
					t.Errorf("resample %v: output %q escapes %q", pair, out, inDir)
				}
			}
		}
	}
}

func TestRunBoundedLimitsConcurrency(t *testing.T) {
	const n, workers = 40, 3
	var running, peak int32
	var mu sync.Mutex
	seen := make(map[int]int)
	runBounded(n, workers, func(i int) {
		cur := atomic.AddInt32(&running, 1)
		for {
			p := atomic.LoadInt32(&peak)
			if cur <= p || atomic.CompareAndSwapInt32(&peak, p, cur) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		atomic.AddInt32(&running, -1)
		mu.Lock()
		seen[i]++
		mu.Unlock()
	})
	if peak > workers {
		t.Fatalf("peak concurrency %d exceeds %d workers", peak, workers)
	}
	if len(seen) != n {
		t.Fatalf("processed %d distinct items, want %d", len(seen), n)
	}
	for i, c := range seen {
		if c != 1 {
			t.Fatalf("item %d processed %d times", i, c)
		}
	}
	runBounded(0, workers, func(int) { t.Fatal("called for an empty batch") })
}

func TestAudioBatchWorkersBounded(t *testing.T) {
	for n := 0; n <= MaxAudioBatchInputs; n += 37 {
		w := audioBatchWorkers(n)
		if w < 1 || w > maxAudioBatchWorkers || (n > 0 && w > n) {
			t.Fatalf("audioBatchWorkers(%d) = %d", n, w)
		}
	}
}
