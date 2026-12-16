package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neutron-build/neutron/go/neutron"

	"github.com/useteploy/teploy-observe/internal/platform"
	"github.com/useteploy/teploy-observe/internal/principals"
)

// The tests in this file need no engine: the handlers under test decide from
// a few questions, and those are answered from memory. What stands behind
// the answers — the setup claim on a real store — is covered on an engine by
// TestSetupWizardIsRefusedOnceTheInstallIsSetUp.

const setupTestPassword = "correcthorsebatterystaple"

// fakeSetupGate answers the setup wizard's questions from memory.
type fakeSetupGate struct {
	oidc  bool
	grace bool
	err   error
	// created is what EnsureAdmin reports: false when another request won
	// the bootstrap race.
	created     bool
	graceCalls  int
	ensureCalls int
	loginCalls  int
}

func (f *fakeSetupGate) OIDCEnabled() bool { return f.oidc }

func (f *fakeSetupGate) InGracePeriod(context.Context) (bool, error) {
	f.graceCalls++
	return f.grace, f.err
}

func (f *fakeSetupGate) EnsureAdmin(context.Context, string, string) (bool, error) {
	f.ensureCalls++
	return f.created, nil
}

func (f *fakeSetupGate) Login(context.Context, string, string) (string, error) {
	f.loginCalls++
	return "a-session-token", nil
}

func getSetupStatus(gate *fakeSetupGate) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	setupStatusHandler(gate)(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/setup", nil))
	return rec
}

func postSetup(gate *fakeSetupGate, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	setupCreateHandler(gate)(rec, req)
	return rec
}

func TestSetupStatusOffersTheWizardOnlyToANeverSetUpInstall(t *testing.T) {
	cases := []struct {
		name string
		gate fakeSetupGate
		// wantGraceCalls: whether the install's state has to be read at all.
		wantGraceCalls int
		wantStatus     int
		wantBody       string
	}{
		{
			name:           "never set up",
			gate:           fakeSetupGate{grace: true},
			wantGraceCalls: 1,
			wantStatus:     http.StatusOK,
			wantBody:       `{"needs_setup":true}`,
		},
		{
			// The regression. An install that was set up and then lost its
			// account rows used to answer true here, sending the browser to
			// a wizard that would then hand the install to whoever ran it.
			name:           "set up, whether or not accounts remain",
			gate:           fakeSetupGate{},
			wantGraceCalls: 1,
			wantStatus:     http.StatusOK,
			wantBody:       `{"needs_setup":false}`,
		},
		{
			name:           "SSO configured: the IdP admits, the wizard is not offered",
			gate:           fakeSetupGate{oidc: true, grace: true, err: errors.New("the store must not be asked")},
			wantGraceCalls: 0,
			wantStatus:     http.StatusOK,
			wantBody:       `{"needs_setup":false}`,
		},
		{
			name:           "store cannot answer: no answer is not an offer",
			gate:           fakeSetupGate{err: errors.New("store unavailable")},
			wantGraceCalls: 1,
			wantStatus:     http.StatusInternalServerError,
			wantBody:       `db unavailable`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gate := tc.gate
			rec := getSetupStatus(&gate)
			if rec.Code != tc.wantStatus {
				t.Errorf("status %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Errorf("body %q does not contain %q", rec.Body.String(), tc.wantBody)
			}
			if gate.graceCalls != tc.wantGraceCalls {
				t.Errorf("the install's state was read %d time(s), want %d", gate.graceCalls, tc.wantGraceCalls)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" && tc.wantStatus == http.StatusOK {
				t.Errorf("Cache-Control %q: the wizard's answer must not be cached", got)
			}
		})
	}
}

func TestSetupCreateIsRefusedOnceTheInstallIsSetUp(t *testing.T) {
	valid := `{"username":"admin","password":"` + setupTestPassword + `"}`

	t.Run("never set up: the wizard creates the admin and signs in", func(t *testing.T) {
		gate := &fakeSetupGate{grace: true, created: true}
		rec := postSetup(gate, valid)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"token":"a-session-token"`) {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		if gate.ensureCalls != 1 || gate.loginCalls != 1 {
			t.Errorf("EnsureAdmin called %d time(s), Login %d; want 1 each", gate.ensureCalls, gate.loginCalls)
		}
	})

	t.Run("never set up, but another request won the race", func(t *testing.T) {
		gate := &fakeSetupGate{grace: true}
		rec := postSetup(gate, valid)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "setup already complete") {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		if gate.loginCalls != 0 {
			t.Error("a request that created nothing was signed in")
		}
	})

	t.Run("never set up, weak password", func(t *testing.T) {
		gate := &fakeSetupGate{grace: true, created: true}
		rec := postSetup(gate, `{"username":"admin","password":"short"}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
		}
		if gate.ensureCalls != 0 {
			t.Error("a password below the shared policy created an admin")
		}
	})

	// The regression. Each refused request carries a body that is not valid
	// JSON: the refusal has to come before the body is read (R02), so a 400
	// here would mean the route parsed — and hashed — on a set-up install.
	refusals := []struct {
		name string
		gate fakeSetupGate
		// wantGateErrs: 1 when the state was read, 0 when it did not need to be.
		wantGateCalls int
		wantStatus    int
		wantBody      string
	}{
		{
			name:          "set up, account rows gone",
			gate:          fakeSetupGate{},
			wantGateCalls: 1,
			wantStatus:    http.StatusConflict,
			wantBody:      "setup already complete",
		},
		{
			name:          "store cannot answer",
			gate:          fakeSetupGate{err: errors.New("store unavailable")},
			wantGateCalls: 1,
			wantStatus:    http.StatusInternalServerError,
			wantBody:      "db unavailable",
		},
		{
			name:          "SSO configured",
			gate:          fakeSetupGate{oidc: true, grace: true},
			wantGateCalls: 0,
			wantStatus:    http.StatusForbidden,
			wantBody:      "public local-account setup is disabled while OIDC is enabled",
		},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			gate := tc.gate
			rec := postSetup(&gate, `{"username":"admin","password":`)
			if rec.Code != tc.wantStatus {
				t.Errorf("status %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Errorf("body %q does not contain %q", rec.Body.String(), tc.wantBody)
			}
			if gate.graceCalls != tc.wantGateCalls {
				t.Errorf("the install's state was read %d time(s), want %d", gate.graceCalls, tc.wantGateCalls)
			}
			if gate.ensureCalls != 0 || gate.loginCalls != 0 {
				t.Errorf("a refused request reached EnsureAdmin (%d) or Login (%d)", gate.ensureCalls, gate.loginCalls)
			}
		})
	}
}

// --- account and role routes ---

type fakeUserCreator struct {
	user  *platform.User
	err   error
	calls int
}

func (f *fakeUserCreator) Create(context.Context, string, string, string, string, string) (*platform.User, error) {
	f.calls++
	return f.user, f.err
}

type fakeClaimer struct {
	err   error
	calls int
}

func (f *fakeClaimer) MarkBootstrapped(context.Context) error {
	f.calls++
	return f.err
}

type fakeRoleUpdater struct {
	err   error
	calls int
}

func (f *fakeRoleUpdater) UpdateRole(context.Context, string, string) error {
	f.calls++
	return f.err
}

func TestCreateUserMarksTheInstallAsSetUp(t *testing.T) {
	input := createUserInput{Username: "dana", Email: "dana@example.com", Password: setupTestPassword, Role: "admin"}

	t.Run("a created account marks the install", func(t *testing.T) {
		creator := &fakeUserCreator{user: &platform.User{UserID: "u1", Username: input.Username}}
		claims := &fakeClaimer{}
		user, err := createUserHandler(creator, claims)(context.Background(), input)
		if err != nil {
			t.Fatalf("create user: %v", err)
		}
		if user.UserID != "u1" {
			t.Errorf("returned user %q, want the created one", user.UserID)
		}
		if creator.calls != 1 || claims.calls != 1 {
			t.Errorf("Create called %d time(s), MarkBootstrapped %d; want 1 each — an account must not exist on an unmarked install",
				creator.calls, claims.calls)
		}
	})

	t.Run("an account that cannot mark the install is reported, not hidden", func(t *testing.T) {
		creator := &fakeUserCreator{user: &platform.User{UserID: "u1"}}
		claims := &fakeClaimer{err: errors.New("kv unavailable")}
		_, err := createUserHandler(creator, claims)(context.Background(), input)
		var appErr *neutron.AppError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusInternalServerError {
			t.Fatalf("error %v, want a 500 that says the account was created", err)
		}
		if !strings.Contains(appErr.Detail, "account created") || !strings.Contains(appErr.Detail, "restart") {
			t.Errorf("the admin is told %q; it must say the account exists and what completes the marking", appErr.Detail)
		}
	})

	t.Run("an account that is not created does not mark the install", func(t *testing.T) {
		creator := &fakeUserCreator{err: principals.ErrUsernameTaken}
		claims := &fakeClaimer{}
		_, err := createUserHandler(creator, claims)(context.Background(), input)
		var appErr *neutron.AppError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusBadRequest {
			t.Fatalf("error %v, want 400", err)
		}
		if claims.calls != 0 {
			t.Error("the install was marked although no account was created")
		}
	})

	t.Run("a weak password neither creates nor marks", func(t *testing.T) {
		creator := &fakeUserCreator{user: &platform.User{UserID: "u1"}}
		claims := &fakeClaimer{}
		_, err := createUserHandler(creator, claims)(context.Background(),
			createUserInput{Username: "dana", Password: "short"})
		var appErr *neutron.AppError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusBadRequest {
			t.Fatalf("error %v, want 400", err)
		}
		if creator.calls != 0 || claims.calls != 0 {
			t.Errorf("Create called %d time(s), MarkBootstrapped %d; a refused request must reach neither",
				creator.calls, claims.calls)
		}
	})
}

func TestUpdateRoleAnswersTheLastAdministratorRefusal(t *testing.T) {
	cases := []struct {
		name string
		err  error
		// wantStatus 0: the handler returns nil.
		wantStatus int
		wantDetail string
	}{
		{name: "an ordinary role change goes through", err: nil},
		{
			// Wrapped, as a service layer would hand it up.
			name:       "demoting the last local administrator is a 409 that says so",
			err:        fmt.Errorf("user u1: %w", principals.ErrLastLocalAdmin),
			wantStatus: http.StatusConflict,
			wantDetail: "cannot demote the last local administrator",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := updateUserRoleHandler(&fakeRoleUpdater{err: tc.err})(
				context.Background(), updateRoleInput{UserID: "u1", Role: "viewer"})
			if tc.wantStatus == 0 {
				if err != nil {
					t.Fatalf("error %v, want nil", err)
				}
				return
			}
			var appErr *neutron.AppError
			if !errors.As(err, &appErr) || appErr.Status != tc.wantStatus {
				t.Fatalf("error %v, want status %d", err, tc.wantStatus)
			}
			if !strings.Contains(appErr.Detail, tc.wantDetail) {
				t.Errorf("detail %q does not say %q", appErr.Detail, tc.wantDetail)
			}
		})
	}

	t.Run("any other failure is left to the router as an error", func(t *testing.T) {
		boom := errors.New("store unavailable")
		_, err := updateUserRoleHandler(&fakeRoleUpdater{err: boom})(
			context.Background(), updateRoleInput{UserID: "u1", Role: "viewer"})
		var appErr *neutron.AppError
		if !errors.Is(err, boom) || errors.As(err, &appErr) {
			t.Fatalf("error %v, want the store's own error unmapped", err)
		}
	})

	t.Run("missing input is refused before the store is asked", func(t *testing.T) {
		updater := &fakeRoleUpdater{}
		_, err := updateUserRoleHandler(updater)(context.Background(), updateRoleInput{UserID: "u1"})
		var appErr *neutron.AppError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusBadRequest || updater.calls != 0 {
			t.Fatalf("error %v (store asked %d time(s)), want 400 with no store call", err, updater.calls)
		}
	})
}
