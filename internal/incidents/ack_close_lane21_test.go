package incidents

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestAckIncidentWithBoundedNoteAndIdempotency(t *testing.T) {
	ctx := context.Background()
	svc := ackFixture(t)

	inc, err := svc.Create(ctx, CreateInput{SiteID: "acksite21", Title: "Checkout spike", Severity: "critical"}, "alert")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() {
		_, _ = svc.db.SQL().Exec(ctx, `DELETE FROM incidents WHERE incident_id = $1`, inc.IncidentID)
		_, _ = svc.db.SQL().Exec(ctx, `DELETE FROM incident_events WHERE incident_id = $1`, inc.IncidentID)
	})

	// Unknown incident -> ErrNotFound.
	if _, err := svc.AckIncident(ctx, AckInput{IncidentID: "does-not-exist-21", Actor: "alice"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown incident ack: err = %v, want ErrNotFound", err)
	}

	// Wrong site -> ErrNotFound (does not leak or mutate).
	if _, err := svc.AckIncident(ctx, AckInput{IncidentID: inc.IncidentID, SiteID: "other-site", Actor: "service:t1 (bot)"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign site ack: err = %v, want ErrNotFound", err)
	}

	// Oversized note and control chars -> ErrInvalidNote, and error never echoes the note.
	canary := "SENSITIVE_CANARY_" + strings.Repeat("a", MaxAckNoteLen)
	if _, err := svc.AckIncident(ctx, AckInput{IncidentID: inc.IncidentID, Actor: "alice", Note: canary}); !errors.Is(err, ErrInvalidNote) {
		t.Fatalf("oversized note: err = %v, want ErrInvalidNote", err)
	} else if strings.Contains(err.Error(), "SENSITIVE_CANARY") {
		t.Fatalf("oversized note error echoed note text: %v", err)
	}
	for _, bad := range []string{"line1\nline2", "has\x00null", "ansi\x1b[31mred"} {
		if _, err := svc.AckIncident(ctx, AckInput{IncidentID: inc.IncidentID, Actor: "alice", Note: bad}); !errors.Is(err, ErrInvalidNote) {
			t.Errorf("control-char note %q: err = %v, want ErrInvalidNote", bad, err)
		}
	}

	// Valid bounded note succeeds and records actor, time, note, and timeline.
	res, err := svc.AckIncident(ctx, AckInput{
		IncidentID: inc.IncidentID,
		SiteID:     "acksite21",
		Actor:      "mcp:tok01 (oncall-agent)",
		Note:       "  investigating deploy #42  ",
	})
	if err != nil {
		t.Fatalf("ack: %v", err)
	}
	if res.AlreadyAcked {
		t.Fatal("first ack reported AlreadyAcked=true")
	}
	if res.Incident.AcknowledgedAt == 0 || res.Incident.AcknowledgedBy != "mcp:tok01 (oncall-agent)" {
		t.Fatalf("ack state = %+v", res.Incident)
	}
	if res.Incident.AckNote != "investigating deploy #42" {
		t.Fatalf("ack_note = %q, want trimmed bounded note", res.Incident.AckNote)
	}

	// Repeat ack with a different actor and different note is idempotent and
	// returns current state without echoing the new note or appending a second event.
	rep, err := svc.AckIncident(ctx, AckInput{
		IncidentID: inc.IncidentID,
		Actor:      "bob",
		Note:       "SECOND_NOTE_MUST_NOT_APPEAR",
	})
	if err != nil {
		t.Fatalf("repeat ack: %v", err)
	}
	if !rep.AlreadyAcked {
		t.Fatal("repeat ack reported AlreadyAcked=false")
	}
	if rep.Incident.AcknowledgedBy != "mcp:tok01 (oncall-agent)" || rep.Incident.AcknowledgedAt != res.Incident.AcknowledgedAt {
		t.Fatalf("repeat ack mutated original state: %+v", rep.Incident)
	}
	if rep.Incident.AckNote != "investigating deploy #42" {
		t.Fatalf("repeat ack note = %q, want original note", rep.Incident.AckNote)
	}

	timeline, err := svc.Timeline(ctx, inc.IncidentID)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	if len(timeline) != 1 || timeline[0].Kind != EventAck || timeline[0].Actor != "mcp:tok01 (oncall-agent)" || timeline[0].Detail != "investigating deploy #42" {
		t.Fatalf("timeline = %+v", timeline)
	}
}

func TestCloseByRecordsActorAndRefusesUnknown(t *testing.T) {
	ctx := context.Background()
	svc := ackFixture(t)

	if _, err := svc.CloseBy(ctx, "unknown-close-id", "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CloseBy unknown: err = %v, want ErrNotFound", err)
	}
	if err := svc.Close(ctx, "unknown-close-id"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Close unknown: err = %v, want ErrNotFound", err)
	}

	inc, err := svc.Create(ctx, CreateInput{SiteID: "closesite21", Title: "DB latency", Severity: "warning"}, "alice")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() {
		_, _ = svc.db.SQL().Exec(ctx, `DELETE FROM incidents WHERE incident_id = $1`, inc.IncidentID)
		_, _ = svc.db.SQL().Exec(ctx, `DELETE FROM incident_events WHERE incident_id = $1`, inc.IncidentID)
	})

	if _, err := svc.AckIncident(ctx, AckInput{IncidentID: inc.IncidentID, Actor: "alice", Note: "on it"}); err != nil {
		t.Fatalf("ack: %v", err)
	}

	closed, err := svc.CloseBy(ctx, inc.IncidentID, "bob")
	if err != nil {
		t.Fatalf("CloseBy: %v", err)
	}
	if closed.EndedAt == 0 || closed.ClosedBy != "bob" {
		t.Fatalf("closed state = %+v", closed)
	}
	if closed.AcknowledgedBy != "alice" || closed.AckNote != "on it" {
		t.Fatalf("CloseBy dropped ack fields: %+v", closed)
	}

	got, err := svc.Get(ctx, inc.IncidentID)
	if err != nil || got == nil {
		t.Fatalf("get: %v %v", got, err)
	}
	if got.ClosedBy != "bob" || got.EndedAt == 0 || got.AckNote != "on it" {
		t.Fatalf("persisted closed incident = %+v", got)
	}

	// Repeat CloseBy preserves original closer and time without a second closed timeline event.
	rep, err := svc.CloseBy(ctx, inc.IncidentID, "charlie")
	if err != nil {
		t.Fatalf("repeat CloseBy: %v", err)
	}
	if rep.ClosedBy != "bob" || rep.EndedAt != closed.EndedAt {
		t.Fatalf("repeat CloseBy overwrote closer: %+v", rep)
	}

	timeline, err := svc.Timeline(ctx, inc.IncidentID)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	closedEvents := 0
	for _, ev := range timeline {
		if ev.Kind == EventClosed {
			closedEvents++
			if ev.Actor != "bob" {
				t.Fatalf("closed timeline actor = %q, want bob", ev.Actor)
			}
		}
	}
	if closedEvents != 1 {
		t.Fatalf("closed timeline events = %d, want 1", closedEvents)
	}
}
