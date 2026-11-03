package backend

import "testing"

// Found in the 2026-11-03 test run: Tidal named single-disc tracks
// "1-01. Keep 'Em Coming (Live).flac". Every source must name a file the way
// the existence check expects it, with {disc} only on multi-disc releases.
func TestSourceFilenamesFollowTheDiscRule(t *testing.T) {
	const tpl = "{disc}-{track}. {title}"
	cases := []struct {
		name                  string
		disc, totalDiscs, trk int
		want                  string
	}{
		{"single-disc album", 1, 1, 1, "01. Keep 'Em Coming (Live).flac"},
		{"disc count unknown, disc 1", 1, 0, 3, "03. Keep 'Em Coming (Live).flac"},
		{"disc 1 of 2", 1, 2, 1, "1-01. Keep 'Em Coming (Live).flac"},
		{"disc 2 of 2", 2, 2, 4, "2-04. Keep 'Em Coming (Live).flac"},
		{"disc count unknown, disc 2", 2, 0, 4, "2-04. Keep 'Em Coming (Live).flac"},
	}
	for _, c := range cases {
		for name, build := range map[string]func() string{
			"tidal": func() string {
				return buildTidalFilename("Keep 'Em Coming (Live)", "Alkaline Trio", "Album", "Alkaline Trio", "2018-05-24", c.trk, c.disc, c.totalDiscs, tpl, false, c.trk, true, "ISRC")
			},
			"qobuz": func() string {
				return buildQobuzFilename("Keep 'Em Coming (Live)", "Alkaline Trio", "Album", "Alkaline Trio", "2018-05-24", c.trk, c.disc, c.totalDiscs, tpl, false, c.trk, true, "ISRC")
			},
		} {
			got := build()
			if got != c.want {
				t.Errorf("%s / %s: got %q, want %q", name, c.name, got, c.want)
			}
			expected := BuildExpectedFilename("Keep 'Em Coming (Live)", "Alkaline Trio", "Album", "Alkaline Trio", "2018-05-24", tpl, "", "", false, c.trk, c.disc, c.totalDiscs, true, "ISRC")
			if got != expected {
				t.Errorf("%s / %s: source names %q but the existence check expects %q", name, c.name, got, expected)
			}
		}
	}
}
