# Hardening a self-hosted Observe

This describes what the repository ships and what the operator must still do.
It does not claim properties the code does not enforce.

## Nucleus runs with NUCLEUS_ALLOW_NO_AUTH=1

`docker-compose.yml`, `packaging/systemd/nucleus.service` and every CI job
start Nucleus with `NUCLEUS_ALLOW_NO_AUTH=1`. Observe connects with
`postgres://nucleus:5432/observe` (no password), so the flag is how the
shipped topology works; it has not been verified here whether the engine can
run Observe with authentication enabled, so the flag was not removed.
`NUCLEUS_ALLOW_INSECURE_CLUSTER=1` and `NUCLEUS_ALLOW_INSECURE_REPLICATION=1`
are set for the same reason (single node, no peers).

The consequence is that **network isolation is the only access control on the
database**.

## Network isolation requirement

- Never publish port 5432 (or the cluster port 5433) on a public or shared
  interface.
- Compose: the `nucleus` service has no `ports:` and joins only the
  `backend` network, which is `internal: true` (no route to or from the
  outside). Only `observe` shares it. Caddy is on `frontend` only and cannot
  reach the database. Do not add a `ports:` entry to `nucleus`.
- systemd: `nucleus.service` starts with `--host 127.0.0.1`. `observe.service`
  uses `postgres://localhost:5432/observe`, so both stay on one host. Do not
  change the host to `0.0.0.0`.
- Image version: compose defaults to `ghcr.io/neutron-build/nucleus:v1.3.0`
  (override with `NUCLEUS_VERSION`); CI, `teploy.yml` and the Helm chart use
  the same value.

## What an attacker with network access to Nucleus gets

Full read/write/DDL over everything Observe stores, with no credential:
events, errors, logs, traces, replays, users and password hashes, API keys,
the audit log, and the SQL surface to rewrite or drop any of it (including
forging audit history). Nucleus authentication state is not a second line of
defense. Treat a reachable Nucleus port as total compromise of the instance.

## JWT secret and session salt persistence

- `OBSERVE_JWT_SECRET`: unset means a random per-process secret is generated
  (logged as "generated random JWT secret"), so all sessions are invalidated
  on every restart. If set it must be at least 32 characters or startup
  validation rejects it. Set it from a secret store, not the repo; rotating it
  logs everyone out.
- `OBSERVE_SESSION_SALT`: unset means a random salt (a warning is logged), so
  visitor/session IDs change across restarts. Set it if you want them stable.
  Changing it re-keys visitor IDs; do it deliberately.
- Neither has a public default. Compose passes both through as empty unless
  you export them.

## TLS and response headers (Caddy profile)

`docker compose --profile tls up -d` runs Caddy with
`packaging/caddy/Caddyfile` (mounted read-only). It obtains a certificate for
`OBSERVE_DOMAIN` and adds, as defaults: `Strict-Transport-Security:
max-age=31536000`, `X-Content-Type-Options: nosniff`, `Referrer-Policy:
strict-origin-when-cross-origin`, `Content-Security-Policy: frame-ancestors
'none'`, and strips `Server`. The last three use Caddy's `?` default-only
form so they never override stricter values the application sets itself.

Because the application now sets its own `Content-Security-Policy` (below),
Caddy's `?` default `frame-ancestors 'none'` no longer applies; the
application's `frame-ancestors 'self'` matches the `X-Frame-Options:
SAMEORIGIN` it already sent. The direct `127.0.0.1:3000` binding bypasses
Caddy and gets only the headers the Go server sets.

What the Go server sets itself, on every response unless the handler sets its
own (`securityHeadersMiddleware` in `cmd/observe/main.go`):
`X-Content-Type-Options: nosniff`, `Referrer-Policy:
strict-origin-when-cross-origin`, `X-Frame-Options: SAMEORIGIN`,
`Strict-Transport-Security` when `OBSERVE_PUBLIC_URL` is https, and a
`Content-Security-Policy` (`cmd/observe/content_security_policy.go`):

- Dashboard pages, share pages and their assets: `default-src 'self'`,
  `script-src 'self'` plus the SHA-256 of the inline theme script (computed
  from the embedded `index.html` at startup, so a UI rebuild cannot leave a
  stale hash), `style-src 'self' 'unsafe-inline'` and Google Fonts (the
  dashboard stylesheet imports Inter), `connect-src 'self'`, `img-src 'self'
  data: blob:`, `frame-src`/`worker-src 'self' blob:`, `object-src 'none'`,
  `base-uri 'self'`, `form-action 'self'`, `frame-ancestors 'self'`. No
  `'unsafe-inline'` or `'unsafe-eval'` for scripts: injected markup cannot run
  script and read the session token the dashboard keeps in localStorage.
- `/api/`, `/v1/`, `/t/` and `/l/` (the JSON API and Swagger UI, OTLP, the
  tracker scripts and pixel, link redirects): only `frame-ancestors 'self';
  object-src 'none'; base-uri 'self'; form-action 'self'`. A policy on a
  script or JSON response does not apply to the page that loads it, so the
  tracker and browser ingest keep working on third-party sites.
- `OBSERVE_CSP_REPORT_ONLY=true` enforces only those safe directives and sends
  the dashboard policy as `Content-Security-Policy-Report-Only` (violations
  are logged in the browser console; there is no report endpoint). Use it to
  keep a working dashboard while diagnosing a page the policy refuses.

Handler-specific policies replace these defaults: the shared dashboard page
(`Referrer-Policy: no-referrer`, `Cache-Control: private, no-store`), replay
asset responses (`Content-Security-Policy: default-src 'none'; sandbox`, in
`internal/replays/assets.go`), and `Referrer-Policy: no-referrer` for
stream-ticket requests and the OIDC flow.

## Trusted proxies

`OBSERVE_TRUSTED_PROXIES` lists the CIDRs whose forwarded-client-IP headers
are honored. Compose defaults it to `172.30.10.2/32`, Caddy's fixed address on
the project-private `frontend` subnet, so no other container is trusted.
Behind a different proxy, set it to that proxy's address only; an overly broad
range lets any client spoof its IP and evade rate limits and IP-based audit
data; Observe logs a warning at startup for any non-loopback entry wider than
/24 (IPv4) or /64 (IPv6). The ingest listener has its own list,
`OBSERVE_INGEST_TRUSTED_PROXIES` (default: the same as
`OBSERVE_TRUSTED_PROXIES`): when only the ingest port sits behind a tunnel,
set that one to the tunnel's source addresses and leave
`OBSERVE_TRUSTED_PROXIES` empty. Password sign-in is also limited per account
(10 failures per 15 minutes), whatever client IP the attempts claim. `OBSERVE_PUBLIC_URL` sets the canonical external URL used for generated
links (share links, SSO redirects).

## Ingest listener separation

To collect telemetry from the public internet, do not expose the dashboard
port. Set `OBSERVE_INGEST_ADDR` (for example `:3001`) and publish only that
port. The second listener serves a default-deny allowlist of telemetry-write
routes (`ingestRoutes` in `cmd/observe/ingest_listener.go`); everything else
returns 404 there. Keep `OBSERVE_ADDR` on loopback or a private network. With
the listener unset, ingest shares the dashboard port, which is the right
default only for private networks.

## Checklist

1. Nucleus unreachable from outside the host/compose network.
2. `OBSERVE_JWT_SECRET` (32+ chars) and `OBSERVE_SESSION_SALT` set and stored
   outside the repo.
3. TLS terminated by the Caddy profile or an equivalent proxy that sets the
   headers above.
4. `OBSERVE_TRUSTED_PROXIES` limited to that proxy.
5. Public telemetry served via `OBSERVE_INGEST_ADDR` only.
