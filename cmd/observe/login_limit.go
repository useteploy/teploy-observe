package main

import (
	"strings"
	"sync"
	"time"
)

// accountLoginLimiter counts failed logins per username, independent of the
// client IP (security audit 2026-12, O-7). The per-IP login limiter is only
// as good as the client IP, and a caller that can choose its IP - a spoofed
// X-Forwarded-For from a trusted range, or simply many addresses - gets a
// fresh 10/min budget per address. Past maxFailures within window, the
// account refuses password attempts (without running bcrypt) until the
// window ends. A successful login clears the count.
//
// This is a lockout, so it trades availability for the account against
// guessing: someone hammering the admin username locks the admin out of
// password login for up to window. OIDC sign-in is unaffected.
type accountLoginLimiter struct {
	mu          sync.Mutex
	maxFailures int
	window      time.Duration
	maxTracked  int
	now         func() time.Time
	entries     map[string]*accountFailures
}

type accountFailures struct {
	start time.Time
	fails int
}

func newAccountLoginLimiter(maxFailures int, window time.Duration) *accountLoginLimiter {
	return &accountLoginLimiter{
		maxFailures: maxFailures,
		window:      window,
		maxTracked:  10000,
		now:         time.Now,
		entries:     map[string]*accountFailures{},
	}
}

func accountKey(username string) string { return strings.ToLower(strings.TrimSpace(username)) }

// Locked reports whether username has exhausted its failure budget.
func (l *accountLoginLimiter) Locked(username string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[accountKey(username)]
	if e == nil || l.now().Sub(e.start) >= l.window {
		return false
	}
	return e.fails >= l.maxFailures
}

// Failed records a failed attempt for username.
func (l *accountLoginLimiter) Failed(username string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	k := accountKey(username)
	e := l.entries[k]
	if e == nil || now.Sub(e.start) >= l.window {
		if e == nil && len(l.entries) >= l.maxTracked {
			for key, v := range l.entries {
				if now.Sub(v.start) >= l.window {
					delete(l.entries, key)
				}
			}
			if len(l.entries) >= l.maxTracked {
				// A username sweep filled the table: forget it rather than
				// grow. Real usernames are a handful; this only resets
				// counters an attacker was spreading thin anyway.
				l.entries = map[string]*accountFailures{}
			}
		}
		e = &accountFailures{start: now}
		l.entries[k] = e
	}
	e.fails++
}

// Succeeded clears username's failures.
func (l *accountLoginLimiter) Succeeded(username string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, accountKey(username))
}
