package authguard

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/useteploy/teploy-observe/internal/auth"
)

type fakeInner struct {
	calls atomic.Int64
	good  map[string]auth.ValidatedKey
	err   error
}

func (f *fakeInner) ValidateAPIKey(_ context.Context, key string) (auth.ValidatedKey, error) {
	f.calls.Add(1)
	if f.err != nil {
		return auth.ValidatedKey{}, f.err
	}
	if v, ok := f.good[key]; ok {
		return v, nil
	}
	return auth.ValidatedKey{}, errors.New("auth: invalid api key")
}

func TestNegativeCacheCollapsesRepeatedBadKeys(t *testing.T) {
	in := &fakeInner{good: map[string]auth.ValidatedKey{"good": {SiteID: "s"}}}
	now := time.Unix(1000, 0)
	g := New(in, Config{FailuresPerMinute: -1, Now: func() time.Time { return now }})
	for i := 0; i < 100; i++ {
		if _, err := g.Validate(context.Background(), "bad", "1.1.1.1"); err == nil {
			t.Fatal("bad key accepted")
		}
	}
	if in.calls.Load() != 1 {
		t.Fatalf("store hit %d times for one bad key, want 1", in.calls.Load())
	}
	now = now.Add(31 * time.Second)
	_, _ = g.Validate(context.Background(), "bad", "1.1.1.1")
	if in.calls.Load() != 2 {
		t.Fatalf("expired entry must re-check the store, calls=%d", in.calls.Load())
	}
}

func TestSuccessesAreNeverCached(t *testing.T) {
	in := &fakeInner{good: map[string]auth.ValidatedKey{"good": {SiteID: "s"}}}
	g := New(in, Config{})
	for i := 0; i < 5; i++ {
		if v, err := g.Validate(context.Background(), "good", "2.2.2.2"); err != nil || v.SiteID != "s" {
			t.Fatalf("good key: %v %v", v, err)
		}
	}
	if in.calls.Load() != 5 {
		t.Fatalf("successes must hit the store every time, calls=%d", in.calls.Load())
	}
	// Revocation takes effect at once: the key now fails and is then cached.
	delete(in.good, "good")
	if _, err := g.Validate(context.Background(), "good", "2.2.2.2"); err == nil {
		t.Fatal("revoked key accepted")
	}
}

func TestOutageIsNotCachedOrCounted(t *testing.T) {
	in := &fakeInner{err: fmt.Errorf("%w: down", auth.ErrAuthUnavailable)}
	g := New(in, Config{FailuresPerMinute: 3})
	for i := 0; i < 20; i++ {
		_, err := g.Validate(context.Background(), "k", "3.3.3.3")
		if !errors.Is(err, auth.ErrAuthUnavailable) {
			t.Fatalf("got %v", err)
		}
	}
	if in.calls.Load() != 20 {
		t.Fatalf("outage cached: calls=%d", in.calls.Load())
	}
}

func TestPerIPFailureLimiterBlocksBeforeStore(t *testing.T) {
	in := &fakeInner{good: map[string]auth.ValidatedKey{"good": {SiteID: "s"}}}
	now := time.Unix(5000, 0)
	g := New(in, Config{FailuresPerMinute: 60, GlobalFailuresPerSecond: -1, Now: func() time.Time { return now }})
	for i := 0; i < 60; i++ {
		_, _ = g.Validate(context.Background(), fmt.Sprintf("random-%d", i), "9.9.9.9")
	}
	before := in.calls.Load()
	if before != 60 {
		t.Fatalf("calls=%d", before)
	}
	for i := 0; i < 50; i++ {
		if _, err := g.Validate(context.Background(), fmt.Sprintf("more-%d", i), "9.9.9.9"); !errors.Is(err, ErrTooManyAttempts) {
			t.Fatalf("expected ErrTooManyAttempts, got %v", err)
		}
	}
	if in.calls.Load() != before {
		t.Fatal("blocked IP still reached the store")
	}
	// Another IP is unaffected, and the window resets.
	if _, err := g.Validate(context.Background(), "good", "8.8.8.8"); err != nil {
		t.Fatalf("other IP: %v", err)
	}
	now = now.Add(61 * time.Second)
	if _, err := g.Validate(context.Background(), "good", "9.9.9.9"); err != nil {
		t.Fatalf("window reset: %v", err)
	}
	if g.Stats().IPBlocked != 50 {
		t.Fatalf("stats: %+v", g.Stats())
	}
}

func TestCachesAreBounded(t *testing.T) {
	in := &fakeInner{}
	g := New(in, Config{NegativeMax: 100, TrackedIPs: 50, FailuresPerMinute: 1000})
	for i := 0; i < 5000; i++ {
		_, _ = g.Validate(context.Background(), fmt.Sprintf("k%d", i), fmt.Sprintf("10.0.%d.%d", i/250, i%250))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.neg) > 100 || len(g.ips) > 50 {
		t.Fatalf("unbounded: neg=%d ips=%d", len(g.neg), len(g.ips))
	}
}

// Security audit 2026-12 (O-2): a random-key flood spread over many source
// addresses gets past the per-IP limiter, so the instance-wide failure budget
// caps store lookups for unknown keys - while a key that validated recently
// keeps working (and is still checked against the store every time).
func TestGlobalFailureBudgetShedsUnknownKeysOnly(t *testing.T) {
	in := &fakeInner{good: map[string]auth.ValidatedKey{"good": {SiteID: "s"}}}
	now := time.Unix(7000, 0)
	g := New(in, Config{FailuresPerMinute: 1000, GlobalFailuresPerSecond: 10, Now: func() time.Time { return now }})
	if _, err := g.Validate(context.Background(), "good", "1.0.0.1"); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	for i := 0; i < 1000; i++ {
		_, _ = g.Validate(context.Background(), fmt.Sprintf("junk-%d", i), fmt.Sprintf("10.1.%d.%d", i/250, i%250))
	}
	// 1 good lookup + 10 failures, then everything unknown is shed.
	if got := in.calls.Load(); got != 11 {
		t.Fatalf("store lookups during flood = %d, want 11", got)
	}
	if _, err := g.Validate(context.Background(), "never-seen", "10.9.9.9"); !errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("unknown key during flood: %v, want ErrTooManyAttempts", err)
	}
	if !errors.Is(ErrTooManyAttempts, auth.ErrTooManyAttempts) {
		t.Fatal("authguard and auth must share the sentinel so HTTP ingest maps it to 429")
	}
	before := in.calls.Load()
	if v, err := g.Validate(context.Background(), "good", "10.8.8.8"); err != nil || v.SiteID != "s" {
		t.Fatalf("known-good key shed during flood: %v %v", v, err)
	}
	if in.calls.Load() != before+1 {
		t.Fatal("known-good key must still be validated against the store")
	}
	// Revocation during the flood is still immediate.
	delete(in.good, "good")
	if _, err := g.Validate(context.Background(), "good", "10.8.8.8"); err == nil {
		t.Fatal("revoked key accepted")
	}
	// Next window: unknown keys are looked up again.
	now = now.Add(time.Second)
	before = in.calls.Load()
	_, _ = g.Validate(context.Background(), "fresh", "10.7.7.7")
	if in.calls.Load() != before+1 {
		t.Fatal("budget did not reset with the window")
	}
	if g.Stats().GlobalShed == 0 {
		t.Fatalf("stats: %+v", g.Stats())
	}
}

// Review of the 2026-12 fixes, item 1: a revoked key repeated from one
// address (cached pages behind a shared NAT) must not lock that address's
// valid keys out. Negative-cache hits are not counted, and a known-good key
// skips the IP block even when the address is over its failure budget.
func TestStaleKeyFromSharedAddressDoesNotBlockValidKeys(t *testing.T) {
	in := &fakeInner{good: map[string]auth.ValidatedKey{"site-a": {SiteID: "a"}, "site-b": {SiteID: "b"}}}
	now := time.Unix(9000, 0)
	g := New(in, Config{FailuresPerMinute: 5, GlobalFailuresPerSecond: -1, Now: func() time.Time { return now }})
	const nat = "203.0.113.7"

	if _, err := g.Validate(context.Background(), "site-a", nat); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	// The same revoked key a thousand times: one store failure, the rest
	// negative-cache hits, none of which count.
	for i := 0; i < 1000; i++ {
		if _, err := g.Validate(context.Background(), "revoked", nat); errors.Is(err, ErrTooManyAttempts) {
			t.Fatalf("repeat %d of one stale key tripped the IP block", i)
		}
	}
	if _, err := g.Validate(context.Background(), "site-b", nat); err != nil {
		t.Fatalf("unseen valid key from the NAT: %v", err)
	}

	// Now really exhaust the address with distinct junk keys: unknown keys
	// are blocked, keys that validated recently still pass.
	for i := 0; i < 10; i++ {
		_, _ = g.Validate(context.Background(), fmt.Sprintf("junk-%d", i), nat)
	}
	if _, err := g.Validate(context.Background(), "never-seen", nat); !errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("junk flood did not block unknown keys: %v", err)
	}
	for _, k := range []string{"site-a", "site-b"} {
		if v, err := g.Validate(context.Background(), k, nat); err != nil || v.SiteID == "" {
			t.Fatalf("known-good %s refused by the IP block: %v", k, err)
		}
	}
}

// Re-review of the 2026-12 fixes, item 4: the failure count is per IPv6 /64
// (as the rate limiter buckets), so rotating the interface identifier does
// not buy a fresh failure budget per address.
func TestIPFailureBudgetIsPerIPv6Slash64(t *testing.T) {
	in := &fakeInner{}
	g := New(in, Config{FailuresPerMinute: 5, GlobalFailuresPerSecond: -1})
	for i := 0; i < 5; i++ {
		_, _ = g.Validate(context.Background(), fmt.Sprintf("junk-%d", i), fmt.Sprintf("2001:db8:7:7::%x", i+1))
	}
	if _, err := g.Validate(context.Background(), "junk-next", "2001:db8:7:7:ffff::1"); !errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("a fresh address in the same /64 was not blocked: %v", err)
	}
	if _, err := g.Validate(context.Background(), "junk-other", "2001:db8:7:8::1"); errors.Is(err, ErrTooManyAttempts) {
		t.Fatal("the neighbouring /64 was blocked too")
	}
}
