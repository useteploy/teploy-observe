package schema

import (
	"context"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/nucleustest"
)

type ledgerSnap struct {
	name     string
	checksum string
	format   string
	owner    string
}

func snapshotLedger(t *testing.T, ctx context.Context, db *nucleus.Client) map[int]ledgerSnap {
	t.Helper()
	rows, err := db.Pool().Query(ctx, "SELECT version, name, checksum, format, owner FROM _neutron_migrations")
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	defer rows.Close()
	out := map[int]ledgerSnap{}
	for rows.Next() {
		var v int
		var name string
		var sum, fmtID, owner *string
		if err := rows.Scan(&v, &name, &sum, &fmtID, &owner); err != nil {
			t.Fatalf("scan ledger: %v", err)
		}
		s := ledgerSnap{name: name}
		if sum != nil {
			s.checksum = *sum
		}
		if fmtID != nil {
			s.format = *fmtID
		}
		if owner != nil {
			s.owner = *owner
		}
		out[v] = s
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate ledger: %v", err)
	}
	return out
}

func sortedVersions[V any](m map[int]V) []int {
	out := make([]int, 0, len(m))
	for v := range m {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

// TestLedgerMirrorRestoresLostLedger reproduces the 2026-12-06 infra-home
// outage shape: every _neutron_migrations row gone (a Nucleus restart reloads
// a corrupt page-store directory) while the schema and all mergetree data are
// intact. Without the mirror the next Apply re-runs the ladder from 001 and
// fails at the first rename-aside; with it, Apply restores the ledger and
// re-runs nothing.
func TestLedgerMirrorRestoresLostLedger(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(db.Close) // after the ledger-restoring cleanup below (LIFO)

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("initial apply: %v", err)
	}
	before := snapshotLedger(t, ctx, db)
	if len(before) == 0 {
		t.Fatal("ledger empty after a successful apply")
	}

	mirror, err := readMirror(ctx, db)
	if err != nil {
		t.Fatalf("read mirror: %v", err)
	}
	for v := range before {
		if _, ok := mirror[v]; !ok {
			t.Fatalf("mirror lacks applied version %d after apply (mirror=%v)", v, sortedVersions(mirror))
		}
	}

	// The engine loses the whole table's rows at once.
	if _, err := db.Pool().Exec(ctx, "DELETE FROM _neutron_migrations"); err != nil {
		t.Fatalf("empty ledger: %v", err)
	}
	t.Cleanup(func() {
		// Never leave the shared test store with an empty ledger.
		if got := snapshotLedger(t, context.Background(), db); len(got) == 0 {
			for v, s := range before {
				_, _ = db.Pool().Exec(context.Background(),
					"INSERT INTO _neutron_migrations (version, name, checksum, owner, format) VALUES ($1, $2, $3, $4, $5)",
					sqlInt(v), s.name, nullIfEmpty(s.checksum), s.owner, nullIfEmpty(s.format))
			}
		}
	})

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply after ledger loss must restore from the mirror, got: %v", err)
	}
	after := snapshotLedger(t, ctx, db)
	if got, want := sortedVersions(after), sortedVersions(before); len(got) != len(want) {
		t.Fatalf("restored ledger versions = %v, want %v", got, want)
	}
	for v, b := range before {
		a, ok := after[v]
		if !ok {
			t.Fatalf("version %d not restored", v)
		}
		if a.name != b.name || a.checksum != b.checksum || a.format != b.format {
			t.Errorf("version %d restored as %+v, want name/checksum/format of %+v", v, a, b)
		}
		if a.owner != RestoredLedgerOwner {
			t.Errorf("version %d owner = %q, want %q (restored rows must be recognisable; a different owner means the migration re-ran)",
				v, a.owner, RestoredLedgerOwner)
		}
	}
}

// TestLedgerMirrorLeavesPartialLedgerAlone pins the boundary: a ledger that
// still has rows but lacks some is treated as a deliberate rewind (the
// rename-aside and principals tests rely on that), not as engine loss.
func TestLedgerMirrorLeavesPartialLedgerAlone(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer db.Close()

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply: %v", err)
	}
	before := snapshotLedger(t, ctx, db)
	versions := sortedVersions(before)
	top := versions[len(versions)-1]
	b := before[top]
	if _, err := db.Pool().Exec(ctx, "DELETE FROM _neutron_migrations WHERE version = $1", sqlInt(top)); err != nil {
		t.Fatalf("rewind %d: %v", top, err)
	}
	defer func() {
		if _, err := db.Pool().Exec(context.Background(),
			"INSERT INTO _neutron_migrations (version, name, checksum, owner, format) VALUES ($1, $2, $3, $4, $5)",
			sqlInt(top), b.name, nullIfEmpty(b.checksum), b.owner, nullIfEmpty(b.format)); err != nil {
			t.Errorf("put back version %d: %v", top, err)
		}
	}()

	plan, err := nucleus.LoadMigrations(migrationsFS)
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	restored, err := restoreLedgerFromMirror(ctx, db, plan)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if len(restored) != 0 {
		t.Fatalf("restored %v into a partial ledger; only a wholly empty ledger may be restored", restored)
	}
	if _, ok := snapshotLedger(t, ctx, db)[top]; ok {
		t.Fatalf("version %d reappeared in a deliberately rewound ledger", top)
	}
}

func sqlInt(v int) string { return strconv.Itoa(v) }

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
