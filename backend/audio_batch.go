package backend

// AUD-027: the converter and resampler used to trust formats, bitrates,
// rates, depths, file lists and paths that only the UI constrained. Format
// and sample-rate strings were joined into output directory names (so
// "../../x" escaped the input folder), any string — including URLs and
// relative paths — was handed to ffmpeg as an input, and every input spawned
// its own process at once. Everything is now validated here, at the backend
// boundary, before any directory is created or any process is started, and
// batches run on a bounded worker pool.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// MaxAudioBatchInputs caps the number of files in one convert, resample or
// probe batch.
const MaxAudioBatchInputs = 1000

// maxAudioBatchWorkers caps concurrent ffmpeg/ffprobe processes per batch.
const maxAudioBatchWorkers = 4

var (
	// Converter: output formats the UI offers and the inputs it accepts.
	convertOutputFormats = map[string]bool{"mp3": true, "m4a": true, "wav": true, "aiff": true, "opus": true}
	convertInputExts     = map[string]bool{".flac": true, ".mp3": true}

	// Resampler: FLAC in, FLAC out, at standard rates and depths.
	resampleInputExts   = map[string]bool{".flac": true}
	resampleSampleRates = map[string]bool{"44100": true, "48000": true, "88200": true, "96000": true, "176400": true, "192000": true}
	resampleBitDepths   = map[string]bool{"16": true, "24": true}

	bitratePattern = regexp.MustCompile(`^([0-9]{2,3})k$`)
)

const (
	minAudioBitrateK = 32
	maxAudioBitrateK = 320
)

func validateAudioBatchSize(n int) error {
	if n == 0 {
		return fmt.Errorf("no input files")
	}
	if n > MaxAudioBatchInputs {
		return fmt.Errorf("too many input files (%d); the maximum per batch is %d", n, MaxAudioBatchInputs)
	}
	return nil
}

// validateBitrate accepts "<N>k" with N in [32, 320].
func validateBitrate(b string) error {
	m := bitratePattern.FindStringSubmatch(b)
	if m == nil {
		return fmt.Errorf("invalid bitrate %q", b)
	}
	k, err := strconv.Atoi(m[1])
	if err != nil || k < minAudioBitrateK || k > maxAudioBitrateK {
		return fmt.Errorf("bitrate %q is out of range (%dk-%dk)", b, minAudioBitrateK, maxAudioBitrateK)
	}
	return nil
}

// validateConvertRequest checks every enum and numeric field of a
// conversion request. It touches neither the filesystem nor ffmpeg.
func validateConvertRequest(req ConvertAudioRequest) error {
	if err := validateAudioBatchSize(len(req.InputFiles)); err != nil {
		return err
	}
	if !convertOutputFormats[req.OutputFormat] {
		return fmt.Errorf("unsupported output format %q", req.OutputFormat)
	}
	switch req.OutputFormat {
	case "m4a":
		if req.Codec != "" && req.Codec != "aac" && req.Codec != "alac" {
			return fmt.Errorf("unsupported m4a codec %q", req.Codec)
		}
	default:
		if req.Codec != "" {
			return fmt.Errorf("codec %q is only valid for m4a output", req.Codec)
		}
	}
	if req.Bitrate != "" {
		if err := validateBitrate(req.Bitrate); err != nil {
			return err
		}
	} else if req.OutputFormat == "mp3" || (req.OutputFormat == "m4a" && req.Codec != "alac") {
		return fmt.Errorf("a bitrate is required for %s output", req.OutputFormat)
	}
	return nil
}

// validateResampleRequest checks the rate/depth enums and the batch size.
func validateResampleRequest(req ResampleRequest) error {
	if err := validateAudioBatchSize(len(req.InputFiles)); err != nil {
		return err
	}
	if req.SampleRate == "" && req.BitDepth == "" {
		return fmt.Errorf("at least one of sample rate or bit depth must be specified")
	}
	if req.SampleRate != "" && !resampleSampleRates[req.SampleRate] {
		return fmt.Errorf("unsupported sample rate %q", req.SampleRate)
	}
	if req.BitDepth != "" && !resampleBitDepths[req.BitDepth] {
		return fmt.Errorf("unsupported bit depth %q", req.BitDepth)
	}
	return nil
}

// validateAudioInput enforces ownership of one batch input: an absolute
// path to an existing regular file whose extension is allowed (any
// extension when exts is nil). URLs, protocol strings, relative paths,
// directories and devices are rejected, so ffmpeg only ever reads a local
// file. Returns the cleaned path.
func validateAudioInput(p string, exts map[string]bool) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("empty input path")
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("invalid input path")
	}
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("input path must be absolute")
	}
	if exts != nil && !exts[strings.ToLower(filepath.Ext(clean))] {
		return "", fmt.Errorf("unsupported input file type %q", filepath.Ext(clean))
	}
	fi, err := os.Stat(clean)
	if err != nil {
		return "", fmt.Errorf("input file is missing or unreadable")
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("input is not a regular file")
	}
	return clean, nil
}

// audioBatchItem is the validated plan for one input of a batch.
type audioBatchItem struct {
	input  string // cleaned input path
	output string // planned output path
	err    error  // non-nil: rejected; the item never reaches ffmpeg
}

// planAudioBatch validates every input and plans its output. outputFor
// derives the output path from a cleaned input (or rejects it). Inputs that
// would write the same output as an earlier input — duplicates, or e.g.
// a.flac and a.mp3 both converting to a.m4a — are rejected so two processes
// never write one file.
func planAudioBatch(inputs []string, exts map[string]bool, outputFor func(clean string) (string, error)) []audioBatchItem {
	items := make([]audioBatchItem, len(inputs))
	claimed := make(map[string]bool, len(inputs))
	for i, in := range inputs {
		clean, err := validateAudioInput(in, exts)
		if err != nil {
			items[i].err = err
			continue
		}
		out, err := outputFor(clean)
		if err != nil {
			items[i].err = err
			continue
		}
		key := outputPathKey(out)
		if claimed[key] {
			items[i].err = fmt.Errorf("duplicate input: another file in this batch already writes %s", filepath.Base(out))
			continue
		}
		claimed[key] = true
		items[i] = audioBatchItem{input: clean, output: out}
	}
	return items
}

// outputPathKey folds case on platforms whose default filesystems are
// case-insensitive, so A.flac and a.flac are recognized as one output.
func outputPathKey(p string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(p)
	}
	return p
}

// audioBatchWorkers returns how many processes a batch of n may run at once.
func audioBatchWorkers(n int) int {
	w := runtime.NumCPU()
	if w > maxAudioBatchWorkers {
		w = maxAudioBatchWorkers
	}
	if w > n {
		w = n
	}
	if w < 1 {
		w = 1
	}
	return w
}

// runBounded calls fn(i) for every i in [0, n) on at most workers
// goroutines and returns once all calls have finished.
func runBounded(n, workers int, fn func(i int)) {
	if n <= 0 {
		return
	}
	if workers < 1 {
		workers = 1
	}
	if workers > n {
		workers = n
	}
	next := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		next <- i
	}
	close(next)
	wg.Wait()
}
