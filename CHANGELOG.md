# Changelog

All notable changes to Observe are recorded here.

## Unreleased

## v0.3.1 — 2026-12-18

v0.3.0 was tagged but never published. This release contains everything
listed under it as well.

### Security

- **A configured install no longer reopens unauthenticated if every local
  account is removed.** The dashboard's first-run grace period used to apply
  whenever it counted zero local accounts. That is right on a fresh install
  and wrong on a set-up install whose account rows have disappeared (a
  manual delete, a restore that dropped them): the dashboard silently
  reopened to anyone who could reach it, and `/setup` could be run again to
  take the install over. Grace now also requires that the install was never
  set up, which is recorded by a setup claim (`auth:bootstrap_admin_claimed`
  in Nucleus KV) that the setup paths take and nothing clears. A set-up
  install with no account is **locked** instead: every dashboard request is
  refused with a `503` naming the recovery, the setup wizard stays closed,
  and startup logs the same at Error.
- **Recovery is `OBSERVE_ADMIN_PASSWORD`.** Restart with it set and the
  admin is recreated at startup (a Warn log says so). While it is set, any
  startup that finds no local account recreates the admin with it.
  `OBSERVE_RESET_ADMIN_PASSWORD` is unchanged: it resets an existing
  account, so it cannot recover a locked install.
- On upgrade, an install whose accounts predate the setup claim is marked at
  startup (an Info log), as is one rebuilt from a backup: archives carry the
  tables, not the claim. Creating an account through
  `POST /api/v1/platform/users` now marks the install as well, so the first
  account sets things up however it is created.
- A store that cannot answer the grace check still fails closed, and a
  dashboard that briefly counts zero accounts no longer opens: both reads
  have to agree that the install was never set up.
- Demoting the last local administrator (`POST
  /api/v1/platform/users/{user_id}/role`) answers `409` with the reason. The
  refusal is unchanged; it used to surface as a generic `500`.
- A per-site cap changed while the server runs
  (`PUT /api/v1/sites/{id}/ratelimit`) now reaches the pre-auth bucket for
  known keys too. That bucket is sized from the largest site cap, and it
  used to keep the size it had at startup until a restart, so raising a cap
  let no more of that site's traffic through before the API-key lookup. It
  is resized in place: clients keep what they have spent, tokens above a
  lowered cap are dropped, and the rate stays at most a quarter of the
  instance-wide pre-auth budget.

### Fixed

- **Event ingest no longer stalls under load.** Under sustained load the
  events flush timed out on every attempt and requeued the failed batch
  together with everything admitted meanwhile. Nothing more was written,
  and the backlog grew until the byte budget stopped it (hundreds of
  thousands of events in the weekly perf run). Three causes:
  - each 50-row transaction's COMMIT cost grew with the size of the
    events table, a Nucleus behaviour (recorded in `AUDIT_OPEN.md`);
  - every flush tried to write the whole backlog at once;
  - events held by a running flush did not count against the queue limit.

  The flush now writes auto-committed batches with no explicit
  transaction, so the cost per row stays flat. `events` and
  `events_recent` are reconciled on retry and on WAL replay instead of
  being committed together. Each flush writes at most 5,000 events,
  halves that after a failure and backs off (up to 30 s). Events in flight
  count against `OBSERVE_BUFFER_SIZE`, so overload is refused with `429`
  instead of queued without limit. On the GitHub runner benchmark,
  sustained ingest went from 850 to 1,768 events/s, with every accepted
  event committed (before: 84k of 510k).
- **`/healthz` shows the events write path.** The `events` block now
  reports `committed`, `pending`, `in_flight`, `refused_full`,
  `flush_failing`, `consecutive_failures`, `flush_failures`,
  `last_flush_error` and `batch_limit`. While event flushes are failing,
  readiness reports `flush-failing` (`503`), as the errors path already did.
- **The perf budget measures what it claims.** The bench reads every
  response body: unread bodies used to make it open a new connection per
  request and run out of ports. It reports status counts and the rate it
  offered, and it can pace requests at a fixed rate (`-rate`) or send
  SDK-style event ids (`-event-ids`). `scripts/perfbudget.sh` offers a
  fixed rate, counts every non-2xx response as a failure, and fails unless
  every accepted event reaches the database afterwards. The weekly
  workflow's floor is calibrated to the GitHub runner, with 10,000
  events/s kept as the real-hardware goal (`docs/operations/perf-budget.md`).
- **Retention no longer stalls on tables that keep superseded versions.**
  `service_stats` (and the other `replacing_mergetree` tables) keep older
  versions of a row until the engine merges them. Retention selected one
  row per identity and then deleted every physical version, and a guard
  refused any delete that removed more rows than it had selected: startup
  logged `retention: service_stats DELETE exposed N physical rows`, rolled
  back, and every later run picked the same rows, so that table's retention
  never ran again and it grew without bound. Deleting every version of an
  expired row is the policy (the retention column is part of the row's
  identity), so the guard now only enforces the per-statement physical
  budget (5,000 rows), retrying with fewer rows when superseded versions
  push a chunk over it. The DELETE also repeats the policy predicate, so it
  can only ever remove rows the policy selected.

## v0.3.0 — 2026-12-16

December 2026 security audit release.

### Upgrade notes

- **Tracker keys are now browser keys.** A new key kind, *browser*, reaches only
  what a browser SDK posts (events, errors, single log entries, replays,
  experiment exposure/conversion, Sentry wire endpoints) and gets 403 on every
  other keyed route. Existing keys stay *server* (telemetry) keys and keep
  working everywhere, but a server key embedded in a public page should be
  replaced: mint a **Tracker Key** under Settings > Sites, put it in the
  snippet, then revoke the old key.
- Public `/healthz` now returns only `{"status","version"}`. The detailed body
  is served to a loopback caller with no forwarding headers or to a dashboard
  bearer token.
- New settings: `OBSERVE_INGEST_TRUSTED_PROXIES` (defaults to
  `OBSERVE_TRUSTED_PROXIES`), `OBSERVE_INGEST_GLOBAL_RATE_LIMIT` (default
  5000/s), `OBSERVE_CSP_REPORT_ONLY` (escape hatch), and the SSRF allowlists
  below.
- After `observe restore`, restart the server (or wait a minute) so the key and
  link indexes reload.
- Older trusted-device sign-in cookies are not carried over; the next
  successful sign-in issues a new one.

### Security

- Dashboard served with an enforced Content-Security-Policy, walked by an e2e
  test in CI.
- Keyed ingest is rate-limited before the API-key lookup: per-IP (IPv6 per
  /64), per known key and /64, and instance-wide. Valid key hashes are held in
  memory so failure budgets never shed real traffic; revocation stays
  immediate. Bucket tables evict idle entries instead of refusing new clients.
- Short links: known slugs always redirect; click recording, the pixel and
  unknown-slug lookups are budgeted; a store error answers 503, not 404;
  stored request headers are capped.
- Sign-in: per-listener trusted proxies, a progressive per-account delay
  charged atomically before bcrypt (a store outage is not a failed sign-in),
  and a per-device trusted-browser cookie (at most 5 wrong passwords per 24 h,
  bound to the account's credential, at most 20 devices per account) so the
  owner is not locked out by someone else's guessing.
- Base images pinned by digest (Alpine 3.25.1); the Go SDK builds on the
  pinned go1.26.12 toolchain; from-source builds report their commit.
- Outbound AI-query and scheduled-export requests now go through the SSRF
  guard (private, loopback, link-local and CGNAT destinations refused at
  dial time; allowlists `OBSERVE_AI_ENDPOINT_ALLOW_CIDRS` and
  `OBSERVE_EXPORT_ALLOW_CIDRS`). The guarded transport does **not** use
  `HTTPS_PROXY` / `HTTP_PROXY` / `NO_PROXY`: these requests dial the
  destination directly. An install that reached its LLM provider or object
  store only through an egress proxy needs direct egress to it (or to an
  allowlisted address) after upgrading.

## v0.2.5 — 2026-12-14

### Security

- `observe upgrade` and `observe verify-release` now require a dual-signed
  release (Ed25519 + ML-DSA-65). A legacy Ed25519-only release without
  `manifest.json` is refused. This is the planned N+1 step after v0.2.4.
- `scripts/install.sh` now requires the signed release manifest, verifies its
  Ed25519 signature and, on OpenSSL 3.5 or newer, its ML-DSA-65 signature
  (warning when OpenSSL has no ML-DSA), and binds `checksums.txt` and the
  archive to the manifest's signed digests.
- Dependencies: Go toolchain 1.26.12 and golang.org/x/net v0.64.0
  (GO-2026-7049/7051/7052, net/http), go-jose v4.1.6 (GO-2026-6810/6812/6813);
  golang.org/x/crypto, sys, sync and text follow. govulncheck is clean.

## v0.2.4 — 2026-12-06

### Security

- **Dual-signature (Ed25519 + ML-DSA-65) stable releases**: releases ship a
  `manifest.json` signed by the online Ed25519 key and the offline ML-DSA-65
  master (embedded root `internal/upgrade/stable-root.json`). `observe upgrade`
  requires both signatures whenever a manifest is present and still accepts
  legacy Ed25519-only releases for this release only (staged rollout). Adds
  `observe verify-release`, `observe-release manifest`, the stable release gate
  `scripts/gate-stable-release.sh` and custodian script
  `scripts/cosign-stable-release.sh`; see `docs/operations/release-signing.md`.
  Merges the ML-DSA-65 staging pilot.
- **Backups are always encrypted.** `observe backup` uses
  `OBSERVE_BACKUP_ENCRYPTION_KEY`, else a key derived from `OBSERVE_SECRET_KEY`
  (HKDF-SHA256, info `observe-backup-v1`), and refuses to write anything when
  neither is set. `observe restore` detects the archive format, so plaintext
  archives taken before this change still restore.
- **bcrypt cost 12** for stored passwords (was 10). Existing hashes keep
  verifying and are rehashed at cost 12 on the next successful login, without
  revoking sessions.
- **Missing `OBSERVE_JWT_SECRET` is now a startup warning** (was info): the
  random per-process secret signs everyone out on restart. Observe has no
  production-mode switch, so it still starts.

### Changed

- **Helm chart 0.2.3**: bumps `version` and `appVersion` to `0.2.3` while keeping
  `nucleus.image.tag` pinned at `v1.3.0`. Passes `--host 0.0.0.0` explicitly to
  Nucleus (overriding `args` previously dropped the image CMD's bind address),
  sets `nucleus.podSecurityContext.fsGroup: 10001` (`OnRootMismatch`), and adds
  a live populated `kind` upgrade rehearsal (`0.2.2 → 0.2.3`) in
  `.github/workflows/helm.yml`.

## v0.2.3 — 2026-12-01

### Added

- **Incident acknowledgement (`incidents:ack`)**: separately granted write scope
  for both MCP (`tpo_`) and service (`obs_svc_`) tokens, never implied by
  existing roles or read scopes. Adds the `observe_incident_ack` MCP tool and
  `POST /api/v1/service/sites/{site_id}/incidents/{incident_id}/ack` plus
  bounded-note support on `POST /api/v1/incidents/{incident_id}/ack`, all routed
  through one `incidents.Service.AckIncident` function. Records actor (user, or
  token id and name) and time, is idempotent, and is audited in the
  tamper-evident trail.
- **`incidents:read` scope**: service tokens (`GET /api/v1/service/sites/{site_id}/incidents`)
  and narrowed MCP tokens can read incidents without wider read scopes; existing
  tokens keep their exact prior access.
- **Token expiry**: optional `expires_at` when minting MCP and service tokens
  (HTTP API and Settings UI). Expired tokens are rejected on every HTTP and MCP
  request and labeled `expired` in token lists; existing tokens have no expiry
  and keep working.

### Fixed

- **Manual incident close attribution and 404**: `POST /api/v1/incidents/{incident_id}/close`
  now records the closing actor (`closed_by` and a `closed` timeline event) and
  returns `404` for an unknown incident id instead of `204`, while keeping `204`
  on successful close.

### Security

- **Login return**: `/login?next=...` could send a browser to another site after
  a real sign-in (`next=/%09/evil.example`, `next=/.//evil.example`). The value
  is now resolved against this instance's origin and only its path, query and
  fragment are followed.
- **`/healthz`** no longer includes the data directory's absolute path
  (`capacity.disk.path`, `capacity.engine_disk.path` are gone). The endpoint
  is unauthenticated on both listeners. The other capacity fields are
  unchanged.

### Changed

- **Helm chart 0.2.2**: `appVersion` is 0.2.2 and `nucleus.image.tag` defaults
  to `v1.3.0` (was 0.2.0 on `v1.1.1`), the engine CI, `docker-compose.yml` and
  `teploy.yml` already use. **`helm upgrade` on an existing install that did
  not set `nucleus.image.tag` replaces the database engine in place.**
  Snapshot both PVCs and take an application backup first, or pass
  `--set nucleus.image.tag=v1.1.1` to stay on the old engine. See
  `docs/operations/kubernetes.md`, "Upgrading".
- A legacy `./queue` directory chosen as the ingest WAL directory is now logged
  at startup (behaviour unchanged).

## v0.2.2 — 2026-11-07

### Added

- **Service token links**: `/settings?tab=service-tokens&name=...&scopes=...` opens the
  create form filled in, so another product can link to it. An admin still presses Create.
- **Login return**: a logged-out visit to a dashboard page goes to `/login?next=...` and
  returns to that page after sign-in (local paths only).

## v0.2.1 — 2026-11-05

### Changed

- **Deployment template**: dropped the `observe.example.com` placeholder
  domain from `teploy.yml` (the template is `ingress: host`, where an empty
  domain is allowed and a placeholder only served as a misleading label), and
  renamed the placeholder `server:` to `your-server` so it reads as a
  servers.yml key to edit, not a hostname.

### Added

- **Service tokens** (`obs_svc_...`): admin-created, hashed, audited, revocable
  machine credentials with five closed scopes (`sites:create`, `keys:mint`,
  `share:mint`, `webhooks:write`, `alerts:read`), limited to the sites their
  manager owns. They authenticate only to `/api/v1/service/*`; users, SQL, stored
  telemetry and site deletion stay out of reach. Managed in Settings > Service
  Tokens. See `docs/service-tokens.md`.
- **Discovery**: unauthenticated `GET /.well-known/teploy.json` on the dashboard
  listener (never the ingest listener), a stable persisted `instance_id`, the image
  label `dev.teploy.product=observe`, and `OBSERVE_INGEST_URL` to publish the ingest
  hostname.
- **Managed sites**: `external_ref` (idempotent per manager), optional domain,
  `managed_by`. API keys report `created_by`. Migration 067 only adds tables.
- **Go and Python SDKs** read `OBSERVE_ENDPOINT`, `OBSERVE_API_KEY` and the
  OpenTelemetry standard variables for options left unset, and send a credential only
  where it was issued for.
- **`observe reidentify --yes`** gives a restored copy a new `instance_id` and revokes
  every service token.
- **`POST /api/v1/sites/{site_id}/adopt`**: an admin hands an existing site to a manager.

### Changed

- **All SDKs** with an API key and no site now send none, so the key's site applies.
  They used to send `default`, which is refused for a key on any other site.
- **Webhook create** refuses a literal private, loopback or metadata address or a
  `localhost` name with a 400 unless `OBSERVE_WEBHOOK_ALLOW_CIDRS` covers it. These used
  to return 201 and never deliver. Existing webhooks are not affected.
- **Alert history** has a total order, so pages cannot repeat or skip a row.

### Fixed

- `GET /api/v1/audit/verify` no longer prints `%!(EXTRA ...)` in its detail text.

## v0.2.0 — 2026-10-20

Competitive-gap and hardening sweep (2026-10). Everything below is merged on
one branch; SQL and storage paths are unit-tested but were **not verified
against a live Nucleus** (integration tests were skipped in the build
environment) - see `AUDIT_OPEN.md` S1 for the verification checklist.

### Added

- **Stock Sentry SDKs** can use an Observe DSN (`https://<obs_key>@host/<site_id>`)
  via `/api/{project}/envelope/` and `/store/` for error events; other item
  types are acknowledged and dropped.
- **OTLP/gRPC** receiver for traces, metrics and logs (opt-in:
  `OBSERVE_OTLP_GRPC_ADDR`, optional TLS), same keys, scopes and limits as HTTP.
- **Trace search** span-attribute filters (`attr=key:op:value`, max 5),
  opt-in orphan traces (`include_orphans=true`), and stored **span links**
  (migration 057).
- **Alert metrics**: `trace_error_rate`, `trace_p95_ms`, `log_error_count`,
  `uptime_failures`; empty windows read as no-data. Opt-in
  `OBSERVE_ALERTS_TO_INTEGRATIONS=true` sends FIRE events to integrations.
- **Log query language** (`lq` on `/api/v1/logs/search`) with field terms,
  `attr.`/`resource.` keys, NOT/OR/grouping and keyset paging.
- **Error tracking**: server-side secret/PII scrubbing, issue merge/unmerge and
  assignment (migration 058), spike protection with sampled keep.
- **Integrations fire** on new issues and regressions (bounded async queue,
  SSRF-checked, cooldown plus hourly budget).
- **Surveys** server-side targeting and the `/t/observe-surveys.js` widget.
- **Cohorts** AND/OR/NOT rule trees, static cohorts (migration 060), and
  `cohort_id` on funnels and retention.
- **Persons**: identify traits, alias/merge, erasure tombstones (migration 061).
- **Flags**: condition groups, more operators, payloads, `GET /flags/config`
  and conformance vectors. **Experiments**: count/mean metrics (Welch),
  secondary metrics, contamination handling, peeking guard (migration 063).
- **Replay**: opt-in console/network capture, list filters, player panels
  (capture is inert on the rrweb delta recorder until its bundle is rebuilt).
- **SDKs**: breadcrumbs and flag clients for browser, Python and Go.
- Helm chart (`packaging/helm/observe`), install/upgrade/backup runbooks,
  hardening guide, and design notes for per-site RBAC, SAML, HA and PromQL.
- New env settings: see the README environment table.

### Changed

- Building Observe now requires Go 1.26 (module, CI, Dockerfile): the
  fixed golang.org/x/net (GO advisory, was v0.58.0) only builds on 1.26+,
  and govulncheck on 1.25 had no clean path to the fix. CI pins go 1.26
  (latest patch; 1.26.10 verified vuln-clean) and staticcheck 2026.2.2.

- **Behavior changes to review before upgrading:**
  - Email integrations now refuse non-public SMTP hosts (no private relay
    allowlist yet).
  - Cohort filter failures now fail the request (503/422) instead of silently
    showing unfiltered charts; `!=` cohort rules mean "no event has this value".
  - Experiment results exclude users exposed to several variants
    (`contaminated_users`) and conversions attribute to the first exposure.
  - `/flags/evaluate` writes at most one `flag_evaluations` row per
    (site, flag, variant, user) per 5 minutes (`OBSERVE_FLAG_EVAL_DEDUP_SECONDS`).
  - Log, metric, trace and cohort reads share the query admission limiter and
    can return 429/504; metrics series queries have a hard row cap.
  - `POST /api/v1/persons/properties` returns only an acknowledgement and
    requires an existing person; replace-all moved to
    `POST /api/v1/persons/properties/replace` (editor+).
  - Nucleus image is pinned (`v1.1.1`) in compose and CI.
- OTLP array/kvlist/bytes attributes are stored as deterministic text.
- Source maps resolve across URL/path/basename forms and keep the minified
  position (`orig_*`).

### Fixed

- Retention's chunked DELETE was unparseable at real table sizes: the
  identity predicate chained one OR group per distinct identity tuple (up
  to 500), past the engine parser's 256-deep expression limit, so any
  cleanup whose chunk held more than ~128 identities failed with
  "statement too complex" and left the rows in place. The delete now reads
  a bounded identity scan and matches it through a flat IN-parameter list
  (constant parse depth, one engine pass; 479 ms measured on a 6,001-row
  timestamp tie). The IN-subquery variant was measured quadratic and
  rejected.
- Data race in the query admission limiter refusal path.
- OTLP attributes with value `false`, `0`, `0.0` or `""` were dropped.
- Retention now covers `metric_points`, `host_metrics`, `uptime_results`,
  `performance_issues`, `service_dependencies`, `span_links` and
  `experiment_metric_events`.
- Documentation that contradicted the code (source-map upload field, shim
  behavior, SAML, integrations, cohorts).
- Public survey errors no longer leak internals; survey dedupe is per survey.

### Added (close-out session, 2026-10-04)

- `observe migrate` subcommand: applies the migration ladder without
  seeding, unblocking the isolated-restore runbook (migrate -> restore ->
  start). Verified against a fresh database on Nucleus v1.1.1.
- Populated-upgraded-store migration test: the six tables migrations
  048-063 ALTER are rebuilt in their pre-048 shape, populated, and
  upgraded — the path the live L9 corruption rode on, which fresh-store
  runs cannot see.
- Applied-script checksum pin: the migration runner's refusal to rerun
  an edited applied migration is pinned by test (documents why in-place
  L9 conversion is not a code change this repo can make).
- `OBSERVE_SMTP_PRIVATE_HOSTS`: exact-hostname allowlist letting email
  integrations dial internal/tailnet relays (resolve-once dial-IP kept;
  empty keeps the public-only SSRF posture).
- Sentry wire compatibility now honors the event `timestamp` (float
  seconds, ms or RFC 3339); more than 24h of future skew is refused at
  admission with a 400.
- Global security-header middleware (nosniff, referrer-policy,
  X-Frame-Options SAMEORIGIN, HSTS when the public URL is https);
  set-if-absent so handler-specific policies win.

### Changed (close-out session, 2026-10-04)

- Dependencies: grpc v1.83.2, pgx v5.9.2 (govulncheck GO-2026-6443,
  GO-2026-6348 and GO-2026-5004 were symbol-reachable); vendor
  regenerated from the pinned submodule revision.
- staticcheck triaged clean for the first time (dead code removed,
  struct-conversion rewrites, determinism pins in two-call form).
- surveys `ValidateAnswers` accepts Go-native `int`/`int64` answers in
  addition to the JSON-wire `float64`.
- The legacy-results golden compares floats with 1e-12 relative
  tolerance (gc fuses multiply-add on arm64 but not amd64; the byte-exact
  pin failed the arm64 CI job's suite).
- `scripts/audit.sh` modernized: checkout-relative paths, env-configured
  base URL and credentials, current tree layout, retired behaviors
  asserted as refused; 121/121 against a live seeded server.

### Security

- Pre-authentication cost caps on Sentry and gRPC ingest, negative key cache
  and per-IP failure limiter; gRPC authenticates before decoding.
- SSRF block list gains NAT64, 198.18/15, 192.0.0/24 and 240/4.
- Issue notification flood protection and Slack control-syntax escaping.
- CI: full-module `-race`, gofmt, govulncheck and staticcheck jobs; Caddy
  profile sends HSTS and related headers.
- New guard test refuses `ALTER TABLE ... ADD COLUMN` in migrations from 057 on.

### Audit rounds and hardening (written up 2026-09-20)

This part of v0.2.0 was first recorded under a separate `v0.2.0 — 2026-09-20`
heading before the release was tagged; it ships in the same v0.2.0 tag.
Four ChatGPT audit rounds plus a security hardening pass landed after
v0.1.9; the register (`AUDIT_OPEN.md`) carries per-finding records.
Highlights and operator-visible changes:

#### Security

- **Unified principal store** (migration 040): managed users can now sign in,
  role changes revoke live sessions/tokens, and OIDC identities are namespaced
  by issuer (`oidc:<hash>:<sub>`) and revocable — SSO sessions no longer
  bypass revocation.
- **Audit-key store** (migration 042): the audit chain is keyed by a dedicated
  persistent key (`data/audit.key`, or `OBSERVE_AUDIT_KEY`), with a rotation
  keyring (`OBSERVE_AUDIT_KEYRING`) and per-row key ids. Legacy rows verify
  against the legacy candidate set.
- **Stream tickets replace JWTs in query strings**: `EventSource`/export
  routes mint short-lived route-bound tickets (`POST /api/v1/auth/stream-ticket`).
  **Breaking:** normal JWTs are no longer accepted as `?token=` — consumers
  must mint tickets.
- **URL/privacy contract**: trackers send origin+path only; attribution rides
  explicit `utm_*` fields. Credentials/query/fragment never leave the page.
- Replay snapshots mask attributes; the asset proxy (`/api/v1/replay-assets`)
  gates replay-adjacent images behind a host allowlist.

#### Reliability

- **Idempotent ingest (wire protocol v2)**: producers stamp stable event ids;
  duplicate batches dedupe; replay retries are exactly-once (deterministic
  child ids + `replay_batches` ledger, migration 041). Retried chunks
  re-send identity-intact. SDKs ship with the server — bump tracker SDKs
  together with the server.
- **WAL segments**: the ingest WAL rolls at `maxBytes` with a real total cap
  (`OBSERVE_WAL_MAX_TOTAL_BYTES`, default 512 MiB, oldest-segment drop,
  surfaced in `/healthz`) and streaming replay (no backlog materialization).
- **Snapshot-lease backups** (requires Nucleus v1.1.1): dumps run inside
  `ACQUIRE SNAPSHOT LEASE` — one point-in-time across SQL tables and KV
  source maps, which are now included in the archive and verified at restore.
- Browser tracker: bounded automatic retry with backoff and drop-oldest.

#### Operations

- **CI keys**: telemetry/sourcemap-upload keys must be minted with
  `scopes:["publish"]` (plain telemetry keys no longer publish) — mint new
  keys if CI uploads sourcemaps.
- CI gained a ui-freshness gate, a pinned-Nucleus integration job, and
  Playwright e2e smoke tests.
- Nucleus engine pin bumped **v1.0.0 → v1.1.1** (see `teploy.yml`): WAL
  format v2 (auto-upgrade on first open; the original log is preserved as
  `mvcc.wal.v1` for rollback), stable MVCC ids, atomic commit records,
  tail GC, and the snapshot-lease primitive this release's backups use.
  Verified: full suite (44 packages) green against the v1.1.x image.
- Migrations 041-044 apply automatically on boot; 043 leaves
  `replay_batches_pre043` as a recovery artifact (drop manually after
  the copy is confirmed).

## v0.1.9 — 2026-08-26

### Added

- **Conversion goals carry money.** Observe could tell you 412 people signed
  up; Plausible and Fathom could tell you what those signups were worth, and
  that was the one place conversions were behind. A goal now takes a value and
  an ISO-4217 currency, and `GET /api/v1/goals` returns `total_value_minor`
  alongside the count. Two sources: a **fixed amount per conversion**, and
  **an amount sent with each event** (`value_source: "event"`, read from a
  property — `revenue` by default), so a $12 order and a $400 order are not
  averaged into a fiction. Both shipped; per-event was cheap once the fixed
  path existed, because it is the same query with a `SUM` on it.
  - Money is an **integer count of minor units** end to end — `value_minor`,
    `total_value_minor` — and becomes a decimal exactly once, in the browser.
    A float64 cannot hold 0.1, so a running total of order values drifts, and
    a revenue figure that disagrees with Stripe by two cents is worse than no
    figure. Per-event totals are summed in Nucleus as `BIGINT`s, each event
    scaled and rounded *before* it enters the `SUM`.
  - "Minor unit", not "cents": ISO-4217 gives JPY an exponent of 0 and the
    Gulf dinars 3, so ¥5,000 is 5000 units, not 500,000. The exponent table is
    mirrored in Go and TypeScript.
  - **Nothing defaults to USD.** A value with no currency is rejected at the
    API rather than stamped with a guess, and the UI prints no money for a
    goal that has none. A self-hosted tool does not get to assume its operator
    bills in dollars.
  - Goals gained `PUT` and `DELETE` endpoints. Every goal that exists today
    predates the money, and without an edit path the only way to value one
    would be to delete it and lose the id conversions are reported against.
- **An MCP server, at `POST /api/mcp`.** Observe had comparable capability
  behind `/api/v1/*` but no discoverable typed interface, so an agent had to be
  hand-told every route and payload shape. Seven read-only tools —
  `observe_tables`, `observe_query`, `observe_explain`, `observe_ask`,
  `observe_list_incidents`, `observe_live_stats`, `observe_list_flags` — each
  wrapping a service method the dashboard already calls, so there is no second
  source of truth. Tokens (`tpo_` prefix, SHA-256 at rest, viewer/editor role)
  are minted and revoked in Settings → MCP. The JSON-RPC plumbing is a port of
  teploy-dash's, which had already been written and tested. See `docs/mcp.md`.
- **MCP reaches analytics aggregates only, by allowlist.** Observe holds
  personal data, and a raw query tool over an analytics warehouse is an
  exfiltration primitive. Every table named after FROM or JOIN — at any nesting
  depth — and every column must be on an explicit allowlist; `SELECT *` and
  schema-qualified references are refused; person-level tables, session replays,
  heatmaps, cohort membership and LLM prompts are unreachable through any tool
  or any token. An allowlist rather than a denylist because the failure mode has
  to be a refusal when a migration adds a table, not a leak when nobody
  remembers. `observe_ask`'s generated SQL passes through the *same* gate a
  hand-written query does — the model is shown the allowlist as its schema, and
  what it produces is then checked anyway, because a prompt is not a control.
  Read-only is a separate axis from sensitivity: the role governs mutation, and
  v1 ships no PII-enabled token of any kind.
- **Every MCP call lands in the audit trail** with the token id, the tool, the
  arguments as given and the reason for any refusal — denials and rejected
  credentials included, not just successes. (Dash's MCP has no equivalent: it
  logs a line to stdout and that product has no audit package at all.)

- **An "AI Assistant" traffic channel.** Referrals from ChatGPT, Claude, Grok,
  Perplexity, Gemini, Copilot, DeepSeek, Mistral, Meta AI and friends were all
  falling through to "Referral", alongside any random blog. They are now their
  own channel, because the acquisition story is different: nobody linked to
  you, a model cited you. Matched on the referrer host and on `utm_source`,
  since AI surfaces often strip the referrer header. `bing.com/chat` is
  deliberately absent — it cannot be told apart from Bing search by referrer.

### Changed

- **The sidebar entry for `/insights` is now "Funnels & Goals".** Funnels,
  goal conversions, conversion correlations, retention and journeys all live
  behind it, and "Insights" named none of them — it is a category, not a thing
  anyone looks for, and someone hunting for funnels scanned twenty-six nav
  items without recognising one. The route is unchanged, so every existing
  link, including the cohort deep-link from `/cohorts`, still works. The
  command palette entry now matches "conversion", "funnel", "goal", "revenue"
  and "drop-off" as well, and each of the five panels opens with a heading and
  a line saying what it answers, plus an empty state that says what to do —
  which for goal conversions is "create a goal", since the panel is empty by
  definition until one exists.

### Fixed

- **The goals panel threw on every site that had a goal.** `GoalConversion`
  embedded `Goal`, so `encoding/json` flattened it and the dashboard's
  `g.goal.name` read a key that was not there — the exact failure
  `docs/api-shape-convention.md` forbids embedding to prevent. It is a named
  field now, matching the shape the client has always expected.
- **Channel classification matched substrings, not hosts.** `sandbox.company`
  contains `x.com` and was reported as Social; `kaolin.io` contains `aol` and
  was reported as Organic Search. Matching is now host-aware: a dotted entry
  matches the host or a subdomain of it, a bare brand entry matches a whole DNS
  label (so `google.co.uk` and `news.google.com` still match, `kaolin.io` does
  not). Silent mis-attribution — a wrong channel looks exactly like a right one.
- **Every Gmail referral was counted as Organic Search.** Webmail lives on the
  search engines' own domains (`mail.google.com`, `mail.yahoo.com`), and search
  was checked before email. Channels are now ordered most-specific first. This
  predates the host-aware matching; the substring match hid it rather than
  caused it.
- Google's AI surfaces (`gemini.google.com`, `bard.google.com`) matched the
  `google` search entry, so AI traffic was not merely uncategorised — some of
  it was attributed to organic search. The AI catalogue is checked first.


### Added

- **The selected date range now survives navigation and reload.** It lived only
  in `useFilters`' in-memory state, so routing back to the dashboard from Errors
  or Traces snapped it back to "Last 24 hours" and any longer window had to be
  re-picked every time.

  It persists in `localStorage` under `observe.range`, following the pattern the
  site selection already uses, rather than going in the URL: the range applies
  across every route and belongs to the operator, not to a link, and a URL that
  pinned `from`/`to` would freeze a rolling window into a shared link. What is
  stored is the **label**, not the instants, for anything rolling — "Last 7
  days" names a window relative to now, so restoring frozen timestamps would
  quietly pin the dashboard to whenever it was first picked and it would stop
  showing today. Only a genuinely fixed selection (a hand-picked Custom range,
  or one the arrows stepped off its preset) restores its instants verbatim.

  The stored value is treated as hostile, because an older build or another tab
  can leave anything there: blocked storage, unparseable JSON, a missing field,
  an unparseable instant and a reversed range all fall back to the default
  range, and a **rolling label this build no longer offers** — four presets were
  removed in the entry above — falls back too rather than rendering a blank
  range. A *pinned* removed label keeps its dates and is relabelled Custom,
  since the dates are still real. `ui/src/utils/ranges.test.ts` covers each
  case. Bare routes (share links, embeds) deliberately do not adopt it.

### Changed

- **"Visitors by Country" was not a world map.** Every landmass on it was one
  hand-drawn path of three crude polygons, and the countries were roughly sixty
  hardcoded `[code, x, y]` pixel guesses in an 800x400 box, drawn as bubbles.
  Anything not in that list of sixty was invisible, and the outline resembled
  nothing on Earth.

  It is now a choropleth over real geometry: **Natural Earth 1:110m Admin 0
  Countries**, which is public domain, committed at `ui/src/data/world110m.ts`
  and imported by the bundle so the dashboard still works air-gapped. Provenance,
  licence text and the processing applied are recorded in `ui/src/data/README.md`;
  `scripts/gen-world-geometry.mjs` regenerates the file from a pinned Natural
  Earth tag. 174 countries, 98 KB (39 KB gzipped), and it lands in the lazily
  loaded dashboard route chunk rather than the entry.

  Path coordinates are degrees written as `longitude,-latitude`, so the SVG
  viewBox **is** the equirectangular projection and nothing projects anything at
  runtime. Countries match on ISO-3166-1 alpha-2 resolved from Natural Earth's
  `ISO_A2_EH` — the plain `ISO_A2` field carries `-99` for France and Norway, so
  the obvious mapping would have silently lost both. A country with no data is
  neutral land rather than a zero-visitor highlight, and the fill ramp is mixed
  from the existing suite tokens (`--obs-accent` into `--obs-border`) so it
  follows the theme. The ramp is a cube root of the ratio to the maximum: visitor
  counts are long-tailed, and `log1p` put a 1,210-visitor country on the same
  step as a 4,820-visitor one.

  **Codes the geometry cannot claim are counted and printed under the map**, not
  dropped — Natural Earth has no admin-0 feature for Hong Kong or Macao at any
  scale, and those are real traffic. Countries too small for a polygon at this
  resolution (Singapore, Malta, Bahrain, the Maldives) are drawn as discs at
  Natural Earth's own tiny-country points and take a fill from the same scale.
  `ui/src/utils/worldMap.test.ts` covers the code mapping, the scale at both
  ends, and every way the breakdown can arrive malformed.

- **The date range menu carried three pairs of buttons that meant the same
  thing.** "This week" sat next to "Last 7 days", "This month" next to "Last 30
  days", "This year" next to "Last 12 months" — eleven entries asking for a
  choice that barely changed the answer. It is now the rolling-window set
  Plausible and Fathom settled on: Today, Last 24 hours, Last 7 days, Last 30
  days, Last 90 days, Last 12 months, All time, plus **Custom**, which is what
  actually covers a to-date or arbitrary window and is why the calendar-to-date
  entries could go. "Last 6 months" went with them — 90 days and 12 months
  bracket it. The label *is* persisted now (see "The selected date range now
  survives navigation" below), but only in one browser's localStorage and with
  an explicit fallback for a label this build no longer offers — no saved view,
  board or scheduled report stores one. The boards page keeps its own
  window list because its keys are persisted per board; only its "Last 24h"
  label was aligned to read "Last 24 hours".

### Fixed

- **The "Partial" visitor-coverage badge fired on installs that had never lost
  anything.** It decided purely from where the selected range starts relative to
  a retention cutoff, and never asked whether any data had actually been pruned.
  So this install — which has been collecting since 2026-06-26 — was told, on
  "Last 12 months", that its per-visitor data older than 90 days "has been
  removed by retention". Nothing had been removed; the site did not exist yet. A
  brand-new install got the same false warning on its first day, and so did an
  empty one with no data at all.

  A retention cutoff is only evidence of loss when data older than it once
  existed. The deciding fact is the site's own earliest data, and the pageview
  rollup is where to read it: `stats_daily` carries **no retention policy at
  all** (`jobs.DefaultPolicies` lists `events`, `stats_hourly` and `sessions`,
  not it), so it reaches back further than any table a unique count can come
  from — exactly the comparison the note needs. `MIN(ts_bucket)` is a
  single-column aggregate, the one query shape that streams on a large Nucleus
  table instead of being rejected by the memory limiter (see
  `docs/operations/issue-duplicate-collapse.md`); measured against the live
  instance it returns in 10 ms.

  `GET /api/v1/stats/unique-coverage` is called on every dashboard load and used
  to run no query, so it stays cheap: the lookup happens only when retention
  *could* have pruned something — a range sitting inside retention cannot be
  missing anything however old the site is, and returns with no query as before
  — and the result is memoised per site for 10 minutes (1 minute for a failed
  lookup, which must not silence a real warning for long). A failure is logged
  and never swallowed; unknown, failed and empty all resolve to *no warning*,
  because an install with nothing in it must never be told its history was
  pruned.

  Where the note does fire it now means what it says. A range longer than the
  site's history also reports the window the figures really describe — the
  site's first day — instead of a twelve-month claim it cannot back. The same
  correction applies to the filter-forced-to-raw-events path, where a filter on
  `pathname` / `event_type` / `distinct_id` pins the read to raw events.
  Which table answers a range is unchanged: retention alone decides that, and it
  does not depend on how much data a site has.

- **Ten cron monitors filled the analytics chart with a solid block of orange.**
  `incidents` held 12,398 rows — 6,192 closed incidents at two rows each plus 14
  open, every one severity `warning` and source `cron`, from ten distinct
  monitors. Charts draw one translucent band per incident, so thousands of them
  compose into a wash of colour with the series invisible underneath.

  The detector measured a monitor against its **grace period alone** and never
  read its `schedule`. A cron that legitimately runs hourly with a five-minute
  grace is therefore missed for fifty-five minutes out of every hour: an
  incident opens, the next hourly ping closes it, and the cycle repeats — one
  incident per cron run, forever. It was never a dedup failure; every cycle's
  incident was genuinely new. `CheckMissed` now allows `last check-in +
  the schedule's period + the grace`, reading the period from the `@`-shorthands,
  `@every`, and 5- or 6-field cron expressions. A schedule it cannot read
  contributes zero, which is exactly the old behaviour, so nothing silently
  stops alerting.

  Two things made it worse. The dedup guard was `if active, _ :=
  ActiveByRule(...)`, which reads a *failed* query as "nothing is open" and
  declares another incident — on a 45s tick, one per tick for as long as the
  query keeps failing. And `ActiveByRule` read every row for the rule and
  collapsed them in Go, so it got slower as the table grew, on a table that was
  growing because of this. `incidents.EnsureOpen` replaces the pattern at both
  auto-declare call sites: it reuses the rule's open incident and returns lookup
  errors instead of swallowing them. The collapse to one row per incident now
  runs in the database (`argMax(col, updated_at) GROUP BY incident_id`), so the
  read returns one row instead of thousands, and `InRange` is capped so the
  marker overlay cannot become a megabyte of JSON.

- **A cron heartbeat client hanging up left its incident open forever.** The log
  carried `cron incident auto-resolve failed ... context canceled` on repeat.
  The hook that resolves a monitor's incident when it checks back in ran on the
  **check-in request's own context**, so `curl -m 5` timing out, or a cron job
  killed mid-ping, cancelled the close. It was a race the growing table kept
  losing. The hook now runs detached from the request with its own 15s deadline.

- **The chart now degrades legibly when the marker data is pathological.**
  Markers are clamped to the plot window, merged when they overlap or sit within
  4px of each other (per severity, so a merged band keeps a colour that means
  something), and capped at 30 bands; the count of incidents not drawn appears
  beside the legend. A window holding 6,206 incidents renders as a readable
  chart rather than a solid block, whatever the API returns.

  Migration **035** repairs the rows already on disk: rename aside, recreate,
  and copy back one row per monitor for cron incidents (closed) plus every
  non-cron incident unchanged. Unlike 034 it is small — measured complete inside
  a 48 MB query budget, 128 times smaller than the live accessory's, so nothing
  needs raising. `docs/operations/cron-incident-flood.md` has the analysis, the
  measured costs and the verification queries.

- **Export on the Incidents page threw on render.** It read a `resolved`
  variable that does not exist in that component; the state is called `recent`.
  A `tsc --noEmit` over the app surfaces it, which is worth doing before a
  release — the bundler does not typecheck.

- **The sort control on the breakdown panels did nothing on a small site, and
  the ten rows it showed were not the top ten.** Nothing decided the order of
  rows that tie, and on a low-traffic site nearly every browser, country and
  referrer sits at one or two visitors.

  Nucleus emits `GROUP BY` results in hash order, so `ORDER BY visitors DESC`
  by itself left the tied group unordered — verified on v0.1.8 with six paths
  tied at one view each, where `LIMIT 3` returned zebra/pear/fig and `LIMIT 10`
  returned pear/apple/fig/kiwi/zebra/mango. The truncated read was therefore an
  arbitrary three of the six rather than a prefix of the full list, which is
  what made "View all" reshuffle the rows already on screen instead of adding
  to them. Every breakdown now carries a label tie-break.

  One trap inside that fix, now in CLAUDE.md: Nucleus resolves `ORDER BY`
  against the select list's *output* names and silently ignores a term it
  cannot resolve. Screens, UTM and entry/exit pages all project their label
  under a different name than the source column, so the obvious tie-break there
  parses, runs, returns rows and does not sort.

  `TopChannels` had the same problem in Go: it built its result by ranging over
  a map — randomised order — and sorted on the count alone, so tied channels
  came back differently on every request. It also ignored the `limit` argument
  entirely. Both fixed, and the handler now passes the limit through.

  The dashboard half: the panel rendered the server's array verbatim for the
  default descending direction and only sorted on the ascending click. `Array.
  sort` is stable, so once every value tied, the ascending pass reproduced the
  order it was handed and the arrow appeared to do nothing at all. It now sorts
  both directions on the same value-then-label order, and the button says which
  metric it ranks on — the panels rank on pageviews or on visitors depending on
  which one they are, and an unlabelled arrow gave no way to tell.

  **Not caused by the replacing-rollup work below** — the tie order was
  undefined before it and the sort control had never sorted its default
  direction. The separate gap that work left is closed in the entry below.

- **Visitor figures were silently under-reported on any range longer than raw
  retention.** Moving unique counts off the non-additive rollup column and onto
  raw `events` fixed a 3-8x over-count but left the panels reading different
  windows: pageviews come from `stats_hourly` / `stats_daily`
  (`OBSERVE_HOURLY_RETENTION_DAYS`, 365, then daily indefinitely), uniques came
  from `events` (`OBSERVE_RAW_RETENTION_DAYS`, 30), and entry/exit pages from
  `sessions` (90). The date picker offers Last 90 days, Last 12 months and All
  time, so picking any of them put a full-range pageview number beside visitor
  numbers covering only the last 30 days, with nothing saying so.

  The source is now tiered by what can answer the range **exactly**, and the
  tier is decided by the range's `from`, not its length — a one-week window
  sitting a year back is outside raw retention just as much as a twelve-month
  one.

  1. Inside raw retention: `COUNT(DISTINCT session_id)` over `events`, as
     before.
  2. Past raw retention, inside session retention: the session-grain `sessions`
     table, which holds one row per session and therefore counts exactly and
     cheaply. This extends accurate uniques to 90 days at no cost. It covers
     the overview tiles, the visitor series, and the referrer, channel,
     browser, OS, device, screen, country, language and UTM breakdowns; entry
     and exit pages already read `sessions` and now agree with the rest.
  3. Past both: the figure the surviving data supports, plus an explicit marker
     that it covers a shorter window than the range. Returning the smaller
     number in silence was the bug.

  Both windows are read from the running retention policy rather than a
  constant, so raising `OBSERVE_RAW_RETENTION_DAYS` widens the exact tier with
  no code change, and a policy of 0 days (prunes nothing) never downgrades
  anything. `GET /api/v1/stats/unique-coverage` returns the tier, the window
  actually covered and the sentence to show; it runs no query. The dashboard
  renders it as a "Partial" note above the tiles whenever the answer is not
  exact.

  Two consequences worth knowing. A filter on `pathname`, `event_type` or a
  cohort's `distinct_id` names a column `sessions` does not carry, so such a
  read stays on raw events past raw retention — and gets the same marker
  naming the 30-day window rather than a quietly smaller number. And in the
  sessions tier the Sessions tile reports the session grain the bounce rate and
  average duration already use; the visit grain raw events give it
  (`COUNT(DISTINCT visit_id)`, a visit being one clock hour) has no
  session-grain equivalent.

- **Migration 034 could not run at all — on a fresh install or on the live
  upgrade path — because of a comment.** Nucleus v0.1.8's SQL lexer panics on a
  non-ASCII character followed by a number inside a `--` comment and drops the
  connection; the migrator reports it as `unexpected EOF` with nothing pointing
  at prose. `034`'s header said `1, 2, 4, 8 … 4096`, so every `schema.Apply`
  failed at 34 and the next deploy of the live instance would have crash-looped.
  Now ASCII. `TestMigrationsAvoidNucleusLexerPanic` rejects the shape without
  needing a database, and `TestMigrationsApplyToFreshDatabase` runs the whole
  chain against a scratch engine. The same character followed by a word is
  harmless, which is why the em dashes in seventeen other migrations are fine.

  034's note also claimed a failure rolls the whole migration back. It does not:
  DDL is not transactional in Nucleus — `BEGIN; ALTER TABLE t RENAME TO t2;
  ROLLBACK;` leaves the table renamed — so a failed copy leaves `issues` empty
  and the data in `issues_pre034`. The corrected note carries the recovery.

- **`backup` silently skipped four tables that do not exist, and 31 that do.**
  `Tables` named `monitors`, `crons`, `share_tokens` and a second copy of the
  report schedules as `reports`. None of those is a table, and a name that is
  not a table dumps zero rows and is recorded as a *successful, empty* table —
  so uptime monitors, cron monitors and share links had never been backed up.
  In the other direction the list simply omitted 31 real tables, `stats_daily`
  (the one rollup with no retention policy) among them. Neither failure produced
  any output. The list is now the schema's, and `TestTablesMatchSchema` compares
  it against `internal/schema/migrations` in both directions, so a table added by
  a future migration fails the build unless it is backed up or explicitly
  excluded with a reason. `restore` derives its allowlist from the same list, so
  it was refusing to restore the tables it was never given.

- **Eight more `INSERT … SELECT FROM <same table>` writers were doubling their
  table on every call** — the `issues` shape, in `experiments` (Start/Stop),
  `sso_configs` (Enable), `dashboards` (Delete), `dashboard_panels`
  (DeletePanel), `saved_views` (Delete), `users` (UpdateRole) and
  `scheduled_exports` (Delete). The five replacing tables now read through the
  argMax collapse before inserting, and their reads collapse too: a completed
  experiment could report as running, an enabled SSO provider as disabled, and
  `List` returned one entry per surviving version. The two plain mergetrees have
  no version column and so no collapse to read through, and are fixed on their
  own terms below.

  Two sites reported as doubling do **not** double and were left alone:
  `incidents.Close` and `exports.recordRun` bound their SELECT with `ORDER BY …
  LIMIT 1`, and Nucleus honours both inside an `INSERT … SELECT` (verified on
  v0.1.8; the live `incidents` table holds exactly 2 rows per closed incident,
  not 2^n). Tests now pin that, because the LIMIT reads like formatting and is
  the only thing standing between those two and the `issues` outcome.

- **A demoted admin could keep reading as an admin.** `users` is a plain
  mergetree with no version column, and `UpdateRole` appended a new row while
  `List` and `Get` read the raw table with no dedup at all — so after a demotion
  both the `admin` row and the `viewer` row existed and whichever came back
  first won. It now does a real replace (delete then insert, in one
  transaction), which leaves exactly one row per user, collapses any duplicates
  an earlier call wrote, and stops overwriting `created_at` with the edit time.

- **A deleted saved view came back as a nameless entry.** `Delete` appended a
  blank tombstone that `List` still returned, so the view could not be removed
  from the UI and the row stayed on disk forever. It hard-deletes now, matching
  `boards.DeleteBoard` and `DeleteGoal`; `List` still filters the tombstones an
  older install left behind. `scheduled_exports.Delete` likewise hard-deletes
  rather than appending an `enabled='false'` row, which also clears the run
  history that nothing could read once the export was gone.

- **The `issues` table was doubling in size on every error batch, and had
  reached 16,847,389 rows on the live instance.** `bumpIssue` and
  `UpdateStatus` were both

      INSERT INTO issues (...) SELECT ... FROM issues WHERE issue_id = $1

  which writes one row per row the SELECT returns. That is only harmless if
  the engine collapses a ReplacingMergeTree's superseded versions, and Nucleus
  does not: its read-time dedup is a process-global registry that CREATE TABLE
  populates and a restart repopulates only for the tables listed in the data
  directory's `engines.json` — and every table older than that file is absent
  from it. The live instance's `engines.json` lists exactly one table, so
  every read there returns every version, and each bump inserted as many rows
  as already existed. Measured on a scratch Nucleus v0.1.8: 1, 2, 4, 8 … 4096
  over twelve bumps. Both writers now read through the latest-version collapse
  before inserting, so exactly one row is written however many versions exist.

- **Every read of `issues` returned an arbitrary version.** An issue marked
  resolved could keep reading as open, the grouphash lookup that
  `ResolveIssue` uses on a cache miss could return a stale event count, and
  `ORDER BY last_seen` sorted on whichever `last_seen` came back. The issue
  list, the single-issue read, the grouphash lookup and the full-text search
  hydration all collapse by `argMax(col, version)` now — and `status`, which
  changes between versions, is filtered *after* the collapse rather than
  inside it.

- **Deleted alert rules, webhooks, uptime monitors, cron monitors,
  integrations, report schedules and log pipelines kept running.** All seven
  soft-delete by writing a new version with `enabled = 'false'`, and all seven
  read `WHERE enabled = 'true'` against the raw table — which still matches
  the pre-delete version. So a deleted alert rule kept evaluating and firing,
  a deleted webhook kept receiving payloads, a deleted uptime monitor kept
  issuing HTTP requests, a deleted cron monitor kept alerting on missed runs,
  a deleted integration kept being delivered to, a deleted report schedule
  kept emailing, and a deleted log pipeline kept processing (and dropping)
  log lines. Each now collapses to the latest version per key and filters
  `enabled` after the collapse; each soft-delete reads through the same
  collapse so it writes one row rather than one per version.

  **Security-relevant:** a cron monitor's ping token is the credential that
  authorizes a heartbeat, and deleting the monitor is the only way to revoke
  it. `RecordCheckinByToken` filtered `enabled` against the raw table, so a
  deleted monitor's token kept authenticating indefinitely.

  Report schedules had a second symptom from the same cause: a live schedule
  was read once per surviving version, so one send cycle mailed every
  recipient several times.

- **Feature flags and surveys resolved an arbitrary version to the SDK.**
  `Evaluate` took `rows[0]` of an uncollapsed read, so a flag turned off could
  keep evaluating true for every SDK caller (and one turned on could stay
  false). Surveys had the same shape on `GetActive` and — the one that
  matters — on `SubmitResponse`, whose site-ownership and status check is the
  only gate on a public, unauthenticated endpoint.

- **`DeleteGoal` did not delete.** It was a literal `return nil` with a
  comment claiming a ReplacingMergeTree cannot delete. It can: `DELETE`
  removes the physical rows, which is what the rollup jobs already depend on.
  It now deletes, scoped by `site_id` so a guessed goal id cannot reach across
  sites.

- **Backups captured every superseded version, and restore re-inserted them
  all.** A backup carried the same duplicates the read path has to work
  around, and restoring one could bring a soft-deleted webhook back alive.
  `observe backup` now dumps a ReplacingMergeTree collapsed to one row per
  key, discovering the column list at runtime so a column added by a later
  migration (`cron_monitors.ping_token`, `sessions.release_tag`) is still
  carried.

- **Migration 034 collapses the duplicate `issues` rows already on disk.**
  Same shape as 033: rename aside, recreate, copy the highest-version row per
  key across, `issues_pre034` left in place as a recovery artifact. It runs on
  the next start, before the listeners bind. **On an instance the size of the
  live one this needs more memory than Nucleus allows a query by default —
  see `docs/operations/issue-duplicate-collapse.md` before deploying.**

- **The dashboard reported several times more traffic than it had.** On the
  live instance a window whose raw events prove 72 pageviews and 11 sessions
  was shown as 158 pageviews and 91 visitors. Two independent causes, both
  fixed:

  *Duplicate rollup rows were being summed.* `stats_hourly`, `stats_daily`
  and `sessions` are ReplacingMergeTree tables and their rollup jobs
  deliberately recompute an overlapping window on every tick, relying on the
  engine to collapse the repeats down to the highest version. Nucleus does
  not do that reliably — it collapses within a memtable but leaves rows
  written into separate segments in place, has no OPTIMIZE or merge-now
  command, and `FINAL` parses but is silently ignored. The live `stats_hourly`
  was carrying 740 duplicated bucket keys out of 1956 rows, the oldest two
  months old, and every read summed them. Reads now collapse by version with
  `argMax` over the table's declared ORDER BY key, and each rollup job clears
  the window it is about to rewrite so no duplicate key is written in the
  first place.

  *Unique counts were being summed.* `visitors` in the rollups is a
  COUNT(DISTINCT session_id) taken per bucket and per pathname, so a session
  spanning two hours or visiting two pages was counted once per group.
  Summing them inflated the number even after the duplicates were gone —
  91 became 41 rather than 11. Unique visitor and session counts now always
  come from raw `events`, which is what the reference implementation umami
  does and what ranges under 24h already did; the same site no longer reports
  one figure below 24h and a three-to-eight-times larger one above it. The
  cost is that unique counts are now bounded by raw-event retention
  (`OBSERVE_RAW_RETENTION_DAYS`, default 30) rather than by rollup retention.
  Pageview counts keep the rollups' longer reach.

  Affected everywhere the two tables are read: the overview tiles, the
  pageview time series, top pages, top referrers/browsers/countries/OS/
  devices, entry and exit pages, the session list, bounce rate and average
  duration, retention cohorts, release health and crash-free percentage, and
  the sessions CSV/JSON export.

- **Migration 033 collapses the duplicate rows already on disk.**
  Non-destructive in the style of 027/028: rename aside, recreate, copy the
  highest-version row per key across. `stats_hourly_pre033`,
  `stats_daily_pre033` and `sessions_pre033` are left in place as recovery
  artifacts — drop them by hand once the copy is confirmed. `stats_daily` has
  no retention policy, so nothing else would ever have removed its copies.

- **The replay integration tests are repeatable.** They used fixed site and
  replay ids, so a second `go test ./...` against the same engine counted the
  previous run's rows and failed.

- **Every custom event property sent by the npm browser SDK was stored as
  `{}`.** `track()` spread the caller's props across the top level of the
  ingest payload, and the server reads properties only from a nested
  `properties` object — so `track("signup", { plan: "pro" })` stored an event
  with no properties at all. The SDK now nests custom props under
  `properties` and keeps only the keys the server actually reads as fields
  (`url`, `referrer`, `title`, `language`, `screen`, `distinct_id`,
  `release`) at the top level. The naive version of this fix — nesting
  everything — would have broken pageview attribution, because `pageview()`
  routes `url`/`referrer`/`title` through the same call; a test pins that.

  `identify(userId, traits)` was the same bug: traits went top-level and were
  discarded. They are now properties. The embedded tracker
  (`/observe.js`, what a `<script>` install loads) always sent the correct
  shape and was never affected, nor were the Go, Python or Sentry-shim SDKs —
  none of them post analytics events.

- **The ingest endpoint now collects unknown top-level keys into
  `properties`.** Payloads in the old flat shape are already deployed and
  cannot be recalled, and the `from-posthog` migration recipe taught the same
  flat shape, so their data was being dropped on arrival. An explicitly
  nested `properties` entry wins over a same-named flat key, and collected
  keys are capped at the existing 50-property limit in sorted order rather
  than pushing an otherwise-valid event over it and getting the whole event
  rejected.

## v0.1.8 — 2026-08-21

Thirty-five commits since v0.1.7 on 2026-07-15. The three entries already
written up below are the large ones; the rest of what shipped is recorded here.

### Added

- **A share token can read a service's RED metrics.** `GET
  /api/v1/traces/services` now accepts a share token (`X-Share-Token`) as well
  as a session JWT. This exists so a machine can read: a user JWT expires in 24
  hours and belongs to a person, and the ingest API keys are write-scoped, so
  before this there was no credential a worker could hold to read anything.
  teploy-ship uses it to put a service's measured before/after on a pull
  request.

  Deliberately narrow. It is GET-only, pinned server-side to the token's own
  site, long-lived and revocable — and it is the **only** trace route opened
  this way. Every other one returns payloads (waterfalls, span attributes,
  search) and still requires a session. Verified against a live engine rather
  than a mock: site pinning, non-GET refused, and revocation honoured.

- **Live stats accept a share token too**, for the same reason, and country
  resolution now handles IPv6 rather than leaving those visitors unattributed.

### Fixed

- **Browser ingest was rejected** because the tracker sent no site-scoped API
  key.
- **The container health probe timed out on its own database connect.**
  `/healthz` runs a real `SELECT 1`, and a cold pool connect measured ~7.8 s
  against a 3 s timeout, so the container flapped between healthy and not. The
  shape is worth remembering: a health endpoint that touches a dependency needs
  a timeout sized for a cold connection, not a warm one.
- **The traces service cache was keyed on window *length* rather than window
  *bounds***, so two different windows of the same duration shared an answer.
- **OTLP log exports over the batch cap were lost** instead of being split.
- Source-map retention could not run when an upload failed.
- Bootstrap, session, backup, explorer and worker-lifecycle security gaps.

### Changed

- **Ingest, span, log and metric inserts are batched** and retention deletes
  are chunked; traces and metrics no longer drag whole tables into Go.
- The nucleus engine is pinned by tag and its memory capped in the deploy
  config, rather than floating on `:latest`.

### Internal

- **Integration tests now skip unless the engine is actually Nucleus.** Every
  one of them resolved its DSN to `postgres://postgres@localhost:5432` by
  default and only checked that a connection *succeeded* — so on any machine
  running PostgreSQL the whole integration suite silently ran against the wrong
  engine and reported failures that look like regressions ("syntax error at or
  near ORDER" for MergeTree DDL, columns "missing" that Nucleus resolves to
  NULL). The guard now consults the client's own `IsNucleus()`.

### Added

- **OTLP protobuf ingest, and the logs signal.** `/v1/traces` and `/v1/metrics`
  previously accepted only `application/json` and answered protobuf with a 415,
  and there was no `/v1/logs` at all — so a stock OpenTelemetry SDK or Collector
  pointed at Observe exported nothing unless it was reconfigured with
  `OTEL_EXPORTER_OTLP_PROTOCOL=http/json`, and dropped logs entirely. All three
  signals now accept both `application/x-protobuf` (the exporters' default) and
  JSON. Protobuf is translated into the same request the JSON path builds, so
  ingest, validation and storage stay single-sourced. OTLP logs land in the same
  store as `/api/v1/logs`, so pipelines, search and the UI work on them with no
  extra wiring; severity maps to Observe's levels, and `service.name` plus the
  resource attributes are carried onto every record. Verified end to end against
  the real OpenTelemetry JS exporters. gRPC remains unsupported — use HTTP
  transport or a Collector.

- **Cross-product dashboard switcher.** A top-left dropdown (in the sidebar) lets you jump between the deployed Teploy dashboards — Dash, Observe, and Ship. Configure the sibling URLs with `TEPLOY_NAV_DASH_URL` and `TEPLOY_NAV_SHIP_URL` (same env convention across all three products); the switcher only appears once at least one sibling URL is set. Exposed via `/api/v1/config`.
- **Single sign-on (OIDC).** Observe can act as an OpenID Connect relying party: delegate login to your own identity provider (Okta, Azure AD/Entra, Google Workspace, Keycloak, Authentik — "generic OIDC") or to Teploy Platform acting as the IdP for Cloud. The IdP authenticates the user; Observe verifies the signed ID token (authorization-code flow with PKCE, state, and nonce) and maps a claim to the same admin/editor/viewer roles it already uses — a `teploy_role` claim wins, otherwise a group claim is matched to configured admin/editor/viewer groups, otherwise a configurable default (viewer). It then mints Observe's normal JWT, so the SPA and every downstream check treat an SSO session identically; the role is re-read from the token on every login, keeping the IdP authoritative. Password login stays available as the break-glass path. Enable with `OBSERVE_OIDC_ISSUER` + `OBSERVE_OIDC_CLIENT_ID` (see README for the full variable list). When SSO is configured, the first-run open-access grace period is disabled (authentication becomes required). The login page shows an SSO button when it's enabled.

## v0.1.7 — 2026-07-15

Versions v0.1.1 through v0.1.6 shipped without a changelog entry each — not reconstructed here. This entry covers everything since v0.1.6.

### Added

- **Compliance/audit trail subsystem**: an append-only, admin-only audit log (`GET/POST /api/v1/audit`) covering CLI, dash, and Ship as well as Observe's own admin actions. Every mutating admin API call is recorded automatically via middleware (actor, action, target, result, source IP/UA — denied 401/403 attempts included), not just login. Each record carries a keyed HMAC hash chain (`prev_hash`/`hash`) so tampering (modification, deletion, insertion) is detectable via `GET /api/v1/audit/verify`; the signing key lives outside the database. A compliance control-status view (`GET /api/v1/compliance`) reports which controls Observe can verify (audit logging, tamper-evidence, auth, RBAC, write protection). New admin Audit UI view.
- **Signed self-downloading upgrade**: `observe upgrade` fetches, SHA256-verifies, and Ed25519-signature-verifies a release before a health-gated swap; refuses downgrades and rolls back on a failed post-upgrade health check. Systemd-owned lifecycle where installed; Homebrew/container-managed binaries point at the right channel instead of attempting an in-place upgrade. **Load-bearing: this release must be the one downloaded by any instance still on ≤ v0.1.6, since only this and later releases carry the `checksums.txt.sig` asset the new verifier requires.**
- **MinIO accessory** as a self-hosted backup + restore-test target — no external S3 dependency required.
- `/api/v1/logs/batch` — batched log ingest (mirrors the existing `/events/batch` shape, capped at 200 entries, per-entry failure isolation) for real structured-logging clients that flush in batches rather than one request per line.
- Exact trace↔error correlation via `trace_id`/`span_id` (previously a timestamp-window heuristic that could cross-contaminate overlapping traces). Go SDK gains `WithSpan()`; browser and Python SDKs gain passthrough fields.
- Site-scoped error full-text search (each error indexed with a `site_id` facet, search scoped via Nucleus's faceted FTS) so a busy site's results no longer crowd out other sites' search hits.
- `getSessionId()` on the browser SDK, so a separately-loaded script (e.g. the replay tracker) can correlate its recording with the analytics session instead of defaulting to an orphaned empty session ID.
- **Source maps are now retained per release instead of forever.** Every upload
  was stored with no expiry and no delete path anywhere in the service — one
  entry per site x release x file, up to 10 MB each. A production instance
  accumulated 4.8 GB of them, which was enough to push its database past its
  memory limit and make it reject writes for 32 hours. Observe now keeps the
  10 most recently uploaded releases per site (`OBSERVE_SOURCEMAP_KEEP_RELEASES`),
  ordered by last upload so a release stays current while it is still being
  published to. Existing installations reclaim their space on the next upload:
  releases predating the age index sort oldest and prune first. Not implemented
  as a TTL on purpose — Nucleus keeps entries carrying an expiry resident in
  memory, so a TTL would have pinned every source map in RAM until it expired.
- Sourcemap upload now also accepts the site-scoped ingest API key (not just an editor JWT), so CI can upload build-time sourcemaps without a stored interactive-login credential.

### Fixed

- **Browser SDK events were silently dropped entirely**: Go 1.22's stricter method routing rejected the CORS preflight `OPTIONS` request before the CORS middleware ever ran, so every browser `fetch()` with an API key 405'd. Explicit `OPTIONS` handler added ahead of the routing change.
- **Session replay could never actually send data on any site with an API key configured** (the normal state past initial setup) — `sendBeacon` can't carry custom headers and the XHR fallback never set one either, so every replay batch and rage-click report 401'd silently. Now uses `fetch(..., {keepalive:true})` with the key attached when one is configured.
- **OTLP ingest rejected real exporters.** Tracing and metrics ingest didn't decompress gzip bodies (`@vercel/otel`, `OTEL_EXPORTER_OTLP_COMPRESSION=gzip` both 400'd) and didn't accept bare-JSON-number `intValue` attributes (only quoted-string, per a stricter spec reading than what `@vercel/otel`/Next.js actually emit) — real-world exporters couldn't land a single span or metric. Both fixed with size-bounded gzip decompression and a lenient int type.
- **Several JSONB ingest paths silently dropped rows.** Nucleus discards an `INSERT` outright when a JSONB column receives an empty string rather than `null` or a real value — the request reported success (and rollups still wrote) but the underlying row never persisted. Fixed across event properties, errors/llm/logs/replays/surveys ingest, and span attributes/resource/events; audited and fixed at every other JSONB write site in the codebase (view/dashboard config, flags, surveys, SSO, log pipelines) so a lenient-era `''` value can no longer reach the database again. A companion backup-restore fix lands lenient-era `''` values already in old archives as `NULL` on restore against current Nucleus, which rejects them outright.
- `events`/`events_recent` tables dropped inserts from new connections after their post-creation `ALTER TABLE ADD COLUMN` migrations, due to a Nucleus MergeTree engine bug — recreated as plain OLTP tables (data loss accepted; the rows were never actually persisting).
- Timestamp range filters (`WHERE timestamp >= $n`) across stats/goals/funnel/retention/correlation/journeys always returned zero rows — a Go string timestamp was encoding as a quoted text literal that Nucleus can't implicitly cast to `BIGINT`. Now passed as raw `int64`.
- Performance-issue detection counts no longer collapse to 1 on every write — persistence now accumulates via an atomic KV counter instead of relying on read-time dedup of a `replacing_mergetree`, which was overwriting the running count on every detection.
- Cron monitor creation via the HTTP API never set the monitor's `slug` (the input struct was missing the field), so no heartbeat could ever match a monitor created that way — likely never exercised end-to-end before now.

### Security

- `/api/v1/llm/ingest` had no auth middleware at all despite a comment claiming otherwise — anyone could POST arbitrary usage/cost data into any site. The already-existing, correctly-authenticated handler was dead code, never wired to a route; it's wired in now.
- A `teploy.deploy-test.yml` with real secrets inline (session salt, JWT secret, admin password) was sitting untracked in this publicly-mirrored repo. Removed, and `teploy.*.yml` (except the base file) is now gitignored.

### Docs

- `teploy.yml` now documents the persistent-secret pattern (`teploy secret set`) for deploy env instead of the shell-export pattern, which silently ran with empty JWT secret / session salt / admin password whenever nobody remembered to re-export the vars.

## v0.1.0-rc1 — 2026-05-10

First public release candidate.

### Product surface

- **Analytics** — pageviews, sessions, visitors, bounce, duration, top
  pages/referrers/UTM, channel classification, browser/OS/device/country
  breakdowns, custom events with property drill-down, funnels, retention
  cohorts, user journeys, goals, real-time active visitors. Cookie-free.
- **Error tracking** — automatic grouping (MD5 of type + in-app frames),
  stack viewer + source maps, BM25 full-text search, status workflow
  (open / resolved / ignored), release health, breadcrumbs,
  error-to-session correlation.
- **APM / distributed tracing** — OTLP HTTP/JSON ingest, service list +
  RED metrics, waterfall + flame graphs, dependency map, p50/p95/p99
  latency, performance-issue detectors (N+1, slow DB, consecutive DB,
  slow HTTP).
- **Logs** — OTLP HTTP ingest, structured search, level/service/host
  filters, log → trace correlation.
- **Session replay** — rrweb capture, privacy masking, replay viewer
  with network/console/breadcrumb tracks.
- **Heatmaps** — click + scroll + dead-click tracking with overlay UI.
- **Monitoring** — uptime checks (HTTP/TCP), alert rules
  (event count, error rate, p95 latency, custom SQL), Slack/email/webhook
  routing, incident markers overlaid on every time-series chart.
- **Feature flags + experiments** — boolean / multivariate, sticky
  bucketing, multi-touch attribution (first / last / linear).
- **Surveys + LLM tracing + custom dashboards + insights builder.**
- **Persons + cohorts** — aggregate events by `distinct_id`, build
  rule-based cohorts, filter analytics by cohort.
- **Multi-site / multi-tenant** — site switcher with per-site rate
  limits, RBAC, and `session_salt` HMAC for distinct-id privacy.

### Differentiators (no competitor ships these together)

- **AI query assistant** on the SQL explorer. English in, SQL out (your
  LLM key, your cost). Every call logged back to the LLM-tracing table.
- **Incident-mode markers** overlay translucent vertical bands on every
  time-series chart for the alert window.
- **Scheduled SQL exports** to any S3-compatible bucket (S3, R2, MinIO).

### Hardening (Phase 1)

- Disk-backed ingest WAL (`internal/ingest/queue.go`) — events survive
  `SIGKILL` and replay on restart.
- Per-site rate limiting with per-site caps (`sites.ratelimit_per_second`).
- Role-based access control: JWT carries a `role` claim; writes require
  `admin` or `editor`.  Viewer is reads-only.
- Tokenising lexer replaces the read-only-guard regex on the SQL
  explorer; comment and stacked-statement bypasses are rejected.
- `?token=` query-string auth accepted only on `GET` and only on the
  streaming / download route allowlist.
- Ingest batch writes use parameterized multi-row `INSERT` via Nucleus'
  SimpleProtocol; `escapeSQL` and the string-concatenated path removed.

### SDKs (MIT, separately versioned)

- `sdk/go`, `sdk/browser` (npm), `sdk/sentry-shim` (npm, drop-in
  `@sentry/node` replacement), `sdk/python` (PyPI). Counter / Gauge /
  Histogram + OTLP traces + slog handler in the Go SDK.

### Distribution

- Homebrew tap (`useteploy/tap/observe`) and Scoop bucket
  (`useteploy/scoop-bucket`) built by goreleaser on every `v*` tag.
- One-line installer at `scripts/install.sh` (POSIX shell — Alpine/
  Debian/macOS).
- Container image at `ghcr.io/useteploy/teploy-observe`.

### Known limitations

- Cross-connection `UPDATE` visibility lag of ~1s due to Nucleus's
  eventual-consistency model (Nucleus #2).
- `CAST(<aggregate> AS TEXT)` and `GROUP BY ... HAVING COUNT(*) >= N`
  have Observe-side workarounds pending Nucleus #24 / #28 fixes.
- Public demo instance not yet hosted; self-host via Docker compose
  or `scripts/install.sh`.
