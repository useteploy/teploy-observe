package tracking

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/neutron-build/neutron/go/nucleus"
	"github.com/useteploy/teploy-observe/internal/nucleustest"
	"github.com/useteploy/teploy-observe/internal/schema"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestListLinks_EmptySiteReturns200 locks in the contract that a fresh-install
// site (no rows in `tracked_links`) returns HTTP 200 with `[]`, never 500.
//
// Before the fix, internal/tracking/links.go queried `links` while migration
// 005_features.up.sql:180 creates `tracked_links` — every read tripped a
// "table not found" error and the handler 500'd. This test pins the table
// name match to the schema.
//
// We hit the live admin API at OBSERVE_URL (default http://localhost:3000).
// If the stack isn't running, the test skips rather than fails — matches
// the existing e2e pattern of "stack must be up" tests.
func TestListLinks_EmptySiteReturns200(t *testing.T) {
	base := os.Getenv("OBSERVE_URL")
	if base == "" {
		// Pin to IPv4 so we don't accidentally hit a co-tenant on ::1.
		base = "http://127.0.0.1:3000"
	}

	if !stackUp(t, base) {
		t.Skipf("observe stack not reachable at %s — skipping live API test", base)
	}

	token := login(t, base)

	// Use a guaranteed-empty site_id so we exercise the nil-slice path.
	const emptySite = "__links_empty__"
	req, err := http.NewRequest("GET", base+"/api/v1/links?site_id="+emptySite, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/links: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d (want 200), body = %s", resp.StatusCode, string(body))
	}

	if strings.TrimSpace(string(body)) == "null" {
		t.Fatalf(`body is literal "null" — must be "[]"`)
	}

	var arr []map[string]any
	if err := json.Unmarshal(body, &arr); err != nil {
		t.Fatalf("body is not a JSON array: %v (body=%s)", err, string(body))
	}

	if len(arr) != 0 {
		t.Fatalf("empty site returned %d links — expected 0", len(arr))
	}
}

func stackUp(t *testing.T, base string) bool {
	t.Helper()
	resp, err := http.Get(base + "/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func login(t *testing.T, base string) string {
	t.Helper()
	user := os.Getenv("OBSERVE_ADMIN_USER")
	if user == "" {
		user = "admin"
	}
	pass := os.Getenv("OBSERVE_ADMIN_PASSWORD")
	if pass == "" {
		// Same default as e2e/tests/helpers.ts ("observe" alone is under
		// the server's 8-char password floor and can never be booted).
		pass = "observe-e2e-pass"
	}
	body, _ := json.Marshal(map[string]string{"username": user, "password": pass})
	resp, err := http.Post(base+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("login post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("login: status %d, body %s", resp.StatusCode, string(body))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("login decode: %v", err)
	}
	if out.Token == "" {
		t.Fatalf("login returned empty token")
	}
	return out.Token
}

func TestRegisteredPixelsPersistClicks(t *testing.T) {
	ctx := context.Background()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := schema.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	svc := NewLinkService(db)
	tenant := fmt.Sprintf("pixel-%d", time.Now().UnixNano())
	link, err := svc.CreateLink(ctx, tenant, "site", "test", "https://example.com")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /t/{slug}/pixel.gif", svc.PixelHandler())
	mux.HandleFunc("GET /t/pixel.gif", svc.PixelHandler())
	for _, path := range []string{"/t/" + link.Slug + "/pixel.gif?slug=unknown", "/t/pixel.gif?slug=" + link.Slug, "/t/pixel.gif", "/t/deadbeef/pixel.gif"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/gif" || !bytes.Equal(w.Body.Bytes(), transparentGIF) || w.Header().Get("Cache-Control") == "" {
			t.Fatalf("pixel %s: %d %v", path, w.Code, w.Header())
		}
	}
	links, err := svc.ListLinks(ctx, tenant, "site")
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links[0].ClickCount != "2" {
		t.Fatalf("clicks=%+v", links)
	}
}

func TestPixelMissingOrMalformedIdentityStillServesGIF(t *testing.T) {
	svc := NewLinkService(nil) // Invalid identity must not touch storage.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /t/{slug}/pixel.gif", svc.PixelHandler())
	mux.HandleFunc("GET /t/pixel.gif", svc.PixelHandler())
	for _, path := range []string{"/t/pixel.gif", "/t/pixel.gif?slug=invalid", "/t/not-hex!/pixel.gif?slug=12345678", "/t/pixel.gif?slug=0123456789"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), transparentGIF) {
			t.Fatalf("pixel %s: %d %q", path, w.Code, w.Body.Bytes())
		}
	}
}

// Security audit 2026-12 (O-3): client-controlled headers are capped before
// they are stored.
func TestClickFieldsAreCapped(t *testing.T) {
	req := httptest.NewRequest("GET", "/t/0123456789abcdef/pixel.gif", nil)
	req.Header.Set("Referer", "https://example.com/"+strings.Repeat("r", 100_000))
	req.Header.Set("User-Agent", strings.Repeat("u", 100_000))
	req.Header.Set("CF-IPCountry", strings.Repeat("c", 1000))
	ref, country, ua := clickFields(req)
	if len(ref) != maxReferrerBytes || len(ua) != maxUserAgentBytes || len(country) != maxCountryBytes {
		t.Fatalf("lengths: referrer %d, ua %d, country %d", len(ref), len(ua), len(country))
	}
	// A multi-byte rune straddling the cut is dropped, never split.
	if got := truncateUTF8("abé", 3); got != "ab" {
		t.Fatalf("truncateUTF8 split a rune: %q", got)
	}
}

// Security audit 2026-12 (O-3) and review item 4: with every budget spent,
// a known link still redirects (from the index, no database: the service has
// none here, so any lookup or insert would be visible) and its pixel still
// serves the GIF; an unknown slug is a 404 without a lookup while the index
// is current, and a 503 - not a 404 for a link that may exist - while it is
// not. A malformed slug never gets that far.
func TestOverBudgetHitsStillRedirectAndSkipStorage(t *testing.T) {
	refuse := func(*http.Request) bool { return false }
	svc := NewLinkService(nil)
	svc.AllowLookup, svc.AllowClick, svc.AllowPixel = refuse, refuse, refuse
	mux := http.NewServeMux()
	mux.HandleFunc("GET /t/{slug}/pixel.gif", svc.PixelHandler())
	mux.HandleFunc("GET /l/{slug}", svc.ClickHandler())
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}

	// No index loaded yet (store unreachable since boot): unknown slugs 503.
	if w := get("/l/0123456789abcdef"); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("unknown slug without an index: %d", w.Code)
	}

	svc.mu.Lock()
	svc.idx = map[string]linkTarget{"deadbeef": {LinkID: "l1", TenantID: "t", Destination: "https://example.com/landing"}}
	svc.idxAt = time.Now()
	svc.mu.Unlock()

	for i := 0; i < 100; i++ {
		w := get("/l/deadbeef")
		if w.Code != http.StatusFound || w.Header().Get("Location") != "https://example.com/landing" {
			t.Fatalf("over-budget redirect %d: %d %q", i, w.Code, w.Header().Get("Location"))
		}
		if w := get("/t/deadbeef/pixel.gif"); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), transparentGIF) {
			t.Fatalf("pixel: %d", w.Code)
		}
	}
	if w := get("/l/0123456789abcdef"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown slug with a current index: %d, want 404", w.Code)
	}
	if w := get("/l/not-a-slug"); w.Code != http.StatusNotFound {
		t.Fatalf("malformed slug: %d", w.Code)
	}
}

// Against a real store: a link created through the service redirects from
// the index with lookups refused, LoadIndex picks up a link created behind
// the service's back, and recording follows its own budget - the pixel's
// separate from the redirect's.
func TestLinkIndexAndSeparateRecordingBudgets(t *testing.T) {
	ctx := context.Background()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := schema.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	svc := NewLinkService(db)
	tenant := fmt.Sprintf("idx-%d", time.Now().UnixNano())
	link, err := svc.CreateLink(ctx, tenant, "site", "own", "https://example.com/own")
	if err != nil {
		t.Fatal(err)
	}
	other := NewLinkService(db) // another instance
	foreign, err := other.CreateLink(ctx, tenant, "site", "foreign", "https://example.com/foreign")
	if err != nil {
		t.Fatal(err)
	}

	clicks, pixels := 0, 0
	svc.AllowLookup = func(*http.Request) bool { return false }
	svc.AllowClick = func(*http.Request) bool { clicks++; return clicks <= 1 }
	svc.AllowPixel = func(*http.Request) bool { pixels++; return pixels <= 2 }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /t/{slug}/pixel.gif", svc.PixelHandler())
	mux.HandleFunc("GET /l/{slug}", svc.ClickHandler())
	get := func(path string) int {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Code
	}
	if code := get("/l/" + foreign.Slug); code != http.StatusServiceUnavailable {
		t.Fatalf("foreign link before any index load, lookups refused: %d", code)
	}
	if err := svc.LoadIndex(ctx); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{link.Slug, foreign.Slug} {
		for i := 0; i < 3; i++ {
			if code := get("/l/" + slug); code != http.StatusFound {
				t.Fatalf("redirect %s: %d", slug, code)
			}
		}
	}
	for i := 0; i < 3; i++ {
		get("/t/" + link.Slug + "/pixel.gif")
	}
	links, err := svc.ListLinks(ctx, tenant, "site")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, l := range links {
		got[l.Slug] = l.ClickCount
	}
	// own: 1 recorded redirect + 2 recorded pixels; foreign: none recorded
	// (the redirect budget was spent by then), but all three redirected.
	if got[link.Slug] != "3" || got[foreign.Slug] != "0" {
		t.Fatalf("recorded clicks: %v", got)
	}
}

// New slugs are 64-bit (16 hex digits); legacy 8-digit slugs stay valid.
func TestSlugsAre64Bit(t *testing.T) {
	s, err := generateSlug()
	if err != nil || len(s) != 16 || !validSlug(s) {
		t.Fatalf("slug %q err %v", s, err)
	}
	if !validSlug("deadbeef") || validSlug("0123456789") {
		t.Fatal("slug validation")
	}
}

// Re-review item 5: only a real miss is a 404. A store error while looking a
// slug up is answered 503 with Retry-After - the link may well exist - and
// the pixel still serves its GIF.
func TestSlugLookupStoreErrorIs503NotMiss(t *testing.T) {
	ctx := context.Background()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Apply(ctx, db); err != nil {
		db.Close()
		t.Fatal(err)
	}
	svc := NewLinkService(db)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /t/{slug}/pixel.gif", svc.PixelHandler())
	mux.HandleFunc("GET /l/{slug}", svc.ClickHandler())
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}

	if w := get("/l/0123456789abcdef"); w.Code != http.StatusNotFound {
		t.Fatalf("real miss: %d, want 404", w.Code)
	}
	if _, err := svc.GetLinkBySlug(ctx, "0123456789abcdef"); !errors.Is(err, ErrLinkNotFound) {
		t.Fatalf("GetLinkBySlug on a miss: %v, want ErrLinkNotFound", err)
	}

	db.Close() // the store is now unreachable
	w := get("/l/fedcba9876543210")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("store error: %d (Retry-After %q), want 503 with Retry-After", w.Code, w.Header().Get("Retry-After"))
	}
	if _, err := svc.GetLinkBySlug(ctx, "fedcba9876543210"); err == nil || errors.Is(err, ErrLinkNotFound) {
		t.Fatalf("GetLinkBySlug on a store error: %v, want a non-miss error", err)
	}
	if w := get("/t/fedcba9876543210/pixel.gif"); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), transparentGIF) {
		t.Fatalf("pixel on a store error: %d", w.Code)
	}
}

// Re-review item 6: LoadIndex replaces the index with what the store holds.
// After a restore to an older backup, a link the store no longer has must
// stop redirecting once the index reloads, not live on in memory.
func TestLoadIndexDropsLinksTheStoreNoLongerHas(t *testing.T) {
	ctx := context.Background()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := schema.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	svc := NewLinkService(db)
	tenant := fmt.Sprintf("restore-%d", time.Now().UnixNano())
	kept, err := svc.CreateLink(ctx, tenant, "site", "kept", "https://example.com/kept")
	if err != nil {
		t.Fatal(err)
	}
	// A link the index holds but the store does not: what a restore to a
	// backup taken before it was created leaves behind.
	const gone = "abcdefabcdefabcd"
	svc.remember(gone, linkTarget{LinkID: "gone", TenantID: tenant, Destination: "https://example.com/gone"})

	svc.AllowLookup = func(*http.Request) bool { return false }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /l/{slug}", svc.ClickHandler())
	get := func(slug string) int {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/l/"+slug, nil))
		return w.Code
	}
	if code := get(gone); code != http.StatusFound {
		t.Fatalf("before reload: %d", code)
	}
	if err := svc.LoadIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if code := get(gone); code != http.StatusNotFound {
		t.Fatalf("link missing from the store after reload: %d, want 404", code)
	}
	if code := get(kept.Slug); code != http.StatusFound {
		t.Fatalf("link in the store after reload: %d, want 302", code)
	}
}

// A link remembered while a load runs (created on this instance after the
// load's query was taken) survives that load.
func TestLoadIndexKeepsLinksRememberedDuringTheLoad(t *testing.T) {
	ctx := context.Background()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := schema.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	svc := NewLinkService(db)
	const fresh = "1234567812345678"
	svc.remember(fresh, linkTarget{LinkID: "fresh", TenantID: "t", Destination: "https://example.com/fresh"})
	svc.mu.Lock()
	svc.added[fresh] = time.Now().Add(time.Hour) // as if remembered after the load began
	svc.mu.Unlock()
	if err := svc.LoadIndex(ctx); err != nil {
		t.Fatal(err)
	}
	svc.mu.RLock()
	_, ok := svc.idx[fresh]
	svc.mu.RUnlock()
	if !ok {
		t.Fatal("a link remembered during the load was dropped")
	}
}
