package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/neutron"
)

type passwordCheck struct{ want string }

func (p passwordCheck) Login(_ context.Context, _, password string) (string, error) {
	if password != p.want {
		return "", errors.New("auth: invalid credentials")
	}
	return "token", nil
}

// Re-review of the 2026-12 fixes, item 3: an attacker who sends a wrong
// password each time the per-account delay expires must not be able to keep
// the owner out. A browser that signed in successfully gets a signed
// HttpOnly, SameSite=Strict device cookie for that account, and presenting
// it skips the per-account delay.
func TestDeviceCookieLetsTheOwnerInDuringAGuessingAttack(t *testing.T) {
	devices := newLoginDeviceCookies("test-secret-test-secret-test-secret!", true)
	limiter := newAccountLoginLimiter(3, 15*time.Minute)
	app := neutron.New()
	g := app.Router().Group("/api/v1", devices.Middleware)
	neutron.Post(g, "/auth/login", loginHandler(passwordCheck{"right"}, nopAudit{}, limiter, devices))
	h := app.Handler()
	login := func(user, password string, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"`+user+`","password":"`+password+`"}`))
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// The owner signs in once and keeps the device cookie.
	rec := login("admin", "right", nil)
	if rec.Code/100 != 2 {
		t.Fatalf("owner sign-in: %d %s", rec.Code, rec.Body.String())
	}
	var device *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == loginDeviceCookieName {
			device = c
		}
	}
	if device == nil || !device.HttpOnly || !device.Secure || device.SameSite != http.SameSiteStrictMode || device.Path != "/api/v1/auth/login" {
		t.Fatalf("device cookie missing or weak: %+v", device)
	}

	// An attacker guesses until the account is delayed.
	for i := 0; i < 10; i++ {
		login("admin", "guess", nil)
	}
	if rec := login("admin", "right", nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("account not delayed without a device cookie: %d", rec.Code)
	}
	// The owner's browser gets in at once.
	if rec := login("Admin", "right", device); rec.Code/100 != 2 {
		t.Fatalf("owner with device cookie held out: %d %s", rec.Code, rec.Body.String())
	}
	// A cookie for another account, a tampered cookie, or an expired one
	// does not skip the delay.
	for i := 0; i < 10; i++ {
		login("admin", "guess", nil)
	}
	other := &http.Cookie{Name: loginDeviceCookieName, Value: devices.issue("someone-else")}
	tampered := &http.Cookie{Name: loginDeviceCookieName, Value: device.Value[:len(device.Value)-2] + "xx"}
	for name, c := range map[string]*http.Cookie{"other account": other, "tampered": tampered} {
		if rec := login("admin", "right", c); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s cookie skipped the delay: %d", name, rec.Code)
		}
	}
	devices.now = func() time.Time { return time.Now().Add(181 * 24 * time.Hour) }
	if rec := login("admin", "right", device); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expired cookie skipped the delay: %d", rec.Code)
	}
}
