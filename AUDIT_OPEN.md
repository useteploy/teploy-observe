# Open audit items

Unresolved findings for this repository from the ChatGPT-led audit series.
Register: teploy-observe audit 2026-09-17 (51 findings, pinned at
`6d49fcc380781e64e85b30b2d227ee45cd343f0c`; report lives outside the repo).
Round 2: audit 2026-09-17 (56 findings AUD-001..AUD-056, pinned at
`bbd2fe9038863db0447ac1335554451feb89735a`; report lives outside the repo)
— remediation record below. Round 3: audit 2026-09-18 (54 findings
TO-001..TO-054, pinned at `fd7acf68803abd4e43f23f8438802b3b65f5ba23`;
report lives outside the repo) — remediation record below. Round 4: audit
2026-09-19 (45 findings R01..R45, pinned at
`5e2108db4d7b36ac7af1b1309e9064de484bcd58`; report lives outside the repo)
— remediation record below. Earlier sweeps (2026-09-09 through 2026-09-11,
passes 1-5) are closed history; their one surviving item is folded into F16
below.

## 2026-12-17 - Fixed: perfbudget flush spiral; OPEN (upstream): Nucleus COMMIT cost grows with table size

The weekly perf budget never passed (2026-05-29 onward). Its "~836 req/s"
counted acknowledged requests only. 60-80% of requests were refused, and
almost nothing was written. In the 2026-12-13 run, after the first ~4k
events every flush timed out ("batch transaction ... context deadline
exceeded" / "conn closed"), and the requeued backlog grew to ~435k events
that never reached Nucleus.

Root cause, measured against the pinned engine (Neutron submodule,
Nucleus v1.0.2; see the upstream entry below):

1. ENGINE: COMMIT of an explicit transaction rebuilds the derived state of
   every table the transaction wrote (`executor/txn.rs` commit_transaction
   -> `rebuild_table_derived_state` for `derived_dirty_tables`, plus GIN
   when JSONB was written). A commit therefore costs O(rows already in the
   table), however few rows it wrote. Auto-committed statements are
   maintained incrementally and stay O(rows written). Probe numbers on a
   5-column table with JSONB (local, release build, 4 GB budget) are below.
   The same curve appears without the JSONB column (~0.5 us/row) and does
   not change with `NUCLEUS_MAX_MEMORY_MB` (512 vs 4096 measured).

   | rows in table | auto-commit INSERT 50 | COMMIT, 1 row | COMMIT, 500 rows |
   | ---: | ---: | ---: | ---: |
   | 1,601 | 6 ms | 9 ms | 12 ms |
   | 20,803 | 5 ms | 28 ms | 22 ms |
   | 81,005 | 7 ms | 66 ms | 73 ms |

   Observe wrote events + events_recent in one transaction per 50 rows.
   Per-flush committed counts in the CI log fit rate x table-size ~=
   constant (4,950 rows/10 s at 9k rows; 550 rows/10 s at 64k).
2. OBSERVE: Flush detached the WHOLE buffer under one 10 s deadline, and
   in-flight events did not count against `OBSERVE_BUFFER_SIZE`. A stalled
   flush let admission refill the buffer behind it, the requeue stacked the
   two, and the backlog grew by a full buffer per failed attempt until only
   the 256 MiB byte budget stopped it. The cost was retried every interval
   with no backoff.
3. OBSERVE: the flush-time event-id lookup (F12) ran once per 50-row chunk
   and is a full scan: `events` has no index, so it costs O(table) as well.
   A lookup that hit the deadline left the transaction's connection closed
   by pgx's cancel, which is the "conn closed" in the logs. pgx discards a
   cancelled connection and the pool does not reuse it, so there was no
   stale-connection bug. The next statement on the same transaction simply
   failed.
4. HARNESS: the bench closed response bodies unread, so every request
   opened a new connection and long runs hit ephemeral-port exhaustion.
   Those transport errors counted as server failures. The pre-auth
   known-key bucket (a quarter of `OBSERVE_INGEST_GLOBAL_RATE_LIMIT`, 1,250
   req/s by default) also capped a single-key bench.

Fix (`fix/flush-overload`):

- `insertBatch` writes auto-committed 100-row INSERTs. events and
  events_recent converge instead of committing atomically: events goes
  first, and any event not known to be new is reconciled against BOTH
  tables, so a retry or WAL replay completes whichever table is missing it
  (`TestFlushReconcilesEventsRecentAfterPartialWrite`).
- Ids minted by this process and never offered to the store skip the
  lookup. Producer ids, requeues and WAL replays still take it, 500 ids per
  query.
- Each flush writes at most `batch_limit` (5,000) events. The limit halves
  after a failure and grows back 25% per full success. Failed attempts back
  off exponentially (flush interval x 2^n, max 30 s). Partial drains
  checkpoint the WAL only at frame boundaries they fully cover.
- In-flight events count against the queue cap, so overload is shed with
  429 (`refused_full`) instead of being queued without bound.
- `/healthz` `events` reports `committed`, `pending`, `in_flight`,
  `refused_full`, `flush_failing`, `consecutive_failures`,
  `flush_failures`, `last_flush_error` and `batch_limit`. Readiness reports
  `flush-failing` (503) while flushes fail.
- Spiral regression test: `TestBuffer_OverloadDegradesInsteadOfSpiralling`
  uses a fake store that only finishes ~200 rows per deadline. On the old
  write path it stored 0 of 38,500 accepted events (the queue grew past its
  2,000 cap). Now everything accepted is stored exactly once, the queue
  peaks at the cap, and the excess gets 429.
- Harness: bodies drained, status counts, open-loop `-rate`, SDK-style
  `-event-ids`. perfbudget.sh fails unless the backlog drains after the
  run. The workflow sets `NUCLEUS_MAX_MEMORY_MB` and raises the pre-auth
  ceiling.

GitHub runner, 10 min, closed loop, 256 workers, same harness (before = this
harness on unchanged main ingest):

| | before | after |
| --- | ---: | ---: |
| acknowledged req/s | 850 | 1,768 |
| refused (429) | 80% | 59% (offered 4.3k/s, above write capacity) |
| events committed | 84,153 of 509,971 accepted | 1,060,833 of 1,060,833 |
| failed flushes | 67 | 0 |
| backlog after run | 425,818, never drained | drained in 12 s |

OPEN:
- UPSTREAM (Nucleus, release held): explicit-transaction COMMIT is O(table
  size). It is logged in the private upstream log with this repro. Other
  Observe writers that use explicit transactions on large tables (the
  retention chunks, rollups, erasure) pay the same cost per commit. They
  were not changed here.
- SDK-shaped traffic (producer event ids) still pays the O(table) event-id
  lookup (one scan per 500 ids): 538 acknowledged req/s on the same
  runner, with the committed rate falling as the table grows (253k of 323k
  accepted committed at run end). It degrades gracefully (bounded queue,
  429), but it is the real-traffic ceiling. Candidate: a secondary index on
  `events(event_id)` / `events_recent(event_id)`. On the pinned engine it
  cut a 500-id lookup from 499 ms to 20 ms at 80k rows, but it needs owner
  sign-off and validation on the production engine build before a
  migration ships.
## 2026-12-17 - Fixed: retention stalled on replacing_mergetree versions

Production logged `retention: service_stats DELETE exposed 25 physical rows
beyond the N selected identities` at startup. The identity scan sees one row
per identity; the DELETE removes every physical version, including
superseded ones a merge has not collapsed yet. The guard compared the two,
refused and rolled back, and every later run selected the same chunk, so
service_stats retention never ran again. Not an engine defect: a DELETE
reporting the physical rows it removed is correct. Fix
(`internal/jobs/retention_bounded.go`): the guard enforces the physical
per-statement budget (`retentionChunkSize`), over-budget chunks retry with
half the identities, and the DELETE repeats the policy predicate. Test:
`TestRetentionDeletesSupersededVersionsOfExpiredRows` (Nucleus-gated;
fails on the old code with the production message). Residual: a single
identity with more than 5,000 unmerged versions is still refused
(`TestRetentionReplacingCopiesNeverCommitOversizedDelete`), which would need
a merge before retention can take it.

## Security audit 2026-12 (Observe findings; report lives outside the repo)

Fixed in source on `fix/security-audit-2026-12` (one commit each, titles in
parentheses), with regression tests:

- O-2 (`fix(ingest): rate-limit keyed ingest before the API-key lookup`):
  per-IP and instance-wide pre-auth limiter, authguard negative cache and
  failed-lookup budget on HTTP ingest. Every valid request still
  re-validates against the store, so revocation stays immediate.
- O-3 (`fix(links): budget the public pixel and redirect, cap stored
  headers`): per-IP and global budgets, Referer 2 KiB / UA 512 B caps, 64-bit
  slugs for new links. Existing 32-bit slugs keep working and stay
  enumerable until those links are re-created.
- O-5 (`fix(health): public /healthz answers only ok/fail`).
- O-7 (`fix(auth): per-listener trusted proxies and a per-account login
  budget`). The code half; narrowing the live proxy lists is deploy config.
- O-6 (`fix(auth): scope page-embedded keys to browser ingest`, dashboard
  side in `feat(ui): mint browser and server keys apart; confirm a moved AI
  endpoint`). Existing keys are server keys: pages keep working, but a key
  already embedded in a page keeps its server reach until it is replaced by
  a browser key and rotated.
- O-4 (`fix(ai,jobs): guard AI-query and export clients against SSRF`, plus
  the UI change above): netsafe on both clients, the stored LLM key bound to
  its origin. Private AI/export endpoints now need
  `OBSERVE_AI_ENDPOINT_ALLOW_CIDRS` / `OBSERVE_EXPORT_ALLOW_CIDRS`.
- B-1 (`build(docker): pin base images by digest on supported Alpine 3.25`).
- O-1 (`fix(health): report the running commit on from-source builds`,
  `chore(deps): build the Go SDK on the pinned go1.26.12 toolchain`): the
  main module already met the dependency floor; govulncheck is clean for it
  and for `sdk/go`. The finding itself is that live ran an older release, so
  it closes only when a release from this branch is deployed.
- D-4, Observe half (`fix(ui): enforce a Content-Security-Policy on the
  dashboard`): enforced `script-src 'self'` plus the inline theme script's
  hash; `OBSERVE_CSP_REPORT_ONLY` is the escape hatch. Browser coverage in
  `e2e/tests/csp.spec.ts` (CI e2e-smoke).

Review of those fixes (before merge), fixed on the same branch with
regression tests: a stale key repeated from a shared address no longer
blocks that address's valid keys (item 1); the unrevoked key hashes are
held in memory, so junk keys never reach the store and valid keys are never
shed by the failure budget (2); keys in that index skip the pre-auth per-IP
bucket (5); rate-limit buckets are per IPv6 /64 and the least recently used
is evicted instead of refusing new addresses (3); known tracked links always
redirect from an in-memory slug index, only recording is budgeted, and the
pixel has its own larger budget (4); the public /healthz keeps the release
version so `observe upgrade` works on a tailnet bind (6); a proxied loopback
request is not a local health caller (7); sign-in uses a progressive delay
and a store outage is not a failed login (8); the runtime is pinned to the
Alpine 3.25.1 point release (10). The guarded AI/export transports ignore
HTTPS_PROXY (CHANGELOG). Not changed: tracked links created on another
instance resolve within the lookup budget until the next one-minute index
refresh, and api_keys rewritten by a backup restore join the key index at
the next 30-second refresh.

Follow-up on `fix/auth-grace-after-bootstrap`, with regression tests in
internal/auth, cmd/observe and internal/platform: the first-run grace period
was decided by counting local accounts, so an install that HAD been set up
but whose account rows were gone (a manual delete, a restore) read as a
fresh one — the dashboard reopened unauthenticated and `/setup` could be
re-run to take it over. The gates now also require that the setup claim
(`auth:bootstrap_admin_claimed`) was never taken; a store that cannot answer
either read fails closed. A set-up install with no account is locked: 503
naming the recovery, wizard closed, an Error at startup and once per process
from the gates. Recovery is a restart with `OBSERVE_ADMIN_PASSWORD`, which
recreates the admin. Startup marks installs whose accounts predate the claim,
and restores (archives carry the tables, not the key); `POST
/api/v1/platform/users` marks the install too, having been the one path that
created a first account without the claim. Demoting the last administrator
answers 409 instead of a generic 500 (R08; the refusal itself is unchanged).
Not changed: F02 stays open for an install that was never set up; there is
still no API to delete an account, and a tripwire in the service-token route
sweep fails if one is added without the last-administrator guard; on a locked
install the login page itself still says "invalid credentials" — the recovery
is in the 503 body and the log. Verification: the engine-free tests run in a
plain `go test ./...`; the store-backed ones, and the full serial suite, were
then run against a live engine (`ghcr.io/neutron-build/nucleus:v1.3.0`,
digest 089bf23d, binary banner v1.2.2;
`OBSERVE_REQUIRE_NUCLEUS=1 go test -p 1 ./...`). All of it passed except one
test unrelated to this change, `TestR5NativeMergeBelowAtAboveOldBoundAndUnmerge`
in internal/errors, which overran its five-minute budget on a host saturated
by other work and passed standalone on the same commit (277 s) and on the
base commit (271 s). Each refusal here was checked against a mutant that
reinstates the old behaviour, on the real store where one is involved: the
gate ignoring the claim, the wizard's write path ignoring it, the recovery
inverted, the startup backfill removed, and the last-administrator count run
without the store mutex (both demotions then pass, 10 runs out of 10).

Second review round, same branch, each with a regression test: known keys
get their own pre-auth bucket per (key, /64) sized to the largest site cap
and clamped to a quarter of the global bucket, so a known key cannot drain
the instance-wide budget for everyone else (1); a sign-in attempt is checked
and charged in one critical section before bcrypt, and refunded when the
store is unavailable (2); a signed device cookie (HttpOnly, SameSite=Strict,
Secure over HTTPS) exempts the account owner's browser from the per-account
delay (3) - each cookie has a random device id whose wrong passwords are
counted (five, then it loses the exemption; a success clears the count),
and it is bound to the account's credential stamp, so a password change,
reset or session revocation invalidates it; at most 20 devices are tracked
per account (oldest evicted), so one account cannot fill the shared map; the key-guard failure budget is counted per IPv6 /64 (4); a store
error during a slug lookup answers 503 with Retry-After, only a real miss
404s (5); the link index is replaced on reload, so a restore removes links,
and the restore guide says to restart the server (6). Documented, not
changed: a header-less same-host TCP relay counts as a local /healthz caller
(7). The known-key bucket size was read from the site caps at boot, so a
cap changed at runtime reached it only after a restart; closed on
`fix/known-key-bucket-live`, with regression tests in internal/ingest and
cmd/observe: the bucket now follows the post-auth limiter, as the per-site
buckets do. A cap change that moves the largest one retunes it in place
before the request returns - up or down, still at most a quarter of the
global rate - and every client keeps what it has spent (tokens above a
lowered burst are dropped; a raise refills nothing). It cannot move on a
change the store refused: it reads the same in-memory caps as the per-site
buckets, which are written only after the store accepts.

Open, outside this repository's code: O-8 (Nucleus on a shared network with
the insecure-mode flags set: deploy config), D-3 (bootstrap credentials in
deploy files and container env), X-2 (dashboard sharing a host with other
apps), I-4 (HSTS at the edge). The Google Fonts import in
`ui/src/styles/dashboard.css` is the one third-party origin the dashboard
policy admits; self-hosting the font would remove it.

## Staging ML-DSA pilot review of `8df6d73d`

The staging branch addresses the eight findings with per-archive updater
gate receipts checked by the offline co-signer, an installer guard based on
the provisioning directory, journal-bound service recovery, durable backup
pruning, and signed archive target validation. Regression coverage exercises
corrupt and unsafe floors separately, tests archive expansion through
release preparation, and verifies the default installer guard on macOS.
The upgrade runbook documents manual verification of legacy checksums.

The Docker acceptance run remains pending. Colima returned a containerd
metadata database I/O error before starting the gate container, and the
gate emitted no receipt. The host Go suite and native prepared-candidate
integration passed.

## S1 (2026-10-03/04) - Competitive-gap and hardening sweep: verified live 2026-10-04

Scope: the full list is in CHANGELOG `[Unreleased]`. The sweep itself was
built without Nucleus (the sandbox's network policy blocked the image),
so 214 integration tests were skipped at commit time. The live
verification ran 2026-10-04 against ghcr.io/neutron-build/nucleus:v1.1.1
(docker, the CI shape; image digest f8d4362c, binary banner v1.0.2 - the
known upstream tag/version mismatch), and was RE-RUN after the v1.2.1 pin
merge against ghcr.io/neutron-build/nucleus:v1.2.1: fresh ladder boot plus
the full serial suite, 53/53 packages green on both engines.

**Live verification (2026-10-04, green):**
- Migration ladder applies fresh (001-063) AND on a populated store
  upgraded from 047 (`TestMigrationsUpgradePopulatedStore`, added this
  session: the six ALTER-ADD tables rebuilt in their pre-048 shape,
  populated, then upgraded; columns, backfills, row survival and the
  write-shaped probe all checked).
- Full serial suite green against live v1.1.1 (`OBSERVE_NUCLEUS_URL`,
  `OBSERVE_REQUIRE_NUCLEUS=1`, `-p 1`), including the previously-skipped
  integration coverage: span links, issue merge/assign/unmerge, static
  cohorts + cohort_id on funnels/retention, persons
  properties/alias/erase, experiment metrics, replay list filters, log
  `lq` (keyset paging + attribute terms), trace attribute filters +
  orphan traces, the new alert metrics, retention incl. the
  `metric_points` nanosecond cutoff, and backup/restore round-trips.
- `scripts/audit.sh` 121/121 against a seeded live server.
- UI rebuilt from the pinned submodule revision (pnpm 9.15.4, the `.ci`
  pin) and committed; the delta-recorder bundle rebuilt with
  console/network capture. The four node CI legs green (ui unit, tracker
  contracts, replay-delta sanitizer fixtures, tracker tests - the last
  confirmed wired into ci.yml).
- govulncheck clean after the dep bumps; staticcheck clean after its
  first full triage; `go vet` clean; `helm lint` + full `helm template`
  green on their first-ever run (the chart's own secrets guard refuses
  an unconfigured render - by design).

**Defects the live run surfaced (fixed in this session):**
- surveys `ValidateAnswers` rejected Go-native `int` values (only
  `float64`, the JSON-wire type); the sweep's own Nucleus-gated tests
  were the first to exercise the path and failed.
- The legacy-results golden is architecture-sensitive: gc fuses
  multiply-add on arm64 but not amd64, so p-values differ by 1 ULP and
  the byte-exact pin failed - including on the arm64 CI job. Compared
  with 1e-12 relative tolerance on float leaves now.
- The committed delta-recorder bundle was stale relative to its
  sources.
- `audit.sh` was a pre-reorg artifact (absolute paths into the old
  checkout, a pre-policy credential, expectations for retired
  behaviors); modernized and green.
- Dependency advisories were symbol-reachable: grpc GO-2026-6443 and
  GO-2026-6348 (otlpgrpc.Serve), pgx GO-2026-5004 (explorer queries);
  bumped to grpc v1.83.2 / pgx v5.9.2, vendor regenerated from the pin.

**Closed this session (was open in the sweep's close-out):** the UI
build and `ui-freshness` expectations; the restore gap (`observe
migrate` applies the ladder without seeding - isolated-restore runbook
is migrate -> restore -> start, verified against a fresh database); a
global security-header middleware (nosniff, referrer-policy,
X-Frame-Options SAMEORIGIN, conditional HSTS when the public URL is
https; set-if-absent so handler policies win); `OBSERVE_SMTP_PRIVATE_HOSTS`
for internal email relays (resolve-once dial-IP retained); the Sentry
wire `timestamp` honored (client time stored; more than 24h of future
skew refused at admission with a 400).

**Open items (owner decisions, upstream, or documented posture):**
- L9 RESOLVED 2026-09-27 - see the L9 entry: the live `llm_traces`
  store was repaired (rename-aside + recreate) and production moved to a
  fixed engine. Applied migrations stay checksum-frozen, so 048-056/010
  are not converted in place.
- Surveys unique index on (site_id, survey_id, client_id): UPSTREAM-
  BLOCKED - Nucleus v1.1.1 parses `CREATE UNIQUE INDEX` but does not
  enforce it (duplicate keys accepted; logged in the umbrella
  `_internal/UPSTREAM_BUGS.md`, 2026-10-04). Single-process dedupe
  stays via the submit lock; `once` stays client-side; authoring UI has
  no targeting editor.
- Integrations: the OUTBOX half closed by EV1 (066) - issue_new /
  issue_regression / issue_spike now ride the durable signed outbox,
  opt-in per webhook via `kinds`; the Jira/Slack-style integrations
  path still rides the in-memory queue (its senders are create-only);
  alert recovery cannot resolve PagerDuty/Jira/GitHub tickets; the
  issue_url in payloads points at the /errors page (a per-issue UI
  route still does not exist). Review round 2 (2026-10-17) closed:
  Slack issue text now runs the shared escape-and-cap (integrations.
  SlackEscape), `kinds` governs the cron/incident paths too, the
  spike detector evicts idle entries (healthz issue_spike_detector),
  ignored issues never spike, and the stack summary renders lazily.
  Operator follow-ups live in the PR body: rotate webhook secrets
  after deploy (the pre-fix List JSON leaked them) and drop
  webhooks_pre066 after verifying the 066 copy.
- Notification buckets, spike windows, persons-properties limiter and
  survey limiters stay per-process (reset on restart, per replica) -
  the standing single-process posture (AUD-018).
- `NUCLEUS_ALLOW_NO_AUTH=1` posture unchanged (network isolation is the
  control; engine auth is an upstream question).
- Persons residuals unchanged: erase writes a tombstone but event rows
  are not deleted (no verified per-key DELETE), ingest does not check
  tombstones, browser `identify()` is not wired to the properties
  endpoint, no un-merge endpoint, and the properties route's 404-vs-200
  reveals whether a guessed id has events.
- Replay: per-session capture caps are enforced client-side only.
- Trace/log attribute filters still verify in Go over a bounded
  candidate window (the engine has no JSONB extraction on TEXT and no
  bind parameters in JSON operands - upstream notes).
- Experiments: fixed-horizon only; auto-exposure from /flags/evaluate
  not wired; secondary metrics not multiplicity corrected;
  `RecordMetricKeyed` dedupe is check-then-insert. Flags: `/flags/config`
  exposes full targeting rules to any telemetry key (product decision);
  modulo bias documented; per-flag fail-open override deferred.
- Sentry endpoint: `timestamp` now honored; no OPTIONS route (SDKs send
  simple requests).
- Alerts: no per-service filter and no `metric_value` metric (need an
  `alert_rules` schema change); `uptime_failures` is a window count, not
  consecutive failures; query slots (global 8 / site 4) are shared by
  stats, logs, metrics, traces and cohorts, so a dashboard firing many
  heavy panels at once can see 429s - tune
  `OBSERVE_QUERY_SITE_CONCURRENCY`.
- `experiment_settings` and `cohort_members` are deliberately excluded
  from backup version-collapsing (tie semantics).
- Multi-tenancy/orgs/SCIM, per-site RBAC, SAML, HA/clustering, PromQL:
  design notes only (docs/design/); owner decisions.
- Helm chart 0.2.3 (`packaging/helm/observe`) was rehearsed live in CI on a
  disposable `kind` cluster (`0.2.2 → 0.2.3` with Nucleus held at `v1.3.0`,
  populated PVCs preserved, admin token and telemetry key continuity verified,
  2026-12-02). Nucleus `UID/GID 10001` and `--host 0.0.0.0` bind were verified
  against `ghcr.io/neutron-build/nucleus:v1.3.0`; CSI-enforced `fsGroup`
  behavior (kind uses hostPath) and an in-place `v1.1.1 → v1.3.0` engine
  upgrade remain unverified.
- Watch item: legacy ORDER BY on an aliased text cast in `logs.go`
  legacySearchQuery and `tracing/query.go` - if a live run shows a
  textual sort, log the Nucleus conformance bug upstream.
- Flaky once under load: `internal/ingest`
  TestDiskQueue_AppendAfterCheckpointIsStillFlushed (125 ms sleep vs
  25 ms fsync loop) - passed 20/20 alone.

## L10 (2026-09-27) — Fixed in source: LLM traces omitted from retention

LLM traces, including prompt/completion payloads, were never expired by the
scheduled cleanup. Added a validated OBSERVE_LLM_RETENTION_DAYS setting (30-day
default) and included the table in the existing bounded cleanup path. Historical
model-price catalog entries remain independent of trace retention. Regression
coverage checks expiry and preservation against a real Nucleus fixture.
This fixes unbounded logical trace retention; it does not claim SQL DELETE
shrinks files or establish this table as the cause of a past host incident.
Deployment and sustained storage measurements remain separate acceptance gates.

## L9 (2026-09-24) - P1 - Resolved 2026-09-27: live llm_traces unreadable after migration 054; ALTER-ADD migrations

Found deploying `d4bcbe6` (the zombie-reaping image fix) to infra-home, the
first deploy of migrations 045-056 onto a populated store. Migration 054's
`ALTER TABLE llm_traces ADD COLUMN` pair failed twice with `corrupt tuple:
page 6 slot 0 does not decode against the column types of 'llm_traces'`,
then a third boot recorded 054 as applied. Live now: `token_source` exists,
`cost_source` does not, and every row read of `llm_traces` (12,080 rows)
fails, so the LLM views return errors on that install. Engine side is
upstream and logged in the umbrella `_internal/UPSTREAM_BUGS.md` (2026-09-24
entry; does not reproduce on fresh data, v1.1.1 disk or memory).

Observe side: 048, 049, 051, 052, 054 and 056 all use `ALTER TABLE ... ADD
COLUMN IF NOT EXISTS` on existing tables, against this repo's own convention
(rename-aside + create + copy, see CLAUDE.md and 027/028). The suite cannot
catch it: on a fresh database these tables are empty when the ALTER runs.
Open decisions: (a) repair the live table (rename-aside + recreate; loses
regenerable LLM traces - owner call), (b) whether new ALTER-ADD migrations
should be refused by a test, and (c) a migration test against a populated,
upgraded store rather than a fresh one.

**Update 2026-10-04 (close-out session):** (b) and (c) are DONE - the guard
test refuses ALTER-ADD from 057 on, and
`TestMigrationsUpgradePopulatedStore` replays the populated upgrade path.
The "convert 048/049/051/052/054/056 and 010 in place" plan is additionally
REFUSED BY THE RUNNER: every applied script is checksum-verified at each
Migrate (`migration %d has been modified since it was applied ... restore
the applied script or write a new migration`), pinned executably by
`TestAppliedMigrationsAreChecksumFrozen`. Rewriting those files would break
the boot of every store that already applied them (infra-home included).

Upstream resolution (2026-10-04): the engine defect is fixed in Nucleus
v1.2.1 (atomic ALTER rewrites; half-applied ALTERs no longer recorded as
applied; a new engine-side refusal rejects ALTERs that follow writes to the
same table in one transaction). This repo pins v1.2.1 in teploy.yml, CI
(NUCLEUS_VERSION) and docker-compose; observe's full suite plus a fresh
migration boot verified against that image. Re-scoped: (b) is no longer
needed for correctness on v1.2.1+ - the engine itself enforces the unsafe
ordering (the guard test stays as belt-and-braces and for older engines);
(c) is satisfied by `TestMigrationsUpgradePopulatedStore` on this branch;
(a) remains open as an owner op and now has an in-place path (the
`catalog.json` repair in Neutron's
`nucleus/docs/HANDOVER_TEPLOY_OBSERVE_ADD_COLUMN.md`) that preserves the
rows instead of losing regenerable traces - the rename-aside fallback that
loses the 12,080 traces stays documented above as the last resort.

**Resolved 2026-09-27 (register corrected 2026-11-14):** (a) was done
before the update above was written. The live store was recovered on
2026-09-27 by rename-aside + recreate (the regenerable LLM traces held at
the time were not carried over), and the owner's 2026-10-04 close-out
verified it: full-row reads of `llm_traces` green, both 054 columns
present, migration ledger complete. Production moved to Nucleus v1.2.2 in
that close-out; the repo now pins v1.3.0. Nothing on L9 is open. The
ALTER-ADD guard test and `TestMigrationsUpgradePopulatedStore` stay.

## Round-4 register (2026-09-19 audit, 45 findings R01..R45)

Audited revision `5e2108d`. Every finding was verified against local source
before disposition; none was a false positive. Fixed this round (commits in
the round-4 series):

- R02: setup decodes through a shared bounded reader (8 KiB, single JSON
  document, unknown fields rejected), checks setup-completeness BEFORE any
  parsing/hashing (the authoritative atomic check stays in EnsureAdmin), and
  enforces the shared credential length policy (username <=128, password
  <=72) at the boundary.
- R04: error ingestion requires the authenticated context site and applies
  the BoundSite invariant — a key for site A can no longer write errors
  under site B by naming it in the body. Missing authenticated context is
  refused outright (keyless ingest has been gone since AUD-002).
- R05: the legacy (site_id, slug) check-in routes are RETIRED (410 with a
  pointing message); the service layer additionally refuses slug check-ins
  for any monitor carrying a ping token. Token check-ins are the only
  public heartbeat path.
- R06: cron listings strip ping_token for anyone below editor; webhook
  listings reduce the URL to its host for viewers (a Slack incoming-webhook
  URL is a posting credential). Creation remains the editor-only one-time
  reveal; the HMAC secret was already excluded.
- R07: API key capabilities (migration 044, rename-aside + create + copy).
  Existing keys backfill to telemetry-ONLY — publish is never silently
  granted; operators mint a dedicated CI key via POST
  /api/v1/sites/{id}/keys {"scopes":["publish"]}. The sourcemap upload's
  key path requires the publish scope (editor JWT unchanged); the ingest
  middleware requires telemetry, so a publish-only key is not an ingest
  credential. docs/migrations/from-sentry.md updated.
- R08: SetRole refuses to demote the LAST local administrator inside the
  serialized principal mutation (count query failure fails closed). OIDC
  role refresh (UpsertOIDC) is deliberately unguarded — the IdP is
  authoritative; SSO-only installs document break-glass via
  OBSERVE_ADMIN_USER provisioning. Since the 2026-12 follow-up the refusal
  is the `principals.ErrLastLocalAdmin` sentinel and the API answers it
  with 409 rather than a generic 500.
- R09: stream tickets inherit the PARENT token's version, never the current
  one — a concurrent demotion/revocation can no longer be upgraded into a
  fresh-version ticket with stale role claims. Equality recheck preserved.
- R10: the logs SSE handler revalidates the principal's token_version on a
  30s ticker and closes the stream on revocation/role change/password reset
  (fails closed on a recheck error). The 2-minute ticket remains a
  connection-opening credential only.
- R11: ipRateLimitMW keys on the trusted-proxy-resolved context IP (RemoteAddr
  fallback) — clients behind a proxy no longer share one login bucket.
- R12: ErrAuthUnavailable distinguishes an auth-store outage (503 +
  Retry-After, both middleware paths) from an invalid key (401). Absence
  detection switched to a rows-empty check so not-found is not conflated
  with an error.
- R13: the error buffer bounds count AND retained bytes (64 MiB default,
  256 KiB per record) across queued plus in-flight; buffered records are
  frozen serialized snapshots (caller mutation after Push changes nothing);
  reservations retire only on final disposition; queued/bytes surfaced via
  /healthz.
- R14 (contained half): each flushed record gets its own bounded context —
  one slow storage call can no longer exhaust a shared deadline and take
  the whole batch tail with it. The durable idempotent-inbox half is
  LANDED 2026-09-22 (O01 slice 2, see the slice record below): stable
  producer event identity + payload digest + error_inbox ledger claimed
  inside the error_events apply transaction, durable WAL acks, PENDING
  retry instead of drop-on-flush-failure.
- R15: /healthz returns 503 with status "degraded" for flush-worker-failed,
  error-worker-failed, wal-degraded, and memory-only (WAL attach failure —
  never a deliberate mode in this app), plus the DB probe. The error
  worker's panic recovery latches a fatal workerErr and closes admission.
  Error-buffer backlog (queued count + bytes) is reported.
- R16: every SSE frame (logs stream AND live stats) is written under a
  renewed finite write deadline via http.NewResponseController — the 10s
  total WriteTimeout no longer kills 25s/15s keepalive streams. Wrappers in
  the neutron router implement Unwrap, so the controller reaches the real
  connection.
- R17: uptime probe and persistence contexts are separate — a target
  timeout records its down row under a detached bounded context; scheduler
  cancellation records nothing; recordResult returns its error.
- R18: RunChecks admits only the checks that can actually start (worker
  capacity, oldest-last-check first, id as tie-break); unadmitted monitors
  stay due for the next tick. lastCheck is no longer premarked for monitors
  that inherit an expired context in a queue.
- R19: replacement versions are strictly-monotonic for monitor/cron delete,
  dashboard delete, panel add/update/delete (read latest version, write
  max(now, prior+1)) — same-millisecond mutations and clock rollback can no
  longer collapse away a delete. The principal store already had this.
- R20: monitor creation validates interval (10..86400) and expected status
  (100..599) with defaults only for zero values; Enabled is tri-state in
  the DTOs (omitted = true, explicit false preserved). Cron creation
  validates name/slug/schedule bounds and grace (0..86400); an empty
  schedule stays legal (the documented grace-only mode). Handler maps
  validation to 400, backend errors stay 5xx.
- R21: feedback List caps limit at 200 (default 20); monitor ListResults
  caps at 500 (default 50); both with stable total-order tie-breaks.
- R22 (contained): webhook delivery runs on lifecycle-owned bounded
  workers (4) with a bounded queue (1000, overflow drops OLDEST loudly),
  ONE stable delivery id per firing reused across bounded in-process
  retries (3 attempts), and Shutdown drains. Durable across-restart
  delivery stays DEFERRED (outbox design, same class as R14/R26).
- R23: process diagnostics go to stderr — `observe backup` owns stdout
  exclusively (the unencrypted-backup warning used to prefix the tar
  stream). Per-table errors were already stderr-side.
- R27: v2 replay identity fields (producer_id, batch_id, replay_id) are
  validated against the canonical bounded alphabet [A-Za-z0-9_-]{8,64}
  AFTER the ledger check — committed retries still dedupe; only batches
  about to be written must be collision-free, making the pipe-delimiter
  child-id collision unconstructible for new writes (v2 child ids unchanged
  — retries of committed work keep their identity).
- R28: error events and replay sessions sanitize their captured URL through
  the SAME shared policy as analytics (ingest.CapturedURL: userinfo, query,
  fragment stripped; non-http(s)/garbage dropped), applied before
  grouphash/persistence and to click page attribution. Stack text, source
  map filenames, and free-form contexts remain under their documented
  policies.
- R29: the classic tracker sanitizes document.referrer at send, form
  actions at capture (relative resolves against the document; empty action
  falls back to the page URL), and sanitizeURL now takes a base so relative
  hrefs are no longer lost; non-http(s) schemes drop.
- R30: share pages carry Cache-Control private,no-store, Referrer-Policy
  no-referrer, X-Content-Type-Options nosniff.
- R31: the classic tracker's flush path is a single-flight self-draining
  transport: frozen immutable batches, count+byte budgets across
  queued+in-flight, UTF-8 byte-measured body cap, automatic tail drain
  after success, bounded backoff retry of the SAME frozen batch (stable
  batch/event ids — server admission dedupes), XHR branch got real
  onload/onerror handling, and the keyless sendBeacon path is gone
  (keyless ingest no longer exists; parity with TO-051).
- R32: events are serialized to immutable JSON at capture — caller
  mutation after track() cannot change what is sent, cyclic/BigInt values
  are a capture-time diagnostic rejection (droppedEvents() counter) instead
  of a flush-time throw that detached the batch; revenue() no longer writes
  into the caller's object.
- R33: campaignFields decodes each query pair under its own try/catch —
  one malformed percent escape can no longer abort the initial pageview and
  tracker initialization; valid allowlisted attribution still ships.
- R34: every raw-handler error response goes through encoding/json (shared
  writeJSONError) — Go %q escapes are not JSON and produced unparseable
  responses for control characters.
- R35: parseTimeRange rejects malformed explicit timestamps and
  empty/reversed ranges (400); omitted values keep the documented defaults.
  All 21 call sites updated.
- R36: one validatePanel gate for add AND update (empty/unknown panel or
  query type rejected — the invisible-tombstone create; query_config must
  be valid JSON; position/size fields integer + range-checked), and
  ExecutePanel reports a config parse error instead of ignoring it.
- R37: logs UI guards every state update with a request generation (stale
  requests can't overwrite newer results; unmount-safe), and a failed load
  renders an explicit error state with Retry instead of "No logs yet".
- R38: pagination resets on site/query/level/service change; live entries
  live in their own capped list that historical fetches cannot overwrite;
  pagination renders only for historical results; text search disables
  live tail (the live stream cannot evaluate it) instead of pretending.
- R39: a blank API key edit FAILS when the existing key cannot be loaded
  (read/decrypt error) instead of silently erasing the credential.
- R40: AI query generation gets a principal-keyed rate limit (10/min), a
  process-wide concurrency gate (4), a bounded question (8 KiB body, 4000
  chars), and upstream error logs drop the response body (it can echo the
  user's prompt) — status only.
- R41: public feedback submission is site-existence-checked (fail-closed
  503 on lookup error, 404 for invented sites) and rate-limited per client
  IP AND per site (10/min each). Survey respond keeps its existing bounds;
  its route-level limiter ride-along is future work if abuse shows up.
- R42: login audit events carry the resolved client IP and user agent from
  the request-info context (UA capped at 1024 + UTF-8 sanitized); audit
  write failures are logged.
- R43: the compose TLS topology puts Caddy (fixed 172.30.10.2) and observe
  (fixed .3) on an isolated frontend network and the database on an
  internal backend network Caddy cannot reach; observe trusts ONLY the
  Caddy address by default and publishes OBSERVE_PUBLIC_URL. Verified
  parseable with the nucleus service definition intact.
- R44: e2e-smoke and nucleus-lease generate per-run JWT secrets (openssl
  rand -hex 24, prefixed to satisfy nothing but policy — length is what
  matters); readiness loops capture child logs and fail fast when the
  process dies instead of waiting out the timeout.
- R45 (partial, hardening): CI declares contents:read permissions,
  cancels superseded same-branch runs, and every job carries a
  timeout-minutes. Digest-pinning the production compose images is NOT
  done — substituting fabricated digests is worse than mutable tags; it
  needs a reviewed dependency process that records real digests (residual
  below).

Round-4 deferrals (new):

- R01 = F02 (unchanged standing deferral — first-run grace on a
  never-set-up install is a product decision, and that window's mitigations
  are unchanged. Installs that had already been set up left the window in
  the 2026-12 follow-up; see F02).
- R03 = AUD-003/TO-006 (unchanged — atomic bootstrap claim-as-record).
- R24/R25 = TO-021/TO-022 + F39-full (unchanged — replay pagination +
  causal ordering ride the versioned player protocol).
- R26 = TO-020 (trace half LANDED 2026-09-22 via O01 slice 3 — the
  derived-work outbox; the replay-heatmap half of the finding remains
  open, see the slice record below).
- R14 durable half, R22 durable half: R14's durable half LANDED
  2026-09-22 (O01 slice 2); R22's durable half (across-restart webhook
  delivery) LANDED 2026-09-23 for the alert path (O10 — the
  `notification_outbox`, migrations 049-051; see the O10 record at the
  end of this file). Alert evaluation no longer rides the in-memory
  queue; other `Fire` callers (if any appear) still do.
- R45 digest-pinning residual: needs real reviewed digests; the permissions
  /concurrency/timeout hardening landed.

Round-4 restatements of standing items: none beyond the mappings above.
AUD-017 and AUD-054's site-attribution half remain unchanged open hardening
notes.

## O01 implementation slices (durable ingest, under ADR contract)

Behavior changes on the ingest path land against
`docs/O01_DURABLE_INGEST_ADR.md` §5 and update that ADR's pinning tests in
the same change (the O03 rule the ADR carries). Record of slices:

- **2026-09-22, slice 1 — events group commit (ADR §5.1-§5.3, §5.10).**
  Durable mode is the events default: an ingest 200 now means the batch's
  WAL frame is fsynced (group commit — one shared fsync per ≤25 ms window
  or 1 MiB of unsynced bytes; `OBSERVE_WAL_GROUP_COMMIT_MAX_DELAY`), the
  disk high-water REFUSES with a retryable 503 + Retry-After instead of
  deleting uncheckpointed segments, and `OBSERVE_WAL_LOSSY=true` opts back
  into the era-1 fast-ack/delete semantics with the loss budget visible at
  /healthz (`events.accepted|durably_acked|replayed_on_restart`,
  `wal.mode|refused_high_water|unsynced_events`). Capacity refusals stay
  429 (consumer contract unchanged); durability refusals are 503.
  Deliberate pin updates in the same change:
  `internal/ingest/o01_pin_test.go` (all three era-1 pins),
  `TestDiskQueue_HighWaterBreachDropsOldestSegmentLoudly` (lossy-mode
  pin). New pins: `internal/ingest/o01_group_commit_test.go` (durable-ack
  ordering, fsync coalescing N-events-to-M-fsyncs via a counting seam,
  high-water refusal + retry-after-checkpoint, lossy fast-ack/delete,
  sync-failure latch, crash-at-ack recovery, replayed-on-restart counter,
  429/503 split, Retry-After middleware). Mutation-checked both ways
  (  no-fsync-before-ack fails 6 pins; delete-at-high-water fails the
  refusal pin). ADR era-2 record + §3 events row updated. Remaining O01
  scope: error inbox (slice 2), derived-work outbox, quarantine + full
  counter block, ledger retention, OTLP duplicate mitigation (§6.2-6.6).

- **2026-09-22, slice 2 — error inbox + durable error path (ADR §5.6,
  §5.4; closes R14's deferred half).** The errors signal rides the SAME
  generalized WAL machinery as its own "errors" queue instance
  (`wal_version:2` records frames; one DiskQueue implementation, frames
  never interchange across kinds). An errors 200 means fsynced
  (group commit; `OBSERVE_WAL_LOSSY` + window env vars apply to both
  queues); apply failures leave records PENDING (requeued, checkpoint
  stops at the gap, retried — never dropped); undecodable-after-admission
  poison diverts to a bounded quarantine spool, counted, stream
  unblocked; K-attempt SQL-layer diversion stays slice 4. Identity: the
  SDK audit found NO producer error id on the wire — sentry-shim now
  sends the id it already minted, browser SDK + tracker mint per capture
  (`[A-Za-z0-9_-]{8,64}`, optional `producer_id`); digest is sha256 of
  the frozen body. Dedupe: 10-min admission cache (duplicate →
  `{ok,deduped:true}`, conflict → 409 + counter) over the durable
  `error_inbox` ledger (migration 045) checked+claimed inside the
  error_events apply tx; post-restart conflicts counted at flush, never
  applied/merged; no event_id → v1 duplicate posture, documented. Status
  split: 429 capacity (unchanged) / 503 durability + Retry-After /
  409 conflict / 400 malformed identity — additive for existing SDKs.
  healthz `errors` counter block (accepted/durably_acked/applied/
  deduped/quarantined/conflicting_id/pending + queued/bytes/
  replayed_on_restart/flush_failing) + `errors_wal` stats + degraded
  states (errors-memory-only, error-wal-degraded, error-flush-failing).
  Deliberate pin update: `internal/errors/o01_pin_test.go` rewritten to
  era 3. New pins: `internal/errors/o01_inbox_test.go` (duplicate,
  conflict at admission + after restart, crash-after-ack, crash-mid-
  apply, lost-response retry, identity-less v1, quarantine, pending-gap
  checkpoint — Nucleus-gated, self-migrating), `internal/ingest/
  o01_records_frame_test.go`, `cmd/observe/error_ingest_o01_test.go`
  (status split). Mutation-checked both ways: skipping WaitCommit fails
  the durable-ack pin; drop-on-flush-failure fails the PENDING pin and
  the gap test. SDKs bumped in the same change (sentry-shim, browser,
  tracker snippet) with per-capture event_id tests. ADR era-3 record,
  §3 errors row, §5.6 marked IMPLEMENTED. Remaining O01 scope:
  derived-work outbox (slice 3), WAL fence-and-quarantine + SQL-layer
  K-attempt diversion + events-side counter block (slice 4), ledger
  retention incl. error_inbox 30d (slice 5), OTLP duplicate mitigation
  (slice 6).

- **2026-09-22, slice 3 — derived-work outbox, trace signal end to end
  (ADR §5.7, era 4; lands the trace half of TO-020/R26).** Migration 046
  (`derived_outbox`, ReplacingMergeTree keyed on intent id — the
  state-advancing-row pattern of 041/045, worker marks as strictly-
  monotonic version rewrites collapsed by the argMax form). Trace ingest
  is now ONE transaction: span chunks + a `rollup` intent + a `detector`
  intent commit together — the detached post-response goroutine is GONE,
  and a failing span chunk rolls back the whole export (the OTLP
  committed-prefix duplicate window for traces closes as a side effect;
  503+retry now reprocesses cleanly). Payloads are the exact derived
  inputs frozen at ingest (per-bucket rollup aggregates; computed
  detector issues) — NOT span re-reads, which an exporter retry's
  duplicate prefix would double-count. Worker (`internal/outbox`):
  lifecycle-owned drain, immediate startup pass = crash resume,
  exponential backoff, DURABLE dead-letter sentinel (next_attempt_at =
  -1 — dead is a row state, not a worker-config property; a restart with
  a bigger budget never resurrects a dead letter), last_error kept,
  per-kind healthz counters (`outbox.by_kind.{pending, processed,
  failed, dead_lettered}`). Idempotency inventory: rollup writes are
  key-collapsed identical-row rewrites (idempotent today); detector
  persistence was NOT (KV count accumulation + count-summing read) —
  made idempotent per intent via KV completion markers keyed
  `outbox:perf:<intent>:<fingerprint>`; documented residual: a crash in
  the write-then-mark window can double-count one fingerprint's severity
  count (over-counted diagnostics, never lost detections). Webhook
  sends are NOT originated here (alert evaluation fires them — ADR §1.8)
  and still ride the R22 in-memory queue; their dedupe key when they
  ride the outbox is the existing stable X-Observe-Delivery id. Seed
  path (IngestSync) derives synchronously via ProcessIDs. Single-process
  claim (AUD-018 posture); multi-replica needs lease/CAS before the
  webhook kind rides. New oracle: `internal/outbox/outbox_test.go` +
  `internal/tracing/o01_outbox_test.go` + storage-free payload
  round-trip pin; red-first (contract tests failed against the detached
  code — at ack time zero durable record carried the derived work, and
  the goroutine's best-effort writes visibly raced test teardown in the
  red logs); mutations both ways (enqueue outside the tx fails the
  atomicity pin; due-scan skipping fresh intents fails the resume pins).
  `derived_outbox` added to `backup.Tables` (F44 gate caught it).
  Residuals for later slices: alert-fire webhook origination (R22
  durable half), replay heatmap origination (TO-020 replay half),
  processed-intent + KV-marker retention (slice 5), per-kind dead-letter
  alerting beyond the healthz counter. Gates: `go vet ./...` clean;
  touched packages green incl. `-race`; full serial suite
  (`OBSERVE_NUCLEUS_URL` fixture, `-p 1 -count=1 ./...`) green.

Pass record (2026-09-17 audit, remediation session same day):

- Fixed: F01, F03, F04, F05, F06, F07, F08, F09, F10, F11, F12 (admission
  half), F13, F14, F15, F17, F18, F19, F20, F21, F22, F23, F24, F25, F26,
  F27, F28, F29, F30, F31, F32 (transport half), F33, F34, F35, F36, F37,
  F40, F42, F43, F44, F48, F50, F51, plus the replay-half of F28.
- Deferred with rationale: F02, F12 (idempotency half), F16,
  F19 (full batch idempotency), F32 (client retry half), F37 (default-mask
  policy), F38 (asset proxy), F39, F41, F45 (app half), F46 (dedicated key
  migration), F47, F49 (UI-freshness gate).
- Upstream: F45 (snapshot-boundary primitive — logged in Tyler's
  `Teploy/_internal/UPSTREAM_BUGS.md`, 2026-09-17 entry).
- False positives: none — every finding verified against source before
  fixing or deferring.

Trust-close session (2026-09-18): F12 (idempotency half) and F19 (full
batch idempotency) FIXED; AUD-008 FIXED; F49 FIXED (ui-freshness gate);
AUD-056 remainder CLOSED for its requested scope (pinned-Nucleus fixture
job + e2e smoke; the fuller browser suite remains future work); F32's
client-retry half is now UNBLOCKED by producer IDs but stays deferred as
SDK feature work. Two NEW upstream engine reports filed (2026-09-18, see
the Upstream section below). F45's app half (KV srcmap in backups) is
unchanged — it waits on the Nucleus snapshot API.

Backup/SDK close session (2026-09-18, later): F45 FIXED (app half) and
F32 FIXED (retry half) — see their entries. Both 2026-09-18 upstream
engine reports are RESOLVED upstream (Neutron `6286531a`, verified live:
a repo-built engine now applies the full migration ladder) and the
snapshot-lease primitive has LANDED in the tree, which unblocked F45.
Three NEW upstream reports filed from verifying F45 against the live
repo-built engine (lease scope gaps — see the Upstream section); the
observe side carries documented, tested workarounds for each.

Close-out session (2026-09-18, later still): F16 FIXED (numbered WAL
segments + bounded streaming replay + disk high-water), F38 FIXED (asset
proxy), F41 FIXED (URL/sensitive-data contract, wire+storage+trackers),
F46 FIXED (persistent audit key + key_id + rotation keyring, migration
042), F39's smaller step LANDED (throttled mid-session re-snapshots; the
full DOM-delta protocol stays deferred), and the e2e CI coverage extended
to the core product paths (login, dashboard, replay transport controls,
audit view). The three 2026-09-18 lease-scope upstream reports are
RESOLVED upstream (Neutron `4c7c4367`, verified live against a repo-built
engine); the observe-side engine canaries were reconciled to the fixed
shapes (see the Upstream section).

Open items: 9 (F02 product decision, 3 P2 deferred designs, 2 hardening
notes, 1 future-work remainder, 2 round-3 deferred designs)

## Round-3 register (2026-09-18 audit, 54 findings TO-001..TO-054)

Audited revision `fd7acf6` (the round-2 close-out state). Every finding
was verified against local source before disposition; none was a false
positive. Fixed this round (commits 913ad74, 824cf23, 8b75884, b02bf97,
cdfe08f, 54faec7, 151f2b9, 8172bb4, a0131ae, 81e61db, 20f4c17):

- TO-001: empty-key audit downgrade. key_id='' rows verify against SECRET
  legacy candidates only; an empty-key match classifies as UNKEYED and
  Verify reports Authenticated=false + UnkeyedCount instead of presenting
  the history as tamper-evident (compliance control warns). Residual: a
  fully-downgraded chain is still reported Intact (internally
  consistent) with the unauthenticated classification carried alongside —
  detecting a truncated/downgraded tail outright needs the F47 external
  anchor.
- TO-002: startup no longer logs RotationSpec() (the signing secret in
  transportable form); rotation instructions point at the protected key
  file. Keys already emitted to old logs should be treated as exposed
  (rotate; keep the old key in OBSERVE_AUDIT_KEYRING for verification).
- TO-003: UpsertOIDC bumps token_version when the IdP-supplied role
  changes; a pre-downgrade admin JWT dies at its next use (live gate
  test).
- TO-004: principal lookups distinguish absence ((nil,nil)) from store
  errors; CreateLocal/UpsertOIDC/replace fail closed instead of treating
  a SELECT failure as free username/absent principal.
- TO-005 (deployment half): compose binds the dashboard port to loopback
  by default (the tls profile included); header documents the
  tailnet/public-ingest topologies. The middleware grace half is F02
  below (unchanged deferral — product decision).
- TO-007: persistent-key publication is no-replace (link/O_EXCL) with a
  canonical re-read (concurrent starts converge); an existing-but-
  unusable key file refuses startup instead of silently downgrading the
  signer.
- TO-008: OBSERVE_AUDIT_KEYRING secrets join the legacy candidates —
  rotated-out keys still verify the pre-042 rows they signed.
- TO-009: colliding keyring ids naming different bytes are refused.
- TO-011: Verify pages at pageSize+1 and rejects a duplicate sequence at
  a page boundary instead of skipping it.
- TO-012: WAL segment bases are immutable for the queue's lifetime (the
  GC rebase mapped outstanding checkpoint targets past uncommitted
  records; regression test fails against the old code).
- TO-013: NewDiskQueueWithLimits takes both caps up front; construction
  reclaims only acknowledged segments and never enforces the high-water
  before replay/config; main.go passes the configured cap into
  construction; the sub-segment clamp is warned.
- TO-014: AttachQueue recovers write-through (per-chunk commit through
  insertBatch, checkpoint once at the end, nothing partially staged);
  peak replay memory is one chunk.
- TO-015: negative JSON checkpoint offsets refused at open.
- TO-016: a successful periodic fsync clears the dirty flag.
- TO-017: the v2 admission cache key is (site, producer, batch) with a
  per-entry digest of the prepared events' identities; same key +
  different content is PROCESSED, not falsely acknowledged.
- TO-018: the durable event-id dedupe is site-scoped (site_id, event_id);
  cross-site id collisions store both records (live gate test).
- TO-019: replay ledger/child ids/ErrBatchIDReuse are producer-scoped
  (migration 043, legacy rows honored via fallback lookup); partial v2
  identities and unknown versions rejected.
- TO-023: img/src is handled before the SAFE_ATTRS gate — the F38 asset
  proxy rewrite was unreachable dead code; img renders as a void element.
- TO-024: the snapshot loader is generation-guarded (no stale-async
  overwrite of a newer seek), the asset ticket is a per-load local, the
  keyboard listener is its own effect.
- TO-025: the asset ETag is a digest of the fetched body (a changed
  asset at the same URL is re-served, not 304'd stale forever).
- TO-026: asset fetch/read failures log host + failure class only (the
  raw *url.Error leaked the signed URL).
- TO-027: one bounded error-preserving body read (a truncated image is a
  502, not a 200).
- TO-028: capture-time attribute allowlist + sanitized img src + opaque
  head subtree — meta content, signed href/src, and style URLs never
  leave the browser; node budget matches the player's.
- TO-029: listeners store their capture flag and are gated at entry
  (capture-phase removal actually lands; held handlers are inert after
  stop); discard aborts in-flight delivery and obsoletes every delivery
  callback; reportRageClick no longer logs success as failure.
- TO-030: an event that cannot fit any legal request is dropped at flush
  with a report instead of becoming a permanently failing retry head.
- TO-031: the rage window prunes and resets BEFORE pushing the current
  click — second bursts report again.
- TO-032: browser delivery units are frozen immutable requests (identity
  once, exact-bytes retries, never merged into the live buffer) — the
  response-lost repack can no longer lose the new tail (regression test
  replays the scenario; pairs with the TO-017 server fix).
- TO-033: track() snapshots records at admission (unserializable isolated
  + reported; identity fields assigned last).
- TO-034: admission-time count+byte budget across queued+pending, fetch
  deadline, clamped options.
- TO-035: batch acknowledgments are read and validated; partial
  rejections surface through onError and are not retried.
- TO-036: serialization/retry state binds to the owning client (no
  module-global producer; old drains keep their endpoint and identity).
- TO-037 (Go+Python+browser): redirects refused everywhere and only 2xx
  is success — a cross-origin 307 can no longer forward X-API-Key.
- TO-038: span admission joins the owned worker (post-close refused,
  budgeted, failures requeue and surface at Close).
- TO-039: metric exports freeze a retained envelope re-sent until the
  POST succeeds; serialized; idle buffers export nothing.
- TO-040: histograms export DELTA temporality with interval timestamps;
  counters stay cumulative with a series start time.
- TO-041: unambiguous JSON series keys (no delimiter collision, no
  __name__ pseudo-label); duplicate/empty label keys rejected.
- TO-042: non-finite values, bad bounds, incompatible redefinitions, and
  counter overflow rejected at the boundary with reports.
- TO-043: metric series/gauge-point budgets; recording after Close
  refused.
- TO-044 (Python): serialized default replacement that validates first,
  propagates a failed close, and registers ONE module-level exit handler.
- TO-045: the backup manifest records the audit key's non-secret
  fingerprint (status + key id), making the external data/audit.key
  recovery dependency explicit per archive. Residual: the full encrypted
  secret-bundle export/import workflow is future work (the fingerprint
  identifies the dependency; it cannot reconstruct the key).
- TO-046: the client-side lease window starts before the acquisition
  round trip; the configured timeout is bounded.
- TO-047: lease live tests fail (not skip) under
  OBSERVE_REQUIRE_SNAPSHOT_LEASE=1; a new nucleus-lease CI job builds
  the engine from the pinned Neutron revision (repo-built engines pass
  the ladder since upstream 6286531a — the stale ci.yml rationale is
  corrected) and runs the lease-required suite. First run on GitHub's
  runners pending push (the flow is verified locally against the
  repo-built engine).
- TO-048: the UI freshness gate consumes .ci/pnpm-version (the Neutron
  workspace's packageManager pin) with validation instead of pnpm@latest.
- TO-049: compose defaults OBSERVE_SEED_DEMO to false (demo seeding is
  explicit; matches the application default and the README).
- TO-050: the compose healthcheck override is removed (the image's
  measured cold-connection budget applies).
- TO-051: the browser SDK's keyless sendBeacon fallback is gone (keyless
  ingest no longer exists), and the quick-start shows the site-scoped
  API key.
- TO-052: a configured OIDC redirect is startup-validated (absolute,
  exact callback path, HTTPS except localhost under the dev flag, no
  userinfo/query/fragment) and pins the state cookie's Secure attribute
  off request headers. Residual: the unconfigured local-dev Host
  derivation remains, documented (PKCE + state cookie + IdP-registered
  redirect URIs bound the flow; a spoofed Host breaks SSO, does not
  redirect it).
- TO-053: any non-empty OBSERVE_OIDC_* variable (except the documented
  ALLOW_HTTP_ISSUER dev modifier) counts as configuration and requires
  the core fields.
- TO-054: span attributes are normalized and snapshotted at
  SetAttribute; unsupported types (and uint overflow, non-finite floats)
  are reported and dropped, never silently encoded as empty strings.

Round-3 deferrals (new):

- TO-006 = the standing AUD-003/F03 deferred half (atomic bootstrap
  claim-as-record). Unchanged: the KV claim cannot join the SQL principal
  insert in one engine transaction (KV writes commit through, documented
  upstream scope note); needs a SQL-authoritative claim row plus an
  engine-uniqueness story. The contained detach/cleanup landed in round 2.
- TO-010 = F47 below (external witness). Unchanged.
- TO-020 - P2 - Open (design): durable heatmap outbox. The replay
  transaction's post-commit heatmap aggregation is best-effort; a crash
  or aggregation failure after commit permanently skips that batch's
  derived work (a producer retry is ledger-deduped away). The code
  documents the gap; the fix is a derived-work table + idempotent worker
  (migration + exactly-once contribution design), not a contained patch.
  UPDATE 2026-09-22 (O01 slice 3): the derived-work table + idempotent
  worker now EXIST (`derived_outbox`, migration 046) and the trace
  signal rides them end to end; what remains open is wiring the REPLAY
  heatmap origination through the same outbox (the `heatmap` kind is
  reserved).
- TO-021/TO-022 - P2 - Open (design): replay pagination + causal
  ordering. GetReplayEvents is unbounded and equal-timestamp events order
  by deterministic-but-not-causal (timestamp, event_id); the fix is the
  keyset-paginated windowed player protocol with a producer-scoped
  capture sequence — the same versioned-cutover work F39's full
  DOM-delta protocol tracks. TO-022's per-recorder monotonic sequence is
  the schema half of that protocol.

Round-3 items that restated standing deferrals, kept under their F/AUD
numbers: TO-005 middleware half = F02; TO-037's classic-tracker retry
port = F32's documented remainder. AUD-017 (WAL symlink/flock hardening)
and AUD-054's site-attribution half are unchanged open hardening notes.



## F02 - P1 - Open (design decision): first-run grace authorizes administration

The no-admin grace period in JWTAuthMiddleware/RequireRole admits anonymous
callers to protected routes on an unclaimed installation. F01's OIDC guard
closed the SSO-only variant; the remaining window is inherent to a
zero-config setup wizard reachable on an unclaimed install.

Deferred because the audit's prescribed fix (mandatory out-of-band
`OBSERVE_SETUP_TOKEN` + removing the grace bypass entirely) breaks the
documented first-run experience (`docker run` → wizard → admin) and is a
product decision, not a contained bug fix. Mitigations in place: the
documented deployment topology keeps :3000 tailnet-only (the public ingest
listener 404s setup routes by default-deny), EnsureAdmin is atomic
first-writer-wins, and the grace closes permanently once the install has
been set up — keyed on the setup claim since the 2026-12 follow-up, not on
the account count, so losing the account rows does not bring it back.
Revisit trigger: observe ever exposed on a public address by default, or a
request for headless/multi-tenant installs.

## F03 - P1 - Fixed 2026-09-18 (f631c81): user management and authentication use different principal stores

Resolved by migration 040 + internal/principals: one ReplacingMergeTree
store (argMax collapse, 039-style monotonic version stamp) now backs every
identity. platform.UserService writes the same store Login reads, so
created users authenticate immediately; UpdateRole bumps token_version, so
a role change retires every JWT minted under the old role on its next use.
The audit's regression gate (create → login → promote → old token invalid)
is TestF03Gate_CreateLoginPromoteOldTokenInvalid in internal/auth, green
against live Nucleus (docker nucleus-f03). Existing installs converge via
the 040 backfill: legacy ids and token_versions carry across verbatim,
username collisions between the two legacy tables resolve to the
admin-origin account (the one with a working password), and both legacy
tables remain untouched as recovery artifacts. Convergence of an existing
install is corpus-executed: Test040BackfillConvergesExistingInstall
(internal/principals) rewinds the ledger past 040, seeds legacy
admin_users/users rows including the duplicate-row UpdateRole pattern and
a cross-table username collision, and asserts ids, token_versions, the
newest-row collapse, and the admin-origin login tie-break. Follow-ups that
stay open: the atomic bootstrap claim-as-record (AUD-003's deferred half,
unchanged). CI note: the DB-backed suites self-skip without
OBSERVE_NUCLEUS_URL (AUD-056 remainder); they were executed against a live
scratch Nucleus (docker nucleus-f03) at commit time.

## F05 - P2 - Fixed 2026-09-18 (f631c81): OIDC sessions bypass revocation; identity key omits issuer

Landed with F03 as the one migration (040). Principal ids are
issuer-namespaced — oidc:<sha256(issuer)[:16]:<sub> — so two issuers
reusing a subject are two identities. Every SSO sign-in upserts a principal
row and mints its JWT with the row's token_version; the middleware version
check is unconditional, so a row-less token (every pre-040 "oidc:<sub>"
session) is dead on its next request — live SSO sessions were implicitly
rotated by the migration. New admin operation
POST /api/v1/platform/users/{user_id}/revoke-sessions retires one
principal's sessions; rotating OBSERVE_JWTSECRET remains the
all-sessions emergency. An IdP re-sign-in refreshes profile and role but
preserves token_version, so it cannot resurrect a revoked session.
Covered by TestF05OIDCSessionsRevocableAndIssuerScoped,
TestF05SubjectIDIssuerNamespaced, and TestF05Pre040OIDCTokenShapeRejected
against live Nucleus.

## F12 - P1 - Fixed 2026-09-18 (idempotency half; admission half landed 2026-09-17)

The full idempotency boundary for the events path landed with F19 (same
session, see below): producers assign stable event ids at record time and
keep them through requeue/retry (protocol v2: `v`, `producer_id`,
`batch_id`, per-event `event_id` — sdk/browser, observe.js, observe-replay.js
and the Python SDK's event path all ship it; the Go SDK has no
analytics-event producer, so nothing to bump there). Server side has two
layers:

1. Admission cache (in-process, TTL 10 min, bounded): a v2 batch this
   process already admitted is acked `{ok, deduped:true}` without
   re-buffering — the response-lost retry never re-enters the pipeline.
   The key is recorded only after successful admission, so a 429'd first
   attempt stays retryable.
2. Flush-time event-id existence filter (durable): every flush chunk is
   filtered against already-committed event ids inside the chunk's own
   transaction, serialized by the single flush lock — the boundary that
   covers restarts, WAL replay, admission-cache misses, and concurrent
   duplicate submits. Fail-open on lookup error (a possible duplicate
   beats certain loss); the lookup is bounded by a 24 h dedupe horizon
   (a retry's events carry fresh server timestamps, so the original is
   older — the floor reaches 24 h below the retry's own timestamps).

This is deliberately NOT the KV SetNX + SQL INSERT pair the audit rejected:
the final arbiter is a write-shaped existence check at the serialized
flush, with no non-atomic claim anywhere. Multi-replica deployments keep
the standing single-process boundary (same as AUD-018). Proofs:
internal/ingest dedupe unit tests + live-Nucleus integration tests
(duplicate batch -> single count; mixed duplicate+fresh -> only fresh).
Wire-protocol version bumped to v2 with the SDKs, as the audit allowed.

## F16 - P2 - Fixed 2026-09-18 (later still): WAL disk high-water and bounded streaming replay

Numbered segments with a real cap: an append that would push the active
segment past maxBytes rolls to a fresh `wal-NNNNNN.log` first — the cap is
enforced by rolling, not only by compaction. `current.log` stays segment 0,
so a never-rolled install keeps the exact legacy on-disk layout (decimal
checkpoint included); the checkpoint gains a segment-scoped JSON form once
writes live in numbered segments, and the legacy decimal form still reads.
Acknowledged sealed segments are deleted once the checkpoint moves strictly
past them (never the segment a checkpoint boundary sits in — deleting it
would clamp the next open to a full-log replay through the best-effort
dedup); a fully-checkpointed over-sized active segment is rolled away
instead of truncated. Replay streams frame by frame (StreamPending) with
the buffer's dedup in 500-event chunks, so the backlog is no longer
materialized twice; Pending() remains as the collecting wrapper. Disk
high-water: OBSERVE_WAL_MAX_TOTAL_BYTES (default 512 MiB; per-segment cap
now OBSERVE_WAL_MAX_SEGMENT_BYTES, default 64 MiB) drops the oldest
segment on breach — counted, logged loudly, surfaced in /healthz via
Stats() — keeping admission alive at the documented cost of the dropped
events' crash-recovery copy (F14's sticky degradation still governs WAL
write FAILURES). Proofs: internal/ingest queue tests (roll + cross-segment
replay, segment-scoped checkpoints, acknowledged-segment GC with the
boundary rule, breach drop + counters + admission survival, streaming
frames + consumer abort, legacy layout both directions), all green under
-race and against the live repo-built engine.

## F19 - P1 - Fixed 2026-09-18 (batch idempotency; sessions half landed 2026-09-17)

Deterministic child IDs + a durable batch ledger close the replay-side
idempotency gap. Protocol v2 replay batches carry (producer_id, batch_id,
client-generated replay_id). Server side:

- `replay_batches` ledger (migration 041, ReplacingMergeTree keyed on the
  full identity) records event count + sha256 of the batch's event list.
  It is written INSIDE the same transaction as the session upsert and the
  child inserts — the claim IS a row in the same atomic SQL unit, closing
  the audit's core objection (KV SetNX then INSERT).
- Retry of a committed batch: ledger hit + digest match -> `{ok,
  replay_id, deduped:true}`, zero writes — children, session aggregates,
  and heatmap rollups cannot double-count because none of them run.
- Retry of a rolled-back batch: no ledger row AND no children (one tx),
  full reprocess with child ids re-derived deterministically from
  (site, replay, batch, index) — identical rows land.
- Same (producer, batch) with different content -> 409 ErrBatchIDReuse;
  v2 identity without a client replay_id -> 409 (the key would never be
  stable). v1 payloads keep today's semantics exactly.

The in-process boundary is the striped replay lock + transaction (same
single-process posture as AUD-018); the deterministic child ids make the
children of any cross-process duplicate bit-identical, so a future
unique-key/CAS scheme collapses them retroactively. Proofs:
internal/replays retries integration tests (live Nucleus): duplicate batch
-> no double children/page_count/heatmap; interrupted-batch retry ->
identical child ids; batch-id reuse -> 409. NOTE: the engine's
ReplacingMergeTree has an intermittent committed-upsert-loss defect on
accumulated data (see Upstream below) — the F20 metadata test
(TestIngest_LaterBatchesExtendMetadata) flakes on it; the F12/F19
idempotency tests themselves are unaffected (children and the ledger
write path do not hit the defect).

## F32 - P1/P2 - Fixed 2026-09-18 (later session): bounded automatic retry in the browser SDK; transport half fixed earlier

Landed (transport half, 2026-09-17 pass): res.ok checks, byte-bounded
keepalive, beacon-return checks, chunked batches, failed-chunk retention
(bounded), onError hook, reinit disposal.
Landed (retry half, backup/SDK close session): the browser SDK now
re-sends a failed batch automatically on a doubling backoff
(`retryBackoffMs`, cap 60 s) with a per-batch attempt budget
(`maxRetryAttempts`, default 5) — a batch that exhausts the budget is
dropped with a loud onError report instead of retrying forever, retention
still drop-oldest-bounded at 200 events, and the new `onRetry` hook makes
the policy visible to the application. Retried batches keep their F12
producer/event/batch ids, so the server's admission dedupe makes every
redelivery safe. Tests in sdk/browser/tests/unit.test.ts cover the backoff
gate, the doubling, identity-stable retry, budget exhaustion + recovery,
and the retention cap under sustained failure. Still deferred: the classic
snippet tracker (cmd/observe/tracker/observe.js) keeps its F32
transport-half fixes without an automatic retry loop (its retained-buffer
retry on the next interval remains); porting the policy there is future
work if the snippet ever needs it. Oversized individual replay snapshots
need a chunking protocol or a normal foreground request (tracked with
F39's protocol work).

## F37 - P1 - Fixed for form controls/contenteditable/data-*; default-text-mask policy open

The demonstrated leak (textarea initial content, contenteditable text,
token-bearing data attributes) is closed in the serializer. Still open as a
product decision: masking ALL visible text by default with an explicit
`data-observe-public-text` opt-in (the audit's preferred posture) vs the
current visible-text-by-default posture. Changing it silently blanks every
existing replay's readable content; needs an operator-visible toggle.

## F38 - P2 - Fixed 2026-09-18 (later still): asset proxy landed

`GET /api/v1/replay-assets?u=<absolute http(s) url>` behind JWT auth, the
route added to the stream-ticket set (img elements cannot carry headers;
the player mints a per-snapshot ticket). Designed allowlist:
OBSERVE_REPLAY_ASSET_HOSTS names the destination hosts (empty = proxy
disabled; a miss is 403, distinguishable from the disabled 404). Bounded
size (5 MiB default; over-cap rejects, never truncates), MIME sniffed from
leading bytes against a raster-image allowlist (SVG deliberately excluded
— script-bearing), `Cache-Control: private` + content-hash ETag with 304
revalidation and upstream cache headers never forwarded (same-site
caching), redirects rejected instead of followed (following would defeat
the allowlist in one hop), egress confined at dial time via netsafe
(loopback/private/link-local/metadata refused even for allowlisted host
names — DNS-rebinding safe). The player renders img through the tag
allowlist with src rewritten to the proxy (relative srcs resolve against
the session URL; unproxyable srcs drop — the pre-F38 behavior) and
img-src 'self' in the replay CSP. Legacy raw-HTML snapshots keep the
injected-CSP best-effort, unchanged. Residual, deliberate: share-token
replay views get no assets (stream tickets need a session token; images
fail closed there), and non-image asset classes (fonts, stylesheets) stay
out until a real consumer exists. Proofs: internal/replays assets tests
(sniffed-type win over a lying header, private caching + 304, allowlist
403/disabled 404, redirect refusal, html/svg 415, 413-not-truncate,
dial-time private refusal for an allowlisted host, malformed-target 400s).

## F39 - P2 - Smaller step landed 2026-09-18; delta recording landed 2026-09-23 via O06; pagination still deferred

LANDED (the audit's throttled re-snapshot fallback): observe-replay.js
records fresh mid-session snapshots periodically
(data-resnapshot-interval, default 30 s) and early on mutation bursts
(data-resnapshot-burst, default 150), throttled by a minimum gap
(data-resnapshot-min-gap, default 10 s) so a churning page cannot snapshot
itself to death. The player already selects the most recent keyframe at
or before the playhead (AUD-032), so long replays no longer drift
indefinitely off a single initial DOM. Contract-tested in
tests/tracker/observe-replay.test.mjs (burst over threshold past the gap
records a second snapshot).

LANDED 2026-09-23 (O06, the deferred protocol work — via adoption, not a
custom protocol): observe-replay-delta.js wraps rrweb 2.1.6 (MIT) behind
the Observe sanitizer (allowlist, private-tag placeholders, masked
characterData — pure fold, fixture-pinned in cmd/observe/tracker/
replay-delta/test/ + CI) and rides the unchanged v2 batch transport;
the player feeds the rrweb Replayer class inside the existing
sandbox/CSP/asset-proxy envelope with play-time re-sanitization.
Stable node IDs, ordered deltas, 30 s keyframes, and deterministic
seek come from rrweb (DELEGATED_DECISIONS 2026-09-23 section 2; the
five reversal conditions there govern this adoption).

STILL DEFERRED (unchanged): keyset-paginated event windows for replays
(AUD-020's UI half) — now the remaining F39 residue. Revisit when
replay payloads grow past what one request window should carry.

## F41 - P2 - Fixed 2026-09-18 (later still): URL/sensitive-data contract

Wire side: trackers send location.href as origin+path — credentials,
fragment, and query never leave the page (observe.js, observe-errors.js,
observe-feedback.js, sdk/browser; observe-replay.js already did). Campaign
attribution rides explicit utm_* fields extracted client-side from the
allowlisted params (utm_source/medium/campaign/term/content — exactly the
stored columns); element-text autocapture is opt-in
(data-capture-text on observe.js), click/outbound hrefs and dead_click
page_url are sanitized to origin+path, and navigation breadcrumbs carry
origin+path. Server side: the explicit fields are the primary attribution
path; for legacy producers still sending a query string, the same
allowlisted params are extracted from it per-field before the stored URL is
sanitized to scheme+host+path (fail-closed on non-http) — so attribution
survives the upgrade and nothing outside the allowlist is ever read or
stored. Storage: the utm columns already existed; no migration. History:
rows written before this change keep their full URLs until retention ages
them out (same forward-only posture as AUD-030's referrer tightening; a
retroactive rewrite of unbounded event history at boot was judged worse
than the window). Error-breadcrumb element text (64 chars, diagnostic
surface) deliberately keeps its pre-F41 behavior — the opt-in gates
ANALYTICS text capture. Deliberate boundary recorded here rather than
slipped in. SDKs ship with the server (F12/F19 bump-together pattern);
Go SDK has no analytics-event producer, Python passes caller URLs through
the now-sanitizing server. Proofs: internal/ingest F41 handler tests
(explicit-fields precedence, per-field legacy fallback, userinfo/fragment/
non-http fail-closed), tests/tracker/observe.test.mjs (pageview
origin+path + utm fields + non-allowlisted params never leave, text
opt-in off/on, outbound href sanitized), sdk/browser unit tests (query
strip + all five utm fields + reserved-field passthrough).

## F45 - P2 - Fixed 2026-09-18 (later session): snapshot-lease dumps + KV srcmap archive section; upstream lease-scope caveats registered

Upstream primitive: LANDED — Nucleus grew `ACQUIRE SNAPSHOT LEASE
[TIMEOUT ms]` (release at COMMIT/ROLLBACK/disconnect/expiry); the
2026-09-17 upstream report for the missing primitive is closed. The
2026-09-18 migration-ladder report is also resolved upstream
(`6286531a`, rename visibility in-tx) — verified live: a repo-built
engine applies the full 001-041 ladder.

Ours, landed (internal/backup): the dump wraps in one lease-holding
transaction (`lease.go`), so every SQL table is read at one moment while
other sessions' DML waits at the engine gate; engines predating the
statement fall back to pool reads with the downgrade recorded in the
manifest (`lease.held=false`) and warned. The KV srcmap domain
(`srcmap:*` blobs, `releases` sets, `relage` zsets) rides in the archive
as its own JSONL entry (`kvsrcmap.go`) with the F44 completeness contract
extended to it: manifest-declared sections, per-line strict validation
pre-apply, three-way reconciliation against the completion record, a
typed post-apply completeness proof (blobs byte-identical, set members
present, zset scores exact), and restore-target emptiness enforced for
the namespace when the archive carries it. Live proofs
(internal/backup/lease_live_test.go, kvsrcmap_live_test.go): concurrent
atomic cross-domain units are never cut in half below the straddling
transaction; SQL mutations block at the gate until release; a churning
srcmap namespace fails the dump loudly and recovers when quiesced; the
KV round-trip restores every key with exact values.

Honest limits, each verified live against the repo-built engine and
logged upstream (three NEW 2026-09-18 reports; see the Upstream section):
the lease gate does NOT cover KV scalar writes and the holder's KV reads
are not snapshot-pinned — the KV section therefore carries its own
convergence proof (two deep-equal consecutive namespace reads plus a
closing relist) instead of inheriting the lease moment; KV_KEYS cannot
enumerate set/zset keys — the dump reconstructs the release indexes from
site ids derived off the blob keys (a residual hole for orphaned indexes
of blob-less sites is documented in kvsrcmap.go); and the holder sees
another session's in-flight UNCOMMITTED writes (the lease's MVCC promise
is not delivered) — a dump can archive a row its writer subsequently
rolls back. Engine canaries pin all three shapes
(TestLease_KVScalarWritesBypassTheGate,
TestLease_HolderSeesInFlightUncommittedWrites) and fail when upstream
closes them, at which point the workarounds should be simplified.

## F46 - P2 - Fixed 2026-09-18 (later still): dedicated persistent audit key with rotation keyring

Migration 042 rebuilds audit_events with a key_id column (rename-aside +
create + copy, rows preserved verbatim with key_id='' — the legacy
encoding verified against the configured legacy candidates). Key
resolution (internal/audit keys.go): OBSERVE_AUDIT_KEY (base64 >=32
decoded bytes or raw >=32 bytes; a value that IS valid base64 is held to
the decoded floor) when set; else a persistent generated 32-byte key file
at data/audit.key (0600, temp+fsync+rename — every install's chain is
keyed without operator action, and the key lives on the observe host
rather than in the database it protects); else the JWT-secret fallback;
unkeyed is the loud last resort (the earlier empty-key warning, now only
reachable when the key file is unusable and no fallback exists). Rows
stamp the signer's id (first 8 hex of sha256(key)); verification selects
the key per row — '' tries the legacy candidates (signer, the RAW env
interpretation, JWT fallback, empty — covering every key a pre-042 process
could have signed with), any other id must resolve in the keyring or the
chain reports it broken with a rotation-specific detail. Rotation:
OBSERVE_AUDIT_KEYRING holds historical "id:base64" verification keys
(ids must match the derived id or startup refuses — a mistyped entry
would silently drop verification of the history it covers); startup logs
the ready-to-paste entry for rotating off the file key. The compliance
control distinguishes dedicated/persistent (pass) from jwt-fallback and
unkeyed (warn). Live-verified against the repo-built engine: the ladder
applies through 042, rows carry key ids, and a chain written under one
signer verifies after rotation with the old key in the keyring.

## F47 - P2 - Open (architecture): verification accepts a valid-prefix tail

verifyChain cannot detect truncation without an independently durable
anchor. Needs an append-only external sink (or WORM store) publishing
(seq, hash) heads and verification against it, with crash-consistency
defined between Record and anchor publish. Upstream-adjacent (a second
mutable row in the same DB is not independent); deferred with design notes
in the audit report. Streaming/paginated verification is part of the same
work.

## F49 - P2 - Fixed 2026-09-18: embedded-UI freshness gate in CI

The `ui-freshness` job clones Neutron at THIS repo's pinned submodule
revision (resolved per-run from `git ls-tree HEAD Neutron`), provisions the
TS workspace (`pnpm install --frozen-lockfile`), runs scripts/ui-sync.sh,
and fails on `git diff --exit-code -- cmd/observe/ui/dist`. A source edit
without a ui-sync run can no longer ship a stale dashboard silently.
First push may need provisioning fixes on the runner — the flow is
verified locally (ui-sync is byte-idempotent against the working tree for
every hashed asset) — but the job itself has not executed on GitHub's
runners yet. RESIDUAL (found 2026-09-19, round-3 close-out): the
canonical build stamps `generatedAt` (and byte-saved counters that
reference it) into `.neutron-static-policy.json` /
`.neutron-adapter-static.json`, so a rebuild of UNCHANGED source still
differs in that metadata and the gate's `git diff --exit-code` would trip
on it. Needs an upstream build normalization (stable timestamp or none)
or the gate scoping those two metadata files out; framework-owned, filed
for the upstream handover rather than worked around here.

## Resolution log (2026-09-12 — prior register, closed)

- teploy-observe-06: FIXED - single owned flush loop with a capacity-one wakeup channel; size/timer/shutdown flushes share one lifecycle (audit commit).
- teploy-observe-03: PARTIALLY FIXED - queue dirs now 0700 and WAL/checkpoint files 0600. DEFERRED (design): disk high-water backpressure and bounded streaming replay — now item F16 above.

## Resolution log (2026-09-17 — release close-out)

- Embedded UI rebuilt via scripts/ui-sync.sh and committed (5fbf61f): every
  hashed asset rotated against the 2026-09-17 audit source changes; Go
  binary builds.
- Nucleus-backed integration suites run for the first time, against a
  fresh live Nucleus (debug build of the current Neutron working tree):
  migrations 038/039 verified on both the fresh-install and pending-upgrade
  paths; 43 packages green, 0 skips, run serially (`-p 1` — concurrent
  packages racing `schema.Apply` trip the known upstream Migrate ledger
  TOCTOU, reconfirmed and logged).
- Defects the run exposed, fixed in dd182f3: 038/039 em-dash prose panicked
  the Nucleus query cache-key normalizer (connection dropped mid-migration;
  migrations from 038 now guarded pure-ASCII); upsertSession selected bare
  non-key columns next to a GROUP BY (invalid SQL, 0A000) and computed
  per-batch instead of session-spanning duration (F20); the api-key
  revocation test predated F09's site-existence check; the raw-retention
  coverage seed was UTC-midnight dependent.
- Upstream reports appended to `Teploy/_internal/UPSTREAM_BUGS.md` (new:
  cache-key normalizer byte-slice panic; reconfirmed: Migrate ledger
  TOCTOU). No Neutron/Nucleus edits made from this session.
- Still not run: e2e (Playwright).

## Resolution log (2026-09-17 — 51-finding pass)

Fixed in commits a1cd5a4 (F01 F04 F06), ca7d68b (F07 F08 F09 F19 F20
F28-replays), 8cb6145 (F10 F11 F12-admission F13 F14 F15 F17 F18),
c8743ea (F21 F33-trackers F37 F27-FTS), 918b62d (F24 F25 F26 F27 F42 F43
F44 F46-warn), 59c2244 (F22 F23 F28-llm), c96bf53 (F29-F33 F34-F36 F51 +
F32 classic trackers), 5402af4 (F27-helper F38 F40), a3466c2 (F48 F49-jobs
F50). Gates: `go vet ./...`, `go test ./...` (DB-dependent suites
self-skip without a live Nucleus), sdk/go `go test -race`, sdk/browser
`npm run typecheck && npm test && npm run build`, sdk/python `pytest` —
all green. Not run: Nucleus-backed integration suites, e2e, embedded UI
rebuild (needs the Neutron TS workspace; run scripts/ui-sync.sh before
release).

## Round-2 register (2026-09-17 audit, 56 findings AUD-001..AUD-056)

Audited revision `bbd2fe9` (post-round-1 state incl. rebuilt UI dist and
the live-Nucleus close-out fixes). Every finding was verified against
local source before disposition; none was a false positive. Several
restate round-1 deferrals against the remediated code — those keep their
standing F-numbers and rationales below unless materially new evidence
appeared (none did).

Fixed this round (with the residual, where a contained fix landed but the
architectural half stays open):

- AUD-002: the no-API-key ingest grace path is GONE — keyless requests
  401 regardless of key-table state; caller-chosen X-Observe-Site/body
  sites can no longer route writes. Behavior change: fresh installs accept
  no telemetry until an admin provisions a key.
- AUD-003 (contained): bootstrap-claim release runs on a detached,
  time-boxed context. Atomic claim-as-record stays deferred (was parked
  with F03; the principal store landed 2026-09-18 without it — see F03).
- AUD-005: credential mutations serialized (EnsureAdmin/ChangePassword/
  ForceReset); created_at preserved on the DELETE+INSERT replacement.
- AUD-007: partial OIDC config is a startup error; issuer URL validated
  (absolute, no userinfo/query/fragment, https unless
  OBSERVE_OIDC_ALLOW_HTTP_ISSUER=true).
- AUD-009 (contained): one exported auth.ValidatePassword behind setup,
  env provisioning, change, reset; flush-ms range-checked pre-multiply;
  length floors for explicitly set JWT/audit secrets. Persistent
  operator-owned key store stays open (folded into F46-class work).
- AUD-010: Buffer.PushBatch — whole-batch admission under one lock
  (count + byte budget) writing ONE versioned WAL frame; BatchHandler
  prepares side-effect-free then admits atomically. Pending decodes both
  frame shapes.
- AUD-012 (contained): unattached-but-created queue closed on attach
  failure; Pending flushes userspace-buffered appends so in-process
  replay is honest. Strict fsync-per-ack (group commit) deferred as a
  throughput contract decision — the async model is documented in
  queue.go.
- AUD-014: corrupt-complete-record replay is an ERROR (was skip-then-
  checkpoint-away); identity-less records rejected; in-range mid-record
  checkpoints refused at open.
- AUD-015 (contained): serialized-byte budget across queued+in-flight
  (OBSERVE_MAX_BUFFERED_BYTES, default 256 MiB), 64 KiB per-event stored
  cap, unserializable properties rejected at admission, UTF-8-safe
  truncation.
- AUD-016: started/stopped/workerErr lifecycle; post-Stop admission
  refused; double-Start can't race Stop; panicked flush worker latched
  and surfaced via /healthz.
- AUD-018 (single-process): striped per-replay locks around owner-check +
  upsert + children. Multi-replica needs the stable-key/CAS design.
- AUD-019 (transactional half): session row + child events commit in ONE
  tx. Stable batch IDs + durable heatmap outbox stay deferred (F12/F19).
- AUD-020 (contained): deterministic ORDER BY timestamp, event_id.
  Keyset pagination + UI window loading stay deferred with F39's player
  protocol work.
- AUD-021: browser SDK transport is strict; fire-and-forget boundaries
  catch and report; the retention path is live code again.
- AUD-022: single-flight flush with owned, spliced batches; exact
  prepend on failure.
- AUD-023: re-init sends flat per-chunk events arrays.
- AUD-024: classic tracker detaches only on acceptance (res.ok / XHR
  status); failed chunks requeued (bounded) and reported via onError.
- AUD-025: sendBeacon never used when an API key is configured.
- AUD-026: byte-aware packing (1 MiB budgets) in browser SDK, classic
  tracker, Python, and Go.
- AUD-027: tracker start/stop lifecycle — listeners removed, observer
  disconnected, history restored, capture gated on active;
  stop({discard}) withdraws pending capture.
- AUD-028: constant trusted document envelope (doctype + CSP-first head)
  for every replay path; untrusted doctype never emitted; legacy path
  CSP prepended at byte zero.
- AUD-030 (contained): referrer fail-closed + userinfo strip server-side;
  tracker sends origin+path for clicks/navigation/batch URL. The full
  URL-capture policy stays deferred (F41).
- AUD-031: bounded shape-validating snapshot renderer with explicit
  placeholder; playback guards non-object data/non-finite timestamps;
  tracker serialization budgeted (nodes/depth/text).
- AUD-032 (player half): parsed derived from prop; keyframe selection at
  playhead; cursor/ripple/scroll reset. Mutation protocol stays F39.
- AUD-033: clicks carry page_url + viewport captured at click time;
  server groups heatmap attribution per click page (legacy fallback to
  batch URL).
- AUD-034: rage window empties into a fresh burst; threshold=1 fires;
  numeric script attributes bounded.
- AUD-035: Python flush retains failed batches under a flush lock and
  reports via on_error; the worker no longer swallows exceptions.
- AUD-036: Python + Go queues store admission-time-encoded bytes.
- AUD-037: Python options validated pre-thread; open/closing/closed
  states; TimeoutError on incomplete close; post-close log() raises.
- AUD-038: Go queue byte-bounded (8 MiB); flushLogs leaves the prefix
  queued until its request succeeds; failures reported via OnError.
- AUD-039 (contained): 10s per-request deadline in postRaw even for
  timeout-free custom clients. Context-aware exception/close APIs remain
  deferred design work.
- AUD-040: declared-to-result coverage bijection; undeclared results and
  negative counts rejected.
- AUD-041: strict shared row decoder (UseNumber, trailing reject,
  nonempty); numeric lexemes exact.
- AUD-044: restore refuses a nonempty target before writing — isolated
  restore is now the enforced default (merge mode is future work).
- AUD-045: archive entries 0600.
- AUD-046: v2 base64url-injective source-map keys (legacy keys still
  readable; prune matches both encodings per key, no raw glob over the
  release name).
- AUD-047: covering-segment selection (greatest generated column <=
  target); generated-only segments unmap their region; invalid source
  indices are unmapped, not nominal.
- AUD-048: KV read failures are errors, not absent maps; 8 MiB parse
  budget + version check; per-request map cache with memoized failures.
- AUD-051: Verify keyset-pages through a captured watermark in 500-row
  batches.
- AUD-052 (contained): failed audit append drops the cached head so the
  next Record re-derives seq/prev-hash from storage. Durable intent
  reconciliation stays deferred with F47-class work.
- AUD-053: audit middleware records on a detached 2s context and logs
  failures.
- AUD-054 (contained): survey create/activate audited again; only the
  public POST /surveys/respond excluded (exact match). Site attribution
  from downstream handlers remains open (producer migration).
- AUD-056 (partial): CI race-detector gate for the concurrency-heavy
  packages, tracker contract job (node --test over the real script),
  sdk-go under -race. Required pinned-Nucleus fixture and the embedded-UI
  freshness gate remain deferred (F49/AUD-055).

Deferred, standing round-1 items restated by this audit (unchanged
rationales below): AUD-001 = F02, AUD-011 = F12/F19, AUD-013 = F16,
AUD-029 = F37, AUD-042 = F45 (app half), AUD-043 = F45 (upstream half),
AUD-049 = F46, AUD-050 = F47, AUD-055 = F49. (AUD-004/AUD-006 closed
2026-09-18 with F03/F05 — f631c81.)

New deferrals from this round:

- AUD-008 - P2 - Fixed 2026-09-18: normal access JWTs are REJECTED in
  query strings everywhere (the old `?token=` fallback is gone, with a
  pointing error message). EventSource/download consumers mint a
  short-lived single-purpose stream ticket: `POST /api/v1/auth/stream-ticket`
  (JWT-header auth) returns a 2-minute token bound to ONE route prefix
  (aud "observe-stream" + route claim). The middleware accepts tickets only
  as `?ticket=` on their bound prefix, rejects them as bearer headers, and
  applies the standard token_version revocation check to ticket use (a
  revoked session's tickets die with it). UI consumers switched (logs live
  tail re-mints on EventSource reconnect instead of retrying a dead
  credential forever; dashboard CSV export mints per click). Verified live:
  bound route 200 / non-bound route 401 / ticket-as-header 401 / normal
  JWT in query 401 / invalid route mint 400, plus the middleware unit
  suite. Share-token (`share_token=`) machine reads are a separate,
  designed mechanism and unchanged.
- AUD-017 - Low - Open (hardening): WAL final-component symlink refusal
  and an exclusive writer lock need O_NOFOLLOW/flock build-tagged files;
  local deployment hardening, not remotely reachable.
- AUD-054 (site half) - P2 - Open: audit events default site "default"
  because the outer middleware cannot see downstream-bound context; needs
  the route-level producer migration sketched in the report.
- AUD-056 (remainder) - P2 - Closed 2026-09-18 for its requested scope:
  the `nucleus-integration` CI job runs the full suite against a pinned
  published engine image (see the engine-selection rationale in ci.yml and
  the upstream notes below), fresh per run, serially (`-p 1`, the known
  Migrate TOCTOU), after a migration boot; the e2e job boots the real
  binary + engine + demo seed and runs the Playwright suites. Extended
  2026-09-18 (later still): core.spec.ts joins smoke.spec.ts in CI —
  dashboard stat cards render against the live API, replay transport
  controls work (play/pause toggle, scrub seeks), and the audit view
  renders the trail; one API login per worker (the server's per-IP login
  rate limit trips when five specs each drive the form). Remaining future
  work (not audit blockers): the fuller 27-spec e2e suite is still
  local-only, and the fixture image carries the two engine defects
  recorded below (both resolved in the tree; see the upstream section).

Upstream (2026-09-18, from the trust-close session; both logged in
Tyler's `Teploy/_internal/UPSTREAM_BUGS.md` with standalone reproducers;
no Neutron/Nucleus edits made from this session):

- Fresh-install migration failure: engines built from the CURRENT Neutron
  tree AND from this repo's pinned submodule fail the migration ladder on
  an empty database at 027 — a table renamed earlier in a multi-statement
  script is invisible to the script's later statements (the runner sends
  whole files as one Exec), and the engine's error text is double-wrapped.
  The published v0.1.5 image fails one step later (028). The v0.1.8 image
  applies the whole 001-041 ladder — which is why the CI fixture pins it
  and why nucleustest's documented scratch-engine invocation was updated
  to v0.1.8. RESOLVED UPSTREAM 2026-09-18 (`6286531a`, same-transaction
  rename visibility on the disk stack), verified live from this session:
  a repo-built engine of the current tree passes the full ladder
  (schema.Apply on an empty database reaches the end). The CI fixture
  stays on the published image for reproducibility; nucleustest's comment
  now records that repo-built engines work again.
- Intermittent committed-upsert loss (v0.1.8 image, accumulated data):
  a same-key ReplacingMergeTree insert inside a multi-table transaction
  (the exact replay_sessions upsert shape since 039) commits successfully
  but never becomes visible, roughly 1-in-3 once prior rows accumulate.
  Reproduced with pure SQL (no observe code). This makes the pre-existing
  F20 metadata test flaky on v0.1.8; the F12/F19 idempotency proofs are
  unaffected. If the new CI job flakes, this is the first suspect.
  RESOLVED UPSTREAM 2026-09-18 (recorded in the engine tree's docs commit
  `952a446b` alongside the rename fix); the live suite in this session ran
  the replay idempotency paths green against the repo-built engine.

Upstream (2026-09-18, from the backup/SDK close session — three NEW
reports, all lease-scope findings hit while verifying F45 against a live
repo-built engine; logged in
`Teploy/_internal/UPSTREAM_BUGS.md` with standalone reproducers; no
Neutron/Nucleus edits made from this session):

- Lease gate bypass for KV writes: `SELECT KV_SET/SADD/ZADD/DEL(...)`
  from another session commits straight through a held ACQUIRE SNAPSHOT
  LEASE (DML waits; KV scalar functions do not), and the holder's own KV
  reads are not snapshot-pinned — mid-lease the holder sees another
  session's committed KV writes immediately. The lease module's own scope
  note carves out non-executor writes, so this is a documented limitation
  rather than a pure defect, but it breaks the dump boundary F45 needed.
  Observe workaround (internal/backup/kvsrcmap.go): the KV section is
  dumped under a convergence proof — two deep-equal consecutive namespace
  reads plus a closing relist — and a churning namespace fails the dump
  loudly (proven by TestDump_KVSrcmapChurnFailsLoudlyThenRecovers).
- KV_KEYS cannot enumerate collection keys: `KvStore::keys` iterates only
  the string shards; sets/zsets (lists/hashes/etc.) live in the
  collections store and are invisible to KV_KEYS regardless of how they
  were created. Observe workaround: the srcmap release indexes are
  reconstructed from site ids derived off the listed blob keys (the
  namespace's key names are deterministic per site); residual hole for
  orphaned indexes of blob-less sites documented in kvsrcmap.go. Restore
  verifies per key by type instead of by relisting.
- Holder sees in-flight uncommitted writes (dirty reads under the lease):
  a statement already past the writer gate when the lease is acquired
  stays visible to the holder BEFORE its commit and vanishes if that
  transaction rolls back — the lease's "MVCC snapshot, stable across
  statements" promise is not delivered; visibility is live-with-a-commit-
  gate. Consequence: a dump can archive a row its writer later rolls
  back. No observe-side workaround is possible (commit state is not
  visible to the reader); the consistency proof tolerates exactly one
  straddling unit (TestDump_LeaseConsistentMomentUnderConcurrentWrites)
  and a canary test pins the shape for removal when upstream fixes it.

Earlier standing upstream item: F45's snapshot-boundary primitive
(2026-09-17 entry) — CLOSED 2026-09-18: the primitive landed in the
tree (see the F45 entry above).

Upstream update (2026-09-18, close-out session): the three lease-scope
reports above are RESOLVED UPSTREAM — Neutron `4c7c4367` (lease-scope
fixes) plus `6d7c3ffa` (MVCC GC tail compaction), verified live from this
session against a freshly built repo-based engine:

- KV-write bypass / unpinned holder reads: the holder's KV reads are now
  snapshot-pinned, so a dump taken under active KV churn converges by
  construction. The KV-scalar writes themselves still commit through a
  held lease (the write-side half of the gap is unchanged;
  TestLease_KVScalarWritesBypassTheGate still pins it), which is now
  harmless to the dump boundary. The convergence proof in kvsrcmap.go is
  REDUNDANT with the pin but harmless — it runs as a cheap invariant;
  simplifying it out is follow-up work, recorded here rather than slipped
  into this session. The churn test was reconciled to the fixed shape
  (TestDump_KVSrcmapChurnConvergesUnderPinnedReads: churning dump
  SUCCEEDS and declares its kv section).
- Dirty reads under the lease: ACQUIRE now refuses while another
  session's writer transaction is in flight ("timed out waiting for N
  in-flight writer transaction(s)"), delivering the promised isolation by
  exclusion. The canary became the contract test
  TestLease_AcquireExcludesInFlightWriters (acquire under a parked writer
  fails naming the in-flight writer; after the writer resolves, acquire
  succeeds and sees exactly the committed state). The straddler exemption
  in TestDump_LeaseConsistentMomentUnderConcurrentWrites is likewise now
  redundant (a straddling unit can no longer be archived) and its removal
  rides the same kvsrcmap simplification follow-up.
- KV_KEYS collection enumeration: NOT part of the fixed set — the
  reconstruct-from-blob-keys workaround and its orphaned-index residual
  hole stand unchanged (see kvsrcmap.go).

Closure notes appended to `Teploy/_internal/UPSTREAM_BUGS.md`. No
Neutron/Nucleus edits were made from this session; the canary
reconciliation is observe-side test code only.

## 2026-09-19 reported default-site selection — fixed

The filter provider wrote its bootstrap selection into URL/storage before
checking for a prior selection, so initial site discovery never ran. Capture
initial intent before effects, defer persistence until discovery completes,
and prefer a configured site over the bootstrap default. Explicit URL and
remembered choices (including default) still win. Default Site remains a
valid fallback; no stored telemetry or site records are removed.

Validation: Go suite (DB-dependent cases require Nucleus), UI unit suite,
production UI rebuild, four Chromium regressions covering fresh selection,
URL precedence, remembered selection, and bootstrap-only installs.

## 2026-09-21 OTLP response conformance — fixed

All three OTLP transport boundaries (/v1/traces, /v1/metrics, /v1/logs) now
answer with the official OTLP/HTTP response contract instead of custom JSON.
Responses follow the request's wire format: application/x-protobuf requests
get Content-Type application/x-protobuf + proto-encoded
Export*ServiceResponse; application/json requests get protobuf-JSON (int64
as string — the official mapping). Full success is the zero-value message
(empty proto body / "{}"); logs partial rejection carries
ExportLogsPartialSuccess{rejectedLogRecords, errorMessage:""}. Storage
failure is 503 + Retry-After: 5 on all three signals (the logs audit-F13
precedent; tracing/metrics previously 500'd, which OTLP exporters treat as
non-retryable and drop). Unknown/unparseable content types are 415 naming
the received type (previously any non-proto prefix silently took the JSON
decoder — a text/plain body 400'd as "invalid JSON"); media-type parameters
(;charset=) are now tolerated via proper parsing. An oversized decompressed
body is 413 (previously silent LimitReader truncation ended as a misleading
400), and the chain's neutron.BodyLimit raw-cap error is translated to 413
the same way. Request decoding is unchanged — the hand-rolled JSON decoders
stay (OTLP/JSON hex ids cannot be parsed by protojson); only responses
changed encoding. Handler seams: one narrow per-package interface over the
existing ingest method (traceIngester/metricIngester/logIngester), concrete
services unchanged; constructors keep accepting the concrete types.

Evidence: conformance suites in internal/tracing/otlp_http_test.go,
internal/metrics/otlp_http_test.go, internal/logs/otlp_http_test.go — real
serialized requests (proto.Marshal of hand-built Export*ServiceRequest, plus
the JSON shapes) through ServeHTTP with the site ID injected via the real
ingest.WithSiteID helper, through the real gzip path and the real
neutron.BodyLimit chain wrapper; each response decoded with the official
type (proto/protojson) and the stub-verified decoded record count asserted.
TDD: suites written first and failing against the old handlers (8 failing
per signal on content type, official decode, 503, 415, 413), then
implementation, then green; one mutation (encoder selection swapped in
tracing) failed both full-success tests naming the seam, then reverted.
e2e/tests/metrics.spec.ts updated to the official ingest shape (200 +
application/json + no partialSuccess; point counts verified via the
per-region query filters). Not run in this session: the three
Nucleus-gated round-trip tests (TestOTLP*RoundTrip*) and the Playwright
suite — no Nucleus fixture / running server available; gated tests skip via
nucleustest.DSN by design. Real-exporter/Collector diagnostics inspection
and unsupported metric shapes remain programme O02 work; durable processing
remains O01.

## 2026-09-21 O03 pre-edit obligations locked — identity model ADR + oracle fixtures

Programme workstream O03 ("One explicit identity and session model")
requires expected answers locked BEFORE any identity code changes. Done,
with NO production identity code changed:

- docs/IDENTITY_MODEL_ADR.md — the entity model (anonymous visitor
  ESTIMATE — explicitly an estimate, not people; persistent anonymous
  client ID as a target entity; identified person; visit/session naming;
  replay session; device-as-attribute), the query-visible entity per
  surface (funnel/retention/stats group on session_id = the monthly
  estimate; persons groups on distinct_id), identify/alias/merge/logout
  semantics targets, salt persistence + rotation policy (rotation opens a
  salt era: historical rows untouched/versioned, new rows use the new
  era, cross-era queries report mixed coverage), event-time vs
  ingestion-time (current code is ingestion-time everywhere — the wire
  protocol has no client timestamp; the model REQUIRES event-time), and
  the recommended default per the programme decision table (anonymous
  and identified both supported explicitly; query entity visible).
- internal/session/reference_test.go — the executable regression oracle
  against the real derivation functions for the five mandatory
  scenarios: (a) anonymous→login→logout under one browser — login/
  logout changes nothing about session/visit derivation; person exists
  only on identified events (visitors=1, sessions=2, persons=1);
  (b) two people behind one NAT — different UAs split, IDENTICAL UAs
  merge into one estimate (the pinned limitation; UA enters the
  fingerprint byte-exact, case-sensitive); (c) one person two devices —
  distinct_id unifies the person, session surfaces double-count
  (visitors=2, sessions=2, persons=1); (d) month boundary — the UTC
  month key is in the hash preimage, so the same visitor splits into two
  estimates across a boundary (pinned as the documented anonymous-
  estimate limitation, NOT correct person identity); (e) delayed
  delivery — no event-time field exists; a late event lands in the
  ingestion-hour visit, ingestion-month estimate, and is stored with the
  ingestion timestamp. Plus TestReference_SaltEras: fixed salt = stable
  across restarts (derivation is stateless); global-salt rotation
  re-keys session_id/visit_id but NOT distinct_id on site-backed
  installs (per-site DB salt), while the unknown-site fallback (global
  salt as HMAC key) DOES re-key persons. Golden literal + a
  month-key-equivalence proof let cross-month rows run through the
  documented formula while remaining chained to production ID().
- Era rule recorded in both files: any future behavior change (O04+)
  bumps an era and updates the tables consciously; history is never
  rewritten.

Validation: the eight new storage-free tests in internal/session only
(`go test ./internal/session/ -run 'TestReference_|TestReference_SaltEras'`,
all pass) and `go vet ./internal/session/` (clean). No Nucleus-gated
suite, no containers, per the shared-fixture constraint. Residual O03
scope (next slices): the model implementation itself (persistent
anonymous client ID, era stamping, event-time acceptance), alias/merge
resolution, person-level funnel/retention modes, UI entity labeling.

## 2026-09-21 OPEN DEFECT — serial suite fails intermittently against live Nucleus v1.1.1 (moving target)

Reproducible locally (podman machine, arm64, Nucleus v1.1.1, migrations
booted, `OBSERVE_NUCLEUS_URL=... go test -p 1 -count=1 ./...`): one
package fails per full run and the failing package MOVES between runs
(observed: internal/incidents TestInRangeCollapsesVersions +
internal/sso TestEnableWritesOneRowAndListResolvesLatest together;
later bench; later cmd/observe). Every failure passes standalone on the
same store immediately after, and a subset run excluding the previously
failing packages shifts the failure elsewhere. All 147 storage-gated
tests otherwise pass against v1.1.1 (down from 147 skips to 2). The
v0.1.8 (amd64-emulated) subset runs clean — CI's full-suite job pins
v0.1.8, so CI cannot see this. v0.1.8's arm64 image is broken outright
(GLIBC_2.38 not found) — Apple Silicon contributors get silent skips.

Classification pending (next slice): sustained-serial-load instability
on v1.1.1 — engine-side (→ Teploy/_internal/UPSTREAM_BUGS.md with a
minimal reproducer once the common assertion is isolated) vs
order-unsafe Observe tests. Not blocking committed slices (all pass
within their runs and standalone). Do not claim the v1.1.1 full-suite
green until this is closed; CI needs a v1.1.1 arm64 job either way
(see _internal/X01_COMPATIBILITY_MANIFEST_2026-09-21.md).

**RESOLVED 2026-09-22 (supersedes the entry above; classification
settled as OURS, not an engine defect).** Root cause: Observe's own
version-tie ambiguity. Every version-rewriting write stamped `version`
(or its updated_at-as-version equivalent) from
`time.Now().UTC().UnixMilli()`, and every latest-row read resolves via
`argMax(col, version) ... GROUP BY key` (internal/query/replacing.go and
the incidents/mcp/exports/aiquery argMax-or-ORDER-DESC variants). Two
writes to the same key inside one millisecond produce TIED versions;
argMax then resolves the tie arbitrarily — a just-enabled SSO config
lists disabled, a revoked MCP token surfaces, a closed incident reads
ongoing, a survey flips inactive. Native arm64 + Nucleus v1.1.1 runs
ops sub-millisecond, so tight test sequences collided routinely; slow
and emulated environments never collided, which is why CI (v0.1.8,
amd64-emulated) could not see it and why the failing package MOVED.
Engine behavior on tied argMax versions is unspecified-but-acceptable —
newest-wins is only promised for STRICTLY greater versions, so the
defect lived in our write stamps, not in Nucleus. No upstream report is
warranted.

Fix: strictly-monotonic versions per key at 18 write sites (working
tree at the time of this entry; see the per-file
`GREATEST(CAST($now AS BIGINT), version + 1)` stamps and the two
Go-side max(now, prior+1) stamps):

- INSERT..SELECT-from-latest, version := GREATEST(now, version + 1)
  (16 statements): sso Enable; surveys Activate + Close; flags Toggle;
  platform DeleteRule + Delete (webhooks); integrations Delete;
  logs/pipelines Delete; reports Delete + markSent; errors bumpIssue +
  UpdateStatus; experiments Start + Stop.
- updated_at-as-version, same GREATEST stamp: incidents Close and
  jobs/exports recordRun (both keep their load-bearing ORDER BY DESC
  LIMIT 1).
- Go-side max(now, prior+1) on VALUES-form writes: mcp TokenStore
  (prior carried from the collapsed read) and aiquery writeSetting
  (prior read first).

First inserts keep version = now — safe because every rewriting write
now reads the latest version and bumps past it, which also protects the
same-ms create-then-rewrite burst. Verified already-monotonic and left
alone: monitoring + dashboards (R19 stamps), principals (nextVersion),
replays upsertSession (039 stamp), cohorts Update/Delete (Go-side
force), rollups + goals + boards + views (delete-then-insert or hard
delete). Sites examined and confirmed NOT tie-exposed: share_links and
api_keys (plain tables with real UPDATEs), audit_events (sequence
chain, single writer), service_stats/service_dependencies and
click_heatmaps (no argMax consumer; raw spans/ SUM reads are the source
of truth), and the append-only tables (llm_traces, feedback, logs,
events, spans, exposures/conversions, results/checkins, deliveries,
replay children/ledger). `version` is never interpreted as wall-clock
time anywhere (all DTO fields are `json:"-"`; ordering is by created_at;
payload timestamps like last_sent/started_at/ended_at deliberately
remain wall-clock, only the version column went monotonic), so
monotonic-but-occasionally-now+1 changes no observable semantics.

Evidence: deterministic mechanism tests (future-seeded prior version —
the same GREATEST arm, zero timing luck) + tight same-ms loop
regressions (the flake's exact shape, no sleeps) in internal/sso,
internal/incidents, internal/mcp, internal/surveys, internal/platform,
internal/flags, internal/experiments, internal/errors, plus an
engine-level expression pin in internal/query (version_bump_test.go).
Red demonstrated pre-fix on sso (tie at 1790108686374 ==
1790108686374), incidents, surveys, and mcp's deterministic arm; green
post-fix. Gates: go vet ./... clean; touched packages green serially
and under -race against live Nucleus v1.1.1; the four worst packages
(sso, incidents, mcp, surveys) 20/20 full-suite loop runs green, other
fixed packages 5/5. The moving serial-suite failures close with this
entry. Remaining honest caveats, unchanged: Nucleus v1.1.1 arm64 still
lacks CI coverage (X01 item) and v0.1.8's arm64 image remains broken.

## 2026-09-22 O01 pre-implementation contract — durable-ingest inventory + ADR + oracle

Programme workstream O01 ("durable acceptance and idempotent processing
for every signal", P0) locked its expected answers BEFORE any ingest
code changes, in the O03 ADR+oracle pattern. NO production ingest
behavior changed; the one production-adjacent edit is a README
truth-labeling fix (below). Audited tree `4697beb` (the checked-out
branch tip; the handoff's `fd2986c` is an unbranched amended variant of
the same fix whose tree additionally carries a `tmp_repro/main.go`
scratch file and a `data/audit.key` blob — neither is on the branch,
and the dangling commit should never be pushed as-is).

Deliverables:

- **ADR:** `docs/O01_DURABLE_INGEST_ADR.md` — per-signal
  acknowledgment/commit diagrams (mermaid), the honest CURRENT
  guarantees table (hop-by-hop: memory-only / WAL-with-periodic-sync /
  synchronous SQL), the fault-model matrix (crash after ACK, crash
  apply-before-checkpoint, lost response, concurrent duplicate, storage
  unavailable, full disk, corrupt/truncated tail), and the DESTINATION
  contract per the programme default: bounded group commit before
  acknowledgment for durable mode, disk-budget admission refusal instead
  of deleting uncheckpointed segments, explicit lossy mode with visible
  counters, count/byte/disk quota design points, poison-record
  quarantine + replay horizon, the finite dedupe-retention-window
  statement (24 h events horizon; `replay_batches` ledger currently
  UNBOUNDED — needs an explicit policy), the error-inbox design (R14's
  durable half, replay-ledger pattern), the derived-work outbox
  (TO-020/R22-durable class), and the per-signal counter taxonomy
  (accepted/rejected/refused/quarantined/applied/pending + the
  dropped-post-ack counter that exists nowhere today).
- **Oracle:** `internal/ingest/o01_pin_test.go` (3 storage-free tests)
  pins the WAL periodic-sync loss window (an AppendBatch success — the
  basis of the HTTP 200 — leaves bytes in the 64 KiB userspace bufio,
  recoverable only after the 500 ms periodic fsync; crash-equivalent
  restart then replays them), and the buffer-level ack ordering (200
  sent before any storage hop). `internal/errors/o01_pin_test.go`
  (Nucleus-gated) pins the errors path: ack is memory-only AND a flush
  failure DROPS the acked record (budget released, nothing requeued).
  Each test names the destination-contract line it guards; the slices
  must flip them deliberately. Already-pinned semantics verified, not
  duplicated: high-water breach drop, torn-tail repair, corrupt-frame
  refusal, checkpoint bounds/monotonicity, replay/flush dedupe, replay
  batch ledger (409 on digest conflict).
- **README truth-labeling:** "Ingest is WAL-backed" overclaimed a
  durable mirror — now names the periodic-sync window and the
  high-water's lossy default, cites the ADR.

Inventory findings — every place a success response precedes durability
(ADR §1/§3 for citations):

1. **Analytics events:** 200 OK after memory admission + an UNSYNCED
   WAL buffer write; up to 500 ms of acked events lost on hard crash
   (pinned). Under disk pressure the high-water DELETES UNCHECKPOINTED
   segments to keep admitting — an availability-over-durability DEFAULT
   without an explicit lossy opt-in (counted, but the programme contract
   says durable mode must refuse instead).
2. **Errors:** 200 OK after a memory-only Push; storage failure at flush
   drops the acked record (pinned); no producer identity, no inbox —
   R14's durable half, designed in ADR §5.6.
3. **OTLP logs/traces/metrics:** 200 comes after synchronous commit
   (honest), BUT the chunked-autocommit + 503-retry shape duplicates the
   committed prefix when an exporter retries (no signal identity — the
   documented O02 limit). Traces additionally schedule rollups +
   detectors in a detached post-response goroutine with NO outbox:
   committed spans can silently miss their derived work forever
   (TO-020 class).
4. **Replays (v2):** the reference durable shape — ledger + digest +
   deterministic children in ONE tx, ack after commit, 409 on
   conflicting batch reuse. Residual: `replay_batches` has NO retention
   policy (unbounded dedupe memory) and post-commit heatmaps are
   best-effort (TO-020).
5. **Corrupt WAL frame at startup** = replay error → AttachQueue fails
   → process silently degrades to memory-only analytics unless
   OBSERVE_REQUIRE_WAL — a poison record kills durability for the whole
   signal instead of being quarantined (ADR §5.9).
6. **Webhook deliveries:** in-memory queue (R22 contained) — restart
   drops undelivered alerts; rides the derived-work outbox slice.

Implementation slices this unblocks, in order (ADR §6): (1) events
group commit + refusal high-water + explicit lossy mode; (2) error
inbox + durable error path (closes R14 durable half); (3) derived-work
outbox (closes TO-020's class + R22 durable half); (4) quarantine +
healthz counter block; (5) ledger retention policies; (6) OTLP retry-
duplicate mitigation (post-O02, only if measurably distorting). The Dash
admission-write replay note from the implementation handoff is recorded
in ADR §5.11: auto-replaying queued records changes a safety contract —
resolve explicitly before restart-resume; Observe's WAL auto-replay is
dedupe-guarded by design, but the pattern must not be exported to
admission-write queues unguarded.

Validation this session: `go vet ./internal/ingest/ ./internal/errors/`
clean; both packages green with `-count=1` and `-race` against the
shared Nucleus v1.1.1 fixture (`OBSERVE_NUCLEUS_URL`), tests
`TestO01_*` (4 new, all passing; the Nucleus-gated one self-skips
without the fixture). Full suite deliberately NOT run (shared-fixture
constraint); `gofmt` note: `internal/ingest/queue.go` is unformatted at
HEAD — pre-existing, untouched by this slice.

## 2026-09-22 vendor-vs-pin drift resolution — renamed neutron module, pin-parity vendor, required parity gate

Finding (orchestrator-verified, resolved this session at `231fa1f`):
`go.mod` replaced `github.com/neutron-dev/neutron-go` with the live
workspace `../../Neutron/go` (then UNPUSHED `75819324`, dirty tree), while
`vendor/github.com/neutron-dev/neutron-go` was generated from a
pre-rename workspace snapshot — 7 files differed from the submodule pin
(`5b5d0a3`) and `nucleus/retry.go` was vendored but absent from it. The
shipped build compiled code that matched neither the pin nor the reviewed
workspace. Upstream then renamed the module: at origin/main `e5c6e9fe`
(PUSHED, ancestor of workspace HEAD, contains `retry.go`) the module is
`github.com/neutron-build/neutron/go`.

Resolution (uncommitted, this session):

- Import path rewrite `github.com/neutron-dev/neutron-go` →
  `github.com/neutron-build/neutron/go` across 162 `.go` files plus
  `go.mod`, `.github/workflows/ci.yml`, `AGENTS.md`, `CLAUDE.md`
  (166 files total; `_internal/` audit history and the gitignored `observe`
  binary deliberately untouched).
- vendor/ regenerated from the PIN TREE (`git worktree` of `e5c6e9fe`
  at `/tmp/neutron-pin-worktree`, replace pointed there for
  `go mod vendor` only), then the standing replace restored to
  `../../Neutron/go`. Regeneration procedure documented as a comment in
  `go.mod` (worktree the pin → replace → vendor → restore replace →
  align the two `# ... =>` annotation lines in `vendor/modules.txt`,
  which record the generation-time replace target and otherwise break
  `-mod=vendor` consistency → re-pin the submodule). Old
  `vendor/github.com/neutron-dev/` removed.
- Submodule `Neutron/` re-pinned `5b5d0a3` → `e5c6e9fe` (records the
  pin without touching upstream; workspace at `75819324` left alone).
- CI `vendor-pin-parity` job rewritten: was a WRONG whole-tree
  `diff -r` (the pin legitimately contains packages vendor/ doesn't
  import — README, examples, cmd — which would false-fail). Now enforces
  the correct invariant: every file under
  `vendor/github.com/neutron-build/neutron/go` byte-identical to the
  same path under the `Neutron/` submodule, vendored files absent from
  the pin are drift (VENDOR-ONLY/CONTENT-DIFF), LICENSE exempt. REQUIRED
  (no continue-on-error) because local parity passes with 0 diffs.

Gates: `go build ./...` green with the new vendor; `go vet ./...` clean;
parity 0 diffs; old vendor path gone. Full serial suite
(`OBSERVE_NUCLEUS_URL` fixture, `-p 1 -count=1`): 43 packages ok,
`internal/auth` FAIL — see the behavior-difference finding below; NOT
adapted, awaiting an owner decision.

Behavior difference, old vendored snapshot vs pin (REPORTED, not papered
over): upstream `086e0253` (audit GO-14..GO-23, between the old pin and
`e5c6e9fe`) added a strict HS256 policy — `neutronauth.GenerateToken`/
`ParseToken` now refuse secrets shorter than 32 bytes
(`jwtMinSecretLen`). Six `internal/auth` tests
(TestJWTAuthMiddleware_RevokedTokenRejected,
TestJWTAuthMiddleware_StreamTicketContract,
TestF03Gate_CreateLoginPromoteOldTokenInvalid,
TestF05OIDCSessionsRevocableAndIssuerScoped,
TestF05Pre040OIDCTokenShapeRejected,
TestTO003_OIDCRoleDowngradeRetiresOldJWT) mint through the shared helper
`newTestService` (`internal/auth/apikeys_test.go:55`) which passes the
11-byte `"test-secret"` — they passed against the old vendored snapshot
only because that snapshot predates the hardening. Production exposure
of the same policy shift: `internal/config/config.go:162` still
validates `OBSERVE_JWT_SECRET` at >=16 bytes, so a configured 16–31-byte
secret that passes config validation will now fail at mint time. The
Observe-side decisions (lengthen the test secret vs raise the config
floor to 32) are deliberately left open here per the stop-and-report
rule; the CI integration jobs that run this suite against the fixture
will fail on these six tests until it is decided.

Residuals:

- Workspace Neutron commits after `e5c6e9fe` (through `75819324`) are
  NOT included in vendor/ or the pin until a future re-pin; the
  standing replace pointing at the workspace remains build-inert while
  vendor/ is present (it only matters for regeneration).
- The regeneration procedure depends on a `git worktree` of the pin
  existing at a temp path; if the pin SHA is absent locally the
  submodule remote must be fetched first.

## 2026-09-22 O08 correctness slice — flag evaluation: valid false vs unavailable vs invalid

Programme O08 (P0): "Distinguish a valid false evaluation from
unavailable configuration... Validate targeting/variants at write and
read boundaries; invalid stored JSON must not silently remove targeting
restrictions." Two source-confirmed defects, both fixed in this slice
(working tree at `ef52aee` + this change, uncommitted):

- Defect 1 (conflation): `internal/flags/flags.go` Evaluate read the
  config with `if err != nil || len(rows) == 0 { return
  &EvaluationResult{Enabled:false}, nil }` — a DATABASE READ FAILURE and
  an absent flag produced the identical silent false. No log, no
  response difference; the handler's 500 branch (cmd/observe) was dead
  code for storage failures because Evaluate never returned an error.
- Defect 2 (targeting hole): targeting JSON was parsed per evaluation
  under `if err := json.Unmarshal(...); err == nil && len(rules) > 0` —
  on parse failure the whole targeting block was SKIPPED, so invalid
  stored rules made a flag evaluable by everyone. Same class on the
  variants path (multivariate parse errors silently dropped variant
  selection). Recon correction: the JSONB column already refuses
  syntactically-broken JSON at the store level (opaque 500), so the real
  storable hole is VALID JSON of the wrong shape (an unarrayed rule
  object) and semantically invalid rulesets (unknown operator, missing
  value) — exactly what the write boundary now rejects.

Three-condition semantics (carried additively on every
`POST /api/v1/flags/evaluate` response as `reason` + `detail`;
`enabled`/`variant` unchanged, legacy decoders unaffected):

| condition   | reason        | enabled | detail                    | server side                |
|-------------|---------------|---------|---------------------------|----------------------------|
| real decision from valid config | `evaluated` | the decision (false AND true both representable) | "flag disabled" / "rollout" / "targeting" / "flag not found" | eval recorded only on the true path (unchanged) |
| config read failed | `unavailable` | false (fail-safe default) | "flags config read failed: {deadline\|canceled\|storage}" | full error LOGGED + `config_unavailable_total` counter |
| stored config failed validation | `invalid` | false (fail-safe default, evaluation REFUSED — never unrestricted) | names the part + the validation error (bounded 200 chars) | quarantined: `invalid_config_total` + `invalid_config_distinct` counters, first occurrence per flag+part logged |

Fail-safe default (documented per-flag contract, flags.go Evaluate doc):
`unavailable` and `invalid` both answer Enabled=false. Flags gate
feature exposure and the create-path default is disabled, so neither an
outage nor corrupt config may widen exposure. A per-flag fail-OPEN
override (kill-switch pattern) is an O08 residual below.

Boundaries: WRITE — Create validates targeting (JSON array of rules;
non-empty attribute; operator in eq/neq/in/not_in/contains; value
present) and variants (array; non-empty unique keys; rollout_pct
0..100) BEFORE storing; rejections return as `*flags.ValidationError`
which createFlagHandler maps to 400 naming the error (previously shape
errors stored silently and only syntactic breakage surfaced as a 500
from the JSONB column). READ — Evaluate validates BEFORE the enabled
short-circuit (operators learn their config is corrupt without
enabling the flag first); invalid targeting or variants quarantine the
flag. Toggle copies rules verbatim (introduces no new JSON) and is
untouched. Quarantine counters surface at `/healthz` under `flags`
(additive). Consumers: evaluate response additive only (ui
flags.ts decodes `{enabled, variant?}` — extra fields ignored);
dashboard List and MCP ListFlags shapes unchanged.

Evidence (TDD red first, both defects demonstrated against original
behavior with only a behavior-neutral fetch-seam extraction added):
`internal/flags/o08_test.go` — red run showed ReadFailure tests failing
(reason "" not "unavailable"; no error surfaced), Create storing the
unarrayed ruleset, the corrupt-row fixture evaluating as a decision;
post-fix 16/16 green incl. live Nucleus (absent/disabled/rollout/
targeting-hit/miss all reason "evaluated" with both false and true
asserted; corrupt-row repair resumes evaluation — quarantine is
per-read, not sticky). Mutations both ways: restoring
skip-on-parse-error fails TestO08_InvalidStoredTargeting...,
TestO08_DisabledFlagWithInvalid... and TestO08_LegacyCorruptRow...;
restoring error-as-absent fails both TestO08_ReadFailure tests.
Gates: `go vet ./...` clean; `internal/flags` + `cmd/observe` green
under `-race` against the fixture; full serial suite
(`OBSERVE_NUCLEUS_URL`, `-p 1 -count=1 ./...`) 45 packages ok, 0
failures.

O08 residuals (recorded, out of this slice's scope):
- Versioned rules: targeting/variants are rewritten as verbatim strings
  on version-rewriting writes; no schema/version stamp for rule
  changes themselves.
- Bounded-version hashing / SDK-agreement: hashUser (sha256 first two
  bytes mod 100) has no version negotiation with any client-side
  evaluation; a future local-eval SDK must agree on bucketing.
- Kill switch / per-flag fail-open default: unavailable+invalid answer
  false platform-wide; a flag whose safe state is ON needs a stored
  per-flag default plus an SDK contract to express it.
- Exposure dedup: flag_evaluations rows are appended per enabled
  evaluation with no per-user dedupe window.
- Local (client-side) evaluation: none exists; all evaluation is
  server-side through the public endpoint.

## 2026-09-22 O04 slice 1 — funnel/retention entity + window/order semantics (pinned)

Programme O04 (P0): "Funnels need selectable entity, sequence/order,
conversion window, exclusions, repeated steps and property attribution;
timestamp ties need deterministic handling. Retention must define
first-seen history, cohort entry event, return event, period/timezone
and incomplete periods." Working tree at `06ccf1e` + this change,
uncommitted. Oracle-first per the O03 rule: the expected-answer tables
were extended BEFORE the implementation, and the era was NOT bumped
(no identity derivation changed — the queries label what they already
grouped and add new grouping modes).

Deliverables:

- **Entity parameter** (funnel `/api/v1/stats/funnel` +
  `/funnel/breakdown`, retention `/api/v1/stats/retention`):
  `entity=visit|person|visitor-estimate` (O03 ADR vocabulary,
  verbatim). Default "" = visitor-estimate = the pre-O04 grouping,
  now honestly LABELED. Response surfaces name the entity additively
  (per-row `entity` + `entity_limitation` fields on FunnelResult /
  FunnelBreakdownResult / RetentionCohort — the arrays keep their
  shape, so existing UI callers decode unchanged). Unknown values are
  rejected (400 via neutron.ErrBadRequest), never silently degraded.
  Person mode groups identified events only (distinct_id '' excluded);
  visit mode groups the clock-hour bucket; visitor-estimate keeps
  session_id.
- **Pinned funnel semantics** (`internal/query/funnel.go` doc
  comments + tests): ordering by (timestamp, event_id) ASC — a total
  order, event_id unique per site — replacing the old unstable
  sort-on-timestamp-only (tie order was engine-arrival order,
  unspecified); greedy earliest-chain progression, each step a distinct
  strictly-later event (repeated steps re-fire; conversion keyed on
  first progression); bounded conversion window
  (`conversion_window_ms`, measured from the FIRST step-0 event,
  edge ts == e0+W INCLUSIVE, default 0 = query range only); exclusion
  steps (`exclusions`) — the first exclusion-matching event strictly
  after the step-0 event terminates progression, pre-entry events
  never disqualify.
- **Pinned retention semantics** (`internal/query/retention.go`):
  cohort entry = sessions-rollup first_ts for the default
  visitor-estimate path (unchanged — events never create cohorts
  there), or the entity's FIRST matching event when
  `cohort_event=event_type` is set / for visit+person modes
  (raw-events-bounded first-seen history — documented limitation);
  return activity = any event or `return_event=event_type`; period =
  periodDays (default 1, 7 when range > 30d), buckets are absolute
  UTC-epoch multiples (7-day buckets start THURSDAY — pinned in a
  test), timezone UTC-only and documented; incomplete periods are
  EXCLUDED from `periods` and flagged per row via `incomplete_periods`
  (a column is complete once fully elapsed by `to`; the pre-O04 code
  rendered the current period as a misleadingly-low value). Two grid
  repairs landed as part of the pin: the dead trailing bucket
  (starting exactly at `to`) is no longer a grid column, and the
  legacy first_ts string-scan (CAST-parse via digits-only parseInt64)
  was replaced by the native int64 scan the Sessions browser already
  uses — the old path was never under test and parsed nothing when the
  driver handed back a number.
- **Oracle extension** (`internal/session/reference_test.go`, O04
  section): HAND-COMPUTED tables for the O03 scenarios a/b/c under
  each entity mode (entity partitions asserted against the real
  derivation functions; funnel/retention count literals written as
  spec), plus the timestamp-tie pin, window-edge pin, and the
  late-arrival truth pin. Executable binding:
  `internal/query/funnel_semantics_test.go` (storage-free — the walk,
  entity dispatch, and grid math) +
  `internal/query/funnel_retention_nucleus_test.go` (Nucleus-gated —
  seeds the scenarios with production-derived ids, asserts the same
  literals end to end, plus range edges, validation, and
  default-path identity).

**The late-event truth (what the queries ACTUALLY order by):** the
stored `timestamp` column, which era-1 ingest sets to INGESTION time
— the wire protocol has no client event-time field (O03 ADR D8).
Funnels therefore sequence a late-delivered event at its ingestion
position (pinned: funnel [B,A] over a late-delivered B does not
convert even though B truly preceded A; under event time it would).
Retention buckets return activity on ingestion time identically.
This is recorded as the O03-implementation dependency it is: when
event-time lands on the wire (O03 D8), funnels/retention must
re-pin these tables in the same change and bump the era.

TDD evidence: semantics tests written first, failed to compile
against the pre-O04 code (walkFunnelEvents / entityKeyOf /
buildRetentionCohorts did not exist); during bring-up three
hand-computed literals were CORRECTED AGAINST the tests (scenario C
step-0 count is 1 not 2 — only the laptop did signup; the trailing
grid column is structurally dead; the incomplete-count definition
narrowed to the cohort's current period) — each fix landed in the
oracle comments and the tests together, which is the tables doing
their job. Mutations both ways: entity dispatch hard-wired to
session_id fails the person-mode tables across scenarios a/b/c
(6+ assertions) AND the storage-free dispatch/grouping tests;
tie-break flipped to event_id DESC fails the tie table exactly.
Gates: `go vet ./...` clean; `internal/query` + `internal/session`
green under `-race` against the fixture; full serial suite
(`OBSERVE_NUCLEUS_URL`, `-p 1 -count=1 ./...`) green, 0 failures.

O04 remainder (next slices):
- **Property attribution** (funnel steps keyed on event properties,
  not just event_type/pathname) — the biggest unpinned piece.
- **Exclusions depth**: windowed/between-step exclusions (current
  pin: first exclusion after entry ends progression globally);
  exclusion scopes per step.
- **Cohorts agreement**: the `cohort_id` filter (resolveFilters)
  expands person ids into filters built on distinct_id while the
  surrounding charts may group a different entity — entity-aware
  cohort resolution needs a pass.
- **Budgets/materialization**: funnels/retention fetch full-range raw
  events per request (bounded only by the 186-day retention clamp +
  12-column grid); no materialized per-entity step/cohort state. A
  budget story is needed before these surfaces face large sites.
- **UI entity labeling** (O03 D6/D11): the API names the entity; the
  dashboard panels and the envelope-vs-array response shape ride that
  slice.
- **Retention timezone parameter** (UTC-only today, documented) and
  pathname-scoped cohort/return events (event_type exact match today).

## 2026-09-23 O05 slice 1 — grouping versioning + honest issue lifecycle

Programme O05 ("Error investigation worthy of replacing Sentry for
supported stacks"): the first bounded slice covers fingerprint
versioning, regression reopen, snooze, first/last seen, affected
users, and release attribution. Working tree at `4bcdc00` + this
change, uncommitted.

**Semantics table (pinned by the oracle below):**

| event arrives on issue in state | resulting state | regression markers | snooze |
|---|---|---|---|
| open | open (unchanged) | none (count stays, first stays) | n/a |
| resolved (plain or snoozed) | OPEN (reopened) | count +1; first_regression_at set on FIRST regression only | cleared |
| ignored | ignored (never auto-reopened — the operator said stop) | none | cleared |
| resolved + snooze_until future, NO events, deadline passes | resolved (snooze lapses; `snooze_active` flips false) | none | lazily inactive |

- Snooze = status `resolved` + `snooze_until` (unix-ms). Evaluation is
  lazy at read time (`SnoozeActive` = resolved AND until in the
  future); no background timer. New events during the window reopen
  immediately with a regression (Sentry-like, stated precisely).
- Timeline distinction: `regression_count = 0` + zero
  `first_regression_at` = continuous (never reopened by an event, or
  pre-047 history where regressions were not tracked — the honest
  backfill, never fabricated); `> 0` = has been through at least one
  resolve/reopen cycle, `first_regression_at` anchors the first.
  Markers survive every status change, including manual reopen.
- first_seen/last_seen: INGESTION-time ms (the pinned truth — the
  error wire protocol carries no client event-time, O03 ADR D8; same
  as the error_events.timestamp column). Every bump clamps:
  first_seen LEAST, last_seen GREATEST — an out-of-order apply
  (PENDING retry, WAL replay) can widen the seen window, never
  regress it.
- Affected users: on-read aggregation (JUSTIFICATION: a stored
  versioned counter is a read-modify-write into the ReplacingMergeTree
  that loses increments under concurrent flushes — the exact defect
  the on-read event_count already documents; COUNT DISTINCT over
  append-only error_events is exact and costs one bounded query per
  listed issue). Unit: distinct `distinct_id` (the hashed identify()
  id); anonymous rows are CASEd to NULL so '' never counts as a user;
  only an issue with NO identified events falls back to the pre-O05
  session proxy, documented as an estimate.
- Release attribution: the event's own release field (SDKs verified to
  send one: browser init({release}), sentry-shim release option,
  tracker data-release). Absent = '' = unknown, never fabricated.
  `issues.release_tag` stays the first-seen release; the detail read
  adds `releases[]` (per-release event counts, LIMIT 10, ordered).
- Fingerprint versioning: `fingerprint_version` recorded ON the issue
  at create (migration 047 backfills '1' for all existing rows), never
  rewritten by bumps or status changes. The derivation moved behind
  `ComputeGroupHash(version, input)` (v1 = the exact prior selection
  ladder: custom fingerprint -> RageClick special case -> stack;
  unknown versions are errors, never silent v1 fallback). v1 outputs
  pinned on golden MD5 fixtures. MIGRATION POLICY (documented in
  grouping.go): a future v2 lands as a new case in the switch + a
  constant bump; existing issues KEEP their recorded version and their
  group_hash/history — the same real-world error then derives a new
  hash and lands in a NEW issue (Sentry's re-grouping behaves the
  same); the recorded version is the per-issue audit trail of that
  boundary.

Schema: migration 047 (`issues` + fingerprint_version,
first_regression_at, regression_count, snooze_until — rename-aside +
create + copy, ASCII comments only). API additive: Issue JSON carries
the new fields (+ `snooze_active`, `releases`); POST status accepts
`until` (RFC3339, resolved-only, must be future — 400s otherwise).
UI: detail gains Regressed / Snoozed-until stats, a Snooze 7d action,
release-impact breakdown, fingerprint version label; list rows show a
regressed marker; export gains regression + fingerprint columns.

Evidence (TDD red first — the grouping pins and handler-validation
suite failed to compile against the pre-O05 code; the lifecycle suite
asserted the absent Issue fields): `internal/errors/o05_grouping_test.go`
(4 storage-free: version constant, golden fixtures, dispatch
rejection, selection ladder), `internal/errors/o05_lifecycle_test.go`
(7 Nucleus-gated via the self-migrating fixture: reopen+markers+open
list, ignored-not-reopened, two-cycle count accumulation + first-anchor
+ continuous contrast, snooze-during-window reopen AND expired-snooze
plain-resolved, clamped first/last seen incl. out-of-order, affected
users by distinct_id incl. anonymous-session and mixed ''-exclusion
cases, fingerprint version recorded-and-stable through churn),
`cmd/observe/issue_status_o05_test.go` (until validation 400 boundary).
Mutations, both reverted after the kill: reopen CASE removed from
bumpIssue -> TestO05_NewEventReopensResolvedIssueWithRegression fails
("status resolved") and TestO05_SnoozeWindowAndExpiry fails on the
during-window reopen; last_seen GREATEST clamp removed (pre-O05
unconditional overwrite) -> TestO05_FirstLastSeenClamped fails
("last_seen regressed to 2000, want 5000"). Probe finding folded into
the fix: COUNT(DISTINCT x) counts '' — anonymous rows must be CASEd to
NULL or a mixed issue over-reports users. Gates: `go vet ./...` clean;
`internal/errors` green under `-race` against the fixture; `cmd/observe`
green; full serial suite (`OBSERVE_NUCLEUS_URL`, `-p 1 -count=1
./...`) green, 45 packages ok, 0 failures. UI: production rebuild via
scripts/ui-sync.sh (embedded dist rotated, Go binary builds), ui unit
suite 47/47.

O05 remainder (later slices):
- **Source maps** as a first-class investigation surface (upload UX,
  unresolved-frame reporting, coverage honesty).
- **Ownership/assignment**: assign issues to principals, suspect
  commits via release + VCS links.
- **Notification routing**: per-issue/per-owner alert rules off the
  regression + reopen events this slice made queryable.
- **Sentry migration table**: docs/migrations/from-sentry.md gains the
  lifecycle-field mapping (resolvedAfter/reentryCount ->
  regression_count etc.).
- **Mobile stacks** (symbolication-class work) and any grouping v2
  proposals — none warranted yet; v1 is pinned and versioned for
  exactly that day.

## 2026-09-23 O07 slice 1 — reference-calculated metric math (rate, resets, temporality, histogram quantiles, estimate labeling)

Programme O07 ("incorrect math P0"): "Validate counter resets,
cumulative/delta temporality, per-series rate-before-aggregation,
histogram boundaries/quantiles and units against reference calculations.
Differentiate sampled estimates from exact counts." First bounded slice,
oracle-first. PromQL is REJECTED per the delegated decision
2026-09-23 (#19) — no PromQL surface added; the metrics.go comment that
promised "PromQL-style rate() handling" is rewritten and README gains the
compatibility statement + the pinned semantics section.

**RECON (what the ingest stores / the query computes, verified):**
`metric_points` stores gauge (temporality always cumulative), sum
(is_monotonic + delta|cumulative temporality as sent), histogram (JSON
per-bucket counts + explicit bounds + sum/count, temporality as sent;
our SDKs send DELTA per TO-040, OTLP defaults are CUMULATIVE). The math
lived in internal/metrics/query.go: scalarReduce (last/avg/sum/min/max,
histogram→mean fallback), rateReduce (cumulative consecutive-pair
slopes, reset = drop interval), deltaRateReduce (bucket-sum /
bucket-seconds), quantileReduce (per-bucket SUMMED raw counts) →
histogramQuantile (linear interpolation within the crossing bucket).

**Defects the reference tables proved wrong (all fixed):**

1. **Rate-after-aggregation (the programme's explicit ordering rule).**
   Without group_by — or when series collide on group-key values — all
   rows merged into ONE differencing pass: values from different
   counters subtracted into garbage, silently (tie order at equal
   timestamps decided which garbage). Fix: rate (and cumulative-histogram
   differencing) now split by FULL label fingerprint first; the
   collapsed view returns the SUM of per-series rates (sum(rate(...))
   posture). Delta increments remain additive (collapse is correct for
   them — differencing is not involved).
2. **Reset convention.** A reset dropped the whole interval (and the
   code comment falsely claimed Prometheus parity). Reference (Prometheus
   rate()): the reset pair contributes curr under the restart-at-zero
   assumption — a new epoch, never negative rate. Such buckets are
   labeled estimate:true naming the assumption.
3. **Bucket weighting.** Mean-of-pair-slopes gave equal weight to every
   pair regardless of duration: a 1s-dense pair outweighed a 99s gap
   pair ~5x (reference table R3: 5.5/s where the time-weighted answer is
   1.1/s; R4: 50.0/s vs 1.71/s). Fix: per-bucket increase / covered
   time-span (pairs attributed to the bucket of their end timestamp).
4. **Cumulative-histogram snapshots summed raw.** Two cumulative
   snapshots [1,1,1]+[2,3,4] were added to [3,4,5] and answered p50=40;
   the window's real distribution is the difference [1,2,3] → p50=50.
   Fix: consecutive snapshots are differenced PER SERIES (decreasing
   total or bounds change = reset epoch → last snapshot alone; first
   in-range snapshot is baseline-only — its pre-range observations are
   not re-attributed, same posture as counter rate).
5. **No estimate differentiation.** Every Point now carries additive
   `estimate` (pointer-bool, explicit false serializes) + `method`:
   quantiles always estimate:true ("histogram-quantile/
   linear-interpolation"[+reset-assumed][+mixed-bounds]); rate buckets
   estimate only when the restart-at-zero assumption was invoked; scalar
   aggregations are labeled exact. Additive on /api/v1/metrics/query,
   /api/v1/metrics/series, and metric_series dashboard panels (UI
   decoders are structural; surfacing the labels in charts rides O13's
   chart-states work).

**Pinned as already correct (reference tables assert):** the
interpolation convention — linear inside the crossing bucket between
explicit boundaries, first bucket from 0, rank-on-boundary returns the
bound exactly, +Inf saturates to the last bound; delta rate =
bucket-sum/bucket-seconds (delta points carry no start timestamp in
this store, so the bucket length is the only well-defined denominator);
scalar display reducers. Naive behaviors recorded as wrong in the suite
header: mean-of-slopes, drop-the-reset-interval, cross-series
differencing, snapshot-summing, midpoint/center interpolation.

**Evidence:** `internal/metrics/o07_reference_test.go` — 19 storage-free
tests, hand-computed literal tables (R1-R7 cumulative rate incl. reset,
gap, mixed steps, duplicate timestamps, ordering rule under collapse AND
group-key collision; D1-D3 delta direct/additive/across buckets; Q1-Q5
quantile interpolation incl. boundary-exactness, delta summing,
cumulative differencing, reset epoch, per-series-then-merge; S1 exact
labeling; dispatch wiring). TDD red first: compile red at the new seam,
then behavioral red with the old reducer bodies wired into the new
dispatch — 18 failures with the predicted value mismatches (13.33 vs
11.25, 5.505 vs 1.1, 50.0086 vs 1.7119, 7.5 vs 15, 40 vs 50) plus
missing labels; green after the implementation. Executable binding:
`internal/metrics/o07_nucleus_test.go` (Nucleus-gated, self-migrating) —
the same literals end to end through Ingest → storage → QuerySeries
(collapsed + group_by fan-out, estimate/method on the wire shape).
Deliberate pin updates in metrics_test.go: TestRateReduce_BasicAndReset
(13.33 → 11.25 restart-at-zero + time-weighting), TestRateReduce_* moved
to the aggregateSeries seam, TestQuantileReduce_AggregatesPerBucket now
explicit delta temporality. e2e/tests/metrics-rate.spec.ts comment
updated to the reference math (bounds unchanged).

**Mutation discipline (all reverted after the kill):** (A) rate merged
back to after-aggregation differencing → R5/R5b + the gated rate e2e
fail; the FIRST R5 table (equal timestamps, zero starts) did NOT kill
it — the duplicate-timestamp skip rule absorbed the cross-series pairs
— so the table was strengthened to offset timestamps (real instances do
not share nanoseconds), after which the kill is deterministic (10/s
spurious-reset vs 15/s). Recorded: a mutation that survives means the
TABLE is weak, not the implementation right. (B) drop-the-reset-interval
→ R2/R6/dispatch + gated e2e. (C) mean-of-slopes → 8 tests incl. R3/R4.
(D) raw-snapshot summing → Q3/Q4/Q5 + gated histogram e2e. (E) midpoint
interpolation (no boundaries) → Q1 + every quantile table.

Gates: `go vet ./...` clean; `internal/metrics` + `internal/query`
green under `-race` against the shared fixture
(OBSERVE_NUCLEUS_URL=postgres://nucleus@127.0.0.1:55432/observe?sslmode=disable);
full serial suite (`-p 1 -count=1 ./...`) green. gofmt note:
internal/metrics/types.go is unformatted at HEAD — pre-existing,
untouched by this slice.

O07 remainder (next slices):
- **Units**: the OTLP `unit` field is decoded but NOT persisted (no
  column) — query responses cannot label units; needs a migration +
  response fields before "units against reference calculations" is
  closable.
- **Service overview / trace waterfall UI depth** (programme's
  reliable-service-overview line): service map, root-vs-child error
  attribution, log/trace correlation — not started.
- **Logs indexing budgets**: indexed search, filter consistency,
  live/historical behavior, bounded cardinality — current logs search
  posture needs the budget audit.
- **Collector recipes**: OpenTelemetry Collector configurations for
  infrastructure/database sources + redaction guidance.
- **Mixed-bounds histogram merge**: observations/series with different
  explicit-bound sets in one bucket are SKIPPED and flagged
  (+mixed-bounds in method) — an alignment merge (union bounds with
  cumulative redistribution) is the correct fix.
- **Scalar reducers on cumulative inputs**: last/avg/sum/min/max over
  cumulative sums/histograms are display aggregations of observed
  values, not temporality-aware derived quantities (documented in
  scalarReduce) — acceptable as display, but a "window value" reducer
  would need the same per-series differencing rate got.
- **UI estimate surfacing**: the fields are on the wire; chart rendering
  of estimate/exact states rides O13's chart-state work.
- **Per-series lookback**: cumulative queries use the in-range scan, so
  each series' first in-range sample is baseline-only (its pre-range
  increase is not attributed); a one-row-per-series lookback before
  `from` would recover it.

## X02 S7 acceptance sweep — 2026-09-23

`scripts/x02-acceptance-sweep.sh` (this repo's executable harness, ADR §6
S7) — the identity-layer legs of the programme's acceptance line. Evidence
(exit 0, all PASS, non-vacuous):

| Leg | Package | Tests | Result |
|---|---|---|---|
| identity-ties | ./internal/sso | 2 (same-ms strictly increasing; enable bumps past future version) | PASS |
| identity-tombstone | ./internal/platform | 1 (same-ms create+delete: tombstone wins) | PASS |
| identity-sessions | ./internal/session | 1 (O04 timestamp tie-break) | PASS |
| duplicate-delivery | ./internal/ingest | 4 (v2 duplicate admission; same-key-different-content NOT deduped; v1/malformed admit; producer event ids) | PASS |
| history-retention | ./internal/jobs | 3 (old deleted recent kept; default ledger policies; processed pruned, dead letters never) | PASS |

Vacuous-match guard included. Re-run and paste fresh output here on any
contract change.

## O10 alerts-and-incidents slice — 2026-09-23

Closes the alerting residual named in the programme's O10 line for this
slice (and the R22 durable-half deferral above): rule evaluation state,
incident identity and the durable notification outbox.

Landed:

- Migrations 049-051 (ASCII, per the 038 rule): `alert_evaluations`
  (append-only transition-edge ledger, one row per rule evaluation:
  from_state/to_state/value/samples/detail/incident_id; current state =
  latest row, restart-honest with no in-memory cache);
  `notification_outbox` (the 046 derived-outbox shape applied to
  externally-visible deliveries: replacing-mergetree, argMax collapse,
  exponential backoff, attempt budget, `next_attempt_at = -1` dead-letter
  sentinel with last_error kept, never auto-pruned);
  `maintenance_windows`; `incident_events` (the incident timeline);
  `incidents.acknowledged_at/by`; `alert_rules.min_samples/severity`.
- Evaluation states: healthy / firing are DECISIONS; `no_data` (fewer
  data points than the rule minimum, zero included) and `unavailable`
  (metric query failed) are NOT decisions — labeled, recorded, never
  silently treated as passing, and unable to open or recover anything.
  This removes the error_rate empty-window silent 0% (it read healthy).
- One opening notification per incident: hysteresis via state edges
  (re-armed only after a recovery decision) AND the EnsureOpen created
  gate. Repeat policy (say-so): a still-firing rule repeats only past
  its cooldown (minutes, default 5) counted from the last notification.
  Recovery sweep self-heals missed edges and failed closes.
- Delivery: webhook POST with the stable `X-Observe-Delivery` id (the
  intent id), R22 HMAC signing, frozen target+payload per intent,
  bounded attempts (5), doubling backoff (1s base, 5m cap), dead letters
  kept and counted at `/healthz` (`notifications` block:
  pending/delivered/suppressed/dead_lettered per kind + process-local
  failed attempts). At-least-once drain + receiver-side dedupe on the
  delivery id = the exactly-once posture of the replay ledger; the
  restart oracle pins 2 POSTs / 1 unique id across a simulated
  kill-mid-drain.
- Maintenance windows suppress DELIVERY only (visible on the row, in the
  timeline, and at healthz); evaluation and incident lifecycle continue.
- Ack: idempotent column state on the incident + one timeline event;
  survives Close (the 051 column-carry). Timeline events: opened /
  recovered / notified / suppressed / ack. Routes: incident ack +
  timeline, maintenance-window CRUD.
- Retention: `alert_evaluations` 14d (DefaultPolicies);
  `notification_outbox` delivered-or-suppressed 7d, pending/dead never
  (DefaultLedgerPolicies, pinned by TestDefaultLedgerPolicies).
- All four tables added to `backup.Tables` (the F44 gate caught them).

New oracles: `internal/platform/o10_alerts_engine_test.go` (sustained
fault -> exactly one opening notification + no storm inside cooldown;
recovery + ack recorded and surviving close; no-data distinct from
healthy incl. the error_rate case; min-samples gate; cooldown repeat
policy; restart state survival; maintenance suppresses delivery not
evaluation), `internal/platform/o10_notify_outbox_test.go` (visible
doubling backoff, bounded attempts -> durable dead letter, no storm,
success-after-retries, kill-mid-drain restart exactly-once by delivery
marker, site-scoped + global maintenance windows),
`internal/incidents/ack_test.go` (idempotent ack, timeline, survives
close, unknown incident refused). All at the real engine (fake counting
webhook receiver), Nucleus-gated, fail-not-skip under
OBSERVE_REQUIRE_NUCLEUS=1. Gates: `go build ./...`, `go vet ./...`
clean; full serial suite green (`-p 1 -count=1 ./...`).

Open items this slice deliberately leaves (programme O10 tails):

- Routing by service/site/environment/severity: severity now exists on
  rules/incidents/payloads but no per-severity or per-environment
  routing rules; environment is not yet an alerting dimension.
- Release/investigation/owner linkage on incident records (triggering
  query, release, recovery proof fields beyond the timeline).
- Uptime/cron-specific semantics (monitor replacement, scheduler
  restarts) — the cron incident path predates this slice and still
  notifies through EnsureOpen only, with no outbox delivery.
- Multi-replica drain (lease/CAS before external side effects — the
  standing AUD-018 posture, same boundary as the derived outbox).
- Deleting a rule while firing leaves its incident open (no sweep for
  tombstoned rules) — noted for the tails slice.

## O12 storage/capacity slice — 2026-09-23

Closes the bounded O12 slice for this wave: query admission + budgets,
concurrency bounds, ingest cardinality guard, table-layout audit, and
the disk-pressure health surface. Programme O12's wider line (engine
capability contract, compaction guidance, ingest/query separation,
backup capacity notes) remains open below.

Landed:

- `internal/queryguard` (new): declared per-query budgets (wall time,
  scanned rows, window clamp) + per-site/global concurrency bound with
  labeled refusals (code + remedy + status: rows 429, time 504,
  concurrency 429). v1 posture is refused-with-remedy (no queue wait);
  in-flight set and refusal counters surface at `/healthz`
  `capacity.query` together with the budgets in force. All knobs
  env-tunable (`OBSERVE_QUERY_*`, defaults declared in the package and
  docs/operations/capacity.md).
- Funnel, funnel breakdown and retention reads rewritten from unbounded
  whole-range SELECTs (funnel had NO range clamp at all) to a budgeted
  pgx STREAM in the pinned `(timestamp, event_id)` total order — one
  walker per entity, O(entities) memory, row/time budgets enforced
  mid-scan, labeled refusal instead of truncation. The walk core
  (`funnelWalker`) is shared with the sorted-slice oracle path so the
  two cannot diverge; the O04 oracle tables
  (funnel_retention_nucleus_test.go) pass unchanged, and the engine is
  pinned to actually deliver that ORDER BY (a silently-ignored term
  would corrupt results, not just performance) by
  `TestO12_StreamOrderPinnedAtEngine` with out-of-order inserts and
  timestamp ties. One deliberate determinism improvement: an entity
  spanning breakdown values now keeps its EARLIEST event's value in the
  pinned order (the old unordered read kept an arbitrary one).
- Journeys and correlation (same whole-range shape, aggregation maps):
  bounded by `LIMIT budget+1` converting to the same labeled refusal;
  below the ceiling results are unchanged. Explorer audited as already
  contained (10s timeout, 4 concurrent, 1000-row cap, outer LIMIT 100) —
  unchanged.
- Retention's pinned 186-day clamp is now the declared, env-tunable
  MaxWindow budget shared by funnel + retention (default 186d = old
  behavior).
- Metrics ingest cardinality guard (`internal/metrics/cardinality.go`):
  per-point label-map truncation (lexicographic, UTF-8-safe, counted),
  request-level point ceiling (labeled 413 via ErrTooManyPoints —
  permanent, exporter must split; everything else keeps the 503+retry
  posture), and a bounded per-site series registry — new series past the
  cap are dropped and counted, known series keep flowing, registry is
  in-memory and re-learns after restart (labeled honest in
  `/healthz` `metrics_ingest`). Event properties were already capped
  (50/event, ingest handler); spans/logs attribute JSONB noted below.
- `/healthz` capacity block (`cmd/observe/capacity.go`): statfs of the
  observe data dir + the engine's data dir where co-located and declared
  (`OBSERVE_NUCLEUS_DATA_DIR`), the query-admission snapshot, and the
  metrics-ingest counters — one coherent capacity view alongside the
  existing WAL high-water block.
- Acceptance load fixture (`internal/query/o12_load_test.go`, real
  engine, fail-not-skip under REQUIRE_NUCLEUS): 30s of mixed load — 3
  ingesters through the REAL ingest.Buffer (~600 events/s), 6 queriers
  alternating wide (must refuse `query_budget_rows`) and narrow (must
  answer) funnel/retention/journeys, one OTLP cardinality-attack
  stream — asserting: every query answers or refuses labeled within
  budget (zero hangs/unlabeled errors), backlog bounded during load
  (max observed 7,050 events vs the 60,000 bound) and drained to zero
  after, buffer accepted == pushed, metrics drops counted. First run of
  this fixture produced a real measurement: a querier retrying in a
  tight loop issues ~1.7M refusals/s and starves the engine — the
  limiter is cheap but not free; the fixture now models client-realistic
  retry pacing (50ms), and that finding is the reason refusal responses
  carry a remedy clients can act on.

Table-layout audit (hot tables; full table in
docs/operations/capacity.md):

- `error_events` (mergetree ORDER BY tenant,site,timestamp,group_hash),
  `spans` (tenant,site,start_time,trace_id,span_id) and `logs`
  (tenant,site,timestamp): retention column IS the order key's third
  component — deletes are layout-aligned. No action.
- `events` + `events_recent`: plain OLTP since migration 027 (the
  Nucleus 0.1.0 ALTER-ADD-COLUMN workaround dropped the mergetree
  layout) — NO physical order and no index, so every range read is an
  engine-side scan+sort and retention's chunked boundary probe
  (`ORDER BY col LIMIT 1 OFFSET 4999`) re-scans per 5k-row chunk.
  THIS slice's app-side remedy is the budget ceiling on every heavy
  read; the layout fix itself needs an engine-side index/order
  capability (or a 027-style rebuild once the engine keeps order under
  post-create DDL) — recorded as the top audited finding, not fixed
  here.
- Trace funnels (internal/tracing/funnels.go): span reads filtered by
  `operation_name IN (...)`, bounded by spans' 14d retention —
  acceptable now, revisit at the next capacity pass.

Open items this slice deliberately leaves (programme O12 tails):

- Engine capability contract (versioned transactions/uniqueness/
  ordering/retention/KV-enumeration/snapshot-lease test matrix) — the
  upstream KV_KEYS fix (6d10d192) is in the v1.1.1-era train but the
  write-side KV snapshot-lease gate stays open upstream, so the backup
  srcmap workaround and the lease-gate pin tests remain in force; no
  workaround was retired this slice and none should be until the
  capability matrix proves it on the RUNNING engine version.
- Compaction guidance (engine-side merge/table-size posture per signal)
  and ingest/query separation at scale — deferred with the small-install
  default unchanged.
- Backup capacity notes: backup runs under the snapshot lease; its reads
  are outside the query budgets by design (consistency > admission
  there) — worth revisiting if backups ever run against the production
  query path.
- Spans/logs attribute JSONB cardinality at ingest (metrics + event
  properties are guarded; span/log attributes are not) — next slice
  candidate, same pattern applies.
## O11 SDK-trust slice — 2026-09-23

Branch `o11-sdk-trust`. Closes the programme's O11 line ("SDK and
migration experience people can trust") for the four shipped SDKs:
browser, sentry-shim, Go, Python.

Landed (five commits, `46becdf..1e156e8`):

- docs/sdk/COMPATIBILITY.md — per-API Sentry/PostHog compatibility
  tables with the four O11 statuses (supported / changed semantics /
  intentional no-op / unsupported), including the Node request-local
  scope contract and URL/privacy deltas versus posthog-js.
- docs/sdk/MIGRATION.md — credential -> first event -> query-visible
  recipes per SDK, dual-write recipes that never delete the old
  integration, shutdown discipline, honest kill -9 statement.
- docs/sdk/MANIFEST.md — runtime/dev dependency declarations, shipped
  types, measured bundle sizes, queue-bounds/loss posture summary.
  Bundle numbers re-measured and re-verified this session: browser
  33,730 B raw / 11,002 B gz(-9); sentry-shim 20,397 B / 6,502 B.
- Per-SDK hardening (spec items 1-5): bounded queues with VISIBLE loss
  counters (getStats()/Stats()/stats() — an unset error hook can no
  longer make a drop invisible), bounded retry with exponential backoff
  on retryable statuses (429/5xx/network), immediate counted drop of
  non-retryable 4xx poison heads, partial-ack per-record loss booking
  with no resend of accepted neighbors, deadline-carrying
  flush/close/Shutdown, browser pagehide snapshot +
  undeliveredAtUnload, request-local scope via withRequestScope in the
  sentry shim, honest once-per-class warnings on accepted-but-ignored
  Sentry options, sentry-shim postJSON now observes res.ok (a 500 was
  previously indistinguishable from delivery).

Pins (all green this session): browser `npm test` 36/36 (adverse
transport matrix over the shared sdk/testing faultserver); sentry-shim
`npm test` 26 pass + 1 pre-existing stack-dependent integration skip
(localhost:3000 not up); Go `go test ./...` in sdk/go incl.
o11_transport_test.go (race clean); Python `pytest` 22/22 incl.
test_o11_transport.py; root `go build ./...` + `go vet ./...` clean.

E2E disposition — BUILT, PINNED, BLOCKED UPSTREAM (not a silent gap):

- sdk/e2e/first_event_test.sh is the real-server acceptance: own
  nucleus fixture on :55446 (container nucleus-o11b, never 55432/55433),
  fresh observe binary on :38080, admin login -> site-scoped key via
  POST /api/v1/sites/default/keys, the keyless-ingest 401 proof, then
  all four SDK fixtures, then query-visibility polled through
  /api/v1/stats/events and /api/v1/logs/search. Fixtures assert
  delivered==1 with zero losses from each SDK's diagnostics API.
- Running it surfaced a NEUTRON FRAMEWORK DEFECT, not an SDK defect:
  go/neutron/lifecycle.go's lifecycle.start() defer runs its rollback
  (stopLimited) unconditionally — including on the success path — so
  app.Run() boots observe with every lifecycle hook already stopped
  (nucleus pool closed, ingest buffers and scheduler down; /healthz
  503 "nucleus: exec: closed pool" while HTTP still serves). Isolated
  with a scratch probe against the vendored package: OnStop fires while
  Run is still serving. Same code in the live ../../Neutron tree;
  introduced with the GO-11 rollback work; every main-tip observe
  binary is affected (the Go test suites dodge it because they drive
  app.Handler() directly, never Run()). Fix belongs upstream per the
  layer-ownership rule: guard the deferred rollback with the start
  error. Reported in the committing session's record; NOT fixed from
  this repo per that same rule. The e2e fails at the healthz gate by
  design (fail-not-skip) until the framework fix lands; rerun
  `bash sdk/e2e/first_event_test.sh` after it does.

Open items this slice deliberately leaves (programme O11 tails):

- The green e2e run, pending the upstream Neutron lifecycle fix above
  (one line upstream + rerun; the harness needs no changes).
- Package publication prep is owner-controlled per the O11 spec: npm
  tarball dry-runs (browser, sentry-shim), PyPI sdist/wheel build,
  Go module tagging — none attempted from the lane.

## 2026-09-27 — reproducible UI and supported-engine CI

CI run 36336753676 proved the complete suite on Nucleus v1.1.1 arm64
and the source-pinned snapshot-lease suite. Its v0.1.8 amd64 job failed
lease expectations, parameterized paging, and committed-upsert assertions.
That obsolete release is not a passing compatibility target. The amd64
gate now uses v1.1.1, matching the existing arm64 gate; no tests are skipped
or weakened. The failed historical run remains the compatibility receipt.

The pinned Neutron repository deliberately excludes the external Observe app.
CI now assembles it in its isolated checkout using a checked-in lockfile patch,
then installs frozen dependencies and builds the framework/CLI before ui-sync.
No developer-local canonical app or uncommitted shared Neutron changes are used.
Embedded-asset freshness remains a required check.

A clean rebuild matched every application asset but exposed upstream static
adapter wall-clock timestamps. ui-sync normalizes those metadata timestamps
and their compressed policy/size counts before embedding; all application
assets remain byte-checked. Upstream report: private UPSTREAM_BUGS.md entry
2026-09-27. Two local builds and normalization idempotence verified.



## OBS26-03 (2026-10-06) — share-link creation and revocation contract

**Source fix prepared; acceptance still open.** Based on audit revision
`c5416fa888ff65d65df1ecb376787d52d2287d11`. Settings previously discarded
the one-time raw creation response, then copied and revoked the masked List
token; zero-row revocation updates were acknowledged as success.

- Preserve the creation response only in the current keyed share panel; show
  Copy Link/Token only for that one-time reveal. Close, site switch, dismissal,
  and successful revocation discard it. Masked list rows are display-only.
- Add editor-authorized `DELETE /api/v1/sites/{site_id}/share/{id}` using the
  existing stable non-secret ID. No schema migration or ID changes. Resolve
  within the site and refuse an ambiguous short-ID collision.
- Keep the legacy raw-token DELETE route for known-token callers. Both paths
  require read-back of revoked state before success; unknown/zero-row targets
  return not found. Already revoked known links remain idempotent.
- Confirmed ID revocation returns a masked revoked record, retained in the UI
  history. Failure or an unconfirmed response leaves the row visible with a
  warning. In-flight actions are guarded; stale panel responses are ignored.
- Added dependency-free Node tests executing actual UI handlers and API
  definitions, plus Go unit and Nucleus-backed HTTP/service regressions for
  zero-row results, list-to-ID revocation, masking, site scoping, retries, and
  immediate original-token rejection.

Local Node UI tests pass. Go/gofmt/build/vet/race, Nucleus integration,
TypeScript checking, pinned UI rebuild/freshness, and rendered-browser flow
verification have **not run** in this environment. Compiled UI assets are
unchanged, so the served dashboard is not yet fixed. Do not close this item
until those gates pass against the final source and rebuilt assets. No remote
publication or deployment has been performed.

## 2026-10-07 — OBS26-03 compiled-UI rebuild executed

Served dashboard rebuilt through the supported path (pinned pnpm 9.15.4,
pinned Neutron submodule at eb19df63, scripts/ui-sync.sh): the share
revocation UI is now embedded, not just source-fixed. 152 dist files
replaced; go test ./cmd/observe ./internal/share green post-embed.
Note: the representation-Vary framework fix (Neutron TS-33) is NOT in this
build — propagating it requires a submodule pin bump plus vendor/ parity
(X01), tracked with the @neutron-build/core 0.3.2 release wave.

## 2026-10-07 — campaign reconciliation in progress

The campaign has reconciled all 140 Observe issue-index entries against the
current source, prepared patches, and earlier audit history. The source repairs
cover admission, identity privacy, replay capture, SDK transport, analytics,
WAL handling, exports, monitoring, MCP authorization, and dashboard flows.
Older “deferred” statements above describe their original slices and do not
replace the current per-finding implementation record. Logical person erasure
continues to follow IDENTITY_MODEL_ADR; historical physical erasure is not a
shipped product capability.

This is an implementation update, not final acceptance. Package-level checks
and a supported pinned ui-sync have passed, and the compiled share capability
creation/revocation flow has been exercised against a real native engine.
The initial serial native suite failed, exposing ingest cleanup, source-map,
metric schema, and trace fixture tails. Repairs and their regression checks
remain subject to the final source build, vet, unit, race, and serial live
engine gates. A UI source change after the successful ui-sync requires a final
refresh. Do not infer current-source acceptance from earlier passing checks.

The Neutron pin remains eb19df636041550bc3ba267237563a0dee69fa3a. Application
mitigations do not close upstream driver, framework, or transport findings.
Container acceptance is still pending after the Docker storage I/O failure.
The new named-volume ownership contract also requires acceptance against the
immutable CLI consumer snapshot and real Linux filesystem. Signed release
publication and adoption gates remain external work. No deployment, commit,
or push has been performed by this lane.

## 2026-10-07 — recovery finisher: three-slice landing review (analytics R5, security R5, UI R3)

The recovery finisher session verified the stacked dirty tree on
`2954c95` (642 paths), completed the unfinished analytics fix-R5 against the
three withheld R4 objections, executed the full observe validation stack
fresh, reviewed the pending security R5 and unreviewed UI R3 slices, and
leaves the tree dirty and segmentable for the orchestrator. Evidence and
receipts: `.audits/2026-10-07-final/teploy-observe-analytics-fix-r5.md` and
`…-fix-r5-receipt.json` (private, not for commit), plus fresh validation
logs `teploy-observe-r5-recovery-{unit,race,ui-tests}.log`.

**Stack verification.** The three lane manifests segment the tree with zero
path overlap: analytics R3 frozen aggregate 118 paths (matches the R5
before-snapshot byte-for-byte except the five R4-objection targets, which
held a partial unvalidated R5 start plus seven new helper/test files);
security R5 receipt 42/42 paths byte-identical, and its complete patch still
reverse-applies clean; UI R3 frozen patch `124f5e73…` byte-identical on
58/59 paths (the single divergence is this session's test scope completion,
below). The remaining ~500 dirty paths are inherited shared-lane work (the
13:33 compiled-UI rebuild under `cmd/observe/ui/dist`, tracker, SDKs,
fixtures, workflows, docs), plus the `Neutron` gitlink `eb19df63` and an
untracked `internal/geo/generator/` pair.

**Analytics fix-R5 (OBS26-44/45/50 tails of the R4 withheld review).**
R4-1: `EventPropertyKeys` post-read work is now a cancellable kernel
(`internal/query/property_keys.go`) with a bounded context-aware JSON reader,
per-event/per-work explicit refusals and a cooperative merge sort with total
tie ordering; `AttributionByModel` uses a shared context-aware kernel with
checkpoints through copy/sort/credit/output. R4-2: goal counts are read as
nullable wire text and strictly parsed (`internal/query/goal_counts.go`) —
blank/NULL/missing/non-digit/negative/overflow refuse with contextual errors
before rate/revenue construction while valid empty-window zero is preserved.
R4-3: the LLM aggregates scan through an owned raw-text boundary
(`internal/llm/aggregate_scan.go`) that rejects blank/NULL/missing/nonfinite/
negative cells before any success DTO, proves emptiness before synthesizing
explicit zeros, and counts invalid legacy numeric rows in SQL so sums cannot
hide them; raw trace strings unchanged; pinned vendor untouched. Two
finishing corrections were required beyond the dead lane's partial start:
the candidate-key cardinality cap was re-keyed from the raw row budget to
the expanded work budget (the ordinary 50-properties/event domain is an
accepted complete answer per the R4 contract), and a cancelled
`property-complete` checkpoint now discards the result. One further repair:
the frozen R3 candidate did not compile — `internal/metrics/query.go` used
`math` without importing it (first execution in this session; import added,
no behavior change). A new independent review of the exact 125-path
aggregate is still required before landing; native-engine fixtures skip
without a DSN and fail closed under `OBSERVE_REQUIRE_NUCLEUS=1`.

**Security R5 slice (SR4-01/OBS26-85, SR4-02/OBS26-89) — source verified,
runtime open.** SR4-01: `activeMerges` streams every active latest-version
mapping in one ordered SQL statement with no LIMIT; scan/tail faults never
publish a partial map; ambiguous tenant collisions refuse; the merge cache
reseed is revision-guarded (fetch time taken before the read) and lifecycle
counts key on a SHA256 of the complete issue scope, so membership changes
and unmerge invalidate inside the TTL. The separate assignment read cap is
retained and renamed `maxAssignmentsPerSite` as a declared limitation.
SR4-02: legacy adoption establishes/reuses the forward identity, then runs
the same locked canonical path as `IndexError` and requires successful
`IndexFaceted` acceptance BEFORE removing a differing legacy document;
identity/reverse/index faults return before retirement, and search paths
grow site-filtered prefixes until unique event/issue budgets fill, with
reverse/hydration faults returned as errors and integer overflow refused.
Verdict: both R4 source objections are repaired in the current source;
unit-level R5 regressions pass, but the native 9,999/10,000/10,001 and
canonical-survivor fixtures remain DSN-gated, so engine acceptance stays
open exactly as the R5 handoff states.

**UI R3 slice — source reviewed, dist freshness verified, X01 open.** The
59-path delta carries the R2-UI-01..05 repairs (SDK absolute deadline,
failure-vs-empty separation, catalogue reset/request ownership, the 21-field
LLM provenance receiver with strict nonnegative decimal/integer validation
and CSV partition exports, and the release-assurance architecture). The
whole suite passes 143/143. One regression was found and repaired: the R3
edit added `detailError`/`trendError` state to `dashboards.tsx` after the
13:33 full-suite run, so `auditContracts.test.ts` (untracked, authored 13:31)
failed its VM-contract extraction; its scope now provides the two state
cells — no assertion weakened, product repair preserved; this is the single
byte the UI slice now differs from the frozen patch. Freshness: the embedded
`cmd/observe/ui/dist` is the supported 13:33 ui-sync rebuild (it includes
the 13:04–13:33 source wave) but predates the R3 source delta (14:22+), so
the served bundle does not yet contain the R3 UI repairs; per the X01
ordering (approved pin/vendor parity first) it was deliberately NOT rebuilt
— `scripts/ui-sync.sh` must be re-run by the parent after all source slices
freeze, before any release claim.

**Validation evidence (fresh, isolated GOCACHE, `-p=2`).** gofmt clean;
`go build ./...` PASS; `go vet ./...` PASS; `go test -count=1 ./...` PASS
57/57 packages; `go test -race -count=1` PASS on internal/query, llm,
metrics, errors, tracing, cohorts and cmd/observe; `ui/ npm test` PASS
143/143. Logs retained under `.audits/2026-10-07-final/`.

**Slicing plan for the orchestrator (commit order; keep .audits and
`internal/geo/generator/` decisions explicit).**

1. *Analytics slice* — 125 paths: the 118-path R3 manifest
   (`.audits/…/teploy-observe-analytics-fix-r5-before.json` path list) plus
   `internal/query/{property_keys,goal_counts,review_r5_test,
   review_r5_nucleus_test}.go` and
   `internal/llm/{aggregate_scan,review_r5_test,review_r5_nucleus_test}.go`.
   Includes this session's `metrics/query.go` import repair.
2. *Security slice* — the 42-path receipt list
   (`.audits/…/teploy-observe-security-fix-r5-receipt.json`), byte-identical
   to the frozen R5; commit as reviewed.
3. *UI source slice* — the 59-path `teploy-observe-ui-fix-r3.patch` list
   (note `auditContracts.test.ts` includes the scope completion).
4. *Inherited shared remainder* — the ~500 remaining dirty paths (dist
   rebuild, tracker, SDKs, fixtures, workflows, docs, geo generator,
   `Neutron` gitlink): land per-origin or hold for the X01 wave; the dist
   will be superseded by the post-freeze ui-sync, so committing it now only
   makes sense as its own labeled slice.

**PROGRESS / continuation notes.** All six assigned steps completed in
session. Remaining for the parent: new independent reviews of the analytics
125-path aggregate and the UI 59-path delta; native-engine execution of the
R5 DSN-gated fixtures (merge bounds, canonical FTS survivor, goal HTTP
parity, LLM legacy numerics) when the USERSTOP engine hold lifts; the
post-freeze `scripts/ui-sync.sh` run plus final build/test re-verification;
and the pre-existing open gates (browser matrix, CSV, image, release
assurance). No commits, pushes, engine starts, vendor/pin changes, or other
repos were touched.

## 2026-10-16 — DEFERRED FUNCTIONALITY: deliverability monitoring pack (Tatami-class)

Parked idea, recorded so it stops living in someone's head. Reference
shape: tatamimonitor.com (Bento's product) — webhook-driven
delivered/deferred/bounced analytics, 100+ blocklist checks, provider
reputation signals, spike alerts, AI bounce explanations, for ESPs/MTAs
and volume senders.

Why it fits Observe: about two-thirds of it is already the core loop —
webhook event ingestion (a deliverability event source is an event
schema), per-tenant/provider/IP time-series dashboards, alert rules
(plus incident-mode overlays Tatami lacks), scheduled exports, and the
AI query assistant pattern. Strategically coherent too: the natural
first event source is Teploy Send's own delivery webhooks (Bento built
Tatami to watch Bento's mail for exactly this reason).

The three genuinely new pieces, none of them platform work:

1. DNSBL poller service — blocklists publish over DNS
   (reverse-lookups like 24.100.51.198.zen.spamhaus.org); poll every
   sending IP/domain × ~100 lists on a schedule, alert on new
   listings. The code is trivial; the work is own recursive resolvers
   (public resolvers are blocked by the big lists) and per-list
   terms/delisting procedures.
2. Provider-reputation acquisition — Google Postmaster / Microsoft
   SNDS publish their opinion of a sender behind verified-ownership
   portals with no public API. Getting the data continuously and
   legitimately is the moat, not displaying it. Start indirect: the
   event stream itself encodes provider verdicts (Outlook 451 4.7.650
   deferral spikes, Gmail 550 5.7.1 abuse bounces) and needs no
   permissions at all.
3. Bounce-code knowledge base — a curated, versioned table of SMTP
   code → cause → fix (S3150 = Outlook spam threshold; 5.7.607 =
   banned IP, delist at sender.office.com), grounding the LLM
   explanations. Domain content, maintained forever, hard to copy.

DEFERRED: not scheduled. Revisit when Teploy Send volume reaches real
deliverability exposure or a customer asks; the indirect (event-stream
verdicts) slice is the cheap first step if it ever moves.
