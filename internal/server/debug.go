package server

import (
	"log"
	"os"
	"strings"
)

// Debug logging is compiled in only by `make DEBUG=1` (the "debug" build tag). In a normal
// build debugLog is the constant false, so the compiler drops every dlog call and every
// `if debugLog` block: they cost nothing, not even formatting. The lines go to the same
// log as everything else (~/Library/Application Support/tailreach/tailreach.log), marked "·".
func dlog(format string, args ...any) {
	if debugLog {
		log.Printf("· "+format, args...)
	}
}

// DebugBuild reports whether this is a `make DEBUG=1` build.
func DebugBuild() bool { return debugLog }

// debugOff reports whether a debug build was started with one of its stream features
// switched off, to compare runs: TAILREACH_OFF=pace,hold,startrate,modes,twcc (comma-separated).
// Set it for the login item with `launchctl setenv TAILREACH_OFF pace` and restart it.
// Always false in a normal build.
func debugOff(feature string) bool {
	if !debugLog {
		return false
	}
	for _, f := range strings.Split(os.Getenv("TAILREACH_OFF"), ",") {
		if strings.TrimSpace(f) == feature {
			return true
		}
	}
	return false
}
