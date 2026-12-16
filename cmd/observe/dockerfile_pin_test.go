package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Security audit 2026-12 (B-1) and review item 10: both images run on the
// same Alpine base, pinned by digest to a named point release, and the
// from-source builder is the exact Go release go.mod's toolchain line names.
func TestDockerfileBaseImagePins(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	alpine := regexp.MustCompile(`(?m)^FROM (alpine:[^\s]+)`)
	pinned := regexp.MustCompile(`^alpine:3\.\d+\.\d+@sha256:[0-9a-f]{64}$`)
	var bases []string
	for _, p := range []string{"../../Dockerfile", "../../Dockerfile.goreleaser"} {
		m := alpine.FindAllStringSubmatch(read(p), -1)
		if len(m) != 1 {
			t.Fatalf("%s: %d alpine FROM lines, want 1", p, len(m))
		}
		if !pinned.MatchString(m[0][1]) {
			t.Fatalf("%s: %q is not a point release pinned by digest", p, m[0][1])
		}
		bases = append(bases, m[0][1])
	}
	if bases[0] != bases[1] {
		t.Fatalf("runtime bases differ: %s vs %s", bases[0], bases[1])
	}

	tc := regexp.MustCompile(`(?m)^toolchain go(\S+)$`).FindStringSubmatch(read("../../go.mod"))
	if tc == nil {
		t.Fatal("go.mod has no toolchain line")
	}
	builder := regexp.MustCompile(`(?m)^FROM (golang:\S+) AS builder`).FindStringSubmatch(read("../../Dockerfile"))
	if builder == nil || !strings.HasPrefix(builder[1], "golang:"+tc[1]+"-alpine@sha256:") {
		t.Fatalf("builder %v does not pin go%s by digest", builder, tc[1])
	}
}
