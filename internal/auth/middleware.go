package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/neutron-build/neutron/go/neutron"
	"github.com/neutron-build/neutron/go/neutronauth"

	"github.com/useteploy/teploy-observe/internal/ingest"
)

type roleCtxKey struct{}

// WithRole stores the authenticated user's role in the context. Used by
// JWTAuthMiddleware and tested by RequireRole.
func WithRole(ctx context.Context, role string) context.Context {
	return context.WithValue(ctx, roleCtxKey{}, role)
}

// RoleFromContext returns the role placed by JWTAuthMiddleware, or "" if not
// set (e.g., first-run grace period, where no session exists).
func RoleFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(roleCtxKey{}).(string); ok {
		return v
	}
	return ""
}

// RequireRole wraps a handler so only callers whose JWT carries one of the
// allowed roles may pass. During the first-run grace period — an install
// that has never been set up — all requests are allowed through, otherwise
// an unauthenticated user would be locked out of the onboarding flow. An
// install that was set up and then lost its accounts is not in grace; see
// accessState.
func RequireRole(authSvc *AuthService, allowed ...string) neutron.Middleware {
	allowSet := make(map[string]struct{}, len(allowed))
	for _, r := range allowed {
		allowSet[r] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refused, grace := authSvc.gateRequest(w, r)
			if refused {
				return
			}
			if grace {
				next.ServeHTTP(w, r)
				return
			}
			role := RoleFromContext(r.Context())
			if role == "" {
				neutron.WriteError(w, r, neutron.ErrUnauthorized("missing role claim"))
				return
			}
			if _, ok := allowSet[role]; !ok {
				neutron.WriteError(w, r, neutron.ErrForbidden("insufficient role: "+role))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// gateRequest is the step both dashboard middlewares open with, so the two
// cannot drift. It writes the response itself — and reports refused — when
// the request must stop: the install is locked, or the store cannot answer
// the gate's question. Otherwise it reports whether the request continues
// in the first-run grace period (unauthenticated) or must authenticate.
func (s *AuthService) gateRequest(w http.ResponseWriter, r *http.Request) (refused, grace bool) {
	state, err := s.accessState(r.Context())
	if err != nil {
		// Fail closed: a store that cannot answer is never treated as grace.
		neutron.WriteError(w, r, neutron.ErrInternal("auth check unavailable"))
		return true, false
	}
	switch state {
	case accessGrace:
		return false, true
	case accessLocked:
		s.refuseLocked(w, r)
		return true, false
	default:
		return false, false
	}
}

// refuseLocked answers a request made while the install is locked
// (accessLocked): nobody can hold a valid session, so the request is refused
// for that reason rather than for a missing or bad credential.
//
// 503, not 401. The caller's credential is not what failed and no sign-in
// can succeed; and the dashboard treats a 401 as "session expired", drops
// the stored token and redirects to a login form that cannot work, which
// would hide the message. A 503 is shown.
func (s *AuthService) refuseLocked(w http.ResponseWriter, r *http.Request) {
	s.noteLocked()
	neutron.WriteError(w, r, neutron.ErrServiceUnavailable(LockedMessage))
}

// queryTokenAllowedPaths lists URL path prefixes where a query-string
// credential is accepted on GET requests. EventSource / download contexts
// can't set Authorization headers, so they carry a minted stream ticket in
// ?ticket= instead (AUD-008). All other routes must use the Authorization
// header. Keep in sync with StreamTicketRoutes.
var queryTokenAllowedPaths = []string{
	"/api/v1/export",
	"/api/v1/logs/stream",
	"/api/v1/live",
	"/api/v1/stats/live",
	"/api/v1/replay-assets",
}

func queryTokenAllowed(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	path := r.URL.Path
	for _, prefix := range queryTokenAllowedPaths {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// RenewedTokenHeader carries a re-minted session token on responses to
// requests whose token is due for renewal. The dashboard is served
// same-origin, so no CORS expose-header entry is needed.
const RenewedTokenHeader = "X-Observe-Token"

// JWTAuthMiddleware returns middleware that validates JWT tokens from the
// Authorization: Bearer <token> header. During the first-run grace period —
// an install that has never been set up — requests are allowed through
// unauthenticated. A set-up install that lost its account rows is locked
// instead (see accessState): every request is refused, because no token can
// be valid.
//
// AUD-008 (round 2): the query string accepts ONLY short-lived stream
// tickets (?ticket=), never a normal access JWT - a 30-day bearer credential
// in a URL leaks through history, proxies, and logs. Symmetrically, a
// stream ticket presented as an Authorization header is rejected: it is
// not a general bearer token. Both checks run BEFORE the signature check
// so the rejection is a property of the token's declared purpose, not of
// its validity.
func JWTAuthMiddleware(authSvc *AuthService) neutron.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The gate: grace admits the request for onboarding; locked and
			// an unreadable store are refused here, before any credential is
			// looked at.
			refused, grace := authSvc.gateRequest(w, r)
			if refused {
				return
			}
			if grace {
				next.ServeHTTP(w, r)
				return
			}

			header := r.Header.Get("Authorization")
			var token string
			fromQuery := false
			if strings.HasPrefix(header, "Bearer ") {
				token = strings.TrimPrefix(header, "Bearer ")
			} else if q := r.URL.Query().Get("ticket"); q != "" && queryTokenAllowed(r) {
				token = q
				fromQuery = true
			} else if r.URL.Query().Get("token") != "" && queryTokenAllowed(r) {
				// AUD-008: the old ?token= fallback carried full-access JWTs
				// in URLs. Removed; the message tells legitimate consumers
				// (EventSource/downloads) to mint a stream ticket instead.
				neutron.WriteError(w, r, neutron.ErrUnauthorized(
					"query-string tokens are no longer accepted - mint a stream ticket via POST /api/v1/auth/stream-ticket"))
				return
			} else if header == "" {
				neutron.WriteError(w, r, neutron.ErrUnauthorized("missing authorization header"))
				return
			} else {
				neutron.WriteError(w, r, neutron.ErrUnauthorized("invalid authorization scheme"))
				return
			}

			claims, err := authSvc.ValidateToken(token)
			if err != nil {
				neutron.WriteError(w, r, neutron.ErrUnauthorized(err.Error()))
				return
			}
			aud, _ := claims["aud"].(string)

			if fromQuery {
				// AUD-008: only single-purpose stream tickets may travel in
				// the query string, and only on the route prefix they were
				// minted for.
				if aud != StreamTicketAudience {
					neutron.WriteError(w, r, neutron.ErrUnauthorized("normal access tokens are not accepted in the query string"))
					return
				}
				boundRoute, _ := claims["route"].(string)
				if boundRoute == "" || !strings.HasPrefix(r.URL.Path, boundRoute) {
					neutron.WriteError(w, r, neutron.ErrUnauthorized("stream ticket is not valid for this route"))
					return
				}
			} else if aud == StreamTicketAudience {
				// A stream ticket is not a general bearer token.
				neutron.WriteError(w, r, neutron.ErrUnauthorized("stream tickets are only accepted as ?ticket= on their bound route"))
				return
			}

			// OBS-011 + F05: reject a token whose embedded version doesn't
			// match the principal's current token_version — this is what
			// makes a password change, role change, or session revocation
			// actually retire previously issued tokens instead of leaving
			// them valid until their expiry. Since migration 040
			// every principal has a row — local and issuer-namespaced OIDC
			// alike — so the check is unconditional. A sub with no principal
			// row (a pre-040 "oidc:<sub>" token, or a deleted principal)
			// fails here and must re-authenticate. The same check retires
			// minted stream tickets when the principal's sessions are
			// revoked (AUD-008).
			sub, _ := claims["sub"].(string)
			if sub != "" {
				// The pinned neutronauth parses claims with UseNumber
				// semantics, so numeric claims arrive as json.Number —
				// a bare float64 assertion reads 0 and would revoke every
				// freshly minted token.
				tokenTV, err := claimAsInt64(claims["tv"])
				if err != nil {
					neutron.WriteError(w, r, neutron.ErrUnauthorized("session invalid"))
					return
				}
				currentTV, err := authSvc.CurrentTokenVersion(r.Context(), sub)
				if err != nil {
					neutron.WriteError(w, r, neutron.ErrUnauthorized("session invalid"))
					return
				}
				if tokenTV != currentTV {
					neutron.WriteError(w, r, neutron.ErrUnauthorized("session revoked — please sign in again"))
					return
				}
			}

			// Sliding session: a user session token (never a stream ticket,
			// never an API key - those don't reach this middleware) issued
			// more than SessionRenewAfter ago is re-minted from the
			// principal's current row and handed back in RenewedTokenHeader.
			// Runs after the tv check, so a revoked token is never renewed.
			// Renewal failure is not an auth failure: the presented token is
			// still valid, so the request proceeds without a new one.
			if !fromQuery && aud == "" && sub != "" {
				if iat, err := claimAsInt64(claims["iat"]); err == nil &&
					time.Since(time.Unix(iat, 0)) > SessionRenewAfter {
					if fresh, err := authSvc.RenewToken(r.Context(), sub); err == nil && fresh != "" {
						w.Header().Set(RenewedTokenHeader, fresh)
					}
				}
			}

			// OBS-016 / AUD-008: even a stream ticket in a URL is credential
			// material and can leak via browser history, proxy/access logs,
			// or the Referer header on any outbound link/subresource the
			// response contains - stop this response from propagating one.
			if fromQuery {
				w.Header().Set("Referrer-Policy", "no-referrer")
			}

			// Stash role for downstream RequireRole middleware. Missing role
			// claim defaults to RoleViewer so we fail closed on reads.
			role, _ := claims["role"].(string)
			if role == "" {
				role = RoleViewer
			}
			ctx := WithRole(r.Context(), role)
			// Store full claims so handlers can read sub/username/role via
			// neutronauth.ClaimsFromContext (e.g. changePasswordHandler).
			ctx = neutronauth.WithClaims(ctx, claims)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// APIKeyAuthMiddleware returns middleware that validates API keys from the
// X-API-Key header. If the key is valid, the associated site_id is stored
// in the request context.
//
// AUD-002 (round 2): the former no-keys grace period trusted
// caller-selected sites (X-Observe-Site / body site_id) on any instance
// with zero API-key rows — a global state-based exception, independent of
// whether a dashboard administrator already existed. Ingestion now
// requires a valid key by default: a fresh install accepts no telemetry
// until an admin provisions one, and a validated key's site is the only
// site its requests can write to.
//
// keys is normally an *authguard.Guard wrapping the AuthService (security
// audit 2026-12, O-2): a validator that also implements
// Validate(ctx, key, clientIP) receives the resolved client IP so failed
// lookups are cached and limited per address before they reach the store.
func APIKeyAuthMiddleware(keys KeyValidator) neutron.Middleware {
	ipKeys, _ := keys.(ipKeyValidator)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := strings.TrimSpace(r.Header.Get("X-API-Key"))
			if key == "" {
				neutron.WriteError(w, r, neutron.ErrUnauthorized("missing API key"))
				return
			}

			var (
				validated ValidatedKey
				err       error
			)
			if ipKeys != nil {
				validated, err = ipKeys.Validate(r.Context(), key, ingest.ClientIPFromContext(r.Context()))
			} else {
				validated, err = keys.ValidateAPIKey(r.Context(), key)
			}
			if err != nil {
				if errors.Is(err, ErrTooManyAttempts) {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					w.Header().Set("Retry-After", "60")
					w.WriteHeader(http.StatusTooManyRequests)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "too many failed authentication attempts"})
					return
				}
				// R12 (round 4): an unreachable auth store is 503, not 401 —
				// callers that distinguish permanent credential failure from
				// a retryable outage must not retire good keys because the
				// database blinked. Still fails closed: no handler runs.
				if errors.Is(err, ErrAuthUnavailable) {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					w.Header().Set("Retry-After", "5")
					w.WriteHeader(http.StatusServiceUnavailable)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "authentication temporarily unavailable"})
					return
				}
				neutron.WriteError(w, r, neutron.ErrUnauthorized(err.Error()))
				return
			}
			// R07 (round 4): capability check — a publish-only key is a CI
			// credential, not an ingest credential. Security audit 2026-12
			// (O-6): a browser key (the one embedded in public pages) reaches
			// only the browser SDK routes.
			if !IngestScopeAllows(validated.Scopes, r.Method, cleanRequestPath(r)) {
				if HasScope(validated.Scopes, ScopeBrowser) {
					neutron.WriteError(w, r, neutron.ErrForbidden("browser api key cannot call this route; use a server (telemetry) key"))
					return
				}
				neutron.WriteError(w, r, neutron.ErrForbidden("api key lacks the telemetry capability"))
				return
			}

			ctx := ingest.WithSiteID(r.Context(), validated.SiteID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// cleanRequestPath is the request path as the mux routes it.
func cleanRequestPath(r *http.Request) string {
	p := r.URL.Path
	if p == "" {
		return "/"
	}
	return path.Clean(p)
}

// KeyValidator checks a telemetry API key (*AuthService, *authguard.Guard).
type KeyValidator interface {
	ValidateAPIKey(ctx context.Context, key string) (ValidatedKey, error)
}

// ipKeyValidator is a KeyValidator that also accounts failures per client IP.
type ipKeyValidator interface {
	Validate(ctx context.Context, key, clientIP string) (ValidatedKey, error)
}

// claimAsInt64 reads a numeric JWT claim under either numeric decoding
// regime: the pinned neutronauth parses with UseNumber (json.Number);
// older tokens and some test paths may hold float64.
func claimAsInt64(v any) (int64, error) {
	switch n := v.(type) {
	case json.Number:
		return n.Int64()
	case float64:
		return int64(n), nil
	case int64:
		return n, nil
	default:
		return 0, fmt.Errorf("claim is not numeric (%T)", v)
	}
}
