package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
)

// Security audit 2026-12 (O-5): /healthz is reachable without credentials on
// both listeners (the ingest listener allowlists it for the tunnel in front),
// so its unauthenticated answer is a bare readiness verdict. The detailed
// body - build, disk, WAL, queue and query-budget internals - is for internal
// callers only. The public body does carry the release version: `observe
// upgrade` confirms the new binary through it (upgrade.WaitForVersionHealth)
// and probes the configured address, which is not loopback on the tailnet
// bind the README recommends; the version is public in the releases anyway.

type ingestListenerCtxKey struct{}

// markIngestListener tags requests that arrived on the public ingest
// listener, so handlers shared with the dashboard listener can tell.
func markIngestListener(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ingestListenerCtxKey{}, true))
}

func viaIngestListener(r *http.Request) bool {
	v, _ := r.Context().Value(ingestListenerCtxKey{}).(bool)
	return v
}

// localPeer reports whether the request is a direct local call: the TCP
// peer is a loopback address, it is not one of the configured trusted
// proxies, and the request carries no forwarding header. A reverse proxy
// on the same host (Caddy, a tunnel agent) also connects from loopback; it
// is relaying someone else, and it says so either by being listed in
// OBSERVE_TRUSTED_PROXIES or by adding X-Forwarded-For / X-Real-Ip /
// Forwarded. Either way that caller is not local.
//
// Known limit: a same-host relay that does neither - a plain TCP forwarder
// (socat, an SSH -L/-R tunnel, a TCP-mode load balancer or tunnel agent
// without PROXY protocol) - is indistinguishable from a local caller, so
// whoever reaches the dashboard port through it gets the detailed body.
// Do not expose the dashboard listener through such a relay, or list the
// relay's loopback address in OBSERVE_TRUSTED_PROXIES (which also stops
// truly local probes from seeing details; they can send a token instead).
func localPeer(r *http.Request, trusted []*net.IPNet) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	for _, n := range trusted {
		if n.Contains(ip) {
			return false
		}
	}
	for _, h := range []string{"X-Forwarded-For", "X-Real-Ip", "Forwarded"} {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	return true
}

// healthzRoute serves the detailed health body to a direct local caller
// (localPeer) on the dashboard listener, or to a request carrying a dashboard bearer token
// (validated by authMW, which answers 401 for a bad one). Everything else -
// including every request on the ingest listener - gets the public verdict.
func healthzRoute(detailed http.Handler, authMW func(http.Handler) http.Handler, version string, trustedProxies []*net.IPNet) http.Handler {
	public := publicHealth(detailed, version)
	var authed http.Handler
	if authMW != nil {
		authed = authMW(detailed)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case viaIngestListener(r):
			public.ServeHTTP(w, r)
		case localPeer(r, trustedProxies):
			detailed.ServeHTTP(w, r)
		case authed != nil && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "):
			authed.ServeHTTP(w, r)
		default:
			public.ServeHTTP(w, r)
		}
	})
}

// publicHealth runs the detailed check and keeps only its verdict and the
// release version.
func publicHealth(detailed http.Handler, version string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusOnlyWriter{header: http.Header{}}
		detailed.ServeHTTP(rec, r)
		code := rec.status
		if code == 0 {
			code = http.StatusOK
		}
		status := "ok"
		if code >= 200 && code < 300 {
			code = http.StatusOK
		} else {
			status = "fail"
			if code < 500 {
				code = http.StatusServiceUnavailable
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(struct {
			Status  string `json:"status"`
			Version string `json:"version"`
		}{status, version})
	})
}

// statusOnlyWriter records the status of a response and discards its body.
type statusOnlyWriter struct {
	header http.Header
	status int
}

func (s *statusOnlyWriter) Header() http.Header { return s.header }
func (s *statusOnlyWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
}
func (s *statusOnlyWriter) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return len(p), nil
}
