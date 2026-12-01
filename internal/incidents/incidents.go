// Package incidents tracks time-windowed events that should render as
// vertical markers across all charts (release cut, alert firing, manual
// "we had an outage" notes). Two sources: 'alert' (auto, from the
// platform/alerts package) and 'manual' (user clicks "Declare incident").
package incidents

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/dbutil"
)

const (
	SourceAlert  = "alert"
	SourceManual = "manual"
	SourceCron   = "cron"
)

// Incident timeline event kinds (O10, migration 051). The timeline is the
// append-only record every incident action lands on; 'ack' and 'closed' come
// from the API, the rest from the alerting engine and notifier.
const (
	EventOpened     = "opened"
	EventRecovered  = "recovered"
	EventNotified   = "notified"
	EventSuppressed = "suppressed"
	EventAck        = "ack"
	EventClosed     = "closed"
)

// MaxAckNoteLen bounds the optional note attached to an incident
// acknowledgement (UTF-8 bytes after trimming whitespace).
const MaxAckNoteLen = 500

var (
	// ErrNotFound reports that no incident with the given id exists (or that
	// the incident does not belong to the requested site).
	ErrNotFound = errors.New("incident not found")
	// ErrInvalidNote reports an acknowledgement note that exceeds MaxAckNoteLen
	// or contains control characters. Error messages never echo the note text.
	ErrInvalidNote = errors.New("invalid acknowledgement note")
)

// ValidateAckNote trims and validates an optional acknowledgement note.
// Error messages never echo the caller's note text.
func ValidateAckNote(note string) (string, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return "", nil
	}
	if len(note) > MaxAckNoteLen {
		return "", fmt.Errorf("%w: note must be at most %d bytes", ErrInvalidNote, MaxAckNoteLen)
	}
	if strings.IndexFunc(note, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%w: note must not contain control characters", ErrInvalidNote)
	}
	return note, nil
}

type Incident struct {
	IncidentID     string `json:"incident_id" db:"incident_id"`
	SiteID         string `json:"site_id" db:"site_id"`
	Title          string `json:"title" db:"title"`
	Description    string `json:"description" db:"description"`
	Severity       string `json:"severity" db:"severity"`
	Source         string `json:"source" db:"source"`
	RuleID         string `json:"rule_id" db:"rule_id"`
	StartedAt      int64  `json:"started_at" db:"started_at"`
	EndedAt        int64  `json:"ended_at" db:"ended_at"`
	AcknowledgedAt int64  `json:"acknowledged_at" db:"acknowledged_at"`
	AcknowledgedBy string `json:"acknowledged_by" db:"acknowledged_by"`
	AckNote        string `json:"ack_note,omitempty" db:"ack_note"`
	ClosedBy       string `json:"closed_by" db:"closed_by"`
	CreatedBy      string `json:"created_by" db:"created_by"`
	UpdatedAt      int64  `json:"updated_at" db:"updated_at"`
}

// AckInput is the request passed to AckIncident across both HTTP and MCP.
type AckInput struct {
	IncidentID string
	// SiteID, when non-empty, requires the incident to belong to this site;
	// mismatches return ErrNotFound so site-scoped tokens cannot probe other sites.
	SiteID string
	Actor  string
	Note   string
}

// AckResult is the outcome of AckIncident. AlreadyAcked distinguishes an
// idempotent repeat from the initial acknowledgement; Incident always holds
// the current persisted state.
type AckResult struct {
	Incident     Incident `json:"incident"`
	AlreadyAcked bool     `json:"already_acked"`
}

// TimelineEvent is one entry of an incident's append-only timeline.
type TimelineEvent struct {
	EventID string `json:"event_id" db:"event_id"`
	At      int64  `json:"at" db:"at"`
	Kind    string `json:"kind" db:"kind"`
	Actor   string `json:"actor" db:"actor"`
	Detail  string `json:"detail" db:"detail"`
}

type Service struct {
	db *nucleus.Client
	mu sync.Mutex
}

func NewService(db *nucleus.Client) *Service {
	return &Service{db: db}
}

type CreateInput struct {
	SiteID      string `json:"site_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Severity    string `json:"severity"`
	Source      string `json:"source"`
	RuleID      string `json:"rule_id"`
	StartedAt   int64  `json:"started_at"`
}

// MaxInRange bounds what InRange hands back. A marker overlay is a hint, not a
// listing: past a few hundred bands the chart cannot draw them distinguishably
// and the JSON is megabytes the browser has to parse on every range change.
// The newest incidents are kept.
const MaxInRange = 1000

// EnsureOpen returns the incident already open for in.RuleID, creating one only
// when there is none. It is the only correct way to auto-declare from a repeating
// detector.
//
// The second return reports whether a row was written. A lookup failure is
// returned as an error and NOTHING is created: the previous shape at the two
// call sites was `if active, _ := ActiveByRule(...); len(active) > 0 { skip }`,
// which reads a failed query as "nothing is open" and declares a duplicate. With
// a detector on a 45s tick that is one incident per tick for as long as the
// query keeps failing.
func (s *Service) EnsureOpen(ctx context.Context, in CreateInput, createdBy string) (Incident, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.RuleID == "" {
		return Incident{}, false, fmt.Errorf("EnsureOpen requires a rule_id")
	}
	active, err := s.ActiveByRule(ctx, in.RuleID)
	if err != nil {
		return Incident{}, false, err
	}
	if len(active) > 0 {
		return active[0], false, nil
	}
	inc, err := s.CreateTx(ctx, s.db.SQL(), in, createdBy)
	if err != nil {
		return Incident{}, false, err
	}
	return inc, true, nil
}

// Create inserts a new incident and returns the persisted row.
//
// Callers driven by a repeating detector must use EnsureOpen instead — Create
// always writes a new incident.
func (s *Service) Create(ctx context.Context, in CreateInput, createdBy string) (Incident, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.CreateTx(ctx, s.db.SQL(), in, createdBy)
}

// Transaction serializes incident transitions in this process and commits all
// their state, timeline and notification obligations atomically. The callback
// must use the supplied SQLModel for writes and must not call Create/Close/Ack.
func (s *Service) Transaction(ctx context.Context, fn func(*nucleus.SQLModel) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if err := fn(tx.SQL()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CreateTx contributes a new incident to an originating transition transaction.
func (s *Service) CreateTx(ctx context.Context, sql *nucleus.SQLModel, in CreateInput, createdBy string) (Incident, error) {
	if in.SiteID == "" {
		in.SiteID = "default"
	}
	if in.Title == "" {
		return Incident{}, fmt.Errorf("title required")
	}
	if in.Severity == "" {
		in.Severity = "info"
	}
	if in.Source == "" {
		in.Source = SourceManual
	}
	if in.StartedAt == 0 {
		in.StartedAt = time.Now().UnixMilli()
	}
	id := genID()
	now := time.Now().UnixMilli()
	_, err := sql.Exec(ctx,
		`INSERT INTO incidents (incident_id, tenant_id, site_id, title, description, severity,
		 source, rule_id, started_at, ended_at, created_by, updated_at)
		 VALUES ($1, 'default', $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, in.SiteID, in.Title, in.Description, in.Severity, in.Source, in.RuleID,
		dbutil.IntParam(in.StartedAt), dbutil.IntParam(int64(0)), createdBy, dbutil.IntParam(now))
	if err != nil {
		return Incident{}, err
	}
	return Incident{
		IncidentID:  id,
		SiteID:      in.SiteID,
		Title:       in.Title,
		Description: in.Description,
		Severity:    in.Severity,
		Source:      in.Source,
		RuleID:      in.RuleID,
		StartedAt:   in.StartedAt,
		CreatedBy:   createdBy,
		UpdatedAt:   now,
	}, nil
}

// Close marks the incident as ended now. Finds the latest version of the
// row and writes a new version with ended_at set.
//
// `incidents` is a PLAIN mergetree with no version column, so this appends
// rather than updates and the reads dedup by updated_at (see activeWhere). The
// `ORDER BY updated_at DESC LIMIT 1` is load-bearing, not decoration: it is
// what keeps this INSERT...SELECT-from-the-same-table to ONE row per call.
// Verified on Nucleus v0.1.8 - the identical statement without the LIMIT goes
// 1, 2, 4, 8 on successive calls - and confirmed on the live instance, where
// `incidents` holds exactly 2 rows for each of 6,170 closed incidents and 1 for
// each of the 13 open ones. TestCloseWritesExactlyOneRow pins it.
//
// updated_at doubles as the version, so it gets the strictly-monotonic stamp
// (the 70f6eff version-tie defect): GREATEST(now, latest updated_at + 1). A
// create+close inside one millisecond must not tie, or argMax resolves the
// open row and a closed incident reads ongoing. ended_at keeps the wall-clock
// close time. The ack columns ride along (051): an explicit column list that
// omitted them would drop the acknowledgment on close.
func (s *Service) Close(ctx context.Context, incidentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(incidentID) == "" {
		return ErrNotFound
	}
	known, err := s.Get(ctx, incidentID)
	if err != nil {
		return err
	}
	if known == nil {
		return fmt.Errorf("incident %s: %w", incidentID, ErrNotFound)
	}
	return s.CloseTx(ctx, s.db.SQL(), incidentID)
}

// CloseBy closes an incident and attributes the close to actor (user or token).
// Unknown incident ids return ErrNotFound. Closing an already-closed incident
// is idempotent: it preserves the original ended_at and closed_by and writes
// no second timeline event.
func (s *Service) CloseBy(ctx context.Context, incidentID, actor string) (Incident, error) {
	if strings.TrimSpace(incidentID) == "" {
		return Incident{}, ErrNotFound
	}
	var out Incident
	err := s.Transaction(ctx, func(sql *nucleus.SQLModel) error {
		known, err := s.Get(ctx, incidentID)
		if err != nil {
			return err
		}
		if known == nil {
			return fmt.Errorf("incident %s: %w", incidentID, ErrNotFound)
		}
		if known.EndedAt != 0 {
			out = *known
			return nil
		}
		actor = strings.TrimSpace(actor)
		if actor == "" {
			actor = "unknown"
		}
		now := time.Now().UnixMilli()
		if err := s.closeByTxAt(ctx, sql, incidentID, actor, now); err != nil {
			return err
		}
		if err := s.RecordEventTx(ctx, sql, "closed-"+incidentID, incidentID, now, EventClosed, actor, "incident closed"); err != nil {
			return err
		}
		out = *known
		out.EndedAt = now
		out.ClosedBy = actor
		if known.UpdatedAt+1 > now {
			out.UpdatedAt = known.UpdatedAt + 1
		} else {
			out.UpdatedAt = now
		}
		return nil
	})
	if err != nil {
		return Incident{}, err
	}
	return out, nil
}

// CloseTx contributes a close to a transition transaction, preserving ack and
// close-attribution state.
func (s *Service) CloseTx(ctx context.Context, sql *nucleus.SQLModel, incidentID string) error {
	now := dbutil.IntParam(time.Now().UnixMilli())
	_, err := sql.Exec(ctx,
		`INSERT INTO incidents (incident_id, tenant_id, site_id, title, description, severity,
		 source, rule_id, started_at, ended_at, acknowledged_at, acknowledged_by, ack_note, closed_by, created_by, updated_at)
		 SELECT incident_id, tenant_id, site_id, title, description, severity,
		        source, rule_id, started_at, $2, acknowledged_at, acknowledged_by, ack_note, closed_by, created_by,
		        GREATEST(CAST($2 AS BIGINT), updated_at + 1)
		 FROM incidents WHERE incident_id = $1 ORDER BY updated_at DESC LIMIT 1`,
		incidentID, now)
	return err
}

// CloseByTx contributes an attributed close to a transition transaction,
// preserving ack state.
func (s *Service) CloseByTx(ctx context.Context, sql *nucleus.SQLModel, incidentID, actor string) error {
	return s.closeByTxAt(ctx, sql, incidentID, actor, time.Now().UnixMilli())
}

func (s *Service) closeByTxAt(ctx context.Context, sql *nucleus.SQLModel, incidentID, actor string, now int64) error {
	_, err := sql.Exec(ctx,
		`INSERT INTO incidents (incident_id, tenant_id, site_id, title, description, severity,
		 source, rule_id, started_at, ended_at, acknowledged_at, acknowledged_by, ack_note, closed_by, created_by, updated_at)
		 SELECT incident_id, tenant_id, site_id, title, description, severity,
		        source, rule_id, started_at, $2, acknowledged_at, acknowledged_by, ack_note, $3, created_by,
		        GREATEST(CAST($2 AS BIGINT), updated_at + 1)
		 FROM incidents WHERE incident_id = $1 ORDER BY updated_at DESC LIMIT 1`,
		incidentID, dbutil.IntParam(now), actor)
	return err
}

// CloseByRule closes any open incident whose rule_id matches and returns
// how many it closed. Used by the alert service when a rule transitions
// from firing back to normal, and by the cron check-in hook - the count is
// the recovered-notification gate (notify only when something actually
// closed).
func (s *Service) CloseByRule(ctx context.Context, ruleID string) (int, error) {
	actives, err := s.ActiveByRule(ctx, ruleID)
	if err != nil {
		return 0, err
	}
	closed := 0
	for _, inc := range actives {
		if err := s.Close(ctx, inc.IncidentID); err != nil {
			return closed, err
		}
		closed++
	}
	return closed, nil
}

func (s *Service) ActiveByRule(ctx context.Context, ruleID string) ([]Incident, error) {
	return s.activeWhere(ctx, `rule_id = $1`, ruleID)
}

// activeWhere returns the incidents matching the scope that are still open.
//
// The open filter MUST run after the dedup, never inside it. incidents is a
// plain mergetree and Close() appends a second row with ended_at>0, so an open
// row and a closed row for the same incident coexist. A `WHERE ended_at = 0`
// against the raw table drops the closed (latest) row, and the dedup then
// surfaces the stale open one — leaving a closed incident "active" forever,
// which also permanently suppresses auto-declare for that rule.
//
// The collapse runs in the database (see latestSelect). It used to be done in
// Go over every row the scope matched, which on the live instance meant reading
// and hydrating thousands of rows on a 45s tick just to answer "is one of these
// open?"; slow enough that a check-in's request context could be cancelled out
// from under it before the answer came back.
func (s *Service) activeWhere(ctx context.Context, whereFrag string, args ...any) ([]Incident, error) {
	query := `SELECT incident_id, site_id, title, description, severity, source, rule_id,
	                 started_at, ended_at, acknowledged_at, acknowledged_by, ack_note, closed_by, created_by, updated_at
	          FROM (` + latestSelect(whereFrag) + `) AS latest
	          WHERE ended_at = 0
	          ORDER BY started_at DESC, incident_id ASC`
	rows, err := nucleus.Query[Incident](ctx, s.db.SQL(), query, args...)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []Incident{}
	}
	return rows, nil
}

// latestSelect collapses `incidents` to one row per incident_id, keeping the
// values of the highest-updated_at version. incidents has no version column, so
// updated_at is the version: Create sets it to the insert time and Close sets it
// to the close time, both monotonic per incident.
//
// This is the same argMax-grouped-by-the-key shape internal/query.LatestSelect
// builds for the ReplacingMergeTree tables. `FINAL` parses but is silently
// ignored by Nucleus, and the engine's own merge does not honour a version
// column, so an explicit argMax is the only form that collapses.
//
// The ORDER BY that callers wrap this in must name the OUTPUT aliases — Nucleus
// resolves ORDER BY against the select list's output names only and silently
// ignores a term it cannot resolve — and must be total, because the GROUP BY
// emits its rows in hash order.
func latestSelect(whereFrag string) string {
	if whereFrag == "" {
		whereFrag = "1 = 1"
	}
	return `SELECT incident_id,
	               argMax(site_id, updated_at)         AS site_id,
	               argMax(title, updated_at)           AS title,
	               argMax(description, updated_at)     AS description,
	               argMax(severity, updated_at)        AS severity,
	               argMax(source, updated_at)          AS source,
	               argMax(rule_id, updated_at)         AS rule_id,
	               argMax(started_at, updated_at)      AS started_at,
	               argMax(ended_at, updated_at)        AS ended_at,
	               argMax(acknowledged_at, updated_at) AS acknowledged_at,
	               argMax(acknowledged_by, updated_at) AS acknowledged_by,
	               argMax(ack_note, updated_at)        AS ack_note,
	               argMax(closed_by, updated_at)       AS closed_by,
	               argMax(created_by, updated_at)      AS created_by,
	               MAX(updated_at)                     AS updated_at
	        FROM incidents WHERE ` + whereFrag + `
	        GROUP BY incident_id`
}

// InRange returns incidents that overlap [from, to] for the given site, newest
// first, capped at MaxInRange. Handles both closed incidents (ended_at > 0) and
// open ones (ended_at = 0 is treated as "ongoing through now").
//
// The collapse to one row per incident happens in the database; the overlap
// filter stays in Go because Nucleus reports BIGINT columns as text over the
// wire, which defeats a BIGINT range comparison in SQL.
func (s *Service) InRange(ctx context.Context, siteID string, from, to int64) ([]Incident, error) {
	query := `SELECT incident_id, site_id, title, description, severity, source, rule_id,
	                 started_at, ended_at, acknowledged_at, acknowledged_by, ack_note, closed_by, created_by, updated_at
	          FROM (` + latestSelect("site_id = $1") + `) AS latest
	          ORDER BY started_at DESC, incident_id ASC`
	rows, err := nucleus.Query[Incident](ctx, s.db.SQL(), query, siteID)
	if err != nil {
		return nil, err
	}
	out := make([]Incident, 0, len(rows))
	for _, inc := range rows {
		if inc.StartedAt > to {
			continue
		}
		if inc.EndedAt != 0 && inc.EndedAt < from {
			continue
		}
		out = append(out, inc)
		if len(out) >= MaxInRange {
			break
		}
	}
	return out, nil
}

// Active returns all open incidents (ended_at = 0) for a site.
func (s *Service) Active(ctx context.Context, siteID string) ([]Incident, error) {
	return s.activeWhere(ctx, `site_id = $1`, siteID)
}

// Get returns one incident's latest version (nil when unknown).
func (s *Service) Get(ctx context.Context, incidentID string) (*Incident, error) {
	rows, err := nucleus.Query[Incident](ctx, s.db.SQL(),
		`SELECT incident_id, site_id, title, description, severity, source, rule_id,
		         started_at, ended_at, acknowledged_at, acknowledged_by, ack_note, closed_by, created_by, updated_at
		 FROM (`+latestSelect("incident_id = $1")+`) AS latest`, incidentID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// Ack records an acknowledgment on the incident (O10) with no note.
func (s *Service) Ack(ctx context.Context, incidentID, actor string) error {
	_, err := s.ackIncident(ctx, AckInput{IncidentID: incidentID, Actor: actor}, nil)
	return err
}

// AckIncident is the single service entry point for acknowledging an incident
// across both HTTP and MCP. It validates the optional bounded note, records
// actor/time/note atomically with the timeline event, returns ErrNotFound for
// an unknown or foreign-site incident, and is idempotent on repeat calls
// (returning the current state with AlreadyAcked=true and writing nothing).
func (s *Service) AckIncident(ctx context.Context, in AckInput) (AckResult, error) {
	return s.ackIncident(ctx, in, nil)
}

// ack's optional barrier lets regression tests interrupt the persistence seam.
func (s *Service) ack(ctx context.Context, incidentID, actor string, beforeEvent func() error) error {
	_, err := s.ackIncident(ctx, AckInput{IncidentID: incidentID, Actor: actor}, beforeEvent)
	return err
}

func (s *Service) ackIncident(ctx context.Context, in AckInput, beforeEvent func() error) (AckResult, error) {
	if strings.TrimSpace(in.IncidentID) == "" {
		return AckResult{}, ErrNotFound
	}
	note, err := ValidateAckNote(in.Note)
	if err != nil {
		return AckResult{}, err
	}
	var out AckResult
	err = s.Transaction(ctx, func(sql *nucleus.SQLModel) error {
		known, err := s.Get(ctx, in.IncidentID)
		if err != nil {
			return err
		}
		if known == nil || (in.SiteID != "" && known.SiteID != in.SiteID) {
			return fmt.Errorf("incident %s: %w", in.IncidentID, ErrNotFound)
		}
		at := known.AcknowledgedAt
		actor := strings.TrimSpace(in.Actor)
		detail := "incident acknowledged"
		if at == 0 {
			at = time.Now().UnixMilli()
			if actor == "" {
				actor = "unknown"
			}
			if note != "" {
				detail = note
			}
			_, err := sql.Exec(ctx,
				`INSERT INTO incidents (incident_id, tenant_id, site_id, title, description, severity,
     source, rule_id, started_at, ended_at, acknowledged_at, acknowledged_by, ack_note, closed_by, created_by, updated_at)
     SELECT incident_id, tenant_id, site_id, title, description, severity,
            source, rule_id, started_at, ended_at, $2, $3, $4, closed_by, created_by,
            GREATEST(CAST($2 AS BIGINT), updated_at + 1)
     FROM incidents WHERE incident_id = $1 ORDER BY updated_at DESC LIMIT 1`,
				in.IncidentID, dbutil.IntParam(at), actor, note)
			if err != nil {
				return err
			}
			updated := *known
			updated.AcknowledgedAt = at
			updated.AcknowledgedBy = actor
			updated.AckNote = note
			if known.UpdatedAt+1 > at {
				updated.UpdatedAt = known.UpdatedAt + 1
			} else {
				updated.UpdatedAt = at
			}
			out = AckResult{Incident: updated, AlreadyAcked: false}
		} else {
			actor = known.AcknowledgedBy
			if known.AckNote != "" {
				detail = known.AckNote
			}
			out = AckResult{Incident: *known, AlreadyAcked: true}
			// Repair historical partially-committed acknowledgments using their
			// original actor/time; successful legacy random-id events are retained.
			timeline, err := s.Timeline(ctx, in.IncidentID)
			if err != nil {
				return err
			}
			for _, event := range timeline {
				if event.Kind == EventAck {
					return nil
				}
			}
		}
		if beforeEvent != nil {
			if err := beforeEvent(); err != nil {
				return err
			}
		}
		return s.RecordEventTx(ctx, sql, "ack-"+in.IncidentID, in.IncidentID, at, EventAck, actor, detail)
	})
	if err != nil {
		return AckResult{}, err
	}
	return out, nil
}

// RecordEventTx appends a stable event as part of its state transition. The
// caller owns incident existence and event identity/idempotency checks.
func (s *Service) RecordEventTx(ctx context.Context, sql *nucleus.SQLModel, eventID, incidentID string, at int64, kind, actor, detail string) error {
	if incidentID == "" {
		return fmt.Errorf("incident_id required")
	}
	_, err := sql.Exec(ctx,
		`INSERT INTO incident_events (event_id, tenant_id, incident_id, at, kind, actor, detail)
   VALUES ($1, 'default', $2, $3, $4, $5, $6)`,
		eventID, incidentID, dbutil.IntParam(at), kind, actor, detail)
	return err
}

// RecordEvent appends one timeline event. Unknown incident ids are refused
// rather than orphaned (the timeline is read per incident, so an orphan row
// is invisible clutter that reads as a lost action).
func (s *Service) RecordEvent(ctx context.Context, incidentID, kind, actor, detail string) error {
	if incidentID == "" {
		return fmt.Errorf("incident_id required")
	}
	known, err := s.Get(ctx, incidentID)
	if err != nil {
		return err
	}
	if known == nil {
		return fmt.Errorf("incident %s not found", incidentID)
	}
	_, err = s.db.SQL().Exec(ctx,
		`INSERT INTO incident_events (event_id, tenant_id, incident_id, at, kind, actor, detail)
		 VALUES ($1, 'default', $2, $3, $4, $5, $6)`,
		genID(), incidentID, dbutil.IntParam(time.Now().UnixMilli()), kind, actor, detail)
	return err
}

// Timeline returns an incident's events, oldest first.
func (s *Service) Timeline(ctx context.Context, incidentID string) ([]TimelineEvent, error) {
	rows, err := nucleus.Query[TimelineEvent](ctx, s.db.SQL(),
		`SELECT event_id, at, kind, actor, detail FROM incident_events
		 WHERE incident_id = $1 ORDER BY at ASC, event_id ASC`, incidentID)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []TimelineEvent{}
	}
	return rows, nil
}

func genID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
