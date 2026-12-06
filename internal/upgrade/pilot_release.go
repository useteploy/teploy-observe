package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

const (
	PilotManifestFile = "manifest.json"
	PilotEdSignature  = "manifest.ed25519.sig"
	PilotPQSignature  = "manifest.mldsa65.sig"
)

type pilotRelease struct {
	manifest Manifest
	digest   string
	base     string
	client   *ReleaseClient
}

func fetchPilotRelease(ctx context.Context, baseURL, requested string, root *PilotRoot) (*pilotRelease, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid staging release URL")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) {
		return nil, errors.New("staging releases require HTTPS or loopback HTTP")
	}
	if requested == "" {
		requested = "latest"
	}
	if requested != "latest" {
		v, err := parsePilotVersion(strings.TrimPrefix(requested, "v"))
		if err != nil {
			return nil, err
		}
		requested = "v" + v.String()
	}
	base := strings.TrimRight(baseURL, "/") + "/" + requested
	client := &ReleaseClient{HTTPClient: &http.Client{
		Timeout: 2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("staging release redirects are prohibited")
		},
	}}
	raw, err := client.getLimited(ctx, base+"/"+PilotManifestFile, maxMetadataSize)
	if err != nil {
		return nil, err
	}
	ed, err := client.getLimited(ctx, base+"/"+PilotEdSignature, 64)
	if err != nil {
		return nil, err
	}
	pq, err := client.getLimited(ctx, base+"/"+PilotPQSignature, mldsa65.SignatureSize)
	if err != nil {
		return nil, err
	}
	m, err := root.VerifyManifest(raw, ed, pq, time.Now())
	if err != nil {
		return nil, err
	}
	if requested != "latest" && requested != "v"+m.Version {
		return nil, errors.New("staging manifest version differs from requested version")
	}
	return &pilotRelease{manifest: m, digest: Digest(raw), base: base, client: client}, nil
}

func (r *pilotRelease) target(name string) (Target, error) {
	for _, t := range r.manifest.Targets {
		if t.Filename == name {
			return t, nil
		}
	}
	return Target{}, fmt.Errorf("staging manifest missing %s", name)
}

func (r *pilotRelease) download(ctx context.Context, t Target) ([]byte, error) {
	data, err := r.client.getLimited(ctx, r.base+"/"+t.Filename, t.Size)
	if err != nil {
		return nil, err
	}
	return data, t.Verify(data)
}

func (r *pilotRelease) prepare(ctx context.Context, installer string) (*PreparedRelease, error) {
	v, _ := parsePilotVersion(r.manifest.Version)
	asset, err := archiveName(v)
	if err != nil {
		return nil, err
	}
	t, err := r.target(asset)
	if err != nil {
		return nil, err
	}
	if t.OS != runtime.GOOS || t.Arch != runtime.GOARCH {
		return nil, errors.New("staging archive platform mismatch")
	}
	script, _ := r.target("install.sh")
	checksums, _ := r.target("checksums.txt")
	if installer != "" {
		f, err := os.Open(installer)
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(f, script.Size+1))
		closeErr := f.Close()
		if err := errors.Join(readErr, closeErr, script.Verify(data)); err != nil {
			return nil, err
		}
	}
	if _, err := r.download(ctx, script); err != nil {
		return nil, err
	}
	sums, err := r.download(ctx, checksums)
	if err != nil {
		return nil, err
	}
	sum, err := checksumFor(sums, asset)
	if err != nil || fmt.Sprintf("%x", sum) != t.SHA256 {
		return nil, errors.New("legacy checksum conflicts with staging manifest")
	}
	body, err := r.download(ctx, t)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "observe-staging-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	candidate := filepath.Join(dir, "observe")
	if err := extractPilotBinary(bytes.NewReader(body), candidate); err != nil {
		cleanup()
		return nil, err
	}
	if err := checkPilotCandidate(candidate, r.manifest); err != nil {
		cleanup()
		return nil, err
	}
	return &PreparedRelease{Version: v, BinaryPath: candidate, cleanup: cleanup}, nil
}

func extractPilotBinary(input io.Reader, destination string) error {
	gz, err := gzip.NewReader(input)
	if err != nil {
		return err
	}
	defer gz.Close()
	bounded := &io.LimitedReader{R: gz, N: maxArchiveSize + 1}
	tr := tar.NewReader(bounded)
	seen := make(map[string]bool)
	for {
		h, err := tr.Next()
		if bounded.N == 0 {
			return errors.New("staging archive exceeds expansion limit")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(strings.TrimSuffix(h.Name, "/"), "./")
		if name == "." && h.Typeflag == tar.TypeDir {
			continue
		}
		if name == "" || path.Clean(name) != name || strings.HasPrefix(name, "../") || name == ".." ||
			strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || seen[name] {
			return fmt.Errorf("unsafe or duplicate archive entry %q", h.Name)
		}
		seen[name] = true
		if h.Typeflag == tar.TypeDir && name != "observe" {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size > maxArchiveSize {
			return fmt.Errorf("invalid archive entry %q", h.Name)
		}
		if name != "observe" {
			continue
		}
		f, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		if bounded.N == 0 {
			_ = f.Close()
			return errors.New("staging archive exceeds expansion limit")
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	if _, err := io.Copy(io.Discard, bounded); err != nil {
		return err
	}
	if bounded.N == 0 {
		return errors.New("staging archive exceeds expansion limit")
	}
	if !seen["observe"] {
		return errors.New("staging archive lacks observe")
	}
	return nil
}

func checkPilotCandidate(binary string, manifest Manifest) error {
	info, err := buildinfo.ReadFile(binary)
	if err != nil {
		return fmt.Errorf("read candidate build metadata: %w", err)
	}
	if info.Path != "github.com/useteploy/teploy-observe/cmd/observe" {
		return errors.New("candidate build metadata is not Observe")
	}
	settings := make(map[string]string)
	for _, entry := range info.Settings {
		settings[entry.Key] = entry.Value
	}
	if settings["GOOS"] != runtime.GOOS || settings["GOARCH"] != runtime.GOARCH ||
		settings["-tags"] != "observe_staging" || manifest.PolicyVersion != PilotPolicy {
		return errors.New("candidate platform or update policy mismatch")
	}
	// Keep the version setting exact so it can be read without executing the binary.
	want := "-X main.version=" + manifest.Version
	if settings["-ldflags"] != want {
		return errors.New("candidate build version mismatch")
	}
	return nil
}
