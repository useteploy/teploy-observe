package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// staticValidator answers every lookup with one stored scope set, so the
// middleware's capability decision can be exercised without a store.
type staticValidator struct{ scopes string }

func (f *staticValidator) ValidateAPIKey(_ context.Context, _ string) (ValidatedKey, error) {
	return ValidatedKey{SiteID: "site-o6", Scopes: f.scopes}, nil
}

// serverOnlyIngestRoutes are keyed ingest routes a key copied out of a public
// page must never reach (security audit 2026-12, O-6): backdated import, host
// metrics that drive alerts, LLM cost records, log batches, OTLP and the flag
// targeting rules.
var serverOnlyIngestRoutes = []struct{ method, path string }{
	{http.MethodPost, "/api/v1/events/import"},
	{http.MethodPost, "/api/v1/infra/report"},
	{http.MethodPost, "/api/v1/llm/ingest"},
	{http.MethodPost, "/api/v1/logs/batch"},
	{http.MethodPost, "/api/v1/v1/traces"},
	{http.MethodPost, "/v1/traces"},
	{http.MethodPost, "/v1/logs"},
	{http.MethodPost, "/api/v1/experiments/metric"},
	{http.MethodPost, "/api/v1/persons/properties"},
	{http.MethodGet, "/api/v1/flags/config"},
	// A path the mux cleans before routing must not sneak past the allowlist.
	{http.MethodPost, "/api/v1/events/../events/import"},
	{http.MethodPost, "/api/v1/errors/../../events/import"},
}

// browserIngestRoutes are what the tracker snippet and the browser SDK post.
var browserIngestRoutes = []struct{ method, path string }{
	{http.MethodPost, "/api/v1/events"},
	{http.MethodPost, "/api/v1/events/batch"},
	{http.MethodPost, "/api/v1/errors"},
	{http.MethodPost, "/api/v1/logs"},
	{http.MethodPost, "/api/v1/replays"},
	{http.MethodPost, "/api/v1/experiments/expose"},
	{http.MethodPost, "/api/v1/experiments/convert"},
}

func serve(t *testing.T, scopes, method, path string) (int, bool) {
	t.Helper()
	ran := false
	h := APIKeyAuthMiddleware(&staticValidator{scopes: scopes})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ran = true
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-API-Key", "obs_test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, ran
}

// TestBrowserKeyIsConfinedToBrowserRoutes is the O-6 regression: a browser
// key reaches only the allowlisted routes, and every server-only ingest route
// answers 403 without running the handler.
func TestBrowserKeyIsConfinedToBrowserRoutes(t *testing.T) {
	for _, r := range browserIngestRoutes {
		if code, ran := serve(t, ScopeBrowser, r.method, r.path); !ran || code != http.StatusNoContent {
			t.Errorf("browser key on %s %s: status %d ran=%v, want the handler to run", r.method, r.path, code, ran)
		}
	}
	for _, r := range serverOnlyIngestRoutes {
		code, ran := serve(t, ScopeBrowser, r.method, r.path)
		if ran || code != http.StatusForbidden {
			t.Errorf("browser key on %s %s: status %d ran=%v, want 403 and no handler", r.method, r.path, code, ran)
		}
	}
}

// TestServerKeyKeepsEveryIngestRoute pins the compatibility half: existing
// keys (telemetry) are server keys and keep the routes the browser scope
// withholds, so no deployed backend breaks when the scope lands.
func TestServerKeyKeepsEveryIngestRoute(t *testing.T) {
	for _, r := range serverOnlyIngestRoutes {
		if code, ran := serve(t, ScopeTelemetry, r.method, r.path); !ran || code != http.StatusNoContent {
			t.Errorf("server key on %s %s: status %d ran=%v, want the handler to run", r.method, r.path, code, ran)
		}
	}
}

// TestBrowserScopeCannotBeWidenedByMethod: the allowlist is "METHOD path", so
// a browser key cannot turn an allowed path into a read of something else.
func TestBrowserScopeCannotBeWidenedByMethod(t *testing.T) {
	if BrowserKeyAllowed(http.MethodGet, "/api/v1/events") {
		t.Fatal("GET /api/v1/events is not a browser route")
	}
	if BrowserKeyAllowed(http.MethodPost, "/api/v1/events/batch/") {
		t.Fatal("a trailing slash must not match the allowlist")
	}
	if BrowserKeyAllowed(http.MethodPost, "/API/V1/EVENTS/BATCH") {
		t.Fatal("matching must be case-sensitive")
	}
}

// TestPublishOnlyKeyStaysRefused keeps R07 intact: the browser branch must not
// turn a publish-only key into an ingest credential.
func TestPublishOnlyKeyStaysRefused(t *testing.T) {
	code, ran := serve(t, ScopePublish, http.MethodPost, "/api/v1/events/batch")
	if ran || code != http.StatusForbidden {
		t.Fatalf("publish-only key: status %d ran=%v, want 403", code, ran)
	}
}

// TestNormalizeScopes_BrowserIsBrowserOnly: the public key cannot carry the
// server or publish capability alongside "browser".
func TestNormalizeScopes_BrowserIsBrowserOnly(t *testing.T) {
	got, err := NormalizeScopes([]string{ScopeBrowser, ScopeBrowser})
	if err != nil || len(got) != 1 || got[0] != ScopeBrowser {
		t.Fatalf("browser-only scopes: %v err=%v", got, err)
	}
	for _, combo := range [][]string{
		{ScopeBrowser, ScopePublish},
		{ScopePublish, ScopeBrowser},
		{ScopeTelemetry, ScopeBrowser},
	} {
		if _, err := NormalizeScopes(combo); err == nil {
			t.Errorf("accepted a browser key with extra capabilities: %v", combo)
		} else if !strings.Contains(err.Error(), ScopeBrowser) {
			t.Errorf("error should name the browser scope: %v", err)
		}
	}
	// The pre-existing shapes are unchanged.
	if got, err := NormalizeScopes(nil); err != nil || len(got) != 1 || got[0] != ScopeTelemetry {
		t.Fatalf("default scopes changed: %v err=%v", got, err)
	}
	if got, err := NormalizeScopes([]string{ScopeTelemetry, ScopePublish}); err != nil || len(got) != 2 {
		t.Fatalf("telemetry+publish stopped being accepted: %v err=%v", got, err)
	}
}

// TestAPIKeyBrowserScope_O6 is the store-backed half: a browser key round-trips
// its scope, so the middleware sees exactly "browser" for it.
func TestAPIKeyBrowserScope_O6(t *testing.T) {
	ctx, db, done := connect(t)
	defer done()
	svc := testService(db)

	site := uniqueSite("o6browser")
	if _, err := db.SQL().Exec(ctx,
		`INSERT INTO sites (site_id, tenant_id, domain, name, created_at, session_salt)
		 VALUES ($1, 'default', '', 'browser scope test', $2, $3)`,
		site, strconv.FormatInt(time.Now().UnixMilli(), 10), site+"-salt",
	); err != nil {
		t.Fatalf("plant site: %v", err)
	}

	plaintext, info, err := svc.CreateAPIKey(ctx, site, "tracker", []string{ScopeBrowser})
	if err != nil {
		t.Fatalf("create browser key: %v", err)
	}
	if len(info.Scopes) != 1 || info.Scopes[0] != ScopeBrowser {
		t.Fatalf("browser key scopes: %v", info.Scopes)
	}
	validated, err := svc.ValidateAPIKey(ctx, plaintext)
	if err != nil {
		t.Fatalf("validate browser key: %v", err)
	}
	if !IngestScopeAllows(validated.Scopes, http.MethodPost, "/api/v1/events/batch") {
		t.Fatalf("browser key cannot post the tracker batch: %q", validated.Scopes)
	}
	if IngestScopeAllows(validated.Scopes, http.MethodPost, "/api/v1/events/import") {
		t.Fatalf("browser key reaches historical import: %q", validated.Scopes)
	}

	// The listing shows the scope, so the dashboard can tell key kinds apart.
	keys, err := svc.ListAPIKeys(ctx, site)
	if err != nil || len(keys) != 1 || len(keys[0].Scopes) != 1 || keys[0].Scopes[0] != ScopeBrowser {
		t.Fatalf("list scopes: %+v err=%v", keys, err)
	}

	if _, _, err := svc.CreateAPIKey(ctx, site, "widened", []string{ScopeBrowser, ScopePublish}); err == nil {
		t.Fatal("minted a browser key that can publish")
	}
}
