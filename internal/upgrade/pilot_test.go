package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

type pilotFixture struct {
	root     *PilotRoot
	bundle   RootBundle
	ed       ed25519.PrivateKey
	pq       *mldsa65.PrivateKey
	seed     [mldsa65.SeedSize]byte
	manifest Manifest
	now      time.Time
}

func marshalFixture(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func pqSPKI(t *testing.T, key *mldsa65.PublicKey) []byte {
	t.Helper()
	der, err := asn1.Marshal(publicKeyInfo{
		Algorithm: pkix.AlgorithmIdentifier{Algorithm: mldsa65OID},
		PublicKey: asn1.BitString{Bytes: key.Bytes(), BitLength: mldsa65.PublicKeySize * 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func fixtureKey(algorithm string, der []byte, active bool) RootKey {
	return RootKey{Algorithm: algorithm, ID: Digest(der), Active: active, SPKI: der}
}

func writeFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func newPilotFixture(t *testing.T) pilotFixture {
	t.Helper()
	ed, edSecret, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edDER, err := x509.MarshalPKIXPublicKey(ed)
	if err != nil {
		t.Fatal(err)
	}
	var seed [mldsa65.SeedSize]byte
	if _, err := rand.Read(seed[:]); err != nil {
		t.Fatal(err)
	}
	pq, pqSecret := mldsa65.NewKeyFromSeed(&seed)
	b := RootBundle{RootEpoch: 1, Product: PilotProduct, Channel: PilotChannel, PolicyFloor: PilotPolicy,
		Keys: []RootKey{fixtureKey("ed25519", edDER, true), fixtureKey("mldsa65", pqSPKI(t, pq), true)}}
	r, err := ParsePilotRoot(marshalFixture(t, b))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	return pilotFixture{root: r, bundle: b, ed: edSecret, pq: pqSecret, seed: seed, now: now, manifest: Manifest{
		Schema: ManifestSchema, Product: PilotProduct, Channel: PilotChannel,
		Version: "2.1.0", Sequence: 2, IssuedAt: now.Format(time.RFC3339),
		ExpiresAt: now.Add(time.Hour).Format(time.RFC3339), PolicyVersion: PilotPolicy, Signers: r.signers,
		Targets: []Target{{Filename: "install.sh", Size: 1, SHA256: Digest([]byte("i"))},
			{Filename: "checksums.txt", Size: 1, SHA256: Digest([]byte("c"))}},
	}}
}

func signFixture(t *testing.T, f pilotFixture, raw []byte, context string) ([]byte, []byte) {
	t.Helper()
	pq := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(f.pq, raw, []byte(context), false, pq); err != nil {
		t.Fatal(err)
	}
	return ed25519.Sign(f.ed, raw), pq
}

func TestPilotManifestRejections(t *testing.T) {
	f := newPilotFixture(t)
	other := newPilotFixture(t)
	raw := marshalFixture(t, f.manifest)
	ed, pq := signFixture(t, f, raw, ManifestContext)
	if _, err := f.root.VerifyManifest(raw, ed, pq, f.now); err != nil {
		t.Fatal(err)
	}
	wrongEd, wrongPQ := signFixture(t, other, raw, ManifestContext)
	_, legacyPQ := signFixture(t, f, raw, "teploy-observe-release-v1")
	for _, test := range []struct {
		name        string
		raw, ed, pq []byte
	}{
		{"missing Ed", raw, nil, pq}, {"missing PQ", raw, ed, nil}, {"truncated PQ", raw, ed, pq[:10]},
		{"truncated Ed", raw, ed[:10], pq}, {"wrong Ed", raw, wrongEd, pq}, {"wrong PQ", raw, ed, wrongPQ},
		{"wrong role", raw, pq, ed}, {"legacy context", raw, ed, legacyPQ}, {"modified bytes", append(bytes.Clone(raw), ' '), ed, pq},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := f.root.VerifyManifest(test.raw, test.ed, test.pq, f.now); err == nil {
				t.Fatal("accepted invalid staging signature")
			}
		})
	}
	changes := map[string]func(*Manifest){
		"schema":               func(m *Manifest) { m.Schema = "manifest/v2" },
		"product":              func(m *Manifest) { m.Product = "observe-other" },
		"cross-channel":        func(m *Manifest) { m.Channel = "production" },
		"wrong signer":         func(m *Manifest) { m.Signers = other.root.signers },
		"duplicate target":     func(m *Manifest) { m.Targets = append(m.Targets, m.Targets[0]) },
		"unsafe filename":      func(m *Manifest) { m.Targets[0].Filename = "../install.sh" },
		"unsupported platform": func(m *Manifest) { m.Targets[0].OS = "windows" },
		"oversize":             func(m *Manifest) { m.Targets[0].Size = maxArchiveSize + 1 },
		"version":              func(m *Manifest) { m.Version = "2.1.0-01" },
		"expired": func(m *Manifest) {
			m.IssuedAt = f.now.Add(-time.Hour).Format(time.RFC3339)
			m.ExpiresAt = f.now.Format(time.RFC3339)
		},
		"future":           func(m *Manifest) { m.IssuedAt = f.now.Add(301 * time.Second).Format(time.RFC3339) },
		"long validity":    func(m *Manifest) { m.ExpiresAt = f.now.Add(7*24*time.Hour + time.Second).Format(time.RFC3339) },
		"policy downgrade": func(m *Manifest) { m.PolicyVersion = 0 },
	}
	reject := func(t *testing.T, raw []byte) {
		t.Helper()
		ed, pq := signFixture(t, f, raw, ManifestContext)
		if _, err := f.root.VerifyManifest(raw, ed, pq, f.now); err == nil {
			t.Fatal("accepted invalid signed metadata")
		}
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			m := f.manifest
			m.Targets = append([]Target(nil), m.Targets...)
			change(&m)
			reject(t, marshalFixture(t, m))
		})
	}
	for _, test := range []struct{ name, body string }{
		{"duplicate field", strings.Replace(string(raw), `"sequence":2`, `"sequence":2,"sequence":2`, 1)},
		{"escaped field", strings.Replace(string(raw), `"sequence"`, `"seque\u006ece"`, 1)},
		{"whitespace", " " + string(raw)},
		{"key order", strings.Replace(string(raw), `"version":"2.1.0","sequence":2`, `"sequence":2,"version":"2.1.0"`, 1)},
		{"trailing data", string(raw) + "{}"},
	} {
		t.Run(test.name, func(t *testing.T) { reject(t, []byte(test.body)) })
	}
	for _, issued := range []time.Time{f.now, f.now.Add(5 * time.Minute)} {
		m := f.manifest
		m.IssuedAt = issued.Format(time.RFC3339)
		m.ExpiresAt = issued.Add(7 * 24 * time.Hour).Format(time.RFC3339)
		raw := marshalFixture(t, m)
		ed, pq := signFixture(t, f, raw, ManifestContext)
		if _, err := f.root.VerifyManifest(raw, ed, pq, f.now); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPilotCustodyAndRotation(t *testing.T) {
	f := newPilotFixture(t)
	backup := newPilotFixture(t)
	raw := marshalFixture(t, f.manifest)
	ed, err := f.root.SignEd25519(raw, f.ed, f.now)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "install.sh"), []byte("i"))
	writeFixture(t, filepath.Join(dir, "checksums.txt"), []byte("c"))
	revision := strings.Repeat("a", 40)
	approval := marshalFixture(t, OfflineApproval{SourceRevision: revision, ManifestSHA256: Digest(raw)})
	if _, err := f.root.CoSign(raw, ed, nil, f.seed[:], revision, dir, f.now); err == nil {
		t.Fatal("signed without offline approval")
	}
	if _, err := f.root.CoSign(raw, nil, approval, f.seed[:], revision, dir, f.now); err == nil {
		t.Fatal("signed without publisher")
	}
	if _, err := f.root.CoSign(raw, ed, approval, backup.seed[:], revision, dir, f.now); err == nil {
		t.Fatal("signed with wrong key")
	}
	if _, err := f.root.CoSign(raw, ed, approval, f.seed[:], strings.Repeat("b", 40), dir, f.now); err == nil {
		t.Fatal("signed wrong revision")
	}
	pq, err := f.root.CoSign(raw, ed, approval, f.seed[:], revision, dir, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.root.VerifyManifest(raw, ed, pq, f.now); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(dir, "install.sh"), []byte("x"))
	if _, err := f.root.CoSign(raw, ed, approval, f.seed[:], revision, dir, f.now); err == nil {
		t.Fatal("signed wrong artifact")
	}
	for i, name := range []string{"ed25519", "mldsa65"} {
		t.Run(name, func(t *testing.T) {
			b := f.bundle
			b.Keys = append([]RootKey(nil), b.Keys...)
			spare := backup.bundle.Keys[i]
			spare.Active = false
			b.Keys = append(b.Keys, spare)
			root, err := ParsePilotRoot(marshalFixture(t, b))
			if err != nil {
				t.Fatal(err)
			}
			m := f.manifest
			if i == 0 {
				m.Signers.Ed25519 = spare.ID
			} else {
				m.Signers.MLDSA65 = spare.ID
			}
			altered := marshalFixture(t, m)
			keys := f
			if i == 0 {
				keys.ed = backup.ed
			} else {
				keys.pq = backup.pq
			}
			altEd, altPQ := signFixture(t, keys, altered, ManifestContext)
			if _, err := root.VerifyManifest(altered, altEd, altPQ, f.now); err == nil {
				t.Fatal("inactive backup was authorized")
			}
			b.RootEpoch++
			b.Keys[i].Active = false
			b.Keys[2].Active = true
			rotated, err := ParsePilotRoot(marshalFixture(t, b))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rotated.VerifyManifest(raw, ed, pq, f.now); err == nil {
				t.Fatal("superseded key was authorized")
			}
			if _, err := rotated.VerifyManifest(altered, altEd, altPQ, f.now); err != nil {
				t.Fatal(err)
			}
			if err := (&Pilot{Root: root}).checkFloor(pilotFloor{RootEpoch: b.RootEpoch, RootSHA256: rotated.fingerprint}); err == nil {
				t.Fatal("superseded root was authorized")
			}
		})
	}
}

func TestPilotReplayFloor(t *testing.T) {
	f := newPilotFixture(t)
	p := Pilot{Root: f.root}
	r := pilotRelease{manifest: f.manifest, digest: Digest(marshalFixture(t, f.manifest))}
	floor, err := p.nextFloor(pilotFloor{}, &r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.nextFloor(floor, &r); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		seq     uint64
		version string
		policy  uint
	}{
		{1, "2.0.0", 1}, {2, "2.1.0", 1}, {3, "2.0.0", 1}, {3, "2.1.0", 0},
	} {
		r.manifest.Sequence, r.manifest.Version, r.manifest.PolicyVersion = test.seq, test.version, test.policy
		r.digest = Digest([]byte("different"))
		if _, err := p.nextFloor(floor, &r); err == nil {
			t.Fatalf("accepted %+v", test)
		}
	}
	r.manifest = f.manifest
	r.manifest.Sequence++
	if _, err := p.nextFloor(floor, &r); err != nil {
		t.Fatal(err)
	}
}

func TestPilotHTTPFailures(t *testing.T) {
	f := newPilotFixture(t)
	manifest := f.manifest
	raw := marshalFixture(t, manifest)
	ed, pq := signFixture(t, f, raw, ManifestContext)
	files := map[string][]byte{PilotManifestFile: raw, PilotEdSignature: ed, PilotPQSignature: pq}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/redirect/") {
			http.Redirect(w, r, "/latest/"+PilotManifestFile, http.StatusFound)
			return
		}
		body, ok := files[filepath.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer server.Close()
	if _, err := fetchPilotRelease(context.Background(), server.URL, "latest", f.root); err != nil {
		t.Fatal(err)
	}
	if _, err := fetchPilotRelease(context.Background(), server.URL, "2.1.1", f.root); err == nil {
		t.Fatal("wrong pinned version accepted")
	}
	if _, err := fetchPilotRelease(context.Background(), server.URL+"/redirect", "latest", f.root); err == nil {
		t.Fatal("redirect accepted")
	}
	manifest.IssuedAt = f.now.Add(-2 * time.Hour).Format(time.RFC3339)
	manifest.ExpiresAt = f.now.Add(-time.Hour).Format(time.RFC3339)
	raw = marshalFixture(t, manifest)
	ed, pq = signFixture(t, f, raw, ManifestContext)
	files[PilotManifestFile], files[PilotEdSignature], files[PilotPQSignature] = raw, ed, pq
	for _, version := range []string{"latest", "2.1.0"} {
		if _, err := fetchPilotRelease(context.Background(), server.URL, version, f.root); err == nil {
			t.Fatal("expired release accepted")
		}
	}
}

func TestPilotArchiveAndTarget(t *testing.T) {
	for _, name := range []string{"../observe", "/observe", "bin/../observe", "bin\\observe"} {
		var buffer bytes.Buffer
		gz := gzip.NewWriter(&buffer)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "observe")
		if err := extractPilotBinary(&buffer, path); err == nil {
			t.Fatalf("extracted %q", name)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("rejected archive wrote candidate")
		}
	}
	target := Target{Filename: "install.sh", Size: 1, SHA256: Digest([]byte("i"))}
	for _, body := range []string{"", "ii", "x"} {
		if err := target.Verify([]byte(body)); err == nil {
			t.Fatalf("accepted %q", body)
		}
	}
}

func TestPilotOpenSSLInterop(t *testing.T) {
	openssl := os.Getenv("OBSERVE_TEST_OPENSSL")
	if openssl == "" {
		t.Skip("set OBSERVE_TEST_OPENSSL to an OpenSSL 3.5+ executable")
	}
	dir := t.TempDir()
	run := func(ok bool, args ...string) {
		t.Helper()
		cmd := exec.Command(openssl, args...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		if (err == nil) != ok {
			t.Fatalf("OpenSSL %v: %v\n%s", args, err, output)
		}
	}
	f := newPilotFixture(t)
	raw := marshalFixture(t, f.manifest)
	writeFixture(t, filepath.Join(dir, "manifest"), raw)
	writeFixture(t, filepath.Join(dir, "altered"), append(bytes.Clone(raw), ' '))
	writeFixture(t, filepath.Join(dir, "circl.der"), f.bundle.Keys[1].SPKI)
	_, pq := signFixture(t, f, raw, ManifestContext)
	writeFixture(t, filepath.Join(dir, "circl.sig"), pq)
	run(true, "genpkey", "-algorithm", "ML-DSA-65", "-out", "openssl.pem")
	run(true, "pkey", "-in", "openssl.pem", "-pubout", "-outform", "DER", "-out", "openssl.der")
	run(true, "pkeyutl", "-sign", "-inkey", "openssl.pem", "-in", "manifest", "-out", "openssl.sig", "-pkeyopt", "context-string:"+ManifestContext)
	der, err := os.ReadFile(filepath.Join(dir, "openssl.der"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := decodeMLDSASPKI(der)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := os.ReadFile(filepath.Join(dir, "openssl.sig"))
	if err != nil {
		t.Fatal(err)
	}
	if !mldsa65.Verify(key, raw, []byte(ManifestContext), sig) ||
		mldsa65.Verify(key, raw, []byte("wrong"), sig) ||
		mldsa65.Verify(key, append(bytes.Clone(raw), ' '), []byte(ManifestContext), sig) {
		t.Fatal("unexpected CIRCL verification result")
	}
	verify := func(ok bool, input, context string) {
		run(ok, "pkeyutl", "-verify", "-pubin", "-inkey", "circl.der", "-keyform", "DER", "-in", input, "-sigfile", "circl.sig", "-pkeyopt", "context-string:"+context)
	}
	verify(true, "manifest", ManifestContext)
	verify(false, "altered", ManifestContext)
	verify(false, "manifest", "wrong")
}

// TestPilotEmitFixture creates temporary staging assets for the Linux harness.
func TestPilotEmitFixture(t *testing.T) {
	dir := os.Getenv("OBSERVE_TEST_FIXTURE")
	if dir == "" {
		t.Skip("acceptance fixture output not requested")
	}
	f := newPilotFixture(t)
	script, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	arch := os.Getenv("OBSERVE_TEST_FIXTURE_ARCH")
	fileArch := arch
	if arch == "amd64" {
		fileArch = "x86_64"
	}
	for _, test := range []struct {
		label, version, binary string
		sequence               uint64
	}{
		{"bootstrap", "2.0.0", "initial", 1},
		{"upgrade", "2.1.0", "candidate", 2},
		{"single", "2.2.0", "next", 3},
		{"downgrade", "2.0.0", "initial", 4},
		{"policy", "2.2.0", "next", 4},
		{"expired", "2.2.0", "next", 4},
	} {
		release := filepath.Join(dir, "releases", test.label)
		if err := os.MkdirAll(release, 0755); err != nil {
			t.Fatal(err)
		}
		payload, err := os.ReadFile(filepath.Join(dir, "observe-"+test.binary))
		if err != nil {
			t.Fatal(err)
		}
		var compressed bytes.Buffer
		gz := gzip.NewWriter(&compressed)
		tarball := tar.NewWriter(gz)
		if err := tarball.WriteHeader(&tar.Header{Name: "observe", Mode: 0755, Size: int64(len(payload))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tarball.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := tarball.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		asset := "observe_" + test.version + "_linux_" + fileArch + ".tar.gz"
		sums := []byte(Digest(compressed.Bytes()) + "  " + asset + "\n")
		m := f.manifest
		m.Version, m.Sequence = test.version, test.sequence
		m.Targets = []Target{
			{Filename: "install.sh", Size: int64(len(script)), SHA256: Digest(script)},
			{Filename: "checksums.txt", Size: int64(len(sums)), SHA256: Digest(sums)},
			{Filename: asset, OS: "linux", Arch: arch, Size: int64(compressed.Len()), SHA256: Digest(compressed.Bytes())},
		}
		writeFixture(t, filepath.Join(release, "install.sh"), script)
		writeFixture(t, filepath.Join(release, "checksums.txt"), sums)
		writeFixture(t, filepath.Join(release, asset), compressed.Bytes())
		switch test.label {
		case "policy":
			m.PolicyVersion = 0
		case "expired":
			m.IssuedAt = f.now.Add(-2 * time.Hour).Format(time.RFC3339)
			m.ExpiresAt = f.now.Add(-time.Hour).Format(time.RFC3339)
		}
		raw := marshalFixture(t, m)
		ed, pq := signFixture(t, f, raw, ManifestContext)
		if test.label == "bootstrap" || test.label == "upgrade" {
			revision := strings.Repeat("a", 40)
			approval := marshalFixture(t, OfflineApproval{SourceRevision: revision, ManifestSHA256: Digest(raw)})
			ed, err = f.root.SignEd25519(raw, f.ed, f.now)
			if err != nil {
				t.Fatal(err)
			}
			pq, err = f.root.CoSign(raw, ed, approval, f.seed[:], revision, release, f.now)
			if err != nil {
				t.Fatal(err)
			}
		}
		writeFixture(t, filepath.Join(release, PilotManifestFile), raw)
		writeFixture(t, filepath.Join(release, PilotEdSignature), ed)
		if test.label != "single" {
			writeFixture(t, filepath.Join(release, PilotPQSignature), pq)
		}
	}
	writeFixture(t, filepath.Join(dir, "root.json"), marshalFixture(t, f.bundle))
	writeFixture(t, filepath.Join(dir, "config.json"), marshalFixture(t, PilotConfig{
		RootEpoch: f.bundle.RootEpoch, RootSHA256: f.root.fingerprint,
		ReleaseURL: "http://127.0.0.1:18080", BinaryPath: "/pilot/observe",
	}))
	writeFixture(t, filepath.Join(dir, "install.sh"), script)
}

func TestPilotPreparedCandidate(t *testing.T) {
	binary := os.Getenv("OBSERVE_TEST_CANDIDATE")
	if binary == "" {
		t.Skip("compiled native candidate not supplied")
	}
	payload, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	f := newPilotFixture(t)
	m := f.manifest
	v, _ := parsePilotVersion(m.Version)
	name, err := archiveName(v)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tr := tar.NewWriter(gz)
	if err := tr.WriteHeader(&tar.Header{Name: "observe", Mode: 0755, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sums := []byte(Digest(archive.Bytes()) + "  " + name + "\n")
	m.Targets = []Target{
		{Filename: "install.sh", Size: int64(len(script)), SHA256: Digest(script)},
		{Filename: "checksums.txt", Size: int64(len(sums)), SHA256: Digest(sums)},
		{Filename: name, Size: int64(archive.Len()), SHA256: Digest(archive.Bytes()), OS: runtime.GOOS, Arch: runtime.GOARCH},
	}
	raw := marshalFixture(t, m)
	ed, pq := signFixture(t, f, raw, ManifestContext)
	for _, bad := range []string{PilotManifestFile, PilotEdSignature, PilotPQSignature, "install.sh", "checksums.txt", name, "wrong pin", ""} {
		t.Run("candidate "+bad, func(t *testing.T) {
			files := map[string][]byte{
				PilotManifestFile: raw, PilotEdSignature: ed, PilotPQSignature: pq,
				"install.sh": script, "checksums.txt": sums, name: archive.Bytes(),
			}
			if body, ok := files[bad]; ok {
				changed := bytes.Clone(body)
				changed[len(changed)-1] ^= 1
				files[bad] = changed
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, ok := files[filepath.Base(r.URL.Path)]
				if !ok {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write(body)
			}))
			defer server.Close()
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			p := &Pilot{Config: PilotConfig{BinaryPath: filepath.Join(dir, "observe"), ReleaseURL: server.URL}, Root: f.root, dir: dir}
			floor := pilotFloor{RootEpoch: f.bundle.RootEpoch, RootSHA256: f.root.fingerprint, PolicyVersion: PilotPolicy}
			if err := writePilotJSON(dir, "floor.json", floor); err != nil {
				t.Fatal(err)
			}
			installer := filepath.Join(dir, "install.sh")
			writeFixture(t, installer, script)
			request := "latest"
			if bad == "wrong pin" {
				request = "2.1.1"
			}
			err := p.run(context.Background(), request, installer, nil, "", false)
			if bad != "" {
				if err == nil {
					t.Fatal("accepted altered release")
				}
				assertPilotState(t, p, floor)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := p.readFloor()
			if err != nil {
				t.Fatal(err)
			}
			if accepted.Sequence != m.Sequence || accepted.ManifestSHA256 != Digest(raw) ||
				accepted.InstalledSHA256 != Digest(payload) {
				t.Fatalf("unexpected accepted floor: %+v", accepted)
			}
			assertPilotState(t, p, accepted)
			if err := p.run(context.Background(), request, installer, nil, "", false); err != nil {
				t.Fatal(err)
			}
			assertPilotState(t, p, accepted)
		})
	}
}
