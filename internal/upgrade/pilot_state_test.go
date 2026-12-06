package upgrade

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func stateFixture(t *testing.T) (*Pilot, pilotFloor, pilotFloor, string) {
	t.Helper()
	base := t.TempDir()
	state := filepath.Join(base, "state")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	installed, candidate := filepath.Join(base, "observe"), filepath.Join(base, "candidate")
	writeFixture(t, installed, []byte("previous"))
	writeFixture(t, candidate, []byte("candidate"))
	p := &Pilot{Config: PilotConfig{BinaryPath: installed}, dir: state}
	before := pilotFloor{RootEpoch: 1, RootSHA256: Digest([]byte("root")), PolicyVersion: 1,
		Sequence: 1, ManifestSHA256: Digest([]byte("first")), Version: "2.0.0",
		InstalledVersion: "2.0.0", InstalledSHA256: Digest([]byte("previous"))}
	after := before
	after.Sequence, after.Version, after.InstalledVersion = 2, "2.1.0", "2.1.0"
	after.ManifestSHA256 = Digest([]byte("next"))
	after.InstalledSHA256 = Digest([]byte("candidate"))
	after.LastKnownGoodSHA256, after.LastKnownGoodVersion = before.InstalledSHA256, before.InstalledVersion
	if err := writePilotJSON(state, "floor.json", before); err != nil {
		t.Fatal(err)
	}
	return p, before, after, candidate
}

func assertPilotState(t *testing.T, p *Pilot, want pilotFloor) {
	t.Helper()
	f, err := p.readFloor()
	if err != nil || f != want {
		t.Fatalf("floor changed or unreadable: %+v, %v", f, err)
	}
	hash, err := pilotBinaryDigest(p.Config.BinaryPath)
	if err != nil || hash != want.InstalledSHA256 {
		t.Fatalf("installation changed or unreadable: %s, %v", hash, err)
	}
}

type pilotTestService struct {
	unit           string
	stops, starts  int
	failFirstStart bool
}

func (s *pilotTestService) pilotUnit() string {
	if s.unit == "" {
		return "observe.service"
	}
	return s.unit
}
func (*pilotTestService) VerifyExecutable(context.Context, string) error { return nil }
func (*pilotTestService) IsActive(context.Context) error                 { return nil }
func (s *pilotTestService) Stop(context.Context) error                   { s.stops++; return nil }
func (s *pilotTestService) Start(context.Context) error {
	s.starts++
	if s.failFirstStart && s.starts == 1 {
		return errors.New("injected start failure")
	}
	return nil
}

func TestPilotTransactionAndRollback(t *testing.T) {
	p, before, after, candidate := stateFixture(t)
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hash, err := pilotBinaryDigest(p.Config.BinaryPath)
		if err != nil {
			http.Error(w, "missing", http.StatusServiceUnavailable)
			return
		}
		v := before.Version
		if hash == after.InstalledSHA256 {
			v = after.Version
		}
		fmt.Fprintf(w, `{"status":"ok","version":"%s"}`, v)
	}))
	defer health.Close()
	service := &pilotTestService{}
	if err := p.transact(context.Background(), before, after, candidate, service, health.URL); err != nil {
		t.Fatal(err)
	}
	assertPilotState(t, p, after)
	if service.stops != 1 || service.starts != 1 {
		t.Fatalf("service restart: %+v", service)
	}
	rollback := after
	rollback.InstalledVersion, rollback.InstalledSHA256 = before.InstalledVersion, before.InstalledSHA256
	rollback.LastKnownGoodVersion, rollback.LastKnownGoodSHA256 = "", ""
	if err := p.transact(context.Background(), after, rollback, p.backupPath(before.InstalledSHA256), service, health.URL); err != nil {
		t.Fatal(err)
	}
	assertPilotState(t, p, rollback)
}

func TestPilotTransactionFailure(t *testing.T) {
	for _, failure := range []string{"start", "health", "stage-write", "journal-write"} {
		t.Run(failure, func(t *testing.T) {
			p, before, after, candidate := stateFixture(t)
			health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"status":"ok","version":"2.0.0"}`)
			}))
			defer health.Close()
			manager := &pilotTestService{failFirstStart: failure == "start"}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if failure == "stage-write" {
				// A FIFO is unnecessary here. A directory causes a read error after
				// opening the source and creating the temporary destination.
				candidate = filepath.Dir(candidate)
			}
			if failure == "journal-write" {
				if err := os.Mkdir(filepath.Join(p.dir, "journal.json"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.transact(ctx, before, after, candidate, manager, health.URL); err == nil {
				t.Fatal("unexpected success")
			}
			assertPilotState(t, p, before)
			if (failure == "start" || failure == "health") && (manager.starts != 2 || manager.stops != 2) {
				t.Fatalf("failed update did not restart previous service: %+v", manager)
			}
		})
	}
}

func TestPilotInterruptedJournal(t *testing.T) {
	for _, phase := range []string{"before swap", "after swap", "after commit"} {
		t.Run(phase, func(t *testing.T) {
			p, before, after, candidate := stateFixture(t)
			if err := p.backup(before); err != nil {
				t.Fatal(err)
			}
			if err := writePilotJSON(p.dir, "journal.json", pilotJournal{Before: before, After: after}); err != nil {
				t.Fatal(err)
			}
			if phase != "before swap" {
				if err := os.Rename(candidate, p.Config.BinaryPath); err != nil {
					t.Fatal(err)
				}
			}
			want := before
			if phase == "after commit" {
				want = after
				if err := writePilotJSON(p.dir, "floor.json", want); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.recover(context.Background(), want, nil, ""); err != nil {
				t.Fatal(err)
			}
			assertPilotState(t, p, want)
			if _, err := os.Stat(filepath.Join(p.dir, "journal.json")); !os.IsNotExist(err) {
				t.Fatal("journal survived completed recovery")
			}
		})
	}
}

func TestPilotFloorCorruptionAndConcurrentLock(t *testing.T) {
	p, before, _, _ := stateFixture(t)
	lockPath := filepath.Join(p.dir, "staging.lock")
	lock, err := acquireLock(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLock(lock)
	if second, err := acquireLock(lockPath); err == nil {
		releaseLock(second)
		t.Fatal("concurrent transaction acquired lock")
	}
	assertPilotState(t, p, before)
	path := filepath.Join(p.dir, "floor.json")
	good := filepath.Join(p.dir, "floor.good")
	if err := os.Rename(path, good); err != nil {
		t.Fatal(err)
	}
	if _, err := p.readFloor(); err == nil {
		t.Fatal("accepted absent floor")
	}
	if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.readFloor(); err == nil || !strings.Contains(err.Error(), "invalid character") {
		t.Fatalf("wanted malformed floor rejection, got %v", err)
	}
	data, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, path, data)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := p.readFloor(); err == nil || !strings.Contains(err.Error(), "unsafe staging state permissions") {
		t.Fatalf("wanted unsafe floor permissions rejection, got %v", err)
	}
	if err := os.Rename(good, path); err != nil {
		t.Fatal(err)
	}
	assertPilotState(t, p, before)

}

func TestPilotRecoveryRejectsDefaultServiceForCustomUnit(t *testing.T) {
	p, before, after, candidate := stateFixture(t)
	ctx := context.Background()
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"status":"ok","version":"2.0.0"}`)
	}))
	defer health.Close()
	custom := &pilotTestService{unit: "observe-custom.service"}
	if err := p.backup(before); err != nil {
		t.Fatal(err)
	}
	journal := pilotJournal{Before: before, After: after, Restart: true, Unit: custom.unit, HealthURL: health.URL}
	if err := writePilotJSON(p.dir, "journal.json", journal); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(candidate, p.Config.BinaryPath); err != nil {
		t.Fatal(err)
	}
	defaultService := &pilotTestService{}
	for _, attempt := range []struct {
		service *pilotTestService
		url     string
	}{
		{defaultService, HealthURL(":3000")},
		{defaultService, health.URL},
		{custom, HealthURL(":3000")},
	} {
		err := p.recover(ctx, before, attempt.service, attempt.url)
		if err == nil || !strings.Contains(err.Error(), "recorded in the journal") ||
			attempt.service.stops != 0 || attempt.service.starts != 0 {
			t.Fatalf("unsafe mismatch recovery: %v, %+v", err, attempt.service)
		}
		if hash, err := pilotBinaryDigest(p.Config.BinaryPath); err != nil || hash != after.InstalledSHA256 {
			t.Fatalf("binary changed on mismatch: %s, %v", hash, err)
		}
	}
	if err := p.recover(ctx, before, custom, health.URL); err != nil {
		t.Fatal(err)
	}
	assertPilotState(t, p, before)
	if custom.stops != 1 || custom.starts != 1 {
		t.Fatalf("custom service was not restored: %+v", custom)
	}
}

func TestPilotBadHealthURLFailsBeforeStoppingServiceOrJournaling(t *testing.T) {
	wrongVersion := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"status":"ok","version":"9.9.9"}`)
	}))
	defer wrongVersion.Close()
	notFound := httptest.NewServer(http.NotFoundHandler())
	defer notFound.Close()
	for _, tc := range []struct {
		name string
		url  string
	}{
		{"wrong_version", wrongVersion.URL},
		{"not_found", notFound.URL},
		{"unreachable", "http://127.0.0.1:1/healthz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, before, after, candidate := stateFixture(t)
			service := &pilotTestService{}
			err := p.transact(context.Background(), before, after, candidate, service, tc.url)
			if err == nil || !strings.Contains(err.Error(), "health URL preflight failed") {
				t.Fatalf("expected health preflight failure for %s, got %v", tc.name, err)
			}
			if service.stops != 0 || service.starts != 0 {
				t.Fatalf("service was touched despite bad health URL: %+v", service)
			}
			if _, err := os.Stat(filepath.Join(p.dir, "journal.json")); !os.IsNotExist(err) {
				t.Fatalf("journal was created despite failed health preflight: %v", err)
			}
			assertPilotState(t, p, before)
		})
	}
}

func TestPilotPrunesBackupsAfterCrashRecoveryAndRollback(t *testing.T) {
	p, first, second, candidate := stateFixture(t)
	ctx := context.Background()
	if err := p.transact(ctx, first, second, candidate, nil, ""); err != nil {
		t.Fatal(err)
	}
	third := second
	third.Sequence++
	third.Version, third.InstalledVersion = "2.2.0", "2.2.0"
	third.InstalledSHA256, third.ManifestSHA256 = Digest([]byte("third")), Digest([]byte("manifest 3"))
	third.LastKnownGoodSHA256, third.LastKnownGoodVersion = second.InstalledSHA256, second.InstalledVersion
	writeFixture(t, candidate, []byte("third"))
	if err := p.transact(ctx, second, third, candidate, nil, ""); err != nil {
		t.Fatal(err)
	}
	assertBackup := func(digest, want string) {
		t.Helper()
		if got, err := pilotBinaryDigest(p.backupPath(digest)); err != nil || got != want {
			t.Fatalf("backup %s: got %s, want %s, err %v", digest, got, want, err)
		}
	}
	assertBackup(first.InstalledSHA256, "")
	assertBackup(second.InstalledSHA256, second.InstalledSHA256)
	fourth := third
	fourth.Sequence++
	fourth.Version, fourth.InstalledVersion = "2.3.0", "2.3.0"
	fourth.InstalledSHA256, fourth.ManifestSHA256 = Digest([]byte("fourth")), Digest([]byte("manifest 4"))
	fourth.LastKnownGoodSHA256, fourth.LastKnownGoodVersion = third.InstalledSHA256, third.InstalledVersion
	if err := p.backup(third); err != nil {
		t.Fatal(err)
	}
	if err := writePilotJSON(p.dir, "journal.json", pilotJournal{Before: third, After: fourth}); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, p.Config.BinaryPath, []byte("fourth"))
	if err := writePilotJSON(p.dir, "floor.json", fourth); err != nil {
		t.Fatal(err)
	}
	assertBackup(second.InstalledSHA256, second.InstalledSHA256)
	if err := p.recover(ctx, fourth, nil, ""); err != nil {
		t.Fatal(err)
	}
	assertPilotState(t, p, fourth)
	assertBackup(second.InstalledSHA256, "")
	assertBackup(third.InstalledSHA256, third.InstalledSHA256)
	rollback := fourth
	rollback.InstalledSHA256, rollback.InstalledVersion = fourth.LastKnownGoodSHA256, fourth.LastKnownGoodVersion
	rollback.LastKnownGoodSHA256, rollback.LastKnownGoodVersion = "", ""
	if err := p.transact(ctx, fourth, rollback, p.backupPath(rollback.InstalledSHA256), nil, ""); err != nil {
		t.Fatal(err)
	}
	assertPilotState(t, p, rollback)
	assertBackup(fourth.InstalledSHA256, "")
	assertBackup(third.InstalledSHA256, third.InstalledSHA256)
}
