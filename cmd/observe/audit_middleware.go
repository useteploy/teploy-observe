package main

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/neutron-build/neutron/go/neutron"
	"github.com/useteploy/teploy-observe/internal/audit"
	"github.com/useteploy/teploy-observe/internal/ingest"
)

type auditRecorder interface {
	Record(context.Context, audit.AuditEvent) error
}

type auditHintsCtxKey struct{}

// auditHints lets a handler that writes its own domain-specific audit entry
// (or suppresses a duplicate entry on an idempotent repeat) suppress the
// generic post-response middleware record without skipping auth-denial logging.
type auditHints struct {
	Skip bool
}

func skipMiddlewareAudit(r *http.Request) {
	if h, ok := r.Context().Value(auditHintsCtxKey{}).(*auditHints); ok && h != nil {
		h.Skip = true
	}
}

// auditSkipPrefixes are paths NOT written to the audit trail: the telemetry
// firehose (high-volume, not admin actions), auth (login is recorded directly,
// with the attempted username even on failure), and the audit endpoints
// themselves (the POST producer path would double-record; reads aren't
// mutations).
//
// AUD-054 (round 2): "/api/v1/surveys" was removed from this list — the
// survey CREATE and ACTIVATE admin mutations live under it and were being
// hidden from the trail. Only the public telemetry write is excluded, via
// auditSkipExact below.
var auditSkipPrefixes = []string{
	"/api/v1/ingest",
	"/api/v1/track",
	"/api/v1/event",
	"/api/v1/checkin",
	"/api/v1/feedback",
	"/api/v1/flags/evaluate",
	"/api/v1/sourcemaps",
	"/api/v1/infra/report",
	"/api/v1/auth",
	"/api/v1/audit",
	// Service-token calls audit themselves with the token as actor; this
	// middleware runs before the token is verified and could not name it.
	"/api/v1/service/",
}

// auditSkipExact is the (method, path) telemetry write excluded from the
// trail without swallowing the survey administration routes that share its
// prefix (AUD-054).
var auditSkipExact = map[string]bool{
	"POST /api/v1/surveys/respond": true,
	// Public per-pageview widget exposure and API-key telemetry writes: same
	// flood the respond skip avoids, with an empty or key-only actor.
	"POST /api/v1/surveys/expose":      true,
	"POST /api/v1/experiments/metric":  true,
	"POST /api/v1/persons/properties":  true,
	"POST /api/v1/errors":              true,
	"POST /api/v1/logs":                true,
	"POST /api/v1/logs/batch":          true,
	"POST /api/v1/replays":             true,
	"POST /api/v1/llm/ingest":          true,
	"POST /api/v1/experiments/expose":  true,
	"POST /api/v1/experiments/convert": true,
}

// parseActorFunc resolves the acting username from a bearer token. It returns
// ("", false) for a missing/invalid token. Wired from authSvc.ValidateToken.
type parseActorFunc func(bearerToken string) (username string, ok bool)

// auditMiddleware records every mutating (non-GET) admin API call — actor,
// action, target, result, source — so the "who did what" trail is comprehensive
// without wiring each handler. Denied attempts (401/403) are recorded too.
//
// The actor is resolved by parsing the request's own bearer token, NOT from the
// context: this middleware runs OUTSIDE the per-route JWT middleware, so the
// authenticated claims aren't in its context — parsing the token directly is
// what lets the trail attribute the real user instead of "system".
//
// AUD-053 (round 2): the post-response Record runs on a context DETACHED from
// the request (a client disconnect after a committed mutation used to cancel
// the audit write through r.Context()) under a bounded deadline, and failures
// are logged instead of silently discarded. Best-effort remains best-effort —
// a mandatory transactional outbox is deferred design work.
func auditMiddleware(store auditRecorder, parseActor parseActorFunc, logger *slog.Logger) neutron.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !auditableRequest(r.Method, r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			rec := &auditStatusRecorder{ResponseWriter: w, status: http.StatusOK}
			hints := &auditHints{}
			reqWithHints := r.WithContext(context.WithValue(r.Context(), auditHintsCtxKey{}, hints))
			next.ServeHTTP(rec, reqWithHints)
			if hints.Skip {
				return
			}

			actor, actorType := auditActor(r, parseActor)
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
			defer cancel()
			if err := store.Record(ctx, audit.AuditEvent{
				Actor:     actor,
				ActorType: actorType,
				Action:    deriveAction(r.Method, r.URL.Path),
				Target:    r.URL.Path,
				Result:    auditResult(rec.status),
				SourceIP:  ingest.ClientIPFromContext(r.Context()),
				UserAgent: r.UserAgent(),
			}); err != nil && logger != nil {
				logger.Error("audit event recording failed", "action", deriveAction(r.Method, r.URL.Path), "path", r.URL.Path, "err", err)
			}
		})
	}
}

func auditableRequest(method, path string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	if !strings.HasPrefix(path, "/api/v1/") {
		return false
	}
	if auditSkipExact[method+" "+path] {
		return false
	}
	for _, p := range auditSkipPrefixes {
		if strings.HasPrefix(path, p) {
			return false
		}
	}
	return true
}

// auditActor resolves who is acting: the JWT user (parsed from the request's
// own bearer token), else an API-key principal (bound to a site), else system.
func auditActor(r *http.Request, parseActor parseActorFunc) (string, string) {
	if authz := r.Header.Get("Authorization"); strings.HasPrefix(authz, "Bearer ") && parseActor != nil {
		if u, ok := parseActor(strings.TrimPrefix(authz, "Bearer ")); ok && u != "" {
			return u, audit.ActorUser
		}
	}
	if sid := ingest.SiteIDFromContext(r.Context()); sid != "" {
		return sid, audit.ActorAPIKey
	}
	return "", audit.ActorSystem
}

func auditResult(status int) string {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return audit.ResultDenied
	case status >= 200 && status < 300:
		return audit.ResultSuccess
	default:
		return audit.ResultFailure
	}
}

var auditIDSeg = regexp.MustCompile(`^([0-9]+|[0-9a-fA-F]{16,})$`)

// deriveAction turns METHOD + /api/v1/a/b/{id} into "a.b.<verb>" — the resource
// path (minus id-looking segments) plus a verb from the method.
func deriveAction(method, path string) string {
	p := strings.TrimPrefix(path, "/api/v1/")
	var parts []string
	for _, s := range strings.Split(p, "/") {
		if s == "" || auditIDSeg.MatchString(s) {
			continue
		}
		parts = append(parts, s)
	}
	resource := strings.Join(parts, ".")
	verb := map[string]string{
		http.MethodPost:   "create",
		http.MethodPut:    "update",
		http.MethodPatch:  "update",
		http.MethodDelete: "delete",
	}[method]
	if verb == "" {
		verb = strings.ToLower(method)
	}
	if resource == "" {
		return verb
	}
	return resource + "." + verb
}

// auditStatusRecorder captures the response status for the audit result.
type auditStatusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *auditStatusRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.status = code
		r.wrote = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *auditStatusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}
