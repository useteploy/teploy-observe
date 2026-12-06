#!/bin/sh
# Offline ML-DSA-65 custodian step for a stable Observe release.
#
# Usage: scripts/cosign-stable-release.sh TAG SEED_FILE [--publish]
#
# Downloads the draft release TAG (created by release.yml after the
# observe-release environment approval), runs the stable release gate on the
# exact archives, records the approval (tag commit, manifest digest, gate
# digest), co-signs manifest.json with the 32-byte ML-DSA-65 seed, verifies
# both signatures with observe-release and with this checkout's
# `observe verify-release` (embedded production root), and uploads
# manifest.mldsa65.sig plus gate.json. With --publish it then publishes the
# draft as the latest release. SEED_FILE holds the raw seed (from Bitwarden:
# "Release Signing – Observe root (ML-DSA-65)", hex-decoded with xxd -r -p);
# keep it on an encrypted, offline-capable volume and delete it afterwards.
set -eu
[ "$#" -ge 2 ] || { echo 'Usage: scripts/cosign-stable-release.sh TAG SEED_FILE [--publish]' >&2; exit 1; }
tag=$1
seed=$2
publish=${3:-}
repo=useteploy/teploy-observe
version=${tag#v}
cd "$(dirname "$0")/.."
root=internal/upgrade/stable-root.json
git fetch -q --tags https://github.com/$repo.git "refs/tags/$tag:refs/tags/$tag" 2>/dev/null || true
revision=$(git rev-parse "$tag^{commit}")
[ "$(git rev-parse HEAD)" = "$revision" ] || { echo "check out $tag ($revision) before co-signing" >&2; exit 1; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
rel=$work/release
mkdir "$rel"
gh release download "$tag" -R "$repo" -D "$rel" \
  -p checksums.txt -p checksums.txt.sig -p install.sh -p manifest.json -p manifest.ed25519.sig \
  -p "observe_${version}_*.tar.gz"
GOPROXY=off go build -mod=vendor -o "$work/observe-release" ./cmd/observe-release
GOPROXY=off go build -mod=vendor -o "$work/observe" ./cmd/observe
scripts/gate-stable-release.sh "$rel/gate.json" "$rel"/observe_"$version"_*.tar.gz
manifest_sha=$(shasum -a 256 "$rel/manifest.json" | cut -c1-64)
gate_sha=$(shasum -a 256 "$rel/gate.json" | cut -c1-64)
printf '{"source_revision":"%s","manifest_sha256":"%s","gate_sha256":"%s"}' "$revision" "$manifest_sha" "$gate_sha" > "$rel/approval.json"
"$work/observe-release" cosign "$root" "$rel/manifest.json" "$rel/manifest.ed25519.sig" "$seed" \
  "$rel/approval.json" "$revision" "$rel" "$rel/gate.json" "$rel/manifest.mldsa65.sig"
"$work/observe-release" verify "$root" "$rel/manifest.json" "$rel/manifest.ed25519.sig" "$rel/manifest.mldsa65.sig"
echo "observe-release verify: OK (Ed25519 + ML-DSA-65)"
# Same check an installed updater performs, for linux/amd64 and this host.
"$work/observe" verify-release "$rel" "$version"
openssl pkeyutl -verify -pubin -inkey packaging/release-signing-mldsa65.pub \
  -pkeyopt context-string:teploy-observe-manifest-v1 \
  -in "$rel/manifest.json" -sigfile "$rel/manifest.mldsa65.sig"
openssl pkeyutl -verify -pubin -inkey packaging/release-signing.pub -rawin \
  -in "$rel/manifest.json" -sigfile "$rel/manifest.ed25519.sig"
gh release upload "$tag" -R "$repo" "$rel/manifest.mldsa65.sig" "$rel/gate.json"
shasum -a 256 "$rel/manifest.json" "$rel/manifest.ed25519.sig" "$rel/manifest.mldsa65.sig" "$rel/gate.json"
if [ "$publish" = --publish ]; then
  gh release edit "$tag" -R "$repo" --draft=false --latest
  echo "published $tag"
else
  echo "co-signed; publish with: gh release edit $tag -R $repo --draft=false --latest"
fi
