package schema

// Migration-ledger mirror: a second, durable copy of _neutron_migrations.
//
// Why it exists (incident 2026-12-05/06, infra-home): Nucleus v1.2.x/v1.3.0
// keeps plain (default-engine) tables in its page store, whose table directory
// spills onto overflow pages once it outgrows the meta page. Those overflow
// pages put directory bytes at offsets 4..16, exactly where every page flush
// stamps the checksum and LSN, so the on-disk directory is corrupt and every
// restart reloads it wrong: the first boot panics ("failed to fill whole
// buffer") and the retry comes up with the page-store tables EMPTY. Every
// Observe data table is a mergetree, stored outside the page store, so they
// survive; _neutron_migrations is the one table the migration runner creates
// with the default engine, so the daily Nucleus restart wiped the ledger. The
// next deploy then re-ran the ladder from 001, failed at the first
// non-idempotent rename-aside (027), and the rollback crash-looped the same way.
//
// The engine fix is upstream (Neutron AUDIT_OPEN NE-31, v3 overflow layout);
// until it ships, and as defence in depth after, Observe mirrors the ledger
// into a mergetree table and restores lost rows from it before migrating.
//
// The mirror is append-only and written only AFTER Migrate succeeds, so a
// version is in it only if that migration committed on this database. It is
// not in backup.Tables, so a logical restore into a fresh database never
// carries it (the same reason _neutron_migrations is excluded).

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"

	"github.com/neutron-build/neutron/go/nucleus"
)

// LedgerMirrorTable is the mergetree copy of _neutron_migrations.
const LedgerMirrorTable = "_observe_migration_ledger"

const ledgerMirrorDDL = `CREATE TABLE IF NOT EXISTS ` + LedgerMirrorTable + ` (
    version  BIGINT NOT NULL,
    name     TEXT NOT NULL,
    checksum TEXT NOT NULL DEFAULT '',
    format   TEXT NOT NULL DEFAULT ''
) WITH (engine = 'mergetree')
ORDER BY (version)`

// ledgerDDL mirrors the SDK's own (unexported) ensureMigrationsTable
// statements, all idempotent, so a restore can run before Migrate has created
// or upgraded the table.
var ledgerDDL = []string{
	`CREATE TABLE IF NOT EXISTS _neutron_migrations (
    version     INTEGER PRIMARY KEY,
    name        TEXT NOT NULL,
    applied_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    checksum    TEXT,
    owner       TEXT,
    format      TEXT
)`,
	`ALTER TABLE _neutron_migrations ADD COLUMN IF NOT EXISTS checksum TEXT`,
	`ALTER TABLE _neutron_migrations ADD COLUMN IF NOT EXISTS owner TEXT`,
	`ALTER TABLE _neutron_migrations ADD COLUMN IF NOT EXISTS format TEXT`,
}

// RestoredLedgerOwner is the owner stamped on ledger rows restored from the
// mirror, so they are recognisable in _neutron_migrations afterwards.
const RestoredLedgerOwner = "observe-ledger-mirror-restore"

type ledgerRow struct {
	version  int
	name     string
	checksum *string
	format   *string
}

func readLedger(ctx context.Context, db *nucleus.Client) (map[int]ledgerRow, error) {
	rows, err := db.Pool().Query(ctx, "SELECT version, name, checksum, format FROM _neutron_migrations")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]ledgerRow{}
	for rows.Next() {
		var r ledgerRow
		if err := rows.Scan(&r.version, &r.name, &r.checksum, &r.format); err != nil {
			return nil, err
		}
		out[r.version] = r
	}
	return out, rows.Err()
}

func readMirror(ctx context.Context, db *nucleus.Client) (map[int]ledgerRow, error) {
	rows, err := db.Pool().Query(ctx, "SELECT version, name, checksum, format FROM "+LedgerMirrorTable)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]ledgerRow{}
	for rows.Next() {
		var (
			v                int64
			name, sum, fmtID string
		)
		if err := rows.Scan(&v, &name, &sum, &fmtID); err != nil {
			return nil, err
		}
		r := ledgerRow{version: int(v), name: name}
		if sum != "" {
			s := sum
			r.checksum = &s
		}
		if fmtID != "" {
			f := fmtID
			r.format = &f
		}
		// Append-only and possibly written twice by racing boots: identical
		// rows, first one wins.
		if _, dup := out[r.version]; !dup {
			out[r.version] = r
		}
	}
	return out, rows.Err()
}

func ledgerTableExists(ctx context.Context, db *nucleus.Client) (bool, error) {
	var exists bool
	err := db.Pool().QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = '_neutron_migrations')").Scan(&exists)
	return exists, err
}

// restoreLedgerFromMirror refills an EMPTY ledger from the mirror, restricted
// to versions this binary ships. It returns the restored versions.
//
// A mirror that cannot be created or read is logged and skipped (the boot
// proceeds exactly as it did before the mirror existed); a failure to write a
// restored row is an error, because migrating on a half-restored ledger would
// re-run a migration that already applied.
func restoreLedgerFromMirror(ctx context.Context, db *nucleus.Client, plan []nucleus.Migration) ([]int, error) {
	log := slog.Default()
	if _, err := db.Pool().Exec(ctx, ledgerMirrorDDL); err != nil {
		log.Warn("migration ledger mirror unavailable; continuing without it", "err", err)
		return nil, nil
	}
	mirror, err := readMirror(ctx, db)
	if err != nil {
		log.Warn("migration ledger mirror unreadable; continuing without it", "err", err)
		return nil, nil
	}
	if len(mirror) == 0 {
		return nil, nil
	}

	exists, err := ledgerTableExists(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("inspect migration ledger: %w", err)
	}
	ledger := map[int]ledgerRow{}
	if exists {
		if ledger, err = readLedger(ctx, db); err != nil {
			return nil, fmt.Errorf("read migration ledger: %w", err)
		}
	}

	// Only a WHOLLY empty ledger is restored. That is the shape the engine
	// bug produces (the table's directory entry is lost, so all of its rows
	// go at once), and it is unambiguous: the mirror proves migrations
	// committed here. A ledger missing only some versions is more likely a
	// deliberate rewind (operators and tests delete rows to re-run a
	// migration), so it is reported and left to the runner.
	if len(ledger) > 0 {
		var gap []int
		for v := range mirror {
			if _, ok := ledger[v]; !ok {
				gap = append(gap, v)
			}
		}
		if len(gap) > 0 {
			sort.Ints(gap)
			log.Warn("migration ledger is missing versions its mirror records; not restoring a partial ledger",
				"versions", fmt.Sprint(gap))
		}
		return nil, nil
	}

	shipped := make(map[int]bool, len(plan))
	for _, m := range plan {
		shipped[m.Version] = true
	}
	var missing []int
	for v := range mirror {
		if _, ok := ledger[v]; !ok && shipped[v] {
			missing = append(missing, v)
		}
	}
	if len(missing) == 0 {
		return nil, nil
	}
	sort.Ints(missing)

	if !exists {
		for _, stmt := range ledgerDDL {
			if _, err := db.Pool().Exec(ctx, stmt); err != nil {
				return nil, fmt.Errorf("prepare migration ledger for restore: %w", err)
			}
		}
	}
	log.Warn("migration ledger lost rows its mergetree mirror still has; restoring them before migrating",
		"ledger_rows", len(ledger), "mirror_rows", len(mirror), "restoring", len(missing),
		"versions", fmt.Sprint(missing))

	for _, v := range missing {
		r := mirror[v]
		_, err := db.Pool().Exec(ctx,
			"INSERT INTO _neutron_migrations (version, name, checksum, owner, format) VALUES ($1, $2, $3, $4, $5)",
			strconv.Itoa(v), r.name, r.checksum, RestoredLedgerOwner, r.format)
		if err != nil {
			// A concurrent boot may have restored it first; only a row that is
			// still absent is a failure.
			again, rerr := readLedger(ctx, db)
			if rerr == nil {
				if _, ok := again[v]; ok {
					continue
				}
			}
			return nil, fmt.Errorf("restore migration %d into ledger: %w", v, err)
		}
	}
	return missing, nil
}

// syncLedgerMirror appends to the mirror every ledger version it lacks. Called
// only after Migrate succeeded. Failures are logged, never fatal: the mirror is
// a safety net, and missing it must not stop a healthy boot.
func syncLedgerMirror(ctx context.Context, db *nucleus.Client) {
	log := slog.Default()
	if _, err := db.Pool().Exec(ctx, ledgerMirrorDDL); err != nil {
		log.Warn("migration ledger mirror unavailable; not synced", "err", err)
		return
	}
	ledger, err := readLedger(ctx, db)
	if err != nil {
		log.Warn("migration ledger unreadable; mirror not synced", "err", err)
		return
	}
	mirror, err := readMirror(ctx, db)
	if err != nil {
		log.Warn("migration ledger mirror unreadable; not synced", "err", err)
		return
	}
	for v, r := range ledger {
		if _, ok := mirror[v]; ok {
			continue
		}
		sum, fmtID := "", ""
		if r.checksum != nil {
			sum = *r.checksum
		}
		if r.format != nil {
			fmtID = *r.format
		}
		if _, err := db.Pool().Exec(ctx,
			"INSERT INTO "+LedgerMirrorTable+" (version, name, checksum, format) VALUES ($1, $2, $3, $4)",
			strconv.Itoa(v), r.name, sum, fmtID); err != nil {
			log.Warn("migration ledger mirror: append failed", "version", v, "err", err)
			return
		}
	}
}
