package upgrade

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	stops, starts  int
	failFirstStart bool
}

func (*pilotTestService) IsActive(context.Context) error { return nil }
func (s *pilotTestService) Stop(context.Context) error   { s.stops++; return nil }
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
			http.Error(w, "missing", 503)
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
	writeFixture(t, path, []byte("corrupt"))
	if _, err := p.readFloor(); err == nil {
		t.Fatal("accepted corrupt floor")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := p.readFloor(); err == nil {
		t.Fatal("accepted absent floor")
	}
	if digest, err := pilotBinaryDigest(p.Config.BinaryPath); err != nil || digest != before.InstalledSHA256 {
		t.Fatal("installed binary changed")
	}
}
