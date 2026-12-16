package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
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
const loginDeviceCookieName = "obs_login_device"

type loginDeviceCookies struct {
	key    []byte
	secure bool // set Secure (the instance is served over https)
	ttl    time.Duration
	now    func() time.Time
}

// newLoginDeviceCookies derives the signing key from secret (the JWT
// secret), or uses a random key when there is none - cookies then last
// until the next restart, like sessions do.
func newLoginDeviceCookies(secret string, secure bool) *loginDeviceCookies {
	base := []byte(secret)
	if secret == "" {
		base = make([]byte, 32)
		_, _ = rand.Read(base)
	}
	m := hmac.New(sha256.New, base)
	m.Write([]byte("observe login device cookie v1"))
	return &loginDeviceCookies{key: m.Sum(nil), secure: secure, ttl: 180 * 24 * time.Hour, now: time.Now}
}

func (d *loginDeviceCookies) mac(payload string) string {
	m := hmac.New(sha256.New, d.key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (d *loginDeviceCookies) issue(username string) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(accountKey(username))) + "." +
		strconv.FormatInt(d.now().Add(d.ttl).Unix(), 10)
	return payload + "." + d.mac(payload)
}

// valid reports whether value is an unexpired device cookie for username.
func (d *loginDeviceCookies) valid(value, username string) bool {
	if d == nil || value == "" {
		return false
	}
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return false
	}
	payload := parts[0] + "." + parts[1]
	if !hmac.Equal([]byte(parts[2]), []byte(d.mac(payload))) {
		return false
	}
	user, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || string(user) != accountKey(username) {
		return false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	return err == nil && d.now().Unix() < exp
}

// loginDevice is the per-request state the middleware shares with the
// login handler.
type loginDevice struct {
	presented string
	issueFor  string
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
		if w.ld.issueFor != "" && code >= 200 && code < 300 {
			http.SetCookie(w.ResponseWriter, &http.Cookie{
				Name:     loginDeviceCookieName,
				Value:    w.d.issue(w.ld.issueFor),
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
