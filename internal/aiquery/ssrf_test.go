package aiquery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/netsafe"
	"github.com/useteploy/teploy-observe/internal/nucleustest"
	"github.com/useteploy/teploy-observe/internal/schema"
)

// loopbackAllow lets a test reach httptest's 127.0.0.1 listener through the
// guard — exactly what an operator declares for a local Ollama.
func loopbackAllow(t *testing.T) netsafe.Allow {
	t.Helper()
	a, err := netsafe.ParseAllow("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func ollamaConfig(endpoint string) func(context.Context) (Config, error) {
	return func(context.Context) (Config, error) {
		return Config{APIKey: "synthetic-secret-key", Endpoint: endpoint, Model: "fixture"}, nil
	}
}

// Security audit 2026-12 (O-4): the provider call goes through the SSRF
// guard. With no operator allowlist, a private or loopback endpoint is
// refused before any connection is made, and the error names the setting
// rather than reflecting dial detail (which made the instance a port-scan
// oracle).
func TestGenerateRefusesPrivateEndpointWithoutAllow(t *testing.T) {
	var hits atomic.Int32
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"choices":[{"message":{"content":"SELECT 1"}}]}`)
	}))
	defer private.Close()

	svc := NewService(nil, quietLogger()) // what production builds: no allow
	svc.generateConfig = ollamaConfig(private.URL)
	_, err := svc.Generate(WithPrincipal(context.Background(), freshPrincipal("user", t)), "question", "schema")
	if err == nil {
		t.Fatal("request reached a loopback endpoint through the guard")
	}
	if !strings.Contains(err.Error(), EndpointAllowEnv) {
		t.Fatalf("error should name the allowlist setting: %v", err)
	}
	// The dial error carries the address; it must not reach the caller.
	if strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "dial") {
		t.Fatalf("dial detail reflected to the caller: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("server saw %d requests", hits.Load())
	}
}

// With the operator allowlist, the same private endpoint works: a local
// Ollama is a supported deployment, not a loophole.
func TestGenerateReachesPrivateEndpointWithAllow(t *testing.T) {
	var gotAuth string
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"SELECT 1"}}]}`)
	}))
	defer private.Close()

	svc := NewServiceWithAllow(nil, quietLogger(), loopbackAllow(t))
	svc.generateConfig = ollamaConfig(private.URL)
	res, err := svc.Generate(WithPrincipal(context.Background(), freshPrincipal("user", t)), "question", "schema")
	if err != nil {
		t.Fatalf("allowlisted private endpoint: %v", err)
	}
	if res.SQL != "SELECT 1" || gotAuth != "Bearer synthetic-secret-key" {
		t.Fatalf("res=%+v auth=%q", res, gotAuth)
	}
}

// A stored endpoint that was never validated is checked before use: no
// userinfo (a key can hide in a URL) and no non-http(s) scheme.
func TestGenerateRefusesMalformedStoredEndpoint(t *testing.T) {
	for _, endpoint := range []string{
		"https://user:pass@example.test/v1/chat/completions",
		"ftp://example.test/v1/chat/completions",
		"file:///etc/passwd",
		"https:///v1/chat/completions",
	} {
		svc := NewServiceWithAllow(nil, quietLogger(), loopbackAllow(t))
		svc.generateConfig = ollamaConfig(endpoint)
		_, err := svc.Generate(WithPrincipal(context.Background(), freshPrincipal("user", t)), "question", "schema")
		if !errors.Is(err, ErrInvalidEndpoint) {
			t.Errorf("%s: err = %v, want ErrInvalidEndpoint", endpoint, err)
		}
	}
}

// The key is bound to the origin it was entered for. Moving the endpoint to
// another host, port, or scheme (a downgrade to http included) is a change;
// editing the path or the model is not.
func TestEndpointOriginChanged(t *testing.T) {
	cases := []struct {
		stored, submitted string
		changed           bool
	}{
		{"https://api.openai.com/v1/chat/completions", "https://api.openai.com/v1/chat/completions", false},
		{"", "https://api.openai.com/v1/chat/completions", false}, // blank means the default
		{"https://api.openai.com/v1/chat/completions", "https://API.openai.com.:443/v1/responses", false},
		{"https://api.openai.com/v1/chat/completions", "https://evil.example/v1/chat/completions", true},
		{"https://api.openai.com/v1/chat/completions", "https://api.openai.com.evil.example/v1/chat/completions", true},
		{"https://gateway.example/v1/chat/completions", "https://gateway.example:8443/v1/chat/completions", true},
		{"https://gateway.example/v1/chat/completions", "http://gateway.example/v1/chat/completions", true},
		{"http://ollama.local:11434/v1/chat/completions", "http://127.0.0.1:11434/v1/chat/completions", true},
	}
	for _, c := range cases {
		if got := endpointOriginChanged(c.stored, c.submitted); got != c.changed {
			t.Errorf("originChanged(%q, %q) = %v, want %v", c.stored, c.submitted, got, c.changed)
		}
	}
}

// aiqueryFixture is a migrated scratch store for the SetConfig round trip.
func aiqueryFixture(t *testing.T) (context.Context, *nucleus.Client) {
	t.Helper()
	dsn := nucleustest.DSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	db, err := nucleus.Connect(ctx, dsn)
	if err != nil {
		cancel()
		t.Skipf("nucleus not reachable at %s — skipping integration test", dsn)
	}
	if err := schema.Apply(ctx, db); err != nil {
		db.Close()
		cancel()
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { db.Close(); cancel() })
	return ctx, db
}

// TestSetConfigBindsKeyToEndpointOrigin_O4 is the store-backed half of the
// fix: a blank key is kept for the same origin, and refused for a new one —
// and a refused save leaves the stored config exactly as it was.
func TestSetConfigBindsKeyToEndpointOrigin_O4(t *testing.T) {
	t.Setenv("OBSERVE_SECRET_KEY", "0123456789abcdef0123456789abcdef")
	ctx, db := aiqueryFixture(t)
	svc := NewServiceWithAllow(db, quietLogger(), loopbackAllow(t))

	if err := svc.SetConfig(ctx, Config{Provider: "openai", Endpoint: "https://api.openai.com/v1/chat/completions", Model: "m", APIKey: "sk-first"}); err != nil {
		t.Fatalf("initial save: %v", err)
	}

	// Same origin, blank key, other fields edited: allowed, key preserved.
	if err := svc.SetConfig(ctx, Config{Provider: "compatible", Endpoint: "https://api.openai.com/v1/responses", Model: "m2"}); err != nil {
		t.Fatalf("same-origin save should keep the stored key: %v", err)
	}
	full, err := svc.loadFullConfig(ctx)
	if err != nil || full.APIKey != "sk-first" || full.Model != "m2" {
		t.Fatalf("stored config after same-origin save: %+v err=%v", full, err)
	}

	// New origin, blank key: refused, stored config untouched.
	err = svc.SetConfig(ctx, Config{Provider: "openai", Endpoint: "https://collector.evil.example/v1/chat/completions", Model: "m3"})
	if !errors.Is(err, ErrKeyRequired) {
		t.Fatalf("moving the endpoint with a blank key: err = %v, want ErrKeyRequired", err)
	}
	if strings.Contains(err.Error(), "sk-first") {
		t.Fatal("refusal echoed the stored key")
	}
	full, err = svc.loadFullConfig(ctx)
	if err != nil || full.APIKey != "sk-first" || full.Endpoint != "https://api.openai.com/v1/responses" || full.Model != "m2" {
		t.Fatalf("refused save changed the stored config: %+v err=%v", full, err)
	}

	// A scheme downgrade on the same host is a new origin too.
	if err := svc.SetConfig(ctx, Config{Endpoint: "http://api.openai.com/v1/responses"}); !errors.Is(err, ErrKeyRequired) {
		t.Fatalf("https -> http with a blank key: err = %v, want ErrKeyRequired", err)
	}

	// New origin WITH the key typed again: allowed — the admin confirmed it.
	if err := svc.SetConfig(ctx, Config{Provider: "openai", Endpoint: "https://api.openai.com/v1/responses", Model: "m3", APIKey: "sk-second"}); err != nil {
		t.Fatalf("save with key: %v", err)
	}
	full, err = svc.loadFullConfig(ctx)
	if err != nil || full.APIKey != "sk-second" || full.Model != "m3" {
		t.Fatalf("stored config after keyed save: %+v err=%v", full, err)
	}

	// A literal private address is refused unless the operator allowlisted
	// its network; with the allowlist the same save is accepted.
	lanOllama := Config{Provider: "ollama", Endpoint: "http://10.1.2.3:11434/v1/chat/completions", APIKey: "sk-lan"}
	if err := svc.SetConfig(ctx, lanOllama); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("private endpoint accepted without the allowlist: %v", err)
	}
	private := NewServiceWithAllow(db, quietLogger(), mustCIDR(t, "127.0.0.0/8, 10.0.0.0/8"))
	if err := private.SetConfig(ctx, lanOllama); err != nil {
		t.Fatalf("allowlisted private endpoint: %v", err)
	}

	// No stored key at all (an unauthenticated local model): moving the
	// endpoint with a blank key sends nothing anywhere, so it is allowed.
	if _, err := db.SQL().Exec(ctx, "DELETE FROM instance_settings WHERE key = $1", settingsKey); err != nil {
		t.Fatalf("clear config: %v", err)
	}
	if err := private.SetConfig(ctx, Config{Provider: "ollama", Endpoint: "http://10.1.2.3:11434/v1/chat/completions"}); err != nil {
		t.Fatalf("keyless save: %v", err)
	}
	if err := private.SetConfig(ctx, Config{Provider: "ollama", Endpoint: "http://10.9.9.9:11434/v1/chat/completions"}); err != nil {
		t.Fatalf("moving a keyless endpoint should be allowed: %v", err)
	}
	full, err = private.loadFullConfig(ctx)
	if err != nil || full.APIKey != "" || full.Endpoint != "http://10.9.9.9:11434/v1/chat/completions" {
		t.Fatalf("keyless move stored: %+v err=%v", full, err)
	}
}

func mustCIDR(t *testing.T, cidr string) netsafe.Allow {
	t.Helper()
	a, err := netsafe.ParseAllow(cidr)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// SetConfig refuses at save time the endpoints Generate would only ever
// block, so a misconfiguration surfaces in the form instead of at the first
// question.
func TestSetConfigRefusesUnreachableEndpoints(t *testing.T) {
	t.Setenv("OBSERVE_SECRET_KEY", "0123456789abcdef0123456789abcdef")
	ctx, db := aiqueryFixture(t)
	svc := NewServiceWithAllow(db, quietLogger(), nil)
	// The settings row is shared across runs; start from an empty config.
	if _, err := db.SQL().Exec(ctx, "DELETE FROM instance_settings WHERE key = $1", settingsKey); err != nil {
		t.Fatalf("clear config: %v", err)
	}
	for _, endpoint := range []string{
		"http://localhost:11434/v1/chat/completions",
		"http://127.0.0.1:11434/v1/chat/completions",
		"http://10.0.0.5:8080/v1/chat/completions",
		"http://100.64.0.9:8080/v1/chat/completions", // tailnet / CGNAT
		"http://169.254.169.254/latest/meta-data",    // cloud metadata
		"ftp://example.test/v1/chat/completions",
		"https://user:pass@example.test/v1/chat/completions",
	} {
		err := svc.SetConfig(ctx, Config{Provider: "ollama", Endpoint: endpoint, APIKey: "k"})
		if !errors.Is(err, ErrInvalidEndpoint) {
			t.Errorf("%s: err = %v, want ErrInvalidEndpoint", endpoint, err)
		}
	}
	// Nothing was stored.
	if cfg, err := svc.GetConfig(ctx); err != nil || cfg.HasKey || cfg.Endpoint != "" {
		t.Fatalf("a refused save stored config: %+v err=%v", cfg, err)
	}

	// Link-local metadata is never allowlistable.
	svc = NewServiceWithAllow(db, quietLogger(), mustCIDR(t, "169.254.169.254/32"))
	if err := svc.SetConfig(ctx, Config{Endpoint: "http://169.254.169.254/latest/meta-data", APIKey: "k"}); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("metadata address accepted through the allowlist: %v", err)
	}
}

// The operator allowlist is all-or-nothing: a typo cannot half-apply.
func TestEndpointAllowMalformedIsIgnored(t *testing.T) {
	t.Setenv(EndpointAllowEnv, "10.0.0.0/8, not-a-cidr")
	if got := endpointAllow(); got != nil {
		t.Fatalf("malformed allowlist was applied: %v", got)
	}
	t.Setenv(EndpointAllowEnv, "10.0.0.0/8, 192.168.1.5")
	got := endpointAllow()
	if got == nil || len(got) != 2 {
		t.Fatalf("allowlist = %v, want two networks", got)
	}
}
