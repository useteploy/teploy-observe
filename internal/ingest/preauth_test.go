package ingest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Security audit 2026-12 (O-2): the pre-auth limiter refuses before the
// wrapped handler (the API-key lookup) runs - per client IP, and globally
// across addresses.
func TestPreAuthLimiterRefusesBeforeDownstream(t *testing.T) {
	calls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ })

	perIP := NewPreAuthLimiter(5, 0).Middleware(next)
	for i := 0; i < 50; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/events", nil)
		req.RemoteAddr = "203.0.113.7:1234"
		perIP.ServeHTTP(httptest.NewRecorder(), req)
	}
	if calls != 10 { // burst = 2x rate
		t.Fatalf("per-IP: downstream ran %d times, want 10", calls)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/events", nil)
	req.RemoteAddr = "203.0.113.7:1234"
	perIP.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("refusal = %d (Retry-After %q)", rec.Code, rec.Header().Get("Retry-After"))
	}
	// A different address has its own bucket.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/events", nil)
	req.RemoteAddr = "203.0.113.8:1234"
	perIP.ServeHTTP(httptest.NewRecorder(), req)
	if calls != 11 {
		t.Fatalf("second IP refused: calls=%d", calls)
	}

	calls = 0
	global := NewPreAuthLimiter(1000, 4).Middleware(next)
	for i := 0; i < 100; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/events", nil)
		req.RemoteAddr = "198.51.100." + string(rune('0'+i%10)) + ":1"
		global.ServeHTTP(httptest.NewRecorder(), req)
	}
	if calls != 8 {
		t.Fatalf("global: downstream ran %d times across many IPs, want 8", calls)
	}
}

// Review of the 2026-12 security fixes, item 5: a request carrying a key the
// guard knows is valid skips the per-IP bucket (a big site's server or NAT
// sends far more than one client's share from one address); junk keys from
// the same address are still bucketed, and the global bucket still applies.
func TestPreAuthLimiterExemptsKnownKeysFromThePerIPBucket(t *testing.T) {
	calls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ })
	p := NewPreAuthLimiter(5, 0)
	p.KnownKey = func(r *http.Request) (string, bool) { return "k1", r.Header.Get("X-API-Key") == "valid" }
	h := p.Middleware(next)
	send := func(key string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/events", nil)
		req.RemoteAddr = "198.51.100.9:1234"
		req.Header.Set("X-API-Key", key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < 20; i++ {
		send("junk")
	}
	if code := send("junk"); code != http.StatusTooManyRequests {
		t.Fatalf("junk from a spent address: %d, want 429", code)
	}
	p.SetKnownKeyRate(250) // the largest site cap; no global bucket here
	for i := 0; i < 500; i++ {
		if code := send("valid"); code != http.StatusOK {
			t.Fatalf("known key request %d refused with %d", i, code)
		}
	}

	g := NewPreAuthLimiter(0, 5)
	g.KnownKey = p.KnownKey
	gh := g.Middleware(next)
	refused := 0
	for i := 0; i < 50; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/events", nil)
		req.Header.Set("X-API-Key", "valid")
		rec := httptest.NewRecorder()
		gh.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			refused++
		}
	}
	if refused == 0 {
		t.Fatal("the global bucket must still bound known keys")
	}
}

// Review of the 2026-12 fixes, round 2, item 1: a browser key is public, so
// one address replaying a copied valid key must not drain the global
// pre-auth bucket and get every other site refused. Known keys are bucketed
// per (key, /64) at no more than a quarter of the global rate.
func TestKnownKeyFromOneAddressCannotDrainTheGlobalBucket(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	p := NewPreAuthLimiter(10, 100) // global: 100/s, burst 200
	p.KnownKey = func(r *http.Request) (string, bool) {
		k := r.Header.Get("X-API-Key")
		return k, k == "copied-browser-key" || k == "other-site-key"
	}
	p.SetKnownKeyRate(100000) // a huge site cap is clamped to global/4
	h := p.Middleware(next)
	send := func(addr, key string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/events", nil)
		req.RemoteAddr = addr
		req.Header.Set("X-API-Key", key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	// The attacker rotates inside one IPv6 /64 with the copied key.
	admitted := 0
	for i := 0; i < 1000; i++ {
		if send(fmt.Sprintf("[2001:db8:66:1::%x]:443", i+1), "copied-browser-key") == http.StatusOK {
			admitted++
		}
	}
	if admitted > 50 { // a quarter of the global rate, 2x burst
		t.Fatalf("one key from one /64 admitted %d requests", admitted)
	}
	// Every other site - known key or not - still gets through.
	if code := send("192.0.2.50:1000", "other-site-key"); code != http.StatusOK {
		t.Fatalf("another site's known key refused with %d after the flood", code)
	}
	if code := send("192.0.2.51:1000", "unknown"); code != http.StatusOK {
		t.Fatalf("an unknown-key client refused with %d after the flood", code)
	}
}

// freezeKnownRefill stops the known-key bucket from refilling during a
// test, so what a client gets depends on the retune alone. Call before the
// first request.
func freezeKnownRefill(t *testing.T, p *PreAuthLimiter) {
	t.Helper()
	p.known.mu.Lock()
	p.known.interval = time.Hour
	p.known.mu.Unlock()
}

// knownKeyHarness sends known-key requests through p, in front of a handler
// that counts admissions. Every request carries a key KnownKey accepts, so
// each one spends the known-key bucket of its (key, address) and nothing
// else: known keys skip the per-IP bucket.
type knownKeyHarness struct {
	send     func(addr string) int
	admitted atomic.Int64
}

func newKnownKeyHarness(p *PreAuthLimiter) *knownKeyHarness {
	x := &knownKeyHarness{}
	p.KnownKey = func(r *http.Request) (string, bool) { return "k1", true }
	h := p.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { x.admitted.Add(1) }))
	x.send = func(addr string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/events", nil)
		req.RemoteAddr = addr + ":1"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	return x
}

// burst sends from addr until it is refused and returns how many requests
// got through.
func (x *knownKeyHarness) burst(addr string) int {
	n := 0
	for n < 10000 && x.send(addr) == http.StatusOK {
		n++
	}
	return n
}

// AUDIT_OPEN ("known-key bucket"): the known-key bucket used to be sized
// from the site caps once, at boot. It follows the post-auth limiter now,
// so a cap changed while the server runs reaches it without a restart -
// raised, lowered and reverted alike - and stays clamped to a quarter of
// the global rate.
func TestKnownKeyBucketFollowsSiteCapsAtRuntime(t *testing.T) {
	siteCaps := NewRateLimiter(10, time.Second, 20) // the post-auth limiter
	p := NewPreAuthLimiter(10, 0)
	freezeKnownRefill(t, p)
	p.TrackSiteCaps(siteCaps)
	x := newKnownKeyHarness(p)
	rateIs := func(want int) {
		t.Helper()
		if got := p.KnownKeyRate(); got != want {
			t.Fatalf("known-key rate %d, want %d", got, want)
		}
	}
	next := 1
	freshAddressGets := func(want int) {
		t.Helper()
		n := x.burst(fmt.Sprintf("198.51.100.%d", next))
		next++
		if n != want {
			t.Fatalf("a fresh address got %d requests, want %d", n, want)
		}
	}

	rateIs(10)
	freshAddressGets(20)
	siteCaps.SetSiteCap("busy", 500)
	rateIs(500)
	freshAddressGets(1000)
	siteCaps.SetSiteCap("small", 50) // below the largest cap: nothing moves
	rateIs(500)
	siteCaps.SetSiteCap("busy", 30)
	rateIs(50) // "small" now has the largest cap
	freshAddressGets(100)
	siteCaps.SetSiteCap("small", 0) // back to the default
	rateIs(30)                      // "busy" now
	freshAddressGets(60)
	siteCaps.SetSiteCap("busy", 0)
	rateIs(10)
	freshAddressGets(20)

	clamped := NewPreAuthLimiter(10, 200) // global 200/s: a known key gets at most 50
	clamped.TrackSiteCaps(siteCaps)
	siteCaps.SetSiteCap("busy", 500)
	if got := clamped.KnownKeyRate(); got != 50 {
		t.Fatalf("known-key rate %d with the cap at 500, want the quarter of the global rate (50)", got)
	}
	siteCaps.SetSiteCap("busy", 20)
	if got := clamped.KnownKeyRate(); got != 20 {
		t.Fatalf("known-key rate %d with the cap at 20, want 20", got)
	}

	// Caps that were already set when the bucket started following them
	// count too: the server loads the stored caps before it wires this up.
	late := NewPreAuthLimiter(10, 0)
	late.TrackSiteCaps(siteCaps)
	if got := late.KnownKeyRate(); got != 20 {
		t.Fatalf("known-key rate %d with caps set beforehand, want 20", got)
	}
}

// A retune keeps what each client has spent. Raising the rate hands back
// nothing: a spent bucket stays spent, and a bucket with tokens left keeps
// exactly those. Lowering the rate drops only the tokens above the new
// burst. A rate the bucket already has changes nothing, and the time since
// a bucket's last fill is credited at its old rate, never the new one.
func TestKnownKeyRetuneKeepsWhatClientsSpent(t *testing.T) {
	p := NewPreAuthLimiter(100, 0) // burst 200
	freezeKnownRefill(t, p)
	x := newKnownKeyHarness(p)
	sends := func(addr string, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			if code := x.send(addr); code != http.StatusOK {
				t.Fatalf("request %d from %s refused with %d", i, addr, code)
			}
		}
	}

	if n := x.burst("198.51.100.1"); n != 200 {
		t.Fatalf("a fresh address got %d, want the burst of 200", n)
	}
	sends("198.51.100.2", 50) // 150 tokens left

	p.SetKnownKeyRate(1000)
	if code := x.send("198.51.100.1"); code != http.StatusTooManyRequests {
		t.Fatalf("a spent bucket was refilled by raising the rate: %d", code)
	}
	if n := x.burst("198.51.100.2"); n != 150 {
		t.Fatalf("a bucket with 150 tokens left got %d more after the raise, want 150", n)
	}
	sends("198.51.100.3", 1500) // 500 of the 2000 left

	p.SetKnownKeyRate(100)
	if n := x.burst("198.51.100.3"); n != 200 {
		t.Fatalf("a bucket with 500 tokens left got %d more after the rate dropped to 100, want 200", n)
	}
	sends("198.51.100.4", 30) // 170 left
	p.SetKnownKeyRate(100)    // the same rate again
	if n := x.burst("198.51.100.4"); n != 170 {
		t.Fatalf("repeating the rate changed the bucket: %d more, want 170", n)
	}

	// Time earned before a raise is worth the old rate. This bucket is
	// spent and one whole refill interval has passed since its last fill.
	sends("198.51.100.5", 200)
	p.known.mu.Lock()
	p.known.buckets["\x00key:k1|198.51.100.5"].Value.(*bucket).lastFill = time.Now().Add(-90 * time.Minute)
	p.known.mu.Unlock()
	p.SetKnownKeyRate(1000)
	if n := x.burst("198.51.100.5"); n != 100 {
		t.Fatalf("a spent bucket got %d tokens from 90 idle minutes before a raise to 1000, want 100 (one interval at the old rate)", n)
	}
}

// Under load a retune is one more caller taking the bucket lock: cap
// changes, direct rate changes and known-key requests run together with no
// data race (this test is for -race), the rate in force never leaves its
// bounds, and once the changes stop the bucket is at the rate the caps say.
func TestKnownKeyBucketRetuneUnderLoad(t *testing.T) {
	siteCaps := NewRateLimiter(50, time.Second, 100)
	p := NewPreAuthLimiter(50, 400) // a known key gets at most a quarter: 100
	p.TrackSiteCaps(siteCaps)
	x := newKnownKeyHarness(p)
	var changers, requesters sync.WaitGroup
	stop := make(chan struct{})

	for w := 0; w < 8; w++ {
		requesters.Add(1)
		go func() {
			defer requesters.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				x.send(fmt.Sprintf("203.0.113.%d", i%200))
				if r := p.KnownKeyRate(); r < 1 || r > 100 {
					t.Errorf("known-key rate %d is outside 1..100 while the caps change", r)
					return
				}
			}
		}()
	}
	// Cap changes and direct rate changes, all at once.
	for w := 0; w < 3; w++ {
		changers.Add(1)
		go func(w int) {
			defer changers.Done()
			for i := 0; i < 4000; i++ {
				switch (i + w) % 3 {
				case 0:
					siteCaps.SetSiteCap("a", i%700)
				case 1:
					siteCaps.SetSiteCap("b", 60+i%300)
				default:
					p.SetKnownKeyRate(i % 900)
				}
			}
		}(w)
	}
	changers.Wait()

	// Cap changes alone. Whatever order they land in, the bucket ends at
	// the rate the caps then name.
	for w := 0; w < 4; w++ {
		changers.Add(1)
		go func(w int) {
			defer changers.Done()
			for i := 0; i < 4000; i++ {
				siteCaps.SetSiteCap([]string{"a", "b", "c"}[(i+w)%3], 70+i%600)
			}
		}(w)
	}
	changers.Wait()
	close(stop)
	requesters.Wait()

	want := min(siteCaps.MaxSiteCap(), 100)
	if got := p.KnownKeyRate(); got != want {
		t.Fatalf("known-key rate %d after the caps settled, want %d", got, want)
	}
	if x.admitted.Load() == 0 {
		t.Fatal("no request got through while the caps changed")
	}
}
