package backend

import "testing"

func TestShowDiscNumber(t *testing.T) {
	cases := []struct {
		name             string
		disc, totalDiscs int
		want             bool
	}{
		// Every single-disc album is disc 1. Saying so on all of them is
		// noise, which is the whole reason the count decides this.
		{"disc 1 of 1 is not information", 1, 1, false},
		// But disc 1 OF THREE is, and it is only distinguishable by the count.
		{"disc 1 of 3 is information", 1, 3, true},
		{"disc 2 of 3", 2, 3, true},
		// Unknown count: a disc above the first is unambiguous on its own.
		{"disc 2 of unknown", 2, 0, true},
		{"disc 1 of unknown reads as single", 1, 0, false},
		{"no disc at all", 0, 0, false},
		{"no disc, known multi-disc", 0, 4, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := showDiscNumber(tc.disc, tc.totalDiscs); got != tc.want {
				t.Fatalf("showDiscNumber(%d, %d) = %v, want %v",
					tc.disc, tc.totalDiscs, got, tc.want)
			}
		})
	}
}

func TestBlankDiscLeavesNoDanglingSeparator(t *testing.T) {
	const tmpl = "{disc}-{track}. {artist} - {title}"

	// Single disc: the disc and its trailing "-" both go, or every file in
	// the library would be named "-05. …".
	got := BuildExpectedFilename("Only Money", "A Day To Remember", "You're Welcome",
		"A Day To Remember", "2021-03-05", tmpl, "", "", true, 5, 1, 1, true, "")
	if want := "05. A Day To Remember - Only Money.flac"; got != want {
		t.Fatalf("single disc:\n got %q\nwant %q", got, want)
	}

	// Multi-disc: the disc leads.
	got = BuildExpectedFilename("Only Money", "A Day To Remember", "You're Welcome",
		"A Day To Remember", "2021-03-05", tmpl, "", "", true, 5, 2, 2, true, "")
	if want := "2-05. A Day To Remember - Only Money.flac"; got != want {
		t.Fatalf("multi disc:\n got %q\nwant %q", got, want)
	}

	// No track number either — a loose single. Nothing may be left over.
	got = BuildExpectedFilename("Only Money", "A Day To Remember", "", "",
		"2021-03-05", tmpl, "", "", true, 0, 0, 0, true, "")
	if want := "A Day To Remember - Only Money.flac"; got != want {
		t.Fatalf("no numbering:\n got %q\nwant %q", got, want)
	}
}

func TestDropTokenHandlesEverySeparatorStyle(t *testing.T) {
	for _, tmpl := range []string{
		"{disc}-{track}. {title}",
		"{disc}. {track}. {title}",
		"{disc} - {track} - {title}",
		"{disc} {track} {title}",
	} {
		got := buildFormattedFilenameBase("Title", "Artist", "Album", "Album Artist",
			"2021", tmpl, "", "", "", true, 5, 1, 1, true)
		if got[0] == '-' || got[0] == '.' || got[0] == ' ' {
			t.Fatalf("template %q left a dangling separator: %q", tmpl, got)
		}
		if got == "" {
			t.Fatalf("template %q produced an empty name", tmpl)
		}
	}
}

func TestSidecarsMatchTheAudioFilename(t *testing.T) {
	// A .lrc that does not sit beside its .flac is an orphan the player will
	// never find, so both have to agree about the disc.
	const tmpl = "{disc}-{track}. {artist} - {title}"
	audio := BuildExpectedFilename("Only Money", "ADTR", "You're Welcome", "ADTR",
		"2021", tmpl, "", "", true, 5, 1, 1, true, "")
	lyrics := buildLyricsFilename("Only Money", "ADTR", "You're Welcome", "ADTR",
		"2021", tmpl, "", "", "", "", "", true, 5, 1, 0, 1, true)

	if stem(audio) != stem(lyrics) {
		t.Fatalf("audio %q and lyrics %q disagree", audio, lyrics)
	}
}

func stem(name string) string {
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '.' {
			return name[:i]
		}
	}
	return name
}
