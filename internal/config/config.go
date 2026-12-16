package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr string
	// IngestAddr, when set, starts a second listener that serves ONLY the
	// telemetry-write endpoints (see cmd/observe/ingest_listener.go). It is
	// the port you publish to the internet — dashboard, read API and admin
	// stay on Addr, which can then stay on localhost or a tailnet. Empty
	// (default) keeps the single-listener behaviour: everything on Addr.
	IngestAddr string
	// PublicURL is the externally reachable base URL of this instance
	// ("https://observe.example.com"), used for SSO metadata and generated
	// links. Empty falls back to the request's Host header, which a client
	// can spoof — set this whenever the instance is reachable by a name.
	PublicURL string
	// DashboardURL is the base URL of the dashboard listener, published by
	// /.well-known/teploy.json and read by nothing else. It exists because
	// PublicURL names the ingest host on an instance with a separate ingest
	// listener: PublicURL also generates links and SSO metadata, so it cannot be
	// repointed to serve discovery.
	DashboardURL string
	// IngestURL is the externally reachable base URL of the ingest listener
	// ("https://ingest.example.com"), published by /.well-known/teploy.json.
	// Only an operator knows it: a separate listener's public name cannot be
	// derived from its bind address, and discovery must not guess it.
	IngestURL   string
	NucleusURL  string
	SiteID      string
	SessionSalt string

	// Ingestion buffer
	BufferSize    int
	FlushInterval time.Duration
	FlushSize     int
	// IngestDeadline bounds each public ingest request (see
	// ingest.Deadline). It must stay well below the ingest listener's 30 s
	// WriteTimeout so a stalled store answers a retryable 503 instead of
	// the server killing the connection.
	IngestDeadline time.Duration

	// Retention
	RawRetentionDays    int
	HourlyRetentionDays int
	LLMRetentionDays    int
	// Telemetry retention: metric_points, host_metrics and uptime_results
	// were previously unbounded.
	MetricsRetentionDays int
	InfraRetentionDays   int
	UptimeRetentionDays  int
	// Ledger retention (O01 ADR 5.8, decided 2026-09-23). Expiry means a
	// retried record is processed as new — no silent infinite exactly-once
	// promise beyond the window.
	ErrorInboxRetentionDays    int
	ReplayBatchesRetentionDays int
	DerivedOutboxRetentionDays int

	// Rate limiting
	RateLimit int
	// IngestGlobalRateLimit is the instance-wide ceiling, in requests per
	// second (burst 2x), on keyed ingest requests admitted to API-key
	// validation (OBSERVE_INGEST_GLOBAL_RATE_LIMIT, default 5000; 0 or
	// less disables it). It runs before any database work, alongside a
	// per-IP bucket of OBSERVE_RATE_LIMIT (security audit 2026-12, O-2).
	IngestGlobalRateLimit int
	// TrustedProxies is a comma-separated list of CIDRs/IPs whose
	// X-Forwarded-For / X-Real-Ip headers are trusted for client-IP
	// extraction. Empty (default) means trust none — use the peer address —
	// so a client can't spoof its IP to evade per-IP rate limiting.
	TrustedProxies string
	// IngestTrustedProxies is the same list for requests on the public
	// ingest listener (OBSERVE_INGEST_TRUSTED_PROXIES). Unset, it falls
	// back to TrustedProxies. Set it to the tunnel/edge proxy addresses
	// only, and leave TrustedProxies empty when nothing proxies the
	// dashboard listener (security audit 2026-12, O-7).
	IngestTrustedProxies string

	// Auth
	JWTSecret     string
	AuditKey      string
	AdminUser     string
	AdminPassword string

	// DemoMode locks the deployment to a read-only public demo state.
	// Writes on /api/v1/* (except auth/login and ingest) return 403.
	DemoMode bool

	// parseErr records malformed numeric env values so Validate can fail
	// loudly at startup instead of Load silently swapping in a default
	// that masks the operator's typo (audit F24).
	parseErr error
}

func Load() Config {
	c := Config{
		Addr:           envOr("OBSERVE_ADDR", ":3000"),
		IngestAddr:     envOr("OBSERVE_INGEST_ADDR", ""),
		PublicURL:      strings.TrimRight(envOr("OBSERVE_PUBLIC_URL", ""), "/"),
		DashboardURL:   strings.TrimRight(envOr("OBSERVE_DASHBOARD_URL", ""), "/"),
		IngestURL:      strings.TrimRight(envOr("OBSERVE_INGEST_URL", ""), "/"),
		NucleusURL:     envOr("OBSERVE_NUCLEUS_URL", "postgres://localhost:5432/observe"),
		SiteID:         envOr("OBSERVE_SITE_ID", "default"),
		SessionSalt:    envOr("OBSERVE_SESSION_SALT", ""),
		RateLimit:      1000,
		TrustedProxies: envOr("OBSERVE_TRUSTED_PROXIES", ""),
		IngestTrustedProxies: envOr("OBSERVE_INGEST_TRUSTED_PROXIES",
			envOr("OBSERVE_TRUSTED_PROXIES", "")),
		JWTSecret:     envOr("OBSERVE_JWT_SECRET", ""),
		AuditKey:      envOr("OBSERVE_AUDIT_KEY", ""),
		AdminUser:     envOr("OBSERVE_ADMIN_USER", "admin"),
		AdminPassword: envOr("OBSERVE_ADMIN_PASSWORD", ""),
		DemoMode:      envOr("OBSERVE_DEMO_MODE", "") == "true",
	}
	var err error
	set := func(key string, def int, dst *int) {
		if err != nil {
			return
		}
		var n int
		n, err = envIntStrict(key, def)
		if err == nil {
			*dst = n
		}
	}
	set("OBSERVE_BUFFER_SIZE", 100_000, &c.BufferSize)
	set("OBSERVE_FLUSH_SIZE", 500, &c.FlushSize)
	set("OBSERVE_RAW_RETENTION_DAYS", 30, &c.RawRetentionDays)
	set("OBSERVE_HOURLY_RETENTION_DAYS", 365, &c.HourlyRetentionDays)
	set("OBSERVE_LLM_RETENTION_DAYS", 30, &c.LLMRetentionDays)
	set("OBSERVE_METRICS_RETENTION_DAYS", 30, &c.MetricsRetentionDays)
	set("OBSERVE_INFRA_RETENTION_DAYS", 30, &c.InfraRetentionDays)
	set("OBSERVE_UPTIME_RETENTION_DAYS", 90, &c.UptimeRetentionDays)
	// O01 slice 5 ledger retention (decided defaults 2026-09-23): the
	// error_inbox and replay_batches ledgers must not outlive the data they
	// dedupe (error_events 180d, replay_sessions 14d); derived_outbox
	// prunes processed intents only — dead letters are never auto-deleted.
	set("OBSERVE_ERROR_INBOX_RETENTION_DAYS", 14, &c.ErrorInboxRetentionDays)
	set("OBSERVE_REPLAY_BATCHES_RETENTION_DAYS", 14, &c.ReplayBatchesRetentionDays)
	set("OBSERVE_DERIVED_OUTBOX_RETENTION_DAYS", 7, &c.DerivedOutboxRetentionDays)
	set("OBSERVE_RATE_LIMIT", 1000, &c.RateLimit)
	set("OBSERVE_INGEST_GLOBAL_RATE_LIMIT", 5000, &c.IngestGlobalRateLimit)
	flushMs := 2000
	set("OBSERVE_FLUSH_INTERVAL_MS", 2000, &flushMs)
	if err == nil && (flushMs < 1 || flushMs > 60000) {
		// AUD-009: bound the raw milliseconds BEFORE multiplying into a
		// duration — a huge value can overflow int64 during multiplication
		// and wrap into something the post-hoc range check misreads.
		err = fmt.Errorf("OBSERVE_FLUSH_INTERVAL_MS must be in [1, 60000] milliseconds, got %d", flushMs)
	}
	if err == nil {
		c.FlushInterval = time.Duration(flushMs) * time.Millisecond
	} else {
		c.FlushInterval = 2000 * time.Millisecond
	}
	deadlineMs := 10000
	set("OBSERVE_INGEST_DEADLINE_MS", 10000, &deadlineMs)
	if err == nil && (deadlineMs < 1000 || deadlineMs > 25000) {
		err = fmt.Errorf("OBSERVE_INGEST_DEADLINE_MS must be in [1000, 25000] milliseconds, got %d", deadlineMs)
	}
	if err == nil {
		c.IngestDeadline = time.Duration(deadlineMs) * time.Millisecond
	} else {
		c.IngestDeadline = 10 * time.Second
	}
	c.parseErr = err
	return c
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// envIntStrict parses an integer env var, failing on malformed values
// instead of silently substituting the default (audit F24: a typo'd value
// used to become a different, working-looking configuration).
func envIntStrict(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer, got %q", key, raw)
	}
	return n, nil
}

// Validate rejects configurations that would panic at construction or
// silently disable ingestion (audit F24). Run before any service starts.
func (c Config) Validate() error {
	if c.parseErr != nil {
		return c.parseErr
	}
	if c.BufferSize < 1 {
		return fmt.Errorf("OBSERVE_BUFFER_SIZE must be >= 1, got %d", c.BufferSize)
	}
	if c.FlushSize < 1 || c.FlushSize > c.BufferSize {
		return fmt.Errorf("OBSERVE_FLUSH_SIZE must be in [1, OBSERVE_BUFFER_SIZE=%d], got %d", c.BufferSize, c.FlushSize)
	}
	// Non-positive intervals panic time.NewTicker; unboundedly large ones
	// are certainly a unit mistake (ms vs s).
	if c.FlushInterval <= 0 || c.FlushInterval > time.Minute {
		return fmt.Errorf("OBSERVE_FLUSH_INTERVAL_MS must be in (0, 60000] milliseconds, got %d", c.FlushInterval.Milliseconds())
	}
	if c.RateLimit < 1 {
		return fmt.Errorf("OBSERVE_RATE_LIMIT must be >= 1, got %d", c.RateLimit)
	}
	// Bound every day count before any conversion to time.Duration.
	// 100,000 days is below duration's maximum (~106,751 days).
	for name, days := range map[string]int{
		"OBSERVE_RAW_RETENTION_DAYS":            c.RawRetentionDays,
		"OBSERVE_HOURLY_RETENTION_DAYS":         c.HourlyRetentionDays,
		"OBSERVE_LLM_RETENTION_DAYS":            c.LLMRetentionDays,
		"OBSERVE_METRICS_RETENTION_DAYS":        c.MetricsRetentionDays,
		"OBSERVE_INFRA_RETENTION_DAYS":          c.InfraRetentionDays,
		"OBSERVE_UPTIME_RETENTION_DAYS":         c.UptimeRetentionDays,
		"OBSERVE_ERROR_INBOX_RETENTION_DAYS":    c.ErrorInboxRetentionDays,
		"OBSERVE_REPLAY_BATCHES_RETENTION_DAYS": c.ReplayBatchesRetentionDays,
		"OBSERVE_DERIVED_OUTBOX_RETENTION_DAYS": c.DerivedOutboxRetentionDays,
	} {
		if days > 100000 {
			return fmt.Errorf("%s must be <= 100000 days", name)
		}
	}
	if c.RawRetentionDays < 1 {
		return fmt.Errorf("OBSERVE_RAW_RETENTION_DAYS must be >= 1, got %d", c.RawRetentionDays)
	}
	if c.HourlyRetentionDays < 1 {
		return fmt.Errorf("OBSERVE_HOURLY_RETENTION_DAYS must be >= 1, got %d", c.HourlyRetentionDays)
	}
	if c.LLMRetentionDays < 1 {
		return fmt.Errorf("OBSERVE_LLM_RETENTION_DAYS must be >= 1, got %d", c.LLMRetentionDays)
	}
	if c.MetricsRetentionDays < 1 {
		return fmt.Errorf("OBSERVE_METRICS_RETENTION_DAYS must be >= 1, got %d", c.MetricsRetentionDays)
	}
	if c.InfraRetentionDays < 1 {
		return fmt.Errorf("OBSERVE_INFRA_RETENTION_DAYS must be >= 1, got %d", c.InfraRetentionDays)
	}
	if c.UptimeRetentionDays < 1 {
		return fmt.Errorf("OBSERVE_UPTIME_RETENTION_DAYS must be >= 1, got %d", c.UptimeRetentionDays)
	}
	if c.ErrorInboxRetentionDays < 1 {
		return fmt.Errorf("OBSERVE_ERROR_INBOX_RETENTION_DAYS must be >= 1, got %d", c.ErrorInboxRetentionDays)
	}
	if c.ReplayBatchesRetentionDays < 1 {
		return fmt.Errorf("OBSERVE_REPLAY_BATCHES_RETENTION_DAYS must be >= 1, got %d", c.ReplayBatchesRetentionDays)
	}
	if c.DerivedOutboxRetentionDays < 1 {
		return fmt.Errorf("OBSERVE_DERIVED_OUTBOX_RETENTION_DAYS must be >= 1, got %d", c.DerivedOutboxRetentionDays)
	}
	// AUD-009: weak explicitly-configured secrets were accepted silently.
	// Unset still means "generate per process" (logged at startup); a value
	// an operator DID set must carry real entropy. Length floors, not
	// composition rules — these are operator-chosen machine secrets.
	// JWT floor is 32: the pinned neutronauth enforces a 32-byte minimum
	// at MINT time (upstream GO-14..GO-23), so accepting 16-31 bytes here
	// would pass boot and then break at the first token mint — fail early
	// with a rotation instruction instead. Existing installs with 16-31
	// byte secrets must rotate before upgrading past this point.
	if c.JWTSecret != "" && len(c.JWTSecret) < 32 {
		return fmt.Errorf("OBSERVE_JWT_SECRET must be at least 32 characters when set (unset generates a random per-process secret; shorter configured secrets are rejected because the auth layer refuses to mint with them — rotate to 32+ characters)")
	}
	if c.AuditKey != "" && len(c.AuditKey) < 32 {
		return fmt.Errorf("OBSERVE_AUDIT_KEY must be at least 32 characters when set (unset falls back with a startup warning)")
	}
	return nil
}
