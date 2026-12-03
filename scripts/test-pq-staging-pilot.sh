#!/bin/sh
set -eu
cd "$(dirname "$0")/.."

export GOPROXY=off
export OBSERVE_TEST_OPENSSL="${OBSERVE_TEST_OPENSSL:-$(command -v openssl)}"
go test -mod=vendor -count=1 -v ./internal/upgrade/... ./cmd/observe-verify/...

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
arch=$(go env GOARCH)
go build -mod=vendor -tags=observe_staging -ldflags="-X main.version=2.1.0" \
  -o "$tmp/observe-native" ./cmd/observe
OBSERVE_TEST_CANDIDATE="$tmp/observe-native" \
  go test -mod=vendor -count=1 -v -run '^TestPilotPreparedCandidate$' ./internal/upgrade
if [ "$(go env GOOS)" = darwin ]; then
  if "$tmp/observe-native" upgrade > "$tmp/unsupported.log" 2>&1; then
    printf '%s\n' 'Unexpected success on unsupported updater platform' >&2
    exit 1
  fi
  grep -F 'automatic upgrades require the direct Linux/systemd installation' "$tmp/unsupported.log"
fi
export CGO_ENABLED=0
GOOS=linux go build -mod=vendor -o "$tmp/observe-verify" ./cmd/observe-verify
for pair in initial:2.0.0 candidate:2.1.0 next:2.2.0; do
  name=${pair%:*}
  version=${pair#*:}
  GOOS=linux go build -mod=vendor -tags=observe_staging -ldflags="-X main.version=$version" \
    -o "$tmp/observe-$name" ./cmd/observe
done
OBSERVE_TEST_FIXTURE="$tmp" OBSERVE_TEST_FIXTURE_ARCH="$arch" \
  go test -mod=vendor -count=1 -run '^TestPilotEmitFixture$' ./internal/upgrade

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
serve single
initial=$(sha256sum "$state")
fail 'manifest.mldsa65.sig' sh ./install.sh
[ ! -e /pilot/observe ] && [ "$initial" = "$(sha256sum "$state")" ]
serve bootstrap
sh ./install.sh
[ "$(./observe version)" = 'observe 2.0.0' ]
sh ./install.sh

touch /pilot/active
serve upgrade
./observe upgrade --health-url "$health"
[ "$(./observe version)" = 'observe 2.1.0' ]
retry=$(snapshot)
./observe upgrade --health-url "$health"
[ "$retry" = "$(snapshot)" ]

# Check the actual compiled candidate's updater and require explicit rejection.
serve single
unchanged 'manifest.mldsa65.sig' ./observe upgrade --health-url "$health"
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
serve downgrade
unchanged 'version or policy downgrade' ./observe upgrade --health-url "$health"
serve policy
unchanged 'invalid staging manifest scope' ./observe upgrade --health-url "$health"
serve expired
unchanged 'freshness policy' ./observe upgrade --health-url "$health"
ln -sfn expired /pilot/releases/v2.2.0
unchanged 'freshness policy' ./observe upgrade --version 2.2.0 --health-url "$health"
unchanged 'Environment signing keys are unsupported' env OBSERVE_MLDSA_PUBLIC_KEY=/pilot/root.json sh ./install.sh

cp "$state" /pilot/floor.good
mv "$state" /pilot/floor.missing
installed=$(sha256sum /pilot/observe)
fail 'missing or invalid staging floor' ./observe upgrade --health-url "$health"
[ ! -e "$state" ] && [ "$installed" = "$(sha256sum /pilot/observe)" ]
printf 'malformed' > "$state"
unchanged 'missing or invalid staging floor' ./observe upgrade --health-url "$health"
cp /pilot/floor.good "$state"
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
  sh -ec 'mkdir /pilot; tar --no-same-owner -xf - -C /pilot; chmod 0755 /pilot; exec sh /pilot/accept.sh'
