package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/useteploy/teploy-observe/internal/ingest"
)

type ipRecordingValidator struct {
	gotIP string
	err   error
	v     ValidatedKey
}

func (f *ipRecordingValidator) ValidateAPIKey(ctx context.Context, key string) (ValidatedKey, error) {
	return f.Validate(ctx, key, "")
}

func (f *ipRecordingValidator) Validate(_ context.Context, _, ip string) (ValidatedKey, error) {
	f.gotIP = ip
	return f.v, f.err
}

// Security audit 2026-12 (O-2): the HTTP ingest middleware hands the resolved
// client IP to the guard (so failures are limited per address) and answers a
// guard refusal with 429, not 401.
func TestAPIKeyMiddlewareUsesGuardWithClientIP(t *testing.T) {
	v := &ipRecordingValidator{err: ErrTooManyAttempts}
	h := ingest.RequestInfoMiddleware(nil)(APIKeyAuthMiddleware(v)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler ran on a refused key")
	})))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/events", nil)
	req.RemoteAddr = "203.0.113.9:5555"
	req.Header.Set("X-API-Key", "obs_junk")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if v.gotIP != "203.0.113.9" {
		t.Fatalf("guard got client IP %q", v.gotIP)
	}

	v.err = errors.New("auth: invalid api key")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid key status = %d, want 401", rec.Code)
	}
}
