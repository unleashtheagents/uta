package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/version"
)

func TestWebP3_MCPInvoke(t *testing.T) {
	app, _ := newTestWebApp(t)
	secret := webTestRedactionFixtureToken()
	now := time.Now().UTC()
	sessionID := "aaaa1111-2222-3333-4444-555555555555"

	if err := app.Store.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "test session with secret " + secret,
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	var errBuf strings.Builder
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "")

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
	if !provResp.OK || provResp.IsError || provResp.Tool != "uta_providers_list" {
		t.Fatalf("unexpected providers response: %+v", provResp)
	}
	if len(provResp.Raw) == 0 || provResp.DurationMS < 0 {
		t.Fatalf("expected raw payload and non-negative duration_ms, got %+v", provResp)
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

	// Confirm unconfirmed uta_ideas_add did NOT write to DB
	rec = doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_ideas_list","arguments":{}}`, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "should not insert") {
		t.Fatalf("unconfirmed uta_ideas_add mutated DB: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Mutating tool WITH confirm: true succeeds
	rec = doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_ideas_add","arguments":{"title":"confirmed idea"},"confirm":true}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("confirmed uta_ideas_add = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "confirmed idea") {
		t.Fatalf("expected confirmed idea in response: %s", rec.Body.String())
	}

	// 5. Unknown tool -> 404
	rec = doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_does_not_exist"}`, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown tool = %d (want 404): %s", rec.Code, rec.Body.String())
	}

	// 6. Invalid arguments / missing tool -> 400
	rec = doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":""}`, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty tool = %d (want 400): %s", rec.Code, rec.Body.String())
	}
	rec = doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_sessions_list","arguments":[1,2,3]}`, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-object arguments = %d (want 400): %s", rec.Code, rec.Body.String())
	}

	// 7. CSRF cross-origin rejected -> 403
	rec = doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_providers_list"}`, "https://evil.example")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin invoke = %d (want 403): %s", rec.Code, rec.Body.String())
	}

	// 8. DNS rebinding Host check -> 403
	req := httptest.NewRequest(http.MethodPost, "/api/mcp/invoke", strings.NewReader(`{"tool":"uta_providers_list"}`))
	req.Host = "evil.example:8080"
	req.Header.Set("Content-Type", "application/json")
	hostRec := httptest.NewRecorder()
	handler.ServeHTTP(hostRec, req)
	if hostRec.Code != http.StatusForbidden {
		t.Fatalf("non-local host invoke = %d (want 403): %s", hostRec.Code, hostRec.Body.String())
	}
}

func TestWebP3_MCPResource(t *testing.T) {
	app, _ := newTestWebApp(t)
	secret := webTestRedactionFixtureToken()
	now := time.Now().UTC()
	sessionID := "bbbb1111-2222-3333-4444-555555555555"

	if err := app.Store.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "resource session " + secret,
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	evPayload, _ := json.Marshal(map[string]any{"token": secret, "msg": "hi"})
	recMgr := trajectory.NewRecorder(app.Store)
	recMgr.PersistSync(trajectory.Event{
		SessionID: sessionID,
		Seq:       1,
		Ts:        now,
		Kind:      trajectory.GoalReceived,
		Payload:   evPayload,
	})

	var errBuf strings.Builder
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "")

	// 1. Missing uri -> 400
	rec := doWebReq(t, handler, http.MethodGet, "/api/mcp/resource", "", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing uri = %d (want 400): %s", rec.Code, rec.Body.String())
	}

	// 2. Static resource uta://sessions -> 200, redacted
	rec = doWebReq(t, handler, http.MethodGet, "/api/mcp/resource?uri=uta://sessions", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("uta://sessions = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("uta://sessions leaked secret")
	}
	var resBody struct {
		OK       bool   `json:"ok"`
		URI      string `json:"uri"`
		Contents []struct {
			URI      string `json:"uri"`
			MIMEType string `json:"mimeType"`
			Text     string `json:"text"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resBody); err != nil {
		t.Fatalf("decode resource response: %v", err)
	}
	if !resBody.OK || len(resBody.Contents) == 0 || !strings.Contains(resBody.Contents[0].Text, sessionID) {
		t.Fatalf("unexpected resource response: %+v", resBody)
	}

	// 3. Template resource uta://sessions/{id}/trajectory -> 200, redacted
	rec = doWebReq(t, handler, http.MethodGet, "/api/mcp/resource?uri=uta://sessions/"+sessionID+"/trajectory", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("trajectory resource = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("trajectory resource leaked secret")
	}

	// 4. Unknown URI -> 404
	rec = doWebReq(t, handler, http.MethodGet, "/api/mcp/resource?uri=uta://unknown/thing", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown resource = %d (want 404): %s", rec.Code, rec.Body.String())
	}

	// 5. Template with missing record -> 404
	rec = doWebReq(t, handler, http.MethodGet, "/api/mcp/resource?uri=uta://sessions/nonexistent-id/trajectory", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing session trajectory = %d (want 404): %s", rec.Code, rec.Body.String())
	}
}

func TestWebP3_A2AAgentCard(t *testing.T) {
	app, _ := newTestWebApp(t)
	var errBuf strings.Builder
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "s3cr3t-token")

	// 1. /.well-known/agent-card.json enforces auth when UTA_WEB_TOKEN is configured (matching /api/a2a/card)
	unauthReq := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	unauthReq.Host = "127.0.0.1:8080"
	unauthRec := httptest.NewRecorder()
	handler.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /.well-known/agent-card.json = %d (want 401): %s", unauthRec.Code, unauthRec.Body.String())
	}

	// Cookie auth also works for /.well-known/agent-card.json.
	cookieReq := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	cookieReq.Host = "127.0.0.1:8080"
	cookieReq.AddCookie(&http.Cookie{Name: webTokenCookieName, Value: "s3cr3t-token"})
	cookieRec := httptest.NewRecorder()
	handler.ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusOK {
		t.Fatalf("cookie /.well-known/agent-card.json = %d (want 200): %s", cookieRec.Code, cookieRec.Body.String())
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
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}

	var card a2aAgentCard
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatalf("decode agent card: %v", err)
	}
	if card.Name != "uta" || card.Version != version.Version {
		t.Fatalf("unexpected name/version: %q / %q", card.Name, card.Version)
	}
	if card.URL != "http://127.0.0.1:8080" {
		t.Fatalf("card.URL = %q, want http://127.0.0.1:8080", card.URL)
	}
	if !card.Capabilities.Streaming || card.Capabilities.PushNotifications || !card.Capabilities.StateTransitionHistory {
		t.Fatalf("unexpected capabilities: %+v", card.Capabilities)
	}
	if len(card.DefaultInputModes) != 1 || card.DefaultInputModes[0] != "text/plain" {
		t.Fatalf("unexpected defaultInputModes: %+v", card.DefaultInputModes)
	}
	if len(card.DefaultOutputModes) != 2 || card.DefaultOutputModes[0] != "text/plain" || card.DefaultOutputModes[1] != "application/json" {
		t.Fatalf("unexpected defaultOutputModes: %+v", card.DefaultOutputModes)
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
	for _, want := range []string{"urn:uta:protocol:mcp", "urn:uta:protocol:acp", "urn:uta:protocol:ag-ui"} {
		if _, ok := extURIs[want]; !ok {
			t.Fatalf("expected extension %q in agent card", want)
		}
	}
	if got := extURIs["urn:uta:protocol:mcp"].Params["http_endpoint"]; got != "http://127.0.0.1:8080/mcp" {
		t.Fatalf("mcp http_endpoint = %v, want http://127.0.0.1:8080/mcp", got)
	}
	if got := extURIs["urn:uta:protocol:ag-ui"].Params["stream_endpoint"]; got != "http://127.0.0.1:8080/api/ag-ui/stream" {
		t.Fatalf("ag-ui stream_endpoint = %v, want http://127.0.0.1:8080/api/ag-ui/stream", got)
	}

	// 2. Host rebinding rejected -> 403
	badHostReq := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	badHostReq.Host = "evil.example:8080"
	badHostRec := httptest.NewRecorder()
	handler.ServeHTTP(badHostRec, badHostReq)
	if badHostRec.Code != http.StatusForbidden {
		t.Fatalf("evil host well-known card = %d (want 403)", badHostRec.Code)
	}

	// 3. POST /.well-known/agent-card.json -> 405
	postReq := httptest.NewRequest(http.MethodPost, "/.well-known/agent-card.json", nil)
	postReq.Host = "127.0.0.1:8080"
	postReq.Header.Set("Authorization", "Bearer s3cr3t-token")
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST well-known card = %d (want 405)", postRec.Code)
	}

	// 4. /api/a2a/card enforces Bearer auth when UTA_WEB_TOKEN is configured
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
	if authRec.Code != http.StatusOK {
		t.Fatalf("/api/a2a/card with token = %d: %s", authRec.Code, authRec.Body.String())
	}
	if authRec.Body.String() != rec.Body.String() {
		t.Fatalf("/api/a2a/card body differs from /.well-known/agent-card.json")
	}
}

func TestWebP3_HITLCallback(t *testing.T) {
	app, _ := newTestWebApp(t)
	var errBuf strings.Builder
	// Enable bearer token to verify /api/hitl/callback authenticates via HMAC token
	// rather than requiring UTA_WEB_TOKEN, while still enforcing loopback Host check.
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "web-bearer-token-xyz")

	sign := func(t *testing.T, secret string, act hitl.SignedAction) string {
		t.Helper()
		tok, err := hitl.SignAction(secret, act)
		if err != nil {
			t.Fatalf("SignAction: %v", err)
		}
		return tok
	}
	postToken := func(tok string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"token": tok})
		return doWebReq(t, handler, http.MethodPost, "/api/hitl/callback", string(body), "")
	}

	// 1. Unset / short UTA_HITL_WEBHOOK_SECRET -> 503
	t.Setenv(hitlWebhookSecretEnv, "")
	if rec := postToken("anything"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unset secret = %d (want 503): %s", rec.Code, rec.Body.String())
	}
	t.Setenv(hitlWebhookSecretEnv, "too-short")
	if rec := postToken("anything"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("short secret = %d (want 503): %s", rec.Code, rec.Body.String())
	}

	secret := "super-secret-hitl-webhook-key-32bytes"
	t.Setenv(hitlWebhookSecretEnv, secret)
	future := time.Now().UTC().Add(10 * time.Minute).Unix()
	past := time.Now().UTC().Add(-1 * time.Minute).Unix()

	// 2. Host rebinding check -> 403
	badHostReq := httptest.NewRequest(http.MethodPost, "/api/hitl/callback", strings.NewReader(`{"token":"x"}`))
	badHostReq.Host = "evil.example:8080"
	badHostRec := httptest.NewRecorder()
	handler.ServeHTTP(badHostRec, badHostReq)
	if badHostRec.Code != http.StatusForbidden {
		t.Fatalf("evil host callback = %d (want 403)", badHostRec.Code)
	}

	// 3. Invalid / tampered / expired tokens -> 401
	if rec := postToken(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("empty token = %d (want 401)", rec.Code)
	}
	if rec := postToken("bad.token"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("malformed token = %d (want 401)", rec.Code)
	}
	wrongSecretTok := sign(t, "different-secret-key-at-least-16b", hitl.SignedAction{
		SessionID: "sess-1", ActionID: "act-1", Decision: "approve", ExpiresAt: future, Nonce: "n-wrong-1",
	})
	if rec := postToken(wrongSecretTok); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret token = %d (want 401)", rec.Code)
	}
	expiredTok := sign(t, secret, hitl.SignedAction{
		SessionID: "sess-1", ActionID: "act-1", Decision: "approve", ExpiresAt: past, Nonce: "n-expired-1",
	})
	if rec := postToken(expiredTok); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token = %d (want 401)", rec.Code)
	}

	// 4. Valid signed token for non-pending action -> 404
	missingTok := sign(t, secret, hitl.SignedAction{
		SessionID: "sess-missing", ActionID: "act-missing", Decision: "approve", ExpiresAt: future, Nonce: "n-missing-1",
	})
	if rec := postToken(missingTok); rec.Code != http.StatusNotFound {
		t.Fatalf("non-pending callback = %d (want 404): %s", rec.Code, rec.Body.String())
	}

	// 5. Valid approve + replay protection (409)
	writePendingHITLFixture(t, app.StateDir, hitl.Pending{
		SessionID: "sess-app",
		ActionID:  "act-app",
		Action:    "deploy",
		Severity:  "high",
		Prompt:    "Approve deploy?",
	})
	appTok := sign(t, secret, hitl.SignedAction{
		SessionID: "sess-app", ActionID: "act-app", Decision: "approve", ExpiresAt: future, Nonce: "n-app-1",
	})
	rec := postToken(appTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid approve callback = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(hitl.SessionDir(app.StateDir, "sess-app"), "act-app.approved")); err != nil {
		t.Fatalf("expected approval marker file: %v", err)
	}
	if replayRec := postToken(appTok); replayRec.Code != http.StatusConflict {
		t.Fatalf("replayed nonce = %d (want 409): %s", replayRec.Code, replayRec.Body.String())
	}

	// 6. Valid approve with option choice -> 200
	writePendingHITLFixture(t, app.StateDir, hitl.Pending{
		SessionID: "sess-opt",
		ActionID:  "act-opt",
		Action:    "choose",
		Severity:  "medium",
		Prompt:    "Pick strategy",
		Options:   []string{"canary", "blue-green"},
	})
	optTok := sign(t, secret, hitl.SignedAction{
		SessionID: "sess-opt", ActionID: "act-opt", Decision: "approve", Option: "canary", ExpiresAt: future, Nonce: "n-opt-1",
	})
	optRec := postToken(optTok)
	if optRec.Code != http.StatusOK {
		t.Fatalf("valid option callback = %d: %s", optRec.Code, optRec.Body.String())
	}
	var optResp map[string]any
	if err := json.Unmarshal(optRec.Body.Bytes(), &optResp); err != nil {
		t.Fatalf("decode option response: %v", err)
	}
	if optResp["ok"] != true || optResp["decision"] != "approve" || optResp["option"] != "canary" {
		t.Fatalf("unexpected option response: %+v", optResp)
	}

	// 7. Valid deny with reason -> 200
	writePendingHITLFixture(t, app.StateDir, hitl.Pending{
		SessionID: "sess-deny",
		ActionID:  "act-deny",
		Action:    "delete",
		Severity:  "high",
		Prompt:    "Confirm delete?",
	})
	denyTok := sign(t, secret, hitl.SignedAction{
		SessionID: "sess-deny", ActionID: "act-deny", Decision: "deny", Reason: "hold release", ExpiresAt: future, Nonce: "n-deny-1",
	})
	denyRec := postToken(denyTok)
	if denyRec.Code != http.StatusOK {
		t.Fatalf("valid deny callback = %d: %s", denyRec.Code, denyRec.Body.String())
	}
	deniedPath := filepath.Join(hitl.SessionDir(app.StateDir, "sess-deny"), "act-deny.denied")
	b, err := os.ReadFile(deniedPath)
	if err != nil {
		t.Fatalf("expected denial marker file: %v", err)
	}
	if !strings.Contains(string(b), "hold release") {
		t.Fatalf("expected denial reason in %s, got %q", deniedPath, string(b))
	}
}
