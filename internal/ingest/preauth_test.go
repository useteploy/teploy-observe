package ingest

import (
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
