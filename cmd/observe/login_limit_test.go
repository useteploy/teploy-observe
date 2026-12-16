package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/useteploy/teploy-observe/internal/audit"
	"github.com/useteploy/teploy-observe/internal/auth"
)

// Security audit 2026-12 (O-7) and review item 8: the account delay holds
// whatever client IP each attempt claims, grows progressively instead of
// locking the account for the whole window, resets with the window, and
// clears on success.
func TestAccountLoginLimiterProgressiveDelay(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := newAccountLoginLimiter(3, 15*time.Minute)
	l.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if w := l.RetryAfter("Admin"); w != 0 {
			t.Fatalf("delayed (%s) after %d failures, within the free attempts", w, i)
		}
		l.Failed("admin")
	}
	// 3 free failures, then each failure doubles the wait: 1 s, 2 s, 4 s...
	if w := l.RetryAfter(" ADMIN "); w != time.Second {
		t.Fatalf("after the free attempts: wait %s, want 1s (usernames match case-insensitively)", w)
	}
	if l.RetryAfter("other") != 0 {
		t.Fatal("delay leaked to another account")
	}
	now = now.Add(time.Second)
	if l.RetryAfter("admin") != 0 {
		t.Fatal("a mistyping admin must be able to retry after the short delay")
	}
	for i := 0; i < 4; i++ {
		l.Failed("admin")
		w := l.RetryAfter("admin")
		if want := time.Second << (i + 1); w != want {
			t.Fatalf("failure %d: wait %s, want %s", i+4, w, want)
		}
		now = now.Add(w)
	}
	// Guessing stays slow: with the delay doubling from 16 s, a window of
	// attempts every second admits only a handful (16+32+...+256 s).
	admitted := 0
	start := now
	for now.Sub(start) < 15*time.Minute {
		if l.RetryAfter("admin") == 0 {
			admitted++
			l.Failed("admin")
		}
		now = now.Add(time.Second)
	}
	if admitted > 6 {
		t.Fatalf("%d guesses admitted in one window at the cap", admitted)
	}
	if w := l.RetryAfter("admin"); w > 15*time.Minute {
		t.Fatalf("delay %s exceeds the window", w)
	}
	// Quiet for a window: the count resets. Success also clears it.
	now = now.Add(16 * time.Minute)
	if l.RetryAfter("admin") != 0 {
		t.Fatal("delay outlived a quiet window")
	}
	for i := 0; i < 5; i++ {
		l.Failed("admin")
	}
	l.Succeeded("admin")
	if l.RetryAfter("admin") != 0 {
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

type fakeLogin struct{ err error }

func (f *fakeLogin) Login(context.Context, string, string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return "token", nil
}

type nopAudit struct{}

func (nopAudit) Record(context.Context, audit.AuditEvent) error { return nil }

// A store outage during sign-in is not a wrong password: it answers 503 and
// does not count toward the account's delay.
func TestLoginOutageDoesNotCountTowardTheDelay(t *testing.T) {
	l := newAccountLoginLimiter(1, 15*time.Minute)
	svc := &fakeLogin{err: fmt.Errorf("%w: principals: username lookup: dial tcp: refused", auth.ErrAuthUnavailable)}
	h := loginHandler(svc, nopAudit{}, l, nil)
	for i := 0; i < 20; i++ {
		_, err := h(context.Background(), loginInput{Username: "admin", Password: "correct horse"})
		if err == nil {
			t.Fatal("outage must fail the sign-in")
		}
		if got := fmt.Sprint(err); !strings.Contains(got, "temporarily unavailable") {
			t.Fatalf("outage answered %q, want the unavailable error", got)
		}
	}
	if w := l.RetryAfter("admin"); w != 0 {
		t.Fatalf("outage counted toward the delay: wait %s", w)
	}
	svc.err = nil
	if out, err := h(context.Background(), loginInput{Username: "admin", Password: "correct horse"}); err != nil || out.Token == "" {
		t.Fatalf("sign-in after the outage: %v", err)
	}
	// Wrong credentials still count.
	svc.err = errors.New("auth: invalid credentials")
	_, _ = h(context.Background(), loginInput{Username: "admin", Password: "wrong"})
	_, _ = h(context.Background(), loginInput{Username: "admin", Password: "wrong"})
	if l.RetryAfter("admin") == 0 {
		t.Fatal("wrong passwords stopped counting")
	}
}
