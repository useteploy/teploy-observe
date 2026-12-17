package ingest

import (
	"testing"
	"time"
)

// With a site cap set, the aggregate ceiling must bound the site's total rate
// across DISTINCT IPs — not just per (site,ip). A long interval keeps refills
// from interfering within the test.
func TestRateLimiter_SiteAggregateCeiling(t *testing.T) {
	rl := NewRateLimiter(1000, time.Hour, 1000)
	rl.SetSiteCap("siteA", 5) // 5 rps aggregate; burst = 2x = 10

	allowed := 0
	// 20 distinct IPs, one request each. Without an aggregate ceiling all 20
	// would pass (each gets its own composite bucket). With it, the site is
	// capped at its aggregate burst (10).
	for i := 0; i < 20; i++ {
		ip := "10.0.0." + itoa(i)
		if rl.Allow("siteA", ip) {
			allowed++
		}
	}
	if allowed > 10 {
		t.Fatalf("aggregate ceiling not enforced: %d allowed across 20 IPs, want <= 10", allowed)
	}
	if allowed == 0 {
		t.Fatal("expected some requests to pass under the burst")
	}
}

// Without a site cap, behavior is unchanged: distinct IPs are independent and
// all pass (per-IP isolation, no aggregate ceiling).
func TestRateLimiter_NoSiteCapIndependentPerIP(t *testing.T) {
	rl := NewRateLimiter(1000, time.Hour, 1000)
	for i := 0; i < 50; i++ {
		if !rl.Allow("siteB", "10.0.1."+itoa(i)) {
			t.Fatalf("request %d from a fresh IP should pass with no site cap", i)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [3]byte
	n := len(b)
	for i > 0 {
		n--
		b[n] = byte('0' + i%10)
		i /= 10
	}
	return string(b[n:])
}

// A cap change and the listener it raises are one step: the next change
// waits until that listener has finished. A listener that has read the caps
// can therefore never apply them after a later change has been made - the
// order would leave the pre-auth known-key bucket at a cap that no longer
// exists.
func TestSiteCapChangeWaitsForThePreviousListener(t *testing.T) {
	rl := NewRateLimiter(10, time.Second, 20)
	started := make(chan struct{})
	release := make(chan struct{})
	first, second := make(chan struct{}), make(chan struct{})
	var applied []int // what each listener read, in the order they finished
	rl.OnSiteCapsChanged(func() {
		largest := rl.MaxSiteCap() // read the caps, as the pre-auth limiter does
		if largest == 100 {
			close(started)
			<-release
		}
		applied = append(applied, largest)
	})
	go func() { rl.SetSiteCap("site", 100); close(first) }()
	<-started
	go func() { rl.SetSiteCap("site", 20); close(second) }()
	select {
	case <-second:
		t.Fatal("a second cap change finished while the first one's listener was still running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-first
	<-second
	if len(applied) != 2 || applied[0] != 100 || applied[1] != 20 {
		t.Fatalf("the listeners applied %v, want [100 20]: the last one must have read the caps in force", applied)
	}
}
