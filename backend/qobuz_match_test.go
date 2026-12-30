package backend

import "testing"

func qt(title, version, artist, album string, dur int, isrc string) QobuzTrack {
	t := QobuzTrack{Title: title, Version: version, Duration: dur, ISRC: isrc, MaximumBitDepth: 16}
	t.Performer.Name = artist
	t.Album.Title = album
	t.Album.Artist.Name = artist
	return t
}

// The cases below are the ones measured in the owner's library on 2026-11-03
// (Spotify duration vs file duration, whole seconds).

func TestQobuzISRCQueryOnlyAcceptsTheRequestedISRC(t *testing.T) {
	// A full-text ISRC search returning the studio track for a live ISRC must
	// not count as finding it — that was the first half of the bug.
	studio := qt("Calling All Skeletons", "", "Alkaline Trio", "Agony & Irony", 200, "USSM10801241")
	if got := pickQobuzISRCMatch([]QobuzTrack{studio}, "TCADQ1867704", "", "", ""); got != nil {
		t.Fatalf("picked %s for a different ISRC", got.ISRC)
	}
	live := qt("Calling All Skeletons", "Live", "Alkaline Trio", "Agony & Irony (Past Live)", 217, "TCADQ1867704")
	got := pickQobuzISRCMatch([]QobuzTrack{studio, live}, "tc-adq-18-67704", "", "", "")
	if got == nil || got.ISRC != "TCADQ1867704" {
		t.Fatalf("want the live track by ISRC (hyphens/case ignored), got %+v", got)
	}
}

func TestQobuzISRCMatchPrefersHiResAmongReleases(t *testing.T) {
	a := qt("Help Me", "Live", "Alkaline Trio", "Compilation", 224, "TCADQ1867705")
	b := a
	b.MaximumBitDepth, b.Hires = 24, true
	got := pickQobuzISRCMatch([]QobuzTrack{a, b}, "TCADQ1867705", "", "", "")
	if got == nil || got.MaximumBitDepth != 24 {
		t.Fatalf("want the 24-bit release, got %+v", got)
	}
}

func TestQobuzTextMatchRejectsStudioTakeForLiveTrack(t *testing.T) {
	// Spotify asks for the live track; Qobuz only has the studio one.
	studio := qt("Burn", "", "Alkaline Trio", "Crimson", 245, "USVR10500003")
	// Duration unknown (0) so the title/variant rules alone must refuse it.
	if got := pickQobuzTextMatch([]QobuzTrack{studio}, "Burn (Live)", "Alkaline Trio", "Crimson (Past Live)", 0); got != nil {
		t.Fatalf("studio take accepted for a live request: %+v", got)
	}
}

func TestQobuzTextMatchRejectsLiveTakeForStudioTrack(t *testing.T) {
	// The other direction, also in the library: the 2000 studio album held the
	// live takes. Qobuz puts "Live" in Version, not Title, so comparing titles
	// alone saw "Keep 'Em Coming" == "Keep 'Em Coming".
	live := qt("Keep 'Em Coming", "Live", "Alkaline Trio", "Maybe I'll Catch Fire (Past Live)", 278, "TCADQ1867801")
	if got := pickQobuzTextMatch([]QobuzTrack{live}, "Keep 'Em Coming", "Alkaline Trio", "Maybe I'll Catch Fire", 0); got != nil {
		t.Fatalf("live take accepted for a studio request: %+v", got)
	}
}

func TestQobuzTextMatchRejectsVariantOnPlainCompilation(t *testing.T) {
	// A greatest-hits album names no variant, so only the title/Version
	// comparison can tell the live take from the studio one — both ways.
	live := qt("Stupid Kid", "Live", "Alkaline Trio", "Greatest Hits", 0, "X")
	if pickQobuzTextMatch([]QobuzTrack{live}, "Stupid Kid", "Alkaline Trio", "Greatest Hits", 0) != nil {
		t.Fatal("live take accepted for the studio track")
	}
	studio := qt("Stupid Kid", "", "Alkaline Trio", "Greatest Hits", 0, "X")
	if pickQobuzTextMatch([]QobuzTrack{studio}, "Stupid Kid - Live", "Alkaline Trio", "Greatest Hits", 0) != nil {
		t.Fatal("studio take accepted for the live track")
	}
}

func TestQobuzTextMatchRejectsOriginalForReRecording(t *testing.T) {
	// "Goddamnit (Redux)" track titles carry no marker; the album does.
	orig := qt("Cop", "", "Alkaline Trio", "Goddamnit!", 161, "USAS19800002")
	if got := pickQobuzTextMatch([]QobuzTrack{orig}, "Cop", "Alkaline Trio", "Goddamnit (Redux)", 0); got != nil {
		t.Fatalf("1998 original accepted for the Redux re-recording: %+v", got)
	}
}

func TestQobuzTextMatchRejectsWrongDuration(t *testing.T) {
	// Same title, artist and album words, but 9 s off: a different take.
	c := qt("San Francisco", "", "Alkaline Trio", "Goddamnit (Redux)", 223, "X")
	if got := pickQobuzTextMatch([]QobuzTrack{c}, "San Francisco", "Alkaline Trio", "Goddamnit (Redux)", 232); got != nil {
		t.Fatalf("9 s mismatch accepted: %+v", got)
	}
}

func TestQobuzTextMatchAcceptsSameRecordingUnderAnotherISRC(t *testing.T) {
	// What the fallback is for: the recording itself, released with a
	// different ISRC (different release or territory).
	c := qt("Help Me", "Live", "Alkaline Trio", "Agony & Irony (Past Live)", 225, "OTHERISRC001")
	got := pickQobuzTextMatch([]QobuzTrack{c}, "Help Me (Live)", "Alkaline Trio", "Agony & Irony (Past Live)", 224)
	if got == nil {
		t.Fatal("same recording rejected")
	}
}

func TestQobuzTextMatchVersionWordsAreNotADifferentSong(t *testing.T) {
	c := qt("Down", "2016 Remaster", "Blink-182", "Blink-182", 183, "X")
	if pickQobuzTextMatch([]QobuzTrack{c}, "Down - Single Version", "blink‐182", "Blink-182", 183) == nil {
		t.Fatal("version-only difference rejected (and the U+2010 hyphen must fold)")
	}
	other := qt("Anthem Part Two", "", "Blink-182", "Take Off Your Pants and Jacket", 0, "X")
	if pickQobuzTextMatch([]QobuzTrack{other}, "Anthem", "Blink-182", "Enema of the State", 0) != nil {
		t.Fatal("\"Anthem Part Two\" accepted for \"Anthem\"")
	}
	// Bracketed, the cores match ("Anthem"); the leftover words decide.
	bracketed := qt("Anthem (Part Two)", "", "Blink-182", "Take Off Your Pants and Jacket", 0, "X")
	if pickQobuzTextMatch([]QobuzTrack{bracketed}, "Anthem", "Blink-182", "Enema of the State", 0) != nil {
		t.Fatal("\"Anthem (Part Two)\" accepted for \"Anthem\"")
	}
}

func TestQobuzTextMatchArtistRules(t *testing.T) {
	solo := qt("Calling All Skeletons", "", "Matt Skiba", "Agony & Irony", 200, "X")
	if pickQobuzTextMatch([]QobuzTrack{solo}, "Calling All Skeletons", "Alkaline Trio", "Agony & Irony", 200) != nil {
		t.Fatal("different artist accepted")
	}
	tribute := qt("Calling All Skeletons", "", "Alkaline Trio Tribute Band", "A Tribute", 200, "X")
	if pickQobuzTextMatch([]QobuzTrack{tribute}, "Calling All Skeletons", "Alkaline Trio", "Agony & Irony", 200) != nil {
		t.Fatal("tribute act accepted")
	}
	// Only ";" separates artists; the primary one must be credited.
	collab := qt("Song", "", "Simple Plan", "Album", 0, "X")
	if pickQobuzTextMatch([]QobuzTrack{collab}, "Song", "Simple Plan; State Champs", "Album", 0) == nil {
		t.Fatal("primary artist of a ';' list not matched")
	}
	comma := qt("Song", "", "Chunk! No, Captain Chunk!", "Album", 0, "X")
	if pickQobuzTextMatch([]QobuzTrack{comma}, "Song", "Chunk! No, Captain Chunk!", "Album", 0) == nil {
		t.Fatal("artist name containing a comma not matched")
	}
	if pickQobuzTextMatch([]QobuzTrack{collab}, "Song", "", "Album", 0) != nil {
		t.Fatal("no artist to verify against, yet a match was accepted")
	}
}

func TestQobuzTextMatchPicksBestOfSeveralValid(t *testing.T) {
	compilation := qt("Help Me", "Live", "Alkaline Trio", "Live Collection", 224, "A")
	album := qt("Help Me", "Live", "Alkaline Trio", "Agony & Irony (Past Live)", 224, "B")
	studio := qt("Help Me", "", "Alkaline Trio", "Agony & Irony", 230, "C")
	got := pickQobuzTextMatch([]QobuzTrack{studio, compilation, album}, "Help Me (Live)", "Alkaline Trio", "Agony & Irony (Past Live)", 224)
	if got == nil || got.ISRC != "B" {
		t.Fatalf("want the matching album's live track, got %+v", got)
	}
}

// Qobuz search results for "Given Up" and its neighbours, 2026-12-30.
func TestUncensoredTwin(t *testing.T) {
	expl := func(q QobuzTrack) QobuzTrack { q.ParentalWarning = true; return q }
	lp := "Linkin Park"
	clean := qt("Given Up", "", lp, "Minutes to Midnight ", 189, "USWB11201149")
	hires := expl(qt("Given Up", "", lp, "Minutes to Midnight", 189, "USWB11201137"))
	hires.MaximumBitDepth, hires.Hires = 24, true
	cd := expl(qt("Given Up", "Album Version", lp, "Minutes to Midnight", 189, "USWB10701211"))
	live := expl(qt("Given Up ", "Live from Taipei, 2009", lp, "Minutes to Midnight Live Around the World", 189, "USWB11201352"))
	liveSameAlbum := expl(qt("Given Up", "Live", lp, "Minutes to Midnight", 189, "X1"))
	compilation := expl(qt("Given Up", "", lp, "Studio Collection 2000-2012", 189, "USWB11201137"))
	longer := expl(qt("Given Up", "", lp, "Minutes to Midnight", 195, "X2"))
	otherArtist := expl(qt("Given Up", "", "Tribute Band", "Minutes to Midnight", 189, "X3"))
	otherSong := expl(qt("Bleed It Out", "", lp, "Minutes to Midnight", 189, "X4"))

	got := pickUncensoredTwin(clean, []QobuzTrack{clean, live, liveSameAlbum, compilation, longer, otherArtist, otherSong, cd, hires})
	if got == nil || got.ISRC != "USWB11201137" || got.Album.Title != "Minutes to Midnight" {
		t.Fatalf("want the hi-res explicit album track, got %+v", got)
	}
	for name, c := range map[string]QobuzTrack{"live album": live, "live take": liveSameAlbum, "compilation": compilation, "other length": longer, "other artist": otherArtist, "other song": otherSong, "unlabelled": clean} {
		if got := pickUncensoredTwin(clean, []QobuzTrack{c}); got != nil {
			t.Errorf("%s accepted as the explicit copy: %+v", name, got)
		}
	}
	if got := pickUncensoredTwin(cd, []QobuzTrack{hires}); got != nil {
		t.Errorf("an explicit track was swapped for %+v", got)
	}
}
