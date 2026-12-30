package backend

import (
	"math"
	"testing"
)

func TestCheckDownloadedDurationMeasuredCases(t *testing.T) {
	// File seconds vs Spotify whole seconds, and measured edge silence, from
	// the owner's library (2026-11-03).
	const noFFmpeg = -1.0
	cases := []struct {
		name     string
		actual   float64
		expected int
		silence  float64 // seconds of edge silence; noFFmpeg = cannot measure
		reject   bool
	}{
		{"correct live track", 224.7, 224, 0, false},
		{"correct, truncation at its widest", 211.98, 211, 0, false},
		{"correct, Spotify a hair long", 162.0, 163, 0, false},
		{"correct, 2.35 s leading silence (Calling All Skeletons)", 200.79, 198, 2.352, false},
		{"correct, 1.93 s trailing silence (Damnesia)", 194.79, 192, 1.933, false},
		{"correct padded, ffmpeg unavailable", 200.79, 198, noFFmpeg, false},
		{"live take on the studio album, no silence (Ruin It)", 218.52, 216, 0, true},
		{"live take, longer than padding could explain", 211.1, 200, 0.4, true},
		{"live take, ffmpeg unavailable, beyond the allowance", 205.6, 200, noFFmpeg, true},
		{"studio take under live tags: shorter, never padding", 211.05, 217, 0, true},
		{"studio take under live tags, long gap", 157.4, 184, 0, true},
		{"live take on the studio album, small negative gap", 184.1, 187, 0, true},
		{"original under Redux tags", 275.5, 235, 0, true},
		{"preview", 30, 200, 0, true},
		{"expected unknown", 200, 0, 0, false},
		{"short interlude, correct", 12.4, 12, 0, false},
	}
	for _, c := range cases {
		silence := func() (float64, bool) {
			if c.silence == noFFmpeg {
				return 0, false
			}
			return c.silence, true
		}
		err := checkDownloadedDuration(c.actual, c.expected, silence)
		if (err != nil) != c.reject {
			t.Errorf("%s: actual %.2f expected %d: err = %v, want reject=%v", c.name, c.actual, c.expected, err, c.reject)
		}
	}
}

func TestParseEdgeSilenceRealLogs(t *testing.T) {
	// silencedetect output captured from the library files above.
	cases := []struct {
		name     string
		log      string
		duration float64
		want     float64
	}{
		{"leading only", "[silencedetect @ 0x1] silence_start: 0\n[silencedetect @ 0x1] silence_end: 2.352063 | silence_duration: 2.352063\n", 200.79, 2.352},
		{"trailing only", "[silencedetect @ 0x1] silence_start: 192.853968\n[silencedetect @ 0x1] silence_end: 194.786667 | silence_duration: 1.932698\n", 194.786667, 1.933},
		{"both ends", "silence_start: 0\nsilence_end: 1.185125 | silence_duration: 1.185125\nsilence_start: 163.19127\nsilence_end: 163.506667 | silence_duration: 0.315397\n", 163.506667, 1.5006},
		{"trailing without an end line", "silence_start: 0\nsilence_end: 0.5\nsilence_start: 199.0\n", 200.0, 1.5},
		{"quiet bridge in the middle is not padding", "silence_start: 90.0\nsilence_end: 92.0\n", 200.0, 0},
		{"no silence", "Duration: 00:03:38.52\n", 218.52, 0},
	}
	for _, c := range cases {
		if got := parseEdgeSilence(c.log, c.duration); math.Abs(got-c.want) > 0.01 {
			t.Errorf("%s: got %.4f, want %.4f", c.name, got, c.want)
		}
	}
}
