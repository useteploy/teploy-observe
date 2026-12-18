package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/neutron-build/neutron/go/neutron"
	"github.com/neutron-build/neutron/go/neutronauth"
	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/aiquery"
	"github.com/useteploy/teploy-observe/internal/audit"
	"github.com/useteploy/teploy-observe/internal/auth"
	"github.com/useteploy/teploy-observe/internal/authguard"
	"github.com/useteploy/teploy-observe/internal/backup"
	"github.com/useteploy/teploy-observe/internal/cohorts"
	"github.com/useteploy/teploy-observe/internal/config"
	"github.com/useteploy/teploy-observe/internal/dashboards"
	"github.com/useteploy/teploy-observe/internal/dbutil"
	"github.com/useteploy/teploy-observe/internal/dogfood"
	obserrors "github.com/useteploy/teploy-observe/internal/errors"
	"github.com/useteploy/teploy-observe/internal/experiments"
	"github.com/useteploy/teploy-observe/internal/explorer"
	"github.com/useteploy/teploy-observe/internal/export"
	"github.com/useteploy/teploy-observe/internal/feedback"
	"github.com/useteploy/teploy-observe/internal/flags"
	"github.com/useteploy/teploy-observe/internal/groups"
	"github.com/useteploy/teploy-observe/internal/guardmap"
	"github.com/useteploy/teploy-observe/internal/heatmaps"
	"github.com/useteploy/teploy-observe/internal/incidents"
	"github.com/useteploy/teploy-observe/internal/infra"
	"github.com/useteploy/teploy-observe/internal/ingest"
	"github.com/useteploy/teploy-observe/internal/instance"
	"github.com/useteploy/teploy-observe/internal/integrations"
	"github.com/useteploy/teploy-observe/internal/jobs"
	"github.com/useteploy/teploy-observe/internal/live"
	"github.com/useteploy/teploy-observe/internal/llm"
	"github.com/useteploy/teploy-observe/internal/logs"
	"github.com/useteploy/teploy-observe/internal/mcp"
	"github.com/useteploy/teploy-observe/internal/meta"
	"github.com/useteploy/teploy-observe/internal/metrics"
	"github.com/useteploy/teploy-observe/internal/monitoring"
	"github.com/useteploy/teploy-observe/internal/persons"
	"github.com/useteploy/teploy-observe/internal/platform"
	"github.com/useteploy/teploy-observe/internal/principals"
	"github.com/useteploy/teploy-observe/internal/query"
	"github.com/useteploy/teploy-observe/internal/queryguard"
	"github.com/useteploy/teploy-observe/internal/replays"
	"github.com/useteploy/teploy-observe/internal/reports"
	"github.com/useteploy/teploy-observe/internal/schema"
	"github.com/useteploy/teploy-observe/internal/seed"
	"github.com/useteploy/teploy-observe/internal/share"
	"github.com/useteploy/teploy-observe/internal/sites"
	"github.com/useteploy/teploy-observe/internal/sourcemaps"
	"github.com/useteploy/teploy-observe/internal/sso"
	"github.com/useteploy/teploy-observe/internal/surveys"
	"github.com/useteploy/teploy-observe/internal/svctoken"
	"github.com/useteploy/teploy-observe/internal/tracing"
	"github.com/useteploy/teploy-observe/internal/tracking"
	"github.com/useteploy/teploy-observe/internal/upgrade"
	"github.com/useteploy/teploy-observe/internal/views"
)

// Build metadata is injected by GoReleaser (and by the Dockerfile's build
// args). A plain `go build` leaves the defaults.
var (
	version = "dev"
	commit  = "unknown"
)

// reportedCommit is the commit /healthz reports. Release builds carry it
// through ldflags. A plain `go build` in a checkout does not, but Go stamps
// the binary with the VCS revision itself, so that is used (security audit
// 2026-12, O-1: from-source builds answered "unknown", and an operator
// could not tell which commit was running). A modified tree is marked.
func reportedCommit() string {
	if commit != "unknown" {
		return commit
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return commit
	}
	rev, modified := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if rev == "" {
		return commit
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if modified {
		rev += "-dirty"
	}
	return rev
}

// otlpMaxBodyBytes caps a single OTLP export request. Higher than the 2 MiB
// analytics-event cap because a legitimate span/metric/log batch is larger,
// and matched to the 10 MiB post-decompression ceiling the OTLP handlers
// already enforce, so a compressed body can't slip past this and then expand.
const otlpMaxBodyBytes = 10 << 20

//go:embed all:ui/dist
var uiFS embed.FS

func main() {
	// R23 (round 4): diagnostics go to stderr. `observe backup` writes the
	// archive to stdout; a logger on stdout interleaves text with the tar
	// (or encrypted) stream and corrupts it for any consumer that captures
	// stdout verbatim.
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := config.Load()

	// Subcommand dispatch. Default (no args) runs the HTTP server.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "backup":
			runBackup(cfg, logger)
			return
		case "restore":
			runRestore(cfg, logger)
			return
		case "migrate":
			runMigrate(cfg, logger)
			return
		case "reidentify":
			runReidentify(logger, cfg, os.Args[2:])
			return
		case "version":
			fmt.Println("observe " + version)
			return
		case "upgrade":
			runUpgrade(cfg, logger, os.Args[2:])
			return
		case "verify-release":
			os.Exit(runVerifyRelease(os.Args[2:]))
		case "reindex":
			runReindex(cfg, logger, os.Args[2:])
			return
		case "help", "-h", "--help":
			printHelp()
			return
		}
	}

	// Audit F24: reject operator-tyoed numeric configuration before any
	// listener, ticker, or buffer allocation happens. A negative buffer
	// size panicked at construction; a non-positive flush interval made
	// time.NewTicker panic; a malformed integer silently became a default
	// that masked the typo. Failing here means no half-started process.
	if err := cfg.Validate(); err != nil {
		logger.Error("invalid configuration", "err", err)
		os.Exit(1)
	}

	// Connect to Nucleus with retry
	ctx := context.Background()
	var db *nucleus.Client
	maxRetries := 15
	for i := 0; i < maxRetries; i++ {
		var err error
		db, err = dbutil.Connect(ctx, cfg.NucleusURL)
		if err == nil {
			break
		}
		if i == maxRetries-1 {
			logger.Error("failed to connect to nucleus after retries", "err", err, "attempts", maxRetries)
			os.Exit(1)
		}
		wait := time.Duration(i+1) * 2 * time.Second
		if wait > 10*time.Second {
			wait = 10 * time.Second
		}
		logger.Info("waiting for nucleus...", "attempt", i+1, "retry_in", wait)
		time.Sleep(wait)
	}
	logger.Info("connected to nucleus")

	// Run migrations. The schema package owns them so tests can build the
	// same tables production runs on.
	adoption, err := schema.ApplyWithAdoption(ctx, db)
	if err != nil {
		logger.Error("failed to run migrations", "err", err)
		os.Exit(1)
	}
	instanceID, err := instance.EnsureID(ctx, db)
	if err != nil {
		logger.Error("failed to establish instance id", "err", err)
		os.Exit(1)
	}
	if adoption != nil {
		logger.Warn("legacy migration history adopted into protocol v2",
			"verified", len(adoption.Verified),
			"unverified", len(adoption.Unverified),
			"unverified_versions", fmt.Sprint(adoption.Unverified))
	}
	logger.Info("migrations complete")

	if cfg.SessionSalt == "" {
		cfg.SessionSalt = auth.RandomSecret()
		logger.Warn("OBSERVE_SESSION_SALT not set — using a random salt; set it to keep session/visitor IDs stable across restarts")
	}

	// Auth service
	authSvc := auth.NewAuthService(db, cfg.JWTSecret, logger)

	// Optional OIDC single sign-on. When configured, it also disables the
	// first-run grace period (auth becomes required) via SetOIDCEnabled.
	// AUD-007 (round 2): partial OIDC configuration is a startup error, not
	// a silent "SSO disabled" — refusing the boundary loss instead of
	// running unauthenticated by accident.
	oidcAuth, err := auth.NewOIDCAuth(authSvc, logger)
	if err != nil {
		logger.Error("invalid OIDC configuration", "err", err)
		os.Exit(1)
	}
	authSvc.SetOIDCEnabled(oidcAuth.Enabled())

	// CLI escape hatch: OBSERVE_RESET_ADMIN_PASSWORD force-updates the admin's
	// password hash on startup without requiring the current password. Useful
	// when locked out. Unset the env var after recovery.
	if resetPw := os.Getenv("OBSERVE_RESET_ADMIN_PASSWORD"); resetPw != "" {
		if err := authSvc.ForceResetAdminPassword(ctx, resetPw); err != nil {
			logger.Warn("OBSERVE_RESET_ADMIN_PASSWORD: reset failed", "err", err)
		} else {
			logger.Info("OBSERVE_RESET_ADMIN_PASSWORD: admin password updated")
		}
	}

	// Auth bootstrap state, settled before the listener opens. OBSERVE_ADMIN_PASSWORD
	// has two jobs here. On an install that was never set up it creates the first
	// admin; an empty password means a fresh install: the /setup wizard in the
	// browser lets the operator choose credentials interactively on first visit.
	// On an install that WAS set up but has no local account left it recreates
	// the admin — without it that install is locked (every dashboard request is
	// refused) until someone with access to the host supplies a password. The
	// same pass marks an install whose accounts predate the setup claim.
	if err := authSvc.ReconcileBootstrap(ctx, cfg.AdminUser, cfg.AdminPassword); err != nil {
		logger.Error("failed to reconcile auth bootstrap state", "err", err)
		os.Exit(1)
	}

	// Site service
	siteSvc := sites.NewSiteService(db)
	if err := siteSvc.EnsureDefault(ctx); err != nil {
		logger.Error("failed to ensure default site", "err", err)
		os.Exit(1)
	}

	// Error tracking services — declared before seed so the demo path can
	// use the canonical IngestErrorEvent wrapper (INSERT + issue resolve +
	// FTS index + distinct_id hashing in one shot).
	srcmapSvc := sourcemaps.NewSourceMapService(db)
	issueSvc := obserrors.NewIssueService(db)
	searchSvc := obserrors.NewSearchService(db)
	errorHandler := obserrors.NewErrorHandler(db, issueSvc, searchSvc, srcmapSvc).
		WithPrivacyChecked(siteSvc.PrivacyConfigChecked, cfg.SessionSalt)

	// Seed demo data only when explicitly opted in (or in demo mode). Default is
	// OFF so a fresh production install never injects fabricated logs/errors/
	// traces/replays into site_id="default".
	if cfg.DemoMode || os.Getenv("OBSERVE_SEED_DEMO") == "true" {
		seed.Run(ctx, db, errorHandler, logger)
	}

	// Ingestion buffer with WAL-backed durability. The queue directory
	// survives process restarts; pending events are replayed on Attach.
	queueDir := resolveQueueDir(logger)
	buf := ingest.NewBuffer(db, cfg.BufferSize, cfg.FlushSize, cfg.FlushInterval, logger)
	// F12: admission-time dedupe cache for v2 event batches. In-process and
	// best-effort by design - the durable boundary is the flush-time
	// event-id existence filter inside Buffer.insertBatch.
	eventBatchDeduper := ingest.NewBatchDeduper(ingest.DefaultBatchDedupeTTL, ingest.DefaultBatchDeduperCapacity)
	// AUD-015 (round 2): serialized-byte budget across queued + in-flight
	// events, so individually legal large events cannot exhaust memory while
	// the database stalls. Count caps alone did not bound bytes.
	if raw := strings.TrimSpace(os.Getenv("OBSERVE_MAX_BUFFERED_BYTES")); raw != "" {
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
			buf.WithMaxBufferedBytes(n)
		} else {
			logger.Warn("OBSERVE_MAX_BUFFERED_BYTES is not an integer — using the default byte budget", "err", perr)
		}
	}
	maxQueueBytes := int64(64 * 1024 * 1024) // 64 MiB per WAL segment cap (F16: roll, not just compact)
	if raw := strings.TrimSpace(os.Getenv("OBSERVE_WAL_MAX_SEGMENT_BYTES")); raw != "" {
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil && n > 0 {
			maxQueueBytes = n
		} else {
			logger.Warn("OBSERVE_WAL_MAX_SEGMENT_BYTES is not a positive integer — using the default segment cap", "err", perr)
		}
	}
	// F16 disk high-water: the WAL refuses to grow past this total across
	// all segments; a roll that would exceed it drops the OLDEST segment
	// (breach-counted and logged loudly when it held unacknowledged events
	// — those lose their crash-recovery copy, availability is kept).
	// TO-013: the cap is passed INTO construction (a setter-after-the-fact
	// let the constructor's default cap delete recovery data before the
	// operator's larger configured cap ever took effect).
	walMaxTotalBytes := int64(0) // 0 -> DiskQueue default (512 MiB)
	if raw := strings.TrimSpace(os.Getenv("OBSERVE_WAL_MAX_TOTAL_BYTES")); raw != "" {
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil && n > 0 {
			walMaxTotalBytes = n
		} else {
			logger.Warn("OBSERVE_WAL_MAX_TOTAL_BYTES is not a positive integer — using the default high-water", "err", perr)
		}
	}
	// O01 (ADR §5.1-§5.3): durable mode is the DEFAULT — an events 200
	// means the batch's WAL frame is fsynced (group commit), and the disk
	// high-water refuses admission instead of deleting uncheckpointed
	// segments. OBSERVE_WAL_LOSSY=true opts a deployment back into the
	// pre-O01 semantics (fast acks without fsync, delete-at-high-water)
	// with the declared loss budget surfaced at /healthz.
	walLossy := strings.EqualFold(os.Getenv("OBSERVE_WAL_LOSSY"), "true") || os.Getenv("OBSERVE_WAL_LOSSY") == "1"
	// The group-commit window bound: requests admitted within one window
	// share a single flush+fsync (target <=25 ms typical added ack latency).
	groupCommitDelay := ingest.DefaultGroupCommitDelay
	if raw := strings.TrimSpace(os.Getenv("OBSERVE_WAL_GROUP_COMMIT_MAX_DELAY")); raw != "" {
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil && n > 0 {
			groupCommitDelay = time.Duration(n) * time.Millisecond
		} else {
			logger.Warn("OBSERVE_WAL_GROUP_COMMIT_MAX_DELAY is not a positive integer (ms) — using the default commit window", "err", perr)
		}
	}
	// OBS-009: a WAL init/attach failure used to silently downgrade to
	// memory-only ingestion — the project documents durable ingestion via the
	// WAL, so this changed a stated guarantee without telling anyone.
	// OBSERVE_REQUIRE_WAL=true refuses to start in that state (a permission
	// error, bad path, or full disk shouldn't quietly become "your events
	// aren't crash-safe anymore"); otherwise walDegraded is surfaced through
	// /healthz so at least monitoring can see it instead of everything
	// looking healthy.
	requireWAL := strings.EqualFold(os.Getenv("OBSERVE_REQUIRE_WAL"), "true") || os.Getenv("OBSERVE_REQUIRE_WAL") == "1"
	walDegraded := false
	effectiveWalCap := walMaxTotalBytes
	if effectiveWalCap == 0 {
		effectiveWalCap = ingest.DefaultWALMaxTotalBytes
	}
	if effectiveWalCap < maxQueueBytes {
		// Same clamp the setter applied (a cap below one segment is a
		// breach loop), but operator-visible.
		logger.Warn("OBSERVE_WAL_MAX_TOTAL_BYTES below the segment cap — clamped to the segment cap",
			"configured", effectiveWalCap, "effective", maxQueueBytes)
		effectiveWalCap = maxQueueBytes
	}
	eventsQ, err := ingest.NewDiskQueueWithLimits(queueDir, "events", 500*time.Millisecond, maxQueueBytes, effectiveWalCap, logger)
	if err == nil {
		// O01: apply the sync mode + commit window BEFORE the replay/attach
		// (§5.2: the refusal policy must be in force from the first
		// post-replay admission; §5.3: lossy mode is the explicit opt-in).
		eventsQ.WithGroupCommitDelay(groupCommitDelay)
		if walLossy {
			eventsQ.WithLossySync()
			logger.Warn("OBSERVE_WAL_LOSSY is set — events are acknowledged without an fsync (declared loss budget: one 500 ms sync interval plus high-water headroom); durable mode is the default")
		}
		if err := buf.AttachQueue(eventsQ); err != nil {
			walDegraded = true
			// AUD-012 (round 2): close the created-but-unattached queue —
			// its fsync worker and file handle otherwise outlive the buffer
			// that will never checkpoint them.
			if cerr := eventsQ.Close(); cerr != nil {
				logger.Warn("ingest queue: closing unattached queue failed", "err", cerr)
			}
			logger.Warn("ingest queue: attach failed, running in-memory only", "err", err)
		}
	} else {
		walDegraded = true
		logger.Warn("ingest queue: init failed, running in-memory only", "err", err)
	}
	if walDegraded && requireWAL {
		logger.Error("OBSERVE_REQUIRE_WAL is set but WAL-backed ingestion durability is unavailable — refusing to start in memory-only mode")
		os.Exit(1)
	}

	// O01 slice 2 (ADR §5.6): the errors signal rides the SAME generalized
	// WAL machinery as its own queue instance ("errors") — durable acks,
	// group commit, disk high-water refusal, checkpointed replay — with
	// the same sync-mode and window env vars. Attached after the error
	// buffer is constructed below.
	errorsQ, err := ingest.NewDiskQueueWithLimits(queueDir, "errors", 500*time.Millisecond, maxQueueBytes, effectiveWalCap, logger)
	errorWalDegraded := false
	if err == nil {
		errorsQ.WithGroupCommitDelay(groupCommitDelay)
		if walLossy {
			errorsQ.WithLossySync()
			logger.Warn("OBSERVE_WAL_LOSSY is set — error records are acknowledged without an fsync (same declared loss budget as events)")
		}
	} else {
		errorWalDegraded = true
		logger.Warn("errors WAL: init failed, error ingest running in-memory only", "err", err)
	}

	// Retention policies are the single source for both the cleanup job and
	// the analytics read path: a unique count can only be answered by a table
	// that still holds the rows, so the query layer tiers its source off the
	// same numbers rather than a constant of its own. The ledger policies
	// (O01 slice 5) ride the same job: dedupe ledgers expire with the data
	// they dedupe, processed outbox intents prune, dead letters never do.
	retentionPolicies := append(jobs.DefaultPolicies(cfg.RawRetentionDays, cfg.HourlyRetentionDays, cfg.LLMRetentionDays),
		jobs.DefaultLedgerPolicies(cfg.ErrorInboxRetentionDays, cfg.ReplayBatchesRetentionDays, cfg.DerivedOutboxRetentionDays)...)
	retentionPolicies = append(retentionPolicies,
		jobs.DefaultTelemetryPolicies(cfg.MetricsRetentionDays, cfg.InfraRetentionDays, cfg.UptimeRetentionDays)...)

	// Stats service
	statsSvc := query.NewStatsService(db).WithRetention(query.RetentionWindows{
		RawDays:      jobs.PolicyDays(retentionPolicies, "events"),
		SessionsDays: jobs.PolicyDays(retentionPolicies, "sessions"),
	})
	// O12 query admission: per-site/global concurrency bound + declared
	// row/time/window budgets on the expensive read paths (funnel,
	// breakdown, retention, journeys, correlation). Refusals are labeled
	// with remedies and counted at /healthz (capacity.query). Knobs are
	// env-tunable; see docs/operations/capacity.md.
	querySlotsGlobal, querySlotsSite := queryguard.LoadSlotsFromEnv(os.Getenv, logger)
	queryLimiter := queryguard.NewLimiter(querySlotsGlobal, querySlotsSite)
	queryBudgets := queryguard.LoadBudgetsFromEnv(os.Getenv, logger)
	statsSvc.WithQueryGuard(queryLimiter, queryBudgets)

	// Live event stream service
	liveSvc := live.NewLiveService(db, logger)

	// Share link service
	shareSvc := share.NewShareService(db)

	// Export service
	exportSvc := export.NewExportService(db)

	// Tracing services
	traceIngest := tracing.NewIngestService(db)
	traceQuery := tracing.NewQueryService(db)

	// Metrics service (W3.A Phase 1 — OTLP metrics ingest + query).
	// O12: ingest-side cardinality guard (bounded label maps, request
	// ceiling, per-site series cap) — counters surface at /healthz under
	// metrics_ingest; knobs are env-tunable (docs/operations/capacity.md).
	metricsSvc := metrics.NewService(db).WithLogger(logger).
		WithCardinalityLimits(metrics.LoadCardinalityLimitsFromEnv(os.Getenv, logger))

	// C2 (Wave 4) — persons + cohorts. Persons is read-only (aggregate
	// over events.distinct_id). Cohorts owns its own table (migration
	// 023) and exposes MembersForFilter to the stats service so any
	// analytics chart can opt in to a cohort filter via ?cohort_id=X.
	personsSvc := persons.NewService(db)
	buf.SetErasureLookup(personsSvc.IsErased)
	cohortsSvc := cohorts.NewService(db).WithQueryGuard(queryLimiter, queryBudgets)
	statsSvc.WithCohortResolver(cohortsSvc.MembersForFilter)

	// Platform services
	userSvc := platform.NewUserService(authSvc.Principals())
	webhookSvc := platform.NewWebhookService(db, logger)
	// O10: the alerting engine drives incidents + the durable notification
	// outbox, so both services exist before it. The notifier's timeline
	// recorder appends 'notified'/'suppressed' events as deliveries land.
	incidentSvc := incidents.NewService(db)
	maintenanceSvc := platform.NewMaintenanceService(db, logger)
	notifier := platform.NewNotifier(db, logger, maintenanceSvc, incidentSvc.RecordEventTx)
	alertSvc := platform.NewAlertService(db, logger, webhookSvc, incidentSvc, notifier)

	// Feature expansion services
	reportSvc := reports.NewReportService(db, logger)
	integrations.SetSMTPPrivateHosts(os.Getenv("OBSERVE_SMTP_PRIVATE_HOSTS"))
	integrationSvc := integrations.NewIntegrationService(db, logger)
	// EV1 (066): issue lifecycle events also ride the durable signed
	// outbox as issue_new / issue_regression / issue_spike, one intent per
	// webhook whose `kinds` filter opted in. The emitter never blocks
	// ingest: bounded channel, drop-and-count when full (healthz
	// issue_alerts).
	issueAlerts := platform.NewIssueAlertEmitter(notifier, webhookSvc.List, issueSnapshotReader(issueSvc), cfg.PublicURL, logger)
	// New-issue and regression events fire the site's integrations. Wired
	// after the demo seed above so seeded issues do not page anyone.
	issueNotifier := wireIssueNotifications(issueSvc, integrationSvc, cfg.PublicURL, issueAlerts)
	wireAlertsToIntegrations(alertSvc, integrationSvc, logger)
	feedbackSvc := feedback.NewFeedbackService(db)
	viewSvc := views.NewViewService(db)
	explorerSvc := explorer.NewExplorerService(db)
	llmSvc := llm.NewLLMService(db)
	infraSvc := infra.NewInfraService(db)
	pipelineSvc := logs.NewPipelineService(db)
	groupSvc := groups.NewGroupService(db)
	ssoSvc := sso.NewSSOService(db)
	flagSvc := flags.NewFlagService(db)
	flagSvc.WithEvalDedup(flags.LoadEvalDedupFromEnv(os.Getenv))
	experimentSvc := experiments.NewExperimentService(db).WithPrivacyChecked(siteSvc.PrivacyConfigChecked, cfg.SessionSalt)
	surveySvc := surveys.NewSurveyService(db, cfg.SessionSalt, siteSvc)
	logSvc := logs.NewLogService(db)
	logSvc.SetPipelines(pipelineSvc)
	// The same limiter and budgets guard the log and metric read paths.
	logSvc.WithQueryGuard(queryLimiter, queryBudgets)
	metricsSvc.WithQueryGuard(queryLimiter, queryBudgets)
	// O12: trace reads share the stats limiter and budgets.
	traceQuery.WithQueryGuard(queryLimiter, queryBudgets)
	uptimeSvc := monitoring.NewUptimeService(db, logger)
	cronSvc := monitoring.NewCronService(db, logger)
	linkSvc := tracking.NewLinkService(db)
	dashSvc := dashboards.NewDashboardService(db).WithMetrics(metricsSvc)
	replaySvc := replays.NewReplayService(db).
		WithLogger(logger).
		WithPrivacyChecked(siteSvc.PrivacyConfigChecked, cfg.SessionSalt).
		WithQueryGuard(queryLimiter, queryBudgets)
	heatmapsSvc := heatmaps.NewService(db)
	aiSvc := aiquery.NewService(db, logger)
	aiSchema := aiquery.NewSchemaCard(db)
	scheduledExportSvc := jobs.NewExportService(db, explorerSvc, logger)
	// Security audit 2026-12 (O-4): both clients now go through the SSRF
	// guard. A destination saved before the guard, on a private network the
	// operator has not allowlisted, would start failing at its next use; say
	// so at boot instead.
	aiSvc.WarnRefusedEndpoint(ctx)
	scheduledExportSvc.WarnRefusedDestinations(ctx)
	// Audit chain keys (F46). One signer, resolved in order:
	// OBSERVE_AUDIT_KEY (dedicated, base64 >=32 bytes), the persistent
	// generated key file (data/audit.key — every install's chain is keyed
	// without operator action; the file lives on this host, not in the DB),
	// then the JWT-secret fallback. Rows stamp the signing key's id;
	// OBSERVE_AUDIT_KEYRING holds historical keys for verification through
	// rotation (move the old key there when switching).
	auditKeyring, auditKeyErr := audit.LoadKeyring(audit.KeyEnv{
		Dedicated:   cfg.AuditKey,
		KeyringSpec: os.Getenv("OBSERVE_AUDIT_KEYRING"),
		Fallback:    cfg.JWTSecret,
		File:        filepath.Join(effectiveDataDir(), "audit.key"),
	})
	if auditKeyErr != nil {
		logger.Error("audit chain key configuration is invalid — refusing to start with a mis-keyed chain", "err", auditKeyErr)
		os.Exit(1)
	}
	switch auditKeyring.Status {
	case audit.KeyStatusDedicated:
		logger.Info("audit chain keyed by OBSERVE_AUDIT_KEY", "key_id", auditKeyring.Signer.ID)
	case audit.KeyStatusPersistent:
		// TO-002: never log RotationSpec() — it is the signing secret in
		// transportable form. An operator rotating off the file key reads
		// the protected key file (0600, this host) and builds the
		// "<id>:<base64>" entry from it; see the audit README section.
		logger.Info("audit chain keyed by the persistent generated key",
			"key_id", auditKeyring.Signer.ID, "file", filepath.Join(effectiveDataDir(), "audit.key"))
	case audit.KeyStatusFallback:
		logger.Warn("audit chain keyed by the JWT secret fallback — set OBSERVE_AUDIT_KEY so the chain key is not shared with the session domain",
			"key_id", auditKeyring.Signer.ID)
	default:
		// F46 empty-key warning, now the last resort rather than the default.
		logger.Warn("audit chain is UNKEYED (empty HMAC key): tamper-evidence detects accidental edits only — set OBSERVE_AUDIT_KEY for a chain a database-level attacker cannot recompute")
	}
	auditSvc := audit.NewServiceWithKeys(db, auditKeyring).WithLogger(logger)

	// SSO sign-ins land in the same audit trail as password logins. Wired here
	// rather than at construction because the audit service is built after
	// OIDC. Best-effort: a failed audit write must never block a login.
	oidcAuth.SetAuditFunc(func(r *http.Request, username, result, detail string) {
		metadata := ""
		if detail != "" {
			if b, err := json.Marshal(map[string]string{"detail": detail}); err == nil {
				metadata = string(b)
			}
		}
		_ = auditSvc.Record(r.Context(), audit.AuditEvent{
			Actor:     username,
			ActorType: audit.ActorUser,
			Action:    "auth.sso_login",
			Result:    result,
			SourceIP:  ingest.ClientIPFromContext(r.Context()),
			UserAgent: ingest.UserAgentFromContext(r.Context()),
			Metadata:  metadata,
		})
	})

	// Incident state and all notification obligations commit together.
	cronSvc.OnCheckin = func(ctx context.Context, c monitoring.CronMonitor) {
		_, err := alertSvc.RecoverCron(ctx, platform.CronMonitorRef{CronID: c.CronID, SiteID: c.SiteID, Name: c.Name, Slug: c.Slug}, c.GracePeriod)
		if err != nil {
			logger.Warn("cron recovery failed", "cron", c.CronID, "err", err)
		}
	}

	// W2.B: cross-site board summary. SiteLookup adapts the SiteService
	// (Get returns Site) to the BoardService's small SiteMeta tuple so
	// internal/query doesn't have to import internal/sites.
	boardSvc := query.NewBoardService(db, func(ctx context.Context, id string) (query.SiteMeta, bool) {
		s, err := siteSvc.Get(ctx, id)
		if err != nil || s.SiteID == "" {
			return query.SiteMeta{}, false
		}
		return query.SiteMeta{SiteID: s.SiteID, Name: s.Name, Domain: s.Domain}, true
	})

	// O10: incident auto-declare on alert firing moved INTO the evaluation
	// engine (platform alerts_engine.go) - the old OnTrigger callback
	// duplicated what the state machine now owns, and it fired once per
	// cooldown tick instead of on the opening transition.

	// Error buffer (async processing for throughput)
	errorBuf := obserrors.NewErrorBuffer(errorHandler, 50000, 100, 2*time.Second, logger)
	// O01 slice 2: attach the errors WAL — replay of the previous
	// process's uncheckpointed records runs here, before serving. An
	// attach failure downgrades the error path to memory-only (visible at
	// /healthz; fatal under OBSERVE_REQUIRE_WAL), never a silent mode.
	if errorsQ != nil {
		if err := errorBuf.AttachQueue(errorsQ); err != nil {
			errorWalDegraded = true
			if cerr := errorsQ.Close(); cerr != nil {
				logger.Warn("errors WAL: closing unattached queue failed", "err", cerr)
			}
			logger.Warn("errors WAL: attach failed, error ingest running in-memory only", "err", err)
		}
	}
	if errorWalDegraded && requireWAL {
		logger.Error("OBSERVE_REQUIRE_WAL is set but the errors WAL is unavailable — refusing to start in memory-only mode")
		os.Exit(1)
	}

	// Background jobs: rollups + retention
	rollups := jobs.NewRollupService(db, logger)
	retention := jobs.NewRetentionServiceWithPolicies(db, logger, retentionPolicies)
	scheduler := jobs.NewScheduler(rollups, retention, logger)

	// Self-observability service
	metaSvc := meta.New(db, retention, version)

	// Self-instrumentation: trace every HTTP request + ship panics to /errors,
	// scoped to site_id=_meta. Off by default (adds ingest load to the same
	// process) — opt in with OBSERVE_DOGFOOD=true. Failures are non-fatal.
	var self *dogfood.Self
	if os.Getenv("OBSERVE_DOGFOOD") == "true" {
		selfEndpoint := selfMonitorEndpoint(cfg.Addr)
		s, err := dogfood.Setup(ctx, db, authSvc, selfEndpoint, logger.Handler())
		if err != nil {
			logger.Warn("dogfood self-monitoring disabled", "err", err)
			self = &dogfood.Self{}
		} else {
			self = s
			logger.Info("dogfood self-monitoring enabled", "endpoint", selfEndpoint, "site_id", dogfood.MetaSiteID)
		}
	} else {
		self = &dogfood.Self{}
	}

	// Build app
	// Optional ingest-only listener (see ingest_listener.go). Declared up front
	// so the lifecycle hook below can close over both — the handler is built at
	// OnStart, once every route is registered.
	var ingestSrv *http.Server
	// Security audit 2026-12 (O-7): X-Forwarded-For is honored per listener,
	// and a range wide enough to hold ordinary clients is called out loudly.
	dashboardProxies := ingest.ParseTrustedProxies(cfg.TrustedProxies)
	ingestProxies := ingest.ParseTrustedProxies(cfg.IngestTrustedProxies)
	for name, nets := range map[string][]*net.IPNet{"OBSERVE_TRUSTED_PROXIES": dashboardProxies, "OBSERVE_INGEST_TRUSTED_PROXIES": ingestProxies} {
		if broad := ingest.BroadTrustedProxies(nets); len(broad) > 0 {
			logger.Warn("trusted-proxy ranges are broad: every address in them can set X-Forwarded-For and choose its own client IP (rate limits, login lockout, audit). List only the proxy's own addresses.",
				"env", name, "ranges", strings.Join(broad, ","))
		}
	}
	bgWorkers := jobs.NewWorkerGroup(logger)
	var app *neutron.App
	app = neutron.New(
		neutron.WithLogger(logger),
		neutron.WithMiddleware(self.RecoverMiddleware, self.TraceMiddleware),
		neutron.WithLifecycle(observeLifecycleHook(db.LifecycleHook())),
		neutron.WithLifecycle(neutron.LifecycleHook{
			Name: "ingest-buffer",
			OnStart: func(ctx context.Context) error {
				buf.Start()
				return nil
			},
			OnStop: func(ctx context.Context) error {
				buf.Stop()
				return nil
			},
		}),
		// Registered BEFORE error-buffer: hooks stop in reverse order, so the
		// error buffer's final flush (which can raise new-issue and
		// regression events) runs before the dispatcher shuts down.
		neutron.WithLifecycle(neutron.LifecycleHook{
			Name:    "issue-notifications",
			OnStart: func(context.Context) error { return nil },
			OnStop: func(ctx context.Context) error {
				return shutdownIssueNotifications(issueNotifier)
			},
		}),
		// EV1: the issue alert emitter's drain. Registered after
		// issue-notifications and before error-buffer, so on shutdown it
		// stops AFTER the error buffer's final flush (which can raise
		// new-issue/regression events) and its in-flight enqueue lands
		// before the notification outbox's own stop has already committed
		// anything pending (the outbox resumes undelivered intents on the
		// next start).
		neutron.WithLifecycle(issueAlerts.LifecycleHook()),
		neutron.WithLifecycle(neutron.LifecycleHook{
			Name: "error-buffer",
			OnStart: func(ctx context.Context) error {
				errorBuf.Start()
				return nil
			},
			OnStop: func(ctx context.Context) error {
				errorBuf.Stop()
				return nil
			},
		}),
		// R22 (round 4): webhook delivery drains on shutdown instead of
		// dying with the process mid-alert.
		neutron.WithLifecycle(neutron.LifecycleHook{
			Name:    "webhook-delivery",
			OnStart: func(context.Context) error { return nil },
			OnStop: func(ctx context.Context) error {
				webhookSvc.Shutdown()
				return nil
			},
		}),
		// O01 slice 3: the derived-work outbox worker. Start drains an
		// immediate pass (resuming the previous process's committed-but-
		// underived intents) then a fixed cadence; Stop waits for the
		// in-flight intent. Pending intents survive a stop and resume on
		// the next start.
		neutron.WithLifecycle(neutron.LifecycleHook{
			Name: "derived-outbox",
			OnStart: func(ctx context.Context) error {
				traceIngest.Outbox().Start()
				return nil
			},
			OnStop: func(ctx context.Context) error {
				traceIngest.Outbox().Stop()
				return nil
			},
		}),
		// O10: the notification outbox worker - same resume contract as
		// the derived outbox: Start's immediate pass delivers the previous
		// process's committed-but-undelivered notifications (receivers
		// dedupe on the stable X-Observe-Delivery id), Stop waits for the
		// in-flight delivery.
		neutron.WithLifecycle(notifier.LifecycleHook()),
		neutron.WithLifecycle(neutron.LifecycleHook{
			Name: "scheduler",
			OnStart: func(ctx context.Context) error {
				scheduler.Start()
				return nil
			},
			OnStop: func(ctx context.Context) error {
				scheduler.Stop()
				return nil
			},
		}),
		// OBS-005/006: these 5 jobs used to be bare `go func(){ for {...
		// time.Sleep(iv) } }()` loops on context.Background(), started
		// eagerly at program startup instead of through the lifecycle system
		// — no cancellation tied to shutdown (a job could still be mid-run,
		// or a fresh one could start, while the DB/SMTP client it depends on
		// was already closing), and sleep-after-completion drift (a job that
		// takes real time on an "hourly" schedule actually runs every
		// 1h+that-long, compounding over time). WorkerGroup fixes both —
		// ticker-based fixed cadence, and now a real lifecycle hook like
		// ingest-buffer/error-buffer/scheduler above, so app.Run's SIGTERM
		// handling stops these the same bounded way it stops everything else.
		neutron.WithLifecycle(neutron.LifecycleHook{
			Name: "background-workers",
			OnStart: func(ctx context.Context) error {
				bgWorkers.Run("alert-check", 30*time.Second, 60*time.Second, alertSvc.CheckRules)
				bgWorkers.Run("uptime-check", 15*time.Second, 30*time.Second, uptimeSvc.RunChecks)
				// Missed-cron detection. Without this, CheckMissed was dead
				// code and a silently-dead cron was never alerted. Each
				// missing cron opens a deduped incident (keyed on
				// cron:<id>); a subsequent check-in that brings it back
				// inside its grace period auto-resolves the incident.
				bgWorkers.Run("cron-missed-check", 45*time.Second, 60*time.Second, func(ctx context.Context) error {
					missed, err := cronSvc.CheckMissed(ctx)
					if err != nil {
						return err
					}
					for _, c := range missed {
						if _, _, err := alertSvc.EnsureCronMissed(ctx, platform.CronMonitorRef{CronID: c.CronID, SiteID: c.SiteID, Name: c.Name, Slug: c.Slug}, c.GracePeriod); err != nil {
							return err
						}
					}

					return nil
				})
				bgWorkers.Run("scheduled-export", 10*time.Second, time.Minute, func(ctx context.Context) error {
					scheduledExportSvc.RunDue(ctx, time.Now())
					return nil
				})
				bgWorkers.Run("report-scheduler", 45*time.Second, time.Hour, func(ctx context.Context) error {
					reportSvc.RunScheduled(ctx,
						os.Getenv("OBSERVE_SMTP_HOST"), os.Getenv("OBSERVE_SMTP_PORT"),
						os.Getenv("OBSERVE_SMTP_USER"), os.Getenv("OBSERVE_SMTP_PASS"), os.Getenv("OBSERVE_SMTP_FROM"))
					return nil
				})
				return nil
			},
			OnStop: func(ctx context.Context) error {
				bgWorkers.Stop()
				return nil
			},
		}),
		// Registered last so the ingest buffers above are already running
		// before this listener accepts public traffic.
		neutron.WithLifecycle(neutron.LifecycleHook{
			Name: "ingest-listener",
			OnStart: func(ctx context.Context) error {
				if cfg.IngestAddr == "" {
					return nil
				}
				// Audit F25: bind synchronously so a port collision or bad
				// address fails startup — the old ListenAndServe-in-a-
				// goroutine only logged the bind error after this hook had
				// already reported success, leaving a "healthy" process
				// whose published ingest port was absent.
				ln, err := net.Listen("tcp", cfg.IngestAddr)
				if err != nil {
					return fmt.Errorf("bind ingest listener %s: %w", cfg.IngestAddr, err)
				}
				ingestSrv = newIngestServer(cfg.IngestAddr, app.Handler())
				go func() {
					logger.Info("ingest listener starting (ingest routes only)", "addr", cfg.IngestAddr)
					if err := ingestSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
						// The listener died after a healthy start (fd closed,
						// accept loop failure): telemetry is now unreachable
						// while the dashboard keeps reporting health. Fail
						// the process so the supervisor restarts it instead
						// of running degraded-but-green forever.
						logger.Error("ingest listener terminated — exiting so the supervisor restarts the service", "err", err)
						os.Exit(1)
					}
				}()
				return nil
			},
			OnStop: func(ctx context.Context) error {
				if ingestSrv == nil {
					return nil
				}
				return ingestSrv.Shutdown(ctx)
			},
		}),
		// OTLP/gRPC receiver (OBSERVE_OTLP_GRPC_ADDR, default off); configured
		// below once its dependencies exist. See otlpgrpc_wiring.go.
		neutron.WithLifecycle(otlpGRPCHook(logger)),
		neutron.WithMiddleware(ingest.RequestInfoMiddlewarePerListener(dashboardProxies, ingestProxies, viaIngestListener)),
		neutron.WithMiddleware(queryRefusalMetadata),
		neutron.WithMiddleware(securityHeadersMiddleware(strings.HasPrefix(cfg.PublicURL, "https://"))),
		neutron.WithMiddleware(config.DemoModeMiddleware(cfg.DemoMode)),
		// Record every admin mutation to the audit trail (comprehensive
		// "who did what" coverage without wiring each handler). Runs after
		// RequestInfo so the client IP is resolved; skips the telemetry
		// firehose + auth (login is recorded directly). See audit_middleware.go.
		neutron.WithMiddleware(auditMiddleware(auditSvc, func(tok string) (string, bool) {
			claims, err := authSvc.ValidateToken(tok)
			if err != nil {
				return "", false
			}
			u, _ := claims["username"].(string)
			return u, u != ""
		}, logger)),
		neutron.WithNucleusChecker(db),
		neutron.WithOpenAPIInfo("Teploy Observe", version),
		// /docs is reserved for the in-product docs page; Swagger UI lives at /api/docs.
		neutron.DisableDefaultDocs(),
	)

	r := app.Router()

	// --- Auth API (public) ---
	// IP-keyed rate limit on login throttles password brute-force (10/min/IP).
	loginLimiter := ingest.NewRateLimiter(10, time.Minute, 10)
	loginDevices := newLoginDeviceCookies(cfg.JWTSecret, strings.HasPrefix(cfg.PublicURL, "https://"), authSvc.LoginDeviceStamp)
	loginGroup := r.Group("/api/v1", ipRateLimitMW(loginLimiter), loginBodyMiddleware, loginDevices.Middleware)
	// Plus a per-account progressive delay (5 free failures, then 1 s,
	// 2 s, 4 s ... up to 15 min) that no choice of client IP can reset
	// (security audit 2026-12, O-7); a browser holding a device cookie for
	// the account is exempt from it (login_device.go).
	neutron.Post(loginGroup, "/auth/login", loginHandler(authSvc, auditSvc, newAccountLoginLimiter(5, 15*time.Minute), loginDevices),
		neutron.WithTags("auth"),
		neutron.WithSummary("Login and receive JWT token"),
	)
	// --- Ingestion API (API key auth, wildcard CORS, rate limited) ---
	rateLimit := cfg.RateLimit
	if rateLimit <= 0 {
		rateLimit = 1000
	}
	rateLimiter := ingest.NewRateLimiter(rateLimit, time.Second, rateLimit*2)
	// Security audit 2026-12 (O-2): one key guard (negative cache, per-IP and
	// instance-wide failed-lookup budgets) shared by every keyed ingest path,
	// and a pre-auth per-IP + global request budget in front of the lookup.
	keyGuard := authguard.New(authSvc, authguard.Config{Index: authSvc})
	// The unrevoked key hashes live in memory: loaded now, every 30 s, and
	// again whenever a key is minted or revoked. Junk keys are then refused
	// without a lookup and valid keys are never shed by the failure budget.
	authSvc.OnAPIKeysChanged(func(c context.Context) {
		c, cancel := context.WithTimeout(c, 10*time.Second)
		defer cancel()
		keyGuard.KeysChanged(c)
	})
	go keyGuard.RunIndex(context.Background(), 30*time.Second, func(err error) {
		logger.Warn("api key index refresh failed; unknown keys fall back to the lookup budget", "err", err)
	})
	preAuthLimiter := ingest.NewPreAuthLimiter(rateLimit, cfg.IngestGlobalRateLimit)
	preAuthLimiter.KnownKey = func(req *http.Request) (string, bool) {
		key := strings.TrimSpace(req.Header.Get("X-API-Key"))
		if !keyGuard.KnownGood(key) {
			return "", false
		}
		h := sha256.Sum256([]byte(key))
		return hex.EncodeToString(h[:8]), true
	}
	preAuth := preAuthLimiter.Middleware
	configureOTLPGRPC(logger, keyGuard, rateLimiter, traceIngest, metricsSvc, logSvc)
	// Hydrate per-site caps from the sites table so the first ingest after
	// a restart honors admin overrides.
	if caps, err := siteSvc.ListRatelimits(ctx); err == nil {
		for siteID, rps := range caps {
			if rps > 0 && rps != rateLimit {
				rateLimiter.SetSiteCap(siteID, rps)
			}
		}
	} else {
		logger.Warn("could not load per-site ratelimits", "err", err)
	}
	// A known key gets the largest site cap per (key, /64) before auth,
	// clamped to a quarter of the global pre-auth rate. From here on the
	// bucket follows the caps: one raised or lowered while the server runs
	// moves the per-site buckets and this one together, with no restart.
	preAuthLimiter.TrackSiteCaps(rateLimiter)
	r.HandleFunc("OPTIONS /api/v1/{path...}", ingestPreflight)
	apiKeyMW := auth.APIKeyAuthMiddleware(keyGuard)
	// Every public ingest route is bounded by ingestDeadline (see
	// ingest.Deadline): a Nucleus stall answers 503 + Retry-After well inside
	// the ingest listener's WriteTimeout instead of a killed connection.
	ingestDeadline := ingest.Deadline(cfg.IngestDeadline, 5*time.Second)
	registerSentryRoutes(r, keyGuard, errorBuf, rateLimiter, logger, ingestDeadline)
	ingestGroup := r.Group("/api/v1", ingestMiddleware(preAuth, apiKeyMW, rateLimiter, cfg.IngestDeadline)...)
	neutron.Post(ingestGroup, "/events", ingest.Handler(buf, cfg.SessionSalt, siteSvc),
		neutron.WithTags("ingest"),
		neutron.WithSummary("Ingest analytics event"),
	)
	neutron.Post(ingestGroup, "/events/import", ingest.HistoricalHandler(buf, cfg.SessionSalt, siteSvc), neutron.WithTags("events"), neutron.WithSummary("Import authenticated historical events"))
	neutron.Post(ingestGroup, "/events/batch", ingest.BatchHandler(buf, cfg.SessionSalt, siteSvc, eventBatchDeduper),
		neutron.WithTags("ingest"),
		neutron.WithSummary("Ingest batch of analytics events"),
	)

	// --- Error Ingestion (API key auth, wildcard CORS) ---
	neutron.Post(ingestGroup, "/errors", errorIngestHandler(errorBuf),
		neutron.WithTags("errors"),
		neutron.WithSummary("Ingest error event"),
	)

	// --- OTLP Trace Ingestion (API key auth) ---
	// Deliberately ALSO reachable at /api/v1/v1/traces (this group is prefixed
	// /api/v1). The sentry-shim SDK posts OTLP there — see its README — so this
	// registration is load-bearing, not a stray duplicate of the /v1/traces
	// route registered below for standard OTLP exporters.
	neutron.Post(ingestGroup, "/v1/traces", otlpTraceHandler(traceIngest),
		neutron.WithTags("traces"),
		neutron.WithSummary("Ingest OTLP traces"),
	)

	// --- Experiment exposure/conversion ingest (API key auth) ---
	// Without these write paths the A/B results page is always empty. site_id
	// is taken from the validated key, not the body.
	neutron.Post(ingestGroup, "/experiments/expose", experimentExposeHandler(experimentSvc),
		neutron.WithTags("experiments"),
		neutron.WithSummary("Record an experiment exposure"),
	)
	neutron.Post(ingestGroup, "/experiments/convert", experimentConvertHandler(experimentSvc),
		neutron.WithTags("experiments"),
		neutron.WithSummary("Record an experiment conversion"),
	)

	// --- Stats API (JWT auth) ---
	jwtMW := auth.JWTAuthMiddleware(authSvc)
	// Role enforcers layered on top of JWT. Admin = full access to config and
	// destructive endpoints. Editor+Admin = content mutations (flags,
	// dashboards, queries, etc). Viewer = reads only (no explicit MW; JWT alone
	// grants read access).
	requireAdmin := auth.RequireRole(authSvc, auth.RoleAdmin)
	requireEditor := auth.RequireRole(authSvc, auth.RoleAdmin, auth.RoleEditor)
	// Stats reads accept EITHER a JWT or a valid public share token. With a
	// share token the request is allowed (GET only) but site_id is FORCED to the
	// token's site, so a token can only read its own dashboard data — this is
	// what makes public share links actually render instead of bouncing the
	// viewer to /login.
	query.RegisterRoutes(r, statsSvc, jwtOrShareMW(jwtMW, shareSvc))

	// --- Live event stream (registered on root router to avoid group prefix bug) ---
	// Same auth as every other stats read: a JWT, or a share token that pins
	// site_id to its own site. Requiring a JWT here made the live stream the one
	// read a shared dashboard could not render, and blocked public "who is on
	// the site right now" displays that expose no more than the shared
	// dashboard already does — pathname, browser, OS, country, timestamp.
	r.Handle("GET /api/v1/stats/live", jwtOrShareMW(jwtMW, shareSvc)(liveSvc.Handler()))

	// --- Data export (JWT auth) ---
	// Raw data export is editor+; a viewer should not be able to exfiltrate the
	// full event/session stream or trigger a heavy scan.
	r.Handle("GET /api/v1/export", jwtMW(requireEditor(exportSvc.Handler())))

	// --- Password change (JWT auth) ---
	neutron.Post(r.Group("/api/v1/auth", jwtMW), "/password", changePasswordHandler(authSvc),
		neutron.WithTags("auth"),
		neutron.WithSummary("Change password"),
	)

	// --- Issue management API (JWT auth) ---
	issueGroup := r.Group("/api/v1/issues", jwtMW)
	// Status mutation is editor+; a viewer must not be able to resolve, ignore,
	// or reopen issues (was registered on the JWT-only group with no role gate).
	issueEditor := issueGroup.Group("", requireEditor)
	neutron.Get(issueGroup, "", listIssuesHandler(issueSvc),
		neutron.WithTags("issues"),
		neutron.WithSummary("List issues for a site"),
	)
	neutron.Get(issueGroup, "/{issue_id}", getIssueHandler(issueSvc),
		neutron.WithTags("issues"),
		neutron.WithSummary("Get issue detail"),
	)
	neutron.Post(issueEditor, "/{issue_id}/status", updateIssueStatusHandler(issueSvc),
		neutron.WithTags("issues"),
		neutron.WithSummary("Update issue status"),
	)
	neutron.Get(issueGroup, "/{issue_id}/events", issueEventsHandler(issueSvc, srcmapSvc),
		neutron.WithTags("issues"),
		neutron.WithSummary("List error events for an issue"),
	)
	neutron.Get(issueGroup, "/{issue_id}/session", issueSessionHandler(issueSvc, statsSvc),
		neutron.WithTags("issues"),
		neutron.WithSummary("Get analytics session correlated with an error"),
	)
	neutron.Get(issueGroup, "/search", searchIssuesHandler(searchSvc),
		neutron.WithTags("issues"),
		neutron.WithSummary("Full-text search across error messages"),
	)
	neutron.Get(issueGroup, "/daily", dailyErrorCountsHandler(issueSvc),
		neutron.WithTags("issues"),
		neutron.WithSummary("Daily error counts (zero-filled) for a time window"),
	)

	// --- Issue recovery read (EV1): share token or JWT ---
	// Same narrow posture as the trace RED-metrics read above: this is the
	// one errors read a machine consumer gets - counts and status only,
	// never event payloads (no stacks, no URLs, no user-supplied values),
	// GET-only under jwtOrShareMW so a share token is pinned to its own
	// site. teploy-ship's recovery sweep (EV7) polls exactly this.
	errorsShared := r.Group("/api/v1/errors", jwtOrShareMW(jwtMW, shareSvc))
	neutron.Get(errorsShared, "/issues/{issue_id}/since", issueSinceHandler(issueSvc),
		neutron.WithTags("issues"),
		neutron.WithSummary("Issue event counts since a timestamp, by release (recovery read)"),
	)

	// --- Trace query API (JWT auth) ---
	traceGroup := r.Group("/api/v1/traces", jwtMW)
	// RED metrics accept a share token as well as a JWT — the same credential
	// the stats reads take, GET-only and pinned to its own site.
	//
	// Narrow on purpose: this is the ONE trace read that is pure aggregate
	// (request count, error count, latency percentiles, Apdex per service).
	// Everything else on this group returns trace payloads — waterfalls,
	// span attributes, search results — which can carry request paths, ids
	// and user-supplied values, and must keep needing a session.
	//
	// It is also what makes a machine consumer possible at all: a worker that
	// wants to know whether a deploy moved a service's error rate cannot hold
	// a 30-day sliding user JWT, and the ingest API keys are write-scoped. teploy-ship
	// reads exactly this endpoint to put before/after telemetry on a pull
	// request.
	traceShared := r.Group("/api/v1/traces", jwtOrShareMW(jwtMW, shareSvc))
	neutron.Get(traceShared, "/services", listServicesHandler(traceQuery),
		neutron.WithTags("traces"),
		neutron.WithSummary("List services with RED metrics"),
	)
	neutron.Get(traceGroup, "/services/{service}/operations", listOperationsHandler(traceQuery),
		neutron.WithTags("traces"),
		neutron.WithSummary("List operations for a service"),
	)
	neutron.Get(traceGroup, "/search", searchTracesHandler(traceQuery),
		neutron.WithTags("traces"),
		neutron.WithSummary("Search traces with filters"),
	)
	neutron.Get(traceGroup, "/{trace_id}", getTraceHandler(traceQuery),
		neutron.WithTags("traces"),
		neutron.WithSummary("Get trace waterfall"),
	)
	neutron.Get(traceGroup, "/{trace_id}/errors", traceErrorsHandler(traceQuery),
		neutron.WithTags("traces"),
		neutron.WithSummary("Get errors correlated with a trace"),
	)
	neutron.Get(traceGroup, "/dependencies", serviceDepsHandler(traceQuery),
		neutron.WithTags("traces"),
		neutron.WithSummary("Get service dependency graph"),
	)
	RegisterTraceSearchRoutes(traceGroup, traceQuery)

	// --- Platform API (JWT auth, admin-only for writes) ---
	// AUD-008: the stream-ticket mint sits here (JWT-authed) rather than on
	// the public login group. Any authenticated role may mint; the ticket
	// only ever authorizes its bound route prefix, and that route's own
	// RBAC still applies when the ticket is presented (the middleware
	// restores the role from the ticket claims).
	streamGroup := r.Group("/api/v1/auth", jwtMW)
	neutron.Post(streamGroup, "/stream-ticket", streamTicketHandler(authSvc),
		neutron.WithTags("auth"),
		neutron.WithSummary("Mint a short-lived stream ticket for EventSource/download routes"),
	)
	platformGroup := r.Group("/api/v1/platform", jwtMW)
	platformAdmin := platformGroup.Group("", requireAdmin)
	neutron.Get(platformGroup, "/users", listUsersHandler(userSvc),
		neutron.WithTags("platform"), neutron.WithSummary("List users"))
	neutron.Post(platformAdmin, "/users", createUserHandler(userSvc, authSvc),
		neutron.WithTags("platform"), neutron.WithSummary("Create/invite user"))
	neutron.Post(platformAdmin, "/users/{user_id}/role", updateUserRoleHandler(userSvc),
		neutron.WithTags("platform"), neutron.WithSummary("Update user role"))
	neutron.Post(platformAdmin, "/users/{user_id}/revoke-sessions", revokeSessionsHandler(authSvc),
		neutron.WithTags("platform"), neutron.WithSummary("Revoke all sessions for a user (local or SSO)"))
	neutron.Get(platformGroup, "/alerts/rules", listAlertRulesHandler(alertSvc),
		neutron.WithTags("platform"), neutron.WithSummary("List alert rules"))
	neutron.Post(platformAdmin, "/alerts/rules", createAlertRuleHandler(alertSvc),
		neutron.WithTags("platform"), neutron.WithSummary("Create alert rule"))
	neutron.Post(platformAdmin, "/alerts/rules/{rule_id}/silence", silenceAlertRuleHandler(alertSvc),
		neutron.WithTags("alerts"), neutron.WithSummary("Silence an alert rule for a duration"))
	neutron.Delete(platformAdmin, "/alerts/rules/{rule_id}", deleteAlertRuleHandler(alertSvc),
		neutron.WithTags("platform"), neutron.WithSummary("Delete alert rule"))
	neutron.Get(platformGroup, "/alerts/history", alertHistoryHandler(alertSvc),
		neutron.WithTags("platform"), neutron.WithSummary("Alert history"))
	neutron.Get(platformGroup, "/webhooks", listWebhooksHandler(webhookSvc),
		neutron.WithTags("platform"), neutron.WithSummary("List webhooks"))
	neutron.Post(platformAdmin, "/webhooks", createWebhookHandler(webhookSvc),
		neutron.WithTags("platform"), neutron.WithSummary("Create webhook"))
	neutron.Delete(platformAdmin, "/webhooks/{webhook_id}", deleteWebhookHandler(webhookSvc),
		neutron.WithTags("platform"), neutron.WithSummary("Delete webhook"))

	// --- Share link management API (JWT auth; editor+ for writes) ---
	shareGroup := r.Group("/api/v1", jwtMW)
	shareEditor := shareGroup.Group("", requireEditor)
	neutron.Post(shareEditor, "/sites/{site_id}/share", createShareHandler(shareSvc, siteSvc),
		neutron.WithTags("share"),
		neutron.WithSummary("Create a share link for a site"),
	)
	neutron.Get(shareGroup, "/sites/{site_id}/share", listShareHandler(shareSvc),
		neutron.WithTags("share"),
		neutron.WithSummary("List share links for a site"),
	)
	neutron.Delete(shareEditor, "/sites/{site_id}/share/{id}", revokeShareByIDHandler(shareSvc),
		neutron.WithTags("share"),
		neutron.WithSummary("Revoke a share link by its non-secret ID"),
	)
	// Legacy raw-token route, retained for existing API clients.
	neutron.Delete(shareEditor, "/share/{token}", revokeShareHandler(shareSvc),
		neutron.WithTags("share"),
		neutron.WithSummary("Revoke a share link"),
	)

	// --- Site management API (JWT auth; admin-only for sites/keys writes) ---
	siteGroup := r.Group("/api/v1", jwtMW)
	siteAdmin := siteGroup.Group("", requireAdmin)
	neutron.Get(siteGroup, "/sites", listSitesHandler(siteSvc),
		neutron.WithTags("sites"),
		neutron.WithSummary("List all sites"),
	)
	neutron.Post(siteAdmin, "/sites", createSiteHandler(siteSvc),
		neutron.WithTags("sites"),
		neutron.WithSummary("Create a new site"),
	)
	neutron.Delete(siteAdmin, "/sites/{site_id}", deleteSiteHandler(siteSvc, authSvc),
		neutron.WithTags("sites"),
		neutron.WithSummary("Delete a site"),
	)
	neutron.Put(siteAdmin, "/sites/{site_id}/privacy", setSitePrivacyHandler(siteSvc),
		neutron.WithTags("sites"),
		neutron.WithSummary("Set per-site raw distinct_id privacy opt-out"),
	)
	neutron.Post(siteAdmin, "/sites/{site_id}/keys", createAPIKeyHandler(authSvc),
		neutron.WithTags("sites"),
		neutron.WithSummary("Generate API key for a site"),
	)
	// Admin-only: API keys are secrets; a viewer/editor must not enumerate them.
	neutron.Get(siteAdmin, "/sites/{site_id}/keys", listAPIKeysHandler(authSvc),
		neutron.WithTags("sites"),
		neutron.WithSummary("List API keys for a site"),
	)
	neutron.Delete(siteAdmin, "/keys/{key_id}", revokeAPIKeyHandler(authSvc),
		neutron.WithTags("sites"),
		neutron.WithSummary("Revoke an API key"),
	)
	neutron.Put(siteAdmin, "/sites/{site_id}/ratelimit", setSiteRatelimitHandler(siteSvc, rateLimiter),
		neutron.WithTags("sites"),
		neutron.WithSummary("Set events-per-second cap for a site"),
	)

	// --- Feedback (public, no auth for user submissions) ---
	// R41 (round 4): a body cap alone is not an abuse boundary. Public
	// submissions are site-existence-checked (fail closed on a store error —
	// an invented site must not produce rows) and rate-limited per client IP
	// AND per site, so one client cannot flood and many clients cannot
	// combine to flood a single site.
	publicWriteLimiter := ingest.NewRateLimiter(10, time.Minute, 20)
	r.Handle("POST /api/v1/feedback", ipRateLimitMW(publicWriteLimiter)(feedbackSubmitHandler(feedbackSvc, siteSvc, publicWriteLimiter)))

	// --- Integrations (JWT auth; admin-only writes) ---
	intGroup := r.Group("/api/v1/integrations", jwtMW)
	intAdmin := intGroup.Group("", requireAdmin)
	neutron.Get(intGroup, "", listIntegrationsHandler(integrationSvc),
		neutron.WithTags("integrations"), neutron.WithSummary("List integrations"))
	neutron.Post(intAdmin, "", createIntegrationHandler(integrationSvc),
		neutron.WithTags("integrations"), neutron.WithSummary("Create integration"))
	neutron.Post(intAdmin, "/{integration_id}/test", testIntegrationHandler(integrationSvc),
		neutron.WithTags("integrations"), neutron.WithSummary("Deliver a test payload"))
	neutron.Get(intGroup, "/{integration_id}/deliveries", listDeliveriesHandler(integrationSvc),
		neutron.WithTags("integrations"), neutron.WithSummary("List recent delivery attempts"))
	neutron.Post(intAdmin, "/deliveries/{delivery_id}/replay", replayDeliveryHandler(integrationSvc),
		neutron.WithTags("integrations"), neutron.WithSummary("Replay a prior delivery"))
	neutron.Delete(intAdmin, "/{integration_id}", deleteIntegrationHandler(integrationSvc),
		neutron.WithTags("integrations"), neutron.WithSummary("Delete integration"))

	// --- Saved views (JWT auth; editor+ for writes) ---
	viewGroup := r.Group("/api/v1/views", jwtMW)
	viewEditor := viewGroup.Group("", requireEditor)
	neutron.Get(viewGroup, "", listViewsHandler(viewSvc),
		neutron.WithTags("views"), neutron.WithSummary("List saved views"))
	neutron.Post(viewEditor, "", createViewHandler(viewSvc),
		neutron.WithTags("views"), neutron.WithSummary("Create saved view"))
	neutron.Delete(viewEditor, "/{view_id}", deleteViewHandler(viewSvc),
		neutron.WithTags("views"), neutron.WithSummary("Delete saved view"))

	// --- Feedback list (JWT auth) ---
	neutron.Get(r.Group("/api/v1/feedback", jwtMW), "/list", listFeedbackHandler(feedbackSvc),
		neutron.WithTags("feedback"), neutron.WithSummary("List user feedback"))

	// --- Reports (JWT auth; editor+ for writes) ---
	reportGroup := r.Group("/api/v1/reports", jwtMW)
	reportEditor := reportGroup.Group("", requireEditor)
	neutron.Get(reportGroup, "", listReportsHandler(reportSvc),
		neutron.WithTags("reports"), neutron.WithSummary("List report schedules"))
	neutron.Post(reportEditor, "", createReportHandler(reportSvc),
		neutron.WithTags("reports"), neutron.WithSummary("Create report schedule"))
	neutron.Delete(reportEditor, "/{schedule_id}", deleteReportHandler(reportSvc),
		neutron.WithTags("reports"), neutron.WithSummary("Delete report schedule"))

	// --- Groups (JWT auth; admin-only writes) ---
	grpGroup := r.Group("/api/v1/groups", jwtMW)
	grpAdmin := grpGroup.Group("", requireAdmin)
	neutron.Get(grpGroup, "", listGroupsHandler(groupSvc),
		neutron.WithTags("groups"), neutron.WithSummary("List groups"))
	neutron.Post(grpAdmin, "", createGroupHandler(groupSvc),
		neutron.WithTags("groups"), neutron.WithSummary("Create group"))
	neutron.Post(grpAdmin, "/{group_id}/members", addGroupMemberHandler(groupSvc),
		neutron.WithTags("groups"), neutron.WithSummary("Add member to group"))
	neutron.Get(grpGroup, "/metrics", groupMetricsHandler(groupSvc),
		neutron.WithTags("groups"), neutron.WithSummary("Group member + event counts"))

	// --- SSO (public endpoints) ---
	r.HandleFunc("GET /api/v1/sso/metadata", ssoMetadataHandler(ssoSvc, cfg.PublicURL))
	r.HandleFunc("POST /api/v1/sso/callback", ssoSvc.SAMLCallbackHandler())
	// Admin-only: SSO configs include IdP certificates/metadata; writes are
	// admin-only, so reads are too.
	neutron.Get(r.Group("/api/v1/sso", jwtMW, requireAdmin), "/configs", listSSOHandler(ssoSvc),
		neutron.WithTags("sso"), neutron.WithSummary("List SSO configs"))
	neutron.Post(r.Group("/api/v1/sso", jwtMW, requireAdmin), "/configs", createSSOHandler(ssoSvc),
		neutron.WithTags("sso"), neutron.WithSummary("Create SSO config"))

	// --- LLM observability (API key auth for ingest, JWT for queries) ---
	// This was previously a raw r.HandleFunc with NO auth middleware at all —
	// despite the comment, anyone on the internet could POST arbitrary
	// usage/cost data into any site_id (it even defaulted to the literal
	// "default" site when none was given). llmIngestHandler (below) already
	// existed, correctly resolving site_id from the validated API key like
	// every other ingest route, but was never wired in — dead code shadowed
	// by this insecure duplicate. Route through ingestGroup instead.
	neutron.Post(ingestGroup, "/llm/ingest", llmIngestHandler(llmSvc),
		neutron.WithTags("llm"), neutron.WithSummary("Ingest LLM call record"))
	llmGroup := r.Group("/api/v1/llm", jwtMW)
	neutron.Get(llmGroup, "/stats", llmStatsHandler(llmSvc),
		neutron.WithTags("llm"), neutron.WithSummary("LLM usage stats"))
	neutron.Get(llmGroup, "/models", llmModelsHandler(llmSvc),
		neutron.WithTags("llm"), neutron.WithSummary("LLM model breakdown"))
	neutron.Get(llmGroup, "/traces", llmTracesHandler(llmSvc),
		neutron.WithTags("llm"), neutron.WithSummary("Recent LLM traces"))
	// O14: the versioned model/cost catalog (admin maintains; estimation
	// reads it at ingest).
	llmAdmin := llmGroup.Group("", requireAdmin)
	neutron.Get(llmAdmin, "/prices", llmPricesListHandler(llmSvc),
		neutron.WithTags("llm"), neutron.WithSummary("List effective model prices"))
	neutron.Post(llmAdmin, "/prices", llmPricesSetHandler(llmSvc),
		neutron.WithTags("llm"), neutron.WithSummary("Set a model price (versioned by valid_from)"))

	// --- Infrastructure monitoring (API-key agent reports, JWT for queries) ---
	// OBS-014: this was keyless — it validated that the caller-supplied
	// site_id existed, but not that the caller was entitled to report for it.
	// Anyone who knew or guessed a valid site_id could inject fake host
	// metrics for it. The README already documented this route under
	// "Ingestion (API key auth via X-API-Key header)" alongside every other
	// ingest endpoint; the implementation just never actually required one.
	// apiKeyMW resolves site_id from the validated key (never from the
	// request body) exactly like the analytics/OTLP ingest routes do.
	r.Handle("POST /api/v1/infra/report", ingestDeadline(preAuth(apiKeyMW(rateLimiter.Middleware(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Audit F22: this route is registered on the root router, so it does
		// not inherit the ingest group's 2 MiB BodyLimit — bound it here,
		// before decoding, or an oversized body is fully buffered first.
		req.Body = http.MaxBytesReader(w, req.Body, 2<<20)
		var input infra.MetricInput
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"ok":false,"error":"invalid JSON body"}`))
			return
		}
		input.SiteID = ingest.SiteIDFromContext(req.Context())
		if len(input.Hostname) > 253 {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"ok":false,"error":"field too long"}`))
			return
		}
		if err := infraSvc.Report(req.Context(), input); err != nil {
			// Was HTTP 200 {"ok":false}: the agent treated a backend failure as
			// delivered and never retried. Return 5xx so it does.
			logger.Error("infra report failed", "site", input.SiteID, "err", err)
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"ok":false,"error":"report failed"}`))
			return
		}
		fmt.Fprintf(w, `{"ok":true}`)
	}))))))
	infraGroup := r.Group("/api/v1/infra", jwtMW)
	neutron.Get(infraGroup, "/hosts", infraHostsHandler(infraSvc),
		neutron.WithTags("infra"), neutron.WithSummary("List monitored hosts"))
	neutron.Get(infraGroup, "/hosts/{hostname}/history", infraHistoryHandler(infraSvc),
		neutron.WithTags("infra"), neutron.WithSummary("Host metric history"))

	// --- Log pipelines (JWT auth; admin-only writes) ---
	pipeGroup := r.Group("/api/v1/log-pipelines", jwtMW)
	pipeAdmin := pipeGroup.Group("", requireAdmin)
	neutron.Get(pipeGroup, "", listPipelinesHandler(pipelineSvc),
		neutron.WithTags("logs"), neutron.WithSummary("List log pipelines"))
	neutron.Post(pipeAdmin, "", createPipelineHandler(pipelineSvc),
		neutron.WithTags("logs"), neutron.WithSummary("Create log pipeline"))

	// --- OTLP standard endpoint (compatible with all OTLP HTTP exporters) ---
	// Authenticated like every other ingest path: the API-key middleware
	// resolves site_id into the request context, so a client cannot inject
	// spans for another tenant via the X-Observe-Site header. Standard OTLP
	// exporters supply the key via OTEL_EXPORTER_OTLP_HEADERS=X-API-Key=...
	// otlpChain applies the same protections the /api/v1 ingest group gets:
	// API-key auth (which resolves site_id, so the limiter can key on it),
	// then the per-site/per-IP rate limiter, then a body cap. These three
	// routes are registered on the root router rather than in ingestGroup —
	// standard OTLP exporters require the exact /v1/<signal> path — and so
	// previously inherited none of the group's middleware.
	otlpChain := func(h http.Handler) http.Handler {
		return ingestDeadline(preAuth(apiKeyMW(rateLimiter.Middleware(boundedRequestBody(otlpMaxBodyBytes)(h)))))
	}
	otlpHandler := tracing.NewOTLPHandler(traceIngest)
	r.Handle("POST /v1/traces", otlpChain(otlpHandler))
	// The third OTLP signal. Without it an SDK or Collector exporting all three
	// got a 405 on logs and dropped them. Records land in the same store as
	// /api/v1/logs, so pipelines, search and the UI need no extra wiring.
	r.Handle("POST /v1/logs", otlpChain(logs.NewOTLPLogsHandler(logSvc)))

	// --- SQL Explorer (JWT + editor role; query tables stays read-only) ---
	// Admin-only: the raw SQL explorer can read any table, including
	// secret-bearing ones (instance_settings, share_links.token,
	// sites.session_salt, webhooks.secret, api_keys.key_hash). An editor must
	// not be able to exfiltrate those, and /query/tables previously had no role
	// gate at all.
	r.Handle("POST /api/v1/query", jwtMW(requireAdmin(explorerQueryHandler(explorerSvc))))
	r.Handle("POST /api/v1/query/explain", jwtMW(requireAdmin(explorerExplainHandler(explorerSvc))))
	r.Handle("GET /api/v1/query/tables", jwtMW(requireAdmin(explorerTablesHandler(explorerSvc))))

	// --- AI query assistant (admin reads/writes config; editor+ may ask) ---
	r.Handle("GET /api/v1/ai/config", jwtMW(requireAdmin(aiConfigGetHandler(aiSvc))))
	r.Handle("PUT /api/v1/ai/config", jwtMW(requireAdmin(aiConfigPutHandler(aiSvc))))
	r.Handle("POST /api/v1/ai/query", jwtMW(requireEditor(aiQueryHandler(aiSvc, aiSchema, llmSvc))))

	// --- MCP server (bearer token, NOT the dashboard session) ---
	//
	// /api/mcp is deliberately outside /api/v1: it authenticates with its own
	// token store rather than a JWT, so it must not sit behind the JWT
	// middleware, and it audits per tool call rather than per HTTP request
	// (the /api/v1 audit middleware would record "mcp.create" with no actor).
	//
	// The tools reach analytics AGGREGATES ONLY — see internal/mcp/allowlist.go.
	// That boundary is enforced server-side in one function that both
	// observe_query and observe_ask's generated SQL pass through; it is not a
	// prompt, a convention, or a filter applied to results.
	mcpStore := mcp.NewTokenStore(db)
	mcpBack := &mcpBackend{
		explorer:  explorerSvc,
		ai:        aiSvc,
		incidents: incidentSvc,
		stats:     statsSvc,
		flags:     flagSvc,
	}
	mcpHandler := mcp.NewHandler(mcpStore, mcp.Tools(mcpBack), version, auditSvc).
		WithClientIP(func(r *http.Request) string { return ingest.ClientIPFromContext(r.Context()) })
	// Registered per method, not as a bare path: a methodless pattern conflicts
	// with the SPA's `GET /` under Go 1.22 routing ("matches fewer methods but
	// has a more general path") and panics at startup. GET is registered so the
	// handler can answer 405 rather than letting the SPA serve HTML to an MCP
	// client that guessed the verb.
	r.Handle("POST /api/mcp", boundedRequestBody(64<<10)(mcpHandler))
	r.Handle("GET /api/mcp", mcpHandler)
	// Minting and revoking a credential is admin work (RBAC contract rule 1).
	// These live under /api/v1 so the audit middleware records the mutations.
	r.Handle("GET /api/v1/mcp/tokens", jwtMW(requireAdmin(mcpTokensListHandler(mcpStore))))
	r.Handle("POST /api/v1/mcp/tokens", jwtMW(requireAdmin(mcpTokensCreateHandler(mcpStore))))
	r.Handle("DELETE /api/v1/mcp/tokens/{token_id}", jwtMW(requireAdmin(mcpTokensRevokeHandler(mcpStore))))

	// --- Service tokens (machine provisioning; see docs/service-tokens.md) ---
	// Minting and revoking is admin work. The token-authenticated surface has
	// its own namespace rather than a new credential on existing routes, so a
	// route added later can never accept a service token by omission.
	svcStore := svctoken.NewStore(db)
	r.Handle("GET /api/v1/service-tokens", jwtMW(requireAdmin(serviceTokensListHandler(svcStore))))
	r.Handle("POST /api/v1/service-tokens", jwtMW(requireAdmin(boundedRequestBody(64<<10)(serviceTokensCreateHandler(svcStore)))))
	r.Handle("DELETE /api/v1/service-tokens/{token_id}", jwtMW(requireAdmin(serviceTokensRevokeHandler(svcStore))))
	(&serviceAPI{
		tokens: svcStore, sites: siteSvc, keys: authSvc, shares: shareSvc,
		webhooks: webhookSvc, alerts: alertSvc, incidents: incidentSvc, audit: auditSvc,
		limit: ipRateLimitMW(ingest.NewRateLimiter(300, time.Minute, 600)),
	}).register(r)
	r.Handle("POST /api/v1/sites/{site_id}/adopt", jwtMW(requireAdmin(boundedRequestBody(64<<10)(adoptSiteHandler(siteSvc, auditSvc)))))

	// --- Discovery (unauthenticated; carries no secrets) ---
	r.HandleFunc("GET /.well-known/teploy.json", discoveryHandler(newDiscovery(cfg, instanceID)))

	// --- Scheduled SQL exports (admin only: writes data externally) ---
	r.Handle("GET /api/v1/exports/scheduled", jwtMW(requireAdmin(exportsListHandler(scheduledExportSvc))))
	r.Handle("POST /api/v1/exports/scheduled", jwtMW(requireAdmin(exportsCreateHandler(scheduledExportSvc))))
	r.Handle("DELETE /api/v1/exports/scheduled/{export_id}", jwtMW(requireAdmin(exportsDeleteHandler(scheduledExportSvc))))
	r.Handle("POST /api/v1/exports/scheduled/{export_id}/run", jwtMW(requireAdmin(exportsRunNowHandler(scheduledExportSvc))))
	r.Handle("GET /api/v1/exports/scheduled/{export_id}/runs", jwtMW(requireAdmin(exportsRunsHandler(scheduledExportSvc))))

	// --- Incidents (admin+editor may create/close/ack; all roles may read) ---
	r.Handle("GET /api/v1/incidents", jwtMW(incidentsListHandler(incidentSvc)))
	r.Handle("POST /api/v1/incidents", jwtMW(requireEditor(incidentsCreateHandler(incidentSvc))))
	r.Handle("POST /api/v1/incidents/{incident_id}/close", jwtMW(requireEditor(incidentsCloseHandler(incidentSvc, authSvc))))
	// O10: incident acknowledgment + the append-only timeline (opened /
	// recovered / notified / suppressed / ack / closed), and maintenance windows
	// (delivery suppression only - evaluation keeps recording).
	r.Handle("POST /api/v1/incidents/{incident_id}/ack", jwtMW(requireEditor(boundedRequestBody(64<<10)(incidentsAckHandler(incidentSvc, authSvc, auditSvc)))))
	r.Handle("GET /api/v1/incidents/{incident_id}/timeline", jwtMW(incidentsTimelineHandler(incidentSvc)))
	r.Handle("GET /api/v1/maintenance-windows", jwtMW(maintenanceListHandler(maintenanceSvc)))
	r.Handle("POST /api/v1/maintenance-windows", jwtMW(requireEditor(maintenanceCreateHandler(maintenanceSvc, authSvc))))
	r.Handle("DELETE /api/v1/maintenance-windows/{window_id}", jwtMW(requireEditor(maintenanceDeleteHandler(maintenanceSvc))))

	// --- Audit log (admin-only reads — the trail can expose secrets/PII;
	// editor+ writes so trusted producers CLI/dash/Ship can emit events) ---
	r.Handle("GET /api/v1/audit", jwtMW(requireAdmin(auditListHandler(auditSvc))))
	r.Handle("POST /api/v1/audit", jwtMW(requireEditor(auditRecordHandler(auditSvc))))
	// Tamper-evidence: walk the hash chain and report whether it's intact.
	r.Handle("GET /api/v1/audit/verify", jwtMW(requireAdmin(auditVerifyHandler(auditSvc))))
	// O14: on-demand checkpoint digest - the externally storable anchor
	// that makes tail truncation detectable. GET returns the latest.
	r.Handle("POST /api/v1/audit/checkpoint", jwtMW(requireAdmin(auditCheckpointHandler(auditSvc))))
	r.Handle("GET /api/v1/audit/checkpoint", jwtMW(requireAdmin(auditLatestCheckpointHandler(auditSvc))))
	// Compliance control-status report (the evidence-layer surface).
	r.Handle("GET /api/v1/compliance", jwtMW(requireAdmin(complianceHandler(auditSvc, true, cfg.DemoMode, string(auditKeyring.Status)))))

	// --- Feature flags (JWT auth + public evaluate; editor+ writes) ---
	flagGroup := r.Group("/api/v1/flags", jwtMW)
	flagEditor := flagGroup.Group("", requireEditor)
	neutron.Get(flagGroup, "", listFlagsHandler(flagSvc),
		neutron.WithTags("flags"), neutron.WithSummary("List feature flags"))
	neutron.Post(flagEditor, "", createFlagHandler(flagSvc),
		neutron.WithTags("flags"), neutron.WithSummary("Create feature flag"))
	neutron.Post(flagEditor, "/{flag_id}/toggle", toggleFlagHandler(flagSvc),
		neutron.WithTags("flags"), neutron.WithSummary("Toggle feature flag"))
	neutron.Get(flagGroup, "/{flag_id}/history", flagHistoryHandler(flagSvc),
		neutron.WithTags("flags"), neutron.WithSummary("Flag change log"))
	// Public evaluate endpoint (no JWT, uses API key or site_id)
	// Public flag SDK endpoint: generous per-site/IP cap (60/min) for the
	// browser evaluation path.
	flagEvalLimiter := ingest.NewRateLimiter(60, time.Minute, 120)
	r.HandleFunc("POST /api/v1/flags/evaluate", flagEvaluateHandler(flagSvc, flagEvalLimiter, keyGuard.ValidateAPIKey))
	r.Handle("GET /api/v1/flags/config", preAuth(flagConfigRoute(apiKeyMW, rateLimiter.Middleware, flagSvc)))

	// --- Experiments (JWT auth; editor+ writes) ---
	expGroup := r.Group("/api/v1/experiments", jwtMW)
	expEditor := expGroup.Group("", requireEditor)
	neutron.Get(expGroup, "", listExperimentsHandler(experimentSvc),
		neutron.WithTags("experiments"), neutron.WithSummary("List experiments"))
	neutron.Post(expEditor, "", createExperimentHandler(experimentSvc),
		neutron.WithTags("experiments"), neutron.WithSummary("Create experiment"))
	neutron.Post(expEditor, "/{experiment_id}/start", startExperimentHandler(experimentSvc),
		neutron.WithTags("experiments"), neutron.WithSummary("Start experiment"))
	neutron.Post(expEditor, "/{experiment_id}/stop", stopExperimentHandler(experimentSvc),
		neutron.WithTags("experiments"), neutron.WithSummary("Stop experiment"))
	neutron.Get(expGroup, "/{experiment_id}/results", experimentResultsHandler(experimentSvc),
		neutron.WithTags("experiments"), neutron.WithSummary("Get experiment results"))
	neutron.Get(expGroup, "/sample-size", experimentSampleSizeHandler(),
		neutron.WithTags("experiments"), neutron.WithSummary("MDE-based per-arm sample size recommendation (O09 design-time)"))

	// --- Surveys (JWT auth + public endpoints; editor+ writes) ---
	surveyGroup := r.Group("/api/v1/surveys", jwtMW)
	surveyEditor := surveyGroup.Group("", requireEditor)
	neutron.Get(surveyGroup, "", listSurveysHandler(surveySvc),
		neutron.WithTags("surveys"), neutron.WithSummary("List surveys"))
	neutron.Post(surveyEditor, "", createSurveyHandler(surveySvc),
		neutron.WithTags("surveys"), neutron.WithSummary("Create survey"))
	neutron.Post(surveyEditor, "/{survey_id}/activate", activateSurveyHandler(surveySvc),
		neutron.WithTags("surveys"), neutron.WithSummary("Activate survey"))
	neutron.Post(surveyEditor, "/{survey_id}/close", closeSurveyHandler(surveySvc),
		neutron.WithTags("surveys"), neutron.WithSummary("Close survey (stops exposure and response recording)"))
	neutron.Get(surveyGroup, "/{survey_id}/responses", surveyResponsesHandler(surveySvc),
		neutron.WithTags("surveys"), neutron.WithSummary("List survey responses"))
	neutron.Get(surveyGroup, "/{survey_id}/stats", surveyStatsHandler(surveySvc),
		neutron.WithTags("surveys"), neutron.WithSummary("Survey exposure/response stats"))
	// Public: get active surveys, record exposure, submit response, and the
	// widget script (surveys_routes.go).
	registerSurveyPublicRoutes(r, surveySvc)

	// --- Release health (JWT auth) ---
	releaseHealthSvc := obserrors.NewReleaseHealthService(db)
	releaseGroup := r.Group("/api/v1/releases", jwtMW)
	neutron.Get(releaseGroup, "", releaseHealthHandler(issueSvc),
		neutron.WithTags("releases"), neutron.WithSummary("Release error counts"))
	neutron.Get(releaseGroup, "/health", releaseHealthV2Handler(releaseHealthSvc),
		neutron.WithTags("releases"), neutron.WithSummary("Crash-free + adoption + error rate per release"))
	neutron.Get(releaseGroup, "/sparkline", releaseSparklineHandler(releaseHealthSvc),
		neutron.WithTags("releases"), neutron.WithSummary("Daily crash-free % series for one release"))

	// --- Log ingestion (API key auth) ---
	neutron.Post(ingestGroup, "/logs", logIngestHandler(logSvc),
		neutron.WithTags("logs"), neutron.WithSummary("Ingest log entry"))
	neutron.Post(ingestGroup, "/logs/batch", logIngestBatchHandler(logSvc),
		neutron.WithTags("logs"), neutron.WithSummary("Ingest batch of log entries"))

	// --- Replay ingestion (API key auth) ---
	neutron.Post(ingestGroup, "/replays", replayIngestHandler(replaySvc),
		neutron.WithTags("replays"), neutron.WithSummary("Ingest session replay events"))

	// --- API docs (Swagger UI) ---
	r.Handle("GET /api/docs", neutron.SwaggerUI(app.OpenAPI()))
	r.Handle("GET /api/docs/", neutron.SwaggerUI(app.OpenAPI()))

	// --- Self-observability (/meta) ---
	// Admin-only: the meta snapshot exposes build version + operational internals.
	metaGroup := r.Group("/api/v1", jwtMW, requireAdmin)
	neutron.Get(metaGroup, "/meta", func(ctx context.Context, _ neutron.Empty) (meta.Snapshot, error) {
		return metaSvc.Snapshot(ctx)
	}, neutron.WithTags("meta"), neutron.WithSummary("Observe self-observability snapshot"))

	// --- First-run setup wizard (public, no auth) ---
	// GET returns {"needs_setup":bool}. POST creates the first admin and returns
	// a JWT so the browser is immediately logged in. Both consult the install's
	// bootstrap state, not just whether an account row exists, so they go inert
	// once the install has been set up — and stay inert if the rows are later
	// lost. A set-up install with no account is locked instead; see
	// auth.AuthService.ReconcileBootstrap for the recovery.
	r.HandleFunc("GET /api/v1/auth/setup", setupStatusHandler(authSvc))
	r.HandleFunc("POST /api/v1/auth/setup", setupCreateHandler(authSvc))

	// --- Sign-in methods + OIDC SSO (public, no auth) ---
	// The login page reads /auth/methods to decide whether to show the SSO
	// button. When OIDC is configured, /auth/oidc/login starts the flow and
	// /auth/oidc/callback completes it (minting an Observe JWT).
	r.HandleFunc("GET /api/v1/auth/methods", authMethodsHandler(oidcAuth))
	if oidcAuth.Enabled() {
		// Same per-IP budget as password login (10/min) — SSO is still an auth
		// entry point and was previously unthrottled, letting an attacker spam
		// /oidc/login to grow the in-flight flow map or hammer the IdP.
		r.Handle("GET /api/v1/auth/oidc/login", ipRateLimitMW(loginLimiter)(http.HandlerFunc(oidcAuth.HandleLogin)))
		r.Handle("GET /api/v1/auth/oidc/callback", ipRateLimitMW(loginLimiter)(http.HandlerFunc(oidcAuth.HandleCallback)))
	}

	// --- Public config (UI reads this to know about demo mode, etc.) ---
	r.HandleFunc("GET /api/v1/config", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"demo_mode": cfg.DemoMode,
			"nav":       teployNav("observe"),
			// The dashboard may be reached on a private address while browsers
			// must load the tracker from the public ingest host, so install
			// snippets are built from this rather than the dashboard origin.
			"public_url": cfg.PublicURL,
		})
	})

	// --- Source maps (API key OR JWT editor+ auth) ---
	// Editor+ via JWT: uploading a source map is a write; a viewer must not
	// poison it. ALSO accepts the site-scoped ingest API key so CI can
	// upload build-time sourcemaps without storing interactive user
	// credentials — Observe has no separate scoped-token mechanism for
	// non-interactive writes yet (Sentry/Datadog use a dedicated Auth Token
	// for this; deferred, see _internal/DEFERRED_scoped_auth_tokens.md).
	// site_id is resolved from the validated key when one is used, never
	// trusted from the client-supplied form field — same rule as every
	// other ingest endpoint.
	r.Handle("POST /api/v1/sourcemaps/upload",
		apiKeyOrEditorJWT(authSvc, cfg.SiteID, jwtMW, requireEditor)(srcmapUploadHandler(srcmapSvc)))

	// --- Log query API (JWT auth) ---
	logGroup := r.Group("/api/v1/logs", jwtMW)
	neutron.Get(logGroup, "/search", logSearchHandler(logSvc),
		neutron.WithTags("logs"), neutron.WithSummary("Search logs"))
	neutron.Get(logGroup, "/stats", logStatsHandler(logSvc),
		neutron.WithTags("logs"), neutron.WithSummary("Log counts per level"))
	neutron.Get(logGroup, "/histogram", logHistogramHandler(logSvc),
		neutron.WithTags("logs"), neutron.WithSummary("Log volume histogram by level"))
	r.Handle("GET /api/v1/logs/stream", jwtMW(logStreamHandler(logSvc, authSvc)))

	// --- Goals API (JWT auth; editor+ writes) ---
	goalGroup := r.Group("/api/v1/goals", jwtMW)
	goalEditor := goalGroup.Group("", requireEditor)
	neutron.Get(goalGroup, "", listGoalsHandler(statsSvc),
		neutron.WithTags("goals"), neutron.WithSummary("List goals with conversions"))
	neutron.Post(goalEditor, "", createGoalHandler(statsSvc),
		neutron.WithTags("goals"), neutron.WithSummary("Create goal"))
	neutron.Put(goalEditor, "/{goal_id}", updateGoalHandler(statsSvc),
		neutron.WithTags("goals"), neutron.WithSummary("Update a goal, including its conversion value"))
	neutron.Delete(goalEditor, "/{goal_id}", deleteGoalHandler(statsSvc),
		neutron.WithTags("goals"), neutron.WithSummary("Delete goal"))

	// --- Uptime monitors (JWT auth; admin-only writes) ---
	uptimeGroup := r.Group("/api/v1/monitors", jwtMW)
	uptimeAdmin := uptimeGroup.Group("", requireAdmin)
	neutron.Get(uptimeGroup, "", listMonitorsHandler(uptimeSvc),
		neutron.WithTags("monitors"), neutron.WithSummary("List uptime monitors"))
	neutron.Post(uptimeAdmin, "", createMonitorHandler(uptimeSvc),
		neutron.WithTags("monitors"), neutron.WithSummary("Create uptime monitor"))
	neutron.Get(uptimeGroup, "/{monitor_id}/results", monitorResultsHandler(uptimeSvc),
		neutron.WithTags("monitors"), neutron.WithSummary("Get monitor results"))
	neutron.Delete(uptimeAdmin, "/{monitor_id}", deleteMonitorHandler(uptimeSvc),
		neutron.WithTags("monitors"), neutron.WithSummary("Delete (disable) uptime monitor"))

	// --- Cron monitors (JWT auth + public checkin; editor+ writes) ---
	cronGroup := r.Group("/api/v1/crons", jwtMW)
	cronEditor := cronGroup.Group("", requireEditor)
	neutron.Get(cronGroup, "", listCronsHandler(cronSvc),
		neutron.WithTags("crons"), neutron.WithSummary("List cron monitors"))
	neutron.Post(cronEditor, "", createCronHandler(cronSvc),
		neutron.WithTags("crons"), neutron.WithSummary("Create cron monitor"))
	neutron.Delete(cronEditor, "/{cron_id}", deleteCronHandler(cronSvc),
		neutron.WithTags("crons"), neutron.WithSummary("Delete (disable) cron monitor"))
	// Public checkin (no auth). Preferred form is an opaque per-cron ping token
	// (returned at creation): possession of the token authorizes the heartbeat.
	r.Handle("POST /api/v1/checkin/token/{ping_token}", ingestDeadline(cronCheckinByTokenHandler(cronSvc)))
	r.Handle("GET /api/v1/checkin/token/{ping_token}", ingestDeadline(cronCheckinByTokenHandler(cronSvc)))
	// R05 (round 4): the legacy guessable (site_id, slug) check-in routes are
	// RETIRED — they recorded heartbeats for tokenized monitors without the
	// token, so the token route never carried the authorization boundary its
	// comments claimed. Existing clients must switch to the token URL
	// returned at creation; the service layer additionally refuses slug
	// check-ins for any monitor that has a ping token.
	r.HandleFunc("POST /api/v1/checkin/{site_id}/{slug}", retiredCronCheckinHandler)
	r.HandleFunc("GET /api/v1/checkin/{site_id}/{slug}", retiredCronCheckinHandler)
	r.HandleFunc("POST /api/v1/checkin/{slug}", retiredCronCheckinHandler)
	r.HandleFunc("GET /api/v1/checkin/{slug}", retiredCronCheckinHandler)

	// --- Dashboards (JWT auth; editor+ writes) ---
	dashGroup := r.Group("/api/v1/dashboards", jwtMW)
	dashEditor := dashGroup.Group("", requireEditor)
	neutron.Get(dashGroup, "", listDashboardsHandler(dashSvc),
		neutron.WithTags("dashboards"), neutron.WithSummary("List dashboards"))
	neutron.Post(dashEditor, "", createDashboardHandler(dashSvc),
		neutron.WithTags("dashboards"), neutron.WithSummary("Create dashboard"))
	neutron.Get(dashGroup, "/{dashboard_id}", getDashboardHandler(dashSvc),
		neutron.WithTags("dashboards"), neutron.WithSummary("Get dashboard with panels"))
	neutron.Post(dashEditor, "/{dashboard_id}/panels", addPanelHandler(dashSvc),
		neutron.WithTags("dashboards"), neutron.WithSummary("Add panel to dashboard"))
	neutron.Delete(dashEditor, "/{dashboard_id}", deleteDashboardHandler(dashSvc),
		neutron.WithTags("dashboards"), neutron.WithSummary("Delete dashboard"))
	neutron.Post(dashEditor, "/{dashboard_id}/panels/{panel_id}/layout", updatePanelLayoutHandler(dashSvc),
		neutron.WithTags("dashboards"), neutron.WithSummary("Update panel position & size"))
	neutron.Post(dashGroup, "/{dashboard_id}/panels/{panel_id}/execute", executePanelHandler(dashSvc),
		neutron.WithTags("dashboards"), neutron.WithSummary("Execute panel query"))

	// --- Replays (JWT auth) ---
	replayGroup := r.Group("/api/v1/replays", jwtMW)
	neutron.Get(replayGroup, "", listReplaysHandler(replaySvc),
		neutron.WithTags("replays"), neutron.WithSummary("List session replays"))
	neutron.Get(replayGroup, "/{replay_id}", getReplayHandler(replaySvc),
		neutron.WithTags("replays"), neutron.WithSummary("Get replay events"))
	neutron.Get(replayGroup, "/{replay_id}/issues", replayIssuesHandler(issueSvc),
		neutron.WithTags("replays"), neutron.WithSummary("List issues with events linked to this replay"))

	// F38: replay asset proxy — the player rewrites allowlisted snapshot
	// image srcs through this same-origin route (stream-ticket auth: <img>
	// cannot carry headers). Disabled unless OBSERVE_REPLAY_ASSET_HOSTS
	// lists destination hosts; see internal/replays/assets.go for the
	// constraint set (bounded size, sniffed MIME, private caching, no
	// redirects, dial-time egress confinement).
	replayAssetProxy := replays.NewAssetProxy(
		replays.ParseAssetHosts(os.Getenv("OBSERVE_REPLAY_ASSET_HOSTS")),
		0, 0, logger)
	r.Handle("GET /api/v1/replay-assets", jwtMW(replayAssetProxy))

	// --- Click heatmaps (JWT auth) ---
	heatmapGroup := r.Group("/api/v1/heatmaps", jwtMW)
	neutron.Get(heatmapGroup, "", queryHeatmapHandler(heatmapsSvc),
		neutron.WithTags("heatmaps"), neutron.WithSummary("Aggregated click heatmap for a URL"))

	// --- Tracked links ---
	// Audit F06: creating a tracked link is a write (it mints a public
	// redirect endpoint), so it sits behind requireEditor like every other
	// content mutation; the listing stays readable for signed-in viewers.
	linkGroup := r.Group("/api/v1/links", jwtMW)
	linkEditor := linkGroup.Group("", requireEditor)
	neutron.Get(linkGroup, "", listLinksHandler(linkSvc),
		neutron.WithTags("links"), neutron.WithSummary("List tracked links"))
	neutron.Post(linkEditor, "", createLinkHandler(linkSvc),
		neutron.WithTags("links"), neutron.WithSummary("Create tracked link"))
	// Public redirect and pixel (no auth). Security audit 2026-12 (O-3) and
	// review item 4: slugs resolve from an in-memory index (refreshed every
	// minute, CreateLink adds at once), so a known link always redirects.
	// Budgets apply to database work only: a lookup for a slug the index
	// lacks, and recording a hit. The pixel records under its own, larger
	// per-IP budget - mail image proxies fetch for many recipients from a
	// few addresses.
	clientAddr := func(req *http.Request) string {
		if ip := ingest.ClientIPFromContext(req.Context()); ip != "" {
			return ip
		}
		ip, _, _ := net.SplitHostPort(req.RemoteAddr)
		return ip
	}
	budget := func(perIPPerMin, globalPerSec int, name string) func(*http.Request) bool {
		perIP := ingest.NewRateLimiter(perIPPerMin, time.Minute, perIPPerMin)
		global := ingest.NewRateLimiter(globalPerSec, time.Second, globalPerSec*2)
		return func(req *http.Request) bool {
			return perIP.Allow("", clientAddr(req)) && global.Allow("\x00"+name, "")
		}
	}
	linkSvc.AllowLookup = budget(60, 50, "link-lookup")
	linkSvc.AllowClick = budget(60, 200, "link-click")
	linkSvc.AllowPixel = budget(600, 200, "link-pixel")
	go linkSvc.RunIndex(context.Background(), time.Minute, func(err error) {
		logger.Warn("tracked-link index refresh failed; unknown slugs fall back to budgeted lookups", "err", err)
	})
	r.HandleFunc("GET /l/{slug}", linkSvc.ClickHandler())
	// Tracking pixel (no auth)
	r.HandleFunc("GET /t/pixel.gif", linkSvc.PixelHandler())
	r.HandleFunc("GET /t/{slug}/pixel.gif", linkSvc.PixelHandler())

	// Tracker scripts (served as static JS)
	r.HandleFunc("GET /t/observe.js", serveTracker)
	r.HandleFunc("GET /t/observe-errors.js", serveErrorTracker)
	r.HandleFunc("GET /t/observe-replay.js", serveReplayTracker)
	// O06: the rrweb-based delta recorder. Additive — the structural
	// recorder above keeps its route untouched; sites opt in by pointing
	// their script tag here. Ingest is unchanged (same v2 batch envelope).
	r.HandleFunc("GET /t/observe-replay-delta.js", serveReplayDeltaTracker)
	r.HandleFunc("GET /t/observe-feedback.js", serveFeedbackWidget)

	// Dashboard UI (embedded static files)
	uiSub, err := fs.Sub(uiFS, "ui/dist")
	if err != nil {
		logger.Error("failed to load ui assets", "err", err)
		os.Exit(1)
	}
	// --- Health check ---
	// Security audit 2026-12 (O-5): the detailed JSON below (versions, disk,
	// WAL, queue and budget internals) is served only to internal callers -
	// a loopback peer (container healthcheck, `observe upgrade`) or a signed-in
	// dashboard session. Everyone else, and every request on the public
	// ingest listener, gets {"status":"ok"} / {"status":"fail"} with the same
	// status code. The database error itself is logged, never returned.
	healthDetailed := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := db.SQL().Exec(req.Context(), "SELECT 1")
		if err != nil {
			logger.Warn("healthz: database probe failed", "err", err)
			writeJSONError(w, http.StatusServiceUnavailable, "database unavailable")
			return
		}
		failures := readinessFailures(walDegraded, errorWalDegraded, buf.WorkerErr(), errorBuf.WorkerErr(), queueError(eventsQ), queueError(errorsQ), errorBuf.Stats().FlushFailing, buf.FlushFailing())
		degraded := len(failures) != 0
		durability := "wal"
		if degraded {
			durability = strings.Join(failures, ",")
		}
		// R15 (round 4): readiness tells the truth — a degraded durability
		// state is a 503 so HTTP-status-based supervisors, deployment gates
		// and the container healthcheck stop seeing a broken pipeline as
		// healthy. The DB probe above remains the other 503 source. Liveness
		// (process up, whatever the pipeline state) is the process itself —
		// a separate /livez is deliberately not added here because no
		// supervisor in the shipped deployment consumes it.
		health := map[string]any{
			"version":    version,
			"commit":     reportedCommit(),
			"durability": durability,
		}
		// O01 (ADR §5.10): the errors counter block — independent counts
		// for accepted / durably-acked / applied / deduped / quarantined /
		// conflicting-id / pending (plus the legacy queued/bytes backlog
		// fields and replayed-on-restart).
		health["errors"] = errorBuf.Stats()
		// Source-map resolution outcomes per frame (hit / no map for the
		// release+file / map without a covering mapping / read error).
		health["sourcemaps"] = sourcemaps.Stats()
		// New-issue / regression integration notifications: queue depth,
		// delivered / failed / timed-out, and the overflow and cooldown
		// suppression counters.
		health["issue_notifications"] = issueNotifier.Stats()
		// EV1: the issue alert emitter - queued / emitted / dropped. A
		// growing dropped count means the outbox enqueue path (or the
		// settle delay) cannot keep up with issue events; ingest is
		// unaffected by design, alerts are being lost by design, and the
		// operator should see that.
		health["issue_alerts"] = issueAlerts.Stats()
		// EV1 (SF3): the issue spike detector - tracked issues, the map
		// bound, and idle evictions. Evictions are healthy churn; a
		// tracked count pinned at max_tracked with zero evictions would
		// mean the map is full of ACTIVE issues and new ones cannot fire.
		health["issue_spike_detector"] = issueSvc.SpikeDetectorStats()
		// O08: flag-evaluation condition counters — how many evaluations
		// could not read their config (unavailable) and how many flags
		// were quarantined from evaluation by invalid stored config.
		health["flags"] = flagSvc.Stats()
		// O01 (ADR §5.10): per-signal admission counters for the events
		// path — accepted vs durably-acked (the gap is lossy mode's live
		// loss budget) and replayed-on-restart. The high-water refusal and
		// potentially-lost gauges ride the wal block below (one source).
		health["events"] = buf.Stats()
		if eventsQ != nil {
			// F16: the WAL's disk state is operator-visible at the health
			// endpoint — segment count, total bytes against the high-water,
			// and the breach counters for segments dropped past the cap
			// before they were checkpointed. O01 adds the sync mode, the
			// durable-mode refusal counter, and the unsynced-events gauge.
			health["wal"] = eventsQ.Stats()
		}
		if errorsQ != nil {
			health["errors_wal"] = errorsQ.Stats()
		}
		// O01 (ADR section 5.10, slice 3): the derived-work outbox counters,
		// per kind — pending / processed / failed attempts / dead-lettered.
		// A non-zero dead_lettered is the operator's signal that derived
		// work (rollups, detector findings) is being skipped loudly rather
		// than silently.
		health["outbox"] = traceIngest.Outbox().Stats(req.Context())
		// O10: notification outbox counters - pending/delivered/suppressed/
		// dead-lettered per kind (restart-honest, read from the table) plus
		// failed delivery attempts since this process started.
		health["notifications"] = notifier.Stats(req.Context())
		// O12: one coherent capacity view — disk pressure on every data
		// path visible to this process, the query-admission posture
		// (in-flight slots, refusal counters, declared budgets), and the
		// metrics-ingest cardinality counters. The WAL high-water posture
		// rides the wal block above; together they are the O12 surface.
		health["capacity"] = capacityView(effectiveDataDir(), queryLimiter.Snapshot(queryBudgets))
		health["metrics_ingest"] = metricsSvc.CardinalityStats()
		if degraded {
			health["status"] = "degraded"
			writeJSONError(w, http.StatusServiceUnavailable, "telemetry pipeline degraded: "+durability)
			return
		}
		health["key_guard"] = keyGuard.Stats()
		health["status"] = "ok"
		_ = json.NewEncoder(w).Encode(health)
	})
	r.Handle("GET /healthz", healthzRoute(healthDetailed, jwtMW, version, dashboardProxies))
	r.Handle("GET /assets/", http.FileServer(http.FS(uiSub)))

	// The tab icon sits at the build root, not under /assets/, so it needs its
	// own route or the SPA fallback answers with index.html and the browser
	// shows no icon. Public: the browser fetches it before anyone signs in.
	r.Handle("GET /favicon.svg", http.FileServer(http.FS(uiSub)))

	// O06: the replay player's runtime bundles (rrweb Replayer class +
	// the play-time sanitizer) are committed static files under
	// dist/rrweb/ — outside /assets/, so like the favicon they need an
	// explicit route or the SPA fallback answers with index.html. Public
	// same-origin scripts; inert tooling, no credentials.
	r.Handle("GET /rrweb/", http.FileServer(http.FS(uiSub)))

	// --- Public share dashboard ---
	r.HandleFunc("GET /share/{token}", shareViewHandler(shareSvc, uiSub))

	// --- Performance issue detectors API ---
	// Routes live in perf_handlers.go; only the registration call is here so
	// merge-conflict surface with W4.A (heatmaps) and W4.B (replay→issue) is
	// a single line addition rather than a scattered diff.
	RegisterPerformanceRoutes(r.Group("/api/v1/performance", jwtMW), traceQuery)

	// --- Boards API ---
	// Multi-site aggregate dashboards (W2.B). Routes + handlers live in
	// boards_handlers.go to keep merge-conflict surface with W2.A (funnels)
	// and W2.C (attribution) at zero.
	RegisterBoardsRoutes(r, jwtMW, requireEditor, boardSvc)

	// --- Attribution API ---
	// Routes live in attribution_handlers.go (W2.C). Single-line wiring keeps
	// the merge surface minimal against W2.A (funnels) and W2.B (boards).
	RegisterAttributionRoutes(r.Group("", jwtMW), query.NewAttributionService(db).WithQueryGuard(queryLimiter, queryBudgets))

	// --- Trace funnels API ---
	// Routes live in funnel_handlers.go (W2.A). Same single-line wiring
	// convention as RegisterPerformanceRoutes / RegisterAttributionRoutes
	// above to keep this section diff-stable across waves.
	RegisterFunnelRoutes(r.Group("/api/v1/tracing/funnel", jwtMW), traceQuery, viewSvc, requireEditor)

	// --- Metrics API ---
	// W3.A Phase 1: OTLP metrics ingest at /v1/metrics + list/query at
	// /api/v1/metrics/*. Routes live in metrics_handlers.go to keep the
	// main.go diff to a single line (matches the boards / attribution /
	// funnels convention above). Placed at the END of route registrations
	// to minimize merge conflict surface with parallel waves.
	RegisterMetricsRoutes(r, jwtMW, otlpChain, metricsSvc)

	// --- Persons API ---
	// C2 Wave 4: aggregate over events.distinct_id. Read-only; no editor
	// gating needed. Single-line wiring matches the metrics / boards
	// convention above.
	// C3: properties (telemetry key), merge (editor+), erase (admin).
	RegisterPersonsRoutes(r, PersonsRouteDeps{
		JWT: jwtMW, Editor: requireEditor, Admin: requireAdmin,
		Ingest: ingestGroup, Svc: personsSvc,
		Privacy: siteSvc, GlobalSalt: cfg.SessionSalt,
		Actor: func(req *http.Request) string { return requestActor(authSvc, req) },
	})

	// --- Cohorts API ---
	// C2 Wave 4: behavioural grouping. Owns its own table (migration 023)
	// and exposes MembersForFilter to the stats service for ?cohort_id=
	// filtering across every analytics chart.
	RegisterCohortsRoutes(r, jwtMW, requireEditor, cohortsSvc)
	RegisterIssueAdminRoutes(r, jwtMW, requireEditor, issueSvc, func(req *http.Request) string { return requestActor(authSvc, req) })
	RegisterExperimentMetricRoutes(r, ingestGroup, jwtMW, requireEditor, experimentSvc)

	// SPA catch-all: serve index.html for all non-API, non-asset GET requests.
	// This must be registered last so API routes take precedence.
	indexHTML, _ := fs.ReadFile(uiSub, "index.html")
	r.HandleFunc("GET /", func(w http.ResponseWriter, req *http.Request) {
		// Let the file server handle real asset files
		if strings.HasPrefix(req.URL.Path, "/assets/") || strings.HasPrefix(req.URL.Path, "/api/") ||
			strings.HasPrefix(req.URL.Path, "/v1/") || strings.HasPrefix(req.URL.Path, "/t/") ||
			strings.HasPrefix(req.URL.Path, "/l/") || req.URL.Path == "/healthz" {
			http.NotFound(w, req)
			return
		}
		if indexHTML == nil {
			http.Error(w, "not found", 404)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})

	r.HandleFunc("GET /openapi.json", func(w http.ResponseWriter, req *http.Request) {
		neutron.JSON(w, http.StatusOK, observeOpenAPI(app.OpenAPI()))
	})
	if os.Getenv("OBSERVE_LOG_ROUTES") == "1" {
		r.PrintRoutes()
	}

	logger.Info("starting observe", "addr", cfg.Addr)
	// app.Run owns SIGTERM + http drain + lifecycle.stop (which Stops the
	// ingest buffer + scheduler we registered as hooks). It blocks until
	// shutdown completes.
	runErr := app.Run(cfg.Addr)

	// Supplemental shutdown for dogfood self-monitoring. Buffers and the DB are
	// stopped in lifecycle order so buffered writes finish before DB closure.
	logger.Info("running supplemental shutdown")
	_ = self.Close()
	logger.Info("shutdown complete")

	if runErr != nil {
		logger.Error("server error", "err", runErr)
		os.Exit(1)
	}
}

// ─── Subcommands ────────────────────────────────────────────────────────────

func printHelp() {
	// Write directly to stdout to avoid `go vet` parsing the `date +%F`
	// example below as a printf directive.
	os.Stdout.WriteString(`Observe — self-hosted analytics, errors, logs, traces, replays.

Usage:
  teploy-observe              Start the HTTP server (default).
  teploy-observe backup       Stream a tar archive of all tables to stdout.
  teploy-observe restore      Read a tar archive from stdin and insert into tables.
  teploy-observe migrate      Apply migrations without seeding (restore runbook step).
  observe reidentify --yes    Give a restored copy a new instance_id; revokes all service tokens.
  observe upgrade             Verify and install a release through systemd.
  observe reindex             Rebuild the FTS index from error_events.
  observe version             Print the Observe version.
  observe help                Show this message.

Upgrade flags:
  --version <version>  Release to install (default: latest)
  --service <unit>     systemd unit name (default: observe.service)
  --health-url <url>   Readiness URL for custom service configuration

Reindex flags:
  --site <id>          Only reindex one site (default: all sites)
  --batch <n>          Rows per scan batch (default: 1000)
  --dry-run            Scan but do not write to FTS (verifies source rows)

Env vars:
  OBSERVE_ADDR                 HTTP bind address for the dashboard, read
                               API and admin (default :3000). Keep this on
                               localhost/tailnet when publishing ingest.
  OBSERVE_INGEST_ADDR          Optional second bind address serving ONLY
                               telemetry-write endpoints (e.g. :3001).
                               This is the port to expose publicly; the
                               dashboard does not listen on it.
  OBSERVE_PUBLIC_URL           External base URL (https://observe.ex.com)
                               used for SSO metadata and generated links
  OBSERVE_LOG_ROUTES           "1" prints the route table at startup
  OBSERVE_NUCLEUS_URL          Nucleus/Postgres DSN
  OBSERVE_DATA_DIR             Data directory (PID file, WAL queue)
  OBSERVE_JWT_SECRET           JWT signing secret (set it for any real
                               deployment; unset = random per restart,
                               warned at startup)
  OBSERVE_SECRET_KEY           Master key for encrypting stored secrets
                               (LLM API key, S3/R2 credentials) at rest;
                               required to configure those features. Backups
                               derive their key from it when
                               OBSERVE_BACKUP_ENCRYPTION_KEY is unset
  OBSERVE_BACKUP_ENCRYPTION_KEY  Backup key (base64 of 32 bytes); backups
                               refuse to run without it or OBSERVE_SECRET_KEY
  OBSERVE_ADMIN_USER           Admin username for first boot and for
                               recovery (default: admin)
  OBSERVE_ADMIN_PASSWORD       Admin password. Creates the account at first
                               boot; unset means the /setup wizard creates
                               it on first visit instead. Also recreates
                               the account at startup when the install was
                               set up but has none left — every dashboard
                               request is refused until then
  OBSERVE_DEMO_MODE            "true" blocks write ops for public demos
  OBSERVE_SEED_DEMO            "true" enables first-boot demo seeding
                               (off by default; also on when demo mode is set)

Example backup:
  teploy-observe backup | zstd > teploy-observe-$(date +%F).tar.zst
  zstdcat teploy-observe-2026-04-17.tar.zst | teploy-observe restore

Example upgrade:
  sudo observe upgrade
  sudo observe upgrade --version v1.2.3
`)
}

func connectForCLI(cfg config.Config, logger *slog.Logger) *nucleus.Client {
	ctx := context.Background()
	db, err := dbutil.Connect(ctx, cfg.NucleusURL)
	if err != nil {
		logger.Error("failed to connect to nucleus", "err", err)
		os.Exit(1)
	}
	return db
}

func runBackup(cfg config.Config, logger *slog.Logger) {
	db := connectForCLI(cfg, logger)
	defer db.Close()

	ctx := context.Background()
	// Backups are always encrypted: OBSERVE_BACKUP_ENCRYPTION_KEY, else a
	// key derived from OBSERVE_SECRET_KEY. With neither (or a malformed
	// explicit key) this fails before any output is produced — an archive
	// of password hashes, API keys and tokens is never written in plaintext.
	key, keySource, err := backup.ResolveBackupKey()
	if err != nil {
		logger.Error("backup refused", "err", err)
		os.Exit(1)
	}
	logger.Info("backup encrypted (AES-256-GCM)", "key", keySource)
	// TO-045: record the audit signing key's NON-SECRET fingerprint in
	// the manifest so a restore onto a fresh machine knows the archive's
	// keyed audit history needs data/audit.key (or its OBSERVE_AUDIT_KEYRING
	// entry) restored alongside it — the key itself is deliberately not
	// archived (it must not live in the database it protects).
	var auditKeyInfo *backup.AuditKeyInfo
	cliKeyring, kerr := audit.LoadKeyring(audit.KeyEnv{
		Dedicated:   cfg.AuditKey,
		KeyringSpec: os.Getenv("OBSERVE_AUDIT_KEYRING"),
		Fallback:    cfg.JWTSecret,
		File:        filepath.Join(effectiveDataDir(), "audit.key"),
	})
	if kerr != nil {
		logger.Warn("audit key state could not be resolved for the backup manifest — keyed audit history may not verify after a restore without the host's data/audit.key",
			"err", kerr)
		auditKeyInfo = &backup.AuditKeyInfo{Status: "unresolvable"}
	} else {
		auditKeyInfo = &backup.AuditKeyInfo{Status: string(cliKeyring.Status)}
		if cliKeyring.Keyed() {
			auditKeyInfo.KeyID = cliKeyring.Signer.ID
		}
	}
	// Tar goes to stdout; per-table errors to stderr so the tar stream stays pristine.
	if err := backup.DumpWithOptions(ctx, db, os.Stdout, os.Stderr, key, auditKeyInfo); err != nil {
		fmt.Fprintf(os.Stderr, "backup completed with errors: %v\n", err)
		os.Exit(2)
	}
}

// runMigrate applies the migration ladder and exits without seeding. The
// restore runbook needs it: `observe restore` refuses a non-empty target,
// while the server seeds the default site and bootstrap admin at boot — so
// a database the server has ever started against can never be restored
// into. The isolated-restore procedure is: fresh database, `observe
// migrate`, `observe restore`, then start the server (which finds the
// restored admin and skips seeding).
func runMigrate(cfg config.Config, logger *slog.Logger) {
	db := connectForCLI(cfg, logger)
	defer db.Close()

	report, err := schema.ApplyWithAdoption(context.Background(), db)
	if err != nil {
		logger.Error("migrate failed", "err", err)
		os.Exit(1)
	}
	if report != nil {
		logger.Info("legacy migration history adopted",
			"verified", len(report.Verified), "unverified", len(report.Unverified))
	}
	logger.Info("migrations complete")
}

func runRestore(cfg config.Config, logger *slog.Logger) {
	db := connectForCLI(cfg, logger)
	defer db.Close()

	ctx := context.Background()
	// The archive header decides: an encrypted archive needs the key
	// (OBSERVE_BACKUP_ENCRYPTION_KEY, else derived from OBSERVE_SECRET_KEY);
	// an old plaintext archive restores without one. A malformed explicit
	// key is still a hard error.
	key, _, err := backup.ResolveBackupKey()
	if err != nil && !errors.Is(err, backup.ErrNoBackupKey) {
		logger.Error("invalid backup encryption configuration", "err", err)
		os.Exit(1)
	}
	if err := backup.RestoreWithKey(ctx, db, os.Stdin, key); err != nil {
		logger.Error("restore failed", "err", err)
		os.Exit(1)
	}
	logger.Info("restore complete")
}

func runUpgrade(cfg config.Config, logger *slog.Logger, args []string) {
	requestedVersion := "latest"
	rollback := false
	service := "observe.service"
	healthURL := upgrade.HealthURL(cfg.Addr)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--version":
			if i+1 >= len(args) {
				logger.Error("upgrade: --version requires a value")
				os.Exit(2)
			}
			requestedVersion = args[i+1]
			i++
		case "--service":
			if i+1 >= len(args) {
				logger.Error("upgrade: --service requires a value")
				os.Exit(2)
			}
			service = args[i+1]
			i++
		case "--health-url":
			if i+1 >= len(args) {
				logger.Error("upgrade: --health-url requires a value")
				os.Exit(2)
			}
			healthURL = strings.TrimRight(args[i+1], "/")
			i++
		case "--rollback":
			if !stagingRelease {
				logger.Error("upgrade: rollback is available for staging builds")
				os.Exit(2)
			}
			rollback = true
		case "-h", "--help":
			fmt.Println("usage: observe upgrade [--version VERSION] [--service UNIT] [--health-url URL]")
			if stagingRelease {
				fmt.Println("       observe upgrade --rollback [--service UNIT] [--health-url URL]")
			}
			return
		default:
			logger.Error("upgrade: unknown argument", "arg", args[i])
			os.Exit(2)
		}
	}
	if strings.HasPrefix(service, "-") {
		logger.Error("upgrade: invalid systemd unit", "unit", service)
		os.Exit(2)
	}

	currentBinary, err := os.Executable()
	if err != nil {
		logger.Error("upgrade: cannot resolve current executable", "err", err)
		os.Exit(1)
	}
	if resolved, err := filepath.EvalSymlinks(currentBinary); err == nil {
		currentBinary = resolved
	}
	switch manager := upgrade.ManagedInstall(currentBinary); manager {
	case "homebrew":
		logger.Error("upgrade: Homebrew owns this installation; run `brew upgrade useteploy/tap/observe`")
		os.Exit(1)
	case "container":
		logger.Error("upgrade: container images must be upgraded by pulling a new image and recreating the container")
		os.Exit(1)
	}
	if runtime.GOOS != "linux" {
		logger.Error("upgrade: automatic upgrades require the direct Linux/systemd installation")
		os.Exit(1)
	}
	if os.Geteuid() != 0 {
		logger.Error("upgrade: root is required to replace the system binary; rerun with sudo")
		os.Exit(1)
	}
	if stagingRelease {
		pilot, err := upgrade.OpenPilot()
		if err == nil {
			err = pilot.Upgrade(context.Background(), currentBinary, requestedVersion, upgrade.SystemdManager{Unit: service}, healthURL, rollback)
		}
		if err != nil {
			logger.Error("staging upgrade failed", "err", err)
			os.Exit(1)
		}
		logger.Info("staging upgrade complete")
		return
	}
	currentVersion, err := upgrade.ParseVersion(version)
	if err != nil {
		logger.Error("upgrade: current binary is not a release build", "version", version)
		os.Exit(1)
	}

	logger.Info("upgrade: downloading and authenticating release", "version", requestedVersion)
	client, err := upgrade.NewReleaseClient()
	if err != nil {
		logger.Error("upgrade: embedded release root is invalid", "err", err)
		os.Exit(1)
	}
	release, err := client.Prepare(context.Background(), requestedVersion, currentVersion)
	if err != nil {
		logger.Error("upgrade: release preparation failed", "err", err)
		os.Exit(1)
	}
	defer release.Close()
	logger.Info("upgrade: release authenticated", "version", release.Version.String(), "signatures", client.LastMode)

	err = upgrade.Apply(context.Background(), upgrade.ApplyOptions{
		CurrentPath: currentBinary, CandidatePath: release.BinaryPath,
		CurrentVersion: currentVersion, TargetVersion: release.Version,
		HealthURL: healthURL, LockPath: filepath.Join(upgradeDataDir(), "upgrade.lock"),
		Manager: upgrade.SystemdManager{Unit: service}, Logger: logger, HealthTimeout: 60 * time.Second,
	})
	if err != nil {
		logger.Error("upgrade failed", "err", err)
		os.Exit(1)
	}
	logger.Info("upgrade complete", "version", release.Version.String())
}

func upgradeDataDir() string {
	if dataDir := os.Getenv("OBSERVE_DATA_DIR"); dataDir != "" {
		return dataDir
	}
	return "/var/lib/observe"
}

// runReindex rebuilds the FTS index from rows in error_events. Useful when
// FTS files have been wiped or when a schema change has invalidated the
// existing index. The same code path lives in the IngestErrorEvent wrapper,
// so re-running this is identical to having ingested every row through the
// live HTTP path.
//
// Idempotent: re-indexing the same row writes a new mapping that supersedes
// the previous one. For a fully clean rebuild, drop the FTS files first.
func runReindex(cfg config.Config, logger *slog.Logger, args []string) {
	siteID := ""
	batch := 1000
	dryRun := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--site":
			if i+1 >= len(args) {
				logger.Error("reindex: --site requires a value")
				os.Exit(2)
			}
			siteID = args[i+1]
			i++
		case "--batch":
			if i+1 >= len(args) {
				logger.Error("reindex: --batch requires a value")
				os.Exit(2)
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n <= 0 {
				logger.Error("reindex: --batch must be a positive integer", "got", args[i+1])
				os.Exit(2)
			}
			batch = n
			i++
		case "--dry-run":
			dryRun = true
		case "-h", "--help":
			fmt.Println("Usage: observe reindex [--site <id>] [--batch <n>] [--dry-run]")
			return
		default:
			logger.Error("reindex: unknown flag", "arg", args[i])
			os.Exit(2)
		}
	}

	db := connectForCLI(cfg, logger)
	defer db.Close()

	searchSvc := obserrors.NewSearchService(db)

	logger.Info("reindex: start",
		"site", orAll(siteID), "batch", batch, "dry_run", dryRun)

	ctx := context.Background()
	progress, err := searchSvc.ReindexAll(ctx, siteID, batch, dryRun, int64(batch),
		func(p obserrors.ReindexProgress) {
			logger.Info("reindex: progress", "scanned", p.Scanned, "indexed", p.Indexed)
		})
	if err != nil {
		logger.Error("reindex: failed",
			"err", err, "scanned", progress.Scanned, "indexed", progress.Indexed)
		os.Exit(1)
	}
	logger.Info("reindex: complete",
		"scanned", progress.Scanned, "indexed", progress.Indexed, "dry_run", dryRun)
}

func orAll(s string) string {
	if s == "" {
		return "<all>"
	}
	return s
}

// --- Setup wizard handlers (public) ---

// setupGate is what the setup wizard handlers need from *auth.AuthService: an
// interface so the wizard's refusals are testable without a store.
type setupGate interface {
	OIDCEnabled() bool
	InGracePeriod(ctx context.Context) (bool, error)
	EnsureAdmin(ctx context.Context, username, password string) (bool, error)
	Login(ctx context.Context, username, password string) (string, error)
}

func setupStatusHandler(authSvc setupGate) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		// Audit F01: with OIDC configured, admission is the IdP's job — a
		// local-account setup wizard must not advertise itself, or an
		// unauthenticated caller who reaches the dashboard listener could
		// bootstrap a local admin and bypass the IdP's admission policy.
		// OIDC logins deliberately create no local account, so counting
		// accounts alone would wrongly answer needs_setup:true here.
		if authSvc.OIDCEnabled() {
			w.Write([]byte(`{"needs_setup":false}`))
			return
		}
		// The wizard is offered only to an install that has never been set
		// up. Asked of the account count alone, this answered true for any
		// set-up install whose account rows had vanished.
		grace, err := authSvc.InGracePeriod(req.Context())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":"db unavailable"}`))
			return
		}
		if grace {
			w.Write([]byte(`{"needs_setup":true}`))
		} else {
			w.Write([]byte(`{"needs_setup":false}`))
		}
	}
}

// teployNav returns the cross-product dashboard switcher entries: the current
// app (marked, no link) plus any sibling Teploy dashboards whose URL is
// configured via TEPLOY_NAV_{DASH,OBSERVE,SHIP,CLOUD}_URL. Same env convention
// across Dash, Observe, and Ship so one set of vars drives the switcher
// everywhere. Cloud is the hosted Teploy Cloud dashboard.
func teployNav(current string) map[string]any {
	products := []struct{ key, label, env string }{
		{"dash", "Dash", "TEPLOY_NAV_DASH_URL"},
		{"observe", "Observe", "TEPLOY_NAV_OBSERVE_URL"},
		{"ship", "Ship", "TEPLOY_NAV_SHIP_URL"},
		{"cloud", "Cloud", "TEPLOY_NAV_CLOUD_URL"},
	}
	apps := make([]map[string]string, 0, len(products))
	for _, p := range products {
		url := strings.TrimSpace(os.Getenv(p.env))
		if p.key == current {
			apps = append(apps, map[string]string{"key": p.key, "label": p.label, "url": ""})
		} else if url != "" {
			apps = append(apps, map[string]string{"key": p.key, "label": p.label, "url": url})
		}
	}
	return map[string]any{"current": current, "apps": apps}
}

// authMethodsHandler reports which sign-in methods the login page should offer.
// Password login is always available (break-glass); SSO appears only when OIDC
// is configured.
func authMethodsHandler(oidcAuth *auth.OIDCAuth) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		resp := map[string]any{"password": true, "oidc": oidcAuth.Enabled()}
		if oidcAuth.Enabled() {
			resp["oidc_label"] = oidcAuth.Label()
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
}

type setupCreateInput struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// readJSONBody decodes exactly one bounded JSON document into dst (R02,
// round 4). Oversized bodies are 413, malformed or trailing documents 400.
// Returns false when the response has been written.
func readJSONBody(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	fail := func(err error) bool {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON request")
		}
		return false
	}
	if err := dec.Decode(dst); err != nil {
		return fail(err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("multiple JSON values")
		}
		return fail(err)
	}
	return true
}

func setupCreateHandler(authSvc setupGate) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		// Audit F01: public local-account bootstrap is closed while OIDC SSO
		// is enabled — otherwise anyone who can reach the dashboard listener
		// mints a local administrator and sidesteps the IdP's admission
		// policy. Local break-glass remains possible via the trusted
		// OBSERVE_ADMIN_USER/OBSERVE_ADMIN_PASSWORD startup provisioning.
		if authSvc.OIDCEnabled() {
			writeJSONError(w, http.StatusForbidden, "public local-account setup is disabled while OIDC is enabled")
			return
		}
		// R02 (round 4): check whether setup is already complete BEFORE any
		// body parsing or password hashing — on a set-up instance the route
		// is a fixed-cost conflict, not an unbounded-decode target. The
		// authoritative atomic check remains inside EnsureAdmin.
		//
		// "Complete" means the install has been set up, not that an account
		// row happens to exist: an install that lost its rows is refused here
		// like any other, so the wizard can never be re-run to take it over.
		// A store that cannot answer refuses the request too.
		grace, err := authSvc.InGracePeriod(req.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db unavailable")
			return
		}
		if !grace {
			writeJSONError(w, http.StatusConflict, "setup already complete")
			return
		}
		var input setupCreateInput
		if !readJSONBody(w, req, 8<<10, &input) {
			return
		}
		input.Username = strings.TrimSpace(input.Username)
		// Shared credential-length policy at every password entry point: a
		// username is bounded for storage sanity, 72 bytes is bcrypt's input
		// block size.
		if input.Username == "" || len(input.Username) > 128 ||
			input.Password == "" || len(input.Password) > 72 {
			writeJSONError(w, http.StatusBadRequest, "invalid username or password length")
			return
		}
		// AUD-009: the setup wizard previously enforced its own minimum;
		// every password entry point now shares auth.ValidatePassword.
		if err := auth.ValidatePassword(input.Password); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		created, err := authSvc.EnsureAdmin(req.Context(), input.Username, input.Password)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to create admin")
			return
		}
		if !created {
			writeJSONError(w, http.StatusConflict, "setup already complete")
			return
		}
		token, err := authSvc.Login(req.Context(), input.Username, input.Password)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "login after setup failed")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"token": token})
	}
}

// --- Auth handlers ---

type loginInput struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type loginResponse struct {
	Token string `json:"token"`
}

// passwordLoginer is what loginHandler needs from *auth.AuthService (an
// interface so the handler can be tested without a store).
type passwordLoginer interface {
	Login(ctx context.Context, username, password string) (string, error)
}

func loginHandler(authSvc passwordLoginer, auditSvc auditRecorder, accounts *accountLoginLimiter, devices *loginDeviceCookies) neutron.HandlerFunc[loginInput, loginResponse] {
	return func(ctx context.Context, input loginInput) (loginResponse, error) {
		if input.Username == "" || input.Password == "" {
			return loginResponse{}, neutron.ErrBadRequest("username and password required")
		}
		// Check and charge in one step, before bcrypt (see Begin): when the
		// account's delay expires only one concurrent attempt goes through.
		var charge loginCharge
		// A browser that signed in to this account before (a device cookie
		// valid for its current credential) is not subject to the
		// per-account delay, so someone guessing the admin's password
		// cannot keep the admin out. Its own wrong passwords are counted
		// per device; past the limit it takes the per-account path too.
		ld := loginDeviceFrom(ctx)
		var deviceID string
		var trustedDevice bool
		if ld != nil {
			deviceID, trustedDevice = devices.trust(ctx, ld.presented, input.Username)
		}
		if accounts != nil && !trustedDevice {
			var wait time.Duration
			if wait, charge = accounts.Begin(input.Username); wait > 0 {
				return loginResponse{}, neutron.ErrRateLimited(fmt.Sprintf("too many failed sign-in attempts for this account; try again in %d s", int(wait.Seconds()+0.999)))
			}
		}
		token, err := authSvc.Login(ctx, input.Username, input.Password)
		// A store outage is not a wrong password: the charge is handed back
		// and the caller is told to retry.
		unavailable := errors.Is(err, auth.ErrAuthUnavailable)
		if accounts != nil {
			switch {
			case unavailable:
				accounts.Refund(charge)
			case err == nil:
				accounts.Succeeded(input.Username)
			}
		}
		if trustedDevice && unavailable {
			devices.refund(deviceID)
		}
		if err == nil && ld != nil {
			ld.issue = devices.succeeded(ctx, deviceID, input.Username)
		}
		// Best-effort audit: record who attempted to log in and whether it
		// succeeded. A failed audit write must never block (or fail) a login,
		// so the error is intentionally dropped. R42 (round 4): the resolved
		// client IP and user agent ARE available on this typed handler — the
		// global request-info middleware put them in the context — so failed
		// -login investigations finally carry attribution.
		result := audit.ResultSuccess
		if err != nil {
			result = audit.ResultFailure
		}
		ua := ingest.UserAgentFromContext(ctx)
		if len(ua) > 1024 {
			ua = strings.ToValidUTF8(ua[:1024], "")
		}
		if aer := auditSvc.Record(ctx, audit.AuditEvent{
			Actor:     input.Username,
			ActorType: audit.ActorUser,
			Action:    "auth.login",
			Result:    result,
			SourceIP:  ingest.ClientIPFromContext(ctx),
			UserAgent: ua,
		}); aer != nil {
			slog.Warn("login audit write failed", "action", "auth.login", "err", aer)
		}
		if unavailable {
			return loginResponse{}, neutron.ErrServiceUnavailable("sign-in is temporarily unavailable; try again shortly")
		}
		if err != nil {
			return loginResponse{}, neutron.ErrUnauthorized("invalid credentials")
		}
		return loginResponse{Token: token}, nil
	}
}

type changePasswordInput struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// streamTicketInput mints a single-purpose credential for EventSource and
// download consumers, which cannot set Authorization headers (AUD-008).
type streamTicketInput struct {
	Route string `json:"route"`
}

type streamTicketResponse struct {
	Ticket    string `json:"ticket"`
	ExpiresIn int    `json:"expires_in"`
}

// claimTV reads the "tv" claim under either numeric decoding regime: the
// pinned neutronauth parses claims with UseNumber, so a bare float64
// assertion fails (json.Number) and stream-ticket minting rejected every
// real token with "invalid token version" — the same trap internal/auth's
// claimAsInt64 exists for. That 401 then hit the shared client helper's
// session-dead path, kicking the operator off the dashboard the moment a
// replay player opened.
func claimTV(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

func streamTicketHandler(authSvc *auth.AuthService) neutron.HandlerFunc[streamTicketInput, streamTicketResponse] {
	return func(ctx context.Context, input streamTicketInput) (streamTicketResponse, error) {
		if !auth.StreamTicketRouteValid(input.Route) {
			return streamTicketResponse{}, neutron.ErrBadRequest(
				"route must be one of: " + strings.Join(auth.StreamTicketRoutes, ", "))
		}
		claims, _ := neutronauth.ClaimsFromContext(ctx)
		sub, _ := claims["sub"].(string)
		if sub == "" {
			return streamTicketResponse{}, neutron.ErrUnauthorized("invalid token")
		}
		// R09 (round 4): the ticket inherits the PARENT token's version,
		// never the current one. Reading CurrentTokenVersion and stamping it
		// onto stale role/identity claims upgraded a token that a concurrent
		// demotion or revocation had just invalidated into a fresh-version
		// ticket — defeating the revocation boundary for the ticket's
		// lifetime. The parent's version is still re-checked against current
		// state (below) so an already-revoked session cannot mint anything;
		// what changes is that a revocation racing AFTER this check leaves
		// the ticket carrying the OLD, now-invalid version, which the
		// middleware's unconditional check retires at its next use.
		parentTV, okTV := claimTV(claims["tv"])
		if !okTV || parentTV < 0 || parentTV > 9007199254740991 {
			return streamTicketResponse{}, neutron.ErrUnauthorized("invalid token version")
		}
		currentTV, err := authSvc.CurrentTokenVersion(ctx, sub)
		if err != nil || currentTV != parentTV {
			return streamTicketResponse{}, neutron.ErrUnauthorized("session revoked")
		}
		ticket, err := authSvc.GenerateStreamTicket(claims, input.Route, parentTV)
		if err != nil {
			return streamTicketResponse{}, err
		}
		return streamTicketResponse{Ticket: ticket, ExpiresIn: int(auth.StreamTicketTTL.Seconds())}, nil
	}
}

func changePasswordHandler(authSvc *auth.AuthService) neutron.HandlerFunc[changePasswordInput, neutron.Empty] {
	return func(ctx context.Context, input changePasswordInput) (neutron.Empty, error) {
		claims, _ := neutronauth.ClaimsFromContext(ctx)
		userID, _ := claims["sub"].(string)
		if userID == "" {
			return neutron.Empty{}, neutron.ErrUnauthorized("invalid token")
		}
		if input.CurrentPassword == "" || input.NewPassword == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("current_password and new_password required")
		}
		if err := authSvc.ChangePassword(ctx, userID, input.CurrentPassword, input.NewPassword); err != nil {
			return neutron.Empty{}, neutron.ErrBadRequest(err.Error())
		}
		return neutron.Empty{}, nil
	}
}

// emptyOnNil coerces a nil slice to an empty slice so list endpoints
// always serialize as `[]` rather than `null`. The Go JSON encoder
// renders a nil slice as null, which breaks TS clients that expect
// `T[]`. See docs/api-shape-convention.md for the API contract.
func emptyOnNil[T any](s []T, err error) ([]T, error) {
	if err != nil {
		return nil, err
	}
	if s == nil {
		return []T{}, nil
	}
	return s, nil
}

// --- Site handlers ---

func listSitesHandler(siteSvc *sites.SiteService) neutron.HandlerFunc[neutron.Empty, []sites.Site] {
	return func(ctx context.Context, _ neutron.Empty) ([]sites.Site, error) {
		list, err := siteSvc.List(ctx)
		if err != nil {
			return nil, err
		}
		if list == nil {
			list = []sites.Site{}
		}
		return list, nil
	}
}

type createSiteInput struct {
	Domain string `json:"domain"`
	Name   string `json:"name"`
}

func createSiteHandler(siteSvc *sites.SiteService) neutron.HandlerFunc[createSiteInput, sites.Site] {
	return func(ctx context.Context, input createSiteInput) (sites.Site, error) {
		if input.Domain == "" {
			return sites.Site{}, neutron.ErrBadRequest("domain is required")
		}
		if input.Name == "" {
			input.Name = input.Domain
		}
		return siteSvc.Create(ctx, input.Domain, input.Name)
	}
}

type deleteSiteInput struct {
	SiteID string `path:"site_id"`
}

type setSiteRatelimitInput struct {
	SiteID        string `path:"site_id"`
	RatePerSecond int    `json:"rate_per_second"`
}

type setSiteRatelimitResult struct {
	SiteID        string `json:"site_id"`
	RatePerSecond int    `json:"rate_per_second"`
}

// siteRatelimitSetter is what setSiteRatelimitHandler needs from
// *sites.SiteService (an interface so the handler can be tested without a
// store).
type siteRatelimitSetter interface {
	SetRatelimit(ctx context.Context, siteID string, ratePerSecond int) error
}

func setSiteRatelimitHandler(siteSvc siteRatelimitSetter, rl *ingest.RateLimiter) neutron.HandlerFunc[setSiteRatelimitInput, setSiteRatelimitResult] {
	return func(ctx context.Context, input setSiteRatelimitInput) (setSiteRatelimitResult, error) {
		if input.SiteID == "" {
			return setSiteRatelimitResult{}, neutron.ErrBadRequest("site_id is required")
		}
		if input.RatePerSecond < 0 {
			return setSiteRatelimitResult{}, neutron.ErrBadRequest("rate_per_second must be >= 0")
		}
		// Store first: a change the store refused must move no limiter.
		if err := siteSvc.SetRatelimit(ctx, input.SiteID, input.RatePerSecond); err != nil {
			return setSiteRatelimitResult{}, err
		}
		// Both limiters take the cap now: the per-site buckets here, the
		// pre-auth known-key bucket through the change this raises when it
		// moves the largest cap.
		rl.SetSiteCap(input.SiteID, input.RatePerSecond)
		return setSiteRatelimitResult(input), nil
	}
}

func deleteSiteHandler(siteSvc *sites.SiteService, authSvc *auth.AuthService) neutron.HandlerFunc[deleteSiteInput, neutron.Empty] {
	return func(ctx context.Context, input deleteSiteInput) (neutron.Empty, error) {
		if input.SiteID == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("site_id is required")
		}
		// Audit F09: revoke first, delete second. The old order reported a
		// successful deletion even when key revocation failed, leaving valid
		// credentials for a site that no longer exists (ingest doesn't
		// re-check site existence per request). Revoked-keys-but-live-site
		// (revocation succeeded, deletion failed) is the recoverable order:
		// the operator re-mints keys; the reverse left a security hole.
		if err := authSvc.RevokeKeysForSite(ctx, input.SiteID); err != nil {
			return neutron.Empty{}, fmt.Errorf("revoking API keys for site: %w", err)
		}
		if err := siteSvc.Delete(ctx, input.SiteID); err != nil {
			return neutron.Empty{}, err
		}
		return neutron.Empty{}, nil
	}
}

type setSitePrivacyInput struct {
	SiteID   string `path:"site_id"`
	RawOptIn bool   `json:"raw_distinct_id"`
}

func setSitePrivacyHandler(siteSvc *sites.SiteService) neutron.HandlerFunc[setSitePrivacyInput, neutron.Empty] {
	return func(ctx context.Context, input setSitePrivacyInput) (neutron.Empty, error) {
		if input.SiteID == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("site_id is required")
		}
		return neutron.Empty{}, siteSvc.SetRawDistinctID(ctx, input.SiteID, input.RawOptIn)
	}
}

// --- API key handlers ---

type createAPIKeyInput struct {
	SiteID string `path:"site_id"`
	Label  string `json:"label"`
	// Scopes selects the key's capabilities (R07, round 4): "telemetry"
	// (default — every keyed ingest route; a SERVER key that must stay off
	// public pages) and/or "publish" (source-map upload, the CI-only
	// capability), or exactly ["browser"] for the key embedded in pages
	// (security audit 2026-12, O-6): page telemetry only. Omitted =
	// telemetry-only.
	Scopes []string `json:"scopes"`
}

type createAPIKeyResponse struct {
	Key  string          `json:"key"`
	Info auth.APIKeyInfo `json:"info"`
}

func createAPIKeyHandler(authSvc *auth.AuthService) neutron.HandlerFunc[createAPIKeyInput, createAPIKeyResponse] {
	return func(ctx context.Context, input createAPIKeyInput) (createAPIKeyResponse, error) {
		if input.SiteID == "" {
			return createAPIKeyResponse{}, neutron.ErrBadRequest("site_id is required")
		}
		if input.Label == "" {
			input.Label = "default"
		}
		createdBy := ""
		if claims, err := neutronauth.ClaimsFromContext(ctx); err == nil {
			createdBy, _ = claims["username"].(string)
		}
		key, info, err := authSvc.CreateAPIKeyBy(ctx, input.SiteID, input.Label, createdBy, input.Scopes)
		if err != nil {
			return createAPIKeyResponse{}, neutron.ErrBadRequest(err.Error())
		}
		return createAPIKeyResponse{Key: key, Info: info}, nil
	}
}

type listAPIKeysInput struct {
	SiteID string `path:"site_id"`
}

func listAPIKeysHandler(authSvc *auth.AuthService) neutron.HandlerFunc[listAPIKeysInput, []auth.APIKeyInfo] {
	return func(ctx context.Context, input listAPIKeysInput) ([]auth.APIKeyInfo, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		return emptyOnNil(authSvc.ListAPIKeys(ctx, input.SiteID))
	}
}

type revokeAPIKeyInput struct {
	KeyID string `path:"key_id"`
}

func revokeAPIKeyHandler(authSvc *auth.AuthService) neutron.HandlerFunc[revokeAPIKeyInput, neutron.Empty] {
	return func(ctx context.Context, input revokeAPIKeyInput) (neutron.Empty, error) {
		if input.KeyID == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("key_id required")
		}
		return neutron.Empty{}, authSvc.RevokeAPIKey(ctx, input.KeyID)
	}
}

// serveTracker serves the lightweight analytics tracker script.
func serveTracker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(trackerScript)
}

//go:embed tracker/observe.js
var trackerScript []byte

//go:embed tracker/observe-errors.js
var errorTrackerScript []byte

//go:embed tracker/observe-replay.js
var replayTrackerScript []byte

func serveErrorTracker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(errorTrackerScript)
}

func serveReplayTracker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(replayTrackerScript)
}

//go:embed tracker/observe-replay-delta.js
var replayDeltaTrackerScript []byte

func serveReplayDeltaTracker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(replayDeltaTrackerScript)
}

//go:embed tracker/observe-feedback.js
var feedbackWidgetScript []byte

func serveFeedbackWidget(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(feedbackWidgetScript)
}

// --- Share handlers ---

type createShareInput struct {
	SiteID string `path:"site_id"`
	// TTLDays overrides the 30-day default. A share token embedded in another
	// site's backend is a dependency with an expiry date, and when it lapses
	// the reads simply stop returning data — so the lifetime has to be the
	// caller's choice, not a constant.
	TTLDays int `json:"ttl_days"`
}

const maxShareTTLDays = 3650

func createShareHandler(shareSvc *share.ShareService, siteSvc *sites.SiteService) neutron.HandlerFunc[createShareInput, share.ShareLink] {
	return func(ctx context.Context, input createShareInput) (share.ShareLink, error) {
		if input.SiteID == "" {
			return share.ShareLink{}, neutron.ErrBadRequest("site_id is required")
		}
		// Don't mint share links for nonexistent sites (avoids dangling links).
		if s, err := siteSvc.Get(ctx, input.SiteID); err != nil || s.SiteID == "" {
			return share.ShareLink{}, neutron.ErrNotFound("site not found")
		}
		if input.TTLDays < 0 || input.TTLDays > maxShareTTLDays {
			return share.ShareLink{}, neutron.ErrBadRequest("ttl_days must be between 1 and 3650")
		}
		if input.TTLDays == 0 {
			return shareSvc.Create(ctx, input.SiteID)
		}
		return shareSvc.CreateWithTTL(ctx, input.SiteID, time.Duration(input.TTLDays)*24*time.Hour)
	}
}

type listShareInput struct {
	SiteID string `path:"site_id"`
}

func listShareHandler(shareSvc *share.ShareService) neutron.HandlerFunc[listShareInput, []share.ShareLink] {
	return func(ctx context.Context, input listShareInput) ([]share.ShareLink, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id is required")
		}
		links, err := shareSvc.List(ctx, input.SiteID)
		if err != nil {
			return nil, err
		}
		if links == nil {
			links = []share.ShareLink{}
		}
		return links, nil
	}
}

type revokeShareInput struct {
	Token string `path:"token"`
}

func revokeShareHandler(shareSvc *share.ShareService) neutron.HandlerFunc[revokeShareInput, neutron.Empty] {
	return func(ctx context.Context, input revokeShareInput) (neutron.Empty, error) {
		if input.Token == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("token is required")
		}
		if err := shareSvc.Revoke(ctx, input.Token); err != nil {
			if errors.Is(err, share.ErrNotFound) {
				return neutron.Empty{}, neutron.ErrNotFound("share link not found")
			}
			return neutron.Empty{}, err
		}
		return neutron.Empty{}, nil
	}
}

type revokeShareByIDInput struct {
	SiteID string `path:"site_id"`
	ID     string `path:"id"`
}

func revokeShareByIDHandler(shareSvc *share.ShareService) neutron.HandlerFunc[revokeShareByIDInput, share.ShareLink] {
	return func(ctx context.Context, input revokeShareByIDInput) (share.ShareLink, error) {
		if input.SiteID == "" || input.ID == "" {
			return share.ShareLink{}, neutron.ErrBadRequest("site_id and id are required")
		}
		link, err := shareSvc.RevokeByID(ctx, input.SiteID, input.ID)
		if errors.Is(err, share.ErrNotFound) {
			return share.ShareLink{}, neutron.ErrNotFound("share link not found")
		}
		return link, err
	}
}

// --- Error ingestion handler ---

func errorIngestHandler(buf *obserrors.ErrorBuffer) neutron.HandlerFunc[obserrors.ErrorInput, obserrors.ErrorResponse] {
	return func(ctx context.Context, input obserrors.ErrorInput) (obserrors.ErrorResponse, error) {
		// R04 (round 4): the key-bound site is authoritative and REQUIRED.
		// The handler used to start from input.SiteID, so a key for site A
		// could write errors under site B by naming B in the body — the one
		// keyed-ingest route without the BoundSite invariant. With no
		// authenticated context there is nothing to bind to (keyless ingest
		// has been gone since AUD-002), so the request is refused rather
		// than trusted.
		authenticated := ingest.SiteIDFromContext(ctx)
		if authenticated == "" {
			return obserrors.ErrorResponse{}, neutron.ErrUnauthorized("missing authenticated site")
		}
		siteID, err := ingest.BoundSite(ctx, input.SiteID)
		if err != nil {
			return obserrors.ErrorResponse{}, neutron.ErrForbidden("site_id does not match the authenticated key")
		}
		input.SiteID = siteID
		// O01 slice 2 (ADR §5.4/§5.6): admission refusal classes. Capacity
		// stays 429 (unchanged consumer contract); durability refusals
		// (latched/failed errors WAL, disk high-water) are 503 — the
		// RetryAfterOnUnavailable middleware stamps Retry-After, same as
		// events; a duplicate retry acks {ok, deduped}; a conflicting
		// event_id reuse is 409. The 409 and the deduped flag are new wire
		// shapes only identity-carrying SDKs can produce.
		if err := buf.PushContext(ctx, siteID, input); err != nil {
			var appErr *neutron.AppError
			if errors.As(err, &appErr) {
				return obserrors.ErrorResponse{}, appErr
			}
			switch {
			case errors.Is(err, obserrors.ErrAdmittedDuplicate):
				return obserrors.ErrorResponse{OK: true, Deduped: true}, nil
			case errors.Is(err, obserrors.ErrEventIDConflict):
				return obserrors.ErrorResponse{}, neutron.ErrConflict(err.Error())
			case errors.Is(err, obserrors.ErrInvalidEventID):
				return obserrors.ErrorResponse{}, neutron.ErrBadRequest(err.Error())
			case errors.Is(err, obserrors.ErrBadTimestamp):
				return obserrors.ErrorResponse{}, neutron.ErrBadRequest(err.Error())
			case errors.Is(err, obserrors.ErrErrorRecordTooLarge):
				return obserrors.ErrorResponse{}, &neutron.AppError{Status: http.StatusRequestEntityTooLarge, Title: "Payload Too Large", Detail: "error record exceeds admission budget"}
			case errors.Is(err, obserrors.ErrErrorBufferFull):
				return obserrors.ErrorResponse{}, neutron.ErrRateLimited("error buffer full")
			default:
				return obserrors.ErrorResponse{}, &neutron.AppError{
					Status: http.StatusServiceUnavailable,
					Code:   "https://neutron.dev/errors/service-unavailable",
					Title:  "Service Unavailable",
					Detail: "error durability unavailable, retry later",
				}
			}
		}
		return obserrors.ErrorResponse{OK: true}, nil
	}
}

// --- Issue management handlers ---

type listIssuesInput struct {
	SiteID string `query:"site_id"`
	Status string `query:"status"`
	Limit  int    `query:"limit"`
	Offset int    `query:"offset"`
}

func listIssuesHandler(svc *obserrors.IssueService) neutron.HandlerFunc[listIssuesInput, []obserrors.Issue] {
	return func(ctx context.Context, input listIssuesInput) ([]obserrors.Issue, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		issues, err := svc.ListIssues(ctx, input.SiteID, input.Status, input.Limit, input.Offset)
		if err != nil {
			return nil, err
		}
		if issues == nil {
			issues = []obserrors.Issue{}
		}
		return issues, nil
	}
}

type getIssueInput struct {
	IssueID string `path:"issue_id"`
	SiteID  string `query:"site_id"`
}

func getIssueHandler(svc *obserrors.IssueService) neutron.HandlerFunc[getIssueInput, obserrors.Issue] {
	return func(ctx context.Context, input getIssueInput) (obserrors.Issue, error) {
		if input.SiteID == "" || input.IssueID == "" {
			return obserrors.Issue{}, neutron.ErrBadRequest("site_id and issue_id required")
		}
		issue, err := svc.GetIssue(ctx, input.IssueID, input.SiteID)
		if err != nil {
			return obserrors.Issue{}, err
		}
		if issue == nil {
			return obserrors.Issue{}, neutron.ErrNotFound("issue not found")
		}
		return *issue, nil
	}
}

type updateStatusInput struct {
	IssueID string `path:"issue_id"`
	SiteID  string `json:"site_id"`
	Status  string `json:"status"`
	// Until (O05) marks a snooze: RFC3339, legal only with
	// status=resolved, must lie in the future. The issue stays resolved
	// but auto-hides until the deadline; new events during the window
	// reopen it immediately.
	Until string `json:"until,omitempty"`
}

func updateIssueStatusHandler(svc *obserrors.IssueService) neutron.HandlerFunc[updateStatusInput, neutron.Empty] {
	return func(ctx context.Context, input updateStatusInput) (neutron.Empty, error) {
		if input.IssueID == "" || input.SiteID == "" || input.Status == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("issue_id, site_id, and status required")
		}
		if input.Status != "open" && input.Status != "resolved" && input.Status != "ignored" {
			return neutron.Empty{}, neutron.ErrBadRequest("status must be open, resolved, or ignored")
		}
		var snoozeUntilMs int64
		if input.Until != "" {
			if input.Status != "resolved" {
				return neutron.Empty{}, neutron.ErrBadRequest("until is only valid with status=resolved (snooze)")
			}
			ts, err := time.Parse(time.RFC3339, input.Until)
			if err != nil {
				return neutron.Empty{}, neutron.ErrBadRequest("until must be RFC3339")
			}
			if !ts.After(time.Now().UTC()) {
				return neutron.Empty{}, neutron.ErrBadRequest("until must be in the future")
			}
			snoozeUntilMs = ts.UnixMilli()
		}
		if err := svc.UpdateStatus(ctx, input.IssueID, input.SiteID, input.Status, snoozeUntilMs); err != nil {
			return neutron.Empty{}, err
		}
		return neutron.Empty{}, nil
	}
}

type issueEventsInput struct {
	IssueID string `path:"issue_id"`
	SiteID  string `query:"site_id"`
	Limit   int    `query:"limit"`
}

func issueEventsHandler(svc *obserrors.IssueService, srcmap *sourcemaps.SourceMapService) neutron.HandlerFunc[issueEventsInput, []obserrors.ErrorEvent] {
	return func(ctx context.Context, input issueEventsInput) ([]obserrors.ErrorEvent, error) {
		if input.SiteID == "" || input.IssueID == "" {
			return nil, neutron.ErrBadRequest("site_id and issue_id required")
		}
		events, err := svc.LatestEvents(ctx, input.IssueID, input.SiteID, input.Limit)
		if err != nil {
			return nil, err
		}
		if events == nil {
			events = []obserrors.ErrorEvent{}
		}
		// Symbolicate stack traces in place when a source map is available for the release.
		if srcmap != nil {
			for i := range events {
				if events[i].StackTrace == "" || events[i].ReleaseTag == "" {
					continue
				}
				resolved, err := srcmap.ResolveStackTrace(ctx, input.SiteID, events[i].ReleaseTag, events[i].StackTrace)
				if err == nil && resolved != "" {
					events[i].StackTrace = resolved
				}
			}
		}
		return events, nil
	}
}

type issueSessionInput struct {
	IssueID string `path:"issue_id"`
	SiteID  string `query:"site_id"`
}

type issueSinceInput struct {
	IssueID string `path:"issue_id"`
	SiteID  string `query:"site_id"`
	// Ts is the recovery epoch: unix milliseconds. Everything is counted
	// at and after this instant.
	Ts int64 `query:"ts"`
	// Release is the fix release to test against: events_since_in_release
	// counts only events carrying exactly this release tag.
	Release string `query:"release"`
}

// issueSinceHandler is the EV1 recovery read: how many events of an issue
// landed since a point in time, how many of those in a given release, plus
// the issue's status and last event. Read-only and site-scoped; registered
// on the share-token surface (jwtOrShareMW) so a machine consumer such as
// teploy-ship can poll a fix's effect with a revocable, site-pinned token
// instead of a person's session JWT. Fails closed: missing site_id, ts or
// release is a 400, an unknown issue is a 404.
func issueSinceHandler(svc *obserrors.IssueService) neutron.HandlerFunc[issueSinceInput, obserrors.IssueSinceStats] {
	return func(ctx context.Context, input issueSinceInput) (obserrors.IssueSinceStats, error) {
		if input.SiteID == "" || input.IssueID == "" {
			return obserrors.IssueSinceStats{}, neutron.ErrBadRequest("site_id and issue_id required")
		}
		if input.Ts <= 0 {
			return obserrors.IssueSinceStats{}, neutron.ErrBadRequest("ts (unix milliseconds) required")
		}
		if input.Release == "" {
			return obserrors.IssueSinceStats{}, neutron.ErrBadRequest("release required")
		}
		stats, err := svc.IssueSince(ctx, input.SiteID, input.IssueID, input.Ts, input.Release)
		if err != nil {
			return obserrors.IssueSinceStats{}, err
		}
		if stats == nil {
			return obserrors.IssueSinceStats{}, neutron.ErrNotFound("issue not found")
		}
		return *stats, nil
	}
}

type issueSessionResponse struct {
	SessionID string               `json:"session_id"`
	Events    []query.SessionEvent `json:"events"`
}

func issueSessionHandler(issueSvc *obserrors.IssueService, statsSvc *query.StatsService) neutron.HandlerFunc[issueSessionInput, issueSessionResponse] {
	return func(ctx context.Context, input issueSessionInput) (issueSessionResponse, error) {
		if input.SiteID == "" || input.IssueID == "" {
			return issueSessionResponse{}, neutron.ErrBadRequest("site_id and issue_id required")
		}
		// Get the latest error event for this issue to find its session_id
		events, err := issueSvc.LatestEvents(ctx, input.IssueID, input.SiteID, 1)
		if err != nil || len(events) == 0 {
			return issueSessionResponse{}, neutron.ErrNotFound("no error events for this issue")
		}
		sessionID := events[0].SessionID
		if sessionID == "" {
			return issueSessionResponse{}, neutron.ErrNotFound("error has no associated session")
		}
		// Fetch the analytics session timeline
		sessEvents, err := statsSvc.SessionDetail(ctx, sessionID, input.SiteID)
		if err != nil {
			return issueSessionResponse{}, err
		}
		return issueSessionResponse{SessionID: sessionID, Events: sessEvents}, nil
	}
}

// --- LLM handlers ---

func llmIngestHandler(svc *llm.LLMService) neutron.HandlerFunc[llm.LLMInput, llm.LLMResponse] {
	return func(ctx context.Context, input llm.LLMInput) (llm.LLMResponse, error) {
		// Audit F07: the authenticated key's site is authoritative — a body
		// site_id that disagrees is a cross-tenant write, not a default.
		siteID, err := ingest.BoundSite(ctx, input.SiteID)
		if err != nil {
			return llm.LLMResponse{}, neutron.ErrForbidden(err.Error())
		}
		input.SiteID = siteID
		return svc.Ingest(ctx, input)
	}
}

type llmStatsInput struct {
	SiteID string `query:"site_id"`
	From   string `query:"from"`
	To     string `query:"to"`
}

func llmStatsHandler(svc *llm.LLMService) neutron.HandlerFunc[llmStatsInput, llm.LLMStats] {
	return func(ctx context.Context, input llmStatsInput) (llm.LLMStats, error) {
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return llm.LLMStats{}, neutron.ErrBadRequest(err.Error())
		}
		s, err := svc.Stats(ctx, input.SiteID, from, to)
		if err != nil {
			return llm.LLMStats{}, err
		}
		return *s, nil
	}
}

func llmModelsHandler(svc *llm.LLMService) neutron.HandlerFunc[llmStatsInput, []llm.ModelStats] {
	return func(ctx context.Context, input llmStatsInput) ([]llm.ModelStats, error) {
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		return emptyOnNil(svc.ModelBreakdown(ctx, input.SiteID, from, to))
	}
}

type llmTracesInput struct {
	SiteID string `query:"site_id"`
	Limit  int    `query:"limit"`
}

func llmTracesHandler(svc *llm.LLMService) neutron.HandlerFunc[llmTracesInput, []llm.LLMTrace] {
	return func(ctx context.Context, input llmTracesInput) ([]llm.LLMTrace, error) {
		return emptyOnNil(svc.RecentTraces(ctx, input.SiteID, input.Limit))
	}
}

func llmPricesListHandler(svc *llm.LLMService) neutron.HandlerFunc[neutron.Empty, []llm.CatalogEntry] {
	return func(ctx context.Context, _ neutron.Empty) ([]llm.CatalogEntry, error) {
		return emptyOnNil(svc.ListPrices(ctx))
	}
}

func llmPricesSetHandler(svc *llm.LLMService) neutron.HandlerFunc[llm.CatalogEntry, neutron.Empty] {
	return func(ctx context.Context, input llm.CatalogEntry) (neutron.Empty, error) {
		return neutron.Empty{}, svc.SetPrice(ctx, input)
	}
}

// --- Infra handlers ---

// infraReportHandler is deliberately kept in sync with the live raw route
// even though only the raw handler is mounted (audit F07): if the typed
// route is ever re-mounted, it must not reintroduce the site-binding gap.
//
//lint:ignore U1000 reference twin of the mounted raw route (audit F07)
func infraReportHandler(svc *infra.InfraService) neutron.HandlerFunc[infra.MetricInput, map[string]string] {
	return func(ctx context.Context, input infra.MetricInput) (map[string]string, error) {
		// Audit F07: same site binding as the live raw route below — kept
		// correct even though the raw handler is the one currently mounted.
		siteID, err := ingest.BoundSite(ctx, input.SiteID)
		if err != nil {
			return nil, neutron.ErrForbidden(err.Error())
		}
		input.SiteID = siteID
		err = svc.Report(ctx, input)
		if err != nil {
			return nil, err
		}
		return map[string]string{"ok": "true"}, nil
	}
}

type infraHostsInput struct {
	SiteID string `query:"site_id"`
}

func infraHostsHandler(svc *infra.InfraService) neutron.HandlerFunc[infraHostsInput, []infra.HostSummary] {
	return func(ctx context.Context, input infraHostsInput) ([]infra.HostSummary, error) {
		return emptyOnNil(svc.ListHosts(ctx, input.SiteID))
	}
}

type infraHistoryInput struct {
	SiteID   string `query:"site_id"`
	Hostname string `path:"hostname"`
	From     string `query:"from"`
	To       string `query:"to"`
}

func infraHistoryHandler(svc *infra.InfraService) neutron.HandlerFunc[infraHistoryInput, []infra.HostMetric] {
	return func(ctx context.Context, input infraHistoryInput) ([]infra.HostMetric, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		return emptyOnNil(svc.HostHistory(ctx, input.SiteID, input.Hostname, from, to, 100))
	}
}

// --- Pipeline handlers ---

type listPipelinesInput struct {
	SiteID string `query:"site_id"`
}

func listPipelinesHandler(svc *logs.PipelineService) neutron.HandlerFunc[listPipelinesInput, []logs.Pipeline] {
	return func(ctx context.Context, input listPipelinesInput) ([]logs.Pipeline, error) {
		return emptyOnNil(svc.List(ctx, input.SiteID))
	}
}

type createPipelineInput struct {
	SiteID   string `json:"site_id"`
	Name     string `json:"name"`
	Rules    string `json:"rules"`
	Priority int    `json:"priority"`
}

func createPipelineHandler(svc *logs.PipelineService) neutron.HandlerFunc[createPipelineInput, logs.Pipeline] {
	return func(ctx context.Context, input createPipelineInput) (logs.Pipeline, error) {
		if input.SiteID == "" || input.Name == "" {
			return logs.Pipeline{}, neutron.ErrBadRequest("site_id and name required")
		}
		if err := logs.ValidateRules(input.Rules); err != nil {
			return logs.Pipeline{}, neutron.ErrBadRequest(err.Error())
		}
		p, err := svc.Create(ctx, input.SiteID, input.Name, input.Rules, input.Priority)
		if err != nil {
			return logs.Pipeline{}, err
		}
		return *p, nil
	}
}

// --- Group handlers ---

type listGroupsInput struct {
	SiteID string `query:"site_id"`
}

func listGroupsHandler(svc *groups.GroupService) neutron.HandlerFunc[listGroupsInput, []groups.Group] {
	return func(ctx context.Context, input listGroupsInput) ([]groups.Group, error) {
		return emptyOnNil(svc.List(ctx, input.SiteID))
	}
}

type groupMetricsInput struct {
	SiteID string `query:"site_id"`
	From   string `query:"from"`
	To     string `query:"to"`
}

func groupMetricsHandler(svc *groups.GroupService) neutron.HandlerFunc[groupMetricsInput, []groups.GroupStats] {
	return func(ctx context.Context, input groupMetricsInput) ([]groups.GroupStats, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		return emptyOnNil(svc.GroupMetrics(ctx, input.SiteID, from, to))
	}
}

type createGroupInput struct {
	SiteID     string         `json:"site_id"`
	GroupType  string         `json:"group_type"`
	Name       string         `json:"name"`
	Properties map[string]any `json:"properties"`
}

func createGroupHandler(svc *groups.GroupService) neutron.HandlerFunc[createGroupInput, groups.Group] {
	return func(ctx context.Context, input createGroupInput) (groups.Group, error) {
		if input.SiteID == "" || input.Name == "" {
			return groups.Group{}, neutron.ErrBadRequest("site_id and name required")
		}
		g, err := svc.Create(ctx, input.SiteID, input.GroupType, input.Name, input.Properties)
		if err != nil {
			return groups.Group{}, err
		}
		return *g, nil
	}
}

type addMemberInput struct {
	GroupID   string `path:"group_id"`
	SiteID    string `json:"site_id"`
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
}

func addGroupMemberHandler(svc *groups.GroupService) neutron.HandlerFunc[addMemberInput, neutron.Empty] {
	return func(ctx context.Context, input addMemberInput) (neutron.Empty, error) {
		err := svc.AddMember(ctx, input.SiteID, input.GroupID, input.SessionID, input.UserID)
		if errors.Is(err, groups.ErrInvalidMember) {
			return neutron.Empty{}, neutron.ErrBadRequest(err.Error())
		}
		if errors.Is(err, groups.ErrGroupNotFound) {
			return neutron.Empty{}, neutron.ErrNotFound(err.Error())
		}
		return neutron.Empty{}, err
	}
}

// --- SSO handlers ---

func ssoMetadataHandler(svc *sso.SSOService, publicURL string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// OBSERVE_PUBLIC_URL wins: the Host header is client-controlled, so
		// deriving SAML entity/ACS URLs from it lets a caller point them at
		// a host of their choosing. Fall back only when it isn't configured.
		baseURL := publicURL
		if baseURL == "" {
			baseURL = "http://" + r.Host
		}
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(svc.GetSAMLMetadata(baseURL)))
	}
}

type listSSOInput struct{}

func listSSOHandler(svc *sso.SSOService) neutron.HandlerFunc[listSSOInput, []sso.SSOConfig] {
	return func(ctx context.Context, _ listSSOInput) ([]sso.SSOConfig, error) {
		return emptyOnNil(svc.List(ctx))
	}
}

type createSSOInput struct {
	Provider     string `json:"provider"`
	EntityID     string `json:"entity_id"`
	SSOURL       string `json:"sso_url"`
	Certificate  string `json:"certificate"`
	AttributeMap string `json:"attribute_map"`
}

func createSSOHandler(svc *sso.SSOService) neutron.HandlerFunc[createSSOInput, sso.SSOConfig] {
	return func(ctx context.Context, input createSSOInput) (sso.SSOConfig, error) {
		if input.EntityID == "" || input.SSOURL == "" {
			return sso.SSOConfig{}, neutron.ErrBadRequest("entity_id and sso_url required")
		}
		c, err := svc.Create(ctx, input.Provider, input.EntityID, input.SSOURL, input.Certificate, input.AttributeMap)
		if err != nil {
			return sso.SSOConfig{}, err
		}
		return *c, nil
	}
}

// --- Explorer handlers ---

func explorerQueryHandler(svc *explorer.ExplorerService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			SQL string `json:"sql"`
		}
		json.NewDecoder(r.Body).Decode(&input)
		if input.SQL == "" {
			http.Error(w, "sql required", http.StatusBadRequest)
			return
		}
		result, _ := svc.Execute(r.Context(), input.SQL)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	}
}

func incidentsListHandler(svc *incidents.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		siteID := r.URL.Query().Get("site_id")
		if siteID == "" {
			siteID = "default"
		}
		fromStr := r.URL.Query().Get("from")
		toStr := r.URL.Query().Get("to")
		var list []incidents.Incident
		var err error
		if fromStr != "" && toStr != "" {
			var from, to int64
			fmt.Sscanf(fromStr, "%d", &from)
			fmt.Sscanf(toStr, "%d", &to)
			list, err = svc.InRange(r.Context(), siteID, from, to)
		} else {
			list, err = svc.Active(r.Context(), siteID)
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if list == nil {
			list = []incidents.Incident{}
		}
		json.NewEncoder(w).Encode(list)
	}
}

func incidentsCreateHandler(svc *incidents.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input incidents.CreateInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		out, err := svc.Create(r.Context(), input, "user")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(out)
	}
}

func incidentsCloseHandler(svc *incidents.Service, authSvc *auth.AuthService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("incident_id")
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, "incident_id required")
			return
		}
		actor := requestActor(authSvc, r)
		if _, err := svc.CloseBy(r.Context(), id, actor); err != nil {
			if errors.Is(err, incidents.ErrNotFound) {
				writeJSONError(w, http.StatusNotFound, "incident not found")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// requestActor resolves the username behind the request's authenticated
// session claims (from JWTAuthMiddleware) or bearer token. Empty string when
// unattributable - the services fall back to a labeled unknown rather than
// rejecting the action.
func requestActor(authSvc *auth.AuthService, r *http.Request) string {
	if claims, err := neutronauth.ClaimsFromContext(r.Context()); err == nil {
		if u, _ := claims["username"].(string); u != "" {
			return u
		}
	}
	if authSvc == nil {
		return ""
	}
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") {
		return ""
	}
	claims, err := authSvc.ValidateToken(strings.TrimPrefix(header, "Bearer "))
	if err != nil {
		return ""
	}
	u, _ := claims["username"].(string)
	return u
}

// O10 / Lane 2.1: acknowledge an incident through the shared AckIncident
// service function. Accepts an optional bounded JSON note, returns 404 for an
// unknown id, returns the current state idempotently, and audits the initial
// acknowledgement in the tamper-evident trail without emitting a duplicate
// audit entry on repeat acks.
func incidentsAckHandler(svc *incidents.Service, authSvc *auth.AuthService, rec auditRecorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("incident_id")
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, "incident_id required")
			return
		}
		var in struct {
			Note string `json:"note"`
		}
		if err := decodeServiceBody(r, &in); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		actor := requestActor(authSvc, r)
		res, err := svc.AckIncident(r.Context(), incidents.AckInput{
			IncidentID: id,
			Actor:      actor,
			Note:       in.Note,
		})
		if err != nil {
			switch {
			case errors.Is(err, incidents.ErrInvalidNote):
				writeJSONError(w, http.StatusBadRequest, err.Error())
			case errors.Is(err, incidents.ErrNotFound):
				writeJSONError(w, http.StatusNotFound, "incident not found")
			default:
				writeJSONError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		skipMiddlewareAudit(r)
		if !res.AlreadyAcked && rec != nil {
			meta := map[string]any{
				"incident_id":     res.Incident.IncidentID,
				"acknowledged_by": res.Incident.AcknowledgedBy,
				"repeat":          false,
			}
			if res.Incident.AckNote != "" {
				meta["note"] = res.Incident.AckNote
			}
			actx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
			_ = rec.Record(actx, audit.AuditEvent{
				SiteID:    res.Incident.SiteID,
				Actor:     actor,
				ActorType: audit.ActorUser,
				Action:    "incidents.ack",
				Target:    res.Incident.IncidentID,
				Result:    audit.ResultSuccess,
				SourceIP:  ingest.ClientIPFromContext(r.Context()),
				UserAgent: truncateAuditField(r.UserAgent()),
				Metadata:  audit.MarshalMetadata(meta),
			})
			cancel()
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(res)
	}
}

// O10: the incident timeline - append-only events oldest first.
func incidentsTimelineHandler(svc *incidents.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("incident_id")
		if id == "" {
			http.Error(w, "incident_id required", http.StatusBadRequest)
			return
		}
		events, err := svc.Timeline(r.Context(), id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(events)
	}
}

// O10: maintenance windows suppress notification delivery only.
func maintenanceListHandler(svc *platform.MaintenanceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list, err := svc.List(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if list == nil {
			list = []platform.MaintenanceWindow{}
		}
		json.NewEncoder(w).Encode(list)
	}
}

func maintenanceCreateHandler(svc *platform.MaintenanceService, authSvc *auth.AuthService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			SiteID   string `json:"site_id"`
			StartsAt int64  `json:"starts_at"`
			EndsAt   int64  `json:"ends_at"`
			Reason   string `json:"reason"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		out, err := svc.Create(r.Context(), input.SiteID, input.StartsAt, input.EndsAt, input.Reason, requestActor(authSvc, r))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(out)
	}
}

func maintenanceDeleteHandler(svc *platform.MaintenanceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("window_id")
		if id == "" {
			http.Error(w, "window_id required", http.StatusBadRequest)
			return
		}
		if err := svc.Delete(r.Context(), id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(204)
	}
}

func exportsListHandler(svc *jobs.ExportService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list, err := svc.List(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if list == nil {
			list = []jobs.ScheduledExport{}
		}
		json.NewEncoder(w).Encode(list)
	}
}

func exportsCreateHandler(svc *jobs.ExportService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input jobs.CreateInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		out, err := svc.Create(r.Context(), input)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(out)
	}
}

func exportsDeleteHandler(svc *jobs.ExportService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("export_id")
		if id == "" {
			http.Error(w, "export_id required", http.StatusBadRequest)
			return
		}
		if err := svc.Delete(r.Context(), id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(204)
	}
}

func exportsRunNowHandler(svc *jobs.ExportService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("export_id")
		if id == "" {
			http.Error(w, "export_id required", http.StatusBadRequest)
			return
		}
		err := svc.RunExport(r.Context(), id)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true}`)
	}
}

// exportsRunsHandler serves the durable run history for one export (the
// 053 ledger: attempts, backoff schedule, dead letters with their
// last_error - inspectable across restarts).
func exportsRunsHandler(svc *jobs.ExportService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("export_id")
		if id == "" {
			http.Error(w, "export_id required", http.StatusBadRequest)
			return
		}
		runs, err := svc.ListRuns(r.Context(), id, int(auditParseInt(r.URL.Query().Get("limit"))))
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if runs == nil {
			runs = []jobs.ExportRun{}
		}
		json.NewEncoder(w).Encode(runs)
	}
}

func aiConfigGetHandler(svc *aiquery.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg, err := svc.GetConfig(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(cfg)
	}
}

// aiConfigPutHandler saves the LLM connection settings. A refusal for what
// the admin asked for — an endpoint the SSRF guard would only ever block, or
// a moved endpoint with the key left blank (security audit 2026-12, O-4) —
// is a 400 with the reason, not a 500: the form shows it.
func aiConfigPutHandler(svc *aiquery.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input aiquery.Config
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if err := svc.SetConfig(r.Context(), input); err != nil {
			if errors.Is(err, aiquery.ErrKeyRequired) || errors.Is(err, aiquery.ErrInvalidEndpoint) {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		cfg, _ := svc.GetConfig(r.Context())
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(cfg)
	}
}

// AI generation admission is shared with MCP inside aiquery.Service.
func aiQueryHandler(svc *aiquery.Service, card *aiquery.SchemaCard, llmSvc *llm.LLMService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// R40: bounded body — a question is text, not a document.
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		var input struct {
			Question string `json:"question"`
			SiteID   string `json:"site_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Question == "" {
			http.Error(w, "question required", http.StatusBadRequest)
			return
		}
		if len(input.Question) > 4000 {
			http.Error(w, "question too long", http.StatusBadRequest)
			return
		}
		// R40: principal-keyed admission before the provider call (the
		// middleware's role/revocation checks have already run).
		sub := ""
		if claims, cerr := neutronauth.ClaimsFromContext(r.Context()); cerr == nil {
			sub, _ = claims["sub"].(string)
		}
		if sub == "" {
			writeJSONError(w, http.StatusUnauthorized, "authenticated principal required")
			return
		}
		siteID := input.SiteID
		if siteID == "" {
			siteID = "default"
		}
		ctx := r.Context()
		schema, err := card.Get(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		result, err := svc.Generate(aiquery.WithPrincipal(ctx, "user:"+sub), input.Question, schema)
		// Dogfood: record the AI call in llm_traces whether success or error.
		go func(ok bool, errMsg string) {
			bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			status := "ok"
			if !ok {
				status = "error"
			}
			_, _ = llmSvc.Ingest(bg, llm.LLMInput{
				SiteID:           siteID,
				Provider:         "aiquery",
				Model:            result.Model,
				Operation:        "explorer_nl_to_sql",
				PromptTokens:     result.TokensIn,
				CompletionTokens: result.TokensOut,
				LatencyMs:        int(result.LatencyMs),
				Status:           status,
				ErrorMessage:     errMsg,
				Prompt:           input.Question,
				Completion:       result.SQL,
			})
		}(err == nil, errStr(err))
		if errors.Is(err, aiquery.ErrQuestion) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if errors.Is(err, aiquery.ErrPrincipal) {
			writeJSONError(w, http.StatusUnauthorized, err.Error())
			return
		}
		if errors.Is(err, aiquery.ErrRateLimit) || errors.Is(err, aiquery.ErrCapacity) {
			retry := "10"
			if errors.Is(err, aiquery.ErrCapacity) {
				retry = "5"
			}
			w.Header().Set("Retry-After", retry)
			writeJSONError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	}
}

func errStr(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

func explorerExplainHandler(svc *explorer.ExplorerService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			SQL string `json:"sql"`
		}
		json.NewDecoder(r.Body).Decode(&input)
		if input.SQL == "" {
			http.Error(w, "sql required", http.StatusBadRequest)
			return
		}
		result, _ := svc.Explain(r.Context(), input.SQL)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	}
}

func explorerTablesHandler(svc *explorer.ExplorerService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tables, err := svc.ListTables(r.Context())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": "listing tables failed"})
			return
		}
		json.NewEncoder(w).Encode(tables)
	}
}

// --- Flag handlers ---

type listFlagsInput struct {
	SiteID string `query:"site_id"`
}

func listFlagsHandler(svc *flags.FlagService) neutron.HandlerFunc[listFlagsInput, []flags.FeatureFlag] {
	return func(ctx context.Context, input listFlagsInput) ([]flags.FeatureFlag, error) {
		return emptyOnNil(svc.List(ctx, input.SiteID))
	}
}

type createFlagInput struct {
	SiteID      string `json:"site_id"`
	FlagKey     string `json:"flag_key"`
	Name        string `json:"name"`
	Description string `json:"description"`
	FlagType    string `json:"flag_type"`
	RolloutPct  *int   `json:"rollout_pct"`
	Variants    string `json:"variants"`
	Targeting   string `json:"targeting"`
}

func createFlagHandler(svc *flags.FlagService) neutron.HandlerFunc[createFlagInput, flags.FeatureFlag] {
	return func(ctx context.Context, input createFlagInput) (flags.FeatureFlag, error) {
		if input.SiteID == "" || input.FlagKey == "" {
			return flags.FeatureFlag{}, neutron.ErrBadRequest("site_id and flag_key required")
		}
		rollout := 100
		if input.RolloutPct != nil {
			rollout = *input.RolloutPct
		}
		f, err := svc.Create(ctx, input.SiteID, input.FlagKey, input.Name, input.Description, input.FlagType, input.Variants, input.Targeting, rollout)
		if err != nil {
			// O08: a ruleset the write boundary rejected is a 400 naming
			// the error, not a 500 — and never a silent store.
			var ve *flags.ValidationError
			if errors.As(err, &ve) {
				return flags.FeatureFlag{}, neutron.ErrBadRequest(err.Error())
			}
			return flags.FeatureFlag{}, err
		}
		return *f, nil
	}
}

type toggleFlagInput struct {
	FlagID  string `path:"flag_id"`
	Enabled bool   `json:"enabled"`
}

func toggleFlagHandler(svc *flags.FlagService) neutron.HandlerFunc[toggleFlagInput, neutron.Empty] {
	return func(ctx context.Context, input toggleFlagInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.Toggle(ctx, input.FlagID, input.Enabled)
	}
}

type flagHistoryInput struct {
	FlagID string `path:"flag_id"`
}

func flagHistoryHandler(svc *flags.FlagService) neutron.HandlerFunc[flagHistoryInput, []flags.FlagHistoryEntry] {
	return func(ctx context.Context, input flagHistoryInput) ([]flags.FlagHistoryEntry, error) {
		if input.FlagID == "" {
			return nil, neutron.ErrBadRequest("flag_id required")
		}
		return emptyOnNil(svc.History(ctx, input.FlagID))
	}
}

// flagEvaluateHandler is the public, browser-callable flag SDK endpoint. It is
// IP-rate-limited to curb enumeration / write floods and validates input so a
// malformed request returns 400 instead of a silent {enabled:false} oracle.
func flagEvaluateHandler(svc *flags.FlagService, rl *ingest.RateLimiter, validateKey func(context.Context, string) (auth.ValidatedKey, error)) http.HandlerFunc {
	// Audit F23: an IP-only limiter admits the request BEFORE the body is
	// parsed. The site-keyed limiter below runs after parsing, and its key
	// includes a body-supplied site_id — without this first gate, one IP
	// rotating site values spawned an independent bucket per value and
	// evaded any per-IP ceiling while growing the bucket map.
	flagIPLimiter := ingest.NewRateLimiter(120, time.Minute, 240)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")

		ip := r.RemoteAddr
		if ctxIP := ingest.ClientIPFromContext(r.Context()); ctxIP != "" {
			ip = ctxIP
		} else if host, _, err := net.SplitHostPort(ip); err == nil {
			ip = host
		}
		if !flagIPLimiter.Allow("", ip) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":"too many requests"}`, http.StatusTooManyRequests)
			return
		}

		// Audit F22: bound the body before decoding.
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		var input struct {
			SiteID  string            `json:"site_id"`
			FlagKey string            `json:"flag_key"`
			UserID  string            `json:"user_id"`
			Context map[string]string `json:"context"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
			return
		}
		// An SDK holding a key sends no site: the key is bound to one. Only that
		// case consults the key, so the public browser path is unchanged.
		if key := strings.TrimSpace(r.Header.Get("X-API-Key")); input.SiteID == "" && key != "" {
			validated, err := validateKey(r.Context(), key)
			if errors.Is(err, auth.ErrAuthUnavailable) {
				w.Header().Set("Retry-After", "5")
				http.Error(w, `{"error":"authentication temporarily unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			if err != nil {
				http.Error(w, `{"error":"invalid API key"}`, http.StatusUnauthorized)
				return
			}
			input.SiteID = validated.SiteID
		}
		if input.SiteID == "" || input.FlagKey == "" {
			http.Error(w, `{"error":"site_id and flag_key required"}`, http.StatusBadRequest)
			return
		}
		// Rate limit per (site, ip): bounds write floods into flag_evaluations.
		if !rl.Allow(input.SiteID, ip) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":"too many requests"}`, http.StatusTooManyRequests)
			return
		}
		result, err := svc.Evaluate(r.Context(), input.SiteID, input.FlagKey, input.UserID, input.Context)
		if err != nil {
			http.Error(w, `{"error":"evaluation failed"}`, http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(result)
	}
}

// --- Experiment handlers ---

type listExperimentsInput struct {
	SiteID string `query:"site_id"`
}

func listExperimentsHandler(svc *experiments.ExperimentService) neutron.HandlerFunc[listExperimentsInput, []experiments.Experiment] {
	return func(ctx context.Context, input listExperimentsInput) ([]experiments.Experiment, error) {
		return emptyOnNil(svc.List(ctx, input.SiteID))
	}
}

type createExperimentInput struct {
	SiteID     string `json:"site_id"`
	Name       string `json:"name"`
	FlagKey    string `json:"flag_key"`
	GoalMetric string `json:"goal_metric"`
	GoalValue  string `json:"goal_value"`
	Variants   string `json:"variants"`
	MinSample  int    `json:"min_sample"`
}

func createExperimentHandler(svc *experiments.ExperimentService) neutron.HandlerFunc[createExperimentInput, experiments.Experiment] {
	return func(ctx context.Context, input createExperimentInput) (experiments.Experiment, error) {
		if input.SiteID == "" || input.FlagKey == "" {
			return experiments.Experiment{}, neutron.ErrBadRequest("site_id and flag_key required")
		}
		if err := experiments.ValidateExperimentDefinition(input.Variants, input.MinSample); err != nil {
			return experiments.Experiment{}, neutron.ErrBadRequest(err.Error())
		}
		e, err := svc.Create(ctx, input.SiteID, input.Name, input.FlagKey, input.GoalMetric, input.GoalValue, input.Variants, input.MinSample)
		if err != nil {
			return experiments.Experiment{}, err
		}
		return *e, nil
	}
}

type experimentExposeInput struct {
	ExperimentID string `json:"experiment_id"`
	UserID       string `json:"user_id"`
	Variant      string `json:"variant"`
}

func experimentExposeHandler(svc *experiments.ExperimentService) neutron.HandlerFunc[experimentExposeInput, neutron.Empty] {
	return func(ctx context.Context, input experimentExposeInput) (neutron.Empty, error) {
		siteID := ingest.SiteIDFromContext(ctx)
		if siteID == "" || input.ExperimentID == "" || input.UserID == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("experiment_id and user_id required")
		}
		return neutron.Empty{}, svc.RecordExposure(ctx, input.ExperimentID, siteID, input.UserID, input.Variant)
	}
}

type experimentConvertInput struct {
	ExperimentID string `json:"experiment_id"`
	UserID       string `json:"user_id"`
}

func experimentConvertHandler(svc *experiments.ExperimentService) neutron.HandlerFunc[experimentConvertInput, neutron.Empty] {
	return func(ctx context.Context, input experimentConvertInput) (neutron.Empty, error) {
		siteID := ingest.SiteIDFromContext(ctx)
		if siteID == "" || input.ExperimentID == "" || input.UserID == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("experiment_id and user_id required")
		}
		return neutron.Empty{}, svc.RecordConversion(ctx, input.ExperimentID, siteID, input.UserID)
	}
}

type experimentIDInput struct {
	ExperimentID string `path:"experiment_id"`
}

func startExperimentHandler(svc *experiments.ExperimentService) neutron.HandlerFunc[experimentIDInput, neutron.Empty] {
	return func(ctx context.Context, input experimentIDInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.Start(ctx, input.ExperimentID)
	}
}

func stopExperimentHandler(svc *experiments.ExperimentService) neutron.HandlerFunc[experimentIDInput, neutron.Empty] {
	return func(ctx context.Context, input experimentIDInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.Stop(ctx, input.ExperimentID)
	}
}

type experimentResultsInput struct {
	ExperimentID string `path:"experiment_id"`
	SiteID       string `query:"site_id"`
	// AllowEarly=true waives the planned-sample winner gate for this request.
	AllowEarly string `query:"allow_early"`
}

type experimentSampleSizeInput struct {
	Baseline float64 `query:"p1"`
	MDE      float64 `query:"mde"`
	Alpha    float64 `query:"alpha"`
	Power    float64 `query:"power"`
}

type experimentSampleSizeOutput struct {
	NPerArm       int64   `json:"n_per_arm"`
	Baseline      float64 `json:"baseline"`
	MDE           float64 `json:"mde"`
	Alpha         float64 `json:"alpha"`
	Power         float64 `json:"power"`
	AbsoluteDelta float64 `json:"absolute_delta"`
}

// experimentSampleSizeHandler surfaces the O09 design-time recommendation
// (DELEGATED_DECISIONS section 4, decision 4): baseline rate + MDE at the
// chosen alpha/power -> n per arm, the same calculation the fixtures
// verified against scipy-derived goldens (measured power 0.790 vs design
// 0.800 at the recommended n).
func experimentSampleSizeHandler() neutron.HandlerFunc[experimentSampleSizeInput, experimentSampleSizeOutput] {
	return func(ctx context.Context, in experimentSampleSizeInput) (experimentSampleSizeOutput, error) {
		alpha := in.Alpha
		if alpha == 0 {
			alpha = 0.05
		}
		power := in.Power
		if power == 0 {
			power = 0.80
		}
		if in.Baseline <= 0 || in.Baseline >= 1 {
			return experimentSampleSizeOutput{}, neutron.ErrBadRequest("p1 must be in (0, 1)")
		}
		if in.MDE <= 0 || in.Baseline+in.MDE >= 1 {
			return experimentSampleSizeOutput{}, neutron.ErrBadRequest("mde must be positive with p1+mde < 1 (absolute lift)")
		}
		if alpha <= 0 || alpha >= 1 || power <= 0 || power < 0.5 || power >= 1 {
			return experimentSampleSizeOutput{}, neutron.ErrBadRequest("alpha in (0,1), power in [0.5,1)")
		}
		n := experiments.SampleSizePerArm(in.Baseline, in.MDE, alpha, power)
		if n <= 0 {
			return experimentSampleSizeOutput{}, neutron.ErrBadRequest("no finite sample size for these inputs")
		}
		return experimentSampleSizeOutput{
			NPerArm: n, Baseline: in.Baseline, MDE: in.MDE,
			Alpha: alpha, Power: power, AbsoluteDelta: in.MDE,
		}, nil
	}
}

func experimentResultsHandler(svc *experiments.ExperimentService) neutron.HandlerFunc[experimentResultsInput, experiments.ExperimentResults] {
	return func(ctx context.Context, input experimentResultsInput) (experiments.ExperimentResults, error) {
		r, err := svc.ResultsWithOptions(ctx, input.ExperimentID, input.SiteID,
			experiments.ResultsOptions{AllowEarly: input.AllowEarly == "true"})
		if err != nil {
			return experiments.ExperimentResults{}, err
		}
		return *r, nil
	}
}

// --- Survey handlers ---

type listSurveysInput struct {
	SiteID string `query:"site_id"`
}

func listSurveysHandler(svc *surveys.SurveyService) neutron.HandlerFunc[listSurveysInput, []surveys.Survey] {
	return func(ctx context.Context, input listSurveysInput) ([]surveys.Survey, error) {
		return emptyOnNil(svc.List(ctx, input.SiteID))
	}
}

type createSurveyInput struct {
	SiteID     string `json:"site_id"`
	Name       string `json:"name"`
	Questions  string `json:"questions"`
	Appearance string `json:"appearance"`
	Targeting  string `json:"targeting"`
}

func createSurveyHandler(svc *surveys.SurveyService) neutron.HandlerFunc[createSurveyInput, surveys.Survey] {
	return func(ctx context.Context, input createSurveyInput) (surveys.Survey, error) {
		if input.SiteID == "" || input.Name == "" {
			return surveys.Survey{}, neutron.ErrBadRequest("site_id and name required")
		}
		s, err := svc.Create(ctx, input.SiteID, input.Name, input.Questions, input.Appearance, input.Targeting)
		if err != nil {
			return surveys.Survey{}, err
		}
		return *s, nil
	}
}

type surveyIDInput struct {
	SurveyID string `path:"survey_id"`
	SiteID   string `query:"site_id"`
}

func activateSurveyHandler(svc *surveys.SurveyService) neutron.HandlerFunc[surveyIDInput, neutron.Empty] {
	return func(ctx context.Context, input surveyIDInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.Activate(ctx, input.SurveyID)
	}
}

func closeSurveyHandler(svc *surveys.SurveyService) neutron.HandlerFunc[surveyIDInput, neutron.Empty] {
	return func(ctx context.Context, input surveyIDInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.Close(ctx, input.SurveyID)
	}
}

func surveyStatsHandler(svc *surveys.SurveyService) neutron.HandlerFunc[surveyIDInput, *surveys.Stats] {
	return func(ctx context.Context, input surveyIDInput) (*surveys.Stats, error) {
		return svc.Stats(ctx, input.SurveyID, input.SiteID)
	}
}

// surveyExposeHandler is the public exposure ping: the SDK reports that an
// active survey was shown to a reader. The entity is derived SERVER-side
// from the request IP/UA (or the hashed identify value when user_id is
// sent) - the caller never names its own identity, matching the analytics
// posture. Same bounds as respond (bounded body, strict decode).
func surveyExposeHandler(svc *surveys.SurveyService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")

		r.Body = http.MaxBytesReader(w, r.Body, publicFormMaxBodyBytes)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		var input surveyRespondInput
		if err := dec.Decode(&input); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
			return
		}
		var extra json.RawMessage
		if err := dec.Decode(&extra); err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "request body must contain exactly one JSON value")
			return
		}
		if input.SurveyID == "" || input.SiteID == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "survey_id and site_id required"})
			return
		}
		if err := svc.RecordExposure(r.Context(), input.SurveyID, input.SiteID, input.UserID,
			ingest.ClientIPFromContext(r.Context()), ingest.UserAgentFromContext(r.Context())); err != nil {
			// Same shape as respond: a gated refusal (unknown/inactive/cross-
			// site survey) is a 400 the SDK can drop quietly.
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}
}

type surveyResponsesInput struct {
	SurveyID string `path:"survey_id"`
	SiteID   string `query:"site_id"`
	Limit    int    `query:"limit"`
}

func surveyResponsesHandler(svc *surveys.SurveyService) neutron.HandlerFunc[surveyResponsesInput, []surveys.SurveyResponse] {
	return func(ctx context.Context, input surveyResponsesInput) ([]surveys.SurveyResponse, error) {
		return emptyOnNil(svc.ListResponses(ctx, input.SurveyID, input.SiteID, input.Limit))
	}
}

// publicFormMaxBodyBytes bounds the small JSON bodies public, unauthenticated
// form-style endpoints (survey responses, feedback) accept.
const publicFormMaxBodyBytes = 64 << 10 // 64 KiB

type surveyRespondInput struct {
	SurveyID   string         `json:"survey_id"`
	SiteID     string         `json:"site_id"`
	UserID     string         `json:"user_id"`
	ResponseID string         `json:"response_id"`
	Answers    map[string]any `json:"answers"`
}

// OBS-001/002/003: the decode error was ignored (malformed/truncated/wrongly
// typed JSON reached SubmitResponse with empty fields), a service error never
// called WriteHeader before the body (Go defaults to 200, so failures looked
// like success to anything checking HTTP status), and the response was built
// with raw %s string interpolation of err.Error() — a message containing a
// quote or backslash produced invalid JSON.
func surveyRespondHandler(svc *surveys.SurveyService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")

		r.Body = http.MaxBytesReader(w, r.Body, publicFormMaxBodyBytes)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		var input surveyRespondInput
		if err := dec.Decode(&input); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
			return
		}
		if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "request body must contain exactly one JSON object"})
			return
		}
		if input.SurveyID == "" || input.SiteID == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "survey_id and site_id required"})
			return
		}

		res, err := svc.SubmitResponse(r.Context(), input.SurveyID, input.SiteID, input.UserID,
			input.ResponseID, input.Answers,
			ingest.ClientIPFromContext(r.Context()), ingest.UserAgentFromContext(r.Context()))
		if err != nil {
			writeSurveyRespondError(w, err)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "response_id": res.ResponseID, "deduped": res.Deduped})
	}
}

// --- Report handlers ---

type listReportsInput struct {
	SiteID string `query:"site_id"`
}

func listReportsHandler(svc *reports.ReportService) neutron.HandlerFunc[listReportsInput, []reports.ReportSchedule] {
	return func(ctx context.Context, input listReportsInput) ([]reports.ReportSchedule, error) {
		return emptyOnNil(svc.List(ctx, input.SiteID))
	}
}

type createReportInput struct {
	SiteID     string `json:"site_id"`
	Name       string `json:"name"`
	Frequency  string `json:"frequency"`
	Recipients string `json:"recipients"`
}

func createReportHandler(svc *reports.ReportService) neutron.HandlerFunc[createReportInput, reports.ReportSchedule] {
	return func(ctx context.Context, input createReportInput) (reports.ReportSchedule, error) {
		if input.SiteID == "" || input.Recipients == "" {
			return reports.ReportSchedule{}, neutron.ErrBadRequest("site_id and recipients required")
		}
		r, err := svc.Create(ctx, input.SiteID, input.Name, input.Frequency, input.Recipients)
		if err != nil {
			return reports.ReportSchedule{}, err
		}
		return *r, nil
	}
}

type deleteReportInput struct {
	ScheduleID string `path:"schedule_id"`
}

func deleteReportHandler(svc *reports.ReportService) neutron.HandlerFunc[deleteReportInput, neutron.Empty] {
	return func(ctx context.Context, input deleteReportInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.Delete(ctx, input.ScheduleID)
	}
}

// --- Integration handlers ---

type listIntegrationsInput struct {
	SiteID string `query:"site_id"`
}

// integrationSummary is the API-safe view of an integration: never carries
// the raw Config, which can hold a Jira/GitHub API token, PagerDuty routing
// key, SMTP username/password, or Slack webhook URL. OBS-013: List sits on
// the plain JWT-only group (any authenticated role, including viewer), and
// used to return Config verbatim — a viewer could read credentials that work
// outside Observe entirely.
type integrationSummary struct {
	IntegrationID string `json:"integration_id"`
	SiteID        string `json:"site_id"`
	Name          string `json:"name"`
	IntType       string `json:"type"`
	Configured    bool   `json:"configured"`
	Enabled       string `json:"enabled"`
	CreatedAt     string `json:"created_at"`
}

func redactIntegration(in integrations.Integration) integrationSummary {
	return integrationSummary{
		IntegrationID: in.IntegrationID,
		SiteID:        in.SiteID,
		Name:          in.Name,
		IntType:       in.IntType,
		Configured:    in.Config != "" && in.Config != "{}",
		Enabled:       in.Enabled,
		CreatedAt:     in.CreatedAt,
	}
}

func listIntegrationsHandler(svc *integrations.IntegrationService) neutron.HandlerFunc[listIntegrationsInput, []integrationSummary] {
	return func(ctx context.Context, input listIntegrationsInput) ([]integrationSummary, error) {
		list, err := svc.List(ctx, input.SiteID)
		if err != nil {
			return nil, err
		}
		out := make([]integrationSummary, len(list))
		for i, in := range list {
			out[i] = redactIntegration(in)
		}
		return out, nil
	}
}

type createIntegrationInput struct {
	SiteID string `json:"site_id"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Config string `json:"config"`
}

func createIntegrationHandler(svc *integrations.IntegrationService) neutron.HandlerFunc[createIntegrationInput, integrationSummary] {
	return func(ctx context.Context, input createIntegrationInput) (integrationSummary, error) {
		if input.SiteID == "" || input.Type == "" {
			return integrationSummary{}, neutron.ErrBadRequest("site_id and type required")
		}
		i, err := svc.Create(ctx, input.SiteID, input.Name, input.Type, input.Config)
		if err != nil {
			return integrationSummary{}, err
		}
		return redactIntegration(*i), nil
	}
}

type deleteIntegrationInput struct {
	IntegrationID string `path:"integration_id"`
}

func deleteIntegrationHandler(svc *integrations.IntegrationService) neutron.HandlerFunc[deleteIntegrationInput, neutron.Empty] {
	return func(ctx context.Context, input deleteIntegrationInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.Delete(ctx, input.IntegrationID)
	}
}

type testIntegrationInput struct {
	IntegrationID string `path:"integration_id"`
}
type testIntegrationResponse struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

// errBadGateway reports a downstream/provider failure (a webhook the
// integration points at rejected or was unreachable) — 502, distinct from a
// bug on our side (500) or a bad request (400). Neutron has no built-in
// helper for this status; AppError's fields are all exported so it's a
// direct literal.
func errBadGateway(detail string) *neutron.AppError {
	return &neutron.AppError{
		Status: http.StatusBadGateway,
		Code:   "https://neutron.dev/errors/bad-gateway",
		Title:  "Bad Gateway",
		Detail: detail,
	}
}

// OBS-015: a failed test/replay delivery used to be returned as {ok:false} in
// a 200 body — a caller checking only HTTP status (the CLI, automation, any
// client following normal REST conventions) saw "success" for a delivery
// that never went out, and never retried or alerted.
func testIntegrationHandler(svc *integrations.IntegrationService) neutron.HandlerFunc[testIntegrationInput, testIntegrationResponse] {
	return func(ctx context.Context, input testIntegrationInput) (testIntegrationResponse, error) {
		if input.IntegrationID == "" {
			return testIntegrationResponse{}, neutron.ErrBadRequest("integration_id required")
		}
		if err := svc.Test(ctx, input.IntegrationID); err != nil {
			return testIntegrationResponse{}, errBadGateway(err.Error())
		}
		return testIntegrationResponse{OK: true, Message: "Test delivered"}, nil
	}
}

type listDeliveriesInput struct {
	IntegrationID string `path:"integration_id"`
	Limit         int    `query:"limit"`
}

func listDeliveriesHandler(svc *integrations.IntegrationService) neutron.HandlerFunc[listDeliveriesInput, []integrations.Delivery] {
	return func(ctx context.Context, input listDeliveriesInput) ([]integrations.Delivery, error) {
		if input.IntegrationID == "" {
			return nil, neutron.ErrBadRequest("integration_id required")
		}
		rows, err := svc.ListDeliveries(ctx, input.IntegrationID, input.Limit)
		if err != nil {
			return nil, err
		}
		if rows == nil {
			rows = []integrations.Delivery{}
		}
		return rows, nil
	}
}

type replayDeliveryInput struct {
	DeliveryID string `path:"delivery_id"`
}

func replayDeliveryHandler(svc *integrations.IntegrationService) neutron.HandlerFunc[replayDeliveryInput, testIntegrationResponse] {
	return func(ctx context.Context, input replayDeliveryInput) (testIntegrationResponse, error) {
		if input.DeliveryID == "" {
			return testIntegrationResponse{}, neutron.ErrBadRequest("delivery_id required")
		}
		if err := svc.Replay(ctx, input.DeliveryID); err != nil {
			return testIntegrationResponse{}, errBadGateway(err.Error())
		}
		return testIntegrationResponse{OK: true, Message: "Replay delivered"}, nil
	}
}

// --- Feedback handlers ---

func feedbackSubmitHandler(svc *feedback.FeedbackService, siteSvc *sites.SiteService, publicWriteLimiter *ingest.RateLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Audit F22: public, unauthenticated JSON route — bound before
		// decoding so a large body cannot be buffered whole.
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var input feedback.FeedbackInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		// R41 (round 4): the site must exist before a public write, and the
		// lookup failing must not become permission to write. The per-IP
		// budget was already consumed at the middleware; this is the
		// per-site quota.
		exists, err := siteSvc.Exists(r.Context(), input.SiteID)
		if err != nil {
			writeJSONError(w, http.StatusServiceUnavailable, "site validation temporarily unavailable")
			return
		}
		if !exists {
			writeJSONError(w, http.StatusNotFound, "site not found")
			return
		}
		if !publicWriteLimiter.Allow(input.SiteID, "") {
			w.Header().Set("Retry-After", "60")
			writeJSONError(w, http.StatusTooManyRequests, "submission rate limit exceeded")
			return
		}
		id, err := svc.Submit(r.Context(), input)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		fmt.Fprintf(w, `{"ok":true,"feedback_id":"%s"}`, id)
	}
}

type listFeedbackInput struct {
	SiteID string `query:"site_id"`
	From   string `query:"from"`
	To     string `query:"to"`
	Limit  int    `query:"limit"`
}

func listFeedbackHandler(svc *feedback.FeedbackService) neutron.HandlerFunc[listFeedbackInput, []feedback.FeedbackEntry] {
	return func(ctx context.Context, input listFeedbackInput) ([]feedback.FeedbackEntry, error) {
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		return emptyOnNil(svc.List(ctx, input.SiteID, from, to, input.Limit))
	}
}

// --- Saved views handlers ---

type listViewsInput struct {
	SiteID string `query:"site_id"`
}

func listViewsHandler(svc *views.ViewService) neutron.HandlerFunc[listViewsInput, []views.SavedView] {
	return func(ctx context.Context, input listViewsInput) ([]views.SavedView, error) {
		return emptyOnNil(svc.List(ctx, input.SiteID))
	}
}

type createViewInput struct {
	SiteID     string `json:"site_id"`
	Name       string `json:"name"`
	ViewConfig string `json:"view_config"`
}

func createViewHandler(svc *views.ViewService) neutron.HandlerFunc[createViewInput, views.SavedView] {
	return func(ctx context.Context, input createViewInput) (views.SavedView, error) {
		if input.SiteID == "" || input.Name == "" {
			return views.SavedView{}, neutron.ErrBadRequest("site_id and name required")
		}
		v, err := svc.Create(ctx, input.SiteID, input.Name, input.ViewConfig, "")
		if err != nil {
			return views.SavedView{}, err
		}
		return *v, nil
	}
}

type deleteViewInput struct {
	ViewID string `path:"view_id"`
}

func deleteViewHandler(svc *views.ViewService) neutron.HandlerFunc[deleteViewInput, neutron.Empty] {
	return func(ctx context.Context, input deleteViewInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.Delete(ctx, input.ViewID)
	}
}

// --- Release health handler ---

type releaseHealthInput struct {
	SiteID string `query:"site_id"`
	From   string `query:"from"`
	To     string `query:"to"`
}

func releaseHealthHandler(svc *obserrors.IssueService) neutron.HandlerFunc[releaseHealthInput, []obserrors.ReleaseHealth] {
	return func(ctx context.Context, input releaseHealthInput) ([]obserrors.ReleaseHealth, error) {
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		return emptyOnNil(svc.ReleaseHealthList(ctx, input.SiteID, from, to))
	}
}

// releaseHealthV2Handler is the new per-release crash-free + adoption +
// error-rate endpoint introduced in Wave 1 (B2 phase 1). It complements
// the legacy ReleaseHealthList (counts only) without removing it.
func releaseHealthV2Handler(svc *obserrors.ReleaseHealthService) neutron.HandlerFunc[releaseHealthInput, []obserrors.ReleaseStat] {
	return func(ctx context.Context, input releaseHealthInput) ([]obserrors.ReleaseStat, error) {
		if input.SiteID == "" {
			input.SiteID = "default"
		}
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		stats, err := svc.Health(ctx, input.SiteID, from.UnixMilli(), to.UnixMilli())
		if err != nil {
			return nil, err
		}
		if stats == nil {
			stats = []obserrors.ReleaseStat{}
		}
		return stats, nil
	}
}

type releaseSparklineInput struct {
	SiteID  string `query:"site_id"`
	Release string `query:"release"`
	Days    int    `query:"days"`
}

func releaseSparklineHandler(svc *obserrors.ReleaseHealthService) neutron.HandlerFunc[releaseSparklineInput, []obserrors.ReleaseSparklinePoint] {
	return func(ctx context.Context, input releaseSparklineInput) ([]obserrors.ReleaseSparklinePoint, error) {
		if input.SiteID == "" {
			input.SiteID = "default"
		}
		if input.Release == "" {
			return []obserrors.ReleaseSparklinePoint{}, neutron.ErrBadRequest("release required")
		}
		days := input.Days
		if days <= 0 {
			days = 14
		}
		points, err := svc.Sparkline(ctx, input.SiteID, input.Release, days)
		if err != nil {
			return nil, err
		}
		if points == nil {
			points = []obserrors.ReleaseSparklinePoint{}
		}
		return points, nil
	}
}

// --- Log handlers ---

type logIngestResponse struct {
	OK    bool   `json:"ok"`
	LogID string `json:"log_id"`
}

func logIngestHandler(svc *logs.LogService) neutron.HandlerFunc[logs.LogInput, logIngestResponse] {
	return func(ctx context.Context, input logs.LogInput) (logIngestResponse, error) {
		// Audit F07: bind to the authenticated key's site; a mismatched body
		// site_id is rejected (it also selects masking pipelines, so trusting
		// it would let a key for site A write under site B's privacy policy).
		siteID, err := ingest.BoundSite(ctx, input.SiteID)
		if err != nil {
			return logIngestResponse{}, neutron.ErrForbidden(err.Error())
		}
		input.SiteID = siteID
		id, err := svc.IngestLog(ctx, input)
		if err != nil {
			return logIngestResponse{}, err
		}
		return logIngestResponse{OK: true, LogID: id}, nil
	}
}

type logBatchInput struct {
	Logs []logs.LogInput `json:"logs"`
}

type logBatchResponse struct {
	OK       bool `json:"ok"`
	Accepted int  `json:"accepted"`
	Rejected int  `json:"rejected"`
}

func logIngestBatchHandler(svc *logs.LogService) neutron.HandlerFunc[logBatchInput, logBatchResponse] {
	return func(ctx context.Context, input logBatchInput) (logBatchResponse, error) {
		// Audit F07: bind EVERY entry before writing any of them, so a
		// mixed-site batch performs zero writes instead of a poisoned prefix.
		for i := range input.Logs {
			siteID, err := ingest.BoundSite(ctx, input.Logs[i].SiteID)
			if err != nil {
				return logBatchResponse{}, neutron.ErrForbidden(err.Error())
			}
			input.Logs[i].SiteID = siteID
		}
		result, err := svc.IngestLogs(ctx, input.Logs)
		if err != nil {
			// Audit F13: a storage failure is retryable, not the client's
			// fault — 503 (not the default 500) tells a well-behaved batch
			// logger to re-send the whole batch later. An oversized batch is
			// a 400 protocol error. Stable per-item ids for partial-commit
			// retries are a protocol change deferred with F12.
			if errors.Is(err, logs.ErrBatchTooLarge) {
				return logBatchResponse{}, neutron.ErrBadRequest(err.Error())
			}
			return logBatchResponse{}, &neutron.AppError{
				Status: http.StatusServiceUnavailable,
				Title:  "Service Unavailable",
				Detail: "log batch persistence failed; retry the batch",
			}
		}
		return logBatchResponse{OK: true, Accepted: result.Accepted, Rejected: result.Rejected}, nil
	}
}

type logSearchInput struct {
	SiteID  string `query:"site_id"`
	From    string `query:"from"`
	To      string `query:"to"`
	Level   string `query:"level"`
	Service string `query:"service"`
	Query   string `query:"q"`
	Limit   int    `query:"limit"`
	Offset  int    `query:"offset"`
	// LQ is the log query language expression and Cursor its keyset page
	// token; see logs_ql_handlers.go. Absent LQ leaves the search untouched.
	LQ     string `query:"lq"`
	Cursor string `query:"cursor"`
}

func logSearchHandler(svc *logs.LogService) neutron.HandlerFunc[logSearchInput, any] {
	return func(ctx context.Context, input logSearchInput) (any, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		if strings.TrimSpace(input.LQ) != "" {
			return logSearchQL(ctx, svc, input, from, to)
		}
		out, err := svc.SearchLogs(ctx, input.SiteID, from, to, input.Level, input.Service, input.Query, input.Limit, input.Offset)
		return emptyOnNil(out, guardmap.HTTPError(err))
	}
}

type logStatsInput struct {
	SiteID string `query:"site_id"`
	From   string `query:"from"`
	To     string `query:"to"`
}

func logStatsHandler(svc *logs.LogService) neutron.HandlerFunc[logStatsInput, []logs.LevelCount] {
	return func(ctx context.Context, input logStatsInput) ([]logs.LevelCount, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		out, err := svc.LogStats(ctx, input.SiteID, from, to)
		return emptyOnNil(out, guardmap.HTTPError(err))
	}
}

type logHistogramInput struct {
	SiteID   string `query:"site_id"`
	From     string `query:"from"`
	To       string `query:"to"`
	BucketMs int64  `query:"bucket_ms"`
}

func logHistogramHandler(svc *logs.LogService) neutron.HandlerFunc[logHistogramInput, []logs.HistogramBucket] {
	return func(ctx context.Context, input logHistogramInput) ([]logs.HistogramBucket, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		out, err := svc.Histogram(ctx, input.SiteID, from, to, input.BucketMs)
		return emptyOnNil(out, guardmap.HTTPError(err))
	}
}

// writeSSE writes one SSE frame under a fresh bounded write deadline and
// flushes it (R16, round 4). The dashboard server carries a total
// WriteTimeout (10s default in the vendored app); without renewing the
// deadline per frame, every long-lived stream dies on its first write after
// the connection's deadline passes — the 25s keepalive made disconnects
// routine. The per-write deadline stays finite so a stalled client cannot
// pin the handler forever. Middleware wrappers must implement
// Unwrap() http.ResponseWriter (the neutron router's do) for
// http.NewResponseController to reach the real connection.
func writeSSE(w http.ResponseWriter, frame string) error {
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return fmt.Errorf("set stream deadline: %w", err)
	}
	if _, err := io.WriteString(w, frame); err != nil {
		return err
	}
	return rc.Flush()
}

// logStreamHandler returns a Server-Sent Events handler that streams new logs
// for the given site_id as they arrive.
//
// R10 (round 4): an open stream no longer outlives its session. The handler
// captured identity at connect and never looked again, so a revoked
// principal kept receiving future logs until it hung up. The stream now
// revalidates the principal's token_version on a 30s ticker and closes as
// soon as revocation, role change, or password reset lands. The 2-minute
// stream ticket remains a connection-opening credential only — its TTL was
// never a stream lifetime.
func logStreamHandler(svc *logs.LogService, authSvc *auth.AuthService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		siteID := r.URL.Query().Get("site_id")
		if siteID == "" {
			http.Error(w, "site_id required", http.StatusBadRequest)
			return
		}

		sub, expectedTV := "", int64(-1)
		if claims, cerr := neutronauth.ClaimsFromContext(r.Context()); cerr == nil {
			if s, ok := claims["sub"].(string); ok {
				sub = s
			}
			// claimTV: same UseNumber trap as stream-ticket — the bare
			// float64 assertion never fired, so the tv label was always -1.
			if tv, ok := claimTV(claims["tv"]); ok {
				expectedTV = tv
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")

		subscription := svc.Bx.Subscribe(siteID)
		defer svc.Bx.Close(subscription)

		// Hello event so clients know the stream is open.
		if err := writeSSE(w, ": connected\n\n"); err != nil {
			return
		}

		keepalive := time.NewTicker(25 * time.Second)
		defer keepalive.Stop()
		recheck := time.NewTicker(30 * time.Second)
		defer recheck.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-keepalive.C:
				if err := writeSSE(w, ": ping\n\n"); err != nil {
					return
				}
			case <-recheck.C:
				// R10: fail CLOSED on a recheck error — an unreadable
				// principal store must not read as "still valid".
				if sub == "" {
					continue
				}
				checkCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				currentTV, err := authSvc.CurrentTokenVersion(checkCtx, sub)
				cancel()
				if err != nil || currentTV != expectedTV {
					return
				}
			case log, ok := <-subscription.Ch:
				if !ok {
					return
				}
				raw, err := json.Marshal(log)
				if err != nil {
					continue
				}
				if err := writeSSE(w, "data: "+string(raw)+"\n\n"); err != nil {
					return
				}
			}
		}
	}
}

// --- Goal handlers ---

type listGoalsInput struct {
	CohortID string `query:"cohort_id"`
	SiteID   string `query:"site_id"`
	From     string `query:"from"`
	To       string `query:"to"`
}

func listGoalsHandler(svc *query.StatsService) neutron.HandlerFunc[listGoalsInput, []query.GoalConversion] {
	return func(ctx context.Context, input listGoalsInput) ([]query.GoalConversion, error) {
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		return emptyOnNil(svc.GoalConversions(ctx, input.SiteID, from, to, input.CohortID))
	}
}

// createGoalInput carries both the matcher (goal_value — the pathname or
// event_type a conversion is recognised by) and the money a conversion is
// worth (value_minor + currency). The two `value` names are unfortunately
// close; goal_value predates the money by a year.
type createGoalInput struct {
	SiteID    string `json:"site_id"`
	Name      string `json:"name"`
	GoalType  string `json:"goal_type"`
	GoalValue string `json:"goal_value"`
	// ValueMinor is an integer count of Currency's ISO-4217 minor units —
	// cents for USD, whole yen for JPY. Never a decimal: see
	// internal/query/money.go.
	ValueMinor    int64  `json:"value_minor"`
	Currency      string `json:"currency"`
	ValueSource   string `json:"value_source"`
	ValueProperty string `json:"value_property"`
}

func (in createGoalInput) goal() query.Goal {
	return query.Goal{
		SiteID: in.SiteID, Name: in.Name, GoalType: in.GoalType, GoalValue: in.GoalValue,
		ValueMinor: in.ValueMinor, Currency: in.Currency,
		ValueSource: in.ValueSource, ValueProperty: in.ValueProperty,
	}
}

func createGoalHandler(svc *query.StatsService) neutron.HandlerFunc[createGoalInput, query.Goal] {
	return func(ctx context.Context, input createGoalInput) (query.Goal, error) {
		if input.SiteID == "" || input.Name == "" || input.GoalValue == "" {
			return query.Goal{}, neutron.ErrBadRequest("site_id, name, and goal_value required")
		}
		g, err := svc.CreateGoal(ctx, input.goal())
		if err != nil {
			return query.Goal{}, goalValueError(err)
		}
		return *g, nil
	}
}

type updateGoalInput struct {
	GoalID string `path:"goal_id"`
	createGoalInput
}

// updateGoalHandler exists so a goal created before goals could carry money
// can be given a value in place. Without it the only route to a valued goal
// would be delete-and-recreate, and the delete has no endpoint either.
func updateGoalHandler(svc *query.StatsService) neutron.HandlerFunc[updateGoalInput, query.Goal] {
	return func(ctx context.Context, input updateGoalInput) (query.Goal, error) {
		if input.SiteID == "" || input.GoalID == "" {
			return query.Goal{}, neutron.ErrBadRequest("site_id and goal_id required")
		}
		g, err := svc.UpdateGoal(ctx, input.SiteID, input.GoalID, input.goal())
		if err != nil {
			return query.Goal{}, goalValueError(err)
		}
		return *g, nil
	}
}

type deleteGoalInput struct {
	GoalID string `path:"goal_id"`
	SiteID string `query:"site_id"`
}

func deleteGoalHandler(svc *query.StatsService) neutron.HandlerFunc[deleteGoalInput, neutron.Empty] {
	return func(ctx context.Context, input deleteGoalInput) (neutron.Empty, error) {
		if input.SiteID == "" || input.GoalID == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("site_id and goal_id required")
		}
		return neutron.Empty{}, svc.DeleteGoal(ctx, input.SiteID, input.GoalID)
	}
}

// goalValueError turns a validation failure from query.ValidateGoalValue into
// a 400 rather than a 500. Those messages name the offending field, so they
// are the whole diagnosis for the caller; a bare 500 would not be.
func goalValueError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, marker := range []string{"value_source", "value_minor", "currency", "value_property", "not found"} {
		if strings.Contains(msg, marker) {
			if strings.Contains(msg, "not found") {
				return neutron.ErrNotFound("goal not found")
			}
			return neutron.ErrBadRequest(msg)
		}
	}
	return err
}

// --- Uptime monitor handlers ---

type listMonitorsInput struct {
	SiteID string `query:"site_id"`
}

func listMonitorsHandler(svc *monitoring.UptimeService) neutron.HandlerFunc[listMonitorsInput, []monitoring.Monitor] {
	return func(ctx context.Context, input listMonitorsInput) ([]monitoring.Monitor, error) {
		return emptyOnNil(svc.ListMonitors(ctx, input.SiteID))
	}
}

type createMonitorInput struct {
	SiteID string `json:"site_id"`
	Name   string `json:"name"`
	URL    string `json:"url"`
	Method string `json:"method"`
	// Enabled distinguishes omission (defaults to true) from an explicit
	// false (R20, round 4): a disabled monitor used to be impossible to
	// create — the service silently flipped it on.
	Enabled        *bool `json:"enabled"`
	IntervalSecs   int   `json:"interval_secs"`
	ExpectedStatus int   `json:"expected_status"`
}

func createMonitorHandler(svc *monitoring.UptimeService) neutron.HandlerFunc[createMonitorInput, monitoring.Monitor] {
	return func(ctx context.Context, input createMonitorInput) (monitoring.Monitor, error) {
		if input.SiteID == "" || input.URL == "" {
			return monitoring.Monitor{}, neutron.ErrBadRequest("site_id and url required")
		}
		m := monitoring.Monitor{
			SiteID: input.SiteID, Name: input.Name, URL: input.URL, Method: input.Method,
			IntervalSecs: input.IntervalSecs, ExpectedStatus: input.ExpectedStatus,
			// R20: the default is applied once, here at the boundary; the
			// service preserves exactly what it is given.
			Enabled: input.Enabled == nil || *input.Enabled,
		}
		created, err := svc.CreateMonitor(ctx, m)
		if err != nil {
			if verr := monitoring.ValidateMonitor(m); verr != nil {
				return monitoring.Monitor{}, neutron.ErrBadRequest(verr.Error())
			}
			return monitoring.Monitor{}, err
		}
		return *created, nil
	}
}

type monitorResultsInput struct {
	MonitorID string `path:"monitor_id"`
	SiteID    string `query:"site_id"`
	Limit     int    `query:"limit"`
}

func monitorResultsHandler(svc *monitoring.UptimeService) neutron.HandlerFunc[monitorResultsInput, []monitoring.MonitorResult] {
	return func(ctx context.Context, input monitorResultsInput) ([]monitoring.MonitorResult, error) {
		return emptyOnNil(svc.ListResults(ctx, input.MonitorID, input.Limit))
	}
}

type deleteMonitorInput struct {
	MonitorID string `path:"monitor_id"`
	SiteID    string `query:"site_id"`
}

func deleteMonitorHandler(svc *monitoring.UptimeService) neutron.HandlerFunc[deleteMonitorInput, neutron.Empty] {
	return func(ctx context.Context, input deleteMonitorInput) (neutron.Empty, error) {
		if input.SiteID == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("site_id required")
		}
		return neutron.Empty{}, svc.DeleteMonitor(ctx, input.SiteID, input.MonitorID)
	}
}

// --- Cron monitor handlers ---

type listCronsInput struct {
	SiteID string `query:"site_id"`
}

func listCronsHandler(svc *monitoring.CronService) neutron.HandlerFunc[listCronsInput, []monitoring.CronMonitor] {
	return func(ctx context.Context, input listCronsInput) ([]monitoring.CronMonitor, error) {
		crons, err := svc.ListCrons(ctx, input.SiteID)
		if err != nil {
			return nil, err
		}
		// R06 (round 4): a ping token is a heartbeat credential. The listing
		// is viewer-readable, so the token is stripped for anyone below
		// editor — a viewer must not be able to lift it from a read-only
		// response and post successful heartbeats outside RBAC. Creation
		// (editor-only) remains the one-time reveal; rotation is delete +
		// recreate.
		if auth.RoleFromContext(ctx) != auth.RoleEditor && auth.RoleFromContext(ctx) != auth.RoleAdmin {
			for i := range crons {
				crons[i].PingToken = ""
			}
		}
		if crons == nil {
			crons = []monitoring.CronMonitor{}
		}
		return crons, nil
	}
}

type createCronInput struct {
	SiteID string `json:"site_id"`
	Name   string `json:"name"`
	// Slug is the URL-safe identifier a heartbeat's POST
	// /api/v1/checkin/{site_id}/{slug} matched against — defaults to a
	// slugified Name when omitted. Never set: every monitor created via
	// this endpoint got slug='' (CreateCron inserts CronMonitor.Slug
	// verbatim, never derives it), so no heartbeat could ever match a
	// monitor created this way. Fixed here rather than left for callers
	// to work around, since RecordCheckin's lookup is strictly by slug.
	Slug string `json:"slug"`
	// Enabled distinguishes omission (defaults to true) from an explicit
	// false (R20, round 4).
	Enabled     *bool  `json:"enabled"`
	Schedule    string `json:"schedule"`
	GracePeriod int    `json:"grace_period"`
}

// slugify lowercases and replaces runs of non-alphanumeric characters with
// a single hyphen, trimming leading/trailing hyphens. Good enough for
// human-entered monitor names ("Usage Sync" -> "usage-sync"); doesn't need
// to be collision-proof since cron monitor slugs are chosen by an editor,
// not user-supplied at scale.
func slugify(s string) string {
	var b strings.Builder
	prevHyphen := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevHyphen = false
		} else if !prevHyphen && b.Len() > 0 {
			b.WriteByte('-')
			prevHyphen = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}

func createCronHandler(svc *monitoring.CronService) neutron.HandlerFunc[createCronInput, monitoring.CronMonitor] {
	return func(ctx context.Context, input createCronInput) (monitoring.CronMonitor, error) {
		if input.SiteID == "" || input.Name == "" {
			return monitoring.CronMonitor{}, neutron.ErrBadRequest("site_id and name required")
		}
		slug := input.Slug
		if slug == "" {
			slug = slugify(input.Name)
		}
		cm := monitoring.CronMonitor{
			SiteID: input.SiteID, Name: input.Name, Slug: slug,
			// R20: default once at the boundary; the service preserves it.
			Enabled:  input.Enabled == nil || *input.Enabled,
			Schedule: input.Schedule, GracePeriod: input.GracePeriod,
		}
		c, err := svc.CreateCron(ctx, cm)
		if err != nil {
			if verr := monitoring.ValidateCron(cm); verr != nil {
				return monitoring.CronMonitor{}, neutron.ErrBadRequest(verr.Error())
			}
			return monitoring.CronMonitor{}, err
		}
		return *c, nil
	}
}

// retiredCronCheckinHandler answers the removed legacy slug check-in routes
// with 410 (R05, round 4). No check-in is recorded and no incident hook can
// fire from these routes; the message tells the caller where the real
// endpoint is.
func retiredCronCheckinHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSONError(w, http.StatusGone,
		"slug check-ins are retired; use this monitor's token-based ping URL (/api/v1/checkin/token/{ping_token})")
}

type deleteCronInput struct {
	CronID string `path:"cron_id"`
	SiteID string `query:"site_id"`
}

func deleteCronHandler(svc *monitoring.CronService) neutron.HandlerFunc[deleteCronInput, neutron.Empty] {
	return func(ctx context.Context, input deleteCronInput) (neutron.Empty, error) {
		if input.SiteID == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("site_id required")
		}
		return neutron.Empty{}, svc.DeleteCron(ctx, input.SiteID, input.CronID)
	}
}

// cronCheckinByTokenHandler records a heartbeat for the cron identified by its
// opaque ping token. Unauthenticated by design (heartbeats come from arbitrary
// job runners) but the token — not a guessable site/slug — is the bearer secret.
func cronCheckinByTokenHandler(svc *monitoring.CronService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("ping_token")
		if err := svc.RecordCheckinByToken(r.Context(), token, "ok", 0); err != nil {
			if errors.Is(err, monitoring.ErrCronNotFound) {
				http.Error(w, "not found", http.StatusNotFound)
			} else {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}
}

// --- Dashboard handlers ---

type listDashboardsInput struct {
	SiteID string `query:"site_id"`
}

func listDashboardsHandler(svc *dashboards.DashboardService) neutron.HandlerFunc[listDashboardsInput, []dashboards.Dashboard] {
	return func(ctx context.Context, input listDashboardsInput) ([]dashboards.Dashboard, error) {
		return emptyOnNil(svc.List(ctx, input.SiteID))
	}
}

type createDashboardInput struct {
	SiteID      string `json:"site_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

func createDashboardHandler(svc *dashboards.DashboardService) neutron.HandlerFunc[createDashboardInput, dashboards.Dashboard] {
	return func(ctx context.Context, input createDashboardInput) (dashboards.Dashboard, error) {
		if input.SiteID == "" || input.Name == "" {
			return dashboards.Dashboard{}, neutron.ErrBadRequest("site_id and name required")
		}
		d, err := svc.Create(ctx, input.SiteID, input.Name, input.Description, "")
		if err != nil {
			return dashboards.Dashboard{}, err
		}
		return *d, nil
	}
}

type getDashboardInput struct {
	DashboardID string `path:"dashboard_id"`
}

type dashboardDetail struct {
	dashboards.Dashboard
	Panels []dashboards.Panel `json:"panels"`
}

func getDashboardHandler(svc *dashboards.DashboardService) neutron.HandlerFunc[getDashboardInput, dashboardDetail] {
	return func(ctx context.Context, input getDashboardInput) (dashboardDetail, error) {
		d, err := svc.Get(ctx, input.DashboardID)
		if err != nil {
			// A store failure is a 5xx, not a silent 404 (audit F27).
			return dashboardDetail{}, err
		}
		if d == nil {
			return dashboardDetail{}, neutron.ErrNotFound("dashboard not found")
		}
		// Audit F27: a panel-listing failure must not collapse into an
		// empty-but-successful dashboard.
		panels, err := svc.ListPanels(ctx, input.DashboardID)
		if err != nil {
			return dashboardDetail{}, err
		}
		if panels == nil {
			panels = []dashboards.Panel{}
		}
		return dashboardDetail{Dashboard: *d, Panels: panels}, nil
	}
}

type addPanelInput struct {
	DashboardID string `path:"dashboard_id"`
	PanelType   string `json:"panel_type"`
	Title       string `json:"title"`
	QueryType   string `json:"query_type"`
	QueryConfig string `json:"query_config"`
	PositionX   string `json:"position_x"`
	PositionY   string `json:"position_y"`
	Width       string `json:"width"`
	Height      string `json:"height"`
}

func addPanelHandler(svc *dashboards.DashboardService) neutron.HandlerFunc[addPanelInput, dashboards.Panel] {
	return func(ctx context.Context, input addPanelInput) (dashboards.Panel, error) {
		panel := dashboards.Panel{
			PanelType: input.PanelType, Title: input.Title,
			QueryType: input.QueryType, QueryConfig: input.QueryConfig,
			PositionX: input.PositionX, PositionY: input.PositionY,
			Width: input.Width, Height: input.Height,
		}
		p, err := svc.AddPanel(ctx, input.DashboardID, panel)
		if err != nil {
			return dashboards.Panel{}, err
		}
		return *p, nil
	}
}

type updatePanelLayoutInput struct {
	DashboardID string `path:"dashboard_id"`
	PanelID     string `path:"panel_id"`
	PositionX   string `json:"position_x"`
	PositionY   string `json:"position_y"`
	Width       string `json:"width"`
	Height      string `json:"height"`
}

func updatePanelLayoutHandler(svc *dashboards.DashboardService) neutron.HandlerFunc[updatePanelLayoutInput, neutron.Empty] {
	return func(ctx context.Context, input updatePanelLayoutInput) (neutron.Empty, error) {
		if input.PanelID == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("panel_id required")
		}
		// Fetch existing to preserve type/title/query fields.
		panels, err := svc.ListPanels(ctx, input.DashboardID)
		if err != nil {
			return neutron.Empty{}, err
		}
		var target *dashboards.Panel
		for i := range panels {
			if panels[i].PanelID == input.PanelID {
				target = &panels[i]
				break
			}
		}
		if target == nil {
			return neutron.Empty{}, neutron.ErrBadRequest("panel not found")
		}
		if input.PositionX != "" {
			target.PositionX = input.PositionX
		}
		if input.PositionY != "" {
			target.PositionY = input.PositionY
		}
		if input.Width != "" {
			target.Width = input.Width
		}
		if input.Height != "" {
			target.Height = input.Height
		}
		target.DashboardID = input.DashboardID
		if err := svc.UpdatePanel(ctx, *target); err != nil {
			// R36: a rejected layout value (nonnumeric/out-of-range) is a
			// caller error, not a backend failure.
			if verr := dashboards.ValidatePanel(target); verr != nil {
				return neutron.Empty{}, neutron.ErrBadRequest(verr.Error())
			}
			return neutron.Empty{}, err
		}
		return neutron.Empty{}, nil
	}
}

type deleteDashboardInput struct {
	DashboardID string `path:"dashboard_id"`
}

func deleteDashboardHandler(svc *dashboards.DashboardService) neutron.HandlerFunc[deleteDashboardInput, neutron.Empty] {
	return func(ctx context.Context, input deleteDashboardInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.Delete(ctx, input.DashboardID)
	}
}

type executePanelInput struct {
	DashboardID string `path:"dashboard_id"`
	PanelID     string `path:"panel_id"`
	SiteID      string `json:"site_id"`
	From        string `json:"from"`
	To          string `json:"to"`
}

func executePanelHandler(svc *dashboards.DashboardService) neutron.HandlerFunc[executePanelInput, any] {
	return func(ctx context.Context, input executePanelInput) (any, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		if _, _, err := dashboards.PanelTimeRange(input.From, input.To); err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		panels, err := svc.ListPanels(ctx, input.DashboardID)
		if err != nil {
			return nil, err
		}
		for _, p := range panels {
			if p.PanelID == input.PanelID {
				return svc.ExecutePanel(ctx, input.SiteID, p, input.From, input.To)
			}
		}
		return nil, neutron.ErrNotFound("panel not found")
	}
}

// --- Replay handlers ---

func replayIngestHandler(svc *replays.ReplayService) neutron.HandlerFunc[replays.IngestInput, map[string]string] {
	return func(ctx context.Context, input replays.IngestInput) (map[string]string, error) {
		// Audit F07: bind to the authenticated key's site; the service also
		// enforces replay ownership against this site (F08).
		siteID, err := ingest.BoundSite(ctx, input.SiteID)
		if err != nil {
			return nil, neutron.ErrForbidden(err.Error())
		}
		input.SiteID = siteID
		res, err := svc.Ingest(ctx, input)
		if err != nil {
			if errors.Is(err, replays.ErrCrossSiteReplay) {
				return nil, neutron.ErrForbidden(err.Error())
			}
			if errors.Is(err, replays.ErrBatchIDReuse) || errors.Is(err, replays.ErrV2BatchNeedsReplayID) {
				return nil, neutron.ErrConflict(err.Error())
			}
			return nil, err
		}
		out := map[string]string{"ok": "true", "replay_id": res.ReplayID}
		if res.Deduped {
			out["deduped"] = "true"
		}
		return out, nil
	}
}

type listReplaysInput struct {
	SiteID string `query:"site_id"`
	From   string `query:"from"`
	To     string `query:"to"`
	Limit  int    `query:"limit"`
	Offset int    `query:"offset"`
	// Optional filters (see parseReplayFilter).
	HasErrors   string `query:"has_errors"`
	MinDuration string `query:"min_duration"`
	URLContains string `query:"url_contains"`
	DistinctID  string `query:"distinct_id"`
}

func listReplaysHandler(svc *replays.ReplayService) neutron.HandlerFunc[listReplaysInput, []replays.ReplaySession] {
	return func(ctx context.Context, input listReplaysInput) ([]replays.ReplaySession, error) {
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		filter, err := parseReplayFilter(input.HasErrors, input.MinDuration, input.URLContains, input.DistinctID)
		if err != nil {
			return nil, err
		}
		rows, err := svc.ListReplaysFiltered(ctx, input.SiteID, from, to, input.Limit, input.Offset, filter)
		return emptyOnNil(rows, err)
	}
}

type getReplayInput struct {
	ReplayID string `path:"replay_id"`
}

func getReplayHandler(svc *replays.ReplayService) neutron.HandlerFunc[getReplayInput, []replays.ReplayEvent] {
	return func(ctx context.Context, input getReplayInput) ([]replays.ReplayEvent, error) {
		return emptyOnNil(svc.GetReplayEvents(ctx, input.ReplayID))
	}
}

// --- Heatmap handlers ---

type queryHeatmapInput struct {
	SiteID string `query:"site_id"`
	URL    string `query:"url"`
	From   string `query:"from"`
	To     string `query:"to"`
}

func queryHeatmapHandler(svc *heatmaps.Service) neutron.HandlerFunc[queryHeatmapInput, []heatmaps.Click] {
	return func(ctx context.Context, input queryHeatmapInput) ([]heatmaps.Click, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		if input.URL == "" {
			return nil, neutron.ErrBadRequest("url required")
		}
		from, to, err := parseTimeRange(input.From, input.To)
		if err != nil {
			return nil, neutron.ErrBadRequest(err.Error())
		}
		clicks, err := svc.Query(ctx, input.SiteID, input.URL, from.UnixMilli(), to.UnixMilli())
		if err != nil {
			return nil, err
		}
		if clicks == nil {
			clicks = []heatmaps.Click{}
		}
		return clicks, nil
	}
}

type replayIssuesInput struct {
	ReplayID string `path:"replay_id"`
	SiteID   string `query:"site_id"`
}

func replayIssuesHandler(svc *obserrors.IssueService) neutron.HandlerFunc[replayIssuesInput, []obserrors.Issue] {
	return func(ctx context.Context, input replayIssuesInput) ([]obserrors.Issue, error) {
		if input.SiteID == "" {
			input.SiteID = "default"
		}
		return emptyOnNil(svc.IssuesByReplay(ctx, input.SiteID, input.ReplayID))
	}
}

// --- Link handlers ---

type listLinksInput struct {
	SiteID string `query:"site_id"`
}

func listLinksHandler(svc *tracking.LinkService) neutron.HandlerFunc[listLinksInput, []tracking.TrackedLink] {
	return func(ctx context.Context, input listLinksInput) ([]tracking.TrackedLink, error) {
		return emptyOnNil(svc.ListLinks(ctx, "default", input.SiteID))
	}
}

type createLinkInput struct {
	SiteID      string `json:"site_id"`
	Name        string `json:"name"`
	Destination string `json:"destination"`
}

func createLinkHandler(svc *tracking.LinkService) neutron.HandlerFunc[createLinkInput, tracking.TrackedLink] {
	return func(ctx context.Context, input createLinkInput) (tracking.TrackedLink, error) {
		if input.SiteID == "" || input.Destination == "" {
			return tracking.TrackedLink{}, neutron.ErrBadRequest("site_id and destination required")
		}
		link, err := svc.CreateLink(ctx, "default", input.SiteID, input.Name, input.Destination)
		if err != nil {
			return tracking.TrackedLink{}, err
		}
		return link, nil
	}
}

// --- Source map upload handler ---

// apiKeyOrEditorJWT lets a route accept either the site-scoped ingest API
// key (X-API-Key) or an editor+ JWT session, for write actions that need to
// work from both CI (no interactive login) and the dashboard. On the API
// key path, site_id is resolved from the validated key and stored in
// context — handlers must read it from there (ingest.SiteIDFromContext),
// never from a client-supplied field, exactly like every other ingest
// route.
func apiKeyOrEditorJWT(
	authSvc *auth.AuthService,
	defaultSiteID string,
	jwtMW neutron.Middleware,
	requireEditor neutron.Middleware,
) neutron.Middleware {
	return func(next http.Handler) http.Handler {
		editorOnly := jwtMW(requireEditor(next))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("X-API-Key")
			if key == "" {
				editorOnly.ServeHTTP(w, r)
				return
			}
			validated, err := authSvc.ValidateAPIKey(r.Context(), key)
			if err != nil {
				// R12 (round 4): same absence-vs-outage split as the ingest
				// middleware — a store outage is retryable (503), not a
				// credential verdict (401).
				if errors.Is(err, auth.ErrAuthUnavailable) {
					w.Header().Set("Retry-After", "5")
					writeJSONError(w, http.StatusServiceUnavailable, "authentication temporarily unavailable")
					return
				}
				neutron.WriteError(w, r, neutron.ErrUnauthorized(err.Error()))
				return
			}
			// R07 (round 4): uploading source maps is a publication
			// capability, not telemetry — the browser-published ingest key
			// must not carry it. CI mints a dedicated publish key
			// (POST /api/v1/sites/{id}/keys with scopes:["publish"]).
			if !auth.HasScope(validated.Scopes, auth.ScopePublish) {
				neutron.WriteError(w, r, neutron.ErrForbidden("api key lacks the publish capability"))
				return
			}
			ctx := ingest.WithSiteID(r.Context(), validated.SiteID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func srcmapUploadHandler(svc *sourcemaps.SourceMapService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Audit F22: bound the WHOLE multipart body and parse it explicitly
		// BEFORE any FormValue/FormFile call. FormValue triggers parsing of
		// the entire request (spooling oversized parts to disk) first, so
		// the old per-file check only ran after the damage. The body cap
		// covers the 8 MiB file cap plus bounded metadata overhead.
		const maxSourcemap = 8 * 1024 * 1024 // Same accepted budget as resolver
		const maxMultipart = 12 * 1024 * 1024
		r.Body = http.MaxBytesReader(w, r.Body, maxMultipart)
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "upload too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "invalid multipart upload", http.StatusBadRequest)
			}
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		siteID := r.FormValue("site_id")
		if ctxSiteID := ingest.SiteIDFromContext(r.Context()); ctxSiteID != "" {
			// API-key path (apiKeyOrEditorJWT) — trust the validated key's
			// site, ignore any client-supplied site_id form value.
			siteID = ctxSiteID
		}
		release := r.FormValue("release")
		filename := r.FormValue("filename")
		if siteID == "" || release == "" || filename == "" {
			http.Error(w, "site_id, release, and filename required", http.StatusBadRequest)
			return
		}
		file, _, err := r.FormFile("sourcemap")
		if err != nil {
			http.Error(w, "sourcemap file required", http.StatusBadRequest)
			return
		}
		defer file.Close()
		// A single file.Read can return fewer bytes than requested, silently
		// truncating larger sourcemaps and breaking symbolication. Read fully up
		// to the cap (+1 byte so an over-limit upload is detected, not truncated).
		data, err := io.ReadAll(io.LimitReader(file, maxSourcemap+1))
		if err != nil {
			http.Error(w, "failed to read sourcemap", http.StatusBadRequest)
			return
		}
		if len(data) > maxSourcemap {
			http.Error(w, "sourcemap exceeds 8MiB limit", http.StatusRequestEntityTooLarge)
			return
		}

		if _, err := sourcemaps.ParseSourceMap(data); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid source map: "+err.Error())
			return
		}
		if err := svc.Upload(r.Context(), siteID, release, filename, data); err != nil {
			// Retention used to run only after a *successful* upload, which
			// made the failure mode self-sustaining: if the store is what
			// rejected the write, the one operation that could free space
			// never ran, so every subsequent upload failed the same way and
			// the instance could not recover without a human. Observed against
			// Fylun: 449 maps, 0 uploaded, all 500s.
			//
			// So prune here, and retry once — but only if pruning actually
			// removed something, since retrying against an unchanged store
			// just doubles the work and the log noise.
			slog.Warn("source map upload failed; attempting retention before giving up",
				"site", siteID, "release", release, "file", filename, "err", err)

			removed, perr := svc.PruneReleases(r.Context(), siteID, sourcemaps.KeepReleases())
			if perr != nil {
				slog.Warn("source map retention failed", "site", siteID, "err", perr)
			} else if removed > 0 {
				slog.Info("pruned old source map releases after a failed upload",
					"site", siteID, "removed", removed)
				err = svc.Upload(r.Context(), siteID, release, filename, data)
			}

			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		svc.TrackRelease(r.Context(), siteID, release)
		// Retention runs on upload rather than on a timer: it is the moment a
		// new release exists, and it needs no scheduler. Source maps were
		// previously kept forever — one entry per site x release x file, up to
		// 10 MB each — which is how an instance accumulated several GB and
		// pushed its database over the memory limit.
		//
		// A failure here must not fail the upload: the map is already stored,
		// and refusing the request would tell the client to retry an upload that
		// actually succeeded.
		if removed, err := svc.PruneReleases(r.Context(), siteID, sourcemaps.KeepReleases()); err != nil {
			slog.Warn("source map retention failed", "site", siteID, "err", err)
		} else if removed > 0 {
			slog.Info("pruned old source map releases", "site", siteID, "removed", removed)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}
}

// --- Platform handlers ---

type listUsersInput struct{}

func listUsersHandler(svc *platform.UserService) neutron.HandlerFunc[listUsersInput, []platform.User] {
	return func(ctx context.Context, _ listUsersInput) ([]platform.User, error) {
		users, err := svc.List(ctx)
		if err != nil {
			return nil, err
		}
		if users == nil {
			users = []platform.User{}
		}
		return users, nil
	}
}

type createUserInput struct {
	Username string `json:"username"`
	Email    string `json:"email"`
	Password string `json:"password"`
	Role     string `json:"role"`
}

// userCreator is the account-creation step createUserHandler needs from
// *platform.UserService (an interface so the handler is testable without a
// store).
type userCreator interface {
	Create(ctx context.Context, username, email, password, role, invitedBy string) (*platform.User, error)
}

// bootstrapClaimer records that an install has had a local account
// (*auth.AuthService.MarkBootstrapped).
type bootstrapClaimer interface {
	MarkBootstrapped(ctx context.Context) error
}

func createUserHandler(svc userCreator, claims bootstrapClaimer) neutron.HandlerFunc[createUserInput, platform.User] {
	return func(ctx context.Context, input createUserInput) (platform.User, error) {
		if input.Username == "" || input.Password == "" {
			return platform.User{}, neutron.ErrBadRequest("username and password required")
		}
		// AUD-009 extended to invites by F03: these accounts could not log in
		// before, so a weak invited password was invisible; every password
		// entry point shares the one policy now that they authenticate.
		if err := auth.ValidatePassword(input.Password); err != nil {
			return platform.User{}, neutron.ErrBadRequest(err.Error())
		}
		user, err := svc.Create(ctx, input.Username, input.Email, input.Password, input.Role, "")
		if err != nil {
			if errors.Is(err, principals.ErrUsernameTaken) {
				return platform.User{}, neutron.ErrBadRequest("username already exists")
			}
			return platform.User{}, err
		}
		// This is the one way a local account comes to exist outside the
		// bootstrap paths, which take the setup claim themselves. During the
		// first-run grace period the route is open, so the first account can
		// arrive this way — and an install with accounts but no claim is
		// exactly what the gates would take for "never set up" once its rows
		// went missing. Mark it now.
		//
		// After the insert, deliberately. A claim taken before an insert
		// that then fails leaves a fresh install marked as set up with no
		// account: locked out of its own setup wizard.
		if err := claims.MarkBootstrapped(ctx); err != nil {
			// The account exists. The claim is what keeps this install closed
			// if its rows ever disappear, and startup backfills it on the
			// next restart, so the caller is told what happened.
			return platform.User{}, neutron.ErrInternal("account created, but the install could not be marked as set up; restart Observe to complete it")
		}
		return *user, nil
	}
}

type updateRoleInput struct {
	UserID string `path:"user_id"`
	Role   string `json:"role"`
}

// roleUpdater is the role-change step updateUserRoleHandler needs from
// *platform.UserService.
type roleUpdater interface {
	UpdateRole(ctx context.Context, userID, role string) error
}

func updateUserRoleHandler(svc roleUpdater) neutron.HandlerFunc[updateRoleInput, neutron.Empty] {
	return func(ctx context.Context, input updateRoleInput) (neutron.Empty, error) {
		if input.UserID == "" || input.Role == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("user_id and role required")
		}
		if err := svc.UpdateRole(ctx, input.UserID, input.Role); err != nil {
			if errors.Is(err, principals.ErrLastLocalAdmin) {
				// A refusal the admin can act on, not a server fault. Without
				// a local administrator nothing can be administered, and the
				// password-reset recovery has no account to reset.
				return neutron.Empty{}, neutron.ErrConflict("cannot demote the last local administrator; promote another account to admin first")
			}
			return neutron.Empty{}, err
		}
		return neutron.Empty{}, nil
	}
}

type revokeSessionsInput struct {
	UserID string `path:"user_id"`
}

// revokeSessionsHandler is audit F05's admin operation: retire every
// outstanding JWT for one principal — a local account or an SSO identity —
// by bumping its token_version. Before the principal store an SSO session
// could only be killed by rotating OBSERVE_JWT_SECRET (all sessions, all
// users); this scopes the emergency to one row.
func revokeSessionsHandler(authSvc *auth.AuthService) neutron.HandlerFunc[revokeSessionsInput, neutron.Empty] {
	return func(ctx context.Context, input revokeSessionsInput) (neutron.Empty, error) {
		if input.UserID == "" {
			return neutron.Empty{}, neutron.ErrBadRequest("user_id required")
		}
		if err := authSvc.RevokeSessions(ctx, input.UserID); err != nil {
			return neutron.Empty{}, neutron.ErrBadRequest(err.Error())
		}
		return neutron.Empty{}, nil
	}
}

type listAlertRulesInput struct {
	SiteID string `query:"site_id"`
}

func listAlertRulesHandler(svc *platform.AlertService) neutron.HandlerFunc[listAlertRulesInput, []platform.AlertRule] {
	return func(ctx context.Context, input listAlertRulesInput) ([]platform.AlertRule, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		return emptyOnNil(svc.ListRules(ctx, input.SiteID))
	}
}

type createAlertRuleInput struct {
	MinSamples    int     `json:"min_samples"`
	Severity      string  `json:"severity"`
	CheckInterval int     `json:"check_interval"`
	SiteID        string  `json:"site_id"`
	Name          string  `json:"name"`
	Metric        string  `json:"metric"`
	Operator      string  `json:"operator"`
	Threshold     float64 `json:"threshold"`
	WindowMinutes int     `json:"window_minutes"`
	Cooldown      int     `json:"cooldown"`
}

var validAlertMetrics = platform.AlertMetricSet()

var validAlertOperators = map[string]struct{}{
	"gt": {}, "gte": {}, "lt": {}, "lte": {}, "eq": {},
}

func createAlertRuleHandler(svc *platform.AlertService) neutron.HandlerFunc[createAlertRuleInput, platform.AlertRule] {
	return func(ctx context.Context, input createAlertRuleInput) (platform.AlertRule, error) {
		if input.SiteID == "" || input.Name == "" || input.Metric == "" {
			return platform.AlertRule{}, neutron.ErrBadRequest("site_id, name, and metric required")
		}
		if _, ok := validAlertMetrics[input.Metric]; !ok {
			return platform.AlertRule{}, neutron.ErrBadRequest("unsupported metric: " + input.Metric)
		}
		if input.Operator != "" {
			if _, ok := validAlertOperators[input.Operator]; !ok {
				return platform.AlertRule{}, neutron.ErrBadRequest("unsupported operator: " + input.Operator)
			}
		}
		if input.MinSamples < 0 || input.CheckInterval < 0 {
			return platform.AlertRule{}, neutron.ErrBadRequest("min_samples and check_interval must be nonnegative")
		}
		if input.Severity != "" && input.Severity != "info" && input.Severity != "warning" && input.Severity != "critical" {
			return platform.AlertRule{}, neutron.ErrBadRequest("unsupported severity")
		}
		rule := platform.AlertRule{
			MinSamples: input.MinSamples, Severity: input.Severity, CheckInterval: input.CheckInterval,
			SiteID: input.SiteID, Name: input.Name, Metric: input.Metric,
			Operator:      input.Operator,
			Threshold:     input.Threshold,
			WindowMinutes: input.WindowMinutes,
			Cooldown:      input.Cooldown,
		}
		r, err := svc.CreateRule(ctx, rule)
		if err != nil {
			return platform.AlertRule{}, err
		}
		return *r, nil
	}
}

type deleteAlertRuleInput struct {
	RuleID string `path:"rule_id"`
}

func deleteAlertRuleHandler(svc *platform.AlertService) neutron.HandlerFunc[deleteAlertRuleInput, neutron.Empty] {
	return func(ctx context.Context, input deleteAlertRuleInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.DeleteRule(ctx, input.RuleID)
	}
}

type silenceAlertRuleInput struct {
	RuleID  string `path:"rule_id"`
	Minutes int    `json:"minutes"`
}
type silenceAlertRuleResponse struct {
	SilenceUntilMs int64 `json:"silence_until_ms"`
}

func silenceAlertRuleHandler(svc *platform.AlertService) neutron.HandlerFunc[silenceAlertRuleInput, silenceAlertRuleResponse] {
	return func(ctx context.Context, input silenceAlertRuleInput) (silenceAlertRuleResponse, error) {
		if input.RuleID == "" {
			return silenceAlertRuleResponse{}, neutron.ErrBadRequest("rule_id required")
		}
		d := time.Duration(input.Minutes) * time.Minute
		if err := svc.Silence(ctx, input.RuleID, d); err != nil {
			return silenceAlertRuleResponse{}, err
		}
		return silenceAlertRuleResponse{SilenceUntilMs: svc.SilenceStatus(ctx, input.RuleID)}, nil
	}
}

type alertHistoryInput struct {
	SiteID string `query:"site_id"`
	Limit  int    `query:"limit"`
	Offset int    `query:"offset"`
}

func alertHistoryHandler(svc *platform.AlertService) neutron.HandlerFunc[alertHistoryInput, []platform.AlertHistoryEntry] {
	return func(ctx context.Context, input alertHistoryInput) ([]platform.AlertHistoryEntry, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		return emptyOnNil(svc.ListHistory(ctx, input.SiteID, input.Limit, input.Offset))
	}
}

type listWebhooksInput struct {
	SiteID string `query:"site_id"`
}

func listWebhooksHandler(svc *platform.WebhookService) neutron.HandlerFunc[listWebhooksInput, []platform.Webhook] {
	return func(ctx context.Context, input listWebhooksInput) ([]platform.Webhook, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		hooks, err := svc.List(ctx, input.SiteID)
		if err != nil {
			return nil, err
		}
		// R06 (round 4): a webhook URL IS a posting credential (a Slack
		// incoming-webhook URL carries its capability in the path; the HMAC
		// signing secret is already excluded). Viewers get only the endpoint
		// host so the listing stays useful without disclosing write access.
		if auth.RoleFromContext(ctx) != auth.RoleEditor && auth.RoleFromContext(ctx) != auth.RoleAdmin {
			for i := range hooks {
				hooks[i].URL = endpointHost(hooks[i].URL)
			}
		}
		if hooks == nil {
			hooks = []platform.Webhook{}
		}
		return hooks, nil
	}
}

// endpointHost reduces a webhook URL to its hostname for viewer-visible
// metadata (R06). Unparseable endpoints contribute an empty string rather
// than the raw value.
func endpointHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

type createWebhookInput struct {
	SiteID      string `json:"site_id"`
	Name        string `json:"name"`
	WebhookType string `json:"webhook_type"`
	URL         string `json:"url"`
	// Severities (O10): optional comma-delimited routing filter
	// (info,warning,critical,error); empty receives everything.
	Severities string `json:"severities"`
	// Kinds (066, EV1): optional comma-delivered notification-kind filter.
	// Empty receives the pre-066 kinds only - issue_new, issue_regression
	// and issue_spike are strictly opt-in.
	Kinds string `json:"kinds"`
}

func createWebhookHandler(svc *platform.WebhookService) neutron.HandlerFunc[createWebhookInput, platform.Webhook] {
	return func(ctx context.Context, input createWebhookInput) (platform.Webhook, error) {
		if input.SiteID == "" || input.URL == "" {
			return platform.Webhook{}, neutron.ErrBadRequest("site_id and url required")
		}
		if err := svc.ValidateDestination(input.URL); err != nil {
			return platform.Webhook{}, neutron.ErrBadRequest(err.Error())
		}
		w, err := svc.Create(ctx, input.SiteID, input.Name, input.WebhookType, input.URL, input.Severities, input.Kinds)
		if errors.Is(err, platform.ErrInvalidWebhook) {
			return platform.Webhook{}, neutron.ErrBadRequest(err.Error())
		}
		if err != nil {
			return platform.Webhook{}, err
		}
		return *w, nil
	}
}

type deleteWebhookInput struct {
	WebhookID string `path:"webhook_id"`
}

func deleteWebhookHandler(svc *platform.WebhookService) neutron.HandlerFunc[deleteWebhookInput, neutron.Empty] {
	return func(ctx context.Context, input deleteWebhookInput) (neutron.Empty, error) {
		return neutron.Empty{}, svc.Delete(ctx, input.WebhookID)
	}
}

// --- OTLP trace ingestion handler ---

func otlpTraceHandler(svc *tracing.IngestService) neutron.HandlerFunc[tracing.ExportTraceRequest, tracing.IngestResponse] {
	return func(ctx context.Context, input tracing.ExportTraceRequest) (tracing.IngestResponse, error) {
		siteID := ingest.SiteIDFromContext(ctx)
		if siteID == "" {
			return tracing.IngestResponse{}, neutron.ErrBadRequest("missing site_id")
		}
		return svc.Ingest(ctx, siteID, input)
	}
}

// parseTimeRange resolves a from/to window. Omitted values default (last 24
// hours / now). R35 (round 4): an explicitly supplied but malformed timestamp
// is a 400-grade error, not a silent fallback to the default window — the old
// behavior turned a caller's typo into a different, valid-looking query. A
// range that is empty or reversed is likewise rejected; use a closed range if
// a single instant is intended.
func parseTimeRange(fromStr, toStr string) (time.Time, time.Time, error) {
	now := time.Now().UTC()
	from, to := now.Add(-24*time.Hour), now
	var err error
	if fromStr != "" {
		from, err = time.Parse(time.RFC3339, fromStr)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid from timestamp (RFC3339 required)")
		}
	}
	if toStr != "" {
		to, err = time.Parse(time.RFC3339, toStr)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid to timestamp (RFC3339 required)")
		}
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, fmt.Errorf("from must be before to")
	}
	return from.UTC(), to.UTC(), nil
}

// --- Error search handler ---

type searchIssuesInput struct {
	SiteID string `query:"site_id"`
	Query  string `query:"q"`
	Limit  int    `query:"limit"`
}

func searchIssuesHandler(svc *obserrors.SearchService) neutron.HandlerFunc[searchIssuesInput, []obserrors.Issue] {
	return func(ctx context.Context, input searchIssuesInput) ([]obserrors.Issue, error) {
		if input.SiteID == "" || input.Query == "" {
			return nil, neutron.ErrBadRequest("site_id and q required")
		}
		issues, err := svc.SearchIssues(ctx, input.SiteID, input.Query, input.Limit)
		if err != nil {
			return nil, err
		}
		if issues == nil {
			issues = []obserrors.Issue{}
		}
		return issues, nil
	}
}

type dailyErrorCountsInput struct {
	SiteID string `query:"site_id"`
	Days   int    `query:"days"`
}

func dailyErrorCountsHandler(svc *obserrors.IssueService) neutron.HandlerFunc[dailyErrorCountsInput, []obserrors.DailyCount] {
	return func(ctx context.Context, input dailyErrorCountsInput) ([]obserrors.DailyCount, error) {
		if input.SiteID == "" {
			return nil, neutron.ErrBadRequest("site_id required")
		}
		return emptyOnNil(svc.DailyCounts(ctx, input.SiteID, input.Days))
	}
}

// writeJSONError emits a guaranteed-valid JSON error envelope (R34, round 4).
// Go's %q escaping is not JSON escaping — control characters become \a or
// \xNN, which produces a response no JSON parser accepts — so every raw
// handler error branch goes through encoding/json. Set status before calling;
// the helper adds content-type and no-store.
func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// securityHeadersMiddleware sets the baseline security headers the Go
// server itself owes every response (the Caddy TLS profile duplicates the
// set at the edge; behind a plain HTTP tailnet proxy this was the only
// layer and it set nothing). Set-if-absent: handler-specific policies
// (the share pages' R30 cache/referrer set, the replay CSP) win.
func securityHeadersMiddleware(hsts bool) neutron.Middleware {
	cspReportOnly := cspReportOnlyFromEnv()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			if h.Get("X-Content-Type-Options") == "" {
				h.Set("X-Content-Type-Options", "nosniff")
			}
			if h.Get("Referrer-Policy") == "" {
				h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
			}
			if h.Get("X-Frame-Options") == "" {
				h.Set("X-Frame-Options", "SAMEORIGIN")
			}
			if hsts && h.Get("Strict-Transport-Security") == "" {
				h.Set("Strict-Transport-Security", "max-age=31536000")
			}
			// Content-Security-Policy (security audit 2026-12, D-4): the
			// dashboard policy on the SPA, the always-safe directives on the
			// API and the third-party surfaces - see
			// content_security_policy.go. A handler that sets its own policy
			// (the replay asset proxy) replaces this one.
			enforced, reportOnly := contentSecurityPolicies(r.URL.Path, cspReportOnly)
			if h.Get("Content-Security-Policy") == "" {
				h.Set("Content-Security-Policy", enforced)
			}
			if reportOnly != "" && h.Get("Content-Security-Policy-Report-Only") == "" {
				h.Set("Content-Security-Policy-Report-Only", reportOnly)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ipRateLimitMW rate-limits by client IP alone (no site_id), for public,
// unauthenticated endpoints like login where we want to throttle brute force.
// R11 (round 4): the key is the trusted-proxy-resolved client IP from the
// request context when present (RequestInfoMiddleware resolves it from
// configured proxies only); r.RemoteAddr is the fallback for direct
// connections. Keying on RemoteAddr alone made every client behind a reverse
// proxy share one bucket.
func ipRateLimitMW(rl *ingest.RateLimiter) neutron.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := ingest.ClientIPFromContext(r.Context())
			if ip == "" {
				ip = r.RemoteAddr
				if host, _, err := net.SplitHostPort(ip); err == nil {
					ip = host
				}
			}
			if !rl.Allow("", ip) {
				w.Header().Set("Retry-After", "60")
				writeJSONError(w, http.StatusTooManyRequests, "too many requests")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// jwtOrShareMW lets a request through if it carries either a valid JWT or a
// valid public share token (X-Share-Token header or ?share_token=). For a share
// token the request must be a GET and site_id is overwritten with the token's
// resolved site, so a token can only ever read its own site's data. Anything
// else falls through to the normal JWT middleware.
func jwtOrShareMW(jwtMW neutron.Middleware, shareSvc *share.ShareService) neutron.Middleware {
	return func(next http.Handler) http.Handler {
		jwtNext := jwtMW(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tok := r.Header.Get("X-Share-Token")
			if tok == "" {
				tok = r.URL.Query().Get("share_token")
			}
			if tok == "" {
				jwtNext.ServeHTTP(w, r)
				return
			}
			if r.Method != http.MethodGet {
				neutron.WriteError(w, r, neutron.ErrUnauthorized("share token is read-only"))
				return
			}
			siteID, err := shareSvc.Resolve(r.Context(), tok)
			if err != nil || siteID == "" {
				neutron.WriteError(w, r, neutron.ErrUnauthorized("invalid share token"))
				return
			}
			// Pin site_id to the token's site (ignore any client-supplied value).
			q := r.URL.Query()
			q.Set("site_id", siteID)
			r.URL.RawQuery = q.Encode()
			next.ServeHTTP(w, r)
		})
	}
}

// shareViewHandler resolves a share token and serves the dashboard UI in
// "shared" mode: the site_id and the token are injected as escaped meta tags so
// the SPA can route reads through the token-scoped stats API instead of bouncing
// the anonymous viewer to /login.
func shareViewHandler(shareSvc *share.ShareService, uiFS fs.FS) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		if token == "" {
			http.Error(w, "missing token", http.StatusBadRequest)
			return
		}

		siteID, err := shareSvc.Resolve(r.Context(), token)
		if err != nil {
			http.Error(w, "invalid share link", http.StatusNotFound)
			return
		}

		data, err := fs.ReadFile(uiFS, "index.html")
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}

		// Escape values before embedding them in HTML attributes (reflected-XSS
		// sink otherwise). The token here is the path token, already validated.
		inject := fmt.Sprintf(
			`<meta name="observe-site-id" content="%s"><meta name="observe-shared" content="true"><meta name="observe-share-token" content="%s">`,
			html.EscapeString(siteID), html.EscapeString(token))
		page := strings.Replace(string(data), "</head>", inject+"</head>", 1)

		// R30 (round 4): the share page embeds a capability (the token) —
		// it must not persist in intermediary/browser caches or leak through
		// referrers to same-origin outbound links.
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(page))
	}
}

func effectiveDataDir() string {
	if dataDir := os.Getenv("OBSERVE_DATA_DIR"); dataDir != "" {
		return dataDir
	}
	return "./data"
}

// resolveQueueDir picks the ingest WAL directory: OBSERVE_QUEUE_DIR, else
// <data dir>/queue. Legacy fallback: before the data dir defaulted to
// ./data, an unset OBSERVE_DATA_DIR put the WAL at ./queue, so when neither
// variable is set and ./queue exists in the working directory it is kept,
// or events still waiting in it would never be replayed. That choice
// depends on where the process was started, so it is logged.
func resolveQueueDir(logger *slog.Logger) string {
	if dir := os.Getenv("OBSERVE_QUEUE_DIR"); dir != "" {
		return dir
	}
	dir := filepath.Join(effectiveDataDir(), "queue")
	if os.Getenv("OBSERVE_DATA_DIR") == "" {
		if _, err := os.Stat("queue"); err == nil {
			cwd, _ := os.Getwd()
			logger.Warn("using the legacy ingest WAL directory ./queue in the working directory instead of the data directory; set OBSERVE_QUEUE_DIR or OBSERVE_DATA_DIR to choose explicitly, or move it aside once it is drained",
				"queue_dir", "queue", "working_dir", cwd, "default_queue_dir", dir)
			return "queue"
		}
	}
	return dir
}

// selfMonitorEndpoint converts a bind address (":3000", "0.0.0.0:3000")
// into a base URL the in-process SDK can call back into.
func selfMonitorEndpoint(addr string) string {
	if env := os.Getenv("OBSERVE_SELF_URL"); env != "" {
		return env
	}
	if addr == "" {
		return "http://127.0.0.1:3000"
	}
	if addr[0] == ':' {
		return "http://127.0.0.1" + addr
	}
	if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
		return "http://" + addr
	}
	return addr
}
