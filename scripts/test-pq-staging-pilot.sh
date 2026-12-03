#!/bin/sh
set -eu
# Run inside the fixture directory with the candidate already installed.
if [ "${1:-}" = --probe ]; then
  shift
  state=$1
  health=$2
  snapshot=$(mktemp -d)
  trap 'rm -rf "$snapshot"' EXIT
  cp ./observe "$snapshot/binary"
  cp "$state" "$snapshot/floor"
  reject() {
    ln -sfn "$1" releases/latest
    if ./observe upgrade --health-url "$health" > rejected.log 2>&1; then
      printf 'Candidate accepted %s fixture\n' "$1" >&2
      exit 1
    fi
    grep -F "$2" rejected.log
    cmp ./observe "$snapshot/binary"
    cmp "$state" "$snapshot/floor"
  }
  reject single 'manifest.mldsa65.sig'
  reject mldsa-only 'manifest.ed25519.sig'
  reject bad-ed25519 'invalid Ed25519 manifest signature'
  reject bad-mldsa 'invalid ML-DSA-65 manifest signature'
  reject downgrade 'version or policy downgrade'
  reject policy 'invalid staging manifest scope'
  exit 0
fi

# A default invocation must refuse legacy installation even if config.json
# has been lost. Substitute only the fixed provisioning directory in a copy.
test_missing_config() (
  fixture=$(mktemp -d)
  trap 'rm -rf "$fixture"' EXIT
  mkdir -p "$fixture/trust/state" "$fixture/bin" "$fixture/install"
  printf 'installed\n' > "$fixture/install/observe"
  printf 'floor\n' > "$fixture/trust/state/floor.json"
  chmod 0600 "$fixture/trust/state/floor.json"
  cp "$fixture/install/observe" "$fixture/binary.before"
  cp "$fixture/trust/state/floor.json" "$fixture/floor.before"
  cat > "$fixture/bin/curl" <<'SH'
#!/bin/sh
touch "$OBSERVE_TEST_DOWNLOAD"
exit 1
SH
  chmod 0755 "$fixture/bin/curl"
  sed "s|^STAGING_DIRECTORY=/usr/local/libexec/observe-staging$|STAGING_DIRECTORY='$fixture/trust'|" scripts/install.sh > "$fixture/install.sh"
  unset OBSERVE_CHANNEL OBSERVE_MLDSA_PUBLIC_KEY
  if PATH="$fixture/bin:$PATH" OBSERVE_PREFIX="$fixture/install" OBSERVE_TEST_DOWNLOAD="$fixture/download" \
    sh "$fixture/install.sh" > "$fixture/output" 2>&1; then
    printf '%s\n' 'Legacy installer unexpectedly accepted missing staging config' >&2
    exit 1
  fi
  grep -F 'This host has a provisioned staging updater' "$fixture/output"
  test ! -e "$fixture/download"
  test ! -e "$fixture/trust/config.json"
  cmp "$fixture/install/observe" "$fixture/binary.before"
  cmp "$fixture/trust/state/floor.json" "$fixture/floor.before"
  printf '%s\n' 'Host missing-config installer regression passed'
)

caller=$(pwd -P)
cd "$(dirname "$0")/.."
test_missing_config
if [ "${1:-}" = --host-only ]; then
  [ "$#" -eq 1 ]
  exit 0
fi

export GOPROXY=off
export OBSERVE_TEST_OPENSSL="${OBSERVE_TEST_OPENSSL:-$(command -v openssl)}"
go test -mod=vendor -count=1 -v ./internal/upgrade/... ./cmd/observe-verify/...

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export CGO_ENABLED=0
if [ "$#" -eq 0 ]; then
  gate=0
  set -- fixture
else
  if [ "$1" != --gate ] || [ "$#" -lt 3 ]; then
    printf '%s\n' 'Usage: scripts/test-pq-staging-pilot.sh [--host-only | --gate RECEIPTS ARCHIVE...]' >&2
    exit 1
  fi
  gate=1
  output=$2
  case "$output" in /*) ;; *) output=$caller/$output ;; esac
  shift 2
  [ ! -e "$output" ]
  [ ! -L "$output" ]
fi

run_candidate() (
  archive=$1
  tmp=$2
  mkdir "$tmp"
  version=2.1.0
  arch=$(go env GOARCH)
  if [ "$gate" -eq 1 ]; then
    name=${archive##*/}
    case "$name" in
      observe_*_linux_x86_64.tar.gz) arch=amd64 ;;
      observe_*_linux_arm64.tar.gz) arch=arm64 ;;
      *) printf 'Unsupported updater gate archive: %s\n' "$name" >&2; exit 1 ;;
    esac
    version=${name#observe_}
    version=${version%_linux_*.tar.gz}
    pairs=initial:0.0.0
  else
    archive=
    pairs='initial:2.0.0 candidate:2.1.0 next:2.2.0'
  fi
  GOOS=linux GOARCH="$arch" go build -mod=vendor -o "$tmp/observe-verify" ./cmd/observe-verify
  for pair in $pairs; do
    name=${pair%:*}
    fixture_version=${pair#*:}
    GOOS=linux GOARCH="$arch" go build -mod=vendor -tags=observe_staging -ldflags="-X main.version=$fixture_version" \
      -o "$tmp/observe-$name" ./cmd/observe
  done
  OBSERVE_TEST_FIXTURE="$tmp" OBSERVE_TEST_FIXTURE_ARCH="$arch" \
    OBSERVE_TEST_GATE_ARCHIVE="$archive" OBSERVE_TEST_GATE_VERSION="$version" \
    go test -mod=vendor -count=1 -run '^TestPilotEmitFixture$' ./internal/upgrade
  cp scripts/test-pq-staging-pilot.sh "$tmp/harness.sh"

cat > "$tmp/server.py" <<'PY'
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import json
import os
import subprocess

class Handler(SimpleHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/healthz":
            return super().do_GET()
        if not Path("/pilot/active").is_file():
            self.send_error(503)
            return
        version = subprocess.check_output(["/pilot/observe", "version"], text=True).split()[1]
        data = json.dumps({"status": "ok", "version": version}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

os.chdir("/pilot/releases")
ThreadingHTTPServer(("127.0.0.1", 18080), Handler).serve_forever()
PY

cat > "$tmp/accept.sh" <<'SH'
#!/bin/sh
set -eu
rm -f /.dockerenv
unset KUBERNETES_SERVICE_HOST
cd /pilot
gate=$1
version=$2
trust=/usr/local/libexec/observe-staging
state=$trust/state/floor.json
export PATH="/pilot/bin:$PATH"
export OBSERVE_CHANNEL=staging
health=http://127.0.0.1:18080/healthz
fail() {
  pattern=$1
  shift
  if "$@" > /pilot/rejected.log 2>&1; then
    printf 'Unexpected success: %s\n' "$*" >&2
    exit 1
  fi
  if ! grep -F "$pattern" /pilot/rejected.log; then
    cat /pilot/rejected.log >&2
    exit 1
  fi
}
snapshot() { sha256sum /pilot/observe "$state"; }
unchanged() {
  before=$(snapshot)
  fail "$@"
  [ "$before" = "$(snapshot)" ]
}
serve() { ln -sfn "$1" /pilot/releases/latest; }
mkdir -p /pilot/bin
cat > /pilot/bin/openssl <<'STOCK'
#!/bin/sh
echo 'LibreSSL 3.3.6'
exit 1
STOCK
cat > /pilot/bin/systemctl <<'SERVICE'
#!/bin/sh
set -eu
case "$1" in
  is-active) test -f /pilot/active ;;
  show) echo "$PPID" ;;
  stop) rm -f /pilot/active ;;
  start) touch /pilot/active ;;
  *) exit 1 ;;
esac
SERVICE
chmod 0755 /pilot/bin/*
fail 'Provision the trusted observe-verify' sh ./install.sh
mkdir -p "$trust"
install -m 0755 observe-verify "$trust/observe-verify"
install -m 0644 root.json config.json "$trust/"
fail 'missing or invalid staging floor' sh ./install.sh
"$trust/observe-verify" init
python3 ./server.py > /pilot/server.log 2>&1 &
server=$!
trap 'kill "$server"' EXIT
i=0
until python3 -c 'import socket; socket.create_connection(("127.0.0.1", 18080),1)' 2>/dev/null; do
  i=$((i+1))
  [ "$i" -lt 10 ]
  sleep 1
done
if [ "$gate" -eq 0 ]; then
  serve single
  initial=$(sha256sum "$state")
  fail 'manifest.mldsa65.sig' sh ./install.sh
  [ ! -e /pilot/observe ]
  [ "$initial" = "$(sha256sum "$state")" ]
fi
serve bootstrap
sh ./install.sh
if [ "$gate" -eq 0 ]; then
  [ "$(./observe version)" = 'observe 2.0.0' ]
else
  [ "$(./observe version)" = "observe $version" ]
fi
sh ./install.sh

touch /pilot/active
serve upgrade
./observe upgrade --health-url "$health"
[ "$(./observe version)" = "observe $version" ]
sh ./harness.sh --probe "$state" "$health"
if [ "$gate" -eq 1 ]; then
  python3 - "$state" <<'CHECK'
import hashlib
import json
import sys

with open("observe", "rb") as executable:
    digest = hashlib.file_digest(executable, "sha256").hexdigest()
with open("receipt.json") as record, open(sys.argv[1]) as state:
    receipt = json.load(record)
    floor = json.load(state)
if digest != receipt["executable_sha256"] or floor["installed_sha256"] != digest or floor["sequence"] != 2:
    sys.exit("The tested executable or staging floor does not match the gate fixture")
CHECK
  printf '%s\n' 'Proposed archive updater gate passed'
  exit 0
fi
serve upgrade
retry=$(snapshot)
./observe upgrade --health-url "$health"
[ "$retry" = "$(snapshot)" ]

# Check the actual compiled candidate's updater and require explicit rejection.
serve single
cp releases/upgrade/manifest.mldsa65.sig releases/single/manifest.mldsa65.sig
unchanged 'invalid ML-DSA-65 manifest signature' ./observe upgrade --health-url "$health"
cp -R releases/upgrade releases/invalid-ed
cp releases/bootstrap/manifest.ed25519.sig releases/invalid-ed/
serve invalid-ed
unchanged 'invalid Ed25519 manifest signature' ./observe upgrade --health-url "$health"
cp -R releases/upgrade releases/invalid-script
printf 'x' >> releases/invalid-script/install.sh
serve invalid-script
unchanged 'response exceeds size limit' ./observe upgrade --health-url "$health"
cp -R releases/upgrade releases/invalid-sums
printf 'x' >> releases/invalid-sums/checksums.txt
serve invalid-sums
unchanged 'response exceeds size limit' ./observe upgrade --health-url "$health"
serve expired
unchanged 'freshness policy' ./observe upgrade --health-url "$health"
ln -sfn expired /pilot/releases/v2.2.0
unchanged 'freshness policy' ./observe upgrade --version 2.2.0 --health-url "$health"
unchanged 'Environment signing keys are unsupported' env OBSERVE_MLDSA_PUBLIC_KEY=/pilot/root.json sh ./install.sh

mv "$state" /pilot/floor.good
installed=$(sha256sum /pilot/observe)
fail 'missing or invalid staging floor' ./observe upgrade --health-url "$health"
[ ! -e "$state" ]
[ "$installed" = "$(sha256sum /pilot/observe)" ]
(umask 077; printf 'malformed' > "$state")
chmod 0600 "$state"
unchanged 'invalid character' ./observe upgrade --health-url "$health"
cp /pilot/floor.good "$state"
chmod 0644 "$state"
unchanged 'unsafe staging state permissions' ./observe upgrade --health-url "$health"
mv /pilot/floor.good "$state"
./observe upgrade --rollback --health-url "$health"
[ "$(./observe version)" = 'observe 2.0.0' ]
serve downgrade
unchanged 'version or policy downgrade' ./observe upgrade --health-url "$health"
test -f /pilot/active
printf '%s\n' 'Compiled updater staging acceptance passed'
SH
# Stream fixtures so the Docker engine does not need to share the host's
# temporary directory.
tar -C "$tmp" -cf - . | docker run --rm -i --network none --platform "linux/$arch" \
  "${OBSERVE_TEST_CONTAINER_IMAGE:-python:3.13-slim}" \
  sh -ec 'mkdir /pilot; tar --no-same-owner -xf - -C /pilot; chmod 0755 /pilot; exec sh /pilot/accept.sh "$1" "$2"' sh "$gate" "$version"
)

for archive do
  # Resolve the archive against the caller's working directory before running
  # Go tests, which execute from the package directory.
  case "$archive" in
    /*) ;;
    *) archive=$caller/$archive ;;
  esac
  run_candidate "$archive" "$work/current"
  if [ "$gate" -eq 1 ]; then
    if [ -s "$work/records" ]; then
      printf ',' >> "$work/records"
    fi
    record=$(sed 's/"passed":false}$/"passed":true}/' "$work/current/receipt.json")
    printf '%s' "$record" >> "$work/records"
  fi
  rm -rf "$work/current"
done
if [ "$gate" -eq 1 ]; then
  set -C
  { printf '['; cat "$work/records"; printf ']'; } > "$output"
fi
