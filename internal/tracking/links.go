package tracking

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"
)

// 1x1 transparent GIF (43 bytes).
var transparentGIF = []byte{
	0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x01, 0x00,
	0x01, 0x00, 0x80, 0x00, 0x00, 0xff, 0xff, 0xff,
	0x00, 0x00, 0x00, 0x21, 0xf9, 0x04, 0x01, 0x00,
	0x00, 0x00, 0x00, 0x2c, 0x00, 0x00, 0x00, 0x00,
	0x01, 0x00, 0x01, 0x00, 0x00, 0x02, 0x02, 0x44,
	0x01, 0x00, 0x3b,
}

// LinkService handles tracked link operations backed by Nucleus.
//
// The public redirect (/l/{slug}) and pixel (/t/{slug}/pixel.gif) resolve
// slugs from an in-memory index of every tracked link (LoadIndex/RunIndex;
// CreateLink adds to it), so a redirect never depends on a budget: a known
// slug always redirects, and only recording the click is budgeted. A slug
// the index does not hold (a link created on another instance since the
// last refresh, or junk) costs a database lookup only within AllowLookup.
type LinkService struct {
	DB *nucleus.Client
	// Budgets for unauthenticated hits (security audit 2026-12, O-3; review
	// item 4). nil allows everything (tests, embedded use).
	//   AllowLookup: a database lookup for a slug missing from the index.
	//   AllowClick:  recording a redirect's click (the redirect itself is
	//                never refused).
	//   AllowPixel:  recording a pixel hit. Separate and larger: mail
	//                proxies fetch images for many recipients from a few
	//                addresses.
	AllowLookup func(r *http.Request) bool
	AllowClick  func(r *http.Request) bool
	AllowPixel  func(r *http.Request) bool

	mu    sync.RWMutex
	idx   map[string]linkTarget
	idxAt time.Time
	// added records when remember last put each slug in idx, so a load
	// keeps only the entries added while it ran (see LoadIndex).
	added map[string]time.Time
}

// linkTarget is what a public hit needs about a link.
type linkTarget struct {
	LinkID      string
	TenantID    string
	Destination string
}

// indexMaxAge is how long a loaded index counts as current. While it is,
// a slug missing from it is answered 404 once the lookup budget is spent;
// past it (the store has been unreachable) such a hit answers 503.
const indexMaxAge = 5 * time.Minute

// errLookupRefused: the slug is not in a current index and the lookup
// budget is spent.
var errLookupRefused = fmt.Errorf("tracking: slug lookup refused by budget")

// Stored header caps (security audit 2026-12, O-3): the pixel and redirect
// are public, and a client controls these headers (up to the server's 1 MB
// header limit), so each one is truncated before it is written.
const (
	maxReferrerBytes  = 2048
	maxUserAgentBytes = 512
	maxCountryBytes   = 8
)

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// clickFields extracts the stored click attributes from r, capped.
func clickFields(r *http.Request) (referrer, country, browser string) {
	return truncateUTF8(r.Referer(), maxReferrerBytes),
		truncateUTF8(r.Header.Get("CF-IPCountry"), maxCountryBytes),
		truncateUTF8(r.UserAgent(), maxUserAgentBytes)
}

func allow(fn func(*http.Request) bool, r *http.Request) bool {
	return fn == nil || fn(r)
}

// LoadIndex replaces the slug index with the links the store holds, so a
// link the store no longer has (after a restore to an older backup) stops
// resolving. Entries remembered while the load ran - a link created or
// looked up meanwhile - are kept, since the query may not have seen them.
func (s *LinkService) LoadIndex(ctx context.Context) error {
	start := time.Now()
	rows, err := nucleus.Query[TrackedLink](ctx, s.DB.SQL(),
		`SELECT link_id, tenant_id, site_id, name, destination, slug, click_count, created_at, version FROM tracked_links`)
	if err != nil {
		return fmt.Errorf("tracking: load link index: %w", err)
	}
	m := make(map[string]linkTarget, len(rows))
	for _, l := range rows {
		m[l.Slug] = linkTarget{LinkID: l.LinkID, TenantID: l.TenantID, Destination: l.Destination}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for slug, at := range s.added {
		if at.Before(start) {
			delete(s.added, slug)
			continue
		}
		if _, ok := m[slug]; !ok {
			m[slug] = s.idx[slug]
		}
	}
	s.idx = m
	s.idxAt = time.Now()
	return nil
}

// RunIndex loads the index now and then every interval until ctx ends.
func (s *LinkService) RunIndex(ctx context.Context, interval time.Duration, onErr func(error)) {
	load := func() {
		lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := s.LoadIndex(lctx); err != nil && onErr != nil {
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

func (s *LinkService) remember(slug string, t linkTarget) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idx == nil {
		s.idx = map[string]linkTarget{}
	}
	if s.added == nil {
		s.added = map[string]time.Time{}
	}
	s.idx[slug] = t
	s.added[slug] = time.Now()
}

// resolve finds slug's link: from the index, else (within AllowLookup) from
// the store. found=false with a nil error means "no such link"; an error
// means the answer is unknown (lookup refused without a current index, or
// the store failed).
func (s *LinkService) resolve(r *http.Request, slug string) (linkTarget, bool, error) {
	s.mu.RLock()
	t, ok := s.idx[slug]
	current := s.idx != nil && time.Since(s.idxAt) < indexMaxAge
	s.mu.RUnlock()
	if ok {
		return t, true, nil
	}
	if !allow(s.AllowLookup, r) {
		if current {
			return linkTarget{}, false, nil
		}
		return linkTarget{}, false, errLookupRefused
	}
	if s.DB == nil {
		return linkTarget{}, false, nil
	}
	link, err := s.GetLinkBySlug(r.Context(), slug)
	if errors.Is(err, ErrLinkNotFound) {
		return linkTarget{}, false, nil
	}
	if err != nil {
		// The store failed: the link may exist, so this is not a miss.
		return linkTarget{}, false, err
	}
	t = linkTarget{LinkID: link.LinkID, TenantID: link.TenantID, Destination: link.Destination}
	s.remember(slug, t)
	return t, true, nil
}

func NewLinkService(db *nucleus.Client) *LinkService {
	return &LinkService{DB: db}
}

// TrackedLink represents a shortened/tracked link stored in the links table.
type TrackedLink struct {
	LinkID      string `db:"link_id"`
	TenantID    string `db:"tenant_id"`
	SiteID      string `db:"site_id"`
	Name        string `db:"name"`
	Destination string `db:"destination"`
	Slug        string `db:"slug"`
	ClickCount  string `db:"click_count"`
	CreatedAt   string `db:"created_at"`
	Version     string `db:"version"`
}

// LinkClick represents a single click event on a tracked link.
type LinkClick struct {
	ClickID   string `db:"click_id"`
	TenantID  string `db:"tenant_id"`
	LinkID    string `db:"link_id"`
	Timestamp int64  `db:"timestamp"`
	Referrer  string `db:"referrer"`
	Country   string `db:"country"`
	Browser   string `db:"browser"`
	Device    string `db:"device"`
}

// generateID returns a random hex string of the given byte length (output is 2x chars).
func generateID(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("tracking: generate id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// generateSlug returns a random 16-hex-character (64-bit) slug. Slugs were
// 32-bit before security audit 2026-12 (O-3), which made the public /l/ and
// /t/ namespace enumerable; links minted then keep their 8-character slug.
func generateSlug() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("tracking: generate slug: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// CreateLink creates a new tracked link with a random 16-char slug.
func (s *LinkService) CreateLink(ctx context.Context, tenantID, siteID, name, destination string) (TrackedLink, error) {
	if !validDestination(destination) {
		return TrackedLink{}, fmt.Errorf("tracking: destination must be an absolute http(s) URL")
	}

	linkID, err := generateID(16)
	if err != nil {
		return TrackedLink{}, err
	}

	slug, err := generateSlug()
	if err != nil {
		return TrackedLink{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339)

	link := TrackedLink{
		LinkID:      linkID,
		TenantID:    tenantID,
		SiteID:      siteID,
		Name:        name,
		Destination: destination,
		Slug:        slug,
		ClickCount:  "0",
		CreatedAt:   now,
		Version:     "1",
	}

	_, err = s.DB.SQL().Exec(ctx,
		`INSERT INTO tracked_links (link_id, tenant_id, site_id, name, destination, slug, click_count, created_at, version)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		link.LinkID, link.TenantID, link.SiteID, link.Name, link.Destination,
		link.Slug, link.ClickCount, link.CreatedAt, link.Version,
	)
	if err != nil {
		return TrackedLink{}, fmt.Errorf("tracking: create link: %w", err)
	}
	s.remember(link.Slug, linkTarget{LinkID: link.LinkID, TenantID: link.TenantID, Destination: link.Destination})

	return link, nil
}

// ListLinks returns all tracked links for a given site.
func (s *LinkService) ListLinks(ctx context.Context, tenantID, siteID string) ([]TrackedLink, error) {
	links, err := nucleus.Query[TrackedLink](ctx, s.DB.SQL(),
		`SELECT link_id, tenant_id, site_id, name, destination, slug, click_count, created_at, version
		 FROM tracked_links WHERE tenant_id = $1 AND site_id = $2 ORDER BY created_at DESC`,
		tenantID, siteID,
	)
	if err != nil {
		return nil, fmt.Errorf("tracking: list links: %w", err)
	}

	// Derive click counts from the append-only link_clicks table (exact and
	// concurrency-safe) rather than trusting the denormalized click_count column.
	type clickCount struct {
		LinkID string `db:"link_id"`
		Count  int64  `db:"count"`
	}
	counts, err := nucleus.Query[clickCount](ctx, s.DB.SQL(),
		`SELECT link_id, COUNT(*) AS count FROM link_clicks WHERE tenant_id = $1 GROUP BY link_id`,
		tenantID,
	)
	if err == nil {
		byID := make(map[string]int64, len(counts))
		for _, c := range counts {
			byID[c.LinkID] = c.Count
		}
		for i := range links {
			links[i].ClickCount = fmt.Sprintf("%d", byID[links[i].LinkID])
		}
	}
	return links, nil
}

// ErrLinkNotFound: no tracked link has the slug. Any other GetLinkBySlug
// error is the store failing, not a miss.
var ErrLinkNotFound = errors.New("tracking: link not found")

// GetLinkBySlug finds a tracked link by its slug. A miss is ErrLinkNotFound.
func (s *LinkService) GetLinkBySlug(ctx context.Context, slug string) (TrackedLink, error) {
	links, err := nucleus.Query[TrackedLink](ctx, s.DB.SQL(),
		`SELECT link_id, tenant_id, site_id, name, destination, slug, click_count, created_at, version
		 FROM tracked_links WHERE slug = $1`,
		slug,
	)
	if err != nil {
		return TrackedLink{}, fmt.Errorf("tracking: get link by slug: %w", err)
	}
	if len(links) == 0 {
		return TrackedLink{}, ErrLinkNotFound
	}
	return links[0], nil
}

// RecordClick records a click event for a link identified by slug.
// It inserts a click row and re-inserts the link with an incremented click_count
// and higher version so the ReplacingMergeTree collapses the old row.
func (s *LinkService) RecordClick(ctx context.Context, slug, referrer, country, browser, device string) error {
	link, err := s.GetLinkBySlug(ctx, slug)
	if err != nil {
		return fmt.Errorf("tracking: record click: %w", err)
	}
	return s.recordClick(ctx, linkTarget{LinkID: link.LinkID, TenantID: link.TenantID}, referrer, country, browser, device)
}

// recordClick inserts the click row for an already resolved link.
func (s *LinkService) recordClick(ctx context.Context, link linkTarget, referrer, country, browser, device string) error {
	if s.DB == nil {
		return nil
	}
	referrer = truncateUTF8(referrer, maxReferrerBytes)
	country = truncateUTF8(country, maxCountryBytes)
	browser = truncateUTF8(browser, maxUserAgentBytes)
	device = truncateUTF8(device, maxUserAgentBytes)

	clickID, err := generateID(16)
	if err != nil {
		return err
	}

	now := time.Now().UTC().UnixMilli()

	// Insert click event.
	_, err = s.DB.SQL().Exec(ctx,
		`INSERT INTO link_clicks (click_id, tenant_id, link_id, timestamp, referrer, country, browser, device)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		clickID, link.TenantID, link.LinkID, now, referrer, country, browser, device,
	)
	if err != nil {
		return fmt.Errorf("tracking: insert click: %w", err)
	}

	// click_count is derived at read time from the append-only link_clicks table
	// (see ListLinks), so we no longer maintain a denormalized counter here — a
	// read-modify-write re-insert into a ReplacingMergeTree structurally loses
	// concurrent increments.
	return nil
}

// validDestination requires an absolute http(s) URL with a host, rejecting
// javascript:/data:/file:/relative/empty values.
func validDestination(dest string) bool {
	u, err := url.Parse(dest)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// ClickHandler returns an http.HandlerFunc that resolves the slug from the
// URL path, records a click when the budget allows, and issues a 302 to the
// destination. A known link always redirects: an over-budget hit only goes
// unrecorded.
func (s *LinkService) ClickHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		if slug == "" {
			http.Error(w, "missing slug", http.StatusBadRequest)
			return
		}
		if !validSlug(slug) {
			http.Error(w, "link not found", http.StatusNotFound)
			return
		}
		link, found, err := s.resolve(r, slug)
		if err != nil {
			// The index is not current and the lookup budget is spent, or
			// the store failed: the link may well exist, so this is not a 404.
			w.Header().Set("Retry-After", "5")
			http.Error(w, "link temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		if !found {
			http.Error(w, "link not found", http.StatusNotFound)
			return
		}

		// Defense in depth: reject a non-http(s) destination even for legacy rows
		// created before validation existed (closes the open-redirect / scheme
		// abuse vector).
		if !validDestination(link.Destination) {
			http.Error(w, "invalid destination", http.StatusBadRequest)
			return
		}

		if allow(s.AllowClick, r) {
			referrer, country, browser := clickFields(r)
			_ = s.recordClick(r.Context(), link, referrer, country, browser, "")
		}

		http.Redirect(w, r, link.Destination, http.StatusFound)
	}
}

// PixelHandler returns an http.HandlerFunc that serves a 1x1 transparent GIF
// and records the request as a tracking event in the link_clicks table.
// Register GET /t/{slug}/pixel.gif. The legacy GET /t/pixel.gif?slug=...
// form is also supported; a path slug takes precedence over the query. The
// GIF is served whatever happens to the recording.
func (s *LinkService) PixelHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		if slug == "" {
			slug = r.URL.Query().Get("slug")
		}

		if validSlug(slug) {
			if link, found, err := s.resolve(r, slug); err == nil && found && allow(s.AllowPixel, r) {
				referrer, country, browser := clickFields(r)
				_ = s.recordClick(r.Context(), link, referrer, country, browser, "")
			}
		}

		w.Header().Set("Content-Type", "image/gif")
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		w.WriteHeader(http.StatusOK)
		w.Write(transparentGIF)
	}
}

// Slugs issued by CreateLink are eight random bytes encoded as sixteen hex
// digits; links created before that carry four bytes (eight digits).
func validSlug(slug string) bool {
	if len(slug) != 8 && len(slug) != 16 {
		return false
	}
	_, err := hex.DecodeString(slug)
	return err == nil
}
