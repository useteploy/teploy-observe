package main

import (
	"github.com/useteploy/teploy-observe/internal/config"
	"net/http"
	"path"
	"strings"
	"time"
)

// ─── Ingest listener ────────────────────────────────────────────────────────
//
// Observe is one binary serving three surfaces off one mux: telemetry ingest,
// the read/admin API, and the dashboard SPA. Publishing that mux publishes all
// three — which is how a self-hosted instance ends up with its login page on
// the public internet.
//
// Hosted products in this space don't do that; they give ingest its own
// hostname, which has no UI behind it at all:
//
//	sentry.io            vs  o123.ingest.sentry.io
//	us.posthog.com       vs  us.i.posthog.com
//	app.datadoghq.com    vs  browser-intake-datadoghq.com
//
// OBSERVE_INGEST_ADDR brings that topology to a single self-hosted binary: a
// second listener serving only the telemetry-write endpoints. Publish that one
// (ingest.example.com) and keep OBSERVE_ADDR — dashboard, read API, admin — on
// localhost or a tailnet. The dashboard isn't merely unrouted on the public
// port, it isn't listening there.
//
// The allowlist is default-deny: anything not named below 404s on the ingest
// listener, so adding a dashboard route can never expose it by omission.

// ingestRoutes are the exact "METHOD /path" pairs the ingest listener serves.
var ingestRoutes = map[string]bool{
	// Browser + SDK telemetry writes.
	"POST /api/v1/events":        true,
	"POST /api/v1/events/batch":  true,
	"POST /api/v1/events/import": true,
	"POST /api/v1/errors":        true,
	"POST /api/v1/logs":          true,
	"POST /api/v1/logs/batch":    true,
	"POST /api/v1/replays":       true,
	"POST /api/v1/feedback":      true,
	"POST /api/v1/llm/ingest":    true,
	"POST /api/v1/infra/report":  true,

	// Client-SDK support. These read, but only what an SDK needs to function
	// (which flag/survey is live) — never stored telemetry — and they are
	// rate-limited. Same trust level as PostHog's /decide.
	"POST /api/v1/experiments/expose":  true,
	"POST /api/v1/experiments/convert": true,
	"POST /api/v1/experiments/metric":  true, // API-key authenticated metric events
	"POST /api/v1/persons/properties":  true, // API-key authenticated identify traits
	"POST /api/v1/flags/evaluate":      true,
	"GET /api/v1/flags/config":         true, // API-key authenticated (flag_config handler)
	"GET /api/v1/surveys/active":       true,
	"POST /api/v1/surveys/expose":      true,
	"POST /api/v1/surveys/respond":     true,

	// CI uploads source maps so stack traces symbolicate; the handler accepts
	// the site-scoped ingest key (apiKeyOrEditorJWT in main.go).
	"POST /api/v1/sourcemaps/upload": true,

	// Liveness for the proxy/tunnel terminating in front of this listener.
	"GET /healthz": true,
}

// isIngestPath reports whether method+p may be served on the ingest listener.
// p must already be cleaned — see ingestOnly.
func isIngestPath(method, p string) bool {
	if config.TelemetryWriteAllowed(method, p) || ingestRoutes[method+" "+p] {
		return true
	}
	switch {
	// Sentry wire protocol: POST /api/<project>/envelope/ and /store/. Stock
	// Sentry SDKs post here with the DSN public key, so it must be reachable
	// on the public ingest host. Matched by exact segments, not a prefix, so
	// it can never cover a dashboard route (those live under /api/v1/ and the
	// project segment cannot be "v1").
	case method == http.MethodPost && isSentryIngestPath(p):
		return true
	// OTLP: /v1/traces, /v1/metrics and /v1/logs. The
	// whole /v1/ namespace is OTLP writes (the SPA catch-all already excludes
	// it), so a prefix keeps new OTLP signals working without editing this
	// list — and it stays writes-only because it is POST-scoped.
	case method == http.MethodPost && strings.HasPrefix(p, "/v1/"):
		return true
	// The ingest group is mounted at /api/v1, so its OTLP route lands at the
	// doubled path /api/v1/v1/traces.
	case method == http.MethodPost && strings.HasPrefix(p, "/api/v1/v1/"):
		return true
	// Tracker scripts and the no-JS pixel, fetched by the browser.
	case (method == http.MethodGet || method == http.MethodHead) && strings.HasPrefix(p, "/t/"):
		return true
	// Cron check-ins pinged by external jobs (token and site/slug forms).
	case (method == http.MethodPost || method == http.MethodGet) && strings.HasPrefix(p, "/api/v1/checkin/"):
		return true
	// CORS preflight for browser ingest. The handler only echoes CORS headers
	// and returns 204, so allowing it across /api/v1 discloses nothing.
	case method == http.MethodOptions && strings.HasPrefix(p, "/api/v1/"):
		return true
	}
	return false
}

// isSentryIngestPath reports whether p is /api/<project>/envelope or
// /api/<project>/store with exactly those segments. p is already cleaned, so
// a trailing slash is gone. The project segment must not be "v1" so this can
// never shadow the /api/v1 route tree.
func isSentryIngestPath(p string) bool {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) != 3 || parts[0] != "api" || parts[1] == "" || parts[1] == "v1" {
		return false
	}
	return parts[2] == "envelope" || parts[2] == "store"
}

// ingestOnly wraps the full app handler so only ingest routes are reachable.
func ingestOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Match on the *cleaned* path. http.ServeMux cleans before routing, so
		// checking the raw path would let "/t/../api/v1/sites" satisfy the
		// "/t/" prefix here and then be served as /api/v1/sites by the mux.
		p := r.URL.Path
		if p == "" {
			p = "/"
		}
		p = path.Clean(p)
		if !isIngestPath(r.Method, p) {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, markIngestListener(r))
	})
}

// newIngestServer builds the ingest-only server bound to addr.
func newIngestServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           ingestOnly(h),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		// Must exceed the fronting proxy's idle keep-alive (cloudflared:
		// 90 s) so the proxy, not this server, closes idle connections.
		// Unset, it falls back to ReadTimeout and the proxy sends POSTs
		// down connections already closed here; it answers those with a
		// CORS-less 502. See TestIngestServerIdleTimeoutOutlivesProxyKeepAlive.
		IdleTimeout: 120 * time.Second,
	}
}
