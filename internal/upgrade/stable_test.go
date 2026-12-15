package upgrade

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// stableRootFor builds a stable root whose active Ed25519 key is ed and whose
// ML-DSA-65 key is freshly generated (and discarded).
func stableRootFor(t *testing.T, ed ed25519.PublicKey) *PilotRoot {
	t.Helper()
	f := newStableFixture(t)
	edDER, err := x509.MarshalPKIXPublicKey(ed)
	if err != nil {
		t.Fatal(err)
	}
	f.bundle.Keys[0] = fixtureKey("ed25519", edDER, true)
	root, err := ParseStableRoot(marshalFixture(t, f.bundle))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func newStableFixture(t *testing.T) pilotFixture {
	t.Helper()
	f := newPilotFixture(t)
	f.bundle.Channel = StableChannel
	root, err := ParseStableRoot(marshalFixture(t, f.bundle))
	if err != nil {
		t.Fatal(err)
	}
	f.root = root
	f.manifest.Channel = StableChannel
	f.manifest.Signers = root.signers
	return f
}

func TestStableRootEmbedded(t *testing.T) {
	root, err := StableRoot()
	if err != nil {
		t.Fatal(err)
	}
	if root.Fingerprint() != StableRootSHA256 || root.Channel() != StableChannel {
		t.Fatal("embedded stable root fingerprint or channel mismatch")
	}
	if bytes.HasSuffix(stableRootJSON, []byte("\n")) {
		t.Fatal("stable root must not end with a newline")
	}
	publicPEM, err := os.ReadFile("../../packaging/release-signing-mldsa65.pub")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(publicPEM)
	if block == nil {
		t.Fatal("packaged ML-DSA-65 key is not PEM")
	}
	key, err := decodeMLDSASPKI(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !key.Equal(root.pq) {
		t.Fatal("packaged ML-DSA-65 key differs from the embedded stable root")
	}
	if _, err := ParsePilotRoot(stableRootJSON); err == nil {
		t.Fatal("stable root must not parse as a staging root")
	}
	if requireDualSignature {
		t.Log("dual signatures are mandatory")
	}
}

type stableRelease struct {
	files   map[string][]byte
	version Version
	asset   string
}

func (r stableRelease) source() ReleaseSource {
	return func(_ context.Context, name string, limit int64) ([]byte, error) {
		data, ok := r.files[name]
		if !ok {
			return nil, fmt.Errorf("%s: %w", name, ErrNotFound)
		}
		if int64(len(data)) > limit {
			return nil, errors.New("response exceeds size limit")
		}
		return data, nil
	}
}

func buildStableRelease(t *testing.T, f pilotFixture, mutate func(*Manifest)) stableRelease {
	t.Helper()
	v, _ := ParseVersion(f.manifest.Version)
	asset, err := archiveName(v)
	if err != nil {
		t.Fatal(err)
	}
	archive := fixtureArchive(t, []byte("binary"))
	sums := []byte(fmt.Sprintf("%s  %s\n", Digest(archive), asset))
	m := f.manifest
	m.Targets = []Target{
		{Filename: "install.sh", Size: 1, SHA256: Digest([]byte("i"))},
		{Filename: "checksums.txt", Size: int64(len(sums)), SHA256: Digest(sums)},
		{Filename: asset, OS: runtime.GOOS, Arch: runtime.GOARCH, Size: int64(len(archive)), SHA256: Digest(archive)},
	}
	if mutate != nil {
		mutate(&m)
	}
	raw := marshalFixture(t, m)
	edSig, pqSig := signFixture(t, f, raw, ManifestContext)
	return stableRelease{version: v, asset: asset, files: map[string][]byte{
		"checksums.txt": sums, "checksums.txt.sig": ed25519.Sign(f.ed, sums),
		PilotManifestFile: raw, PilotEdSignature: edSig, PilotPQSignature: pqSig, asset: archive,
	}}
}

func TestAuthenticateReleaseDualAndLegacy(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("release does not target this OS")
	}
	f := newStableFixture(t)
	other := newStableFixture(t)
	now := f.now
	auth := func(r stableRelease, requireDual bool) (string, error) {
		_, mode, err := authenticateRelease(context.Background(), r.source(), f.root, r.version, r.asset, now, requireDual)
		return mode, err
	}
	valid := buildStableRelease(t, f, nil)
	if mode, err := auth(valid, false); err != nil || mode != ModeDual {
		t.Fatalf("dual release: mode %q err %v", mode, err)
	}
	if mode, err := auth(valid, true); err != nil || mode != ModeDual {
		t.Fatalf("dual release when required: mode %q err %v", mode, err)
	}

	legacy := buildStableRelease(t, f, nil)
	for _, name := range []string{PilotManifestFile, PilotEdSignature, PilotPQSignature} {
		delete(legacy.files, name)
	}
	if mode, err := auth(legacy, false); err != nil || mode != ModeLegacy {
		t.Fatalf("legacy release during rollout: mode %q err %v", mode, err)
	}
	if _, err := auth(legacy, true); err == nil || !strings.Contains(err.Error(), "dual-signed manifest") {
		t.Fatalf("legacy release once dual is required: %v", err)
	}

	cases := map[string]struct {
		edit func(*stableRelease)
		want string
	}{
		"ed25519 only": {func(r *stableRelease) { delete(r.files, PilotPQSignature) }, PilotPQSignature},
		"ml-dsa only":  {func(r *stableRelease) { delete(r.files, PilotEdSignature) }, PilotEdSignature},
		"bad ed25519": {func(r *stableRelease) {
			r.files[PilotEdSignature] = buildStableRelease(t, other, nil).files[PilotEdSignature]
		}, "invalid Ed25519 manifest signature"},
		"bad ml-dsa": {func(r *stableRelease) {
			r.files[PilotPQSignature] = buildStableRelease(t, other, nil).files[PilotPQSignature]
		}, "invalid ML-DSA-65 manifest signature"},
		"bad legacy":       {func(r *stableRelease) { r.files["checksums.txt.sig"] = make([]byte, ed25519.SignatureSize) }, "checksum signature verification failed"},
		"missing legacy":   {func(r *stableRelease) { delete(r.files, "checksums.txt.sig") }, "checksum signature"},
		"truncated ml-dsa": {func(r *stableRelease) { r.files[PilotPQSignature] = r.files[PilotPQSignature][:10] }, "invalid ML-DSA-65 manifest signature"},
		"oversized ml-dsa": {func(r *stableRelease) { r.files[PilotPQSignature] = append(r.files[PilotPQSignature], 0) }, "size limit"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := buildStableRelease(t, f, nil)
			tc.edit(&r)
			if _, err := auth(r, false); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}

	manifestCases := map[string]struct {
		mutate func(*Manifest)
		want   string
	}{
		"staging channel": {func(m *Manifest) { m.Channel = PilotChannel }, "invalid stable manifest scope"},
		"other version":   {func(m *Manifest) { m.Version = "2.2.0" }, "disagrees with signed version"},
		"checksums drift": {func(m *Manifest) { m.Targets[1].SHA256 = Digest([]byte("x")) }, "size or digest mismatch"},
		"asset drift":     {func(m *Manifest) { m.Targets[2].SHA256 = Digest([]byte("x")) }, "conflicts with signed manifest"},
		"expired": {func(m *Manifest) {
			m.IssuedAt = now.Add(-2 * time.Hour).Format(time.RFC3339)
			m.ExpiresAt = now.Add(-time.Hour).Format(time.RFC3339)
		}, "freshness policy"},
		"window too long": {func(m *Manifest) { m.ExpiresAt = now.Add(stableValidity + time.Hour).Format(time.RFC3339) }, "freshness policy"},
	}
	for name, tc := range manifestCases {
		t.Run(name, func(t *testing.T) {
			r := buildStableRelease(t, f, tc.mutate)
			if _, err := auth(r, false); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}

	// A staging root must never authorize stable releases.
	if _, _, err := authenticateRelease(context.Background(), valid.source(), newPilotFixture(t).root, valid.version, valid.asset, now, false); err == nil {
		t.Fatal("staging root accepted for a stable release")
	}
}

func TestReleaseClientPrepareDual(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("release does not target this OS")
	}
	f := newStableFixture(t)
	f.manifest.Version = "1.2.3"
	archive := testArchive(t, "observe", "#!/bin/sh\necho 'observe 1.2.3'\n", tar.TypeReg)
	r := buildStableReleaseWithArchive(t, f, archive)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/releases/latest" {
			_, _ = w.Write([]byte(`{"tag_name":"v1.2.3"}`))
			return
		}
		name := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		if data, ok := r.files[name]; ok {
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, req)
	}))
	defer server.Close()
	client := &ReleaseClient{HTTPClient: server.Client(), APIURL: server.URL + "/api",
		DownloadBaseURL: server.URL + "/download", Root: f.root, Now: func() time.Time { return f.now }}
	current, _ := ParseVersion("1.0.0")
	release, err := client.Prepare(context.Background(), "latest", current)
	if err != nil {
		t.Fatal(err)
	}
	release.Close()
	if client.LastMode != ModeDual {
		t.Fatalf("mode %q, want dual", client.LastMode)
	}
	delete(r.files, PilotPQSignature)
	if _, err := client.Prepare(context.Background(), "latest", current); err == nil || !strings.Contains(err.Error(), PilotPQSignature) {
		t.Fatalf("ed25519-only manifest accepted: %v", err)
	}
}

func buildStableReleaseWithArchive(t *testing.T, f pilotFixture, archive []byte) stableRelease {
	t.Helper()
	r := buildStableRelease(t, f, nil)
	sums := []byte(fmt.Sprintf("%s  %s\n", Digest(archive), r.asset))
	var m Manifest
	if err := decodeCanonical(r.files[PilotManifestFile], &m); err != nil {
		t.Fatal(err)
	}
	m.Targets[1] = Target{Filename: "checksums.txt", Size: int64(len(sums)), SHA256: Digest(sums)}
	m.Targets[2].Size, m.Targets[2].SHA256 = int64(len(archive)), Digest(archive)
	raw := marshalFixture(t, m)
	edSig, pqSig := signFixture(t, f, raw, ManifestContext)
	r.files["checksums.txt"], r.files["checksums.txt.sig"] = sums, ed25519.Sign(f.ed, sums)
	r.files[PilotManifestFile], r.files[PilotEdSignature], r.files[PilotPQSignature] = raw, edSig, pqSig
	r.files[r.asset] = archive
	return r
}

// TestStableEmitGateFixture writes the stable-release gate fixtures used by
// scripts/gate-stable-release.sh for one proposed archive. Each case is a
// release directory signed by temporary stable-channel keys; cases.txt lists
// the expected `observe verify-release` outcome for each.
func TestStableEmitGateFixture(t *testing.T) {
	dir := os.Getenv("OBSERVE_STABLE_GATE_DIR")
	if dir == "" {
		t.Skip("stable gate fixture output not requested")
	}
	filename := os.Getenv("OBSERVE_STABLE_GATE_ARCHIVE")
	version := os.Getenv("OBSERVE_STABLE_GATE_VERSION")
	goos, goarch := os.Getenv("OBSERVE_STABLE_GATE_OS"), os.Getenv("OBSERVE_STABLE_GATE_ARCH")
	if _, err := parsePilotVersion(version); err != nil {
		t.Fatal(err)
	}
	asset := observeArchiveFilename(version, goos, goarch)
	if filepath.Base(filename) != asset {
		t.Fatalf("archive %s does not match %s", filename, asset)
	}
	archive, err := readPilotFile(filename, maxArchiveSize)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := archiveExecutableDigest(archive)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(dir, "receipt.json"), marshalFixture(t, gateReceipt{
		Filename: asset, ArchiveSHA256: Digest(archive), ExecutableSHA256: digest, PolicyVersion: PilotPolicy,
	}))
	f := newStableFixture(t)
	other := newStableFixture(t)
	writeFixture(t, filepath.Join(dir, "root.json"), marshalFixture(t, f.bundle))
	now := f.now

	build := func(signer pilotFixture, mutate func(*Manifest), sums []byte) map[string][]byte {
		if sums == nil {
			sums = []byte(fmt.Sprintf("%s  %s\n", Digest(archive), asset))
		}
		m := signer.manifest
		m.Version = version
		m.Targets = []Target{
			{Filename: "install.sh", Size: 1, SHA256: Digest([]byte("i"))},
			{Filename: "checksums.txt", Size: int64(len(sums)), SHA256: Digest(sums)},
			{Filename: asset, OS: goos, Arch: goarch, Size: int64(len(archive)), SHA256: Digest(archive)},
		}
		if mutate != nil {
			mutate(&m)
		}
		raw := marshalFixture(t, m)
		edSig, pqSig := signFixture(t, signer, raw, ManifestContext)
		return map[string][]byte{"checksums.txt": sums, "checksums.txt.sig": ed25519.Sign(f.ed, sums),
			PilotManifestFile: raw, PilotEdSignature: edSig, PilotPQSignature: pqSig, asset: archive}
	}
	type gateCase struct {
		label, outcome string
		files          map[string][]byte
	}
	var cases []gateCase
	add := func(label, outcome string, files map[string][]byte) {
		cases = append(cases, gateCase{label, outcome, files})
	}
	add("dual", "accept|mode="+ModeDual, build(f, nil, nil))
	legacy := build(f, nil, nil)
	delete(legacy, PilotManifestFile)
	delete(legacy, PilotEdSignature)
	delete(legacy, PilotPQSignature)
	if requireDualSignature {
		add("legacy", "reject|release lacks the required dual-signed manifest.json", legacy)
	} else {
		add("legacy", "accept|mode="+ModeLegacy, legacy)
	}
	edOnly := build(f, nil, nil)
	delete(edOnly, PilotPQSignature)
	add("ed25519-only", "reject|"+PilotPQSignature, edOnly)
	pqOnly := build(f, nil, nil)
	delete(pqOnly, PilotEdSignature)
	add("mldsa-only", "reject|"+PilotEdSignature, pqOnly)
	badEd := build(f, nil, nil)
	badEd[PilotEdSignature] = build(other, nil, nil)[PilotEdSignature]
	add("bad-ed25519", "reject|invalid Ed25519 manifest signature", badEd)
	badPQ := build(f, nil, nil)
	badPQ[PilotPQSignature] = build(other, nil, nil)[PilotPQSignature]
	add("bad-mldsa", "reject|invalid ML-DSA-65 manifest signature", badPQ)
	badLegacy := build(f, nil, nil)
	badLegacy["checksums.txt.sig"] = make([]byte, ed25519.SignatureSize)
	add("bad-legacy", "reject|checksum signature verification failed", badLegacy)
	add("staging-scope", "reject|invalid stable manifest scope", build(f, func(m *Manifest) { m.Channel = PilotChannel }, nil))
	add("expired", "reject|freshness policy", build(f, func(m *Manifest) {
		m.IssuedAt = now.Add(-2 * time.Hour).Format(time.RFC3339)
		m.ExpiresAt = now.Add(-time.Hour).Format(time.RFC3339)
	}, nil))
	tampered := build(f, nil, nil)
	tamperedSums := append([]byte(fmt.Sprintf("%s  extra.tar.gz\n", Digest([]byte("x")))), tampered["checksums.txt"]...)
	tampered["checksums.txt"], tampered["checksums.txt.sig"] = tamperedSums, ed25519.Sign(f.ed, tamperedSums)
	add("unsigned-checksums", "reject|size or digest mismatch", tampered)

	var index strings.Builder
	for _, c := range cases {
		caseDir := filepath.Join(dir, c.label)
		if err := os.Mkdir(caseDir, 0700); err != nil {
			t.Fatal(err)
		}
		for name, data := range c.files {
			writeFixture(t, filepath.Join(caseDir, name), data)
		}
		fmt.Fprintf(&index, "%s|%s\n", c.label, c.outcome)
	}
	writeFixture(t, filepath.Join(dir, "cases.txt"), []byte(index.String()))
}
