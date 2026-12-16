package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neutron-build/neutron/go/neutron"
)

// The tests in this file need no engine. The gate that stands between an
// anonymous caller and the dashboard is a decision over two reads, and those
// reads are fields on AuthService precisely so this table runs everywhere —
// a store-backed test only executes in the integration jobs, which left the
// gate's refusals unverified by a plain `go test ./...`. The production reads
// behind the fields are exercised against a real engine in
// bootstrap_claim_test.go.

// gateFixture is an AuthService whose two gate reads answer from memory.
type gateFixture struct {
	svc  *AuthService
	logs *bytes.Buffer

	count      int64
	claimed    bool
	countErr   error
	claimErr   error
	countReads int
	claimReads int
}

func newGateFixture() *gateFixture {
	f := &gateFixture{logs: &bytes.Buffer{}}
	f.svc = NewAuthService(nil, "test-secret-test-secret-test-secret!",
		slog.New(slog.NewTextHandler(f.logs, nil)))
	f.svc.localCount = func(context.Context) (int64, error) {
		f.countReads++
		return f.count, f.countErr
	}
	f.svc.bootstrapClaimSet = func(context.Context) (bool, error) {
		f.claimReads++
		return f.claimed, f.claimErr
	}
	return f
}

// configure puts the install in one of the states a gate can meet. They are
// named for what the install has been through, not for the raw reads.
type installShape string

const (
	freshInstall   installShape = "never set up"
	setupThenEmpty installShape = "set up, account rows gone"
	withAccounts   installShape = "accounts exist"
	storeDown      installShape = "store cannot answer"
	kvDown         installShape = "no accounts, and the claim cannot be read"
)

func (f *gateFixture) configure(shape installShape, oidc bool) {
	f.svc.SetOIDCEnabled(oidc)
	switch shape {
	case freshInstall:
		f.count, f.claimed = 0, false
	case setupThenEmpty:
		f.count, f.claimed = 0, true
	case withAccounts:
		f.count, f.claimed = 2, true
	case storeDown:
		f.count, f.claimed, f.countErr = 0, false, errors.New("store unavailable")
	case kvDown:
		f.count, f.claimed, f.claimErr = 0, true, errors.New("kv unavailable")
	}
}

func TestBootstrapPlan(t *testing.T) {
	cases := []struct {
		name        string
		count       int64
		claimed     bool
		passwordSet bool
		want        bootstrapAction
	}{
		{"never set up, no password: leave it to the wizard", 0, false, false, bootstrapWizard},
		{"never set up, password supplied: seed the admin", 0, false, true, bootstrapSeed},
		{"locked, no password: log the recovery", 0, true, false, bootstrapLocked},
		{"locked, password supplied: recreate the admin", 0, true, true, bootstrapRecover},
		{"accounts without the claim, no password: backfill", 3, false, false, bootstrapBackfill},
		{"accounts without the claim, password supplied: still only backfill", 3, false, true, bootstrapBackfill},
		{"accounts and the claim: nothing to do", 1, true, false, bootstrapNothing},
		{"accounts, the claim and a password: nothing to do", 1, true, true, bootstrapNothing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := bootstrapPlan(tc.count, tc.claimed, tc.passwordSet); got != tc.want {
				t.Errorf("bootstrapPlan(%d, %v, %v) = %d, want %d", tc.count, tc.claimed, tc.passwordSet, got, tc.want)
			}
		})
	}
}

// TestAccessState_DecisionTable is the regression for the gate itself. The
// row that matters most is "set up, account rows gone": the gates used to
// ask only for the account count and answered that one as grace, reopening
// the dashboard to whoever arrived first.
func TestAccessState_DecisionTable(t *testing.T) {
	cases := []struct {
		shape installShape
		oidc  bool
		want  accessState
		// which of the two reads the gate is allowed to make
		wantCountReads, wantClaimReads int
		wantErr                        bool
	}{
		{shape: freshInstall, want: accessGrace, wantCountReads: 1, wantClaimReads: 1},
		{shape: setupThenEmpty, want: accessLocked, wantCountReads: 1, wantClaimReads: 1},
		// An install with accounts never consults the claim, so a KV store
		// that cannot answer cannot take it offline.
		{shape: withAccounts, want: accessEnforced, wantCountReads: 1},
		{shape: storeDown, want: accessEnforced, wantCountReads: 1, wantErr: true},
		{shape: kvDown, want: accessEnforced, wantCountReads: 1, wantClaimReads: 1, wantErr: true},
		// With SSO configured the claim is not consulted — such an install is
		// never open, and never locked either — but the count still is: a
		// store that cannot answer has to stop the request before any
		// credential is looked at, or an outage reads as an expired session.
		{shape: freshInstall, oidc: true, want: accessEnforced, wantCountReads: 1},
		{shape: setupThenEmpty, oidc: true, want: accessEnforced, wantCountReads: 1},
		{shape: storeDown, oidc: true, want: accessEnforced, wantCountReads: 1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(string(tc.shape)+"/sso="+map[bool]string{true: "on", false: "off"}[tc.oidc], func(t *testing.T) {
			f := newGateFixture()
			f.configure(tc.shape, tc.oidc)

			state, err := f.svc.accessState(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("accessState error = %v, want error %v", err, tc.wantErr)
			}
			if err != nil && state != accessEnforced {
				t.Errorf("on error the state is %d; it must be the closed one (%d)", state, accessEnforced)
			}
			if state != tc.want {
				t.Errorf("accessState = %d, want %d", state, tc.want)
			}
			if f.countReads != tc.wantCountReads || f.claimReads != tc.wantClaimReads {
				t.Errorf("reads made: count %d, claim %d; want %d and %d",
					f.countReads, f.claimReads, tc.wantCountReads, tc.wantClaimReads)
			}

			// InGracePeriod is the setup wizard's question, and must agree.
			grace, err := f.svc.InGracePeriod(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("InGracePeriod error = %v, want error %v", err, tc.wantErr)
			}
			if wantGrace := tc.want == accessGrace; grace != wantGrace {
				t.Errorf("InGracePeriod = %v, want %v", grace, wantGrace)
			}
		})
	}
}

// gateCase is one install state, run through both dashboard middlewares.
type gateCase struct {
	shape installShape
	oidc  bool

	wantStatus int
	// served: the protected handler runs without a session (grace only).
	served bool
	// wantBody: a fragment the refusal must carry.
	wantBody string
}

func gateCases() []gateCase {
	return []gateCase{
		{shape: freshInstall, wantStatus: http.StatusOK, served: true},
		{shape: setupThenEmpty, wantStatus: http.StatusServiceUnavailable, wantBody: LockedMessage},
		{shape: storeDown, wantStatus: http.StatusInternalServerError, wantBody: "auth check unavailable"},
		{shape: kvDown, wantStatus: http.StatusInternalServerError, wantBody: "auth check unavailable"},
		// With SSO configured an install that was never set up still has to
		// authenticate; the request below carries no session.
		{shape: freshInstall, oidc: true, wantStatus: http.StatusUnauthorized},
		{shape: setupThenEmpty, oidc: true, wantStatus: http.StatusUnauthorized},
		// Under SSO a store outage must still stop the request here. Falling
		// through to token validation would answer 401, which the dashboard
		// takes as an expired session: it drops the token and redirects to
		// a login form.
		{shape: storeDown, oidc: true, wantStatus: http.StatusInternalServerError, wantBody: "auth check unavailable"},
	}
}

// runGate sends an unauthenticated request through mw, and reports the
// status, the body and whether the protected handler ran.
func runGate(mw neutron.Middleware) (int, string, bool) {
	served := false
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		served = true
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sites", nil))
	return rec.Code, rec.Body.String(), served
}

func TestRequireRole_GateTable(t *testing.T) {
	for _, tc := range gateCases() {
		t.Run(string(tc.shape)+"/sso="+map[bool]string{true: "on", false: "off"}[tc.oidc], func(t *testing.T) {
			f := newGateFixture()
			f.configure(tc.shape, tc.oidc)
			status, body, served := runGate(RequireRole(f.svc, RoleAdmin))
			checkGate(t, tc, status, body, served)
		})
	}
}

func TestJWTAuthMiddleware_GateTable(t *testing.T) {
	for _, tc := range gateCases() {
		t.Run(string(tc.shape)+"/sso="+map[bool]string{true: "on", false: "off"}[tc.oidc], func(t *testing.T) {
			f := newGateFixture()
			f.configure(tc.shape, tc.oidc)
			status, body, served := runGate(JWTAuthMiddleware(f.svc))
			checkGate(t, tc, status, body, served)
		})
	}
}

func checkGate(t *testing.T, tc gateCase, status int, body string, served bool) {
	t.Helper()
	if status != tc.wantStatus {
		t.Errorf("status %d, want %d: %s", status, tc.wantStatus, body)
	}
	if served != tc.served {
		t.Errorf("protected handler ran = %v, want %v", served, tc.served)
	}
	if tc.wantBody != "" && !strings.Contains(body, tc.wantBody) {
		t.Errorf("response does not carry %q: %s", tc.wantBody, body)
	}
	// A refusal never says a session would have helped: the dashboard turns
	// a 401 into a redirect to a login form, which on a locked install can
	// never succeed.
	if tc.wantStatus == http.StatusServiceUnavailable && strings.Contains(body, `"status":401`) {
		t.Errorf("a locked install must not answer 401: %s", body)
	}
}

// TestGateWithoutItsReadsFailsClosed: an AuthService built without
// NewAuthService has no reads behind the gate. That must be a refusal, not a
// panic in the middleware stack.
func TestGateWithoutItsReadsFailsClosed(t *testing.T) {
	svc := &AuthService{}
	if _, err := svc.accessState(context.Background()); err == nil {
		t.Fatal("accessState answered on a service with no reads behind it")
	}
	for _, mw := range []neutron.Middleware{JWTAuthMiddleware(svc), RequireRole(svc, RoleAdmin)} {
		status, _, served := runGate(mw)
		if status != http.StatusInternalServerError || served {
			t.Errorf("status %d (handler ran: %v), want 500 and no handler", status, served)
		}
	}
}

// TestJWTAuthMiddleware_LockedRefusesACredentialToo: on a locked install no
// token can be valid, and the refusal is decided before any credential is
// looked at — so a request that presents one is told why, not "invalid
// token", and never reaches the handler.
func TestJWTAuthMiddleware_LockedRefusesACredentialToo(t *testing.T) {
	f := newGateFixture()
	f.configure(setupThenEmpty, false)
	served := false
	h := JWTAuthMiddleware(f.svc)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		served = true
	}))

	for _, header := range []string{"Bearer not-a-real-token", "Bearer ", "Basic dXNlcjpwYXNz"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sites", nil)
		req.Header.Set("Authorization", header)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), LockedMessage) {
			t.Errorf("Authorization %q on a locked install: status %d, want 503 with the recovery: %s",
				header, rec.Code, rec.Body.String())
		}
	}
	if served {
		t.Error("a request with a credential reached the handler on a locked install")
	}
}

// TestLockedStateIsLoggedOnce: startup only sees an install that is already
// locked at boot, so the gate logs the state the first time a running
// process observes it — once, not on every request.
func TestLockedStateIsLoggedOnce(t *testing.T) {
	f := newGateFixture()
	f.configure(setupThenEmpty, false)
	h := JWTAuthMiddleware(f.svc)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for i := 0; i < 3; i++ {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/sites", nil))
	}

	logs := f.logs.String()
	if n := strings.Count(logs, "install is locked"); n != 1 {
		t.Errorf("the locked state was logged %d times, want once:\n%s", n, logs)
	}
	if !strings.Contains(logs, "OBSERVE_ADMIN_PASSWORD") {
		t.Errorf("the locked-state log does not say how to recover:\n%s", logs)
	}
	if !strings.Contains(logs, "level=ERROR") {
		t.Errorf("the locked state is not logged at Error:\n%s", logs)
	}
}

// TestRefusalsAreNotLoggedPerRequest keeps the gate quiet on the paths every
// request of a healthy install takes: only the one-time locked notice writes.
func TestRefusalsAreNotLoggedPerRequest(t *testing.T) {
	for _, shape := range []installShape{freshInstall, withAccounts, storeDown, kvDown} {
		f := newGateFixture()
		f.configure(shape, false)
		h := JWTAuthMiddleware(f.svc)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/sites", nil))
		if logs := f.logs.String(); logs != "" {
			t.Errorf("%s: the gate logged on an ordinary request:\n%s", shape, logs)
		}
	}
}

// TestRecoverAdminLeavesOtherInstallsAlone covers the guards in RecoverAdmin
// that keep it to a locked install. (Its write path needs a store; see
// bootstrap_claim_test.go.)
func TestRecoverAdminLeavesOtherInstallsAlone(t *testing.T) {
	const password = "correcthorsebatterystaple"
	cases := []struct {
		name    string
		shape   installShape
		wantErr bool
	}{
		{"never set up is EnsureAdmin's job, not a recovery", freshInstall, false},
		{"an install with accounts has nothing to recover", withAccounts, false},
		{"an unreadable count is an error, not a recovery", storeDown, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFixture()
			f.configure(tc.shape, false)
			created, err := f.svc.RecoverAdmin(context.Background(), "admin", password)
			if (err != nil) != tc.wantErr {
				t.Fatalf("RecoverAdmin error = %v, want error %v", err, tc.wantErr)
			}
			if created {
				t.Error("RecoverAdmin reported creating an admin on an install that is not locked")
			}
		})
	}

	t.Run("an unreadable claim is an error, not a fresh install", func(t *testing.T) {
		f := newGateFixture()
		f.count, f.claimed, f.claimErr = 0, true, errors.New("kv unavailable")
		if _, err := f.svc.RecoverAdmin(context.Background(), "admin", password); err == nil {
			t.Fatal("RecoverAdmin swallowed a claim read error")
		}
	})

	t.Run("a weak password is refused before anything is read", func(t *testing.T) {
		f := newGateFixture()
		f.configure(setupThenEmpty, false)
		if _, err := f.svc.RecoverAdmin(context.Background(), "admin", "short"); err == nil {
			t.Fatal("RecoverAdmin accepted a password below the shared policy")
		}
		if f.countReads != 0 || f.claimReads != 0 {
			t.Error("RecoverAdmin read the store before validating the password")
		}
	})
}

// TestReconcileBootstrap_ReadFailuresAreReturned: startup exits on an error
// from this, so it must never report success on a store it could not read.
func TestReconcileBootstrap_ReadFailuresAreReturned(t *testing.T) {
	for _, shape := range []installShape{storeDown, kvDown} {
		f := newGateFixture()
		f.configure(shape, false)
		if err := f.svc.ReconcileBootstrap(context.Background(), "admin", ""); err == nil {
			t.Errorf("%s: ReconcileBootstrap returned nil on an unreadable store", shape)
		}
	}
}

// TestReconcileBootstrap_NoActionStates: the two plans that need no write
// must really make none. The service here has no store at all, so a write
// would not be survivable.
func TestReconcileBootstrap_NoActionStates(t *testing.T) {
	t.Run("fresh install without a password is left to the wizard", func(t *testing.T) {
		f := newGateFixture()
		f.configure(freshInstall, false)
		if err := f.svc.ReconcileBootstrap(context.Background(), "admin", ""); err != nil {
			t.Fatalf("ReconcileBootstrap: %v", err)
		}
		if f.logs.String() != "" {
			t.Errorf("a fresh install is not an incident:\n%s", f.logs.String())
		}
	})

	t.Run("accounts and the claim: nothing to do", func(t *testing.T) {
		f := newGateFixture()
		f.configure(withAccounts, false)
		if err := f.svc.ReconcileBootstrap(context.Background(), "admin", "a-password-that-is-ignored"); err != nil {
			t.Fatalf("ReconcileBootstrap: %v", err)
		}
		if f.logs.String() != "" {
			t.Errorf("a healthy install is not an incident:\n%s", f.logs.String())
		}
	})
}

// TestReconcileBootstrap_LockedWithoutPasswordLogsTheRecovery: the boot-time
// half of the locked-state log.
func TestReconcileBootstrap_LockedWithoutPasswordLogsTheRecovery(t *testing.T) {
	f := newGateFixture()
	f.configure(setupThenEmpty, false)
	if err := f.svc.ReconcileBootstrap(context.Background(), "admin", ""); err != nil {
		t.Fatalf("ReconcileBootstrap: %v", err)
	}
	logs := f.logs.String()
	if !strings.Contains(logs, "level=ERROR") || !strings.Contains(logs, "OBSERVE_ADMIN_PASSWORD") {
		t.Errorf("a locked install booted without a password and did not log the recovery at Error:\n%s", logs)
	}

	t.Run("with SSO configured the install is not locked", func(t *testing.T) {
		f := newGateFixture()
		f.configure(setupThenEmpty, true)
		if err := f.svc.ReconcileBootstrap(context.Background(), "admin", ""); err != nil {
			t.Fatalf("ReconcileBootstrap: %v", err)
		}
		if f.logs.String() != "" {
			t.Errorf("SSO is a way in, so this is not a locked install:\n%s", f.logs.String())
		}
	})
}
