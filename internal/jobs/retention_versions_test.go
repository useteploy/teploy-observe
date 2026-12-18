package jobs

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"
)

// TestRetentionDeletesSupersededVersionsOfExpiredRows is the regression for
// the production startup error "retention: service_stats DELETE exposed 25
// physical rows beyond the N selected identities". service_stats is a
// replacing_mergetree upserted once per span flush, so an expired bucket
// routinely still has unmerged superseded versions: the identity scan sees
// one row per bucket, the DELETE removes every physical version. The old
// guard compared the deleted count with the number of identities selected,
// refused, rolled back - and the next run selected the same chunk, so the
// table's retention never progressed again.
//
// Every version of an identity whose key includes the retention column is
// itself expired, so deleting them all is exactly the policy. What must
// stay bounded is the physical size of one DELETE, and recent buckets must
// survive.
func TestRetentionDeletesSupersededVersionsOfExpiredRows(t *testing.T) {
	ctx, db, done := connect(t)
	defer done()
	site := fmt.Sprintf("ret-versions-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		db.SQL().Exec(context.Background(), "DELETE FROM service_stats WHERE site_id = $1", site)
	})
	now := time.Now()
	oldBucket := now.Add(-40 * 24 * time.Hour).Truncate(time.Minute).UnixMilli()
	newBucket := now.Add(-time.Hour).Truncate(time.Minute).UnixMilli()
	insert := func(op string, bucket, version int64) {
		t.Helper()
		if _, err := db.SQL().Exec(ctx,
			"INSERT INTO service_stats (tenant_id, site_id, service_name, operation_name, ts_bucket, request_count, version) VALUES ('default', $1, 'api', $2, $3, $4, $5)",
			site, op, bucket, fmt.Sprint(version), version); err != nil {
			t.Fatal(err)
		}
	}
	// 30 expired buckets, each written three times (two superseded
	// versions), plus a recent bucket for the same operations.
	for i := 0; i < 30; i++ {
		op := fmt.Sprintf("GET /r%d", i)
		for v := int64(1); v <= 3; v++ {
			insert(op, oldBucket, v)
		}
		insert(op, newBucket, 1)
	}
	count := func(where string, args ...any) int64 {
		t.Helper()
		rows, err := nucleus.Query[countRow](ctx, db.SQL(), "SELECT COUNT(*) AS n FROM service_stats WHERE "+where, args...)
		if err != nil || len(rows) != 1 {
			t.Fatalf("count: %v", err)
		}
		return rows[0].N
	}
	svc := NewRetentionServiceWithPolicies(db, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	cutoff := now.Add(-30 * 24 * time.Hour).UnixMilli()
	deleted, err := svc.cleanupWhere(ctx, "service_stats", "site_id = $1 AND ts_bucket < $2", []any{site, cutoff},
		append(append([]string(nil), retentionKeys["service_stats"]...), "ts_bucket"))
	if err != nil {
		if strings.Contains(err.Error(), "physical rows") {
			t.Fatalf("retention refused to delete superseded versions of expired rows: %v", err)
		}
		t.Fatal(err)
	}
	if left := count("site_id = $1 AND ts_bucket < $2", site, cutoff); left != 0 {
		t.Fatalf("%d expired rows left (deleted %d)", left, deleted)
	}
	if kept := count("site_id = $1 AND ts_bucket = $2", site, newBucket); kept != 30 {
		t.Fatalf("recent buckets: %d of 30 kept", kept)
	}
}
