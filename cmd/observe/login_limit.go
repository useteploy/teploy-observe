package main

import (
	"strings"
	"sync"
	"time"
)

// accountLoginLimiter slows password guessing per username, independent of
// the client IP (security audit 2026-12, O-7). The per-IP login limiter is
// only as good as the client IP, and a caller that can choose its IP - a
// spoofed X-Forwarded-For from a trusted range, or simply many addresses -
// gets a fresh 10/min budget per address.
//
// Progressive delay rather than a hard lockout (review of the 2026-12
// fixes, item 8): the first freeAttempts failures cost nothing; after that
// each failure makes the account wait before the next attempt - 1 s, then
// 2 s, 4 s, ... capped at window. Attempts made while waiting are refused
// without running bcrypt and are not counted. An attacker hammering the
// admin username gets about a dozen guesses per window, while the admin who
// mistypes a few times waits seconds, not the whole window. The count
// resets after window without a failure, and on a successful login. Only
// wrong credentials count: a store outage is not the user's failure.
type accountLoginLimiter struct {
	mu           sync.Mutex
	freeAttempts int
	window       time.Duration
	maxTracked   int
	now          func() time.Time
	entries      map[string]*accountFailures
}

type accountFailures struct {
	last  time.Time
	fails int
}

func newAccountLoginLimiter(freeAttempts int, window time.Duration) *accountLoginLimiter {
	return &accountLoginLimiter{
		freeAttempts: freeAttempts,
		window:       window,
		maxTracked:   10000,
		now:          time.Now,
		entries:      map[string]*accountFailures{},
	}
}

func accountKey(username string) string { return strings.ToLower(strings.TrimSpace(username)) }

// delayAfter is the wait imposed after the given number of failures.
func (l *accountLoginLimiter) delayAfter(fails int) time.Duration {
	over := fails - l.freeAttempts
	if over < 0 {
		return 0
	}
	if over > 30 {
		return l.window
	}
	if d := time.Second << over; d < l.window {
		return d
	}
	return l.window
}

// RetryAfter reports how long username must wait before its next password
// attempt; 0 means it may try now.
func (l *accountLoginLimiter) RetryAfter(username string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e := l.entries[accountKey(username)]
	if e == nil || now.Sub(e.last) >= l.window {
		return 0
	}
	if wait := e.last.Add(l.delayAfter(e.fails)).Sub(now); wait > 0 {
		return wait
	}
	return 0
}

// Failed records a failed attempt (wrong credentials) for username.
func (l *accountLoginLimiter) Failed(username string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	k := accountKey(username)
	e := l.entries[k]
	if e == nil || now.Sub(e.last) >= l.window {
		if e == nil && len(l.entries) >= l.maxTracked {
			for key, v := range l.entries {
				if now.Sub(v.last) >= l.window {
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
		e = &accountFailures{}
		l.entries[k] = e
	}
	e.fails++
	e.last = now
}

// Succeeded clears username's failures.
func (l *accountLoginLimiter) Succeeded(username string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, accountKey(username))
}
