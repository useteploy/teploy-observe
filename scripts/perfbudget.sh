#!/bin/sh
# Performance budget check.
#
# Offers events to a running Observe at a fixed rate (open loop) and asserts
# that the instance sustained it honestly: enough requests succeeded, almost
# none failed (429/503/transport errors all count), p95 stayed in budget,
# and every accepted event reached the database afterwards (the ingest
# backlog drains). A run that admits events faster than it can store them
# fails the drain check even if every request got a 2xx.
#
# Tune via env:
#
#   OBSERVE_URL            http://localhost:3000 by default (loopback: the
#                          drain check reads the detailed /healthz JSON)
#   OBSERVE_API_KEY        required
#   BUDGET_DURATION        default 60s
#   BUDGET_CONCURRENCY     default 64 (workers; must be able to carry the rate)
#   BUDGET_MIN_RPS         default 1000: successful req/s floor
#   BUDGET_RATE            offered req/s; default 2% above BUDGET_MIN_RPS
#                          (open-loop pacing loses a little). 0 = closed
#                          loop (each worker as fast as it can: measures the
#                          ceiling, latency then includes client queueing)
#   BUDGET_EVENT_IDS       1 = send SDK-style producer event_ids (the
#                          dedupe path real browser/Python SDK traffic takes)
#   BUDGET_MAX_P95_MS      default 50
#   BUDGET_MAX_FAIL_PCT    default 1.0
#   BUDGET_DRAIN_TIMEOUT   seconds to wait for the backlog to drain, default 120
#
# Exits 0 on success, 1 on threshold breach.

set -eu

OBSERVE_URL="${OBSERVE_URL:-http://localhost:3000}"
OBSERVE_API_KEY="${OBSERVE_API_KEY:?OBSERVE_API_KEY required — create one at /settings}"
OBSERVE_SITE_ID="${OBSERVE_SITE_ID:-default}"
BUDGET_DURATION="${BUDGET_DURATION:-60s}"
BUDGET_CONCURRENCY="${BUDGET_CONCURRENCY:-64}"
BUDGET_MIN_RPS="${BUDGET_MIN_RPS:-1000}"
BUDGET_RATE="${BUDGET_RATE:-$(awk -v m="$BUDGET_MIN_RPS" 'BEGIN { printf "%d", m * 1.02 + 1 }')}"
BUDGET_EVENT_IDS="${BUDGET_EVENT_IDS:-0}"
BUDGET_MAX_P95_MS="${BUDGET_MAX_P95_MS:-50}"
BUDGET_MAX_FAIL_PCT="${BUDGET_MAX_FAIL_PCT:-1.0}"
BUDGET_DRAIN_TIMEOUT="${BUDGET_DRAIN_TIMEOUT:-120}"

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
BENCH_BIN="$REPO_ROOT/bench/observe-bench"

# Build the bench if it's not already present.
if [ ! -x "$BENCH_BIN" ]; then
  echo "==> Building bench binary..."
  (cd "$REPO_ROOT/bench" && go build -o observe-bench .)
fi

OUT_FILE="$REPO_ROOT/bench_results.json"
DRAIN_FILE="$REPO_ROOT/bench_drain.json"
export OUT_FILE DRAIN_FILE OBSERVE_URL BUDGET_MIN_RPS BUDGET_RATE BUDGET_MAX_P95_MS BUDGET_MAX_FAIL_PCT BUDGET_DRAIN_TIMEOUT
rm -f "$OUT_FILE" "$DRAIN_FILE"

set -- -target "$OBSERVE_URL" -duration "$BUDGET_DURATION" -c "$BUDGET_CONCURRENCY" \
  -mode analytics -site "$OBSERVE_SITE_ID" -key "$OBSERVE_API_KEY" -rate "$BUDGET_RATE"
if [ "$BUDGET_EVENT_IDS" = "1" ]; then
  set -- "$@" -event-ids
fi

echo "==> Running bench: $BUDGET_DURATION @ concurrency=$BUDGET_CONCURRENCY, offered rate=$BUDGET_RATE req/s (0 = closed loop), event_ids=$BUDGET_EVENT_IDS"
(cd "$REPO_ROOT" && "$BENCH_BIN" "$@")

echo
echo "==> Waiting for the ingest backlog to drain (max ${BUDGET_DRAIN_TIMEOUT}s)..."
python3 - <<'PY'
import json, os, time, urllib.request, urllib.error
url = os.environ["OBSERVE_URL"].rstrip("/") + "/healthz"
deadline = time.time() + float(os.environ["BUDGET_DRAIN_TIMEOUT"])
start, last, status = time.time(), None, "unknown"
while True:
    try:
        with urllib.request.urlopen(url, timeout=10) as r:
            body = json.load(r)
        status = body.get("status", "unknown")
        last = body.get("events")
    except urllib.error.HTTPError as e:
        # 503 = degraded (e.g. flush-failing); keep waiting until timeout.
        status = f"http {e.code}"
    except Exception as e:  # noqa: BLE001 - report whatever broke
        status = f"error {e}"
    if last is not None and status == "ok" and last.get("pending") == 0 and last.get("in_flight") == 0:
        break
    if time.time() > deadline:
        break
    time.sleep(2)
out = {"drained": bool(last is not None and status == "ok" and last.get("pending") == 0 and last.get("in_flight") == 0),
       "seconds": round(time.time() - start, 1), "health_status": status, "events": last}
json.dump(out, open(os.environ["DRAIN_FILE"], "w"))
print(json.dumps(out))
PY

echo
echo "==> Checking thresholds..."
python3 - <<'PY'
import json, math, os, sys
try:
    with open(os.environ["OUT_FILE"]) as f:
        results = json.load(f)
    if not isinstance(results, list) or len(results) != 1:
        raise ValueError("bench must produce exactly one analytics result")
    r = results[0]
    if r["mode"] != "analytics":
        raise ValueError("unexpected benchmark mode")
    total, failed = r["total_requests"], r["failed_requests"]
    if type(total) is not int or type(failed) is not int or total <= 0 or not 0 <= failed <= total:
        raise ValueError("invalid request counts")
    rps, p95 = float(r["throughput_rps"]), float(r["latency_p95_ms"])
    offered = float(r.get("offered_rps", 0))
    minimum = float(os.environ["BUDGET_MIN_RPS"])
    rate = float(os.environ["BUDGET_RATE"])
    maximum = float(os.environ["BUDGET_MAX_P95_MS"])
    failures = float(os.environ["BUDGET_MAX_FAIL_PCT"])
    if not all(math.isfinite(v) and v >= 0 for v in (rps, p95, offered, minimum, rate, maximum, failures)):
        raise ValueError("nonfinite or negative metric/budget")
    fail_pct = failed / total * 100
    drain = json.load(open(os.environ["DRAIN_FILE"]))
except (OSError, ValueError, KeyError, TypeError) as e:
    print(f"FAIL: invalid benchmark results: {e}")
    sys.exit(1)

ev = drain.get("events") or {}
print(f"  throughput: {rps:.0f} req/s successful  (min required: {minimum:.0f})")
print(f"  offered:    {offered:.0f} req/s            (target: {'closed loop' if rate == 0 else f'{rate:.0f}'})")
print(f"  p95:        {p95:.2f} ms               (max allowed: {maximum})")
print(f"  failures:   {fail_pct:.2f}% of {total}     (max allowed: {failures}%)  statuses={r.get('status_counts')}")
print(f"  drained:    {drain.get('drained')} after {drain.get('seconds')}s  (health={drain.get('health_status')}, "
      f"accepted={ev.get('accepted')}, committed={ev.get('committed')}, refused_full={ev.get('refused_full')}, "
      f"flush_failures={ev.get('flush_failures')})")
checks = {
    "throughput": rps >= minimum,
    "p95": p95 <= maximum,
    "failures": fail_pct <= failures,
    "drained": bool(drain.get("drained")),
    # The harness itself must have offered the rate; a client that could
    # not keep up would otherwise pass a budget it never applied.
    "offered": rate == 0 or offered >= 0.95 * rate,
}
bad = [k for k, ok in checks.items() if not ok]
print("  PASS: all thresholds met" if not bad else f"  FAIL: performance budget exceeded ({', '.join(bad)})")
sys.exit(0 if not bad else 1)
PY
