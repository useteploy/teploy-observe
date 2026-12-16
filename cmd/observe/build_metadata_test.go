package main

import (
	"runtime/debug"
	"strings"
	"testing"
)

// Security audit 2026-12 (O-1): /healthz must name the commit that is
// running. A release build's ldflags value always wins; a plain build falls
// back to the VCS stamp Go records in the binary, shortened and marked when
// the tree is dirty; with no stamp at all the default is kept.
func TestReportedCommit(t *testing.T) {
	old := commit
	t.Cleanup(func() { commit = old })

	commit = "3bbb1eaa5a61b61894352a8e7ce029930716e9a5"
	if got := reportedCommit(); got != commit {
		t.Fatalf("ldflags commit = %q, want it verbatim", got)
	}

	commit = "unknown"
	got := reportedCommit()
	rev, modified := "", false
	info, _ := debug.ReadBuildInfo()
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if rev == "" {
		// Built without VCS info (a tarball or CI checkout): the default.
		if got != "unknown" {
			t.Fatalf("no VCS stamp, got %q, want unknown", got)
		}
		return
	}
	want := rev
	if len(want) > 12 {
		want = want[:12]
	}
	if modified {
		want += "-dirty"
	}
	if got != want {
		t.Fatalf("reportedCommit = %q, want %q (revision %q, modified %v)", got, want, rev, modified)
	}
	if base := strings.TrimSuffix(got, "-dirty"); len(base) != 12 {
		t.Fatalf("VCS fallback should be the 12-character revision, got %q", got)
	}
}
