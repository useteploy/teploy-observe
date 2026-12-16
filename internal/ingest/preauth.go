package ingest

import (
	"net"
	"net/http"
	"time"
)

// PreAuthLimiter bounds keyed-ingest requests BEFORE the API key is looked
// up. The post-auth RateLimiter keys on the validated site, so it can only
// run after a key lookup - which costs two Nucleus queries. Without this
// gate an unauthenticated client sending random X-API-Key values reaches the
// database at wire speed (security audit 2026-12, O-2).
//
// Two buckets, both pure memory: one per client IP and one shared by every
// caller. The global bucket is the ceiling on keyed requests the instance
// will even consider per second, whatever the number of source addresses.
type PreAuthLimiter struct {
	perIP  *RateLimiter
	global *RateLimiter
	// KnownKey, when set, reports from memory whether the request carries a
	// valid API key (authguard's key index). Such a request skips the
	// per-IP bucket: that bucket is sized for one client, while a large
	// site's real traffic can arrive from one address (a server, a NAT)
	// at its own, higher, per-site cap - which still applies after auth.
	KnownKey func(r *http.Request) bool
}

// globalBucketKey cannot collide with a real client address.
const globalBucketKey = "\x00preauth-global"

// NewPreAuthLimiter allows perIPRate requests per second per client IP and
// globalRate per second in total (each with a 2x burst). A rate <= 0
// disables that bucket.
func NewPreAuthLimiter(perIPRate, globalRate int) *PreAuthLimiter {
	p := &PreAuthLimiter{}
	if perIPRate > 0 {
		p.perIP = NewRateLimiter(perIPRate, time.Second, perIPRate*2)
	}
	if globalRate > 0 {
		p.global = NewRateLimiter(globalRate, time.Second, globalRate*2)
	}
	return p
}

// Allow reports whether a request from ip may proceed to key validation.
func (p *PreAuthLimiter) Allow(ip string) bool {
	return p.allow(ip, false)
}

func (p *PreAuthLimiter) allow(ip string, knownKey bool) bool {
	if p == nil {
		return true
	}
	if !knownKey && p.perIP != nil && ip != "" && !p.perIP.Allow("", ip) {
		return false
	}
	if p.global != nil && !p.global.Allow(globalBucketKey, "") {
		return false
	}
	return true
}

// Middleware refuses with 429 before any downstream (database) work when
// the caller's IP or the instance-wide pre-auth budget is exhausted.
func (p *PreAuthLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		known := p != nil && p.KnownKey != nil && p.KnownKey(r)
		if !p.allow(requestIP(r), known) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limited"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requestIP is the resolved client IP (RequestInfoMiddleware), falling back
// to the bare peer host.
func requestIP(r *http.Request) string {
	if ip := ClientIPFromContext(r.Context()); ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
