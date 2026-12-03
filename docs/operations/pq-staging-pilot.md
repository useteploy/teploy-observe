# Observe dual-signature staging pilot

Staging release directories serve `manifest.json`, `manifest.ed25519.sig`,
`manifest.mldsa65.sig`, and the files listed in the manifest. Sign the exact
manifest bytes with ordinary Ed25519 and pure ML-DSA-65. The ML-DSA-65 context
is the ASCII string `teploy-observe-manifest-v1`. Both detached signatures
are raw bytes. Keep the legacy `checksums.txt.sig` for legacy clients.

## Build and provision

Build the trusted bootstrap verifier offline with
`GOPROXY=off go build -mod=vendor -o observe-verify ./cmd/observe-verify`.
Build each staging candidate with
`GOPROXY=off go build -mod=vendor -tags=observe_staging -ldflags="-X main.version=2.1.0" -o observe ./cmd/observe`,
substituting the canonical release version. The verifier reads this build
metadata without running the downloaded executable.

An administrator provisions the verifier, staging root and configuration
out of band under `/usr/local/libexec/observe-staging`. The verifier and all
parent directories must be root-owned and free of group or other write
permissions. Install the verifier with mode 0755 and both JSON files with
mode 0644. Verify their digests against the separately authenticated
provisioning record. The pilot still requires provisioned staging keys and a
trusted distribution process for the verifier itself.

Serialize the root with the fields in this order and omit the trailing newline.

```json
{"root_epoch":1,"product":"teploy-observe","channel":"staging","policy_floor":1,"keys":[]}
```

Populate `keys` with objects ordered as `algorithm`, `id`, `active`,
`spki`. The algorithms are `ed25519` and `mldsa65`. Use one active key per
algorithm and optional inactive backups. Encode the DER SubjectPublicKeyInfo as
standard padded base64 for `spki`. Compute `id` as lowercase hex SHA-256 of
the raw DER bytes.

The administrator sets `config.json` from the authenticated provisioning
record. Use the actual root file digest in `root_sha256`.

```json
{"root_epoch":1,"root_sha256":"ROOT_SHA256","release_url":"https://staging.example/observe","binary_path":"/usr/local/bin/observe"}
```

The release base serves `latest/` and `vVERSION/` directly. Redirects are
rejected. HTTPS is required except for a loopback HTTP fixture.

For a fresh staging host with the configured binary path absent, run
`sudo /usr/local/libexec/observe-staging/observe-verify init` once. Save the
installer to a file using the trusted provisioning channel and invoke it with
`OBSERVE_CHANNEL=staging OBSERVE_VERSION=2.1.0 sh ./install.sh`. Set
`OBSERVE_VERSION=latest` to install the latest release. The installer checks
its own on-disk bytes against the signed installer target. Both invocations
enforce the same freshness rules. The pilot installer provisions the binary.
Set up and start the staging service separately before using
`sudo /usr/local/bin/observe upgrade --service observe.service` on Linux.
The legacy installer invocation remains `sh ./install.sh` on hosts without
staging provisioning. The staging path uses the Go verifier on systems with
older OpenSSL or LibreSSL.

## Publish and co-sign

The canonical manifest encoding is compact Go JSON with struct field order
from `internal/upgrade/manifest.go`, no trailing newline, UTC whole-second
timestamps, and lowercase hex digests. Supply neutral targets for
`install.sh` and `checksums.txt` and platform-qualified targets for Observe
archives. The archive naming convention uses `x86_64` for the Go architecture
`amd64`. Bind exact release file sizes and SHA-256 digests.

Build the publisher with `GOPROXY=off go build -mod=vendor ./cmd/observe-release`.
The publisher uses an Ed25519 PKCS#8 key. The offline custodian uses a
32-byte ML-DSA-65 seed and an independently authenticated approval containing
`source_revision` followed by `manifest_sha256`. The approval associates
the reviewed source commit and reviewed manifest bytes. The co-signer checks
the supplied revision, publisher signature and manifest digest against that
approval and rehashes each artifact before signing with fresh randomness.

```sh
observe-release sign-ed root.json manifest.json publisher.pkcs8 manifest.ed25519.sig
observe-release cosign root.json manifest.json manifest.ed25519.sig offline.seed approval.json "$APPROVED_REVISION" artifact-dir manifest.mldsa65.sig
observe-release verify root.json manifest.json manifest.ed25519.sig manifest.mldsa65.sig
scripts/test-pq-staging-pilot.sh
```

Run the acceptance harness with OpenSSL 3.5 or later and Docker. It creates
temporary staging keys and runs actual candidate binaries against a loopback
server in a disposable Linux container. The container uses a fixture systemd
command and fixture health endpoint for the service transitions.

## Rotation and recovery

Provision an authenticated higher-epoch root and its matching configuration
out of band, then run
`sudo /usr/local/libexec/observe-staging/observe-verify pin-root` to persist
the new epoch before accepting releases. Retain the existing floor and
resume with a fresh manifest at a higher sequence. Mark compromised keys
inactive and activate only the approved replacements. A restored inactive
backup can become the active key for its algorithm in a new root epoch.

The root-owned state directory is mode 0700 and floor and journal files are
mode 0600. Use `observe upgrade --rollback` to restore the recorded
last-known-good binary through systemd while retaining the release floor.
A missing or corrupt floor requires restoring administrator-verified
state from backup before resuming. Keep a trusted copy of the state,
including rollback binaries, and the matching installed binary. Preserve
the pending journal if an update is interrupted so the next invocation
can reconcile the installed binary and floor.
