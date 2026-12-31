//go:build !windows

package main

import "time"

// someoneAtPC is not known here; the window's own focus and input decide.
func someoneAtPC(time.Duration) bool { return false }
