package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/audit"
	"github.com/useteploy/teploy-observe/internal/auth"
	"github.com/useteploy/teploy-observe/internal/incidents"
	"github.com/useteploy/teploy-observe/internal/nucleustest"
	"github.com/useteploy/teploy-observe/internal/schema"
)

type incidentHTTPFixture struct {
	handler   http.Handler
	incidents *incidents.Service
	authSvc   *auth.AuthService
	auditSvc  *audit.Service
	editorJWT string
	viewerJWT string
	db        *nucleus.Client
}

func newIncidentHTTPFixture(t *testing.T) *incidentHTTPFixture {
	t.Helper()
	ctx := context.Background()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Skipf("nucleus not reachable: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := schema.Apply(ctx, db); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	authSvc := auth.NewAuthService(db, strings.Repeat("i", 48), logger)
	_, err = authSvc.EnsureAdmin(ctx, "inc-admin-"+randHex(t), "incident-test-password-1234")
	if err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	editorP, err := authSvc.Principals().CreateLocal(ctx, "editor-"+randHex(t), "", "hash", auth.RoleEditor, "", "managed")
	if err != nil {
		t.Fatalf("create editor: %v", err)
	}
	viewerP, err := authSvc.Principals().CreateLocal(ctx, "viewer-"+randHex(t), "", "hash", auth.RoleViewer, "", "managed")
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	editorJWT, err := authSvc.GenerateToken(editorP.ID, editorP.Username, auth.RoleEditor, editorP.TokenVersion)
	if err != nil {
		t.Fatalf("editor jwt: %v", err)
	}
	viewerJWT, err := authSvc.GenerateToken(viewerP.ID, viewerP.Username, auth.RoleViewer, viewerP.TokenVersion)
	if err != nil {
		t.Fatalf("viewer jwt: %v", err)
	}
	incSvc := incidents.NewService(db)
	auditSvc := audit.NewService(db, []byte("incident-http-test-hmac-key-32bytes"))

	mux := http.NewServeMux()
	jwtMW := auth.JWTAuthMiddleware(authSvc)
	requireEditor := auth.RequireRole(authSvc, auth.RoleAdmin, auth.RoleEditor)
	mux.Handle("POST /api/v1/incidents/{incident_id}/close", jwtMW(requireEditor(incidentsCloseHandler(incSvc, authSvc))))
	mux.Handle("POST /api/v1/incidents/{incident_id}/ack", jwtMW(requireEditor(boundedRequestBody(64<<10)(incidentsAckHandler(incSvc, authSvc, auditSvc)))))

	parseActor := func(tok string) (string, bool) {
		claims, err := authSvc.ValidateToken(tok)
		if err != nil {
			return "", false
		}
		u, _ := claims["username"].(string)
		return u, u != ""
	}
	wrapped := auditMiddleware(auditSvc, parseActor, logger)(mux)
	return &incidentHTTPFixture{
		handler:   wrapped,
		incidents: incSvc,
		authSvc:   authSvc,
		auditSvc:  auditSvc,
		editorJWT: editorJWT,
		viewerJWT: viewerJWT,
		db:        db,
	}
}

func (f *incidentHTTPFixture) do(method, path, jwt, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if jwt != "" {
		req.Header.Set("Authorization", "Bearer "+jwt)
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func TestIncidentsHTTPCloseAttributesActorAndReturns404ForUnknown(t *testing.T) {
	f := newIncidentHTTPFixture(t)
	ctx := context.Background()

	// Unknown incident id -> 404 (was 204).
	rec := f.do(http.MethodPost, "/api/v1/incidents/nonexistent-close-id/close", f.editorJWT, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown close status = %d (%s), want 404", rec.Code, rec.Body)
	}

	inc, err := f.incidents.Create(ctx, incidents.CreateInput{SiteID: "close-http-site", Title: "High error rate", Severity: "critical"}, "alert")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.db.SQL().Exec(ctx, `DELETE FROM incidents WHERE incident_id = $1`, inc.IncidentID)
		_, _ = f.db.SQL().Exec(ctx, `DELETE FROM incident_events WHERE incident_id = $1`, inc.IncidentID)
	})

	// Viewer refused.
	rec = f.do(http.MethodPost, "/api/v1/incidents/"+inc.IncidentID+"/close", f.viewerJWT, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer close status = %d, want 403", rec.Code)
	}

	// Editor closes -> keeps existing 204 No Content and records closing actor.
	rec = f.do(http.MethodPost, "/api/v1/incidents/"+inc.IncidentID+"/close", f.editorJWT, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("editor close status = %d (%s), want 204", rec.Code, rec.Body)
	}

	claims, _ := f.authSvc.ValidateToken(f.editorJWT)
	wantActor, _ := claims["username"].(string)

	got, err := f.incidents.Get(ctx, inc.IncidentID)
	if err != nil || got == nil {
		t.Fatalf("get: %v %v", got, err)
	}
	if got.EndedAt == 0 || got.ClosedBy != wantActor {
		t.Fatalf("closed incident = %+v, want ended_at>0 and closed_by=%q", got, wantActor)
	}
	timeline, err := f.incidents.Timeline(ctx, inc.IncidentID)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	foundClosed := false
	for _, ev := range timeline {
		if ev.Kind == incidents.EventClosed && ev.Actor == wantActor {
			foundClosed = true
		}
	}
	if !foundClosed {
		t.Fatalf("expected closed timeline event attributed to %q, got %+v", wantActor, timeline)
	}
}

func TestIncidentsHTTPAckRecordsActorNoteIdempotentAndAudited(t *testing.T) {
	f := newIncidentHTTPFixture(t)
	ctx := context.Background()

	// Unknown incident id -> 404.
	rec := f.do(http.MethodPost, "/api/v1/incidents/nonexistent-ack-id/ack", f.editorJWT, `{"note":"checking"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown ack status = %d (%s), want 404", rec.Code, rec.Body)
	}

	inc, err := f.incidents.Create(ctx, incidents.CreateInput{SiteID: "ack-http-site", Title: "Checkout errors", Severity: "critical"}, "alert")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.db.SQL().Exec(ctx, `DELETE FROM incidents WHERE incident_id = $1`, inc.IncidentID)
		_, _ = f.db.SQL().Exec(ctx, `DELETE FROM incident_events WHERE incident_id = $1`, inc.IncidentID)
	})

	// Viewer refused.
	rec = f.do(http.MethodPost, "/api/v1/incidents/"+inc.IncidentID+"/ack", f.viewerJWT, `{"note":"nope"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer ack status = %d, want 403", rec.Code)
	}

	// Oversized note rejected with 400 and never echoed back.
	canary := "HTTP_CANARY_" + strings.Repeat("z", incidents.MaxAckNoteLen)
	rec = f.do(http.MethodPost, "/api/v1/incidents/"+inc.IncidentID+"/ack", f.editorJWT, `{"note":"`+canary+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized note status = %d, want 400", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "HTTP_CANARY") {
		t.Fatalf("oversized note response echoed caller text: %s", rec.Body)
	}

	claims, _ := f.authSvc.ValidateToken(f.editorJWT)
	wantActor, _ := claims["username"].(string)

	// Initial ack succeeds with 200 and current state.
	rec = f.do(http.MethodPost, "/api/v1/incidents/"+inc.IncidentID+"/ack", f.editorJWT, `{"note":"investigating rollup lag"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("ack status = %d (%s), want 200", rec.Code, rec.Body)
	}
	var first incidents.AckResult
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode ack response: %v", err)
	}
	if first.AlreadyAcked || first.Incident.AcknowledgedAt == 0 || first.Incident.AcknowledgedBy != wantActor || first.Incident.AckNote != "investigating rollup lag" {
		t.Fatalf("first ack result = %+v", first)
	}

	// Repeat ack is idempotent: returns original state, ignores new note, and writes no second audit entry.
	rec = f.do(http.MethodPost, "/api/v1/incidents/"+inc.IncidentID+"/ack", f.editorJWT, `{"note":"IGNORED_SECOND_NOTE"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("repeat ack status = %d (%s), want 200", rec.Code, rec.Body)
	}
	var repeat incidents.AckResult
	if err := json.Unmarshal(rec.Body.Bytes(), &repeat); err != nil {
		t.Fatalf("decode repeat ack: %v", err)
	}
	if !repeat.AlreadyAcked || repeat.Incident.AcknowledgedAt != first.Incident.AcknowledgedAt || repeat.Incident.AcknowledgedBy != wantActor || repeat.Incident.AckNote != "investigating rollup lag" {
		t.Fatalf("repeat ack result = %+v", repeat)
	}
	if strings.Contains(rec.Body.String(), "IGNORED_SECOND_NOTE") {
		t.Fatalf("repeat ack echoed ignored note: %s", rec.Body)
	}

	// Verify exactly one success audit entry for this incident ack in the tamper-evident trail.
	events, err := f.auditSvc.List(ctx, audit.Filter{Actor: wantActor, Action: "incidents.ack"})
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	matching := 0
	for _, ev := range events {
		if ev.Target == inc.IncidentID && ev.Result == audit.ResultSuccess {
			matching++
			if ev.ActorType != audit.ActorUser || ev.SiteID != "ack-http-site" {
				t.Errorf("audit event = %+v", ev)
			}
			if strings.Contains(ev.Metadata, "IGNORED_SECOND_NOTE") {
				t.Errorf("audit leaked ignored repeat note: %s", ev.Metadata)
			}
		}
	}
	if matching != 1 {
		t.Fatalf("success audit rows for incident ack = %d, want 1 (all=%+v)", matching, events)
	}
}
