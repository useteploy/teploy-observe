package upgrade

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

const (
	ManifestSchema  = "teploy-observe-manifest/v1"
	ManifestContext = "teploy-observe-manifest-v1"
	PilotProduct    = "teploy-observe"
	PilotChannel    = "staging"
	// StableChannel is the production channel. Its root is embedded in default
	// builds; manifests carry a longer validity window because they are
	// co-signed once per release by the offline ML-DSA-65 custodian.
	StableChannel = "stable"
	PilotPolicy   = 1
	// stableValidity bounds issued_at..expires_at for stable manifests.
	stableValidity = 3 * 366 * 24 * time.Hour
)

type Manifest struct {
	Schema        string   `json:"schema"`
	Product       string   `json:"product"`
	Channel       string   `json:"channel"`
	Version       string   `json:"version"`
	Sequence      uint64   `json:"sequence"`
	IssuedAt      string   `json:"issued_at"`
	ExpiresAt     string   `json:"expires_at"`
	PolicyVersion uint     `json:"policy_version"`
	Signers       Signers  `json:"signers"`
	Targets       []Target `json:"targets"`
}

type Signers struct {
	Ed25519 string `json:"ed25519"`
	MLDSA65 string `json:"mldsa65"`
}

type Target struct {
	Filename string `json:"filename"`
	OS       string `json:"os,omitempty"`
	Arch     string `json:"arch,omitempty"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

type RootBundle struct {
	RootEpoch   uint64    `json:"root_epoch"`
	Product     string    `json:"product"`
	Channel     string    `json:"channel"`
	PolicyFloor uint      `json:"policy_floor"`
	Keys        []RootKey `json:"keys"`
}

type RootKey struct {
	Algorithm string `json:"algorithm"`
	ID        string `json:"id"`
	Active    bool   `json:"active"`
	SPKI      []byte `json:"spki"`
}

type PilotRoot struct {
	bundle      RootBundle
	fingerprint string
	ed          ed25519.PublicKey
	pq          *mldsa65.PublicKey
	signers     Signers
}

var (
	safeTarget          = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,199}$`)
	hexDigest           = regexp.MustCompile(`^[a-f0-9]{64}$`)
	pilotVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?$`)
	mldsa65OID          = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 18}
)

func Digest(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// Round-tripping the typed value rejects duplicate and unknown fields and
// alternative spellings of identical values.
func decodeCanonical(data []byte, destination any) error {
	if len(data) > maxMetadataSize {
		return errors.New("metadata exceeds size limit")
	}
	if err := json.Unmarshal(data, destination); err != nil {
		return err
	}
	canonical, err := json.Marshal(destination)
	if err != nil {
		return err
	}
	if !bytes.Equal(canonical, data) {
		return errors.New("noncanonical JSON")
	}
	return nil
}

type publicKeyInfo struct {
	Algorithm pkix.AlgorithmIdentifier
	PublicKey asn1.BitString
}

func decodeMLDSASPKI(der []byte) (*mldsa65.PublicKey, error) {
	var info publicKeyInfo
	rest, err := asn1.Unmarshal(der, &info)
	if err != nil || len(rest) != 0 || !info.Algorithm.Algorithm.Equal(mldsa65OID) ||
		len(info.Algorithm.Parameters.FullBytes) != 0 || info.PublicKey.BitLength != mldsa65.PublicKeySize*8 {
		return nil, errors.New("invalid ML-DSA-65 SPKI")
	}
	canonical, err := asn1.Marshal(info)
	if err != nil || !bytes.Equal(canonical, der) {
		return nil, errors.New("noncanonical ML-DSA-65 SPKI")
	}
	key := new(mldsa65.PublicKey)
	return key, key.UnmarshalBinary(info.PublicKey.Bytes)
}

// ParsePilotRoot parses a staging root bundle.
func ParsePilotRoot(data []byte) (*PilotRoot, error) {
	return parseRoot(data, PilotChannel)
}

// ParseStableRoot parses a production (stable channel) root bundle.
func ParseStableRoot(data []byte) (*PilotRoot, error) {
	return parseRoot(data, StableChannel)
}

// ParseReleaseRoot parses a root bundle for either channel. It is used by the
// publishing tools, which operate on whichever root they are handed.
func ParseReleaseRoot(data []byte) (*PilotRoot, error) {
	if root, err := parseRoot(data, StableChannel); err == nil {
		return root, nil
	}
	return parseRoot(data, PilotChannel)
}

// Fingerprint is the lowercase hex SHA-256 of the exact root bytes.
func (r *PilotRoot) Fingerprint() string { return r.fingerprint }

// Channel is the release channel the root authorizes.
func (r *PilotRoot) Channel() string { return r.bundle.Channel }

// Ed25519Key is the active Ed25519 publisher key.
func (r *PilotRoot) Ed25519Key() ed25519.PublicKey { return r.ed }

func parseRoot(data []byte, channel string) (*PilotRoot, error) {
	root := &PilotRoot{fingerprint: Digest(data)}
	if err := decodeCanonical(data, &root.bundle); err != nil {
		return nil, fmt.Errorf("invalid staging root: %w", err)
	}
	b := root.bundle
	if b.Product != PilotProduct || b.Channel != channel || b.RootEpoch == 0 || b.PolicyFloor != PilotPolicy {
		return nil, fmt.Errorf("unsupported %s root", channel)
	}
	seen := make(map[string]bool)
	for _, entry := range b.Keys {
		if entry.ID != Digest(entry.SPKI) || seen[entry.ID] {
			return nil, errors.New("invalid or duplicate root key ID")
		}
		seen[entry.ID] = true
		switch entry.Algorithm {
		case "ed25519":
			parsed, err := x509.ParsePKIXPublicKey(entry.SPKI)
			key, ok := parsed.(ed25519.PublicKey)
			if err != nil || !ok {
				return nil, errors.New("invalid Ed25519 SPKI")
			}
			canonical, err := x509.MarshalPKIXPublicKey(key)
			if err != nil || !bytes.Equal(canonical, entry.SPKI) {
				return nil, errors.New("noncanonical Ed25519 SPKI")
			}
			if entry.Active {
				if root.ed != nil {
					return nil, errors.New("multiple active Ed25519 keys")
				}
				root.ed, root.signers.Ed25519 = key, entry.ID
			}
		case "mldsa65":
			key, err := decodeMLDSASPKI(entry.SPKI)
			if err != nil {
				return nil, err
			}
			if entry.Active {
				if root.pq != nil {
					return nil, errors.New("multiple active ML-DSA-65 keys")
				}
				root.pq, root.signers.MLDSA65 = key, entry.ID
			}
		default:
			return nil, errors.New("unknown root key algorithm")
		}
	}
	if root.ed == nil || root.pq == nil {
		return nil, fmt.Errorf("%s root requires both active keys", b.Channel)
	}
	return root, nil
}

func parsePilotVersion(s string) (Version, error) {
	v, err := ParseVersion(s)
	if err != nil || !pilotVersionPattern.MatchString(s) || v.String() != s {
		return Version{}, errors.New("invalid canonical staging version")
	}
	for _, part := range strings.Split(v.Suffix, ".") {
		if len(part) > 1 && part[0] == '0' && strings.Trim(part, "0123456789") == "" {
			return Version{}, errors.New("numeric prerelease identifier has leading zeros")
		}
	}
	return v, nil
}

func utcSecond(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil || t.UTC().Format(time.RFC3339) != s {
		return time.Time{}, errors.New("timestamp must use RFC3339 UTC whole seconds")
	}
	return t, nil
}

func (r *PilotRoot) parseManifest(data []byte, now time.Time) (Manifest, error) {
	var m Manifest
	if err := decodeCanonical(data, &m); err != nil {
		return m, err
	}
	if m.Schema != ManifestSchema || m.Product != PilotProduct || m.Channel != r.bundle.Channel ||
		m.Sequence == 0 || m.PolicyVersion != PilotPolicy || m.PolicyVersion < r.bundle.PolicyFloor ||
		m.Signers != r.signers {
		return m, fmt.Errorf("invalid %s manifest scope, sequence, policy, or signers", r.bundle.Channel)
	}
	if _, err := parsePilotVersion(m.Version); err != nil {
		return m, err
	}
	if err := m.checkFreshness(now, r.bundle.Channel); err != nil {
		return m, err
	}
	seen := make(map[string]bool)
	archives := 0
	for _, target := range m.Targets {
		if !safeTarget.MatchString(target.Filename) || !hexDigest.MatchString(target.SHA256) ||
			target.Size <= 0 || target.Size > maxArchiveSize || seen[target.Filename] {
			return m, fmt.Errorf("invalid or duplicate target %q", target.Filename)
		}
		seen[target.Filename] = true
		switch target.Filename {
		case "checksums.txt", "install.sh":
			if target.OS != "" || target.Arch != "" || target.Size > maxMetadataSize {
				return m, errors.New("invalid installer or checksum target")
			}
		default:
			if !target.isObserveArchive() && target.OS == "" && target.Arch == "" {
				continue
			}
			if (target.OS != "darwin" && target.OS != "linux") || (target.Arch != "amd64" && target.Arch != "arm64") {
				return m, errors.New("unsupported staging target platform")
			}
			if target.Filename != observeArchiveFilename(m.Version, target.OS, target.Arch) {
				return m, fmt.Errorf("staging archive filename disagrees with signed version or platform: %s", target.Filename)
			}
			archives++
		}
	}
	if !seen["install.sh"] || !seen["checksums.txt"] {
		return m, errors.New("staging manifest requires install.sh and checksums.txt")
	}
	if archives == 0 {
		return m, errors.New("staging manifest requires an Observe archive")
	}
	return m, nil
}

func (t Target) isObserveArchive() bool {
	return strings.HasPrefix(t.Filename, "observe_") && strings.HasSuffix(t.Filename, ".tar.gz")
}

func (m Manifest) checkFreshness(now time.Time, channel string) error {
	issued, err := utcSecond(m.IssuedAt)
	if err != nil {
		return err
	}
	expires, err := utcSecond(m.ExpiresAt)
	if err != nil {
		return err
	}
	window := 7 * 24 * time.Hour
	if channel == StableChannel {
		window = stableValidity
	}
	if !expires.After(issued) || !expires.After(now) || issued.After(now.Add(5*time.Minute)) || expires.Sub(issued) > window {
		return fmt.Errorf("%s manifest violates freshness policy", channel)
	}
	return nil
}

func (r *PilotRoot) VerifyManifest(data, edSignature, pqSignature []byte, now time.Time) (Manifest, error) {
	if !ed25519.Verify(r.ed, data, edSignature) {
		return Manifest{}, errors.New("invalid Ed25519 manifest signature")
	}
	if len(pqSignature) != mldsa65.SignatureSize || !mldsa65.Verify(r.pq, data, []byte(ManifestContext), pqSignature) {
		return Manifest{}, errors.New("invalid ML-DSA-65 manifest signature")
	}
	return r.parseManifest(data, now)
}

func (t Target) Verify(data []byte) error {
	if int64(len(data)) != t.Size || Digest(data) != t.SHA256 {
		return fmt.Errorf("size or digest mismatch for %s", t.Filename)
	}
	return nil
}
