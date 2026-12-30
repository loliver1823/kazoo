package backend

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Analysis resource bounds (AUD-017). Audio for the frontend analyzer crosses
// the Wails bridge as base64 (~1.33x) and is decoded again in the WebView, so
// every byte read here is amplified on both sides. Inputs are capped before
// they are read or decoded, and buffers are streamed straight into the
// base64 output instead of holding a raw copy alongside it.
const (
	// MaxAnalysisFileBytes caps a file read whole for frontend analysis.
	// Keep in step with MAX_ANALYSIS_FILE_BYTES in frontend/src/lib/flac-analysis.ts.
	MaxAnalysisFileBytes int64 = 256 << 20
	// MaxAnalysisPCMBytes caps FFmpeg-decoded mono s16le PCM (2 bytes per
	// sample): 2^27 samples, about 46 min at 48 kHz or 11.6 min at 192 kHz.
	MaxAnalysisPCMBytes int64 = 256 << 20

	analysisDecodeTimeout = 3 * time.Minute
	analysisStderrLimit   = 16 << 10
)

// ErrAnalysisInputTooLarge reports that a file or its decoded audio exceeds
// the analysis bounds.
var ErrAnalysisInputTooLarge = errors.New("audio is too large to analyze")

func formatMiB(n int64) string {
	return fmt.Sprintf("%.0f MiB", float64(n)/(1<<20))
}

// ReadFileForAnalysisBase64 returns the file as base64 for the frontend
// analyzer, refusing anything over MaxAnalysisFileBytes before reading it.
func ReadFileForAnalysisBase64(filePath string) (string, error) {
	return readFileBase64Bounded(filePath, MaxAnalysisFileBytes)
}

func readFileBase64Bounded(filePath string, maxBytes int64) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file: %s", filePath)
	}
	if info.Size() > maxBytes {
		return "", fmt.Errorf("%w: file is %s (limit %s)", ErrAnalysisInputTooLarge, formatMiB(info.Size()), formatMiB(maxBytes))
	}

	var out strings.Builder
	out.Grow(base64.StdEncoding.EncodedLen(int(info.Size())))
	enc := base64.NewEncoder(base64.StdEncoding, &out)
	// Read at most one byte past the cap so a file that grew after Stat is
	// still refused rather than read without bound.
	n, err := io.Copy(enc, io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", err
	}
	if n > maxBytes {
		return "", fmt.Errorf("%w: file grew past %s while reading", ErrAnalysisInputTooLarge, formatMiB(maxBytes))
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return out.String(), nil
}

// estimatedAnalysisPCMBytes is the mono s16le size FFmpeg will produce for the
// probed duration, or 0 when the duration or rate is unknown.
func estimatedAnalysisPCMBytes(duration float64, sampleRate uint32) int64 {
	if duration <= 0 || sampleRate == 0 {
		return 0
	}
	return int64(duration*float64(sampleRate)) * 2
}

// cappedBuffer keeps the first limit bytes written and discards the rest, so
// a chatty or malicious child cannot grow stderr capture without bound.
type cappedBuffer struct {
	buf   []byte
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.limit - len(c.buf); room > 0 {
		if len(p) > room {
			c.buf = append(c.buf, p[:room]...)
		} else {
			c.buf = append(c.buf, p...)
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string { return string(c.buf) }

// runAnalysisDecode runs one decoder command and streams its stdout into
// base64, capped at maxBytes. Past the cap, on ctx cancellation or timeout the
// child process is killed instead of being left to decode the whole input.
func runAnalysisDecode(ctx context.Context, name string, args []string, maxBytes int64, sizeHint int64) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...)
	setHideWindow(cmd)
	cmd.WaitDelay = 5 * time.Second
	stderr := &cappedBuffer{limit: analysisStderrLimit}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("ffmpeg analysis decode failed to start: %w", err)
	}

	var out strings.Builder
	if sizeHint > 0 && sizeHint <= maxBytes {
		out.Grow(base64.StdEncoding.EncodedLen(int(sizeHint)))
	}
	enc := base64.NewEncoder(base64.StdEncoding, &out)
	n, copyErr := io.Copy(enc, io.LimitReader(stdout, maxBytes+1))
	if n > maxBytes {
		cancel()
		_ = cmd.Wait()
		return "", fmt.Errorf("%w: decoded audio exceeds %s", ErrAnalysisInputTooLarge, formatMiB(maxBytes))
	}
	waitErr := cmd.Wait()
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return "", fmt.Errorf("ffmpeg analysis decode timed out: %w", ctxErr)
		}
		return "", fmt.Errorf("ffmpeg analysis decode cancelled: %w", ctxErr)
	}
	if waitErr != nil {
		return "", fmt.Errorf("ffmpeg analysis decode failed: %w - %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	if copyErr != nil {
		return "", fmt.Errorf("ffmpeg analysis decode failed reading output: %w", copyErr)
	}
	if n == 0 {
		return "", fmt.Errorf("ffmpeg analysis decode returned empty PCM output")
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return out.String(), nil
}

type AnalysisResult struct {
	FilePath      string  `json:"file_path"`
	FileSize      int64   `json:"file_size"`
	SampleRate    uint32  `json:"sample_rate"`
	Channels      uint8   `json:"channels"`
	BitsPerSample uint8   `json:"bits_per_sample"`
	TotalSamples  uint64  `json:"total_samples"`
	Duration      float64 `json:"duration"`
	Bitrate       int     `json:"bit_rate"`
	BitDepth      string  `json:"bit_depth"`
	DynamicRange  float64 `json:"dynamic_range"`
	PeakAmplitude float64 `json:"peak_amplitude"`
	RMSLevel      float64 `json:"rms_level"`
}

type AnalysisDecodeResponse struct {
	PCMBase64     string  `json:"pcm_base64"`
	SampleRate    uint32  `json:"sample_rate"`
	Channels      uint8   `json:"channels"`
	BitsPerSample uint8   `json:"bits_per_sample"`
	Duration      float64 `json:"duration"`
	BitrateKbps   int     `json:"bitrate_kbps,omitempty"`
	BitDepth      string  `json:"bit_depth,omitempty"`
}

func GetTrackMetadata(filepath string) (*AnalysisResult, error) {
	if !fileExists(filepath) {
		return nil, fmt.Errorf("file does not exist: %s", filepath)
	}

	return GetMetadataWithFFprobe(filepath)
}

func GetMetadataWithFFprobe(filePath string) (*AnalysisResult, error) {
	ffprobePath, err := GetFFprobePath()
	if err != nil {
		return nil, err
	}

	for i := 0; i < 5; i++ {
		if f, err := os.Open(filePath); err == nil {
			f.Close()
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	args := []string{
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=sample_rate,channels,bits_per_raw_sample,bits_per_sample,duration,bit_rate",
		"-of", "default=noprint_wrappers=0",
		filePath,
	}
	cmd := exec.Command(ffprobePath, args...)
	setHideWindow(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("ffprobe failed: %v - %s", err, string(output))
	}

	infoMap := make(map[string]string)
	lines := strings.Split(string(output), "\n")
	for _, line := range lines {
		if strings.Contains(line, "=") {
			parts := strings.SplitN(line, "=", 2)
			infoMap[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
		}
	}

	res := &AnalysisResult{
		FilePath: filePath,
	}

	if info, err := os.Stat(filePath); err == nil {
		res.FileSize = info.Size()
	}

	if val, ok := infoMap["sample_rate"]; ok {
		s, _ := strconv.Atoi(val)
		res.SampleRate = uint32(s)
	}
	if val, ok := infoMap["channels"]; ok {
		c, _ := strconv.Atoi(val)
		res.Channels = uint8(c)
	}
	if val, ok := infoMap["duration"]; ok {
		d, _ := strconv.ParseFloat(val, 64)
		res.Duration = d
	}
	if val, ok := infoMap["bit_rate"]; ok && val != "N/A" {
		br, _ := strconv.Atoi(val)
		res.Bitrate = br
	}

	bits := 0
	if val, ok := infoMap["bits_per_raw_sample"]; ok && val != "N/A" {
		bits, _ = strconv.Atoi(val)
	}
	if bits == 0 {
		if val, ok := infoMap["bits_per_sample"]; ok && val != "N/A" {
			bits, _ = strconv.Atoi(val)
		}
	}

	res.BitsPerSample = uint8(bits)
	if bits > 0 {
		res.BitDepth = fmt.Sprintf("%d-bit", bits)
	} else {
		res.BitDepth = "Unknown"
	}

	return res, nil
}

func DecodeAudioForAnalysis(filePath string) (*AnalysisDecodeResponse, error) {
	metadata, err := GetTrackMetadata(filePath)
	if err != nil {
		return nil, err
	}

	// Refuse before decoding when the probed length already exceeds the cap;
	// the streaming cap in runAnalysisDecode covers unknown or lying durations.
	estimate := estimatedAnalysisPCMBytes(metadata.Duration, metadata.SampleRate)
	if estimate > MaxAnalysisPCMBytes {
		return nil, fmt.Errorf("%w: %.0f s at %d Hz decodes to about %s (limit %s)",
			ErrAnalysisInputTooLarge, metadata.Duration, metadata.SampleRate, formatMiB(estimate), formatMiB(MaxAnalysisPCMBytes))
	}

	ctx, cancel := context.WithTimeout(context.Background(), analysisDecodeTimeout)
	defer cancel()
	pcmBase64, err := extractAnalysisPCMBase64(ctx, filePath, estimate)
	if err != nil {
		return nil, err
	}

	resp := &AnalysisDecodeResponse{
		PCMBase64:     pcmBase64,
		SampleRate:    metadata.SampleRate,
		Channels:      metadata.Channels,
		BitsPerSample: metadata.BitsPerSample,
		Duration:      metadata.Duration,
		BitDepth:      metadata.BitDepth,
	}

	if metadata.Bitrate > 0 {
		resp.BitrateKbps = metadata.Bitrate / 1000
	}

	return resp, nil
}

func extractAnalysisPCMBase64(ctx context.Context, filePath string, sizeHint int64) (string, error) {
	ffmpegPath, err := GetFFmpegPath()
	if err != nil {
		return "", err
	}

	argSets := [][]string{
		{
			"-v", "error",
			"-i", filePath,
			"-vn",
			"-map", "0:a:0",
			"-af", "pan=mono|c0=c0",
			"-f", "s16le",
			"-acodec", "pcm_s16le",
			"pipe:1",
		},
		{
			"-v", "error",
			"-i", filePath,
			"-vn",
			"-map", "0:a:0",
			"-ac", "1",
			"-f", "s16le",
			"-acodec", "pcm_s16le",
			"pipe:1",
		},
	}

	var lastErr error

	for _, args := range argSets {
		pcmBase64, err := runAnalysisDecode(ctx, ffmpegPath, args, MaxAnalysisPCMBytes, sizeHint)
		if err == nil {
			return pcmBase64, nil
		}
		// Too large or out of time: the alternate arguments would not help.
		if errors.Is(err, ErrAnalysisInputTooLarge) || ctx.Err() != nil {
			return "", err
		}
		lastErr = err
	}

	if lastErr != nil {
		return "", lastErr
	}

	return "", fmt.Errorf("ffmpeg analysis decode failed")
}
