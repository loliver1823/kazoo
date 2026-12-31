package main

import (
	"testing"
	"time"
)

func TestSomeoneAtPC(t *testing.T) {
	if someoneAtPC(-time.Millisecond) {
		t.Error("someone was there less than no time ago")
	}
	for state, quiet := range map[int32]bool{0: false, 1: true, 2: true, 3: true, 4: true, 5: false, 6: false, 7: false} {
		if quietState(state) != quiet {
			t.Errorf("state %d: quiet = %v", state, !quiet)
		}
	}
}
