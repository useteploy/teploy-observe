package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/neutronauth"

	"github.com/useteploy/teploy-observe/internal/audit"
	"github.com/useteploy/teploy-observe/internal/auth"
	"github.com/useteploy/teploy-observe/internal/incidents"
	"github.com/useteploy/teploy-observe/internal/svctoken"
)

func TestServiceTokenIncidentsReadCanReadIncidentsAndNothingElse(t *testing.T) {
	f := newSvcFixture(t)
	ctx := context.Background()
	site := f.ownedSite(t)
	otherSite := f.ownedSite(t)

	inc, err := f.incidents.Create(ctx, incidents.CreateInput{SiteID: site, Title: "Checkout spike", Severity: "critical"}, "alert")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.db.SQL().Exec(ctx, `DELETE FROM incidents WHERE incident_id = $1`, inc.IncidentID)
		_, _ = f.db.SQL().Exec(ctx, `DELETE FROM incident_events WHERE incident_id = $1`, inc.IncidentID)
	})

	readTok := f.token(t, svctoken.ScopeIncidentsRead)

	// Allowed: active incidents on owned site.
	rec := f.do(t, http.MethodGet, "/api/v1/service/sites/"+site+"/incidents", readTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET incidents status = %d (%s), want 200", rec.Code, rec.Body)
	}
	var list []incidents.Incident
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].IncidentID != inc.IncidentID {
		t.Fatalf("incidents = %+v, want [%s]", list, inc.IncidentID)
	}

	// Allowed: range query on owned site.
	from := inc.StartedAt - 60_000
	to := inc.StartedAt + 60_000
	rec = f.do(t, http.MethodGet, fmt.Sprintf("/api/v1/service/sites/%s/incidents?from=%d&to=%d", site, from, to), readTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET incidents range status = %d (%s), want 200", rec.Code, rec.Body)
	}

	// Bad range query params -> 400.
	for _, q := range []string{"?from=abc&to=123", "?from=100", "?to=100", "?from=200&to=100"} {
		if r := f.do(t, http.MethodGet, "/api/v1/service/sites/"+site+"/incidents"+q, readTok, ""); r.Code != http.StatusBadRequest {
			t.Errorf("GET incidents%s: status %d, want 400", q, r.Code)
		}
	}

	// Empty site returns [] (never null).
	emptyRec := f.do(t, http.MethodGet, "/api/v1/service/sites/"+otherSite+"/incidents", readTok, "")
	if emptyRec.Code != http.StatusOK || strings.TrimSpace(emptyRec.Body.String()) != "[]" {
		t.Fatalf("empty incidents = %d %q, want 200 []", emptyRec.Code, emptyRec.Body.String())
	}

	// Refused (403) on EVERY non-incident read and write route.
	deniedRoutes := []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/service/sites/" + site + "/alerts/rules", ""},
		{http.MethodGet, "/api/v1/service/sites/" + site + "/alerts/history", ""},
		{http.MethodPost, "/api/v1/service/sites/" + site + "/incidents/" + inc.IncidentID + "/ack", `{}`},
		{http.MethodPost, "/api/v1/service/sites", `{"external_ref":"app:x"}`},
		{http.MethodPost, "/api/v1/service/sites/" + site + "/keys", `{"label":"x"}`},
		{http.MethodPost, "/api/v1/service/sites/" + site + "/share", `{}`},
		{http.MethodPost, "/api/v1/service/sites/" + site + "/webhooks", `{"url":"https://example.com/h"}`},
	}
	for _, rt := range deniedRoutes {
		if r := f.do(t, rt.method, rt.path, readTok, rt.body); r.Code != http.StatusForbidden {
			t.Errorf("incidents:read on %s %s: status %d, want 403", rt.method, rt.path, r.Code)
		}
	}
}

// Explicit table test proving every pre-existing service-token scope keeps its
// exact prior access and gains neither incidents:read nor incidents:ack.
func TestServiceTokenExistingScopesUnchangedTable(t *testing.T) {
	f := newSvcFixture(t)
	ctx := context.Background()
	site := f.ownedSite(t)
	inc, err := f.incidents.Create(ctx, incidents.CreateInput{SiteID: site, Title: "Scope table test", Severity: "warning"}, "alert")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.db.SQL().Exec(ctx, `DELETE FROM incidents WHERE incident_id = $1`, inc.IncidentID)
		_, _ = f.db.SQL().Exec(ctx, `DELETE FROM incident_events WHERE incident_id = $1`, inc.IncidentID)
	})

	cases := []struct {
		scope         string
		allowedMethod string
		allowedPath   string
		allowedBody   string
		wantOK        int
	}{
		{svctoken.ScopeSitesCreate, http.MethodPost, "/api/v1/service/sites", `{"external_ref":"legacy-table-` + randHex(t) + `"}`, http.StatusCreated},
		{svctoken.ScopeKeysMint, http.MethodPost, "/api/v1/service/sites/" + site + "/keys", `{"label":"legacy"}`, http.StatusCreated},
		{svctoken.ScopeShareMint, http.MethodPost, "/api/v1/service/sites/" + site + "/share", `{}`, http.StatusCreated},
		{svctoken.ScopeWebhooksWrite, http.MethodPost, "/api/v1/service/sites/" + site + "/webhooks", `{"name":"legacy","url":"https://example.com/hook"}`, http.StatusCreated},
		{svctoken.ScopeAlertsRead, http.MethodGet, "/api/v1/service/sites/" + site + "/alerts/rules", "", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.scope, func(t *testing.T) {
			tok := f.token(t, tc.scope)
			if r := f.do(t, tc.allowedMethod, tc.allowedPath, tok, tc.allowedBody); r.Code != tc.wantOK {
				t.Errorf("%s lost existing access on %s %s: status %d (%s), want %d", tc.scope, tc.allowedMethod, tc.allowedPath, r.Code, r.Body, tc.wantOK)
			}
			if r := f.do(t, http.MethodGet, "/api/v1/service/sites/"+site+"/incidents", tok, ""); r.Code != http.StatusForbidden {
				t.Errorf("existing scope %s must NOT imply incidents:read: status %d, want 403", tc.scope, r.Code)
			}
			if r := f.do(t, http.MethodPost, "/api/v1/service/sites/"+site+"/incidents/"+inc.IncidentID+"/ack", tok, `{}`); r.Code != http.StatusForbidden {
				t.Errorf("existing scope %s must NOT imply incidents:ack: status %d, want 403", tc.scope, r.Code)
			}
		})
	}
}

func TestServiceTokenIncidentAckFlowIdempotencyNoteAndAudit(t *testing.T) {
	f := newSvcFixture(t)
	ctx := context.Background()
	site := f.ownedSite(t)
	otherSite := f.ownedSite(t)

	inc, err := f.incidents.Create(ctx, incidents.CreateInput{SiteID: site, Title: "API 5xx", Severity: "critical"}, "alert")
	if err != nil {
		t.Fatal(err)
	}
	otherInc, err := f.incidents.Create(ctx, incidents.CreateInput{SiteID: otherSite, Title: "Other site alert", Severity: "warning"}, "alert")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.db.SQL().Exec(ctx, `DELETE FROM incidents WHERE incident_id IN ($1, $2)`, inc.IncidentID, otherInc.IncidentID)
		_, _ = f.db.SQL().Exec(ctx, `DELETE FROM incident_events WHERE incident_id IN ($1, $2)`, inc.IncidentID, otherInc.IncidentID)
	})

	tokName := "pager-bot-" + randHex(t)
	ackTok, tokRec, err := f.tokens.Create(ctx, tokName, f.manager, "root", []string{svctoken.ScopeIncidentsAck})
	if err != nil {
		t.Fatal(err)
	}
	readOnlyTok := f.token(t, svctoken.ScopeIncidentsRead)

	ackPath := "/api/v1/service/sites/" + site + "/incidents/" + inc.IncidentID + "/ack"

	// Token without incidents:ack is refused with 403.
	if r := f.do(t, http.MethodPost, ackPath, readOnlyTok, `{}`); r.Code != http.StatusForbidden {
		t.Fatalf("without incidents:ack: status %d, want 403", r.Code)
	}

	// Unknown incident id -> 404.
	if r := f.do(t, http.MethodPost, "/api/v1/service/sites/"+site+"/incidents/no-such-inc/ack", ackTok, `{}`); r.Code != http.StatusNotFound {
		t.Fatalf("unknown incident ack: status %d, want 404", r.Code)
	}

	// Incident belonging to another site (even one the same manager owns) -> 404.
	if r := f.do(t, http.MethodPost, "/api/v1/service/sites/"+site+"/incidents/"+otherInc.IncidentID+"/ack", ackTok, `{}`); r.Code != http.StatusNotFound {
		t.Fatalf("cross-site incident ack: status %d, want 404", r.Code)
	}

	// Oversized note -> 400 and never echoed in response or audit.
	canary := "SVC_CANARY_" + strings.Repeat("m", incidents.MaxAckNoteLen)
	overRec := f.do(t, http.MethodPost, ackPath, ackTok, `{"note":"`+canary+`"}`)
	if overRec.Code != http.StatusBadRequest {
		t.Fatalf("oversized note status = %d, want 400", overRec.Code)
	}
	if strings.Contains(overRec.Body.String(), "SVC_CANARY") {
		t.Fatalf("oversized note response echoed caller text: %s", overRec.Body)
	}

	// Authorized ack records token id + name, bounded note, and audits with repeat:false.
	rec := f.do(t, http.MethodPost, ackPath, ackTok, `{"note":"oncall acknowledged"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("ack status = %d (%s), want 200", rec.Code, rec.Body)
	}
	var first incidents.AckResult
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	wantActor := fmt.Sprintf("service:%s (%s)", tokRec.ID, tokRec.Name)
	if first.AlreadyAcked || first.Incident.AcknowledgedAt == 0 || first.Incident.AcknowledgedBy != wantActor || first.Incident.AckNote != "oncall acknowledged" {
		t.Fatalf("first ack = %+v, want actor %q", first, wantActor)
	}

	// Repeat ack is idempotent, ignores second note, and audit completion marks repeat:true.
	repRec := f.do(t, http.MethodPost, ackPath, ackTok, `{"note":"IGNORED_SVC_SECOND_NOTE"}`)
	if repRec.Code != http.StatusOK {
		t.Fatalf("repeat ack status = %d (%s), want 200", repRec.Code, repRec.Body)
	}
	if strings.Contains(repRec.Body.String(), "IGNORED_SVC_SECOND_NOTE") {
		t.Fatalf("repeat ack echoed ignored note: %s", repRec.Body)
	}
	var rep incidents.AckResult
	if err := json.Unmarshal(repRec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if !rep.AlreadyAcked || rep.Incident.AcknowledgedAt != first.Incident.AcknowledgedAt || rep.Incident.AcknowledgedBy != wantActor || rep.Incident.AckNote != "oncall acknowledged" {
		t.Fatalf("repeat ack = %+v", rep)
	}

	var sawFirstAudit, sawRepeatAudit bool
	for _, ev := range f.audit.all() {
		if strings.Contains(ev.Metadata, "SVC_CANARY") || strings.Contains(ev.Metadata, "IGNORED_SVC_SECOND_NOTE") {
			t.Fatalf("audit leaked rejected or ignored note: %s", ev.Metadata)
		}
		if ev.Action == "service.incidents.ack" && ev.Actor == tokRec.ID && ev.Result == audit.ResultSuccess {
			if strings.Contains(ev.Metadata, `"repeat":false`) {
				sawFirstAudit = true
			}
			if strings.Contains(ev.Metadata, `"repeat":true`) {
				sawRepeatAudit = true
			}
		}
	}
	if !sawFirstAudit || !sawRepeatAudit {
		t.Fatalf("expected initial (repeat:false) and repeat (repeat:true) audit rows: first=%v repeat=%v events=%+v", sawFirstAudit, sawRepeatAudit, f.audit.all())
	}
}

func TestServiceTokenExpiryHTTPMintVerifyAndList(t *testing.T) {
	f := newSvcFixture(t)
	site := f.ownedSite(t)
	createH := serviceTokensCreateHandler(f.tokens)
	listH := serviceTokensListHandler(f.tokens)

	adminReq := func(method, path, body string) *http.Request {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		ctx := neutronauth.WithClaims(auth.WithRole(req.Context(), auth.RoleAdmin), neutronauth.Claims{"username": "root"})
		return req.WithContext(ctx)
	}

	// Bad expires_at values refused with 400.
	for _, body := range []string{
		`{"name":"past-ms","scopes":["incidents:read"],"expires_at":1000}`,
		`{"name":"past-rfc","scopes":["incidents:read"],"expires_at":"2020-01-01T00:00:00Z"}`,
		`{"name":"bad-exp","scopes":["incidents:read"],"expires_at":"nope"}`,
		`{"name":"neg-exp","scopes":["incidents:read"],"expires_at":-1}`,
	} {
		rec := httptest.NewRecorder()
		createH(rec, adminReq(http.MethodPost, "/api/v1/service-tokens", body))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d (%s), want 400", body, rec.Code, rec.Body)
		}
	}

	// Mint a short-lived token (150ms) and a no-expiry token.
	shortExp := time.Now().UTC().Add(150 * time.Millisecond).UnixMilli()
	rec := httptest.NewRecorder()
	createH(rec, adminReq(http.MethodPost, "/api/v1/service-tokens",
		fmt.Sprintf(`{"name":"short-%s","managed_by":"%s","scopes":["incidents:read","incidents:ack"],"expires_at":%d}`, randHex(t), f.manager, shortExp)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create short token: %d %s", rec.Code, rec.Body)
	}
	var shortResp struct {
		Token  string         `json:"token"`
		Record svctoken.Token `json:"record"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &shortResp); err != nil {
		t.Fatal(err)
	}
	if shortResp.Record.ExpiresAt != shortExp || shortResp.Record.Expired {
		t.Fatalf("short record = %+v", shortResp.Record)
	}

	noExpRec := httptest.NewRecorder()
	createH(noExpRec, adminReq(http.MethodPost, "/api/v1/service-tokens",
		fmt.Sprintf(`{"name":"forever-%s","managed_by":"%s","scopes":["incidents:read"]}`, randHex(t), f.manager)))
	if noExpRec.Code != http.StatusCreated {
		t.Fatalf("create no-expiry token: %d %s", noExpRec.Code, noExpRec.Body)
	}
	var noExpResp struct {
		Token  string         `json:"token"`
		Record svctoken.Token `json:"record"`
	}
	if err := json.Unmarshal(noExpRec.Body.Bytes(), &noExpResp); err != nil {
		t.Fatal(err)
	}

	// Wait past expiry.
	time.Sleep(200 * time.Millisecond)

	// Expired token is refused (401) on HTTP read and HTTP write.
	if r := f.do(t, http.MethodGet, "/api/v1/service/sites/"+site+"/incidents", shortResp.Token, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("expired token on GET incidents: status %d, want 401", r.Code)
	}
	if r := f.do(t, http.MethodPost, "/api/v1/service/sites/"+site+"/incidents/any/ack", shortResp.Token, `{}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("expired token on POST ack: status %d, want 401", r.Code)
	}

	// No-expiry token keeps working.
	if r := f.do(t, http.MethodGet, "/api/v1/service/sites/"+site+"/incidents", noExpResp.Token, ""); r.Code != http.StatusOK {
		t.Fatalf("no-expiry token on GET incidents: status %d, want 200", r.Code)
	}

	// List shows expires_at and expired=true for the expired token, expired=false for no-expiry.
	listRec := httptest.NewRecorder()
	listH(listRec, adminReq(http.MethodGet, "/api/v1/service-tokens", ""))
	if listRec.Code != http.StatusOK {
		t.Fatalf("list service tokens: %d %s", listRec.Code, listRec.Body)
	}
	var listed []svctoken.Token
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	sawShort, sawForever := false, false
	for _, tok := range listed {
		if tok.ID == shortResp.Record.ID {
			sawShort = tok.ExpiresAt == shortExp && tok.Expired
		}
		if tok.ID == noExpResp.Record.ID {
			sawForever = tok.ExpiresAt == 0 && !tok.Expired
		}
	}
	if !sawShort || !sawForever {
		t.Fatalf("list expiry state wrong: sawShort=%v sawForever=%v", sawShort, sawForever)
	}
}
