package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/auth"
	"github.com/useteploy/teploy-observe/internal/nucleustest"
	"github.com/useteploy/teploy-observe/internal/schema"
)

// setupClaimKey is the setup claim, which this package can only name: it is
// unexported in internal/auth, where it is taken and read.
const setupClaimKey = "auth:bootstrap_admin_claimed"

// TestSetupWizardIsRefusedOnceTheInstallIsSetUp drives the wizard's two
// handlers against the real setup claim. It needs an engine and skips
// without one.
func TestSetupWizardIsRefusedOnceTheInstallIsSetUp(t *testing.T) {
	ctx := context.Background()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Skipf("nucleus not reachable: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := schema.Apply(ctx, db); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	authSvc := auth.NewAuthService(db, strings.Repeat("w", 48), slog.New(slog.NewTextHandler(io.Discard, nil)))

	// The account rows and the claim are shared with every other test on
	// this engine, and the rest of this package is written against an
	// install that HAS an account (CI boots one before the suite). Start
	// from an install that has never been set up, and leave one with an
	// account behind.
	reset := func() {
		t.Helper()
		bg := context.Background()
		if _, err := db.SQL().Exec(bg, "DELETE FROM principals"); err != nil {
			t.Fatalf("clear accounts: %v", err)
		}
		if _, err := db.KV().Delete(bg, setupClaimKey); err != nil {
			t.Fatalf("clear setup claim: %v", err)
		}
	}
	// Runs before the pool is closed: cleanups are last-registered, first
	// run, and the close was registered above.
	t.Cleanup(func() {
		reset()
		if _, err := authSvc.EnsureAdmin(context.Background(), "setup-test-admin", setupTestPassword); err != nil {
			t.Errorf("leave an install with an account for the rest of the suite: %v", err)
		}
	})
	reset()

	status := func() string {
		t.Helper()
		rec := httptest.NewRecorder()
		setupStatusHandler(authSvc)(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/setup", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("setup status: %d %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	post := func() *httptest.ResponseRecorder {
		t.Helper()
		body := `{"username":"wizard-admin","password":"` + setupTestPassword + `"}`
		rec := httptest.NewRecorder()
		setupCreateHandler(authSvc)(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(body)))
		return rec
	}

	// The engine can answer a read from before a just-committed write, so
	// give it a moment to agree that the install is empty before asking the
	// wizard about it: a count that still saw the old rows would answer
	// needs_setup:false for the wrong reason.
	awaitLocalAccounts(t, ctx, authSvc, 0)

	// 1. Never set up: the wizard is offered, and completing it takes the
	// claim.
	if got := status(); got != `{"needs_setup":true}` {
		t.Fatalf("a never-set-up install answers %s", got)
	}
	if rec := post(); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"token"`) {
		t.Fatalf("the wizard did not complete on a never-set-up install: %d %s", rec.Code, rec.Body.String())
	}
	claim, err := db.KV().Get(ctx, setupClaimKey)
	if err != nil {
		t.Fatalf("read setup claim: %v", err)
	}
	if claim == nil {
		t.Fatal("the wizard created the admin without taking the setup claim")
	}

	// 2. The account rows vanish. Asked of the account count alone, this
	// was indistinguishable from 1: the browser was sent back to the wizard,
	// which then handed the install to whoever completed it.
	if _, err := db.SQL().Exec(ctx, "DELETE FROM principals"); err != nil {
		t.Fatalf("drop accounts: %v", err)
	}
	if got := status(); got != `{"needs_setup":false}` {
		t.Fatalf("an install that was set up and lost its accounts offers the wizard again: %s", got)
	}
	if rec := post(); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "setup already complete") {
		t.Fatalf("the wizard completed on an install that was already set up: %d %s", rec.Code, rec.Body.String())
	}

	// The refused request created nothing.
	awaitLocalAccounts(t, ctx, authSvc, 0)
}

// awaitLocalAccounts waits for the store to report n local accounts. The
// engine can answer a read from before a just-committed write, and nothing
// in the test above is about that window; a count that never settles still
// fails.
func awaitLocalAccounts(t *testing.T, ctx context.Context, svc *auth.AuthService, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var count int64
	var err error
	for {
		count, err = svc.Principals().CountLocal(ctx)
		if err == nil && count == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d local account(s): last count %d, err %v", want, count, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
