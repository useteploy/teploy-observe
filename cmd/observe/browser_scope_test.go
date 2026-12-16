package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/neutron"
	"github.com/useteploy/teploy-observe/internal/auth"
	"github.com/useteploy/teploy-observe/internal/flags"
	"github.com/useteploy/teploy-observe/internal/ingest"
)

// scopedKey stands in for the key store: every lookup answers one scope set.
type scopedKey struct{ scopes string }

func (k scopedKey) ValidateAPIKey(context.Context, string) (auth.ValidatedKey, error) {
	return auth.ValidatedKey{SiteID: "s1", Scopes: k.scopes}, nil
}

// countingFlags stands in for the flag service: Config counts as "reached".
type countingFlags struct{ reached *int }

func (c countingFlags) Config(context.Context, string) (*flags.ConfigBundle, error) {
	*c.reached++
	return &flags.ConfigBundle{}, nil
}

// keyedIngestTestServer wires the keyed routes exactly as main.go does - the
// /api/v1 ingest group, /api/v1/infra/report, the OTLP chain and GET
// /api/v1/flags/config - behind the real API-key middleware, and serves the
// whole thing through ingestOnly, the public listener's allowlist.
func keyedIngestTestServer(t *testing.T, scopes string) (http.Handler, *int) {
	t.Helper()
	reached := 0
	rl := ingest.NewRateLimiter(1000, time.Second, 1000)
	apiKeyMW := auth.APIKeyAuthMiddleware(scopedKey{scopes: scopes})
	preAuth := passThrough
	deadline := ingest.Deadline(10*time.Second, 5*time.Second)

	app := neutron.New(neutron.WithMiddleware(ingest.RequestInfoMiddleware(nil)))
	r := app.Router()
	r.HandleFunc("OPTIONS /api/v1/{path...}", ingestPreflight)
	g := r.Group("/api/v1", ingestMiddleware(preAuth, apiKeyMW, rl, 10*time.Second)...)
	for _, pattern := range []string{
		"POST /events", "POST /events/batch", "POST /events/import", "POST /errors",
		"POST /logs", "POST /logs/batch", "POST /replays", "POST /llm/ingest",
		"POST /v1/traces", "POST /experiments/expose", "POST /experiments/convert",
	} {
		g.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
			reached++
			w.WriteHeader(http.StatusNoContent)
		})
	}
	stub := func(w http.ResponseWriter, _ *http.Request) { reached++; w.WriteHeader(http.StatusNoContent) }
	r.Handle("POST /api/v1/infra/report", deadline(preAuth(apiKeyMW(rl.Middleware(http.HandlerFunc(stub))))))
	otlpChain := func(h http.Handler) http.Handler {
		return deadline(preAuth(apiKeyMW(rl.Middleware(boundedRequestBody(otlpMaxBodyBytes)(h)))))
	}
	r.Handle("POST /v1/traces", otlpChain(http.HandlerFunc(stub)))
	r.Handle("POST /v1/logs", otlpChain(http.HandlerFunc(stub)))
	r.Handle("GET /api/v1/flags/config", preAuth(flagConfigRoute(apiKeyMW, rl.Middleware, countingFlags{reached: &reached})))
	return ingestOnly(app.Handler()), &reached
}

// Security audit 2026-12 (O-6), end to end: the key embedded in public pages
// is a browser key. On the public ingest listener it can post what a browser
// SDK posts and nothing else - historical import, infra reports, LLM records,
// log batches, OTLP and the flag targeting rules all answer 403 before their
// handler runs. A telemetry (server) key keeps every route.
func TestBrowserKeyOnPublicIngestListener(t *testing.T) {
	cases := []struct {
		name string
		req  func() *http.Request
		// browserStatus is what a browser key gets, serverStatus what a
		// telemetry (server) key gets.
		browserStatus int
		serverStatus  int
		// inGroup: the route sits in the CORS-wrapped /api/v1 ingest group,
		// so every refusal carries Access-Control-Allow-Origin.
		inGroup bool
	}{
		{"events", func() *http.Request { return corsPost("/api/v1/events", "obs_k", `{}`) }, http.StatusNoContent, http.StatusNoContent, true},
		{"events batch", func() *http.Request { return corsPost("/api/v1/events/batch", "obs_k", `{}`) }, http.StatusNoContent, http.StatusNoContent, true},
		{"errors", func() *http.Request { return corsPost("/api/v1/errors", "obs_k", `{}`) }, http.StatusNoContent, http.StatusNoContent, true},
		{"single log", func() *http.Request { return corsPost("/api/v1/logs", "obs_k", `{}`) }, http.StatusNoContent, http.StatusNoContent, true},
		{"replays", func() *http.Request { return corsPost("/api/v1/replays", "obs_k", `{}`) }, http.StatusNoContent, http.StatusNoContent, true},
		{"experiments expose", func() *http.Request { return corsPost("/api/v1/experiments/expose", "obs_k", `{}`) }, http.StatusNoContent, http.StatusNoContent, true},
		{"experiments convert", func() *http.Request { return corsPost("/api/v1/experiments/convert", "obs_k", `{}`) }, http.StatusNoContent, http.StatusNoContent, true},

		{"historical import", func() *http.Request { return corsPost("/api/v1/events/import", "obs_k", `{}`) }, http.StatusForbidden, http.StatusNoContent, true},
		{"llm ingest", func() *http.Request { return corsPost("/api/v1/llm/ingest", "obs_k", `{}`) }, http.StatusForbidden, http.StatusNoContent, true},
		{"log batch", func() *http.Request { return corsPost("/api/v1/logs/batch", "obs_k", `{"logs":[]}`) }, http.StatusForbidden, http.StatusNoContent, true},
		{"otlp in the api group", func() *http.Request { return corsPost("/api/v1/v1/traces", "obs_k", "") }, http.StatusForbidden, http.StatusNoContent, true},
		{"infra report", func() *http.Request { return corsPost("/api/v1/infra/report", "obs_k", `{}`) }, http.StatusForbidden, http.StatusNoContent, false},
		{"otlp traces", func() *http.Request { return corsPost("/v1/traces", "obs_k", "") }, http.StatusForbidden, http.StatusNoContent, false},
		{"otlp logs", func() *http.Request { return corsPost("/v1/logs", "obs_k", "") }, http.StatusForbidden, http.StatusNoContent, false},
		{"flag targeting rules", func() *http.Request { return keyedRequest(http.MethodGet, "/api/v1/flags/config", "obs_k") }, http.StatusForbidden, http.StatusOK, false},
	}

	for _, tc := range cases {
		for _, keyKind := range []struct {
			name       string
			scopes     string
			wantStatus int
		}{
			{"browser", auth.ScopeBrowser, tc.browserStatus},
			{"server", auth.ScopeTelemetry, tc.serverStatus},
		} {
			h, reached := keyedIngestTestServer(t, keyKind.scopes)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tc.req())
			if rec.Code != keyKind.wantStatus {
				t.Errorf("%s (%s key): got %d, want %d (body %s)", tc.name, keyKind.name, rec.Code, keyKind.wantStatus, rec.Body)
			}
			wantReached := 0
			if keyKind.wantStatus != http.StatusForbidden {
				wantReached = 1
			}
			if *reached != wantReached {
				t.Errorf("%s (%s key): handler reached %d times, want %d", tc.name, keyKind.name, *reached, wantReached)
			}
			if keyKind.wantStatus == http.StatusForbidden {
				if strings.Contains(rec.Body.String(), "obs_k") {
					t.Errorf("%s (%s key): key echoed in the refusal", tc.name, keyKind.name)
				}
				if tc.inGroup {
					if acao := rec.Header().Get("Access-Control-Allow-Origin"); acao == "" {
						t.Errorf("%s (%s key): 403 carries no Access-Control-Allow-Origin", tc.name, keyKind.name)
					}
				}
			}
		}
	}
}

// The refusal follows the key through every spelling of the path: the mux
// cleans (redirecting) or the listener 404s, and the cleaned request is
// refused all the same.
func TestBrowserKeyCannotReachImportThroughCleanedPath(t *testing.T) {
	for _, p := range []string{
		"/api/v1/events/../events/import",
		"/api/v1//events/import",
		"/api/v1/./events/import",
		"/api/v1/events/import/",
		"/api/v1/events/import/../import",
	} {
		h, reached := keyedIngestTestServer(t, auth.ScopeBrowser)
		req := corsPost(p, "obs_k", `{}`)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		// A redirect is the mux's clean-path answer: follow it once, as a
		// real client would.
		if rec.Code >= 300 && rec.Code < 400 && rec.Header().Get("Location") != "" {
			loc := rec.Header().Get("Location")
			req = corsPost(loc, "obs_k", `{}`)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, req)
		}
		if *reached != 0 {
			t.Fatalf("browser key reached a handler through %s", p)
		}
		// 405 is the mux's method-routing answer to a trailing slash: no
		// middleware, no handler, no key lookup.
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: status %d, want 403, 404 or 405", p, rec.Code)
		}
	}
}

func keyedRequest(method, path, key string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-API-Key", key)
	return req
}
