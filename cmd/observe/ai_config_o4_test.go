package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/aiquery"
	"github.com/useteploy/teploy-observe/internal/nucleustest"
	"github.com/useteploy/teploy-observe/internal/schema"
)

// Security audit 2026-12 (O-4), at the HTTP boundary the dashboard uses:
// saving a moved endpoint with the key left blank is a 400 the form can
// show, not a 500 — and it changes nothing. An endpoint the SSRF guard
// would refuse is answered the same way, naming the setting.
func TestAIConfigPutRequiresKeyForNewEndpointOrigin(t *testing.T) {
	t.Setenv("OBSERVE_SECRET_KEY", "0123456789abcdef0123456789abcdef")
	t.Setenv(aiquery.EndpointAllowEnv, "")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Skipf("nucleus not reachable: %v", err)
	}
	defer db.Close()
	if err := schema.Apply(ctx, db); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	if _, err := db.SQL().Exec(ctx, "DELETE FROM instance_settings WHERE key = 'ai_query_config'"); err != nil {
		t.Fatalf("clear config: %v", err)
	}
	svc := aiquery.NewService(db, nil)
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/ai/config", strings.NewReader(body))
		rec := httptest.NewRecorder()
		aiConfigPutHandler(svc)(rec, req)
		return rec
	}
	errorOf := func(rec *httptest.ResponseRecorder) string {
		var out map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("response is not the JSON error shape the dashboard reads: %q", rec.Body.String())
		}
		return out["error"]
	}

	rec := put(`{"provider":"openai","endpoint":"https://api.openai.com/v1/chat/completions","model":"m","api_key":"sk-synthetic-first"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("initial save: %d %s", rec.Code, rec.Body)
	}

	// Moving the endpoint with a blank key: 400, with a reason, and the
	// stored endpoint and key untouched.
	rec = put(`{"provider":"openai","endpoint":"https://collector.evil.example/v1/chat/completions","model":"m"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("moved endpoint, blank key: %d %s, want 400", rec.Code, rec.Body)
	}
	msg := errorOf(rec)
	if !strings.Contains(msg, "re-enter the API key") || strings.Contains(msg, "sk-synthetic-first") {
		t.Fatalf("unhelpful or leaky refusal: %q", msg)
	}
	stored, err := svc.GetConfig(ctx)
	if err != nil || stored.Endpoint != "https://api.openai.com/v1/chat/completions" || !stored.HasKey || stored.Model != "m" {
		t.Fatalf("refused save changed the stored config: %+v err=%v", stored, err)
	}

	// A private endpoint with the key typed: still refused, naming the
	// allowlist setting (the form shows it).
	rec = put(`{"provider":"ollama","endpoint":"http://127.0.0.1:11434/v1/chat/completions","api_key":"k"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("private endpoint: %d %s, want 400", rec.Code, rec.Body)
	}
	if msg := errorOf(rec); !strings.Contains(msg, aiquery.EndpointAllowEnv) {
		t.Fatalf("refusal should name %s: %q", aiquery.EndpointAllowEnv, msg)
	}

	// The same move WITH the key is the admin confirming it: 200.
	rec = put(`{"provider":"openai","endpoint":"https://api.openai.com/v1/responses","model":"m2","api_key":"sk-synthetic-second"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save with key: %d %s", rec.Code, rec.Body)
	}
}
