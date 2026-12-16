package ingest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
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
