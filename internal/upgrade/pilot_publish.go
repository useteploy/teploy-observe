package upgrade

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

type OfflineApproval struct {
	SourceRevision string `json:"source_revision"`
	ManifestSHA256 string `json:"manifest_sha256"`
}

var revisionPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)

func (r *PilotRoot) SignEd25519(raw []byte, key ed25519.PrivateKey, now time.Time) ([]byte, error) {
	if _, err := r.parseManifest(raw, now); err != nil {
		return nil, err
	}
	if len(key) != ed25519.PrivateKeySize || !r.ed.Equal(key.Public()) {
		return nil, errors.New("publisher key is not the active staging Ed25519 key")
	}
	return ed25519.Sign(key, raw), nil
}

func (r *PilotRoot) CoSign(raw, edSignature, approvalData, seed []byte, revision, artifacts string, now time.Time) ([]byte, error) {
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
	for _, target := range m.Targets {
		data, err := readPilotFile(filepath.Join(artifacts, target.Filename), target.Size)
		if err != nil {
			return nil, err
		}
		if err := target.Verify(data); err != nil {
			return nil, err
		}
	}
	if len(seed) != mldsa65.SeedSize {
		return nil, errors.New("invalid ML-DSA-65 seed length")
	}
	pk, key := mldsa65.NewKeyFromSeed((*[mldsa65.SeedSize]byte)(seed))
	if !r.pq.Equal(pk) {
		return nil, errors.New("co-signer key is not the active staging ML-DSA-65 key")
	}
	signature := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(key, raw, []byte(ManifestContext), true, signature); err != nil {
		return nil, err
	}
	return signature, nil
}
