package upgrade

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

// stableRootJSON is the production (stable channel) root bundle: the online
// Ed25519 publisher key (the same key that signs the legacy checksums.txt)
// and the offline ML-DSA-65 co-signing key. Rotating it requires a release.
//
//go:embed stable-root.json
var stableRootJSON []byte

// StableRootSHA256 pins the embedded root bytes; a test checks it.
const StableRootSHA256 = "2e3166b00de81cdb473c65d8aefb47f9c42929b6ef28371074a3ef869a6ff16d"

// requireDualSignature is the staged rollout switch. Release N (the first
// release whose updater understands dual signatures) accepts a release that
// carries a valid dual-signed manifest (both signatures required) and still
// accepts legacy Ed25519-only releases, so installed clients can always reach
// N. Release N+1 sets this to true, after which a release without a valid
// Ed25519 + ML-DSA-65 manifest is refused.
const requireDualSignature = false

// Release authentication modes reported by AuthenticateRelease.
const (
	ModeDual   = "dual-ed25519-mldsa65"
	ModeLegacy = "legacy-ed25519"
)

// ErrNotFound marks a release file that the source does not have.
var ErrNotFound = errors.New("release file not found")

// StableRoot parses the embedded production root.
func StableRoot() (*PilotRoot, error) {
	if Digest(stableRootJSON) != StableRootSHA256 {
		return nil, errors.New("embedded stable root digest mismatch")
	}
	return ParseStableRoot(stableRootJSON)
}

// ReleaseSource returns the bytes of one named release file, at most limit
// bytes, or an error wrapping ErrNotFound if the release lacks the file.
type ReleaseSource func(ctx context.Context, name string, limit int64) ([]byte, error)

// DirSource reads release files from a local directory (used by
// `observe verify-release` and the release gate).
func DirSource(dir string) ReleaseSource {
	return func(_ context.Context, name string, limit int64) ([]byte, error) {
		data, err := readPilotFile(filepath.Join(dir, name), limit)
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w", name, ErrNotFound)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return data, nil
	}
}

// AuthenticateRelease authenticates checksums.txt for version and returns the
// signed SHA-256 of asset. The legacy checksums.txt.sig must always verify
// under the root's active Ed25519 key (older clients rely on it). When the
// release carries manifest.json, both manifest.ed25519.sig and
// manifest.mldsa65.sig are required and must verify under the root, the
// manifest must name exactly this version, and checksums.txt and asset must
// match the signed manifest targets. A release without a manifest is accepted
// only while requireDualSignature is false.
func AuthenticateRelease(ctx context.Context, get ReleaseSource, root *PilotRoot, version Version, asset string, now time.Time) ([sha256.Size]byte, string, error) {
	return authenticateRelease(ctx, get, root, version, asset, now, requireDualSignature)
}

func authenticateRelease(ctx context.Context, get ReleaseSource, root *PilotRoot, version Version, asset string, now time.Time, requireDual bool) ([sha256.Size]byte, string, error) {
	var none [sha256.Size]byte
	if root == nil || root.Channel() != StableChannel {
		return none, "", errors.New("stable release root required")
	}
	checksums, err := get(ctx, "checksums.txt", maxMetadataSize)
	if err != nil {
		return none, "", fmt.Errorf("download checksums: %w", err)
	}
	signature, err := get(ctx, "checksums.txt.sig", ed25519.SignatureSize+1)
	if err != nil {
		return none, "", fmt.Errorf("download checksum signature: %w", err)
	}
	if err := VerifyChecksums(checksums, signature, root.Ed25519Key()); err != nil {
		return none, "", err
	}
	want, err := checksumFor(checksums, asset)
	if err != nil {
		return none, "", err
	}
	raw, err := get(ctx, PilotManifestFile, maxMetadataSize)
	if errors.Is(err, ErrNotFound) {
		if requireDual {
			return none, "", errors.New("release lacks the required dual-signed manifest.json")
		}
		return want, ModeLegacy, nil
	}
	if err != nil {
		return none, "", fmt.Errorf("download manifest: %w", err)
	}
	edSig, err := get(ctx, PilotEdSignature, ed25519.SignatureSize)
	if err != nil {
		return none, "", fmt.Errorf("dual-signed release requires %s: %w", PilotEdSignature, err)
	}
	pqSig, err := get(ctx, PilotPQSignature, mldsa65.SignatureSize)
	if err != nil {
		return none, "", fmt.Errorf("dual-signed release requires %s: %w", PilotPQSignature, err)
	}
	m, err := root.VerifyManifest(raw, edSig, pqSig, now)
	if err != nil {
		return none, "", err
	}
	if m.Version != version.String() {
		return none, "", fmt.Errorf("signed manifest version %s differs from release %s", m.Version, version)
	}
	var sumsTarget, assetTarget *Target
	for i := range m.Targets {
		switch m.Targets[i].Filename {
		case "checksums.txt":
			sumsTarget = &m.Targets[i]
		case asset:
			assetTarget = &m.Targets[i]
		}
	}
	if sumsTarget == nil || assetTarget == nil {
		return none, "", fmt.Errorf("signed manifest does not cover checksums.txt and %s", asset)
	}
	if err := sumsTarget.Verify(checksums); err != nil {
		return none, "", err
	}
	if fmt.Sprintf("%x", want) != assetTarget.SHA256 {
		return none, "", errors.New("legacy checksum conflicts with signed manifest")
	}
	return want, ModeDual, nil
}

// ArchiveName is the release archive for this platform and version.
func ArchiveName(v Version) (string, error) { return archiveName(v) }
