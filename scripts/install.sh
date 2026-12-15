#!/bin/sh
# Signed direct installer for Observe. Homebrew and container installations
# should be upgraded through their respective package managers.

set -eu

OBSERVE_VERSION="${OBSERVE_VERSION:-latest}"
OBSERVE_CHANNEL="${OBSERVE_CHANNEL:-legacy}"
OBSERVE_PREFIX="${OBSERVE_PREFIX:-/usr/local/bin}"
OBSERVE_NO_SERVICE="${OBSERVE_NO_SERVICE:-}"
OBSERVE_HEALTH_URL="${OBSERVE_HEALTH_URL:-http://127.0.0.1:3000/healthz}"
STAGING_DIRECTORY=/usr/local/libexec/observe-staging
REPO="useteploy/teploy-observe"
PUBLIC_KEY='-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAHzMEb0L9K+7ea7HToYTCLAInCvIaumZ90j6pXGa5Esw=
-----END PUBLIC KEY-----'
MLDSA_PUBLIC_KEY='-----BEGIN PUBLIC KEY-----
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
NKkWOzDi
-----END PUBLIC KEY-----'
MANIFEST_CONTEXT=teploy-observe-manifest-v1

log() { printf '\033[1;34m==\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m!!\033[0m %s\n' "$*" >&2; }
die() { printf '\033[1;31m!!\033[0m %s\n' "$*" >&2; exit 1; }
require() { command -v "$1" >/dev/null 2>&1 || die "missing required tool: $1"; }

need_sudo() {
  if [ "$(id -u)" -ne 0 ]; then
    command -v sudo >/dev/null 2>&1 || die "run as root or install sudo"
    SUDO=sudo
  else
    SUDO=
  fi
}

detect() {
  UNAME_OS=$(uname -s | tr '[:upper:]' '[:lower:]')
  UNAME_ARCH=$(uname -m)
  case "$UNAME_OS" in
    linux) OS=linux ;;
    darwin) OS=darwin ;;
    *) die "unsupported OS: $UNAME_OS" ;;
  esac
  case "$UNAME_ARCH" in
    x86_64|amd64) ARCHIVE_ARCH=x86_64 ;;
    aarch64|arm64) ARCHIVE_ARCH=arm64 ;;
    *) die "unsupported architecture: $UNAME_ARCH" ;;
  esac
  if [ "$OS" = linux ] && [ -z "$OBSERVE_NO_SERVICE" ] && [ "$OBSERVE_PREFIX" != /usr/local/bin ]; then
    die "custom OBSERVE_PREFIX requires OBSERVE_NO_SERVICE=1"
  fi
}

resolve_release() {
  if [ "$OBSERVE_VERSION" = latest ]; then
    TAG=$(curl -sSL -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest" | sed 's#.*/tag/##')
  else
    TAG="$OBSERVE_VERSION"
  fi
  [ -n "$TAG" ] || die "could not determine release version"
  case "$TAG" in v*) ;; *) TAG="v$TAG" ;; esac
  VERSION="${TAG#v}"
  ASSET="observe_${VERSION}_${OS}_${ARCHIVE_ARCH}.tar.gz"
  RELEASE_URL="https://github.com/$REPO/releases/download/$TAG"
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

# manifest_sha256 FILENAME prints the signed SHA-256 the manifest gives for a
# release file (targets are flat JSON objects, one per file).
manifest_sha256() {
  grep -o "{\"filename\":\"$1\"[^}]*}" "$TMP/manifest.json" |
    sed -n 's/.*"sha256":"\([0-9a-f]\{64\}\)".*/\1/p'
}

# verify_manifest requires the dual-signed release manifest: the Ed25519
# signature always, and the ML-DSA-65 (post-quantum) signature whenever this
# OpenSSL supports ML-DSA (3.5 or newer). It binds checksums.txt and the
# archive to the signed manifest. A release without a manifest is refused.
verify_manifest() {
  printf '%s\n' "$MLDSA_PUBLIC_KEY" > "$TMP/release-mldsa65.pub"
  curl -fsSL -o "$TMP/manifest.json" "$RELEASE_URL/manifest.json" || die "release has no signed manifest; refusing to install"
  curl -fsSL -o "$TMP/manifest.ed25519.sig" "$RELEASE_URL/manifest.ed25519.sig" || die "release manifest is missing its Ed25519 signature"
  curl -fsSL -o "$TMP/manifest.mldsa65.sig" "$RELEASE_URL/manifest.mldsa65.sig" || die "release manifest is missing its ML-DSA-65 signature"
  openssl pkeyutl -verify -pubin -inkey "$TMP/release.pub" -rawin \
    -in "$TMP/manifest.json" -sigfile "$TMP/manifest.ed25519.sig" >/dev/null 2>&1 ||
    die "release manifest Ed25519 signature verification failed"
  if openssl list -signature-algorithms 2>/dev/null | grep -qi 'ML-DSA-65'; then
    openssl pkeyutl -verify -pubin -inkey "$TMP/release-mldsa65.pub" -rawin \
      -in "$TMP/manifest.json" -sigfile "$TMP/manifest.mldsa65.sig" \
      -pkeyopt "context-string:$MANIFEST_CONTEXT" >/dev/null 2>&1 ||
      die "release manifest ML-DSA-65 signature verification failed"
    log "Release signatures verified (Ed25519 + ML-DSA-65)"
  else
    warn "this OpenSSL has no ML-DSA support (needs 3.5+); verified the Ed25519 signature only"
  fi
  grep -q "\"version\":\"$VERSION\"" "$TMP/manifest.json" || die "signed manifest is for a different version"
  [ "$(manifest_sha256 checksums.txt)" = "$(sha256_of "$TMP/checksums.txt")" ] ||
    die "checksums.txt does not match the signed manifest"
}

verify_release() {
  TMP=$(mktemp -d)
  trap cleanup EXIT
  printf '%s\n' "$PUBLIC_KEY" > "$TMP/release.pub"

  log "Authenticating Observe $VERSION"
  curl -fsSL -o "$TMP/checksums.txt" "$RELEASE_URL/checksums.txt" || die "could not download checksums"
  curl -fsSL -o "$TMP/checksums.txt.sig" "$RELEASE_URL/checksums.txt.sig" || die "could not download checksum signature"
  openssl pkeyutl -verify -pubin -inkey "$TMP/release.pub" -rawin \
    -in "$TMP/checksums.txt" -sigfile "$TMP/checksums.txt.sig" >/dev/null 2>&1 ||
    die "release signature verification failed; use Homebrew if this OpenSSL lacks Ed25519 support"
  verify_manifest

  HASH_COUNT=$(awk -v asset="$ASSET" '$2 == asset || $2 == "*" asset { count++ } END { print count + 0 }' "$TMP/checksums.txt")
  [ "$HASH_COUNT" -eq 1 ] || die "expected exactly one checksum for $ASSET"
  EXPECTED_HASH=$(awk -v asset="$ASSET" '$2 == asset || $2 == "*" asset { print $1 }' "$TMP/checksums.txt")

  log "Downloading $ASSET"
  curl -fSL -o "$TMP/$ASSET" "$RELEASE_URL/$ASSET" || die "release download failed"
  ACTUAL_HASH=$(sha256_of "$TMP/$ASSET")
  [ "$ACTUAL_HASH" = "$EXPECTED_HASH" ] || die "release checksum verification failed"
  [ "$ACTUAL_HASH" = "$(manifest_sha256 "$ASSET")" ] || die "archive does not match the signed manifest"

  tar -xzf "$TMP/$ASSET" -C "$TMP"
  [ -f "$TMP/observe" ] && [ ! -L "$TMP/observe" ] || die "archive missing regular observe binary"
  [ -f "$TMP/packaging/systemd/observe.service" ] || die "archive missing systemd unit"
  chmod 0755 "$TMP/observe"
  [ "$("$TMP/observe" version)" = "observe $VERSION" ] || die "archive version does not match release tag"
}

cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then
    if [ -n "${WAS_ACTIVE:-}" ]; then
      warn "installation interrupted; restoring the previous service"
      $SUDO systemctl stop observe.service >/dev/null 2>&1 || true
    fi
    if [ -n "${SWITCHED:-}" ] && [ -f "$OBSERVE_PREFIX/observe.prev" ]; then
      $SUDO mv "$OBSERVE_PREFIX/observe.prev" "$OBSERVE_PREFIX/observe" || true
    fi
    if [ -n "${UNIT_REPLACED:-}" ]; then
      $SUDO rm -f /etc/systemd/system/.observe.service.new || true
      if [ -f "$TMP/observe.service.prev" ]; then
        $SUDO install -m 0644 "$TMP/observe.service.prev" /etc/systemd/system/observe.service || true
      else
        $SUDO rm -f /etc/systemd/system/observe.service || true
      fi
      $SUDO systemctl daemon-reload >/dev/null 2>&1 || true
    fi
    if [ -n "${WAS_ACTIVE:-}" ]; then
      $SUDO systemctl start observe.service >/dev/null 2>&1 || true
    fi
  fi
  rm -rf "${TMP:-}"
}

install_binary() {
  need_sudo
  $SUDO install -m 0755 "$TMP/observe" "$OBSERVE_PREFIX/.observe.new"
  WAS_ACTIVE=
  if [ "$OS" = linux ] && [ -z "$OBSERVE_NO_SERVICE" ] && command -v systemctl >/dev/null 2>&1 && systemctl is-active --quiet observe.service; then
    WAS_ACTIVE=1
    log "Stopping Observe through systemd"
    if ! $SUDO systemctl stop observe.service; then
      $SUDO rm -f "$OBSERVE_PREFIX/.observe.new"
      die "could not stop Observe"
    fi
  fi
  if [ -f "$OBSERVE_PREFIX/observe" ]; then
    $SUDO cp "$OBSERVE_PREFIX/observe" "$OBSERVE_PREFIX/observe.prev"
  fi
  if ! $SUDO mv "$OBSERVE_PREFIX/.observe.new" "$OBSERVE_PREFIX/observe"; then
    [ -z "${WAS_ACTIVE:-}" ] || $SUDO systemctl start observe.service || true
    die "could not install Observe"
  fi
  SWITCHED=1
}

install_service() {
  if [ "$OS" != linux ] || [ -n "$OBSERVE_NO_SERVICE" ]; then return 0; fi
  if ! command -v systemctl >/dev/null 2>&1; then
    warn "systemctl not found; skipping service installation"
    return 0
  fi

  log "Installing systemd service"
  if ! id -u observe >/dev/null 2>&1; then
    $SUDO useradd --system --home /var/lib/observe --shell /usr/sbin/nologin observe
  fi
  $SUDO mkdir -p /var/lib/observe /etc/observe
  $SUDO chown observe:observe /var/lib/observe

  if [ ! -f /etc/observe/observe.env ]; then
    JWT=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
    SALT=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
    PASS=$(head -c 12 /dev/urandom | base64 | tr -d '/+=' | cut -c1-16)
    $SUDO tee /etc/observe/observe.env >/dev/null <<EOF
OBSERVE_JWT_SECRET=$JWT
OBSERVE_SESSION_SALT=$SALT
OBSERVE_ADMIN_USER=admin
OBSERVE_ADMIN_PASSWORD=$PASS
EOF
    $SUDO chmod 0600 /etc/observe/observe.env
    $SUDO chown observe:observe /etc/observe/observe.env
    GENERATED_PASSWORD="$PASS"
  fi

  if [ -f /etc/systemd/system/observe.service ]; then
    $SUDO cp /etc/systemd/system/observe.service "$TMP/observe.service.prev"
  fi
  UNIT_REPLACED=1
  $SUDO install -m 0644 "$TMP/packaging/systemd/observe.service" /etc/systemd/system/.observe.service.new
  $SUDO mv /etc/systemd/system/.observe.service.new /etc/systemd/system/observe.service
  $SUDO systemctl daemon-reload
  $SUDO systemctl enable observe.service >/dev/null 2>&1 || true
}

restart_existing_service() {
  [ -n "${WAS_ACTIVE:-}" ] || return 0
  log "Starting Observe $VERSION"
  if $SUDO systemctl start observe.service; then
    i=0
    while [ "$i" -lt 60 ]; do
      HEALTH=$(curl -fsS "$OBSERVE_HEALTH_URL" 2>/dev/null || true)
      case "$HEALTH" in *'"status":"ok"'*) STATUS_OK=1 ;; *) STATUS_OK= ;; esac
      case "$HEALTH" in *'"version":"'"$VERSION"'"'*) VERSION_OK=1 ;; *) VERSION_OK= ;; esac
      if [ -n "$STATUS_OK" ] && [ -n "$VERSION_OK" ]; then
        SWITCHED=
        return 0
      fi
      i=$((i + 1))
      sleep 1
    done
  fi

  warn "new version failed readiness; restoring previous binary"
  $SUDO systemctl stop observe.service || true
  [ -f "$OBSERVE_PREFIX/observe.prev" ] || die "rollback binary is missing"
  $SUDO mv "$OBSERVE_PREFIX/observe.prev" "$OBSERVE_PREFIX/observe"
  $SUDO systemctl start observe.service || die "rollback restart failed"
  die "installation failed; previous version restored"
}

check_staging_path() {
  entry=$1
  if [ ! -L "$entry" ]; then
    case "$(uname -s)" in
      Darwin) metadata=$(/usr/bin/stat -f '%u %Lp' "$entry") || return 1 ;;
      Linux) metadata=$(/usr/bin/stat -c '%u %a' "$entry") || return 1 ;;
      *) return 1 ;;
    esac
    case "$metadata" in
      '0 '*[0145][0145]) return 0 ;;
    esac
  fi
  return 1
}

[ -z "${OBSERVE_MLDSA_PUBLIC_KEY+x}" ] || die "Environment signing keys are unsupported. Provision the staging verifier and pinned root."

case "$OBSERVE_CHANNEL" in
  staging)
    VERIFIER=$STAGING_DIRECTORY/observe-verify
    PROVISION='Provision the trusted observe-verify binary, staging root, and floor out of band in /usr/local/libexec/observe-staging. See the staging pilot runbook.'
    [ -f "$VERIFIER" ] && [ -x "$VERIFIER" ] || die "$PROVISION"
    entry=$VERIFIER
    while :; do
      check_staging_path "$entry" || die "$PROVISION"
      [ "$entry" != / ] || break
      entry=$(dirname "$entry")
    done
    [ "$("$VERIFIER" protocol)" = teploy-observe-manifest/v1 ] || die "$PROVISION"
    case "$0" in
      /*) INSTALLER=$0 ;;
      *) INSTALLER="$(pwd -P)/$0" ;;
    esac
    [ -f "$INSTALLER" ] || die "Save the staging installer to a file before running it."
    need_sudo
    $SUDO "$VERIFIER" preflight || die "$PROVISION"
    exec $SUDO "$VERIFIER" install --version "$OBSERVE_VERSION" --installer "$INSTALLER"
    ;;
  legacy)
    if [ -e "$STAGING_DIRECTORY" ] || [ -L "$STAGING_DIRECTORY" ]; then
      die "This host has a provisioned staging updater. Use the staging installer or observe upgrade."
    fi
    ;;
  *) die "unsupported OBSERVE_CHANNEL: $OBSERVE_CHANNEL" ;;
esac


require curl
require tar
require openssl
detect
resolve_release
verify_release
install_binary
install_service
restart_existing_service
SWITCHED=

log "Observe $VERSION installed at $OBSERVE_PREFIX/observe"
if [ "$OS" = linux ] && [ -z "$OBSERVE_NO_SERVICE" ] && command -v systemctl >/dev/null 2>&1; then
  printf 'Service: systemctl start observe\n'
  printf 'Logs:    journalctl -u observe -f\n'
fi
if [ -n "${GENERATED_PASSWORD:-}" ]; then
  printf 'Initial admin password: %s\n' "$GENERATED_PASSWORD"
fi
printf 'UI: http://%s:3000\n' "$(hostname)"
