package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type slowWrongLogin struct{ calls atomic.Int64 }

func (s *slowWrongLogin) Login(context.Context, string, string) (string, error) {
	s.calls.Add(1)
	time.Sleep(30 * time.Millisecond) // bcrypt
	return "", errors.New("auth: invalid credentials")
}

// Re-review of the 2026-12 fixes, item 2: the delay check and the failure
// charge happen in one critical section before the password check, so when
// a delay expires only ONE of many concurrent guesses runs bcrypt - not all
// of them.
func TestConcurrentGuessesGetOneAttemptPerOpening(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	var mu sync.Mutex
	l := newAccountLoginLimiter(3, 15*time.Minute)
	l.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	svc := &slowWrongLogin{}
	h := loginHandler(svc, nopAudit{}, l, nil)
	guess := func() { _, _ = h(context.Background(), loginInput{Username: "admin", Password: "guess"}) }

	burst := func() int64 {
		before := svc.calls.Load()
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); guess() }()
		}
		wg.Wait()
		return svc.calls.Load() - before
	}
	if got := burst(); got != 3 {
		t.Fatalf("first burst ran bcrypt %d times, want the 3 free attempts", got)
	}
	for opening := 0; opening < 3; opening++ {
		mu.Lock()
		now = now.Add(time.Hour / 4 / 2) // well past any delay, inside the window
		mu.Unlock()
		if got := burst(); got != 1 {
			t.Fatalf("opening %d: %d concurrent guesses ran bcrypt, want 1", opening, got)
		}
	}
}
