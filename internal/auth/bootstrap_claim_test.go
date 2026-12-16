package auth

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/nucleustest"
	"github.com/useteploy/teploy-observe/internal/principals"
)

// These tests need a real engine and skip without one (connect). They cover
// what the decision-table tests in grace_gate_test.go replace with memory:
// the production reads and writes behind the gate — the KV claim, the
// principals table, and the recovery that inserts into it.

// connectInstall is connect plus a guarantee about install-wide state. The
// tests below overwrite every principal row and the bootstrap claim, so both
// are cleared before the test and again after it. Order matters: Go runs a
// test's deferred calls before its cleanups, so a `defer done()` would close
// the pool before a cleanup registered here could use it — the close is
// registered first, and cleanups run last-registered first.
func connectInstall(t *testing.T) (context.Context, *nucleus.Client) {
	t.Helper()
	ctx, db, done := connect(t)
	t.Cleanup(done)
	t.Cleanup(func() { resetInstall(t, context.Background(), db) })
	resetInstall(t, ctx, db)
	return ctx, db
}

// resetInstall puts the store in the state of an install that has never
// been set up: no principal row, no bootstrap claim.
func resetInstall(t *testing.T, ctx context.Context, db *nucleus.Client) {
	t.Helper()
	if _, err := db.SQL().Exec(ctx, "DELETE FROM principals"); err != nil {
		t.Fatalf("clear principals: %v", err)
	}
	if _, err := db.KV().Delete(ctx, bootstrapClaimKey); err != nil {
		t.Fatalf("clear bootstrap claim: %v", err)
	}
}

func claimIsSet(t *testing.T, ctx context.Context, db *nucleus.Client) bool {
	t.Helper()
	value, err := db.KV().Get(ctx, bootstrapClaimKey)
	if err != nil {
		t.Fatalf("read bootstrap claim: %v", err)
	}
	return value != nil
}

func takeClaim(t *testing.T, ctx context.Context, db *nucleus.Client) {
	t.Helper()
	if err := db.KV().Set(ctx, bootstrapClaimKey, []byte("1")); err != nil {
		t.Fatalf("take bootstrap claim: %v", err)
	}
}

func loggingService(db *nucleus.Client, logs io.Writer) *AuthService {
	return NewAuthService(db, "test-secret-test-secret-test-secret!", slog.New(slog.NewTextHandler(logs, nil)))
}

// eventually polls cond until it holds. The engine can now and then answer
// a read from before a just-committed write, and none of these tests is
// about that window; a condition that never holds still fails.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// awaitState waits for the gate to settle on want, and checks that
// InGracePeriod — the setup wizard's question — agrees with it.
func awaitState(t *testing.T, svc *AuthService, ctx context.Context, want accessState) {
	t.Helper()
	eventually(t, "the gate to report "+stateName(want), func() bool {
		state, err := svc.accessState(ctx)
		return err == nil && state == want
	})
	grace, err := svc.InGracePeriod(ctx)
	if err != nil {
		t.Fatalf("InGracePeriod: %v", err)
	}
	if grace != (want == accessGrace) {
		t.Fatalf("InGracePeriod = %v while the gate reports %s", grace, stateName(want))
	}
}

// awaitLocalCount waits for the store to report n local accounts.
func awaitLocalCount(t *testing.T, svc *AuthService, ctx context.Context, want int64) {
	t.Helper()
	eventually(t, fmt.Sprintf("%d local account(s)", want), func() bool {
		count, err := svc.Principals().CountLocal(ctx)
		return err == nil && count == want
	})
}

func stateName(s accessState) string {
	switch s {
	case accessGrace:
		return "grace"
	case accessLocked:
		return "locked"
	default:
		return "enforced"
	}
}

// TestGateFollowsTheClaimOnTheStore walks an install through the states the
// gate distinguishes, on the real KV claim and principals table.
func TestGateFollowsTheClaimOnTheStore(t *testing.T) {
	ctx, db := connectInstall(t)
	svc := testService(db)

	// Never set up: no account, no claim.
	awaitState(t, svc, ctx, accessGrace)

	// Set up, then the account rows are gone. The claim is what keeps this
	// closed; before it was consulted, this exact state was the grace
	// period, open to whoever arrived first.
	takeClaim(t, ctx, db)
	awaitState(t, svc, ctx, accessLocked)

	// An account exists: enforced, whatever the claim says.
	id := seedLocalPrincipal(t, svc, uniqueSite("gatestore"), "admin-password-1", RoleAdmin, principals.OriginAdmin)
	awaitState(t, svc, ctx, accessEnforced)

	// An install with accounts does not depend on the claim being readable
	// — or, as for an install that predates it, on it existing at all.
	if _, err := db.KV().Delete(ctx, bootstrapClaimKey); err != nil {
		t.Fatalf("drop claim: %v", err)
	}
	awaitState(t, svc, ctx, accessEnforced)

	// Lose the account again, this time with no claim behind it.
	if _, err := db.SQL().Exec(ctx, "DELETE FROM principals WHERE id = $1", id); err != nil {
		t.Fatalf("drop account: %v", err)
	}
	awaitState(t, svc, ctx, accessGrace)
}

// TestEnsureAdminTakesTheClaim: the setup wizard's write path is the one
// that must leave the install marked as set up, because the wizard is the
// way a fresh install normally gets its first account.
func TestEnsureAdminTakesTheClaim(t *testing.T) {
	ctx, db := connectInstall(t)
	svc := testService(db)
	const password = "correcthorsebatterystaple"

	created, err := svc.EnsureAdmin(ctx, uniqueSite("claimtaker"), password)
	if err != nil || !created {
		t.Fatalf("EnsureAdmin on a never-set-up install: created %v, err %v", created, err)
	}
	if !claimIsSet(t, ctx, db) {
		t.Fatal("EnsureAdmin created the admin without taking the setup claim")
	}
	awaitState(t, svc, ctx, accessEnforced)

	// The account rows vanish. Setup is NOT offered again: EnsureAdmin is
	// the authoritative check behind the wizard's POST.
	if _, err := db.SQL().Exec(ctx, "DELETE FROM principals"); err != nil {
		t.Fatalf("drop accounts: %v", err)
	}
	awaitState(t, svc, ctx, accessLocked)
	created, err = svc.EnsureAdmin(ctx, uniqueSite("takenover"), password)
	if err != nil {
		t.Fatalf("EnsureAdmin on a locked install: %v", err)
	}
	if created {
		t.Fatal("EnsureAdmin created an admin on an install whose claim is taken — the wizard could be re-run to take it over")
	}
	awaitLocalCount(t, svc, ctx, 0)
}

// TestRecoverAdminRecreatesTheAdminOnALockedInstall is the recovery path:
// a set-up install that lost every account is let back in by a password in
// the environment, and by nothing else.
func TestRecoverAdminRecreatesTheAdminOnALockedInstall(t *testing.T) {
	ctx, db := connectInstall(t)
	svc := testService(db)
	username := uniqueSite("recovered")
	const password = "correcthorsebatterystaple"

	// Not a recovery on an install that was never set up: nothing is created
	// and the claim is not taken.
	created, err := svc.RecoverAdmin(ctx, username, password)
	if err != nil || created {
		t.Fatalf("RecoverAdmin on a never-set-up install: created %v, err %v", created, err)
	}
	if claimIsSet(t, ctx, db) {
		t.Fatal("RecoverAdmin took the setup claim on an install that was never set up")
	}
	awaitState(t, svc, ctx, accessGrace)

	// Set it up, then lose the account.
	created, err = svc.EnsureAdmin(ctx, uniqueSite("lostadmin"), password)
	if err != nil || !created {
		t.Fatalf("EnsureAdmin: created %v, err %v", created, err)
	}
	if _, err := db.SQL().Exec(ctx, "DELETE FROM principals"); err != nil {
		t.Fatalf("drop accounts: %v", err)
	}
	awaitState(t, svc, ctx, accessLocked)

	created, err = svc.RecoverAdmin(ctx, username, password)
	if err != nil || !created {
		t.Fatalf("RecoverAdmin on a locked install: created %v, err %v", created, err)
	}

	// The account is an administrator, and it signs in — the point.
	var admin *principals.Principal
	eventually(t, "the recreated admin to be readable", func() bool {
		admin, err = svc.Principals().LocalByUsername(ctx, username)
		return err == nil && admin != nil
	})
	if admin.Kind != principals.KindLocal || admin.Role != RoleAdmin {
		t.Fatalf("recreated account is %s/%s, want local/admin", admin.Kind, admin.Role)
	}
	eventually(t, "the recreated admin to sign in", func() bool {
		_, err = svc.Login(ctx, username, password)
		return err == nil
	})
	awaitState(t, svc, ctx, accessEnforced)

	// With an account present there is nothing left to recover.
	created, err = svc.RecoverAdmin(ctx, username, password)
	if err != nil || created {
		t.Fatalf("RecoverAdmin on an install that has an account: created %v, err %v", created, err)
	}
	awaitLocalCount(t, svc, ctx, 1)
}

// TestReconcileBootstrapOnTheStore is the startup pass, end to end: one
// subtest per plan, each starting from the store state that plan is made for.
func TestReconcileBootstrapOnTheStore(t *testing.T) {
	const password = "correcthorsebatterystaple"

	// Resolve the engine here, in the parent. A subtest that skips leaves
	// this test reporting PASS, which reads as if the plans were exercised.
	nucleustest.DSN(t)

	t.Run("an install that predates the claim is marked, accounts untouched", func(t *testing.T) {
		ctx, db := connectInstall(t)
		var logs bytes.Buffer
		svc := loggingService(db, &logs)
		id := seedLocalPrincipal(t, svc, uniqueSite("predates"), "legacy-password-1", RoleAdmin, principals.OriginAdmin)
		if claimIsSet(t, ctx, db) {
			t.Fatal("precondition: the claim is already set")
		}

		if err := svc.ReconcileBootstrap(ctx, "admin", password); err != nil {
			t.Fatalf("ReconcileBootstrap: %v", err)
		}
		if !claimIsSet(t, ctx, db) {
			t.Fatal("an install with accounts but no claim was not marked as set up")
		}
		// Marking is all it does: the password supplied here must not add an
		// account to an install that already has one, or replace it.
		awaitLocalCount(t, svc, ctx, 1)
		var kept *principals.Principal
		eventually(t, "the existing account to be readable", func() bool {
			p, err := svc.Principals().ByID(ctx, id)
			kept = p
			return err == nil && p != nil
		})
		if kept.ID != id || !checkPassword("legacy-password-1", kept.PasswordHash) {
			t.Fatal("marking the install replaced the existing account")
		}
		if !strings.Contains(logs.String(), "marked an existing install as set up") || !strings.Contains(logs.String(), "level=INFO") {
			t.Errorf("marking an existing install was not logged at Info:\n%s", logs.String())
		}
		awaitState(t, svc, ctx, accessEnforced)

		// From here on, losing the rows is the locked state, not grace.
		if _, err := db.SQL().Exec(ctx, "DELETE FROM principals"); err != nil {
			t.Fatalf("drop accounts: %v", err)
		}
		awaitState(t, svc, ctx, accessLocked)
	})

	t.Run("a locked install with a password gets its admin back", func(t *testing.T) {
		ctx, db := connectInstall(t)
		var logs bytes.Buffer
		svc := loggingService(db, &logs)
		takeClaim(t, ctx, db)
		awaitState(t, svc, ctx, accessLocked)

		if err := svc.ReconcileBootstrap(ctx, "recovered-admin", password); err != nil {
			t.Fatalf("ReconcileBootstrap: %v", err)
		}
		awaitState(t, svc, ctx, accessEnforced)
		eventually(t, "the recreated admin to sign in", func() bool {
			_, err := svc.Login(ctx, "recovered-admin", password)
			return err == nil
		})
		if !strings.Contains(logs.String(), "re-provisioned the admin") || !strings.Contains(logs.String(), "level=WARN") {
			t.Errorf("re-provisioning the admin was not logged at Warn:\n%s", logs.String())
		}
	})

	t.Run("a locked install without a password stays closed and says why", func(t *testing.T) {
		ctx, db := connectInstall(t)
		var logs bytes.Buffer
		svc := loggingService(db, &logs)
		takeClaim(t, ctx, db)

		if err := svc.ReconcileBootstrap(ctx, "admin", ""); err != nil {
			t.Fatalf("ReconcileBootstrap: %v", err)
		}
		awaitState(t, svc, ctx, accessLocked)
		if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "OBSERVE_ADMIN_PASSWORD") {
			t.Errorf("a locked install started without a password and did not log the recovery at Error:\n%s", logs.String())
		}
	})

	t.Run("a never-set-up install with a password is seeded", func(t *testing.T) {
		ctx, db := connectInstall(t)
		svc := testService(db)

		if err := svc.ReconcileBootstrap(ctx, "seeded-admin", password); err != nil {
			t.Fatalf("ReconcileBootstrap: %v", err)
		}
		if !claimIsSet(t, ctx, db) {
			t.Fatal("seeding the admin did not take the setup claim")
		}
		awaitState(t, svc, ctx, accessEnforced)
	})

	t.Run("a never-set-up install without a password is left to the wizard", func(t *testing.T) {
		ctx, db := connectInstall(t)
		svc := testService(db)

		if err := svc.ReconcileBootstrap(ctx, "admin", ""); err != nil {
			t.Fatalf("ReconcileBootstrap: %v", err)
		}
		if claimIsSet(t, ctx, db) {
			t.Fatal("startup took the setup claim on an install that was never set up — the wizard would be refused")
		}
		awaitState(t, svc, ctx, accessGrace)
	})
}

// TestGateFailsClosedWhenKVCannotAnswer drives the production claim read
// through a client whose pool is closed. With no account on the install, a
// KV store that cannot answer must come back as an error — which the gate
// turns into a refusal — and never as "claim unset", which is the first-run
// grace period.
func TestGateFailsClosedWhenKVCannotAnswer(t *testing.T) {
	ctx, db := connectInstall(t)
	dead, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Fatalf("connect second client: %v", err)
	}
	dead.Close()

	var logs bytes.Buffer
	svc := testService(db)
	// Let the store settle on zero accounts first. A count that still saw
	// the rows this test just deleted would end the gate at "enforced"
	// before it ever reached the claim, and prove nothing about it.
	awaitLocalCount(t, svc, ctx, 0)
	// The count stays real (and reads zero); only the claim read is dead, and
	// it is the production one, bound to the closed client.
	svc.bootstrapClaimSet = loggingService(dead, &logs).bootstrapClaimSet

	if _, err := svc.accessState(ctx); err == nil {
		t.Fatal("a KV store that cannot answer read as an unset claim")
	}
	if _, err := svc.InGracePeriod(ctx); err == nil {
		t.Fatal("InGracePeriod reported grace on an install whose claim cannot be read")
	}

	served := false
	h := JWTAuthMiddleware(svc)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served = true }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sites", nil))
	if rec.Code != http.StatusInternalServerError || served {
		t.Fatalf("status %d (handler ran: %v), want 500 and no handler on an unreadable claim", rec.Code, served)
	}
}
