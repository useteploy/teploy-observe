# Stable release signing (Ed25519 + ML-DSA-65)

Production (stable channel) releases carry, next to the legacy
`checksums.txt` and `checksums.txt.sig`, a canonical `manifest.json` signed by
two keys listed in the embedded root `internal/upgrade/stable-root.json`
(SHA-256 pinned as `StableRootSHA256`):

- `manifest.ed25519.sig`: the online Ed25519 publisher key. It is the same key
  that signs `checksums.txt` (`packaging/release-signing.pub`), held only in the
  `observe-release` GitHub Environment secret `OBSERVE_RELEASE_SIGNING_KEY`
  (required reviewer: the owner).
- `manifest.mldsa65.sig`: the offline ML-DSA-65 master
  (`packaging/release-signing-mldsa65.pub`), pure ML-DSA-65 with context
  `teploy-observe-manifest-v1`. The seed never touches CI; it is kept in the
  owner's password manager ("Release Signing – Observe root (ML-DSA-65)").

The manifest binds the version, `install.sh`, `checksums.txt` and every
archive by size and SHA-256. Stable manifests are valid for three years.

## Verifier rollout

`observe upgrade` always verifies the legacy `checksums.txt.sig`. When a
release has `manifest.json`, both manifest signatures are required, the
signed version must equal the release, and `checksums.txt` and the archive
must match the signed targets. v0.2.4 (release N) still accepts a release
without a manifest, so every installed client can update to it.
`requireDualSignature` in `internal/upgrade/stable.go` flips to `true` in the
next release (N+1); from then on a release without a valid dual-signed
manifest is refused. Every release from v0.2.4 on is dual-signed.
`scripts/install.sh` keeps verifying the Ed25519 checksum signature.

## Cutting a release

1. Tag `vX.Y.Z` on `main`. `release.yml` runs CI assurance, then waits for
   approval of the `observe-release` environment (Actions run page, "Review
   deployments", tick `observe-release`, "Approve and deploy").
2. GoReleaser publishes a **draft** release (plus GHCR images and the
   Homebrew cask), builds `manifest.json` with
   `observe-release manifest`, signs it with `observe-release sign-ed`, and
   attaches `manifest.json` and `manifest.ed25519.sig` to the draft.
3. Offline custodian, on a checkout of the tag with Docker available:

   ```sh
   umask 077; xxd -r -p > /secure/observe.seed   # paste the hex seed, Ctrl-D
   scripts/cosign-stable-release.sh vX.Y.Z /secure/observe.seed --publish
   rm -P /secure/observe.seed
   ```

   The script runs the release gate (`scripts/gate-stable-release.sh`) on the
   exact draft archives, writes the approval (tag commit, manifest digest,
   gate digest), co-signs, verifies both signatures with `observe-release
   verify`, `observe verify-release` and OpenSSL, uploads
   `manifest.mldsa65.sig` and `gate.json`, and publishes the draft.

## Release gate

`scripts/gate-stable-release.sh RECEIPTS ARCHIVE...` extracts each proposed
archive's `observe` and runs that executable's `observe verify-release`
(the code path `observe upgrade` uses) against fixtures signed by temporary
stable keys: it must accept a dual-signed and a legacy release and reject a
manifest missing either signature, a bad signature on either algorithm, a bad
legacy signature, a staging-scoped manifest, an expired manifest and
checksums not covered by the manifest. It also checks the executable's
version and embedded root digest. Linux archives run under Docker, darwin
archives natively on macOS. `observe-release cosign` refuses to sign without
a passing receipt for every archive in the manifest.

## Manual verification

```sh
openssl pkeyutl -verify -pubin -inkey packaging/release-signing.pub -rawin \
  -in manifest.json -sigfile manifest.ed25519.sig
openssl pkeyutl -verify -pubin -inkey packaging/release-signing-mldsa65.pub \
  -pkeyopt context-string:teploy-observe-manifest-v1 \
  -in manifest.json -sigfile manifest.mldsa65.sig
observe verify-release DIR VERSION   # embedded root, this platform's archive
```

## Rotation

Rotate by shipping a new `stable-root.json` (higher `root_epoch`, new active
key, old key inactive) in a release that the current root still signs.
