package tracking

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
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
type LinkService struct {
	DB *nucleus.Client
	// AllowRecord, when set, is consulted before an unauthenticated
	// redirect or pixel hit does any database work (security audit 2026-12,
	// O-3). The pixel still answers with its GIF when refused; the redirect
	// answers 429. nil allows everything (tests, embedded use).
	AllowRecord func(r *http.Request) bool
}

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

func (s *LinkService) allowed(r *http.Request) bool {
	return s.AllowRecord == nil || s.AllowRecord(r)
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

// GetLinkBySlug finds a tracked link by its slug.
func (s *LinkService) GetLinkBySlug(ctx context.Context, slug string) (TrackedLink, error) {
	link, err := nucleus.QueryOne[TrackedLink](ctx, s.DB.SQL(),
		`SELECT link_id, tenant_id, site_id, name, destination, slug, click_count, created_at, version
		 FROM tracked_links WHERE slug = $1`,
		slug,
	)
	if err != nil {
		return TrackedLink{}, fmt.Errorf("tracking: get link by slug: %w", err)
	}
	return link, nil
}

// RecordClick records a click event for a link identified by slug.
// It inserts a click row and re-inserts the link with an incremented click_count
// and higher version so the ReplacingMergeTree collapses the old row.
func (s *LinkService) RecordClick(ctx context.Context, slug, referrer, country, browser, device string) error {
	referrer = truncateUTF8(referrer, maxReferrerBytes)
	country = truncateUTF8(country, maxCountryBytes)
	browser = truncateUTF8(browser, maxUserAgentBytes)
	device = truncateUTF8(device, maxUserAgentBytes)
	link, err := s.GetLinkBySlug(ctx, slug)
	if err != nil {
		return fmt.Errorf("tracking: record click: %w", err)
	}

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

// ClickHandler returns an http.HandlerFunc that looks up a link by slug from the
// URL path, records a click, and issues a 302 redirect to the destination URL.
// The slug is expected as the last path segment.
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
		if !s.allowed(r) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}

		link, err := s.GetLinkBySlug(r.Context(), slug)
		if err != nil {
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

		referrer, country, browser := clickFields(r)
		_ = s.RecordClick(r.Context(), slug, referrer, country, browser, "")

		http.Redirect(w, r, link.Destination, http.StatusFound)
	}
}

// PixelHandler returns an http.HandlerFunc that serves a 1x1 transparent GIF
// and records the request as a tracking event in the link_clicks table.
// Register GET /t/{slug}/pixel.gif. The legacy GET /t/pixel.gif?slug=...
// form is also supported; a path slug takes precedence over the query.
func (s *LinkService) PixelHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		if slug == "" {
			slug = r.URL.Query().Get("slug")
		}

		if validSlug(slug) && s.allowed(r) {
			referrer, country, browser := clickFields(r)
			_ = s.RecordClick(r.Context(), slug, referrer, country, browser, "")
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
