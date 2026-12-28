package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/version"
)

func decodeA2ARPCResponse(t *testing.T, rec *httptest.ResponseRecorder) a2aJSONRPCResponse {
	t.Helper()
	var resp a2aJSONRPCResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode JSON-RPC response (%d %s): %v", rec.Code, rec.Body.String(), err)
	}
	return resp
}

func decodeA2ATaskResult(t *testing.T, resp a2aJSONRPCResponse) a2aTask {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("unexpected JSON-RPC error %+v", resp.Error)
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var task a2aTask
	if err := json.Unmarshal(raw, &task); err != nil {
		t.Fatalf("decode task: %v (%s)", err, string(raw))
	}
	return task
}

func TestProtocols_CoHostedMCP(t *testing.T) {
	t.Setenv("UTA_MCP_TOKEN", "")
	deps, _ := newTestDeps(t)

	// 1. Open localhost mode (no token)
	openHandler := NewHandler(deps)

	meta404 := doWebReq(t, openHandler, http.MethodGet, "/.well-known/oauth-protected-resource", "", "")
	if meta404.Code != http.StatusNotFound {
		t.Errorf("oauth-protected-resource without token = %d, want 404", meta404.Code)
	}

	initRec := doWebReq(t, openHandler, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"test","version":"1.0"}}}`, "")
	if initRec.Code != http.StatusOK {
		t.Fatalf("POST /mcp initialize = %d: %s", initRec.Code, initRec.Body.String())
	}
	sid := initRec.Header().Get(mcp.SessionHeader)
	if sid == "" {
		t.Fatalf("expected %s header on /mcp initialize", mcp.SessionHeader)
	}

	listReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	listReq.Host = "127.0.0.1:8080"
	listReq.Header.Set("Content-Type", "application/json")
	listReq.Header.Set(mcp.SessionHeader, sid)
	listRec := httptest.NewRecorder()
	openHandler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), "uta_run") {
		t.Fatalf("POST /mcp tools/list = %d: %s", listRec.Code, listRec.Body.String())
	}

	delReq := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:8080/mcp", nil)
	delReq.Host = "127.0.0.1:8080"
	delReq.Header.Set(mcp.SessionHeader, sid)
	delRec := httptest.NewRecorder()
	openHandler.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Errorf("DELETE /mcp = %d, want 204", delRec.Code)
	}

	badHostReq := httptest.NewRequest(http.MethodPost, "http://evil.example/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`))
	badHostReq.Host = "evil.example"
	badHostRec := httptest.NewRecorder()
	openHandler.ServeHTTP(badHostRec, badHostReq)
	if badHostRec.Code != http.StatusForbidden {
		t.Errorf("bad Host /mcp = %d, want 403", badHostRec.Code)
	}

	badOriginRec := doWebReq(t, openHandler, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`, "https://evil.example")
	if badOriginRec.Code != http.StatusForbidden {
		t.Errorf("cross-origin /mcp = %d, want 403", badOriginRec.Code)
	}

	// 2. Token-protected mode (UTA_WEB_TOKEN set)
	const tok = "mcp-cohost-secret"
	authDeps := deps
	authDeps.Token = tok
	authHandler := NewHandler(authDeps)

	noTokRec := doWebReq(t, authHandler, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`, "")
	if noTokRec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /mcp without token = %d, want 401", noTokRec.Code)
	}
	if www := noTokRec.Header().Get("WWW-Authenticate"); !strings.Contains(www, "/.well-known/oauth-protected-resource") {
		t.Errorf("WWW-Authenticate = %q, want resource_metadata URL", www)
	}

	metaRec := doWebReq(t, authHandler, http.MethodGet, "/.well-known/oauth-protected-resource", "", "")
	if metaRec.Code != http.StatusOK {
		t.Fatalf("GET oauth-protected-resource = %d: %s", metaRec.Code, metaRec.Body.String())
	}
	var prm mcp.ProtectedResourceMetadata
	if err := json.Unmarshal(metaRec.Body.Bytes(), &prm); err != nil {
		t.Fatalf("decode oauth-protected-resource: %v", err)
	}
	if prm.Resource != "http://127.0.0.1:8080/mcp" || len(prm.BearerMethodsSupported) != 1 || prm.BearerMethodsSupported[0] != "header" {
		t.Errorf("unexpected protected-resource metadata: %+v", prm)
	}

	okReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":6,"method":"tools/list"}`))
	okReq.Host = "127.0.0.1:8080"
	okReq.Header.Set("Content-Type", "application/json")
	okReq.Header.Set("Authorization", "Bearer "+tok)
	okRec := httptest.NewRecorder()
	authHandler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK || !strings.Contains(okRec.Body.String(), "uta_run") {
		t.Fatalf("authenticated POST /mcp = %d: %s", okRec.Code, okRec.Body.String())
	}

	// 3. Fallback to UTA_MCP_TOKEN on co-hosted /mcp when UTA_WEB_TOKEN is unset.
	t.Setenv("UTA_MCP_TOKEN", "fallback-mcp-tok")
	fbHandler := NewHandler(deps)
	fbUnauth := doWebReq(t, fbHandler, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":7,"method":"ping"}`, "")
	if fbUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("co-hosted /mcp with UTA_MCP_TOKEN fallback without header = %d, want 401", fbUnauth.Code)
	}
	fbOKReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":8,"method":"ping"}`))
	fbOKReq.Host = "127.0.0.1:8080"
	fbOKReq.Header.Set("Content-Type", "application/json")
	fbOKReq.Header.Set("Authorization", "Bearer fallback-mcp-tok")
	fbOKRec := httptest.NewRecorder()
	fbHandler.ServeHTTP(fbOKRec, fbOKReq)
	if fbOKRec.Code != http.StatusOK {
		t.Fatalf("co-hosted /mcp with UTA_MCP_TOKEN header = %d: %s", fbOKRec.Code, fbOKRec.Body.String())
	}
}

func TestProtocols_MCPSchemaAndACPConfig(t *testing.T) {
	deps, _ := newTestDeps(t)
	handler := NewHandler(deps)

	rm := doWebReq(t, handler, http.MethodGet, "/api/mcp/schema", "", "")
	if rm.Code != http.StatusOK {
		t.Fatalf("GET /api/mcp/schema = %d: %s", rm.Code, rm.Body.String())
	}
	var mcpRes struct {
		ProtocolVersion string `json:"protocol_version"`
		Tools           []any  `json:"tools"`
		Resources       []any  `json:"resources"`
		Prompts         []any  `json:"prompts"`
	}
	if err := json.Unmarshal(rm.Body.Bytes(), &mcpRes); err != nil {
		t.Fatalf("decode mcp schema: %v", err)
	}
	if mcpRes.ProtocolVersion != mcp.ProtocolVersion || len(mcpRes.Tools) == 0 || len(mcpRes.Resources) == 0 || len(mcpRes.Prompts) == 0 {
		t.Errorf("unexpected mcp schema: proto=%q tools=%d resources=%d prompts=%d",
			mcpRes.ProtocolVersion, len(mcpRes.Tools), len(mcpRes.Resources), len(mcpRes.Prompts))
	}

	ra := doWebReq(t, handler, http.MethodGet, "/api/acp/config", "", "")
	if ra.Code != http.StatusOK {
		t.Fatalf("GET /api/acp/config = %d: %s", ra.Code, ra.Body.String())
	}
	var acpRes struct {
		Command string                     `json:"command"`
		Args    []string                   `json:"args"`
		Clients map[string]json.RawMessage `json:"clients"`
	}
	if err := json.Unmarshal(ra.Body.Bytes(), &acpRes); err != nil {
		t.Fatalf("decode acp config: %v", err)
	}
	if acpRes.Command != "uta" || len(acpRes.Args) != 2 || acpRes.Args[1] != "--acp" {
		t.Errorf("unexpected acp command/args: %+v", acpRes)
	}
	for _, client := range []string{"zed", "jetbrains", "neovim"} {
		if len(acpRes.Clients[client]) == 0 {
			t.Errorf("missing ACP config snippet for %q", client)
		}
	}
}

func TestProtocols_MCPInvoke(t *testing.T) {
	deps, _ := newTestDeps(t)
	secret := webTestRedactionFixtureToken()
	now := time.Now().UTC()
	sessionID := "aaaa1111-2222-3333-4444-555555555555"

	if err := deps.Store.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "test session with secret " + secret,
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	handler := NewHandler(deps)

	// 1. Read-only tool: uta_providers_list
	rec := doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_providers_list"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("uta_providers_list = %d: %s", rec.Code, rec.Body.String())
	}
	var provResp struct {
		OK         bool            `json:"ok"`
		Tool       string          `json:"tool"`
		IsError    bool            `json:"is_error"`
		DurationMS int64           `json:"duration_ms"`
		Content    string          `json:"content"`
		Raw        json.RawMessage `json:"raw"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &provResp); err != nil {
		t.Fatalf("decode providers response: %v", err)
	}
	if !provResp.OK || provResp.IsError || provResp.Tool != "uta_providers_list" || len(provResp.Raw) == 0 {
		t.Fatalf("unexpected providers response: %+v", provResp)
	}

	// 2. Read-only tool: uta_sessions_list (secret redacted)
	rec = doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_sessions_list","arguments":{"limit":10}}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("uta_sessions_list = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("uta_sessions_list leaked secret in response body")
	}
	var sessResp struct {
		OK      bool   `json:"ok"`
		Tool    string `json:"tool"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sessResp); err != nil {
		t.Fatalf("decode sessions response: %v", err)
	}
	if !sessResp.OK || !strings.Contains(sessResp.Content, sessionID) {
		t.Fatalf("expected session %s in content, got %+v", sessionID, sessResp)
	}

	// 3. Mutating tools require confirm: true (409)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"uta_run", `{"tool":"uta_run","arguments":{"goal":"do something"}}`},
		{"uta_mission_run", `{"tool":"uta_mission_run","arguments":{"source":"mission x { budget 1k tokens emit \"hi\" }"}}`},
		{"uta_audit", `{"tool":"uta_audit","arguments":{"path":"."}}`},
		{"uta_ideas_add", `{"tool":"uta_ideas_add","arguments":{"title":"should not insert"}}`},
		{"uta_whiteboard_set", `{"tool":"uta_whiteboard_set","arguments":{"key":"k1","value_json":"{\"a\":1}"}}`},
	} {
		rec = doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", tc.body, "")
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s without confirm = %d (want 409): %s", tc.name, rec.Code, rec.Body.String())
		}
		var errResp struct {
			Error           string `json:"error"`
			RequiresConfirm bool   `json:"requires_confirm"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
			t.Fatalf("decode 409 for %s: %v", tc.name, err)
		}
		if !errResp.RequiresConfirm || errResp.Error == "" {
			t.Fatalf("expected requires_confirm:true for %s, got %+v", tc.name, errResp)
		}
	}

	rec = doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_ideas_list","arguments":{}}`, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "should not insert") {
		t.Fatalf("unconfirmed uta_ideas_add mutated DB: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Mutating tool WITH confirm: true succeeds
	rec = doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_ideas_add","arguments":{"title":"confirmed idea"},"confirm":true}`, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "confirmed idea") {
		t.Fatalf("confirmed uta_ideas_add = %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Unknown tool -> 404; invalid args / missing tool -> 400; CSRF/Host -> 403
	if r := doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_does_not_exist"}`, ""); r.Code != http.StatusNotFound {
		t.Fatalf("unknown tool = %d (want 404)", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":""}`, ""); r.Code != http.StatusBadRequest {
		t.Fatalf("empty tool = %d (want 400)", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_sessions_list","arguments":[1,2,3]}`, ""); r.Code != http.StatusBadRequest {
		t.Fatalf("non-object arguments = %d (want 400)", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_providers_list"}`, "https://evil.example"); r.Code != http.StatusForbidden {
		t.Fatalf("cross-origin invoke = %d (want 403)", r.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/mcp/invoke", strings.NewReader(`{"tool":"uta_providers_list"}`))
	req.Host = "evil.example:8080"
	req.Header.Set("Content-Type", "application/json")
	hostRec := httptest.NewRecorder()
	handler.ServeHTTP(hostRec, req)
	if hostRec.Code != http.StatusForbidden {
		t.Fatalf("non-local host invoke = %d (want 403)", hostRec.Code)
	}
}

func TestProtocols_MCPResource(t *testing.T) {
	deps, _ := newTestDeps(t)
	secret := webTestRedactionFixtureToken()
	now := time.Now().UTC()
	sessionID := "bbbb1111-2222-3333-4444-555555555555"

	_ = deps.Store.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "resource session " + secret,
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now,
	})
	evPayload, _ := json.Marshal(map[string]any{"token": secret, "msg": "hi"})
	recMgr := trajectory.NewRecorder(deps.Store)
	recMgr.PersistSync(trajectory.Event{
		SessionID: sessionID,
		Seq:       1,
		Ts:        now,
		Kind:      trajectory.GoalReceived,
		Payload:   evPayload,
	})

	handler := NewHandler(deps)

	if rec := doWebReq(t, handler, http.MethodGet, "/api/mcp/resource", "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing uri = %d (want 400)", rec.Code)
	}

	rec := doWebReq(t, handler, http.MethodGet, "/api/mcp/resource?uri=uta://sessions", "", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("uta://sessions = %d leaked=%v", rec.Code, strings.Contains(rec.Body.String(), secret))
	}
	var resBody struct {
		OK       bool   `json:"ok"`
		URI      string `json:"uri"`
		Contents []struct {
			Text string `json:"text"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resBody); err != nil {
		t.Fatalf("decode resource response: %v", err)
	}
	if !resBody.OK || len(resBody.Contents) == 0 || !strings.Contains(resBody.Contents[0].Text, sessionID) {
		t.Fatalf("unexpected resource response: %+v", resBody)
	}

	rec = doWebReq(t, handler, http.MethodGet, "/api/mcp/resource?uri=uta://sessions/"+sessionID+"/trajectory", "", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("trajectory resource = %d leaked=%v", rec.Code, strings.Contains(rec.Body.String(), secret))
	}

	if rec := doWebReq(t, handler, http.MethodGet, "/api/mcp/resource?uri=uta://unknown/thing", "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown resource = %d (want 404)", rec.Code)
	}
	if rec := doWebReq(t, handler, http.MethodGet, "/api/mcp/resource?uri=uta://sessions/nonexistent-id/trajectory", "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing session trajectory = %d (want 404)", rec.Code)
	}
}

func TestProtocols_A2AAgentCard(t *testing.T) {
	deps, _ := newTestDeps(t)
	deps.Token = "s3cr3t-token"
	handler := NewHandler(deps)

	// 1. /.well-known/agent-card.json enforces auth when UTA_WEB_TOKEN is configured.
	unauthReq := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	unauthReq.Host = "127.0.0.1:8080"
	unauthRec := httptest.NewRecorder()
	handler.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /.well-known/agent-card.json = %d (want 401)", unauthRec.Code)
	}

	cookieReq := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	cookieReq.Host = "127.0.0.1:8080"
	cookieReq.AddCookie(&http.Cookie{Name: TokenCookieName, Value: "s3cr3t-token"})
	cookieRec := httptest.NewRecorder()
	handler.ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusOK {
		t.Fatalf("cookie /.well-known/agent-card.json = %d (want 200)", cookieRec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Authorization", "Bearer s3cr3t-token")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("well-known agent card = %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}

	var card a2aAgentCard
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatalf("decode agent card: %v", err)
	}
	if card.Name != "uta" || card.Version != version.Version || card.URL != "http://127.0.0.1:8080" || card.RPCEndpoint != "/api/a2a/rpc" {
		t.Fatalf("unexpected card metadata: %+v", card)
	}
	if !card.Capabilities.Streaming || card.Capabilities.PushNotifications || !card.Capabilities.StateTransitionHistory {
		t.Fatalf("unexpected capabilities: %+v", card.Capabilities)
	}
	skillSet := map[string]bool{}
	for _, s := range card.Skills {
		skillSet[s.ID] = true
	}
	for _, want := range []string{"uta_providers_list", "uta_sessions_list", "uta_run", "uta_mission_check"} {
		if !skillSet[want] {
			t.Fatalf("expected live MCP skill %q in agent card skills", want)
		}
	}
	extURIs := map[string]a2aExtension{}
	for _, e := range card.Extensions {
		extURIs[e.URI] = e
	}
	if got := extURIs["urn:uta:protocol:mcp"].Params["http_endpoint"]; got != "http://127.0.0.1:8080/mcp" {
		t.Fatalf("mcp http_endpoint = %v", got)
	}
	if got := extURIs["urn:uta:protocol:ag-ui"].Params["stream_endpoint"]; got != "http://127.0.0.1:8080/api/ag-ui/stream" {
		t.Fatalf("ag-ui stream_endpoint = %v", got)
	}

	// Host rebinding -> 403; POST -> 405; /api/a2a/card matches /.well-known/agent-card.json.
	badHostReq := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	badHostReq.Host = "evil.example:8080"
	badHostRec := httptest.NewRecorder()
	handler.ServeHTTP(badHostRec, badHostReq)
	if badHostRec.Code != http.StatusForbidden {
		t.Fatalf("evil host well-known card = %d (want 403)", badHostRec.Code)
	}

	postReq := httptest.NewRequest(http.MethodPost, "/.well-known/agent-card.json", nil)
	postReq.Host = "127.0.0.1:8080"
	postReq.Header.Set("Authorization", "Bearer s3cr3t-token")
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST well-known card = %d (want 405)", postRec.Code)
	}

	apiReq := httptest.NewRequest(http.MethodGet, "/api/a2a/card", nil)
	apiReq.Host = "127.0.0.1:8080"
	apiRec := httptest.NewRecorder()
	handler.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusUnauthorized {
		t.Fatalf("/api/a2a/card without token = %d (want 401)", apiRec.Code)
	}

	authReq := httptest.NewRequest(http.MethodGet, "/api/a2a/card", nil)
	authReq.Host = "127.0.0.1:8080"
	authReq.Header.Set("Authorization", "Bearer s3cr3t-token")
	authRec := httptest.NewRecorder()
	handler.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK || authRec.Body.String() != rec.Body.String() {
		t.Fatalf("/api/a2a/card mismatch: %d", authRec.Code)
	}
}

func TestProtocols_A2AMessageSend(t *testing.T) {
	deps, _ := newTestDeps(t)
	secret := webTestRedactionFixtureToken()
	now := time.Now().UTC()
	sessionID := "cccc1111-2222-3333-4444-555555555555"

	_ = deps.Store.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "a2a session secret " + secret,
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now,
	})

	handler := NewHandler(deps)

	// 1. Direct skill param -> completed task with artifacts
	rec := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"skill":"uta_providers_list"}}`, "")
	resp := decodeA2ARPCResponse(t, rec)
	if resp.JSONRPC != "2.0" || string(resp.ID) != "1" {
		t.Fatalf("unexpected envelope: %+v", resp)
	}
	task := decodeA2ATaskResult(t, resp)
	if task.ID == "" || task.Status.State != a2aTaskStateCompleted || len(task.Artifacts) == 0 {
		t.Fatalf("unexpected task: %+v", task)
	}

	// 2. message.parts data part + secret redaction
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":"req-2","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"data","data":{"tool":"uta_sessions_list","arguments":{"limit":10}}}]}}}`, "")
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("message/send leaked secret")
	}
	sessTask := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec))
	if sessTask.Status.State != a2aTaskStateCompleted || !strings.Contains(sessTask.Artifacts[0].Parts[0].Text, sessionID) {
		t.Fatalf("unexpected sessions task: %+v", sessTask)
	}

	// 3. JSON text part & bare text part
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":3,"method":"message/send","params":{"message":{"role":"user","parts":[{"type":"text","text":"{\"tool\":\"uta_providers_list\"}"}]}}}`, "")
	if decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec)).Status.State != a2aTaskStateCompleted {
		t.Fatalf("text JSON part task not completed")
	}
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":4,"method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"uta_providers_list"}]}}}`, "")
	if decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec)).Status.State != a2aTaskStateCompleted {
		t.Fatalf("bare text part task not completed")
	}

	// 4. Mutating tools without confirm -> input-required
	for _, tc := range []struct {
		name string
		body string
	}{
		{"uta_run", `{"jsonrpc":"2.0","id":10,"method":"message/send","params":{"tool":"uta_run","arguments":{"goal":"nope"}}}`},
		{"uta_mission_run", `{"jsonrpc":"2.0","id":11,"method":"message/send","params":{"tool":"uta_mission_run","arguments":{"source":"mission x { budget 1k tokens emit \"hi\" }"}}}`},
		{"uta_audit", `{"jsonrpc":"2.0","id":12,"method":"message/send","params":{"tool":"uta_audit","arguments":{"path":"."}}}`},
		{"uta_ideas_add", `{"jsonrpc":"2.0","id":13,"method":"message/send","params":{"tool":"uta_ideas_add","arguments":{"title":"blocked-a2a-idea"}}}`},
		{"uta_whiteboard_set", `{"jsonrpc":"2.0","id":14,"method":"message/send","params":{"tool":"uta_whiteboard_set","arguments":{"key":"k1","value_json":"{\"a\":1}"}}}`},
	} {
		rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc", tc.body, "")
		mTask := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec))
		if mTask.Status.State != a2aTaskStateInputRequired || mTask.Metadata["requires_confirm"] != true {
			t.Fatalf("%s unexpected state/metadata: %+v", tc.name, mTask)
		}
	}

	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":15,"method":"message/send","params":{"tool":"uta_ideas_list","arguments":{}}}`, "")
	if strings.Contains(rec.Body.String(), "blocked-a2a-idea") {
		t.Fatalf("unconfirmed uta_ideas_add mutated DB")
	}

	// 5. Confirmed mutating tool succeeds
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":16,"method":"message/send","params":{"tool":"uta_ideas_add","arguments":{"title":"confirmed-a2a-idea"},"confirm":true}}`, "")
	if decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec)).Status.State != a2aTaskStateCompleted || !strings.Contains(rec.Body.String(), "confirmed-a2a-idea") {
		t.Fatalf("confirmed uta_ideas_add failed: %s", rec.Body.String())
	}

	// 6. Missing / unknown tool -> -32602
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":20,"method":"message/send","params":{}}`,
		`{"jsonrpc":"2.0","id":21,"method":"message/send","params":{"tool":"uta_no_such_tool"}}`,
		`{"jsonrpc":"2.0","id":22,"method":"message/send","params":{"tool":"uta_providers_list","arguments":[1,2]}}`,
	} {
		errResp := decodeA2ARPCResponse(t, doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc", body, ""))
		if errResp.Error == nil || errResp.Error.Code != a2aCodeInvalidParams {
			t.Fatalf("body %s -> expected -32602, got %+v", body, errResp)
		}
	}
}

func TestProtocols_A2ATasksGet(t *testing.T) {
	deps, _ := newTestDeps(t)
	secret := webTestRedactionFixtureToken()
	now := time.Now().UTC()
	sessionID := "dddd1111-2222-3333-4444-555555555555"

	_ = deps.Store.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "durable goal " + secret,
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now,
	})
	recMgr := trajectory.NewRecorder(deps.Store)
	recMgr.PersistSync(trajectory.Event{
		SessionID: sessionID,
		Seq:       1,
		Ts:        now,
		Kind:      trajectory.GoalReceived,
		Payload:   []byte(`{"msg":"ok"}`),
	})

	handler := NewHandler(deps)

	// 1. In-memory task lookup
	sendRec := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"skill":"uta_providers_list"}}`, "")
	created := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, sendRec))

	getMemRec := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tasks/get","params":{"id":%q}}`, created.ID), "")
	gotMem := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, getMemRec))
	if gotMem.ID != created.ID || gotMem.Status.State != a2aTaskStateCompleted {
		t.Fatalf("tasks/get in-memory mismatch: got %+v, want %+v", gotMem, created)
	}

	// 2. Durable SQLite session fallback with ledger verification status & redaction
	getSessRec := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tasks/get","params":{"id":%q}}`, sessionID), "")
	if strings.Contains(getSessRec.Body.String(), secret) {
		t.Fatalf("tasks/get durable fallback leaked secret")
	}
	gotSess := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, getSessRec))
	if gotSess.ID != sessionID || gotSess.Status.State != a2aTaskStateCompleted || gotSess.Metadata["source"] != "store.session" || gotSess.Metadata["ledger_status"] != string(ledger.StatusVerified) {
		t.Fatalf("unexpected durable task: %+v", gotSess)
	}

	// 3. Unknown task/session -> -32001
	missResp := decodeA2ARPCResponse(t, doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":4,"method":"tasks/get","params":{"id":"no-such-task-or-session"}}`, ""))
	if missResp.Error == nil || missResp.Error.Code != a2aCodeTaskNotFound {
		t.Fatalf("expected -32001 for missing task, got %+v", missResp)
	}
}

func TestProtocols_A2ATasksCancel(t *testing.T) {
	deps, _ := newTestDeps(t)
	srv := NewServer(deps)
	tasks := newA2ATaskRegistry(8)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/a2a/rpc", func(w http.ResponseWriter, r *http.Request) {
		srv.handleA2ARPCWithTasks(w, r, tasks)
	})
	handler := WrapMiddleware("", mux)

	taskCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tasks.putRunning(a2aTask{
		ID: "run-123",
		Status: a2aTaskStatus{
			State:     a2aTaskStateWorking,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		},
	}, cancel)

	rec := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":1,"method":"tasks/cancel","params":{"id":"run-123"}}`, "")
	canceled := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec))
	if canceled.Status.State != a2aTaskStateCanceled {
		t.Fatalf("canceled state = %q, want canceled", canceled.Status.State)
	}
	select {
	case <-taskCtx.Done():
	default:
		t.Fatalf("expected running task context to be canceled")
	}

	// Late finish must not overwrite canceled state
	late := tasks.finish("run-123", a2aTask{
		ID:     "run-123",
		Status: a2aTaskStatus{State: a2aTaskStateCompleted, Timestamp: time.Now().UTC().Format(time.RFC3339Nano)},
	})
	if late.Status.State != a2aTaskStateCanceled {
		t.Fatalf("late finish overwrote canceled state with %q", late.Status.State)
	}

	// Canceling terminal task -> -32002
	termResp := decodeA2ARPCResponse(t, doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":2,"method":"tasks/cancel","params":{"id":"run-123"}}`, ""))
	if termResp.Error == nil || termResp.Error.Code != a2aCodeTaskNotCancelable {
		t.Fatalf("expected -32002 for terminal task cancel, got %+v", termResp)
	}

	// Canceling unknown task -> -32001
	missResp := decodeA2ARPCResponse(t, doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":3,"method":"tasks/cancel","params":{"id":"missing-task"}}`, ""))
	if missResp.Error == nil || missResp.Error.Code != a2aCodeTaskNotFound {
		t.Fatalf("expected -32001 for unknown task cancel, got %+v", missResp)
	}
}

func TestProtocols_A2AProtocolAndSecurityGuards(t *testing.T) {
	deps, _ := newTestDeps(t)
	deps.Token = "tok-xyz"
	handler := NewHandler(deps)

	if rec := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":1,"method":"unknown/op"}`, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer token = %d (want 401)", rec.Code)
	}

	authPost := func(body, origin, host string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/a2a/rpc", strings.NewReader(body))
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok-xyz")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	if errResp := decodeA2ARPCResponse(t, authPost(`{"jsonrpc":"2.0","id":1,"method":"does/not/exist"}`, "", "127.0.0.1:8080")); errResp.Error == nil || errResp.Error.Code != a2aCodeMethodNotFound {
		t.Fatalf("expected -32601, got %+v", errResp)
	}
	if errResp := decodeA2ARPCResponse(t, authPost(`{"jsonrpc":"1.0","id":2,"method":"tasks/get","params":{"id":"x"}}`, "", "127.0.0.1:8080")); errResp.Error == nil || errResp.Error.Code != a2aCodeInvalidRequest {
		t.Fatalf("expected -32600, got %+v", errResp)
	}
	if errResp := decodeA2ARPCResponse(t, authPost(`{not json`, "", "127.0.0.1:8080")); errResp.Error == nil || errResp.Error.Code != a2aCodeParseError {
		t.Fatalf("expected -32700, got %+v", errResp)
	}
	if rec := authPost(`{"jsonrpc":"2.0","id":3,"method":"does/not/exist"}`, "https://evil.example", "127.0.0.1:8080"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin RPC = %d (want 403)", rec.Code)
	}
	if rec := authPost(`{"jsonrpc":"2.0","id":4,"method":"does/not/exist"}`, "", "evil.example:8080"); rec.Code != http.StatusForbidden {
		t.Fatalf("evil host RPC = %d (want 403)", rec.Code)
	}
}

func TestProtocols_A2ATaskRegistryBounded(t *testing.T) {
	reg := newA2ATaskRegistry(3)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for i := 0; i < 5; i++ {
		reg.putTerminal(a2aTask{
			ID:     fmt.Sprintf("t-%d", i),
			Status: a2aTaskStatus{State: a2aTaskStateCompleted, Timestamp: now},
		})
	}
	if _, ok := reg.get("t-0"); ok {
		t.Fatalf("expected oldest task t-0 to be evicted")
	}
	if _, ok := reg.get("t-1"); ok {
		t.Fatalf("expected task t-1 to be evicted")
	}
	for i := 2; i < 5; i++ {
		if _, ok := reg.get(fmt.Sprintf("t-%d", i)); !ok {
			t.Fatalf("expected recent task t-%d to remain", i)
		}
	}
}
