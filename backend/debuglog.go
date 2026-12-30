package backend

import (
	"fmt"
	"os"
)

// Verbose download/API tracing is off by default so production runs don't
// spam stdout (some traces include request URLs). Set KAZOO_DEBUG=1 to
// re-enable the full firehose when troubleshooting.
var debugEnabled = os.Getenv("KAZOO_DEBUG") == "1"

func Dbgln(args ...any) {
	if debugEnabled {
		fmt.Println(args...)
	}
}

func Dbgf(format string, args ...any) {
	if debugEnabled {
		fmt.Printf(format, args...)
	}
}

// Notef records the few events that explain a waiting queue, such as a check
// that was accepted or a pass that was refused, in a home server's journal.
// Never pass it a URL or anything a session consists of.
func Notef(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}
