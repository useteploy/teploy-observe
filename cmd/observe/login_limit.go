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
// attempt; 0 means it may try now. Informational: Begin is the gate.
func (l *accountLoginLimiter) RetryAfter(username string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.waitLocked(l.entries[accountKey(username)], l.now())
}

func (l *accountLoginLimiter) waitLocked(e *accountFailures, now time.Time) time.Duration {
	if e == nil || now.Sub(e.last) >= l.window {
		return 0
	}
	if wait := e.last.Add(l.delayAfter(e.fails)).Sub(now); wait > 0 {
		return wait
	}
	return 0
}

// loginCharge is an attempt charged by Begin, for Refund.
type loginCharge struct {
	key       string
	prevFails int
	prevLast  time.Time
	fails     int // the count this charge produced
}

// Begin is the gate for a password attempt. If username must still wait,
// it returns the wait and charges nothing. Otherwise it charges the attempt
// as a failure - in the same critical section, BEFORE the password is
// checked - so concurrent attempts see it at once: when a delay expires,
// exactly one of them goes through (review of the 2026-12 fixes, round 2,
// item 2). A successful sign-in then clears the count (Succeeded); an
// attempt that failed for a reason other than the credentials is handed
// back with Refund.
func (l *accountLoginLimiter) Begin(username string) (time.Duration, loginCharge) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	k := accountKey(username)
	e := l.entries[k]
	if wait := l.waitLocked(e, now); wait > 0 {
		return wait, loginCharge{}
	}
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
	c := loginCharge{key: k, prevFails: e.fails, prevLast: e.last}
	e.fails++
	e.last = now
	c.fails = e.fails
	return 0, c
}

// Refund hands back a charge whose attempt failed for a reason other than
// the credentials (the store was unavailable). If nothing was charged since,
// the previous state is restored exactly; otherwise one failure is removed.
func (l *accountLoginLimiter) Refund(c loginCharge) {
	if c.key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[c.key]
	if e == nil {
		return
	}
	if e.fails == c.fails {
		e.fails, e.last = c.prevFails, c.prevLast
	} else if e.fails > 0 {
		e.fails--
	}
	if e.fails == 0 {
		delete(l.entries, c.key)
	}
}

// Failed records a failed attempt for username outside Begin (tests and
// callers that check credentials some other way).
func (l *accountLoginLimiter) Failed(username string) {
	if wait, _ := l.Begin(username); wait > 0 {
		l.mu.Lock()
		if e := l.entries[accountKey(username)]; e != nil {
			e.fails++
			e.last = l.now()
		}
		l.mu.Unlock()
	}
}

// Succeeded clears username's failures.
func (l *accountLoginLimiter) Succeeded(username string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, accountKey(username))
}
