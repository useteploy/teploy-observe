package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/useteploy/teploy-observe/internal/upgrade"
)

const detailedBody = `{"status":"ok","version":"1.2.3","capacity":{"disk":"..."}}`

func fakeDetailed(code int, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	})
}

func fakeJWT(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func healthReq(remote, auth string, viaIngest bool) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	r.RemoteAddr = remote
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	// A forwarded header must never make a remote caller look local.
	r.Header.Set("X-Forwarded-For", "127.0.0.1")
	if viaIngest {
		r = markIngestListener(r)
	}
	return r
}

// Security audit 2026-12 (O-5): only internal callers see the detailed health
// body; the public answer is a bare verdict with the same status code, and a
// database error never reaches it.
func TestHealthzPublicVariantIsVerdictOnly(t *testing.T) {
	ok := healthzRoute(fakeDetailed(200, detailedBody), fakeJWT, "1.2.3")
	cases := []struct {
		name     string
		req      *http.Request
		code     int
		detailed bool
	}{
		{"loopback peer", healthReq("127.0.0.1:5000", "", false), 200, true},
		{"tailnet peer, no auth", healthReq("100.64.1.2:5000", "", false), 200, false},
		{"tailnet peer, valid session", healthReq("100.64.1.2:5000", "Bearer good", false), 200, true},
		{"tailnet peer, bad session", healthReq("100.64.1.2:5000", "Bearer nope", false), 401, false},
		{"ingest listener, even from loopback", healthReq("127.0.0.1:5000", "Bearer good", true), 200, false},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		ok.ServeHTTP(rec, c.req)
		if rec.Code != c.code {
			t.Fatalf("%s: status %d, want %d", c.name, rec.Code, c.code)
		}
		body := rec.Body.String()
		if got := strings.Contains(body, "capacity"); got != c.detailed {
			t.Fatalf("%s: detailed=%v, body %s", c.name, got, body)
		}
		if !c.detailed && c.code == 200 && strings.TrimSpace(body) != `{"status":"ok","version":"1.2.3"}` {
			t.Fatalf("%s: public body %q", c.name, body)
		}
	}

	failing := healthzRoute(fakeDetailed(503, `{"error":"dial tcp 10.0.0.5:5432: connection refused"}`), fakeJWT, "1.2.3")
	rec := httptest.NewRecorder()
	failing.ServeHTTP(rec, healthReq("203.0.113.1:1", "", true))
	if rec.Code != 503 || strings.TrimSpace(rec.Body.String()) != `{"status":"fail","version":"1.2.3"}` {
		t.Fatalf("public failure: %d %q", rec.Code, rec.Body.String())
	}
}

// Review of the 2026-12 security fixes, item 6: `observe upgrade` confirms
// the new binary by polling /healthz for the expected version. With Observe
// bound to a tailnet address the probe is not a loopback peer and gets the
// public body, which used to have no version, so every such upgrade timed
// out and rolled back. The public body now carries it.
func TestUpgradeProbeSeesVersionFromNonLoopbackPeer(t *testing.T) {
	route := healthzRoute(fakeDetailed(200, detailedBody), fakeJWT, "v0.2.6")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "100.64.0.20:40000" // the tailnet bind: not loopback
		route.ServeHTTP(w, r)
	}))
	defer srv.Close()
	want, err := upgrade.ParseVersion("v0.2.6")
	if err != nil {
		t.Fatal(err)
	}
	if err := upgrade.WaitForVersionHealth(context.Background(), srv.URL+"/healthz", want, 5*time.Second); err != nil {
		t.Fatalf("upgrade health probe from a non-loopback peer: %v", err)
	}
	rec := httptest.NewRecorder()
	route.ServeHTTP(rec, healthReq("100.64.0.20:40000", "", false))
	if strings.Contains(rec.Body.String(), "capacity") {
		t.Fatalf("public body leaked detail: %s", rec.Body.String())
	}
}
