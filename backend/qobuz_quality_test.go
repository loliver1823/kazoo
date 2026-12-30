package backend

import "testing"

// Requesting a quality the track doesn't have earns an HTTP 400 and pushes
// the community API toward rate-limiting us (~30s backoff per track), so
// the clamp must never ask for more than the track offers — and never
// downgrade when the metadata doesn't prove it should.
func TestClampQobuzQuality(t *testing.T) {
	cd := QobuzTrack{MaximumBitDepth: 16, MaximumSamplingRate: 44.1}
	hires96 := QobuzTrack{MaximumBitDepth: 24, MaximumSamplingRate: 96, Hires: true}
	hires192 := QobuzTrack{MaximumBitDepth: 24, MaximumSamplingRate: 192, Hires: true}
	unknown := QobuzTrack{}

	cases := []struct {
		name      string
		requested string
		track     QobuzTrack
		want      string
	}{
		{"hi-res request on CD track drops to lossless", "27", cd, "6"},
		{"24-bit request on CD track drops to lossless", "7", cd, "6"},
		{"192k request on 96k track drops to 24-bit", "27", hires96, "7"},
		{"192k request on 192k track is kept", "27", hires192, "27"},
		{"24-bit request on hi-res track is kept", "7", hires192, "7"},
		{"lossless request is never touched", "6", cd, "6"},
		{"mp3 request is never touched", "5", hires192, "5"},
		{"unknown metadata keeps the request", "27", unknown, "27"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := clampQobuzQuality(c.requested, c.track); got != c.want {
				t.Errorf("clampQobuzQuality(%q) = %q, want %q", c.requested, got, c.want)
			}
		})
	}
}

// hires_streamable alone must count as hi-res: some tracks report the flag
// without the numeric fields, and downgrading those would silently cost
// quality on releases that really do have it.
func TestClampQobuzQualityHiresStreamableOnly(t *testing.T) {
	track := QobuzTrack{HiresStreamable: true}
	if got := clampQobuzQuality("27", track); got != "27" {
		t.Errorf("clampQobuzQuality(27) = %q, want 27 (hires_streamable)", got)
	}
}
