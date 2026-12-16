package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Device cookies for sign-in (OWASP "device cookies"; review of the 2026-12
// fixes, round 2, item 3). The per-account delay slows guessing, but it also
// lets anyone who knows the admin username keep the admin waiting: one wrong
// password each time the delay expires holds the account at up to the
// window. A browser that has signed in to an account successfully gets a
// signed cookie naming that account; a sign-in to the same account that
// presents it is not subject to the per-account delay (it is still limited
// per IP). The cookie carries no session and authorizes nothing by itself:
// it only proves this browser signed in as that user before.
//
// Each cookie carries a random device id, and its MAC covers a stamp of the
// account's current credential (auth.LoginDeviceStamp: id, token_version and
// password hash), so changing or resetting the password, or revoking the
// account's sessions, invalidates every device cookie for it. Wrong
// passwords sent with a trusted cookie are counted per device id, charged
// before bcrypt like the per-account limit; after deviceMaxFails of them
// within deviceFailWindow the cookie stops being trusted and its requests
// take the normal per-account path. A successful sign-in clears the count.
// At most deviceMaxPerAccount devices are tracked per account (its oldest
// entry is evicted), so one account cannot fill the instance-wide map and
// leave every other account's cookies untrusted.
const loginDeviceCookieName = "obs_login_device"

const (
	deviceMaxFails   = 5
	deviceFailWindow = 24 * time.Hour
	// deviceMaxPerAccount bounds the devices tracked for one account; past
	// it the account's oldest entry is evicted, so an account flooding the
	// map with its own cookies only displaces its own entries.
	deviceMaxPerAccount = 20
	// deviceMaxTracked is the instance-wide backstop.
	deviceMaxTracked = 10000
)

type loginDeviceCookies struct {
	key    []byte
	secure bool // set Secure (the instance is served over https)
	ttl    time.Duration
	now    func() time.Time
	// stamp returns the account's credential stamp ("" for no account).
	// nil disables device cookies: none is trusted or issued.
	stamp func(ctx context.Context, username string) (string, error)

	mu        sync.Mutex
	fails     map[string]deviceFails
	byAccount map[string]map[string]struct{} // account key -> device ids in fails
}

type deviceFails struct {
	n       int
	last    time.Time
	account string // accountKey of the cookie's user
}

// newLoginDeviceCookies derives the signing key from secret (the JWT
// secret), or uses a random key when there is none - cookies then last
// until the next restart, like sessions do.
func newLoginDeviceCookies(secret string, secure bool, stamp func(context.Context, string) (string, error)) *loginDeviceCookies {
	base := []byte(secret)
	if secret == "" {
		base = make([]byte, 32)
		_, _ = rand.Read(base)
	}
	m := hmac.New(sha256.New, base)
	m.Write([]byte("observe login device cookie v2"))
	return &loginDeviceCookies{
		key: m.Sum(nil), secure: secure, ttl: 180 * 24 * time.Hour, now: time.Now,
		stamp: stamp, fails: map[string]deviceFails{}, byAccount: map[string]map[string]struct{}{},
	}
}

func (d *loginDeviceCookies) mac(payload, stamp string) string {
	m := hmac.New(sha256.New, d.key)
	m.Write([]byte(payload))
	m.Write([]byte{0})
	m.Write([]byte(stamp))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func newDeviceID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// issue mints a cookie value for username on device id, bound to stamp.
func (d *loginDeviceCookies) issue(username, id, stamp string) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(accountKey(username))) + "." + id + "." +
		strconv.FormatInt(d.now().Add(d.ttl).Unix(), 10)
	return payload + "." + d.mac(payload, stamp)
}

// parse returns the device id of value when it is an unexpired cookie for
// username under the credential stamp.
func (d *loginDeviceCookies) parse(value, username, stamp string) (string, bool) {
	if stamp == "" || value == "" {
		return "", false
	}
	parts := strings.Split(value, ".")
	if len(parts) != 4 || len(parts[1]) != 32 {
		return "", false
	}
	payload := parts[0] + "." + parts[1] + "." + parts[2]
	if !hmac.Equal([]byte(parts[3]), []byte(d.mac(payload, stamp))) {
		return "", false
	}
	user, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || string(user) != accountKey(username) {
		return "", false
	}
	exp, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || d.now().Unix() >= exp {
		return "", false
	}
	return parts[1], true
}

// trust checks the presented cookie and, when it is valid and its device
// has failures to spare, charges one attempt to the device before the
// password is checked (so concurrent guesses cannot overrun the count).
// id is the cookie's device id whenever the cookie itself is valid, even
// when it is no longer trusted.
func (d *loginDeviceCookies) trust(ctx context.Context, value, username string) (id string, trusted bool) {
	if d == nil || d.stamp == nil || value == "" {
		return "", false
	}
	stamp, err := d.stamp(ctx, username)
	if err != nil {
		return "", false
	}
	id, ok := d.parse(value, username, stamp)
	if !ok {
		return "", false
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	account := accountKey(username)
	e, seen := d.fails[id]
	if seen && now.Sub(e.last) >= deviceFailWindow {
		d.forgetLocked(id)
		e, seen = deviceFails{}, false
	}
	if e.n >= deviceMaxFails {
		return id, false
	}
	if !seen {
		// Make room within the account first: its oldest entry goes.
		if ids := d.byAccount[account]; len(ids) >= deviceMaxPerAccount {
			oldest := ""
			for k := range ids {
				if oldest == "" || d.fails[k].last.Before(d.fails[oldest].last) {
					oldest = k
				}
			}
			d.forgetLocked(oldest)
		}
		if len(d.fails) >= deviceMaxTracked {
			for k, v := range d.fails {
				if now.Sub(v.last) >= deviceFailWindow {
					d.forgetLocked(k)
				}
			}
			if len(d.fails) >= deviceMaxTracked {
				// Full of live entries: not trusted, so the request takes
				// the per-account path rather than going uncounted.
				return id, false
			}
		}
	}
	d.fails[id] = deviceFails{n: e.n + 1, last: now, account: account}
	if d.byAccount[account] == nil {
		d.byAccount[account] = map[string]struct{}{}
	}
	d.byAccount[account][id] = struct{}{}
	return id, true
}

// forgetLocked drops id's entry from both maps. d.mu must be held.
func (d *loginDeviceCookies) forgetLocked(id string) {
	e, ok := d.fails[id]
	if !ok {
		return
	}
	delete(d.fails, id)
	if ids := d.byAccount[e.account]; ids != nil {
		delete(ids, id)
		if len(ids) == 0 {
			delete(d.byAccount, e.account)
		}
	}
}

// refund hands back the attempt trust charged (the store was unavailable).
func (d *loginDeviceCookies) refund(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e, ok := d.fails[id]; ok {
		if e.n <= 1 {
			d.forgetLocked(id)
		} else {
			e.n--
			d.fails[id] = e
		}
	}
}

// succeeded clears the device's failures and returns the cookie value to
// set: the same device id when the request presented a valid cookie,
// otherwise a new one, bound to the credential stamp as it is now. "" when
// no cookie should be set.
func (d *loginDeviceCookies) succeeded(ctx context.Context, id, username string) string {
	if d == nil || d.stamp == nil {
		return ""
	}
	if id != "" {
		d.mu.Lock()
		d.forgetLocked(id)
		d.mu.Unlock()
	} else {
		id = newDeviceID()
	}
	stamp, err := d.stamp(ctx, username)
	if err != nil || stamp == "" {
		return ""
	}
	return d.issue(username, id, stamp)
}

// loginDevice is the per-request state the middleware shares with the
// login handler.
type loginDevice struct {
	presented string
	issue     string // cookie value to set on a 2xx response
}

type loginDeviceKey struct{}

func loginDeviceFrom(ctx context.Context) *loginDevice {
	ld, _ := ctx.Value(loginDeviceKey{}).(*loginDevice)
	return ld
}

// Middleware hands the presented cookie to the handler and, when the
// handler records a successful sign-in, sets a fresh cookie on the response.
func (d *loginDeviceCookies) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ld := &loginDevice{}
		if c, err := r.Cookie(loginDeviceCookieName); err == nil {
			ld.presented = c.Value
		}
		dw := &loginDeviceWriter{ResponseWriter: w, d: d, ld: ld, secure: d.secure || r.TLS != nil}
		next.ServeHTTP(dw, r.WithContext(context.WithValue(r.Context(), loginDeviceKey{}, ld)))
	})
}

type loginDeviceWriter struct {
	http.ResponseWriter
	d      *loginDeviceCookies
	ld     *loginDevice
	secure bool
	wrote  bool
}

func (w *loginDeviceWriter) WriteHeader(code int) {
	if !w.wrote {
		w.wrote = true
		if w.ld.issue != "" && code >= 200 && code < 300 {
			http.SetCookie(w.ResponseWriter, &http.Cookie{
				Name:     loginDeviceCookieName,
				Value:    w.ld.issue,
				Path:     "/api/v1/auth/login",
				MaxAge:   int(w.d.ttl.Seconds()),
				HttpOnly: true,
				Secure:   w.secure,
				SameSite: http.SameSiteStrictMode,
			})
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *loginDeviceWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}
