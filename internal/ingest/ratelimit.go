package ingest

import (
	"container/list"
	"net"
	"net/http"
	"sync"
	"time"
)

// maxBuckets bounds the total bucket cardinality (audit F23). The map used
// to grow without limit between cleanup sweeps - an attacker rotating
// body-supplied site ids (or a flood of spoofed source IPs behind a proxy
// that sets them) could allocate memory proportional to distinct keys.
//
// When the budget is full, the least recently used bucket is evicted to make
// room. It used to refuse every NEW key instead, which let a keyless client
// rotating addresses (IPv6 through a CDN is effectively unlimited) fill the
// table in front of the key check and then lock every address it had not
// seen out of ingest and the public link routes (review of the 2026-12
// security fixes, item 3). Buckets in active use stay at the front, so the
// population being evicted is the idle one; an evicted client returns with a
// fresh bucket. IPv6 addresses are bucketed per /64 (BucketAddr), so one
// end site's rotation is one bucket.
const maxBuckets = 250_000

// RateLimiter implements a token bucket rate limiter keyed on a composite
// key. After auth middleware has set site_id on the request context, keys
// are "<site_id>|<ip>"; otherwise the bare IP. One noisy IP on site A
// therefore doesn't starve site B. Per-site caps override the default rate
// via SiteCap.
type RateLimiter struct {
	mu         sync.Mutex
	buckets    map[string]*list.Element // value: *bucket
	lru        *list.List               // front = most recently used
	maxBuckets int
	rate       int           // default tokens per interval
	interval   time.Duration // refill interval
	burst      int           // default max bucket size
	siteLimits map[string]int

	// capsMu serializes SetSiteCap with the listener it raises, so the
	// listener for one change always finishes before the next change is
	// made: it cannot apply a cap that a later change has already replaced.
	capsMu        sync.Mutex
	onCapsChanged func() // set by OnSiteCapsChanged, under capsMu
}

type bucket struct {
	key      string
	lastUsed time.Time
	tokens   int
	lastFill time.Time
	cap      int // burst cap for this bucket
	rate     int // refill rate (tokens per interval) for this bucket
}

// NewRateLimiter creates a rate limiter.
// rate: default requests allowed per interval. burst: default max burst size.
func NewRateLimiter(rate int, interval time.Duration, burst int) *RateLimiter {
	rl := &RateLimiter{
		buckets:    make(map[string]*list.Element),
		lru:        list.New(),
		maxBuckets: maxBuckets,
		rate:       rate,
		interval:   interval,
		burst:      burst,
		siteLimits: make(map[string]int),
	}
	go func() {
		for range time.Tick(time.Minute) {
			rl.cleanup()
		}
	}()
	return rl
}

// SetSiteCap updates the rate limit for a specific site. 0 reverts to the
// default. Applies to new buckets; existing buckets take the new cap on
// next refill tick. When the change moves the largest cap (MaxSiteCap), the
// listener registered with OnSiteCapsChanged runs before this returns.
func (rl *RateLimiter) SetSiteCap(siteID string, ratePerSecond int) {
	rl.capsMu.Lock()
	defer rl.capsMu.Unlock()
	rl.mu.Lock()
	before := rl.maxSiteCapLocked()
	if ratePerSecond <= 0 {
		delete(rl.siteLimits, siteID)
	} else {
		rl.siteLimits[siteID] = ratePerSecond
	}
	moved := rl.maxSiteCapLocked() != before
	rl.mu.Unlock()
	if moved && rl.onCapsChanged != nil {
		rl.onCapsChanged()
	}
}

// OnSiteCapsChanged registers fn to run after SetSiteCap moves the largest
// per-site cap (MaxSiteCap): once per change, on the goroutine that made
// it, after the cap is in effect for this limiter's own buckets. fn must
// not call SetSiteCap on this limiter. Register it before the limiter
// serves; the last registration wins.
func (rl *RateLimiter) OnSiteCapsChanged(fn func()) {
	rl.capsMu.Lock()
	defer rl.capsMu.Unlock()
	rl.onCapsChanged = fn
}

// SetDefault retunes the default rate and burst without replacing the
// limiter: every bucket keeps its place in the table and the tokens it
// holds, so a client that has spent its budget does not get it back because
// the limit moved. Each bucket is first credited, at its old rate, for the
// whole intervals since its last fill; the new rate applies from now, and
// tokens above the new burst are dropped. An unchanged rate and burst
// touches nothing. Buckets on a per-site cap (SetSiteCap) keep their limit.
func (rl *RateLimiter) SetDefault(rate, burst int) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	oldRate, oldBurst := rl.rate, rl.burst
	if oldRate == rate && oldBurst == burst {
		return
	}
	now := time.Now()
	for el := rl.lru.Front(); el != nil; el = el.Next() {
		b := el.Value.(*bucket)
		if b.rate != oldRate || b.cap != oldBurst {
			continue // on a per-site cap
		}
		rl.fillLocked(b, now)
		b.lastFill, b.rate, b.cap = now, rate, burst
		if b.tokens > burst {
			b.tokens = burst
		}
	}
	rl.rate, rl.burst = rate, burst
}

// MaxSiteCap is the largest per-site cap set with SetSiteCap, or the
// default rate if that is larger.
func (rl *RateLimiter) MaxSiteCap() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.maxSiteCapLocked()
}

func (rl *RateLimiter) maxSiteCapLocked() int {
	m := rl.rate
	for _, c := range rl.siteLimits {
		if c > m {
			m = c
		}
	}
	return m
}

// Allow returns true if a request for (siteID, ip) is allowed. Either may be
// empty; at least one must identify the caller.
//
// When a per-site cap is configured (SetSiteCap), the request must pass BOTH a
// per-(site,ip) bucket (fairness — one noisy IP can't starve others) AND a
// site-aggregate bucket (a true ceiling on the site's total rps regardless of
// how many distinct IPs it spreads across). With no site cap set, only the
// composite bucket applies, so default behavior is unchanged.
func (rl *RateLimiter) Allow(siteID, ip string) bool {
	ip = BucketAddr(ip)
	key := siteID
	if ip != "" {
		if key != "" {
			key += "|"
		}
		key += ip
	}
	if key == "" {
		return true // no identifier, can't bucket
	}

	rl.mu.Lock()
	defer rl.mu.Unlock()

	rate := rl.rate
	cap := rl.burst
	siteOverride, hasSiteCap := 0, false
	if siteID != "" {
		if override, ok := rl.siteLimits[siteID]; ok {
			// Site-specific override replaces both rate and burst; clamping
			// up to the global burst would defeat per-site isolation.
			rate = override
			cap = override * 2
			siteOverride, hasSiteCap = override, true
		}
	}

	// Refill both buckets first, then consume only if both have a token, so a
	// denial on one doesn't burn a token on the other.
	composite := rl.refillLocked(key, rate, cap)
	var aggregate *bucket
	if hasSiteCap {
		aggregate = rl.refillLocked("\x00site:"+siteID, siteOverride, siteOverride*2)
	}

	if composite.tokens <= 0 {
		return false
	}
	if aggregate != nil && aggregate.tokens <= 0 {
		return false
	}
	composite.tokens--
	if aggregate != nil {
		aggregate.tokens--
	}
	return true
}

// BucketAddr is the bucket identity of a client address: an IPv4 address
// as itself, an IPv6 address as its /64 (one end site; rotating within it is
// free for the client, so per-address buckets were none). Anything that does
// not parse as an IP is returned unchanged.
func BucketAddr(ip string) string {
	if ip == "" {
		return ""
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ip
	}
	if v4 := parsed.To4(); v4 != nil {
		return v4.String()
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// refillLocked fetches (or creates) the bucket for key, applies any retuned
// rate/cap, refills tokens for elapsed time, and returns it without consuming
// a token. Caller must hold rl.mu. At the cardinality budget (maxBuckets,
// audit F23) a new key evicts the least recently used bucket.
func (rl *RateLimiter) refillLocked(key string, rate, cap int) *bucket {
	now := time.Now()
	el, ok := rl.buckets[key]
	if !ok {
		limit := rl.maxBuckets
		if limit <= 0 {
			limit = maxBuckets
		}
		for len(rl.buckets) >= limit {
			oldest := rl.lru.Back()
			if oldest == nil {
				break
			}
			rl.lru.Remove(oldest)
			delete(rl.buckets, oldest.Value.(*bucket).key)
		}
		b := &bucket{key: key, tokens: cap, lastFill: now, lastUsed: now, cap: cap, rate: rate}
		rl.buckets[key] = rl.lru.PushFront(b)
		return b
	}
	rl.lru.MoveToFront(el)
	b := el.Value.(*bucket)
	b.lastUsed = now
	if b.rate != rate || b.cap != cap {
		// site cap was retuned since last request; apply now
		b.rate = rate
		b.cap = cap
		if b.tokens > cap {
			b.tokens = cap
		}
	}
	rl.fillLocked(b, now)
	return b
}

// fillLocked adds the tokens b earned since its last fill, at b's own rate
// and capped at b.cap; whole intervals only. Caller must hold rl.mu.
func (rl *RateLimiter) fillLocked(b *bucket, now time.Time) {
	elapsed := now.Sub(b.lastFill)
	if refill := int(elapsed/rl.interval) * b.rate; refill > 0 {
		b.tokens += refill
		if b.tokens > b.cap {
			b.tokens = b.cap
		}
		b.lastFill = now
	}
}

// cleanup drops buckets unused for five minutes, oldest first.
func (rl *RateLimiter) cleanup() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	cutoff := time.Now().Add(-5 * time.Minute)
	for el := rl.lru.Back(); el != nil; {
		b := el.Value.(*bucket)
		if !b.lastUsed.Before(cutoff) {
			break
		}
		prev := el.Prev()
		rl.lru.Remove(el)
		delete(rl.buckets, b.key)
		el = prev
	}
}

// Middleware returns an HTTP middleware that rate limits by (site_id, ip).
// Must be mounted AFTER any auth middleware that populates site_id in the
// context.
func (rl *RateLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := requestIP(r) // never "host:port": one bucket per connection was none
		siteID := SiteIDFromContext(r.Context())
		if !rl.Allow(siteID, ip) {
			http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}
