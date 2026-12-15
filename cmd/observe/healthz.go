package main

import (
	"context"
	"net"
	"net/http"
	"strings"
)

// Security audit 2026-12 (O-5): /healthz is reachable without credentials on
// both listeners (the ingest listener allowlists it for the tunnel in front),
// so its unauthenticated answer is a bare readiness verdict. The detailed
// body - build, disk, WAL, queue and query-budget internals - is for internal
// callers only.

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

// loopbackPeer reports whether the TCP peer itself (never a forwarded
// header) is a loopback address.
func loopbackPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// healthzRoute serves the detailed health body to a loopback peer on the
// dashboard listener, or to a request carrying a dashboard bearer token
// (validated by authMW, which answers 401 for a bad one). Everything else -
// including every request on the ingest listener - gets the public verdict.
func healthzRoute(detailed http.Handler, authMW func(http.Handler) http.Handler) http.Handler {
	public := publicHealth(detailed)
	var authed http.Handler
	if authMW != nil {
		authed = authMW(detailed)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case viaIngestListener(r):
			public.ServeHTTP(w, r)
		case loopbackPeer(r):
			detailed.ServeHTTP(w, r)
		case authed != nil && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "):
			authed.ServeHTTP(w, r)
		default:
			public.ServeHTTP(w, r)
		}
	})
}

// publicHealth runs the detailed check and keeps only its verdict.
func publicHealth(detailed http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusOnlyWriter{header: http.Header{}}
		detailed.ServeHTTP(rec, r)
		code := rec.status
		if code == 0 {
			code = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if code >= 200 && code < 300 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
			return
		}
		if code < 500 {
			code = http.StatusServiceUnavailable
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"status":"fail"}` + "\n"))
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
