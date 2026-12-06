package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const PilotDirectory = "/usr/local/libexec/observe-staging"

type PilotConfig struct {
	RootEpoch  uint64 `json:"root_epoch"`
	RootSHA256 string `json:"root_sha256"`
	ReleaseURL string `json:"release_url"`
	BinaryPath string `json:"binary_path"`
}

type pilotFloor struct {
	RootEpoch            uint64 `json:"root_epoch"`
	RootSHA256           string `json:"root_sha256"`
	Sequence             uint64 `json:"sequence"`
	ManifestSHA256       string `json:"manifest_sha256"`
	Version              string `json:"version"`
	PolicyVersion        uint   `json:"policy_version"`
	InstalledSHA256      string `json:"installed_sha256"`
	InstalledVersion     string `json:"installed_version"`
	LastKnownGoodSHA256  string `json:"last_known_good_sha256"`
	LastKnownGoodVersion string `json:"last_known_good_version"`
}

type Pilot struct {
	Config PilotConfig
	Root   *PilotRoot
	dir    string
}

func trustedPath(path string, directory bool) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("staging path must be canonical and absolute")
	}
	for name, isDir := path, directory; ; name, isDir = filepath.Dir(name), true {
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || info.Mode().Perm()&022 != 0 ||
			(isDir && !info.IsDir()) || (!isDir && !info.Mode().IsRegular()) {
			return fmt.Errorf("untrusted staging path %s", name)
		}
		if name == "/" {
			return nil
		}
	}
}

func readPilotFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("staging file exceeds size limit")
	}
	return data, err
}

func OpenPilot() (*Pilot, error) {
	p := &Pilot{dir: filepath.Join(PilotDirectory, "state")}
	config := filepath.Join(PilotDirectory, "config.json")
	root := filepath.Join(PilotDirectory, "root.json")
	for _, file := range []string{config, root} {
		if err := trustedPath(file, false); err != nil {
			return nil, err
		}
	}
	data, err := readPilotFile(config, maxMetadataSize)
	if err != nil {
		return nil, err
	}
	if err := decodeCanonical(data, &p.Config); err != nil {
		return nil, err
	}
	data, err = readPilotFile(root, maxMetadataSize)
	if err != nil {
		return nil, err
	}
	p.Root, err = ParsePilotRoot(data)
	if err != nil {
		return nil, err
	}
	if p.Config.RootEpoch != p.Root.bundle.RootEpoch || p.Config.RootSHA256 != p.Root.fingerprint {
		return nil, errors.New("staging root differs from configured epoch or fingerprint")
	}
	if !filepath.IsAbs(p.Config.BinaryPath) || filepath.Clean(p.Config.BinaryPath) != p.Config.BinaryPath ||
		filepath.Base(p.Config.BinaryPath) != "observe" {
		return nil, errors.New("invalid staging binary path")
	}
	if err := trustedPath(filepath.Dir(p.Config.BinaryPath), true); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Pilot) checkFloor(f pilotFloor) error {
	if f.RootEpoch > p.Root.bundle.RootEpoch ||
		(f.RootEpoch == p.Root.bundle.RootEpoch && f.RootSHA256 != p.Root.fingerprint) ||
		p.Root.bundle.PolicyFloor < f.PolicyVersion {
		return errors.New("staging root is superseded or conflicts with the trusted floor")
	}
	return nil
}

func (p *Pilot) Preflight() error {
	if os.Geteuid() != 0 {
		return errors.New("staging preflight requires root")
	}
	return p.preflight()
}

func (p *Pilot) preflight() error {
	f, err := p.readFloor()
	if err != nil {
		return err
	}
	return p.checkFloor(f)
}

// Init is explicit administrative provisioning of a new, empty staging install.
func (p *Pilot) Init() error {
	if os.Geteuid() != 0 {
		return errors.New("staging initialization requires root")
	}
	if _, err := os.Lstat(p.Config.BinaryPath); !os.IsNotExist(err) {
		return errors.New("staging initialization requires an absent installation")
	}
	if err := os.Mkdir(p.dir, 0700); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(p.dir)); err != nil {
		return err
	}
	return writePilotJSON(p.dir, "floor.json", pilotFloor{
		RootEpoch: p.Root.bundle.RootEpoch, RootSHA256: p.Root.fingerprint, PolicyVersion: p.Root.bundle.PolicyFloor,
	})
}

func writePilotJSON(dir, name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".observe-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDir(dir)
}

// The state directory is directly below the administrator-controlled
// provisioning directory. Require ownership and exact permissions on both
// the directory and each state file before opening either.
func ownedStatePath(path string, mode os.FileMode, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm() != mode ||
		(directory && !info.IsDir()) || (!directory && !info.Mode().IsRegular()) {
		return fmt.Errorf("unsafe staging state permissions on %s", path)
	}
	return nil
}

func (p *Pilot) readState(name string, value any) error {
	if err := ownedStatePath(p.dir, 0700, true); err != nil {
		return err
	}
	file := filepath.Join(p.dir, name)
	if err := ownedStatePath(file, 0600, false); err != nil {
		return err
	}
	data, err := readPilotFile(file, maxMetadataSize)
	if err != nil {
		return err
	}
	return decodeCanonical(data, value)
}

func (p *Pilot) readFloor() (pilotFloor, error) {
	var f pilotFloor
	if err := p.readState("floor.json", &f); err != nil {
		return f, fmt.Errorf("missing or invalid staging floor; administrative recovery required: %w", err)
	}
	if f.RootEpoch == 0 || !hexDigest.MatchString(f.RootSHA256) || f.PolicyVersion != PilotPolicy {
		return f, errors.New("invalid staging floor")
	}
	if f.Sequence == 0 {
		if f.ManifestSHA256 != "" || f.InstalledSHA256 != "" || f.Version != "" ||
			f.InstalledVersion != "" || f.LastKnownGoodSHA256 != "" || f.LastKnownGoodVersion != "" {
			return f, errors.New("invalid initial staging floor")
		}
		return f, nil
	}
	if !hexDigest.MatchString(f.ManifestSHA256) || !hexDigest.MatchString(f.InstalledSHA256) {
		return f, errors.New("invalid staging floor digest")
	}
	if _, err := parsePilotVersion(f.Version); err != nil {
		return f, err
	}
	if _, err := parsePilotVersion(f.InstalledVersion); err != nil {
		return f, err
	}
	if f.LastKnownGoodSHA256 != "" || f.LastKnownGoodVersion != "" {
		if !hexDigest.MatchString(f.LastKnownGoodSHA256) {
			return f, errors.New("invalid rollback digest")
		}
		if _, err := parsePilotVersion(f.LastKnownGoodVersion); err != nil {
			return f, err
		}
	}
	return f, nil
}

func (p *Pilot) nextFloor(f pilotFloor, r *pilotRelease) (pilotFloor, error) {
	m := r.manifest
	if err := p.checkFloor(f); err != nil {
		return f, err
	}
	if m.Sequence < f.Sequence || (m.Sequence == f.Sequence && r.digest != f.ManifestSHA256) {
		return f, errors.New("staging manifest replay or equivocation")
	}
	if f.Sequence != 0 {
		previous, _ := parsePilotVersion(f.Version)
		next, _ := parsePilotVersion(m.Version)
		if Compare(next, previous) < 0 || m.PolicyVersion < f.PolicyVersion {
			return f, errors.New("staging version or policy downgrade")
		}
	}
	return pilotFloor{
		RootEpoch: p.Root.bundle.RootEpoch, RootSHA256: p.Root.fingerprint,
		Sequence: m.Sequence, ManifestSHA256: r.digest, Version: m.Version, PolicyVersion: m.PolicyVersion,
	}, nil
}

func pilotBinaryDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > maxArchiveSize {
		return "", errors.New("invalid staging binary")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxArchiveSize+1))
	if n > maxArchiveSize {
		return "", errors.New("staging binary exceeds size limit")
	}
	return fmt.Sprintf("%x", h.Sum(nil)), err
}

type pilotJournal struct {
	Before    pilotFloor `json:"before"`
	After     pilotFloor `json:"after"`
	Restart   bool       `json:"restart"`
	Unit      string     `json:"unit,omitempty"`
	HealthURL string     `json:"health_url,omitempty"`
}

func (p *Pilot) backupPath(digest string) string {
	return filepath.Join(p.dir, "binary-"+digest)
}

func (p *Pilot) backup(f pilotFloor) error {
	if f.InstalledSHA256 == "" {
		return nil
	}
	dest := p.backupPath(f.InstalledSHA256)
	stage, err := stageBinary(dest, p.Config.BinaryPath)
	if err != nil {
		return err
	}
	defer os.Remove(stage)
	if err := os.Rename(stage, dest); err != nil {
		return err
	}
	return syncDir(p.dir)
}

// pruneBackups runs with the staging lock held after the pending journal
// has been durably removed (or when there is no pending journal).
func (p *Pilot) pruneBackups(f pilotFloor) error {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return err
	}
	removed := false
	for _, entry := range entries {
		digest, ok := strings.CutPrefix(entry.Name(), "binary-")
		if !ok || !hexDigest.MatchString(digest) || !entry.Type().IsRegular() ||
			digest == f.InstalledSHA256 || digest == f.LastKnownGoodSHA256 {
			continue
		}
		if !removed {
			// Make an earlier journal unlink durable before removing any backup.
			if err := syncDir(p.dir); err != nil {
				return err
			}
		}
		if err := os.Remove(p.backupPath(digest)); err != nil {
			return err
		}
		removed = true
	}
	if removed {
		return syncDir(p.dir)
	}
	return nil
}

type pilotServiceManager interface {
	ServiceManager
	pilotUnit() string
	VerifyExecutable(context.Context, string) error
}

func (p *Pilot) recover(ctx context.Context, f pilotFloor, manager ServiceManager, healthURL string) error {
	var journal pilotJournal
	err := p.readState("journal.json", &journal)
	if os.IsNotExist(err) {
		return p.pruneBackups(f)
	}
	if err != nil {
		return fmt.Errorf("invalid staging journal: %w", err)
	}
	if journal.Restart {
		service, ok := manager.(pilotServiceManager)
		if !ok || journal.Unit == "" || journal.HealthURL == "" ||
			service.pilotUnit() != journal.Unit || healthURL != journal.HealthURL {
			return errors.New("staging recovery requires the unit and health URL recorded in the journal (older journals require administrative recovery)")
		}
	}
	current := p.Config.BinaryPath
	digest, err := pilotBinaryDigest(current)
	if err != nil {
		return err
	}
	if f == journal.Before {
		if digest != f.InstalledSHA256 && digest != journal.After.InstalledSHA256 {
			return errors.New("installed binary differs from staging journal")
		}
		if journal.Restart {
			if err := manager.Stop(ctx); err != nil {
				return err
			}
		}
		if digest != f.InstalledSHA256 {
			if f.InstalledSHA256 == "" {
				if err := os.Remove(current); err != nil {
					return err
				}
				if err := syncDir(filepath.Dir(current)); err != nil {
					return err
				}
			} else {
				backup := p.backupPath(f.InstalledSHA256)
				if hash, err := pilotBinaryDigest(backup); err != nil || hash != f.InstalledSHA256 {
					return errors.New("staging recovery backup does not match")
				}
				stage, err := stageBinary(current, backup)
				if err != nil {
					return err
				}
				defer os.Remove(stage)
				if err := os.Rename(stage, current); err != nil {
					return err
				}
				if err := syncDir(filepath.Dir(current)); err != nil {
					return err
				}
			}
		}
		if journal.Restart {
			if err := startPilotService(ctx, manager, healthURL, f.InstalledVersion); err != nil {
				return err
			}
		}
	} else if f != journal.After || digest != f.InstalledSHA256 {
		return errors.New("staging journal conflicts with installed floor")
	}
	if err := syncDir(p.dir); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(p.dir, "journal.json")); err != nil {
		return err
	}
	if err := syncDir(p.dir); err != nil {
		return err
	}
	return p.pruneBackups(f)
}

func startPilotService(ctx context.Context, manager ServiceManager, healthURL, version string) error {
	if err := manager.Start(ctx); err != nil {
		return err
	}
	v, err := parsePilotVersion(version)
	if err != nil {
		return err
	}
	return WaitForVersionHealth(ctx, healthURL, v, 60*time.Second)
}

func verifyPilotHealthOnce(ctx context.Context, healthURL string, expected Version) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("health endpoint redirect rejected")
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health endpoint returned %s", resp.Status)
	}
	var body struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil {
		return err
	}
	if body.Status != "ok" {
		return fmt.Errorf("health endpoint status %q", body.Status)
	}
	actual, err := ParseVersion(body.Version)
	if err != nil {
		return fmt.Errorf("health endpoint version %q: %w", body.Version, err)
	}
	if Compare(actual, expected) != 0 {
		return fmt.Errorf("health endpoint reports version %q, expected %s", body.Version, expected)
	}
	return nil
}

func (p *Pilot) transact(ctx context.Context, f, next pilotFloor, candidate string, manager ServiceManager, healthURL string) error {
	current := p.Config.BinaryPath
	stage, err := stageBinary(current, candidate)
	if err != nil {
		return err
	}
	defer os.Remove(stage)
	if hash, err := pilotBinaryDigest(stage); err != nil || hash != next.InstalledSHA256 {
		return errors.New("staged binary digest changed")
	}
	journal := pilotJournal{Before: f, After: next, Restart: manager != nil}
	if manager != nil {
		service, ok := manager.(pilotServiceManager)
		if !ok || service.pilotUnit() == "" || healthURL == "" {
			return errors.New("staging updates require a systemd unit and health URL")
		}
		if err := service.IsActive(ctx); err != nil {
			return err
		}
		if err := service.VerifyExecutable(ctx, current); err != nil {
			return err
		}
		installedVer, err := parsePilotVersion(f.InstalledVersion)
		if err != nil {
			return fmt.Errorf("invalid installed version for health preflight: %w", err)
		}
		if err := verifyPilotHealthOnce(ctx, healthURL, installedVer); err != nil {
			return fmt.Errorf("staging health URL preflight failed before stopping service: %w", err)
		}
		journal.Unit, journal.HealthURL = service.pilotUnit(), healthURL
	}
	if err := p.backup(f); err != nil {
		return err
	}
	if err := writePilotJSON(p.dir, "journal.json", journal); err != nil {
		return err
	}
	apply := func() error {
		if manager != nil {
			if err := manager.Stop(ctx); err != nil {
				return err
			}
		}
		if err := os.Rename(stage, current); err != nil {
			return err
		}
		if err := syncDir(filepath.Dir(current)); err != nil {
			return err
		}
		if manager != nil {
			if err := startPilotService(ctx, manager, healthURL, next.InstalledVersion); err != nil {
				return err
			}
		}
		return writePilotJSON(p.dir, "floor.json", next)
	}
	applyErr := apply()
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()
	observed, err := p.readFloor()
	if err != nil {
		return errors.Join(applyErr, err)
	}
	if observed == next && applyErr != nil {
		// The rename may have succeeded before directory fsync failed. Retain
		// the journal until a later invocation can reconcile the durable floor.
		return applyErr
	}
	return errors.Join(applyErr, p.recover(recoveryCtx, observed, manager, healthURL))
}

func (p *Pilot) run(ctx context.Context, requested, installer string, manager ServiceManager, healthURL string, rollback bool) error {
	if err := p.preflight(); err != nil {
		return err
	}
	lock, err := acquireLock(filepath.Join(p.dir, "staging.lock"))
	if err != nil {
		return err
	}
	defer releaseLock(lock)
	f, err := p.readFloor()
	if err != nil {
		return err
	}
	if err := p.checkFloor(f); err != nil {
		return err
	}
	if err := p.recover(ctx, f, manager, healthURL); err != nil {
		return err
	}
	hash, err := pilotBinaryDigest(p.Config.BinaryPath)
	if err != nil || hash != f.InstalledSHA256 {
		return errors.New("installed staging binary differs from trusted floor")
	}

	if rollback {
		if f.LastKnownGoodSHA256 == "" {
			return errors.New("no recorded staging rollback")
		}
		next := f
		next.InstalledSHA256, next.InstalledVersion = f.LastKnownGoodSHA256, f.LastKnownGoodVersion
		next.LastKnownGoodSHA256, next.LastKnownGoodVersion = "", ""
		return p.transact(ctx, f, next, p.backupPath(next.InstalledSHA256), manager, healthURL)
	}
	r, err := fetchPilotRelease(ctx, p.Config.ReleaseURL, requested, p.Root)
	if err != nil {
		return err
	}
	next, err := p.nextFloor(f, r)
	if err != nil {
		return err
	}
	candidate, err := r.prepare(ctx, installer)
	if err != nil {
		return err
	}
	defer candidate.Close()
	if err := r.manifest.checkFreshness(time.Now(), PilotChannel); err != nil {
		return err
	}
	next.InstalledSHA256, err = pilotBinaryDigest(candidate.BinaryPath)
	if err != nil {
		return err
	}
	next.InstalledVersion = r.manifest.Version
	next.LastKnownGoodSHA256, next.LastKnownGoodVersion = f.LastKnownGoodSHA256, f.LastKnownGoodVersion
	if f.InstalledSHA256 == next.InstalledSHA256 {
		if f == next {
			return nil
		}
		return writePilotJSON(p.dir, "floor.json", next)
	}
	if installer != "" && f.Sequence != 0 {
		return errors.New("staging is already installed; use observe upgrade")
	}

	next.LastKnownGoodSHA256, next.LastKnownGoodVersion = f.InstalledSHA256, f.InstalledVersion
	return p.transact(ctx, f, next, candidate.BinaryPath, manager, healthURL)
}

// Install bootstraps the configured binary. Installed pilot binaries must use
// the service-aware updater for subsequent changes.
func (p *Pilot) Install(ctx context.Context, requested, installer string) error {
	if os.Geteuid() != 0 {
		return errors.New("staging updates require root")
	}
	return p.run(ctx, requested, installer, nil, "", false)
}

func (p *Pilot) Upgrade(ctx context.Context, current, requested string, manager ServiceManager, healthURL string, rollback bool) error {
	if os.Geteuid() != 0 {
		return errors.New("staging updates require root")
	}
	if current != p.Config.BinaryPath || manager == nil {
		return errors.New("staging upgrade requires the configured binary and service manager")
	}
	return p.run(ctx, requested, "", manager, healthURL, rollback)
}

// PinRoot commits an out-of-band root rotation before accepting new releases.
func (p *Pilot) PinRoot() error {
	if os.Geteuid() != 0 {
		return errors.New("staging root rotation requires root")
	}
	if err := p.Preflight(); err != nil {
		return err
	}
	lock, err := acquireLock(filepath.Join(p.dir, "staging.lock"))
	if err != nil {
		return err
	}
	defer releaseLock(lock)
	f, err := p.readFloor()
	if err != nil {
		return err
	}
	if err := p.checkFloor(f); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(p.dir, "journal.json")); !os.IsNotExist(err) {
		return errors.New("finish staging journal recovery before committing a root rotation")
	}
	if f.RootEpoch == p.Root.bundle.RootEpoch {
		return nil
	}
	f.RootEpoch, f.RootSHA256 = p.Root.bundle.RootEpoch, p.Root.fingerprint
	return writePilotJSON(p.dir, "floor.json", f)
}
