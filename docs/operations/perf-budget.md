# Perf Budget

Two numbers, kept apart on purpose:

- **Goal (real hardware, roadmap T041):** 10,000 events/sec sustained over
  10 minutes with p95 ingest latency below 50 ms. A shared CI runner can
  neither establish nor refute this. Measure it on the target machine with
  the same script (see Local).
- **Regression floor (GitHub-hosted `ubuntu-latest`):** **1,400 events/sec
  offered for 10 minutes. Passing means fewer than 1% of requests fail, p95
  stays at or under 50 ms, and every accepted event is in Nucleus
  afterwards.** This is enforced weekly by
  `.github/workflows/perfbudget.yml`, which boots Nucleus + Observe on the
  runner and runs `scripts/perfbudget.sh` against them.

## What a pass means

The bench **offers a fixed rate** (open loop: each worker is paced, so
`rate` requests per second go out whatever the server does) and the run
passes only if:

- successful (2xx) requests per second >= `min_rps`;
- the bench actually offered >= 95% of the target rate (a client that
  could not keep up cannot pass a budget it never applied);
- failed requests are at most `max_fail_pct`. **Every** non-2xx counts:
  `429` (load shed), `503` (durability refused) and transport errors;
- p95 latency <= `max_p95_ms`;
- **the backlog drains**: within `BUDGET_DRAIN_TIMEOUT` (120 s) after the
  run, `/healthz` reports `events.pending == 0` and `events.in_flight == 0`
  with status `ok`. Without this check, an instance that acknowledges
  events faster than it can store them would pass while its queue grows.

Until 2026-12 the budget reported successful req/s only and ran closed
loop. The "~836 req/s" it showed for months was mostly an ingest queue
filling up: 60-80% of requests were refused, and almost nothing reached
the database after the first seconds. See `AUDIT_OPEN.md`, "perfbudget
flush spiral".

## Calibration (2026-12-17, ubuntu-latest: 4 vCPU, 16 GB, `NUCLEUS_MAX_MEMORY_MB=4096`)

| run (10 min) | offered | successful | 429 | p95 | committed / accepted | drained |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| closed loop, 256 workers, before the fix | 4,275/s | 850/s | 80% | 83 ms | 84,153 / 509,971 | never |
| closed loop, 256 workers, after | 4,283/s | 1,768/s | 59% | 74 ms | 1,060,833 / 1,060,833 | 12 s |
| **open loop 1,429/s (floor), after** | 1,424/s | 1,424/s | 0% | 44 ms | 854,506 / 854,506 | 2 s |
| closed loop, SDK-style event ids, after | 2,929/s | 538/s | 82% | 183 ms | 253,356 / 322,998 | no (120 s) |

The closed-loop row measures the ceiling, about 1,770 events/s of
sustained writes on this runner. The floor sits at 80% of it. In the
closed-loop rows the 429s are the queue shedding load the store cannot
take, which is the intended overload behaviour. The SDK-style row is
traffic carrying producer `event_id`s, as the browser and Python SDKs
send. It pays a full-table event-id lookup per 500 events, so its rate
falls as the table grows. That is a known limit recorded in
`AUDIT_OPEN.md`, not part of the floor.

## Triggering

### Weekly

Runs every Sunday at 04:00 UTC with the defaults below. Results are
uploaded as the `bench_results` artifact (bench JSON + drain report), and
service logs as `service-logs`.

### Manual

Actions → "Perf Budget" → "Run workflow", on any branch:

```sh
gh workflow run perfbudget.yml --ref <branch> -f duration=600s -f min_rps=1400
```

| input                   | default | meaning |
| ----------------------- | ------- | ------- |
| `duration`              | `600s`  | bench duration (Go `time.Duration`) |
| `concurrency`           | `256`   | workers; must be able to carry the offered rate |
| `min_rps`               | `1400`  | successful req/s floor (runner); 10000 is the real-hardware goal |
| `rate`                  | empty   | offered req/s; empty = 2% above `min_rps`; `0` = closed loop (ceiling) |
| `event_ids`             | `0`     | `1` sends SDK-style producer event ids (dedupe path) |
| `max_p95_ms`            | `50`    | maximum p95 latency in ms |
| `max_fail_pct`          | `1`     | maximum % of requests that may fail |
| `nucleus_max_memory_mb` | `4096`  | `NUCLEUS_MAX_MEMORY_MB` for the engine |

To measure the ceiling instead of checking the floor, run closed loop with
the budgets switched off:
`-f rate=0 -f min_rps=1 -f max_p95_ms=100000 -f max_fail_pct=100`. The
workflow then lifts the per-site cap and the pre-auth ceiling, so the
limiters are not what gets measured.

### Local

```sh
# Observe and Nucleus running; raise the per-site cap and mint a key
# (the workflow's "Provision" step shows the exact calls). Start Observe
# with OBSERVE_INGEST_GLOBAL_RATE_LIMIT well above the target: a quarter of
# it bounds one key from one address before authentication.
OBSERVE_URL=http://localhost:3000 \
OBSERVE_API_KEY="$KEY" \
BUDGET_DURATION=60s BUDGET_CONCURRENCY=256 BUDGET_MIN_RPS=2000 \
sh scripts/perfbudget.sh
```

`OBSERVE_URL` must be a loopback address: the drain check reads the
detailed `/healthz` JSON, which is only served to internal callers.

## Reading a failure

`bench_results.json` has `throughput_rps` (successful), `offered_rps`,
`status_counts`, and latency percentiles. `bench_drain.json` has the final
`/healthz` `events` block.

- **`drained: false`, `committed < accepted`:** the store is slower than
  admission. Look at `flush_failures`, `last_flush_error` and
  `batch_limit` (it halves after each failed flush) and at the Observe log
  ("flush failed").
- **Many `429` with `refused_full` close to that count:** the ingest queue
  was full, which means the same as the line above, seen from the client.
- **`429` but `refused_full` is 0:** a rate limiter (per-site cap or
  pre-auth), so the harness setup is wrong, not ingest.
- **`transport` errors:** the client side (ports, timeouts); check the
  runner before blaming the server.
- **p95 up, throughput fine:** a new synchronous call on the hot path. The
  durable WAL group commit (25 ms window) is already about half of p50.

## Updating the floor

1. Run closed loop with the budgets off (above) for 10 minutes on the new
   runner shape. Read successful req/s and confirm the backlog drained.
2. Set `min_rps` to about 80% of that ceiling, then confirm with an
   open-loop run at the new floor (default inputs) that it passes with
   headroom on p95.
3. Record the date, runner shape and the calibration table above in the
   commit.

If a floor change is forced by an upstream Nucleus regression, record it in
`AUDIT_OPEN.md` rather than just lowering the number.
