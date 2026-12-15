#!/bin/sh
# Stable-channel release gate (Wave 4 / B7 for production releases).
#
# Usage: scripts/gate-stable-release.sh RECEIPTS ARCHIVE...
#
# For each exact proposed archive, extracts its `observe` executable and runs
# that executable's own `observe verify-release` (the code path `observe
# upgrade` uses) against release fixtures signed by temporary stable-channel
# keys. The executable must accept a valid Ed25519 + ML-DSA-65 release and,
# since v0.2.5 (rollout N+1), reject a legacy Ed25519-only release; it must
# also reject a manifest missing either signature, bad signatures on either algorithm, a bad legacy
# signature, a staging-scoped manifest, an expired manifest and checksums not
# covered by the manifest. It must also report the embedded production root
# committed in internal/upgrade/stable-root.json and its own release version.
# Linux archives run in Docker (linux/amd64, linux/arm64); darwin archives run
# on a macOS host (x86_64 through Rosetta). One receipt per archive is written
# to RECEIPTS only if every archive passes; the offline co-signer
# (observe-release cosign) checks the receipts against the manifest.
set -eu
if [ "$#" -lt 2 ]; then
  printf '%s\n' 'Usage: scripts/gate-stable-release.sh RECEIPTS ARCHIVE...' >&2
  exit 1
fi
caller=$(pwd -P)
output=$1
shift
case "$output" in /*) ;; *) output=$caller/$output ;; esac
[ ! -e "$output" ] && [ ! -L "$output" ]
cd "$(dirname "$0")/.."
expected_root=$(shasum -a 256 internal/upgrade/stable-root.json 2>/dev/null || sha256sum internal/upgrade/stable-root.json)
expected_root=${expected_root%% *}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

cat > "$work/run-cases.sh" <<'SH'
#!/bin/sh
# Runs inside the target platform: run-cases.sh DIR VERSION EXPECTED_ROOT
set -eu
dir=$1
version=$2
expected_root=$3
cd "$dir"
chmod 0755 ./observe
[ "$(./observe version)" = "observe $version" ] || { echo "version mismatch: $(./observe version)" >&2; exit 1; }
root=$(./observe verify-release --print-root)
[ "$root" = "root=$expected_root channel=stable" ] || { echo "embedded root mismatch: $root" >&2; exit 1; }
while IFS='|' read -r label outcome pattern; do
  if ./observe verify-release --root fixture/root.json "fixture/$label" "$version" > out.log 2>&1; then
    status=accept
  else
    status=reject
  fi
  if [ "$status" != "$outcome" ] || ! grep -qF "$pattern" out.log; then
    printf 'case %s: got %s, want %s containing %s\n' "$label" "$status" "$outcome" "$pattern" >&2
    cat out.log >&2
    exit 1
  fi
  printf 'case %-20s %s ok\n' "$label" "$status"
done < fixture/cases.txt
SH

first=1
for archive do
  case "$archive" in /*) ;; *) archive=$caller/$archive ;; esac
  name=${archive##*/}
  case "$name" in
    observe_*_linux_x86_64.tar.gz) goos=linux goarch=amd64 ;;
    observe_*_linux_arm64.tar.gz) goos=linux goarch=arm64 ;;
    observe_*_darwin_x86_64.tar.gz) goos=darwin goarch=amd64 ;;
    observe_*_darwin_arm64.tar.gz) goos=darwin goarch=arm64 ;;
    *) printf 'Unsupported gate archive: %s\n' "$name" >&2; exit 1 ;;
  esac
  version=${name#observe_}
  version=${version%_"$goos"_*.tar.gz}
  case_dir=$work/case
  rm -rf "$case_dir"
  mkdir -p "$case_dir/fixture"
  tar -xzf "$archive" -C "$case_dir" observe
  cp "$work/run-cases.sh" "$case_dir/run-cases.sh"
  OBSERVE_STABLE_GATE_DIR="$case_dir/fixture" OBSERVE_STABLE_GATE_ARCHIVE="$archive" \
    OBSERVE_STABLE_GATE_VERSION="$version" OBSERVE_STABLE_GATE_OS="$goos" OBSERVE_STABLE_GATE_ARCH="$goarch" \
    GOPROXY=off go test -mod=vendor -count=1 -run '^TestStableEmitGateFixture$' ./internal/upgrade > /dev/null
  printf '== %s (%s/%s)\n' "$name" "$goos" "$goarch"
  if [ "$goos" = linux ]; then
    tar -C "$case_dir" -cf - . | docker run --rm -i --network none --platform "linux/$goarch" \
      "${OBSERVE_TEST_CONTAINER_IMAGE:-python:3.13-slim}" \
      sh -ec 'mkdir /gate; tar --no-same-owner -xf - -C /gate; exec sh /gate/run-cases.sh /gate "$1" "$2"' sh "$version" "$expected_root"
  else
    [ "$(uname -s)" = Darwin ] || { echo 'darwin archives must be gated on macOS' >&2; exit 1; }
    if [ "$goarch" = amd64 ]; then
      arch -x86_64 /bin/sh "$case_dir/run-cases.sh" "$case_dir" "$version" "$expected_root"
    else
      arch -arm64 /bin/sh "$case_dir/run-cases.sh" "$case_dir" "$version" "$expected_root"
    fi
  fi
  record=$(sed 's/"passed":false}$/"passed":true}/' "$case_dir/fixture/receipt.json")
  if [ "$first" -eq 1 ]; then first=0; else printf ',' >> "$work/records"; fi
  printf '%s' "$record" >> "$work/records"
done
set -C
{ printf '['; cat "$work/records"; printf ']'; } > "$output"
printf 'Stable release gate passed for %d archive(s): %s\n' "$#" "$output"
