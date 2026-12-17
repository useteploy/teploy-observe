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
	// known buckets requests that carry a valid API key per (key, client
	// /64), in place of the per-IP bucket (see KnownKey). NewPreAuthLimiter
	// creates it once and SetKnownKeyRate only retunes it, so its size can
	// follow the site caps while requests are in flight without dropping
	// what any client has spent.
	known *RateLimiter
	// KnownKey, when set, reports from memory whether the request carries a
	// valid API key (authguard's key index) and returns an identifier for
	// that key (not the key). Such a request is bucketed per (key, client
	// address /64) at the known-key rate instead of per IP: a large site's
	// real traffic can arrive from one address at its own, higher, per-site
	// cap. It still spends the global bucket, and the known-key rate is at
	// most a quarter of the global rate, so one address with one key - a
	// browser key copied out of a page - cannot drain the global bucket and
	// refuse every other site (review of the 2026-12 fixes, round 2, item 1).
	KnownKey func(r *http.Request) (keyID string, ok bool)
}

// globalBucketKey cannot collide with a real client address.
const globalBucketKey = "\x00preauth-global"

// NewPreAuthLimiter allows perIPRate requests per second per client IP and
// globalRate per second in total (each with a 2x burst). A rate <= 0
// disables that bucket. Requests with a known key get perIPRate per
// (key, /64) until SetKnownKeyRate says otherwise.
func NewPreAuthLimiter(perIPRate, globalRate int) *PreAuthLimiter {
	p := &PreAuthLimiter{}
	if perIPRate > 0 {
		p.perIP = NewRateLimiter(perIPRate, time.Second, perIPRate*2)
	}
	if globalRate > 0 {
		p.global = NewRateLimiter(globalRate, time.Second, globalRate*2)
	}
	p.SetKnownKeyRate(perIPRate)
	return p
}

// SetKnownKeyRate sets the per-(key, /64) rate for requests with a known
// key - normally the largest per-site cap, see TrackSiteCaps - clamped to
// a quarter of the global rate (and to at least 1). It may be called while
// the limiter serves: the bucket is retuned in place (RateLimiter.SetDefault),
// so every client keeps the budget it has spent and only tokens above the
// new burst are dropped.
func (p *PreAuthLimiter) SetKnownKeyRate(rate int) {
	if p.global != nil {
		if quarter := p.global.rate / 4; rate > quarter {
			rate = quarter
		}
	}
	if rate < 1 {
		rate = 1
	}
	if p.known == nil { // the first call, from NewPreAuthLimiter
		p.known = NewRateLimiter(rate, time.Second, rate*2)
		return
	}
	p.known.SetDefault(rate, rate*2)
}

// TrackSiteCaps makes the known-key bucket follow the per-site caps of rl,
// the post-auth limiter: it takes rl's largest cap now and again whenever a
// cap change (SetSiteCap) moves it. A cap raised or lowered while the
// server runs therefore reaches pre-auth ingest without a restart, as it
// reaches the per-site buckets. The two limiters read one in-memory table,
// which is only written after the store accepted the change, so a change
// the store refused moves neither.
func (p *PreAuthLimiter) TrackSiteCaps(rl *RateLimiter) {
	rl.OnSiteCapsChanged(func() { p.SetKnownKeyRate(rl.MaxSiteCap()) })
	p.SetKnownKeyRate(rl.MaxSiteCap())
}

// KnownKeyRate is the per-(key, /64) rate in force for requests with a
// known key: what SetKnownKeyRate settled on, after its clamps.
func (p *PreAuthLimiter) KnownKeyRate() int {
	if p == nil || p.known == nil {
		return 0
	}
	p.known.mu.Lock()
	defer p.known.mu.Unlock()
	return p.known.rate
}

// Allow reports whether a request from ip may proceed to key validation.
func (p *PreAuthLimiter) Allow(ip string) bool {
	return p.allow(ip, "", false)
}

func (p *PreAuthLimiter) allow(ip, keyID string, knownKey bool) bool {
	if p == nil {
		return true
	}
	if knownKey {
		if p.known != nil && !p.known.Allow("\x00key:"+keyID, ip) {
			return false
		}
	} else if p.perIP != nil && ip != "" && !p.perIP.Allow("", ip) {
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
		var keyID string
		known := false
		if p != nil && p.KnownKey != nil {
			keyID, known = p.KnownKey(r)
		}
		if !p.allow(requestIP(r), keyID, known) {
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
