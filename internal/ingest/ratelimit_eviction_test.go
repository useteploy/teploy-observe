package ingest

import (
	"fmt"
	"testing"
	"time"
)

// Review of the 2026-12 security fixes, item 3: a keyless client rotating
// source addresses must not be able to fill the bucket table and lock every
// unseen address out. IPv6 is bucketed per /64, and a full table evicts the
// least recently used bucket instead of refusing new ones.
func TestRateLimiterAddressRotationCannotLockOutNewClients(t *testing.T) {
	rl := NewRateLimiter(1, time.Hour, 2)
	rl.maxBuckets = 1000

	// IPv6 rotation inside one /64 is one bucket: the 3rd request is refused
	// whatever the interface identifier.
	for i := 0; i < 2; i++ {
		if !rl.Allow("", fmt.Sprintf("2001:db8:1:2::%x", i+1)) {
			t.Fatalf("request %d within the burst refused", i)
		}
	}
	if rl.Allow("", "2001:db8:1:2:ffff:ffff:ffff:ffff") {
		t.Fatal("a new address in the same /64 got a fresh bucket")
	}
	if !rl.Allow("", "2001:db8:1:3::1") {
		t.Fatal("the next /64 must be its own bucket")
	}

	// A legitimate client in steady use...
	if !rl.Allow("", "192.0.2.10") {
		t.Fatal("legit first request")
	}
	// ...then a flood of 50 000 distinct /64s, interleaved with the legit
	// client's traffic so its bucket stays recently used.
	for i := 0; i < 50_000; i++ {
		rl.Allow("", fmt.Sprintf("2001:db8:%x:%x::1", i>>16, i&0xffff))
		if i%500 == 0 {
			rl.Allow("", "192.0.2.10")
		}
	}
	// A client the limiter has never seen is admitted (used to be refused
	// once the table was full).
	if !rl.Allow("", "203.0.113.200") {
		t.Fatal("a new address was refused after an address-rotation flood")
	}
	// The legit client kept its bucket (it is rate limited, not reset): its
	// burst was spent long ago, so it is refused - proof it was not evicted.
	if rl.Allow("", "192.0.2.10") {
		t.Fatal("an active client's bucket was evicted by the flood")
	}
	rl.mu.Lock()
	n, l := len(rl.buckets), rl.lru.Len()
	rl.mu.Unlock()
	if n > 1000 || n != l {
		t.Fatalf("buckets=%d lru=%d, ceiling 1000", n, l)
	}
}

func TestBucketAddr(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.1":            "192.0.2.1",
		"::ffff:192.0.2.1":     "192.0.2.1",
		"2001:db8:a:b:c:d:e:f": "2001:db8:a:b::/64",
		"2001:db8:a:b::1":      "2001:db8:a:b::/64",
		"not-an-ip":            "not-an-ip",
		"":                     "",
	} {
		if got := BucketAddr(in); got != want {
			t.Errorf("BucketAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
