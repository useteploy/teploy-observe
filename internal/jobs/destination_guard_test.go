package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/useteploy/teploy-observe/internal/netsafe"
)

func mustLoopbackAllow() netsafe.Allow {
	a, err := netsafe.ParseAllow("127.0.0.0/8")
	if err != nil {
		panic(err)
	}
	return a
}

func mustAllow(t *testing.T, cidrs string) netsafe.Allow {
	t.Helper()
	a, err := netsafe.ParseAllow(cidrs)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// A create is refused for any destination the SSRF guard would only ever
// block, with a message that names the setting (security audit 2026-12,
// O-4). Storage on a private network is supported through the operator
// allowlist, not by weakening the guard.
func TestExportDestinationRefusesPrivateAddresses(t *testing.T) {
	t.Setenv("OBSERVE_SECRET_KEY", "0123456789abcdef0123456789abcdef")
	db := runsFixture(t)
	ctx := context.Background()
	in := func(endpoint string) CreateInput {
		return CreateInput{
			Name: "guard", SQL: "SELECT 1 AS n", Cron: "@daily",
			Destination: S3Destination{
				Region: "us-east-1", Bucket: "obs", ForcePathStyle: true,
				Endpoint: endpoint, AccessKeyID: "k", SecretAccessKey: "s",
			},
		}
	}
	cleanup := func(id string) {
		_, _ = db.SQL().Exec(context.Background(), `DELETE FROM scheduled_exports WHERE export_id = $1`, id)
		_, _ = db.SQL().Exec(context.Background(), `DELETE FROM scheduled_export_runs WHERE export_id = $1`, id)
	}

	public := NewExportService(db, nil, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	for _, endpoint := range []string{
		"http://127.0.0.1:9000",
		"http://localhost:9000",
		"http://10.0.0.5:9000",
		"http://192.168.0.5:9000",
		"http://172.20.0.4:9000",    // a sibling container on a docker bridge
		"http://100.64.0.10:9000",   // tailnet / CGNAT
		"http://169.254.169.254:80", // cloud metadata
		"http://[::1]:9000",
		"http://[fd00::1]:9000",
	} {
		e, err := public.Create(ctx, in(endpoint))
		if !errors.Is(err, ErrRefusedDestination) {
			t.Errorf("%s: err = %v, want ErrRefusedDestination", endpoint, err)
			if err == nil {
				cleanup(e.ExportID)
			}
			continue
		}
		if !strings.Contains(err.Error(), DestinationAllowEnv) {
			t.Errorf("%s: refusal should name %s: %v", endpoint, DestinationAllowEnv, err)
		}
	}

	// Public destinations are untouched by the guard: AWS by default, R2 by
	// endpoint, a public MinIO over https.
	for _, endpoint := range []string{"", "https://abc.r2.cloudflarestorage.com", "https://minio.example.test:9000"} {
		e, err := public.Create(ctx, in(endpoint))
		if err != nil {
			t.Errorf("%q: public destination refused: %v", endpoint, err)
			continue
		}
		cleanup(e.ExportID)
	}

	// The operator allowlist opens exactly the declared network.
	lan := NewExportServiceWithAllow(db, nil, nil, mustAllow(t, "10.0.0.0/8"))
	e, err := lan.Create(ctx, in("http://10.0.0.5:9000"))
	if err != nil {
		t.Fatalf("allowlisted LAN destination refused: %v", err)
	}
	cleanup(e.ExportID)
	if _, err := lan.Create(ctx, in("http://192.168.0.5:9000")); !errors.Is(err, ErrRefusedDestination) {
		t.Fatalf("a network outside the allowlist was accepted: %v", err)
	}
	// Link-local metadata is never allowlistable.
	metadata := NewExportServiceWithAllow(db, nil, nil, mustAllow(t, "169.254.169.254/32"))
	if _, err := metadata.Create(ctx, in("http://169.254.169.254:80")); !errors.Is(err, ErrRefusedDestination) {
		t.Fatalf("cloud metadata address accepted through the allowlist: %v", err)
	}
}

// A destination frozen before the guard existed is refused when its run
// drains — before any query runs or credential is decrypted — and the
// reason lands on the run row the dashboard shows.
func TestExportRunRefusesPrivateFrozenDestination(t *testing.T) {
	db := runsFixture(t)
	ctx := context.Background()
	recv := &fakeS3{}
	srv := httptest.NewServer(recv.handler())
	defer srv.Close()

	// The row is written directly, the way a pre-guard install already has
	// it (Create now refuses this destination).
	id := "exp-guard-" + genID()
	now := time.Now().UnixMilli()
	dest := S3Destination{Region: "us-east-1", Bucket: "obs", ForcePathStyle: true,
		Endpoint: srv.URL, AccessKeyID: "k", SecretAccessKey: "legacy-plaintext-synthetic"}
	cfgJSON, _ := json.Marshal(dest)
	if _, err := db.SQL().Exec(ctx,
		`INSERT INTO scheduled_exports (export_id, tenant_id, name, sql, format, cron, destination_type, destination_cfg, enabled, last_run_at, last_status, last_error, last_rows, created_at, updated_at)
		 VALUES ($1, 'default', 'frozen', 'SELECT 1 AS n', 'ndjson', '@daily', 's3', $2, 'true', 0, '', '', 0, $3, $3)`,
		id, string(cfgJSON), now); err != nil {
		t.Fatalf("plant export: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.SQL().Exec(context.Background(), `DELETE FROM scheduled_exports WHERE export_id = $1`, id)
		_, _ = db.SQL().Exec(context.Background(), `DELETE FROM scheduled_export_runs WHERE export_id = $1`, id)
	})

	public := NewExportService(db, nil, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	public.maxAttempts = 1
	if err := public.RunExport(ctx, id); !errors.Is(err, ErrRefusedDestination) {
		t.Fatalf("run against a loopback destination: err = %v, want ErrRefusedDestination", err)
	}
	if recv.count() != 0 {
		t.Fatalf("the guarded client reached the receiver (%d PUTs)", recv.count())
	}
	runs, err := public.ListRuns(ctx, id, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %d err=%v", len(runs), err)
	}
	if !strings.Contains(runs[0].LastError, DestinationAllowEnv) {
		t.Fatalf("run row should carry the reason and the setting: %q", runs[0].LastError)
	}
	if strings.Contains(runs[0].LastError, "legacy-plaintext-synthetic") {
		t.Fatal("run row echoed the destination secret")
	}

	// With the operator allowlist the same frozen destination uploads.
	allowed := NewExportServiceWithAllow(db, nil, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), mustLoopbackAllow())
	if err := allowed.RunExport(ctx, id); err != nil {
		t.Fatalf("allowlisted run: %v", err)
	}
	if recv.count() != 2 { // data + manifest
		t.Fatalf("PUTs = %d, want 2", recv.count())
	}
}

// At boot an operator learns which stored destinations the guard will
// refuse, before a cron tick fails them. The warning names the export and
// the host, never the credential.
func TestWarnRefusedDestinations(t *testing.T) {
	db := runsFixture(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	ids := []string{"exp-warn-ok-" + genID(), "exp-warn-lan-" + genID()}
	for i, endpoint := range []string{"https://abc.r2.cloudflarestorage.com", "http://10.0.0.5:9000"} {
		dest := S3Destination{Region: "auto", Bucket: "obs", Endpoint: endpoint,
			AccessKeyID: "ak-synthetic", SecretAccessKey: "sk-synthetic-do-not-log"}
		cfgJSON, _ := json.Marshal(dest)
		if _, err := db.SQL().Exec(ctx,
			`INSERT INTO scheduled_exports (export_id, tenant_id, name, sql, format, cron, destination_type, destination_cfg, enabled, last_run_at, last_status, last_error, last_rows, created_at, updated_at)
			 VALUES ($1, 'default', $2, 'SELECT 1 AS n', 'ndjson', '@daily', 's3', $3, 'true', 0, '', '', 0, $4, $4)`,
			ids[i], "warn-"+strings.Split(endpoint, "/")[2], string(cfgJSON), now); err != nil {
			t.Fatalf("plant export: %v", err)
		}
	}
	t.Cleanup(func() {
		for _, id := range ids {
			_, _ = db.SQL().Exec(context.Background(), `DELETE FROM scheduled_exports WHERE export_id = $1`, id)
		}
	})

	var logged bytes.Buffer
	NewExportService(db, nil, slog.New(slog.NewTextHandler(&logged, nil))).WarnRefusedDestinations(ctx)
	out := logged.String()
	if !strings.Contains(out, ids[1]) || !strings.Contains(out, "10.0.0.5:9000") {
		t.Fatalf("the private destination was not reported: %s", out)
	}
	if strings.Contains(out, ids[0]) {
		t.Fatalf("a public destination was reported: %s", out)
	}
	for _, secret := range []string{"sk-synthetic-do-not-log", "ak-synthetic"} {
		if strings.Contains(out, secret) {
			t.Fatalf("warning leaked %q: %s", secret, out)
		}
	}

	// An allowlist that covers the network silences the warning.
	logged.Reset()
	NewExportServiceWithAllow(db, nil, nil, mustAllow(t, "10.0.0.0/8")).WarnRefusedDestinations(ctx)
	if logged.Len() != 0 {
		t.Fatalf("allowlisted destination still reported: %s", logged.String())
	}
}

// The SDK client is the guarded one: a loopback listener is unreachable
// through it even though the address resolves, and its redirect policy is
// the guard's (a 302 to another host is refused, not followed).
func TestExportHTTPClientIsGuarded(t *testing.T) {
	var hits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusFound)
	}))
	defer redirector.Close()

	client := exportHTTPClient(nil)
	_, err := client.Post(redirector.URL, "application/octet-stream", strings.NewReader("body"))
	if !errors.Is(err, netsafe.ErrBlocked) {
		t.Fatalf("guarded client reached a loopback listener: err = %v", err)
	}
	if hits != 0 {
		t.Fatalf("redirect target saw %d requests", hits)
	}

	// With the allowlist the same loopback address is reachable and the
	// redirect is still validated hop by hop.
	allowed := exportHTTPClient(mustLoopbackAllow())
	resp, err := allowed.Post(redirector.URL, "application/octet-stream", strings.NewReader("body"))
	if err != nil {
		t.Fatalf("allowlisted request: %v", err)
	}
	resp.Body.Close()
	if hits != 1 {
		t.Fatalf("redirect target saw %d requests, want 1", hits)
	}
}
