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

	"github.com/useteploy/teploy-observe/internal/audit"
	"github.com/useteploy/teploy-observe/internal/incidents"
	"github.com/useteploy/teploy-observe/internal/mcp"
	"github.com/useteploy/teploy-observe/internal/nucleustest"
	"github.com/useteploy/teploy-observe/internal/schema"
)

func TestMCPTokensHTTPMintWithScopesAndExpiryAndEndToEndAck(t *testing.T) {
	ctx := context.Background()
	db, err := nucleus.Connect(ctx, nucleustest.DSN(t))
	if err != nil {
		t.Skipf("nucleus not reachable: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := schema.Apply(ctx, db); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	store := mcp.NewTokenStore(db)
	incSvc := incidents.NewService(db)
	auditSvc := audit.NewService(db, []byte("mcp-e2e-test-audit-key-32-bytes!"))

	createH := mcpTokensCreateHandler(store)
	listH := mcpTokensListHandler(store)

	postMint := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp/tokens", strings.NewReader(body))
		rec := httptest.NewRecorder()
		createH(rec, req)
		return rec
	}

	// Bad inputs rejected with 400.
	for _, bad := range []string{
		`{"name":"bad-scope","role":"viewer","scopes":["users:write"]}`,
		`{"name":"past-ms","role":"viewer","expires_at":1000}`,
		`{"name":"past-rfc","role":"viewer","expires_at":"2020-01-01T00:00:00Z"}`,
		`{"name":"bad-exp","role":"viewer","expires_at":"not-a-date"}`,
		`{"name":"neg-exp","role":"viewer","expires_at":-5}`,
		`{"name":"extra","role":"viewer","unknown_field":1}`,
	} {
		if rec := postMint(bad); rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s: status %d (%s), want 400", bad, rec.Code, rec.Body)
		}
	}

	// Mint token with incidents:ack + RFC3339 future expiry.
	expTime := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	rec := postMint(`{"name":"oncall-mcp-` + randHex(t) + `","role":"viewer","scopes":["incidents:ack"],"expires_at":"` + expTime.Format(time.RFC3339) + `"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("mint ack token: status %d (%s)", rec.Code, rec.Body)
	}
	var ackMinted struct {
		Token  string    `json:"token"`
		Record mcp.Token `json:"record"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ackMinted); err != nil {
		t.Fatal(err)
	}
	if ackMinted.Record.ExpiresAt != expTime.UnixMilli() || ackMinted.Record.Expired || !ackMinted.Record.HasScope(mcp.ScopeIncidentsAck) {
		t.Fatalf("minted record = %+v", ackMinted.Record)
	}

	// Mint token with epoch ms expiry and no scopes (legacy shape + expiry).
	shortExp := time.Now().UTC().Add(150 * time.Millisecond).UnixMilli()
	rec2 := postMint(`{"name":"short-mcp-` + randHex(t) + `","role":"editor","expires_at":` + jsonInt(shortExp) + `}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("mint short token: status %d (%s)", rec2.Code, rec2.Body)
	}
	var shortMinted struct {
		Token  string    `json:"token"`
		Record mcp.Token `json:"record"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &shortMinted); err != nil {
		t.Fatal(err)
	}

	// Wire real MCP handler over real incidents.Service + real audit.Service.
	mcpBack := &mcpBackend{incidents: incSvc}
	mcpH := mcp.NewHandler(store, mcp.Tools(mcpBack), "test", auditSvc)

	callMCP := func(token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		mcpH.ServeHTTP(rr, req)
		return rr
	}

	// Create a real incident in Nucleus.
	inc, err := incSvc.Create(ctx, incidents.CreateInput{SiteID: "mcp-ack-site", Title: "Elevated 5xx", Severity: "critical"}, "alert")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.SQL().Exec(ctx, `DELETE FROM incidents WHERE incident_id = $1`, inc.IncidentID)
		_, _ = db.SQL().Exec(ctx, `DELETE FROM incident_events WHERE incident_id = $1`, inc.IncidentID)
	})

	// Unknown incident ack via MCP -> isError with "incident not found".
	unk := callMCP(ackMinted.Token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"observe_incident_ack","arguments":{"incident_id":"no-such-incident"}}}`)
	if unk.Code != http.StatusOK || !strings.Contains(unk.Body.String(), "incident not found") || !strings.Contains(unk.Body.String(), `"isError":true`) {
		t.Fatalf("unknown incident MCP ack = %d %s", unk.Code, unk.Body)
	}

	// Authorized ack via MCP hits the real incidents.Service and records actor (id + name) + note.
	okResp := callMCP(ackMinted.Token, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"observe_incident_ack","arguments":{"incident_id":"`+inc.IncidentID+`","note":"restarting worker"}}}`)
	if okResp.Code != http.StatusOK || strings.Contains(okResp.Body.String(), `"isError":true`) {
		t.Fatalf("MCP ack failed: %d %s", okResp.Code, okResp.Body)
	}
	wantActor := mcp.TokenActor(ackMinted.Record)
	got, err := incSvc.Get(ctx, inc.IncidentID)
	if err != nil || got == nil {
		t.Fatalf("get incident: %v %v", got, err)
	}
	if got.AcknowledgedAt == 0 || got.AcknowledgedBy != wantActor || got.AckNote != "restarting worker" {
		t.Fatalf("persisted incident = %+v, want ack by %q", got, wantActor)
	}

	// Repeat ack via MCP is idempotent and returns current state.
	repResp := callMCP(ackMinted.Token, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"observe_incident_ack","arguments":{"incident_id":"`+inc.IncidentID+`","note":"SECOND_IGNORED"}}}`)
	if repResp.Code != http.StatusOK || !strings.Contains(repResp.Body.String(), `\"already_acked\": true`) {
		t.Fatalf("repeat MCP ack = %d %s", repResp.Code, repResp.Body)
	}
	if strings.Contains(repResp.Body.String(), "SECOND_IGNORED") {
		t.Fatalf("repeat MCP ack echoed ignored note: %s", repResp.Body)
	}

	// Wait for the short-lived token to expire and assert MCP refuses it (401)
	// and GET /api/v1/mcp/tokens marks it expired=true.
	time.Sleep(200 * time.Millisecond)
	expResp := callMCP(shortMinted.Token, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
	if expResp.Code != http.StatusUnauthorized {
		t.Fatalf("expired MCP token got %d, want 401", expResp.Code)
	}

	listRec := httptest.NewRecorder()
	listH(listRec, httptest.NewRequest(http.MethodGet, "/api/v1/mcp/tokens", nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("list MCP tokens: %d %s", listRec.Code, listRec.Body)
	}
	var listed []mcp.Token
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	sawShortExpired, sawAckLive := false, false
	for _, tok := range listed {
		if tok.ID == shortMinted.Record.ID {
			sawShortExpired = tok.Expired && tok.ExpiresAt == shortExp
		}
		if tok.ID == ackMinted.Record.ID {
			sawAckLive = !tok.Expired && tok.ExpiresAt == expTime.UnixMilli() && tok.HasScope(mcp.ScopeIncidentsAck)
		}
	}
	if !sawShortExpired || !sawAckLive {
		t.Fatalf("list tokens mismatch: shortExpired=%v ackLive=%v list=%+v", sawShortExpired, sawAckLive, listed)
	}
}

func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
