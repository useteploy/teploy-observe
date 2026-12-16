// Package authguard wraps a telemetry-key validator with the pre-auth cost
// controls the Sentry-compatible and OTLP/gRPC receivers need: a short
// negative cache and a per-IP failed-attempt limiter.
//
// Why it exists: auth.AuthService.ValidateAPIKey runs two Nucleus queries per
// call and has no negative cache and no pre-auth limiter, so a client that
// sends random keys reaches the database at wire speed. Wrapping lives here
// (not in internal/auth) so the receivers that expose the key to anonymous
// callers carry the guard without touching the shared auth service.
//
// Properties:
//   - Successes are never cached: a valid key is validated against the store
//     every time, exactly as before (revocation takes effect immediately).
//   - A failure is remembered for NegativeTTL keyed by sha256(key), so the
//     same bad key costs one lookup per TTL. The cache is bounded.
//   - ErrAuthUnavailable (store outage) is neither cached nor counted: a
//     backend outage must not lock out good keys.
//   - Store failures are counted per client IP in one-minute windows; past
//     the budget the IP is refused with ErrTooManyAttempts WITHOUT a lookup
//     for any key that has not validated recently. Negative-cache hits are
//     not counted, and a known-good key is never refused by the IP block, so
//     a stale key repeated from a shared address cannot lock out that
//     address's valid keys.
//   - Failures are also counted instance-wide in one-second windows. Past
//     that budget (a random-key flood spread over many addresses) only keys
//     that validated recently are still looked up; any other key is refused
//     with ErrTooManyAttempts WITHOUT a lookup. Known-good keys are still
//     re-validated against the store, so revocation stays immediate.
//   - With a key index (Config.Index), the hashes of every unrevoked key are
//     held in memory: loaded at startup, refreshed periodically and reloaded
//     whenever a key is minted, rotated or revoked (KeysChanged). While the
//     index is fresh, a key that is not in it is refused WITHOUT a lookup and
//     a key that is in it is exempt from every budget, so junk keys never
//     reach the store and a valid key is never refused because a flood spent
//     the budget - including after a restart, for a just-minted key, or for a
//     cron that last ran an hour ago. If the index cannot be loaded (or a
//     change is still reloading) the guard falls back to the budgets above.
package authguard

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"

	"github.com/useteploy/teploy-observe/internal/auth"
	"github.com/useteploy/teploy-observe/internal/ingest"
)

// ErrTooManyAttempts is returned (without consulting the store) when a client
// IP has exhausted its failed-attempt budget for the current window.
// It is the same value as auth.ErrTooManyAttempts so the HTTP ingest
// middleware (package auth, which cannot import this one) can map it to 429.
var ErrTooManyAttempts = auth.ErrTooManyAttempts

// Defaults.
const (
	DefaultNegativeTTL       = 30 * time.Second
	DefaultNegativeMax       = 10000
	DefaultFailuresPerMinute = 60
	DefaultTrackedIPs        = 10000
	// DefaultGlobalFailuresPerSecond bounds store lookups for unknown keys
	// across all callers once a flood is under way.
	DefaultGlobalFailuresPerSecond = 50
	// DefaultKnownGoodTTL is how long a key that validated stays exempt from
	// the global failure budget (it is still looked up every time).
	DefaultKnownGoodTTL = 15 * time.Minute
	DefaultKnownGoodMax = 10000
	// DefaultIndexMaxAge is how long a loaded key index is trusted to refuse
	// unknown keys without a lookup. Refreshes normally land far sooner
	// (RunIndex); past this the guard falls back to the budgets.
	DefaultIndexMaxAge = 5 * time.Minute
	window             = time.Minute
	globalWindow       = time.Second
)

// KeyLister lists the SHA-256 of every unrevoked API key
// (*auth.AuthService).
type KeyLister interface {
	ActiveKeyHashes(ctx context.Context) ([][32]byte, error)
}

// Validator is the key check being wrapped (*auth.AuthService).
type Validator interface {
	ValidateAPIKey(ctx context.Context, key string) (auth.ValidatedKey, error)
}

// Config tunes a Guard; zero values take the defaults.
type Config struct {
	NegativeTTL       time.Duration
	NegativeMax       int
	FailuresPerMinute int // < 0 disables the IP limiter
	TrackedIPs        int
	// GlobalFailuresPerSecond < 0 disables the instance-wide budget.
	GlobalFailuresPerSecond int
	KnownGoodTTL            time.Duration
	KnownGoodMax            int
	// Index, when set, enables the in-memory key index (see package doc).
	Index       KeyLister
	IndexMaxAge time.Duration
	Now         func() time.Time
}

type negEntry struct {
	err     error
	expires time.Time
}

type ipEntry struct {
	start time.Time
	fails int
}

// Stats are monotonic counters for /healthz.
type Stats struct {
	NegativeHits int64 `json:"negative_cache_hits"`
	IPBlocked    int64 `json:"ip_blocked"`
	GlobalShed   int64 `json:"global_shed"`
	StoreLookups int64 `json:"store_lookups"`
	// IndexRejected counts keys refused by the key index without a lookup.
	IndexRejected int64 `json:"index_rejected"`
	IndexKeys     int   `json:"index_keys"`
	IndexFresh    bool  `json:"index_fresh"`
}

// Guard is a Validator with a negative cache and a per-IP failure limiter.
type Guard struct {
	inner Validator
	cfg   Config

	mu   sync.Mutex
	neg  map[[32]byte]negEntry
	ips  map[string]*ipEntry
	good map[[32]byte]time.Time

	globalStart time.Time
	globalFails int

	// Key index (Config.Index): idx is trusted while idxAt is within
	// IndexMaxAge. idxGen counts key changes, so a load that started before
	// a change cannot install a set that misses it.
	idx    map[[32]byte]struct{}
	idxAt  time.Time
	idxGen uint64

	stats Stats
}

// New wraps inner.
func New(inner Validator, cfg Config) *Guard {
	if cfg.NegativeTTL <= 0 {
		cfg.NegativeTTL = DefaultNegativeTTL
	}
	if cfg.NegativeMax <= 0 {
		cfg.NegativeMax = DefaultNegativeMax
	}
	if cfg.FailuresPerMinute == 0 {
		cfg.FailuresPerMinute = DefaultFailuresPerMinute
	}
	if cfg.TrackedIPs <= 0 {
		cfg.TrackedIPs = DefaultTrackedIPs
	}
	if cfg.GlobalFailuresPerSecond == 0 {
		cfg.GlobalFailuresPerSecond = DefaultGlobalFailuresPerSecond
	}
	if cfg.KnownGoodTTL <= 0 {
		cfg.KnownGoodTTL = DefaultKnownGoodTTL
	}
	if cfg.KnownGoodMax <= 0 {
		cfg.KnownGoodMax = DefaultKnownGoodMax
	}
	if cfg.IndexMaxAge <= 0 {
		cfg.IndexMaxAge = DefaultIndexMaxAge
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Guard{inner: inner, cfg: cfg, neg: map[[32]byte]negEntry{}, ips: map[string]*ipEntry{}, good: map[[32]byte]time.Time{}}
}

// Stats returns a snapshot of the counters.
func (g *Guard) Stats() Stats {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.stats
	st.IndexKeys = len(g.idx)
	st.IndexFresh = g.indexFreshLocked(g.cfg.Now())
	return st
}

// RefreshIndex reloads the key index from Config.Index. On error the
// previous index is kept and ages out after IndexMaxAge.
func (g *Guard) RefreshIndex(ctx context.Context) error {
	if g == nil || g.cfg.Index == nil {
		return nil
	}
	g.mu.Lock()
	gen := g.idxGen
	g.mu.Unlock()
	hashes, err := g.cfg.Index.ActiveKeyHashes(ctx)
	if err != nil {
		return err
	}
	m := make(map[[32]byte]struct{}, len(hashes))
	for _, h := range hashes {
		m[h] = struct{}{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.idxGen != gen {
		// A key changed while this load ran; the reload that change
		// triggered installs the current set.
		return nil
	}
	g.idx = m
	g.idxAt = g.cfg.Now()
	return nil
}

// KeysChanged is called after a key is minted, rotated or revoked. The
// index stops being trusted at once (so a just-minted key is looked up, not
// refused) and is reloaded before returning.
func (g *Guard) KeysChanged(ctx context.Context) {
	if g == nil || g.cfg.Index == nil {
		return
	}
	g.mu.Lock()
	g.idxGen++
	g.idxAt = time.Time{}
	g.mu.Unlock()
	_ = g.RefreshIndex(ctx)
}

// RunIndex loads the index now and then every interval until ctx ends.
// onErr (optional) is told about failed loads.
func (g *Guard) RunIndex(ctx context.Context, interval time.Duration, onErr func(error)) {
	if g == nil || g.cfg.Index == nil {
		return
	}
	load := func() {
		lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := g.RefreshIndex(lctx); err != nil && onErr != nil {
			onErr(err)
		}
	}
	load()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			load()
		}
	}
}

// KnownGood reports, from memory only, whether key is in the fresh index or
// validated recently. Callers in front of the guard (the pre-auth limiter)
// use it to exempt valid keys from per-address budgets.
func (g *Guard) KnownGood(key string) bool {
	if g == nil || key == "" {
		return false
	}
	kh := sha256.Sum256([]byte(key))
	now := g.cfg.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.indexFreshLocked(now) {
		_, ok := g.idx[kh]
		return ok
	}
	return g.knownGoodLocked(kh, now)
}

func (g *Guard) indexFreshLocked(now time.Time) bool {
	return g.cfg.Index != nil && g.idx != nil && !g.idxAt.IsZero() && now.Sub(g.idxAt) < g.cfg.IndexMaxAge
}

// errIndexInvalid is what an index refusal returns: the same text as the
// store's answer for an unknown key, so callers cannot tell them apart.
var errIndexInvalid = errors.New("auth: invalid api key")

// ValidateAPIKey satisfies Validator for callers with no client IP; only the
// negative cache applies.
func (g *Guard) ValidateAPIKey(ctx context.Context, key string) (auth.ValidatedKey, error) {
	return g.Validate(ctx, key, "")
}

// Validate checks key on behalf of clientIP ("" = unknown: no IP limiting).
func (g *Guard) Validate(ctx context.Context, key, clientIP string) (auth.ValidatedKey, error) {
	if g == nil {
		return auth.ValidatedKey{}, errors.New("authguard: nil guard")
	}
	// Failures are counted per address bucket - IPv4 as itself, IPv6 per
	// /64 - the same identity the rate limiters use, so rotating within a
	// /64 does not reset the budget.
	clientIP = ingest.BucketAddr(clientIP)
	now := g.cfg.Now()
	kh := sha256.Sum256([]byte(key))

	g.mu.Lock()
	// A key that validated recently is exempt from the per-IP block and the
	// global budget: both exist to stop guessing, and a known-good key is not
	// a guess. Without this, one address sending a stale or revoked key (a
	// cached page behind a shared NAT) blocked every valid key from that
	// address. The key is still checked against the store below.
	known := g.knownGoodLocked(kh, now)
	indexed := false
	if g.indexFreshLocked(now) {
		if _, indexed = g.idx[kh]; !indexed {
			// Not an unrevoked key: refuse from memory, no lookup, nothing
			// counted (it costs nothing to refuse).
			g.stats.IndexRejected++
			g.mu.Unlock()
			return auth.ValidatedKey{}, errIndexInvalid
		}
		known = true
	}
	if !known && g.ipBlockedLocked(clientIP, now) {
		g.stats.IPBlocked++
		g.mu.Unlock()
		return auth.ValidatedKey{}, ErrTooManyAttempts
	}
	if e, ok := g.neg[kh]; ok {
		if now.Before(e.expires) {
			// Not counted toward the IP budget: a cached refusal costs no
			// lookup, and counting it turned a repeated stale key into a
			// lockout of the address.
			g.stats.NegativeHits++
			g.mu.Unlock()
			return auth.ValidatedKey{}, e.err
		}
		delete(g.neg, kh)
	}
	if !known && g.globalSheddingLocked(now) {
		g.stats.GlobalShed++
		g.mu.Unlock()
		return auth.ValidatedKey{}, ErrTooManyAttempts
	}
	g.stats.StoreLookups++
	g.mu.Unlock()

	v, err := g.inner.ValidateAPIKey(ctx, key)
	if err == nil {
		g.mu.Lock()
		g.rememberGoodLocked(kh, now)
		g.mu.Unlock()
		return v, nil
	}
	if errors.Is(err, auth.ErrAuthUnavailable) || ctx.Err() != nil {
		return auth.ValidatedKey{}, err
	}
	g.mu.Lock()
	if len(g.neg) >= g.cfg.NegativeMax {
		g.evictNegLocked(now)
	}
	g.neg[kh] = negEntry{err: err, expires: now.Add(g.cfg.NegativeTTL)}
	delete(g.good, kh)
	if indexed {
		delete(g.idx, kh) // revoked (or its site deleted) since the last load
	}
	if !known {
		// A known key that now fails was revoked, not guessed.
		g.recordFailLocked(clientIP, now)
		g.recordGlobalFailLocked(now)
	}
	g.mu.Unlock()
	return auth.ValidatedKey{}, err
}

func (g *Guard) evictNegLocked(now time.Time) {
	for k, e := range g.neg {
		if !now.Before(e.expires) {
			delete(g.neg, k)
		}
	}
	if len(g.neg) >= g.cfg.NegativeMax {
		// Everything is still live: drop an arbitrary half rather than grow.
		n := 0
		for k := range g.neg {
			delete(g.neg, k)
			if n++; n >= g.cfg.NegativeMax/2 {
				break
			}
		}
	}
}

func (g *Guard) ipBlockedLocked(ip string, now time.Time) bool {
	if ip == "" || g.cfg.FailuresPerMinute < 0 {
		return false
	}
	e := g.ips[ip]
	if e == nil || now.Sub(e.start) >= window {
		return false
	}
	return e.fails >= g.cfg.FailuresPerMinute
}

func (g *Guard) recordFailLocked(ip string, now time.Time) {
	if ip == "" || g.cfg.FailuresPerMinute < 0 {
		return
	}
	e := g.ips[ip]
	if e == nil || now.Sub(e.start) >= window {
		if e == nil && len(g.ips) >= g.cfg.TrackedIPs {
			for k, v := range g.ips {
				if now.Sub(v.start) >= window {
					delete(g.ips, k)
				}
			}
			if len(g.ips) >= g.cfg.TrackedIPs {
				// Table full of live offenders: forget everything rather
				// than let an address sweep grow memory.
				g.ips = map[string]*ipEntry{}
			}
		}
		e = &ipEntry{start: now}
		g.ips[ip] = e
	}
	e.fails++
}

// globalSheddingLocked reports whether the instance-wide failure budget for
// the current window is spent.
func (g *Guard) globalSheddingLocked(now time.Time) bool {
	if g.cfg.GlobalFailuresPerSecond < 0 || now.Sub(g.globalStart) >= globalWindow {
		return false
	}
	return g.globalFails >= g.cfg.GlobalFailuresPerSecond
}

func (g *Guard) recordGlobalFailLocked(now time.Time) {
	if g.cfg.GlobalFailuresPerSecond < 0 {
		return
	}
	if now.Sub(g.globalStart) >= globalWindow {
		g.globalStart = now
		g.globalFails = 0
	}
	g.globalFails++
}

func (g *Guard) knownGoodLocked(kh [32]byte, now time.Time) bool {
	exp, ok := g.good[kh]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(g.good, kh)
		return false
	}
	return true
}

func (g *Guard) rememberGoodLocked(kh [32]byte, now time.Time) {
	if _, ok := g.good[kh]; !ok && len(g.good) >= g.cfg.KnownGoodMax {
		for k, exp := range g.good {
			if !now.Before(exp) {
				delete(g.good, k)
			}
		}
		if len(g.good) >= g.cfg.KnownGoodMax {
			// Full of live keys: start over rather than grow. The cost is
			// only that those keys wait for a quiet window under a flood.
			g.good = map[[32]byte]time.Time{}
		}
	}
	g.good[kh] = now.Add(g.cfg.KnownGoodTTL)
}
