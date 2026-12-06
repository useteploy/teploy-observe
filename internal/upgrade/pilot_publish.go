package upgrade

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

type OfflineApproval struct {
	SourceRevision string `json:"source_revision"`
	ManifestSHA256 string `json:"manifest_sha256"`
	GateSHA256     string `json:"gate_sha256"`
}

type gateReceipt struct {
	Filename         string `json:"filename"`
	ArchiveSHA256    string `json:"archive_sha256"`
	ExecutableSHA256 string `json:"executable_sha256"`
	PolicyVersion    uint   `json:"policy_version"`
	Passed           bool   `json:"passed"`
}

func archiveExecutableDigest(data []byte) (string, error) {
	dir, err := os.MkdirTemp("", "observe-gate-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	binary := filepath.Join(dir, "observe")
	if err := extractPilotBinary(bytes.NewReader(data), binary); err != nil {
		return "", err
	}
	return pilotBinaryDigest(binary)
}

var revisionPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)

func (r *PilotRoot) SignEd25519(raw []byte, key ed25519.PrivateKey, now time.Time) ([]byte, error) {
	if _, err := r.parseManifest(raw, now); err != nil {
		return nil, err
	}
	if len(key) != ed25519.PrivateKeySize || !r.ed.Equal(key.Public()) {
		return nil, errors.New("publisher key is not the root's active Ed25519 key")
	}
	return ed25519.Sign(key, raw), nil
}

func (r *PilotRoot) CoSign(raw, edSignature, approvalData, gateData, seed []byte, revision, artifacts string, now time.Time) ([]byte, error) {
	m, err := r.parseManifest(raw, now)
	if err != nil {
		return nil, err
	}
	if !ed25519.Verify(r.ed, raw, edSignature) {
		return nil, errors.New("valid publisher signature required")
	}
	var approval OfflineApproval
	if err := decodeCanonical(approvalData, &approval); err != nil {
		return nil, fmt.Errorf("offline approval required: %w", err)
	}
	if !revisionPattern.MatchString(revision) || approval.SourceRevision != revision || approval.ManifestSHA256 != Digest(raw) {
		return nil, errors.New("offline approval differs from the supplied source revision or manifest")
	}
	var receipts []gateReceipt
	if err := decodeCanonical(gateData, &receipts); err != nil || approval.GateSHA256 != Digest(gateData) {
		return nil, errors.New("approved release gate receipt required")
	}
	byFilename := make(map[string]gateReceipt)
	for _, receipt := range receipts {
		if _, duplicate := byFilename[receipt.Filename]; duplicate {
			return nil, errors.New("duplicate release gate receipt")
		}
		byFilename[receipt.Filename] = receipt
	}
	for _, target := range m.Targets {
		data, err := readPilotFile(filepath.Join(artifacts, target.Filename), target.Size)
		if err != nil {
			return nil, err
		}
		if err := target.Verify(data); err != nil {
			return nil, err
		}
		if !target.isObserveArchive() {
			continue
		}
		receipt := byFilename[target.Filename]
		if !receipt.Passed || receipt.ArchiveSHA256 != target.SHA256 || receipt.PolicyVersion != m.PolicyVersion {
			return nil, fmt.Errorf("missing or mismatched passing gate receipt for %s", target.Filename)
		}
		digest, err := archiveExecutableDigest(data)
		if err != nil {
			return nil, fmt.Errorf("inspect gated archive %s: %w", target.Filename, err)
		}
		if digest != receipt.ExecutableSHA256 {
			return nil, fmt.Errorf("gate executable digest mismatch for %s", target.Filename)
		}
		delete(byFilename, target.Filename)
	}
	if len(byFilename) != 0 {
		return nil, errors.New("release gate receipt includes an unexpected archive")
	}
	if len(seed) != mldsa65.SeedSize {
		return nil, errors.New("invalid ML-DSA-65 seed length")
	}
	pk, key := mldsa65.NewKeyFromSeed((*[mldsa65.SeedSize]byte)(seed))
	if !r.pq.Equal(pk) {
		return nil, errors.New("co-signer key is not the root's active ML-DSA-65 key")
	}
	signature := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(key, raw, []byte(ManifestContext), true, signature); err != nil {
		return nil, err
	}
	return signature, nil
}

// BuildManifest assembles the canonical manifest for version from the release
// files in dir: install.sh, checksums.txt and every observe_VERSION_OS_ARCH
// archive present for the supported platforms. Stable manifests are valid for
// three years, staging manifests for six days.
func (r *PilotRoot) BuildManifest(version, dir string, now time.Time) ([]byte, error) {
	if _, err := parsePilotVersion(version); err != nil {
		return nil, err
	}
	issued := now.UTC().Truncate(time.Second)
	validity := 6 * 24 * time.Hour
	if r.bundle.Channel == StableChannel {
		validity = 3 * 365 * 24 * time.Hour
	}
	m := Manifest{
		Schema: ManifestSchema, Product: PilotProduct, Channel: r.bundle.Channel, Version: version,
		Sequence: uint64(issued.Unix()), IssuedAt: issued.Format(time.RFC3339),
		ExpiresAt: issued.Add(validity).Format(time.RFC3339), PolicyVersion: PilotPolicy, Signers: r.signers,
	}
	add := func(name, goos, goarch string, limit int64, required bool) error {
		data, err := readPilotFile(filepath.Join(dir, name), limit)
		if errors.Is(err, os.ErrNotExist) && !required {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		m.Targets = append(m.Targets, Target{Filename: name, OS: goos, Arch: goarch, Size: int64(len(data)), SHA256: Digest(data)})
		return nil
	}
	if err := add("install.sh", "", "", maxMetadataSize, true); err != nil {
		return nil, err
	}
	if err := add("checksums.txt", "", "", maxMetadataSize, true); err != nil {
		return nil, err
	}
	for _, goos := range []string{"darwin", "linux"} {
		for _, goarch := range []string{"amd64", "arm64"} {
			if err := add(observeArchiveFilename(version, goos, goarch), goos, goarch, maxArchiveSize, false); err != nil {
				return nil, err
			}
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if _, err := r.parseManifest(raw, now); err != nil {
		return nil, err
	}
	return raw, nil
}
