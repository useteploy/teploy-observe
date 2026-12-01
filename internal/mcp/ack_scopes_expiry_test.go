package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/useteploy/teploy-observe/internal/audit"
	"github.com/useteploy/teploy-observe/internal/incidents"
)

func TestMCPAckScopeGatingAndVisibility(t *testing.T) {
	b := &fakeBackend{generated: "SELECT ts_bucket, pageviews FROM stats_daily"}
	v := &memVerifier{tokens: map[string]Token{
		TokenPrefix + "viewer":       {ID: "vw01", Name: "viewer-old", Role: RoleViewer},
		TokenPrefix + "editor":       {ID: "ed01", Name: "editor-old", Role: RoleEditor},
		TokenPrefix + "inc-read":     {ID: "ir01", Name: "inc-read-tok", Role: RoleViewer, Scopes: []string{ScopeIncidentsRead}},
		TokenPrefix + "inc-ack":      {ID: "ia01", Name: "inc-ack-tok", Role: RoleViewer, Scopes: []string{ScopeIncidentsAck}},
		TokenPrefix + "inc-both":     {ID: "ib01", Name: "inc-both-tok", Role: RoleViewer, Scopes: []string{ScopeIncidentsRead, ScopeIncidentsAck}},
		TokenPrefix + "expired-ack":  {ID: "ex01", Name: "expired-tok", Role: RoleViewer, Scopes: []string{ScopeIncidentsAck}, ExpiresAt: time.Now().Add(-time.Minute).UnixMilli()},
		TokenPrefix + "future-valid": {ID: "fv01", Name: "future-tok", Role: RoleViewer, Scopes: []string{ScopeIncidentsAck}, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()},
	}}
	rec := &recordingAudit{}
	srv := httptest.NewServer(NewHandler(v, Tools(b), "test", rec))
	defer srv.Close()

	listNames := func(tok string) []string {
		out := rpc(t, srv.URL, tok, "tools/list", nil)
		raw := out["result"].(map[string]interface{})["tools"].([]interface{})
		names := make([]string, 0, len(raw))
		for _, item := range raw {
			names = append(names, item.(map[string]interface{})["name"].(string))
		}
		return names
	}
	has := func(names []string, want string) bool {
		for _, n := range names {
			if n == want {
				return true
			}
		}
		return false
	}

	// Tokens without incidents:ack (including viewer, editor, and incidents:read)
	// MUST NOT see observe_incident_ack and MUST be refused calling it.
	for _, tok := range []string{TokenPrefix + "viewer", TokenPrefix + "editor", TokenPrefix + "inc-read"} {
		names := listNames(tok)
		if has(names, "observe_incident_ack") {
			t.Errorf("token %s without incidents:ack saw observe_incident_ack in tools/list: %v", tok, names)
		}
		res := callTool(t, srv.URL, tok, "observe_incident_ack", map[string]interface{}{"incident_id": "inc-1"})
		if res["isError"] != true {
			t.Errorf("token %s without incidents:ack was allowed to call observe_incident_ack: %v", tok, res)
		}
	}
	if len(b.calls) != 0 {
		t.Fatalf("refused ack calls reached backend: %v", b.calls)
	}

	// incidents:read-only token sees ONLY observe_list_incidents and is refused
	// non-incident reads (e.g. observe_list_flags, observe_live_stats, observe_query).
	incReadTools := listNames(TokenPrefix + "inc-read")
	if len(incReadTools) != 1 || incReadTools[0] != "observe_list_incidents" {
		t.Fatalf("incidents:read token tools = %v, want [observe_list_incidents]", incReadTools)
	}
	if res := callTool(t, srv.URL, TokenPrefix+"inc-read", "observe_list_incidents", nil); res["isError"] == true {
		t.Fatalf("incidents:read refused observe_list_incidents: %v", res)
	}
	for _, denied := range []string{"observe_list_flags", "observe_live_stats", "observe_tables", "observe_query"} {
		res := callTool(t, srv.URL, TokenPrefix+"inc-read", denied, map[string]interface{}{"sql": "SELECT count(*) AS n FROM stats_daily"})
		if res["isError"] != true {
			t.Errorf("incidents:read token was allowed non-incident read %s: %v", denied, res)
		}
	}

	// Existing tokens (viewer/editor with no scopes) keep all 7 existing read tools unchanged.
	for _, tok := range []string{TokenPrefix + "viewer", TokenPrefix + "editor"} {
		names := listNames(tok)
		if len(names) != 7 {
			t.Errorf("legacy token %s tools count = %d (%v), want 7", tok, len(names), names)
		}
	}

	// Token with incidents:ack sees observe_incident_ack and can call it;
	// actor carries both token id and name.
	if !has(listNames(TokenPrefix+"inc-ack"), "observe_incident_ack") {
		t.Fatal("token with incidents:ack did not see observe_incident_ack")
	}
	res := callTool(t, srv.URL, TokenPrefix+"inc-ack", "observe_incident_ack", map[string]interface{}{
		"incident_id": "inc-42",
		"note":        "triaging now",
	})
	if res["isError"] == true {
		t.Fatalf("authorized ack failed: %v", res)
	}
	var ackOut IncidentAckResult
	if err := json.Unmarshal([]byte(resultText(t, res)), &ackOut); err != nil {
		t.Fatalf("unmarshal ack output: %v", err)
	}
	if ackOut.AcknowledgedBy != "mcp:ia01 (inc-ack-tok)" || ackOut.AckNote != "triaging now" || ackOut.AlreadyAcked {
		t.Fatalf("ackOut = %+v", ackOut)
	}

	// Repeat ack returns AlreadyAcked=true and marks the audit completion as repeat.
	repRes := callTool(t, srv.URL, TokenPrefix+"inc-ack", "observe_incident_ack", map[string]interface{}{
		"incident_id": "inc-42",
		"note":        "SECOND_NOTE_IGNORED",
	})
	if repRes["isError"] == true {
		t.Fatalf("repeat ack failed: %v", repRes)
	}
	if strings.Contains(resultText(t, repRes), "SECOND_NOTE_IGNORED") {
		t.Fatalf("repeat ack echoed ignored note: %s", resultText(t, repRes))
	}
	var repOut IncidentAckResult
	if err := json.Unmarshal([]byte(resultText(t, repRes)), &repOut); err != nil {
		t.Fatal(err)
	}
	if !repOut.AlreadyAcked || repOut.AckNote != "triaging now" {
		t.Fatalf("repOut = %+v", repOut)
	}
	foundRepeatAudit := false
	for _, ev := range rec.all() {
		if ev.Action == "mcp.observe_incident_ack" && ev.Result == audit.ResultSuccess && strings.Contains(ev.Metadata, `"repeat":true`) {
			foundRepeatAudit = true
		}
	}
	if !foundRepeatAudit {
		t.Fatalf("repeat ack completion audit missing repeat:true: %+v", rec.all())
	}

	// Oversized note is refused before backend and never echoed in response or audit.
	canary := "MCP_CANARY_" + strings.Repeat("q", incidents.MaxAckNoteLen)
	overRes := callTool(t, srv.URL, TokenPrefix+"inc-ack", "observe_incident_ack", map[string]interface{}{
		"incident_id": "inc-99",
		"note":        canary,
	})
	if overRes["isError"] != true {
		t.Fatalf("oversized note was accepted: %v", overRes)
	}
	if strings.Contains(resultText(t, overRes), "MCP_CANARY") {
		t.Fatalf("oversized note error echoed caller text: %s", resultText(t, overRes))
	}
	for _, ev := range rec.all() {
		if strings.Contains(ev.Metadata, "MCP_CANARY") {
			t.Fatalf("audit metadata echoed rejected oversized note: %s", ev.Metadata)
		}
	}

	// Expired token is refused on MCP with 401 and audited as mcp.auth denied.
	resp := rawPost(t, srv.URL, TokenPrefix+"expired-ack", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired MCP token status = %d, want 401", resp.StatusCode)
	}

	// Token with future expires_at succeeds.
	if !has(listNames(TokenPrefix+"future-valid"), "observe_incident_ack") {
		t.Fatal("non-expired token with future expires_at failed")
	}
}

func TestTokenScopesAndExpiryAgainstEngine(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	// Unknown scope refused.
	if _, _, err := s.CreateWithOptions(ctx, "bad-scope", RoleViewer, CreateOptions{Scopes: []string{"admin:all"}}); err == nil {
		t.Fatal("unknown MCP scope must be refused")
	}

	// Past expiry refused on mint.
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	if _, _, err := s.CreateWithOptions(ctx, "past-exp", RoleViewer, CreateOptions{ExpiresAt: now.Add(-time.Second).UnixMilli()}); err == nil {
		t.Fatal("past expires_at must be refused on mint")
	}

	// Mint token with scope + future expiry.
	expAt := now.Add(time.Hour).UnixMilli()
	plain, tok, err := s.CreateWithOptions(ctx, "expiring-ack", RoleViewer, CreateOptions{
		Scopes:    []string{ScopeIncidentsAck},
		ExpiresAt: expAt,
	})
	if err != nil {
		t.Fatalf("create with options: %v", err)
	}
	if tok.ExpiresAt != expAt || tok.Expired || !tok.HasScope(ScopeIncidentsAck) {
		t.Fatalf("created tok = %+v", tok)
	}

	// Mint legacy-style token with no expiry and no scopes.
	legacyPlain, legacyTok, err := s.Create(ctx, "no-expiry-legacy", RoleViewer)
	if err != nil {
		t.Fatalf("create legacy: %v", err)
	}
	if legacyTok.ExpiresAt != 0 || legacyTok.Expired || len(legacyTok.Scopes) != 0 {
		t.Fatalf("legacy tok = %+v", legacyTok)
	}

	// Before expiry: both verify.
	got, ok := s.Verify(ctx, plain)
	if !ok || !got.HasScope(ScopeIncidentsAck) || got.ExpiresAt != expAt {
		t.Fatalf("verify before expiry = %+v %v", got, ok)
	}
	if _, ok := s.Verify(ctx, legacyPlain); !ok {
		t.Fatal("legacy token failed verify")
	}

	// Advance clock past expiry: expiring token is rejected and List reports expired=true;
	// no-expiry token keeps working and reports expired=false.
	now = now.Add(2 * time.Hour)
	if _, ok := s.Verify(ctx, plain); ok {
		t.Fatal("expired MCP token still verified")
	}
	if _, ok := s.Verify(ctx, legacyPlain); !ok {
		t.Fatal("no-expiry MCP token stopped working after clock advance")
	}

	list, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	foundExp, foundLegacy := false, false
	for _, item := range list {
		if item.ID == tok.ID {
			foundExp = true
			if item.ExpiresAt != expAt || !item.Expired || !item.HasScope(ScopeIncidentsAck) {
				t.Errorf("listed expired token = %+v, want expires_at=%d expired=true", item, expAt)
			}
		}
		if item.ID == legacyTok.ID {
			foundLegacy = true
			if item.ExpiresAt != 0 || item.Expired {
				t.Errorf("listed no-expiry token = %+v, want expires_at=0 expired=false", item)
			}
		}
	}
	if !foundExp || !foundLegacy {
		t.Fatalf("missing tokens in List: exp=%v legacy=%v", foundExp, foundLegacy)
	}
}
