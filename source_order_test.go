package main

import (
	"reflect"
	"testing"
)

// The quality badge's source must lead (that's the quality the user was
// shown, and it needs no probe), but it must not be the only attempt — a
// source that can't deliver the track used to sink the whole download while
// another source had it.
func TestBuildSourceOrder(t *testing.T) {
	full := []string{"tidal", "qobuz", "amazon"}
	cases := []struct {
		name      string
		preferred string
		order     []string
		want      []string
	}{
		{"preferred leads and is not repeated", "qobuz", full, []string{"qobuz", "tidal", "amazon"}},
		{"preferred already first stays first", "tidal", full, []string{"tidal", "qobuz", "amazon"}},
		{"preferred last moves to front", "amazon", full, []string{"amazon", "tidal", "qobuz"}},
		{"no preference keeps configured order", "", full, full},
		{"case-insensitive de-duplication", "QOBUZ", full, []string{"QOBUZ", "tidal", "amazon"}},
		{"preference outside the configured order still leads", "amazon", []string{"tidal", "qobuz"}, []string{"amazon", "tidal", "qobuz"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := buildSourceOrder(c.preferred, c.order)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("buildSourceOrder(%q, %v) = %v, want %v", c.preferred, c.order, got, c.want)
			}
		})
	}
}

// The dropdown pins; the quality badge only prefers. Confusing the two is
// what made a badge-sourced track fail outright instead of falling back.
func TestIsExplicitSourcePin(t *testing.T) {
	cases := []struct {
		name       string
		service    string
		isrc       string
		downloader string
		want       bool
	}{
		{"dropdown pinned to a service", "", "USMC19959122", "qobuz", true},
		{"qobuz-native search result is always pinned", "qobuz", "qobuz_12345", "auto", true},
		{"badge-stamped source under auto is only a preference", "qobuz", "USMC19959122", "auto", false},
		{"auto with no badge is not a pin", "", "USMC19959122", "auto", false},
		{"dropdown pin wins even with a badge stamp", "", "", "tidal", true},
		{"uppercase qobuz pseudo-ISRC still pins", "qobuz", "QOBUZ_999", "auto", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isExplicitSourcePin(c.service, c.isrc, c.downloader); got != c.want {
				t.Errorf("isExplicitSourcePin(%q,%q,%q) = %v, want %v", c.service, c.isrc, c.downloader, got, c.want)
			}
		})
	}
}

// Every configured source must remain reachable — dropping one would make a
// track look unavailable when it isn't.
func TestBuildSourceOrderKeepsEverySource(t *testing.T) {
	full := []string{"tidal", "qobuz", "amazon"}
	for _, preferred := range []string{"", "tidal", "qobuz", "amazon"} {
		got := buildSourceOrder(preferred, full)
		seen := map[string]bool{}
		for _, s := range got {
			if seen[s] {
				t.Errorf("preferred=%q: %q attempted twice", preferred, s)
			}
			seen[s] = true
		}
		for _, s := range full {
			if !seen[s] {
				t.Errorf("preferred=%q: %q never attempted (order %v)", preferred, s, got)
			}
		}
	}
}
