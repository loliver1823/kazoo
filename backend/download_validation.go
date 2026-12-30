package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"time"
)

const (
	previewMaxSeconds         = 35
	previewExpectedMinSeconds = 60
)

// RecordingDurationTolerance is how far a download's audio may run from the
// expected length (Spotify's, in whole seconds) before it counts as a
// different recording.
//
// Measured 2026-11-03 on the owner's library (~490 files with a Spotify
// duration): correct downloads sat 0–1.0 s from it, because the whole-second
// value is truncated. Studio takes filed under live tags, and live takes filed
// as studio, were 2.5–42 s off. The old check allowed max(15 s, 25%) — 45 s on
// a three-minute song — and caught previews but none of those.
const RecordingDurationTolerance = 2.0

const (
	// Padding only lengthens a file: two correct downloads ran 2.8 s long
	// with 2.35 s of leading / 1.93 s of trailing silence. A file up to this
	// much longer may be the right recording with silence at an end; it is
	// checked for that before being refused.
	maxPaddingSeconds = 6.0
	// When ffmpeg is unavailable to measure the silence, files up to this
	// much longer are let through rather than refusing a correct download.
	unmeasuredPaddingAllowance = 5.0
)

// measureEdgeSilence returns the silence at the start and end of a file, and
// whether it could be measured. A variable so tests need no ffmpeg.
var measureEdgeSilence = ffmpegEdgeSilence

// ValidateDownloadedTrackDuration reports whether the check ran, and an error
// when the file is a preview or a different recording. The caller removes the
// file on error.
func ValidateDownloadedTrackDuration(filePath string, expectedSeconds int) (bool, error) {
	if flacAudioUnreadable(filePath) {
		return true, errors.New("downloaded audio is still encrypted and cannot play. file was removed")
	}
	if filePath == "" || expectedSeconds <= 0 {
		return false, nil
	}

	actualDuration, err := GetAudioDuration(filePath)
	if err != nil || actualDuration <= 0 {
		return false, nil
	}
	silence := func() (float64, bool) { return measureEdgeSilence(filePath, actualDuration) }
	return true, checkDownloadedDuration(actualDuration, expectedSeconds, silence)
}

// flacAudioUnreadable reports whether a FLAC file has a good header but no
// audio behind it. Some sources deliver encrypted streams; one that was never
// decrypted shows the right length and tags, and plays nothing.
func flacAudioUnreadable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil || string(magic) != "fLaC" {
		return false
	}
	for {
		block := make([]byte, 4)
		if _, err := io.ReadFull(f, block); err != nil {
			return false
		}
		size := int64(block[1])<<16 | int64(block[2])<<8 | int64(block[3])
		if _, err := f.Seek(size, io.SeekCurrent); err != nil {
			return false
		}
		if block[0]&0x80 != 0 { // the last metadata block
			break
		}
	}
	frame := make([]byte, 2)
	if _, err := io.ReadFull(f, frame); err != nil {
		return false
	}
	return frame[0] != 0xFF || frame[1]&0xFE != 0xF8 // every frame starts so
}

func checkDownloadedDuration(actualSeconds float64, expectedSeconds int, edgeSilence func() (float64, bool)) error {
	if expectedSeconds <= 0 || actualSeconds <= 0 {
		return nil
	}
	if expectedSeconds >= previewExpectedMinSeconds && actualSeconds <= previewMaxSeconds {
		return fmt.Errorf("detected preview/sample download: file is %.0fs, expected about %ds. file was removed", actualSeconds, expectedSeconds)
	}
	expected := float64(expectedSeconds)
	diff := actualSeconds - expected
	if math.Abs(diff) <= RecordingDurationTolerance {
		return nil
	}
	if diff > 0 && diff <= maxPaddingSeconds && edgeSilence != nil {
		if pad, ok := edgeSilence(); ok {
			if math.Abs(actualSeconds-pad-expected) <= RecordingDurationTolerance {
				return nil
			}
		} else if diff <= unmeasuredPaddingAllowance {
			return nil
		}
	}
	return fmt.Errorf("downloaded a different recording: file is %.1fs, the track is %ds. file was removed", actualSeconds, expectedSeconds)
}

func ffmpegEdgeSilence(filePath string, duration float64) (float64, bool) {
	ffmpegPath, err := GetFFmpegPath()
	if err != nil {
		return 0, false
	}
	if err := ValidateExecutable(ffmpegPath); err != nil {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-nostats", "-i", filePath,
		"-af", "silencedetect=n=-55dB:d=0.3", "-f", "null", "-")
	setHideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, false
	}
	return parseEdgeSilence(string(out), duration), true
}

var (
	reSilenceStart = regexp.MustCompile(`silence_start: (-?[0-9.]+)`)
	reSilenceEnd   = regexp.MustCompile(`silence_end: ([0-9.]+)`)
)

// parseEdgeSilence sums the silencedetect regions touching the start or the
// end of the file. Silence in the middle (a quiet bridge) is not padding.
func parseEdgeSilence(log string, duration float64) float64 {
	starts := reSilenceStart.FindAllStringSubmatch(log, -1)
	ends := reSilenceEnd.FindAllStringSubmatch(log, -1)
	if len(starts) == 0 {
		return 0
	}
	num := func(s string) float64 { v, _ := strconv.ParseFloat(s, 64); return v }
	const edge = 0.05
	regionEnd := func(i int) float64 {
		if i < len(ends) {
			return num(ends[i][1])
		}
		return duration // the last region can run to EOF without an end line
	}
	total := 0.0
	first := math.Max(0, num(starts[0][1]))
	if first <= edge {
		total += regionEnd(0) - first
	}
	last := len(starts) - 1
	if last > 0 || first > edge {
		s := num(starts[last][1])
		if e := regionEnd(last); duration-e <= edge {
			total += e - s
		}
	}
	return total
}
