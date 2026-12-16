package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/neutron"
)

type passwordCheck struct{ want string }

func fixedStamp(v string) func(context.Context, string) (string, error) {
	return func(context.Context, string) (string, error) { return v, nil }
}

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
	devices := newLoginDeviceCookies("test-secret-test-secret-test-secret!", true, fixedStamp("cred-v1"))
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
	other := &http.Cookie{Name: loginDeviceCookieName, Value: devices.issue("someone-else", newDeviceID(), "cred-v1")}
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

// credStore is a password check whose password, and so credential stamp,
// can change, and which counts the password checks it runs.
type credStore struct {
	mu       sync.Mutex
	password string
	version  int
	checks   atomic.Int64
}

func (c *credStore) Login(_ context.Context, _, password string) (string, error) {
	c.checks.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if password != c.password {
		return "", errors.New("auth: invalid credentials")
	}
	return "token", nil
}

func (c *credStore) stamp(context.Context, string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("v%d", c.version), nil
}

func (c *credStore) changePassword(p string) {
	c.mu.Lock()
	c.password, c.version = p, c.version+1
	c.mu.Unlock()
}

type deviceHarness struct {
	t     *testing.T
	creds *credStore
	h     http.Handler
}

func newDeviceHarness(t *testing.T) *deviceHarness {
	creds := &credStore{password: "right"}
	devices := newLoginDeviceCookies("test-secret-test-secret-test-secret!", false, creds.stamp)
	limiter := newAccountLoginLimiter(3, 15*time.Minute)
	app := neutron.New()
	g := app.Router().Group("/api/v1", devices.Middleware)
	neutron.Post(g, "/auth/login", loginHandler(creds, nopAudit{}, limiter, devices))
	return &deviceHarness{t: t, creds: creds, h: app.Handler()}
}

func (d *deviceHarness) login(password string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	d.h.ServeHTTP(rec, req)
	return rec
}

// ownerCookie signs in with the right password and returns the device cookie.
func (d *deviceHarness) ownerCookie(cookie *http.Cookie) *http.Cookie {
	d.t.Helper()
	rec := d.login(d.creds.password, cookie)
	if rec.Code/100 != 2 {
		d.t.Fatalf("owner sign-in: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == loginDeviceCookieName {
			return c
		}
	}
	d.t.Fatal("no device cookie issued")
	return nil
}

// lockAccount spends the account's free attempts so that a request without
// a trusted device cookie is refused before any password check.
func (d *deviceHarness) lockAccount() {
	d.t.Helper()
	for i := 0; i < 10; i++ {
		d.login("guess", nil)
	}
	if rec := d.login(d.creds.password, nil); rec.Code != http.StatusTooManyRequests {
		d.t.Fatalf("account not delayed: %d", rec.Code)
	}
}

// Final re-review, item 3: wrong passwords sent with a device cookie are
// counted per device. After deviceMaxFails of them the cookie no longer
// skips the per-account delay, so a copied cookie cannot be used to guess
// without limit; concurrent guesses cannot overrun the count; a successful
// sign-in clears it.
func TestDeviceCookieWrongPasswordsAreCountedPerDevice(t *testing.T) {
	d := newDeviceHarness(t)
	device := d.ownerCookie(nil)
	other := d.ownerCookie(nil) // a second browser
	if device.Value == other.Value || strings.Split(device.Value, ".")[1] == strings.Split(other.Value, ".")[1] {
		t.Fatal("two browsers got the same device id")
	}
	d.lockAccount()

	// A successful sign-in part way clears the count.
	for i := 0; i < deviceMaxFails-1; i++ {
		if rec := d.login("guess", device); rec.Code != http.StatusUnauthorized {
			t.Fatalf("guess %d with a trusted cookie: %d", i, rec.Code)
		}
	}
	device = d.ownerCookie(device)
	d.lockAccount()

	before := d.creds.checks.Load()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); d.login("guess", device) }()
	}
	wg.Wait()
	if n := d.creds.checks.Load() - before; n != deviceMaxFails {
		t.Fatalf("20 concurrent guesses with one cookie ran %d password checks, want %d", n, deviceMaxFails)
	}
	// The cookie is spent: even the right password now waits for the
	// account's delay, like any other caller.
	if rec := d.login(d.creds.password, device); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("spent cookie still skips the account delay: %d", rec.Code)
	}
	// Another device of the owner's is unaffected.
	if rec := d.login(d.creds.password, other); rec.Code/100 != 2 {
		t.Fatalf("the owner's other device was held out: %d", rec.Code)
	}
}

// Final re-review, item 3: a device cookie is bound to the account's
// current credential, so changing the password invalidates every cookie
// issued before.
func TestDeviceCookieDiesWithAPasswordChange(t *testing.T) {
	d := newDeviceHarness(t)
	device := d.ownerCookie(nil)
	d.lockAccount()
	if rec := d.login("right", device); rec.Code/100 != 2 {
		t.Fatalf("cookie before the change: %d", rec.Code)
	}
	d.creds.changePassword("new-password")
	d.lockAccount()
	for _, pw := range []string{"guess", "new-password"} {
		if rec := d.login(pw, device); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("cookie from before the password change still trusted (%s): %d", pw, rec.Code)
		}
	}
}

// Final review, low: an ordinary user can mint any number of device cookies
// for their own account and spend one wrong password on each. That must
// only displace their own entries - the owner's cookie stays trusted - and
// the map stays bounded per account.
func TestOneAccountCannotFloodTheDeviceMap(t *testing.T) {
	devices := newLoginDeviceCookies("test-secret-test-secret-test-secret!", false, fixedStamp("cred"))
	clock := time.Now()
	devices.now = func() time.Time { clock = clock.Add(time.Millisecond); return clock }
	ctx := context.Background()

	var first, last string
	for i := 0; i < deviceMaxTracked+100; i++ {
		c := devices.issue("mallory", newDeviceID(), "cred")
		if i == 0 {
			first = c
		}
		last = c
		devices.trust(ctx, c, "mallory") // one wrong password each
	}
	devices.mu.Lock()
	n, perMallory := len(devices.fails), len(devices.byAccount[accountKey("mallory")])
	devices.mu.Unlock()
	if perMallory > deviceMaxPerAccount || n > deviceMaxPerAccount {
		t.Fatalf("one account holds %d of %d tracked devices, want at most %d", perMallory, n, deviceMaxPerAccount)
	}

	owner := devices.issue("admin", newDeviceID(), "cred")
	if _, trusted := devices.trust(ctx, owner, "admin"); !trusted {
		t.Fatal("the owner's device cookie is untrusted after another account flooded the map")
	}
	// The flooding account's newest cookie still counts; its oldest entry
	// was evicted (a fresh count), which only that account can cause.
	if _, trusted := devices.trust(ctx, last, "mallory"); !trusted {
		t.Fatal("the flooding account's newest cookie was not trusted")
	}
	devices.mu.Lock()
	_, kept := devices.fails[strings.Split(first, ".")[1]]
	devices.mu.Unlock()
	if kept {
		t.Fatal("the flooding account's oldest entry was not evicted")
	}
}
