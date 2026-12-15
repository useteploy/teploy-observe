package main

import (
	"testing"
	"time"
)

// Security audit 2026-12 (O-7): the account budget holds whatever client IP
// each attempt claims, resets with the window, and clears on success.
func TestAccountLoginLimiter(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := newAccountLoginLimiter(3, 15*time.Minute)
	l.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if l.Locked("Admin") {
			t.Fatalf("locked after %d failures", i)
		}
		l.Failed("admin")
	}
	if !l.Locked(" ADMIN ") {
		t.Fatal("not locked after 3 failures (usernames must match case-insensitively)")
	}
	if l.Locked("other") {
		t.Fatal("lockout leaked to another account")
	}
	now = now.Add(15 * time.Minute)
	if l.Locked("admin") {
		t.Fatal("lockout outlived its window")
	}
	l.Failed("admin")
	l.Failed("admin")
	l.Succeeded("admin")
	l.Failed("admin")
	l.Failed("admin")
	if l.Locked("admin") {
		t.Fatal("success did not clear the count")
	}
}

func TestAccountLoginLimiterIsBounded(t *testing.T) {
	l := newAccountLoginLimiter(3, time.Minute)
	l.maxTracked = 100
	for i := 0; i < 5000; i++ {
		l.Failed(string(rune('a'+i%26)) + time.Duration(i).String())
	}
	if len(l.entries) > 100 {
		t.Fatalf("tracked %d usernames", len(l.entries))
	}
}
