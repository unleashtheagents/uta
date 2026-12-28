package cli

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/cli/web"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func webTestRedactionFixtureToken() string {
	return strings.Join([]string{"sk", "-ant-", "api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEF"}, "")
}

func pickFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func newTestWebApp(t *testing.T) (*App, string) {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "uta.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := os.MkdirAll(filepath.Join(tmp, "blobs"), 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	app := &App{
		GlobalHome:  tmp,
		StateDir:    tmp,
		ProjectRoot: tmp,
		ProjectName: "test-web-proj",
		Store:       st,
		Blobs:       store.NewBlobs(filepath.Join(tmp, "blobs")),
		Registry:    provider.NewRegistry(),
	}
	return app, tmp
}

func writePendingHITLFixture(t *testing.T, stateDir string, p hitl.Pending) {
	t.Helper()
	dir := hitl.SessionDir(stateDir, p.SessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir hitl dir: %v", err)
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatalf("marshal pending: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pending.json"), b, 0o644); err != nil {
		t.Fatalf("write pending.json: %v", err)
	}
	if err := os.WriteFile(hitl.PendingPath(dir, p.ActionID), b, 0o644); err != nil {
		t.Fatalf("write action pending: %v", err)
	}
}

func TestRunWebServer_Endpoints(t *testing.T) {
	app, tmp := newTestWebApp(t)
	st := app.Store

	secret := webTestRedactionFixtureToken()
	sessionID := "12345678-1111-2222-3333-444444444444"
	subtaskID := "abcdef12-1111-2222-3333-444444444444"
	now := time.Now()

	// Seed a session, completed subtask, idea, and chained trajectory event with a
	// secret in the goal/payload to verify redaction, ledger badges, waterfall,
	// /api/dash completeness, and session forking.
	if err := st.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "deploy with token " + secret,
		Worker:    "claude",
		Status:    "completed",
		ModeName:  "dev",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := st.CreateSubtask(store.Subtask{
		ID:        subtaskID,
		SessionID: sessionID,
		Ord:       0,
		SpecID:    "s1",
		Title:     "prepare release",
		Worker:    "claude",
		Status:    "completed",
		MetaJSON:  `{"tokens_in":120,"tokens_out":80,"usd_cents":5}`,
	}); err != nil {
		t.Fatalf("create subtask: %v", err)
	}
	endTs := now.Add(250 * time.Millisecond)
	if err := st.UpdateSubtask(store.Subtask{
		ID:          subtaskID,
		Status:      "completed",
		StartedAt:   &now,
		CompletedAt: &endTs,
		ResultText:  "release prepared cleanly",
		MetaJSON:    `{"tokens_in":120,"tokens_out":80,"usd_cents":5}`,
	}); err != nil {
		t.Fatalf("update subtask: %v", err)
	}
	board := improve.NewBoard(st)
	if err := board.Insert(&improve.Idea{
		Title: "Improve caching",
		Body:  "cache ledger checks",
		Tags:  []string{"mode:dev"},
	}); err != nil {
		t.Fatalf("insert idea: %v", err)
	}

	rec := trajectory.NewRecorder(st)
	rec.PersistSync(trajectory.Event{
		SessionID: sessionID,
		SubtaskID: subtaskID,
		Seq:       rec.AllocSeq(sessionID),
		Ts:        now.Add(50 * time.Millisecond),
		Kind:      trajectory.SubtaskStarted,
		Payload:   json.RawMessage(fmt.Sprintf(`{"detail":%q}`, "started with "+secret)),
	})

	// Seed a skill containing a secret to verify /api/skills redaction.
	skillDir := filepath.Join(tmp, ".claude", "skills", "leak-test")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: leak-test\ndescription: uses "+secret+"\n---\nBody with "+secret+"\n"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var errOut bytes.Buffer
	port := pickFreePort(t)
	go func() {
		_ = runWebServerWithOptions(ctx, app, port, &errOut, webServerOptions{})
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	var resp *http.Response
	var err error
	for i := 0; i < 40; i++ {
		resp, err = http.Get(baseURL + "/")
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET / status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != webCSPHeader {
		t.Errorf("CSP header = %q, want %q", got, webCSPHeader)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", got)
	}
	body, _ := io.ReadAll(resp.Body)
	htmlStr := string(body)
	if strings.Contains(strings.ToLower(htmlStr), "onclick=") {
		t.Errorf("embedded index.html must not contain inline onclick handlers")
	}

	// 2. Test API Dash Endpoint (summary + all global sections + panes)
	respDash, err := http.Get(baseURL + "/api/dash")
	if err != nil {
		t.Fatalf("GET /api/dash: %v", err)
	}
	defer respDash.Body.Close()
	if respDash.StatusCode != http.StatusOK {
		t.Errorf("GET /api/dash status = %d, want 200", respDash.StatusCode)
	}
	var dashPayload map[string]any
	if err := json.NewDecoder(respDash.Body).Decode(&dashPayload); err != nil {
		t.Fatalf("decode /api/dash: %v", err)
	}
	for _, key := range []string{"threads", "alerts", "cost_24h", "ideas", "ideas_by_mode", "retrospectives", "sessions", "panes", "summary"} {
		if _, ok := dashPayload[key]; !ok {
			t.Errorf("/api/dash missing expected key %q", key)
		}
	}
	summary, ok := dashPayload["summary"].(map[string]any)
	if !ok {
		t.Fatalf("/api/dash missing summary object: %v", dashPayload)
	}
	if got, _ := summary["sessions_total"].(float64); got != 1 {
		t.Errorf("summary.sessions_total = %v, want 1", got)
	}
	if got, _ := summary["ideas_total"].(float64); got != 1 {
		t.Errorf("summary.ideas_total = %v, want 1", got)
	}
	if got, _ := summary["version"].(string); got == "" || got == "0.14.0" {
		t.Errorf("summary.version = %q, must use version.Version (never hardcoded 0.14.0)", got)
	}

	// 3. Test API Sessions Endpoint (redaction + verified ledger badge)
	respSess, err := http.Get(baseURL + "/api/sessions")
	if err != nil {
		t.Fatalf("GET /api/sessions: %v", err)
	}
	defer respSess.Body.Close()
	if respSess.StatusCode != http.StatusOK {
		t.Errorf("GET /api/sessions status = %d, want 200", respSess.StatusCode)
	}
	sessBody, _ := io.ReadAll(respSess.Body)
	if strings.Contains(string(sessBody), secret) || strings.Contains(string(sessBody), "api03-") {
		t.Errorf("/api/sessions leaked unredacted secret: %s", string(sessBody))
	}
	var sessRows []webSessionRow
	if err := json.Unmarshal(sessBody, &sessRows); err != nil {
		t.Fatalf("decode /api/sessions: %v", err)
	}
	if len(sessRows) != 1 || sessRows[0].LedgerStatus != "verified" || sessRows[0].LedgerEvents != 1 {
		t.Errorf("unexpected /api/sessions ledger status: %+v", sessRows)
	}

	// 4. Test API Providers Endpoint (returns JSON array)
	respProv, err := http.Get(baseURL + "/api/providers")
	if err != nil {
		t.Fatalf("GET /api/providers: %v", err)
	}
	defer respProv.Body.Close()
	if respProv.StatusCode != http.StatusOK {
		t.Errorf("GET /api/providers status = %d, want 200", respProv.StatusCode)
	}
	var provList []map[string]any
	if err := json.NewDecoder(respProv.Body).Decode(&provList); err != nil {
		t.Fatalf("/api/providers did not return JSON array: %v", err)
	}

	// 5. Test /api/skills redaction
	respSkills, err := http.Get(baseURL + "/api/skills")
	if err != nil {
		t.Fatalf("GET /api/skills: %v", err)
	}
	defer respSkills.Body.Close()
	skillsRaw, _ := io.ReadAll(respSkills.Body)
	if strings.Contains(string(skillsRaw), secret) || strings.Contains(string(skillsRaw), "api03-") {
		t.Errorf("/api/skills leaked unredacted secret: %s", string(skillsRaw))
	}

	// 6. Test API HITL Action security (path traversal + cross-origin + non-pending + option choice)
	travReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/hitl/action",
		strings.NewReader(`{"session_id":"../etc","action_id":"act1","deny":false}`))
	travResp, err := http.DefaultClient.Do(travReq)
	if err != nil {
		t.Fatalf("POST /api/hitl/action traversal: %v", err)
	}
	_ = travResp.Body.Close()
	if travResp.StatusCode != http.StatusBadRequest {
		t.Errorf("traversal status = %d, want 400", travResp.StatusCode)
	}

	csrfReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/hitl/action",
		strings.NewReader(`{"session_id":"sess1","action_id":"act1","deny":false}`))
	csrfReq.Header.Set("Origin", "https://evil.example.com")
	csrfResp, err := http.DefaultClient.Do(csrfReq)
	if err != nil {
		t.Fatalf("POST /api/hitl/action csrf: %v", err)
	}
	_ = csrfResp.Body.Close()
	if csrfResp.StatusCode != http.StatusForbidden {
		t.Errorf("csrf status = %d, want 403", csrfResp.StatusCode)
	}

	// Non-pending action must be rejected (404).
	notPendReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/hitl/action",
		strings.NewReader(`{"session_id":"sess-missing","action_id":"act-missing","deny":false}`))
	notPendResp, err := http.DefaultClient.Do(notPendReq)
	if err != nil {
		t.Fatalf("POST /api/hitl/action missing pending: %v", err)
	}
	_ = notPendResp.Body.Close()
	if notPendResp.StatusCode != http.StatusNotFound {
		t.Errorf("non-pending HITL status = %d, want 404", notPendResp.StatusCode)
	}

	// Oversized request body (> 1 MiB) must return 413.
	bigBody := `{"session_id":"s","action_id":"a","reason":"` + strings.Repeat("x", (1<<20)+16) + `"}`
	bigReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/hitl/action", strings.NewReader(bigBody))
	bigResp, err := http.DefaultClient.Do(bigReq)
	if err != nil {
		t.Fatalf("POST /api/hitl/action oversize: %v", err)
	}
	_ = bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body status = %d, want 413", bigResp.StatusCode)
	}

	// Seed a pending `gate choose` HITL prompt with a secret in prompt text.
	writePendingHITLFixture(t, tmp, hitl.Pending{
		ActionID:    "act-choose-1",
		SessionID:   sessionID,
		Action:      "gate_choose",
		Severity:    "high",
		Prompt:      "Pick rollout target (token=" + secret + ")",
		RequestedAt: now.UTC().Format(time.RFC3339),
		Options:     []string{"staging", "prod"},
	})
	respPend, err := http.Get(baseURL + "/api/hitl/pending")
	if err != nil {
		t.Fatalf("GET /api/hitl/pending: %v", err)
	}
	pendRaw, _ := io.ReadAll(respPend.Body)
	_ = respPend.Body.Close()
	if strings.Contains(string(pendRaw), secret) || strings.Contains(string(pendRaw), "api03-") {
		t.Errorf("/api/hitl/pending leaked unredacted secret: %s", string(pendRaw))
	}

	// Invalid option for gate choose returns 400.
	badOptReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/hitl/action",
		strings.NewReader(fmt.Sprintf(`{"session_id":%q,"action_id":"act-choose-1","option":"bogus"}`, sessionID)))
	badOptResp, err := http.DefaultClient.Do(badOptReq)
	if err != nil {
		t.Fatalf("POST /api/hitl/action bad option: %v", err)
	}
	_ = badOptResp.Body.Close()
	if badOptResp.StatusCode != http.StatusBadRequest {
		t.Errorf("invalid option status = %d, want 400", badOptResp.StatusCode)
	}

	// Valid option writes chosen option to .approved marker file.
	okOptReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/hitl/action",
		strings.NewReader(fmt.Sprintf(`{"session_id":%q,"action_id":"act-choose-1","option":"staging"}`, sessionID)))
	okOptResp, err := http.DefaultClient.Do(okOptReq)
	if err != nil {
		t.Fatalf("POST /api/hitl/action valid option: %v", err)
	}
	defer okOptResp.Body.Close()
	if okOptResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(okOptResp.Body)
		t.Fatalf("valid option status = %d, want 200 (%s)", okOptResp.StatusCode, string(b))
	}
	approvedBytes, err := os.ReadFile(hitl.ApprovedPath(hitl.SessionDir(tmp, sessionID), "act-choose-1"))
	if err != nil {
		t.Fatalf("read approved marker: %v", err)
	}
	if strings.TrimSpace(string(approvedBytes)) != "staging" {
		t.Errorf("approved marker content = %q, want staging", string(approvedBytes))
	}

	// 7. Test API Replay Endpoint
	respReplay, err := http.Get(baseURL + "/api/replay?session=12345678")
	if err != nil {
		t.Fatalf("GET /api/replay: %v", err)
	}
	defer respReplay.Body.Close()
	if respReplay.StatusCode != http.StatusOK {
		t.Errorf("GET /api/replay status = %d, want 200", respReplay.StatusCode)
	}

	// 8. Test API Session Waterfall Inspector (spans + ledger + redaction)
	respWF, err := http.Get(baseURL + "/api/sessions/waterfall?session=12345678")
	if err != nil {
		t.Fatalf("GET /api/sessions/waterfall: %v", err)
	}
	defer respWF.Body.Close()
	if respWF.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/sessions/waterfall status = %d, want 200", respWF.StatusCode)
	}
	wfRaw, _ := io.ReadAll(respWF.Body)
	if strings.Contains(string(wfRaw), secret) || strings.Contains(string(wfRaw), "api03-") {
		t.Errorf("/api/sessions/waterfall leaked unredacted secret: %s", string(wfRaw))
	}
	var wfBody struct {
		Spans  []waterfallSpan `json:"spans"`
		Ledger struct {
			Status string `json:"status"`
		} `json:"ledger"`
	}
	if err := json.Unmarshal(wfRaw, &wfBody); err != nil {
		t.Fatalf("decode waterfall: %v", err)
	}
	if len(wfBody.Spans) != 1 || wfBody.Spans[0].SpecID != "s1" || wfBody.Ledger.Status != "verified" {
		t.Errorf("unexpected waterfall payload: %+v", wfBody)
	}

	// 9. Test API Session Fork (CSRF guard + traversal guard + happy path + Surface=web)
	forkCSRF, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/fork",
		strings.NewReader(`{"session_id":"12345678"}`))
	forkCSRF.Header.Set("Origin", "https://evil.example.com")
	forkCSRFResp, err := http.DefaultClient.Do(forkCSRF)
	if err != nil {
		t.Fatalf("POST /api/sessions/fork csrf: %v", err)
	}
	_ = forkCSRFResp.Body.Close()
	if forkCSRFResp.StatusCode != http.StatusForbidden {
		t.Errorf("fork csrf status = %d, want 403", forkCSRFResp.StatusCode)
	}

	forkTrav, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/fork",
		strings.NewReader(`{"session_id":"../bad"}`))
	forkTravResp, err := http.DefaultClient.Do(forkTrav)
	if err != nil {
		t.Fatalf("POST /api/sessions/fork traversal: %v", err)
	}
	_ = forkTravResp.Body.Close()
	if forkTravResp.StatusCode != http.StatusBadRequest {
		t.Errorf("fork traversal status = %d, want 400", forkTravResp.StatusCode)
	}

	// Cross-port localhost Origin must be rejected (403).
	forkCrossPort, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/fork",
		strings.NewReader(`{"session_id":"12345678"}`))
	forkCrossPort.Header.Set("Origin", fmt.Sprintf("http://127.0.0.1:%d", port+1))
	forkCrossPortResp, err := http.DefaultClient.Do(forkCrossPort)
	if err != nil {
		t.Fatalf("POST /api/sessions/fork cross-port: %v", err)
	}
	_ = forkCrossPortResp.Body.Close()
	if forkCrossPortResp.StatusCode != http.StatusForbidden {
		t.Errorf("fork cross-port status = %d, want 403", forkCrossPortResp.StatusCode)
	}

	forkReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/fork",
		strings.NewReader(`{"session_id":"12345678","subtask_id":"s1","goal":"forked deploy follow-up","execute":false}`))
	forkReq.Header.Set("Origin", baseURL)
	forkResp, err := http.DefaultClient.Do(forkReq)
	if err != nil {
		t.Fatalf("POST /api/sessions/fork: %v", err)
	}
	defer forkResp.Body.Close()
	if forkResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/sessions/fork status = %d, want 200", forkResp.StatusCode)
	}
	var forkBody struct {
		OK                bool   `json:"ok"`
		SessionID         string `json:"session_id"`
		RecoveredSubtasks int    `json:"recovered_subtasks"`
		Status            string `json:"status"`
		ResumeCmd         string `json:"resume_cmd"`
	}
	if err := json.NewDecoder(forkResp.Body).Decode(&forkBody); err != nil {
		t.Fatalf("decode fork response: %v", err)
	}
	if !forkBody.OK || forkBody.SessionID == "" || forkBody.RecoveredSubtasks != 1 || forkBody.Status != "pending" || !strings.Contains(forkBody.ResumeCmd, "uta run --resume-session") {
		t.Errorf("unexpected fork body: %+v", forkBody)
	}
	if rep, verr := verifyStoredSession(st, forkBody.SessionID, ""); verr != nil || string(rep.Status) != "verified" {
		t.Errorf("forked session ledger verify = %+v, err=%v", rep, verr)
	}
	if led, lerr := st.LedgerSession(forkBody.SessionID); lerr != nil || led.Surface != principal.SurfaceWeb {
		t.Errorf("forked session surface = %q (err=%v), want %q", led.Surface, lerr, principal.SurfaceWeb)
	}

	// 10. Explicit method routing rejects wrong methods with 405 and unknown /api/* with JSON 404.
	unknownAPIResp, err := http.Get(baseURL + "/api/does-not-exist")
	if err != nil {
		t.Fatalf("GET /api/does-not-exist: %v", err)
	}
	unknownAPIBody, _ := io.ReadAll(unknownAPIResp.Body)
	_ = unknownAPIResp.Body.Close()
	if unknownAPIResp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /api/does-not-exist status = %d, want 404", unknownAPIResp.StatusCode)
	}
	if ct := unknownAPIResp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("GET /api/does-not-exist Content-Type = %q, want application/json", ct)
	}
	var unknownAPIErr map[string]string
	if err := json.Unmarshal(unknownAPIBody, &unknownAPIErr); err != nil || unknownAPIErr["error"] != "not found" {
		t.Errorf("GET /api/does-not-exist body = %q, want {\"error\":\"not found\"}", string(unknownAPIBody))
	}

	badMethodReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/dash", nil)
	badMethodResp, err := http.DefaultClient.Do(badMethodReq)
	if err != nil {
		t.Fatalf("POST /api/dash: %v", err)
	}
	_ = badMethodResp.Body.Close()
	if badMethodResp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/dash status = %d, want 405", badMethodResp.StatusCode)
	}
	badHITLMethod, _ := http.NewRequest(http.MethodGet, baseURL+"/api/hitl/action", nil)
	badHITLResp, err := http.DefaultClient.Do(badHITLMethod)
	if err != nil {
		t.Fatalf("GET /api/hitl/action: %v", err)
	}
	_ = badHITLResp.Body.Close()
	if badHITLResp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /api/hitl/action status = %d, want 405", badHITLResp.StatusCode)
	}

	// 11. Accept `decision: "deny"` alias on /api/hitl/action (gui-builder contract).
	writePendingHITLFixture(t, tmp, hitl.Pending{
		ActionID:    "act-deny-1",
		SessionID:   sessionID,
		Action:      "tool_call",
		Severity:    "medium",
		Prompt:      "Confirm shell command",
		RequestedAt: now.UTC().Format(time.RFC3339),
	})
	denyReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/hitl/action",
		strings.NewReader(fmt.Sprintf(`{"session_id":%q,"action_id":"act-deny-1","decision":"deny","reason":"nope"}`, sessionID)))
	denyResp, err := http.DefaultClient.Do(denyReq)
	if err != nil {
		t.Fatalf("POST /api/hitl/action decision=deny: %v", err)
	}
	_ = denyResp.Body.Close()
	if denyResp.StatusCode != http.StatusOK {
		t.Errorf("decision=deny status = %d, want 200", denyResp.StatusCode)
	}
	deniedBytes, err := os.ReadFile(hitl.DeniedPath(hitl.SessionDir(tmp, sessionID), "act-deny-1"))
	if err != nil || strings.TrimSpace(string(deniedBytes)) != "nope" {
		t.Errorf("denied marker = %q, err=%v, want nope", string(deniedBytes), err)
	}

	cancel()
}

func TestWebSecurityGuards_HostAndBearerToken(t *testing.T) {
	app, _ := newTestWebApp(t)
	handler, _, _ := newWebServerHandler(context.Background(), app, &bytes.Buffer{}, "super-secret-token")

	// DNS-rebinding Host header rejected.
	req := httptest.NewRequest(http.MethodGet, "http://evil.example.com/api/sessions", nil)
	req.Host = "evil.example.com"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("bad Host status = %d, want 403", rec.Code)
	}

	// Static shell stays accessible without token so UI can prompt cleanly.
	reqRoot := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	reqRoot.Host = "127.0.0.1:8080"
	recRoot := httptest.NewRecorder()
	handler.ServeHTTP(recRoot, reqRoot)
	if recRoot.Code != http.StatusOK {
		t.Errorf("GET / without token status = %d, want 200", recRoot.Code)
	}

	// /api/* requires token when UTA_WEB_TOKEN is configured.
	reqNoTok := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/sessions", nil)
	reqNoTok.Host = "127.0.0.1:8080"
	recNoTok := httptest.NewRecorder()
	handler.ServeHTTP(recNoTok, reqNoTok)
	if recNoTok.Code != http.StatusUnauthorized {
		t.Errorf("GET /api/sessions without token = %d, want 401", recNoTok.Code)
	}

	// Wrong token rejected.
	reqBadTok := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/sessions", nil)
	reqBadTok.Host = "127.0.0.1:8080"
	reqBadTok.Header.Set("Authorization", "Bearer wrong")
	recBadTok := httptest.NewRecorder()
	handler.ServeHTTP(recBadTok, reqBadTok)
	if recBadTok.Code != http.StatusUnauthorized {
		t.Errorf("GET /api/sessions wrong token = %d, want 401", recBadTok.Code)
	}

	// Valid Bearer token allowed.
	reqOK := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/sessions", nil)
	reqOK.Host = "127.0.0.1:8080"
	reqOK.Header.Set("Authorization", "Bearer super-secret-token")
	recOK := httptest.NewRecorder()
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Errorf("GET /api/sessions valid bearer = %d, want 200", recOK.Code)
	}

	// Valid cookie allowed (for EventSource SSE).
	reqCookie := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/sessions", nil)
	reqCookie.Host = "127.0.0.1:8080"
	reqCookie.AddCookie(&http.Cookie{Name: webTokenCookieName, Value: "super-secret-token"})
	recCookie := httptest.NewRecorder()
	handler.ServeHTTP(recCookie, reqCookie)
	if recCookie.Code != http.StatusOK {
		t.Errorf("GET /api/sessions valid cookie = %d, want 200", recCookie.Code)
	}
}

func TestWebLedgerCache(t *testing.T) {
	app, _ := newTestWebApp(t)
	st := app.Store
	sid := "cccccccc-1111-2222-3333-444444444444"
	if err := st.CreateSession(store.Session{
		ID:        sid,
		Goal:      "cache test",
		Worker:    "claude",
		Status:    "running",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	rec := trajectory.NewRecorder(st)
	rec.PersistSync(trajectory.Event{
		SessionID: sid,
		Seq:       rec.AllocSeq(sid),
		Ts:        time.Now(),
		Kind:      trajectory.GoalReceived,
		Payload:   json.RawMessage(`{"goal":"cache test"}`),
	})

	cache := newWebLedgerCache()
	if _, err := buildWebSessionRowsCached(st, 20, cache); err != nil {
		t.Fatalf("first cached call: %v", err)
	}
	if _, err := buildWebSessionRowsCached(st, 20, cache); err != nil {
		t.Fatalf("second cached call: %v", err)
	}
	if cache.misses.Load() != 1 || cache.hits.Load() != 1 {
		t.Errorf("expected misses=1 hits=1, got misses=%d hits=%d", cache.misses.Load(), cache.hits.Load())
	}

	// Appending an event changes (event_count, last_id) -> cache miss.
	rec.PersistSync(trajectory.Event{
		SessionID: sid,
		Seq:       rec.AllocSeq(sid),
		Ts:        time.Now(),
		Kind:      trajectory.PlanProposed,
		Payload:   json.RawMessage(`{}`),
	})
	if _, err := buildWebSessionRowsCached(st, 20, cache); err != nil {
		t.Fatalf("third cached call: %v", err)
	}
	if cache.misses.Load() != 2 || cache.hits.Load() != 1 {
		t.Errorf("after append expected misses=2 hits=1, got misses=%d hits=%d", cache.misses.Load(), cache.hits.Load())
	}

	// Explicit invalidate forces fresh verify.
	cache.invalidate(sid)
	if _, err := buildWebSessionRowsCached(st, 20, cache); err != nil {
		t.Fatalf("fourth cached call: %v", err)
	}
	if cache.misses.Load() != 3 {
		t.Errorf("after invalidate expected misses=3, got misses=%d", cache.misses.Load())
	}
}

func TestRunWebServer_SSEStreamAndLedgerTamperBadge(t *testing.T) {
	app, tmp := newTestWebApp(t)
	st := app.Store

	secret := webTestRedactionFixtureToken()
	// Seed 22 sessions so we can verify sessions_total reports 22 (not capped 20).
	baseTime := time.Now().Add(-time.Hour)
	for i := 0; i < 21; i++ {
		if err := st.CreateSession(store.Session{
			ID:        fmt.Sprintf("aaaaaaaa-0000-0000-0000-%012d", i),
			Goal:      fmt.Sprintf("bg session %d", i),
			Worker:    "claude",
			Status:    "completed",
			CreatedAt: baseTime.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("create bg session %d: %v", i, err)
		}
	}
	sessionID := "99999999-1111-2222-3333-444444444444"
	if err := st.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "live sse session",
		Worker:    "claude",
		Status:    "running",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	writePendingHITLFixture(t, tmp, hitl.Pending{
		ActionID:    "hitl-sse-1",
		SessionID:   sessionID,
		Action:      "tool_call",
		Severity:    "high",
		Prompt:      "approve secret=" + secret,
		RequestedAt: time.Now().UTC().Format(time.RFC3339),
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var errOut bytes.Buffer
	port := pickFreePort(t)
	go func() {
		_ = runWebServerWithOptions(ctx, app, port, &errOut, webServerOptions{})
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	for i := 0; i < 40; i++ {
		r, rerr := http.Get(baseURL + "/")
		if rerr == nil {
			_ = r.Body.Close()
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	sseCtx, sseCancel := context.WithTimeout(ctx, 4*time.Second)
	defer sseCancel()

	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, baseURL+"/api/events/stream", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/events/stream: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("SSE Content-Type = %q, want text/event-stream", ct)
	}

	lines := make(chan string, 128)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		sc.Buffer(make([]byte, 64*1024), 2*1024*1024)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()

	waitForEvent := func(wantEvent string) string {
		t.Helper()
		var curEvent string
		deadline := time.After(3 * time.Second)
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("SSE stream closed waiting for %q", wantEvent)
				}
				if strings.HasPrefix(line, "event: ") {
					curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
				} else if strings.HasPrefix(line, "data: ") && curEvent == wantEvent {
					return strings.TrimPrefix(line, "data: ")
				}
			case <-deadline:
				t.Fatalf("timed out waiting for SSE event %q", wantEvent)
			}
		}
	}

	snapData := waitForEvent("snapshot")
	if !strings.Contains(snapData, sessionID) {
		t.Errorf("snapshot SSE missing session %s: %s", sessionID, snapData)
	}
	var snapObj struct {
		SessionsCount int `json:"sessions_count"`
		SessionsTotal int `json:"sessions_total"`
	}
	if err := json.Unmarshal([]byte(snapData), &snapObj); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snapObj.SessionsCount != 20 || snapObj.SessionsTotal != 22 {
		t.Errorf("snapshot counts = count:%d total:%d, want count:20 total:22", snapObj.SessionsCount, snapObj.SessionsTotal)
	}

	hitlData := waitForEvent("hitl_updated")
	if strings.Contains(hitlData, secret) || strings.Contains(hitlData, "api03-") {
		t.Errorf("hitl_updated SSE leaked secret: %s", hitlData)
	}
	var hitlObj struct {
		PendingCount int             `json:"pending_count"`
		Pending      []*hitl.Pending `json:"pending"`
	}
	if err := json.Unmarshal([]byte(hitlData), &hitlObj); err != nil {
		t.Fatalf("decode hitl_updated: %v", err)
	}
	if hitlObj.PendingCount != 1 || len(hitlObj.Pending) != 1 || hitlObj.Pending[0].ActionID != "hitl-sse-1" {
		t.Errorf("unexpected hitl_updated payload: %+v", hitlObj)
	}

	// Emit a live trajectory event containing a secret and verify SSE delivers
	// it scrubbed via internal/redact.
	rec := trajectory.NewRecorder(st)
	rec.PersistSync(trajectory.Event{
		SessionID: sessionID,
		Seq:       rec.AllocSeq(sessionID),
		Ts:        time.Now(),
		Kind:      trajectory.PlanProposed,
		Payload:   json.RawMessage(fmt.Sprintf(`{"secret":%q}`, secret)),
	})

	trajData := waitForEvent("trajectory")
	if !strings.Contains(trajData, `"plan_proposed"`) {
		t.Errorf("trajectory SSE missing plan_proposed: %s", trajData)
	}
	if strings.Contains(trajData, secret) || strings.Contains(trajData, "api03-") {
		t.Errorf("trajectory SSE leaked unredacted secret: %s", trajData)
	}
	if !strings.Contains(trajData, "[REDACTED") {
		t.Errorf("trajectory SSE missing redaction marker: %s", trajData)
	}
	sseCancel()

	// Tamper the stored event payload and confirm /api/sessions surfaces "broken".
	if _, err := st.DB.Exec(`UPDATE trajectory_events SET payload_json = '{"tampered":true}' WHERE session_id = ?`, sessionID); err != nil {
		t.Fatalf("tamper payload_json: %v", err)
	}
	respSess, err := http.Get(baseURL + "/api/sessions")
	if err != nil {
		t.Fatalf("GET /api/sessions after tamper: %v", err)
	}
	defer respSess.Body.Close()
	var rows []webSessionRow
	if err := json.NewDecoder(respSess.Body).Decode(&rows); err != nil {
		t.Fatalf("decode /api/sessions after tamper: %v", err)
	}
	var found *webSessionRow
	for i := range rows {
		if rows[i].ID == sessionID {
			found = &rows[i]
			break
		}
	}
	if found == nil || found.LedgerStatus != "broken" {
		t.Errorf("expected tampered session %s LedgerStatus=broken, got %+v", sessionID, found)
	}
}

// ---------------------------------------------------------------------------
// Feature 1: Live Director Steer (POST /api/sessions/steer)

func TestSessionSteer_EndpointAndSecurity(t *testing.T) {
	app, _ := newTestWebApp(t)
	st := app.Store
	secret := webTestRedactionFixtureToken()
	const sid = "12345678-aaaa-bbbb-cccc-111122223333"
	if err := st.CreateSession(store.Session{
		ID:        sid,
		Goal:      "live steer mission",
		Worker:    "claude",
		Status:    "running",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var errOut bytes.Buffer
	const token = "steer-secret-tok"
	handler, _, _ := newWebServerHandler(ctx, app, &errOut, token)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	// 1. Missing Bearer token -> 401
	unauthReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions/steer",
		strings.NewReader(`{"session_id":"12345678","note":"use Redis"}`))
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth steer: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("missing token status = %d, want 401", unauthResp.StatusCode)
	}

	// 2. Host DNS-rebinding rejected -> 403
	badHostReq := httptest.NewRequest(http.MethodPost, "http://evil.example/api/sessions/steer",
		strings.NewReader(`{"session_id":"12345678","note":"hijack"}`))
	badHostReq.Host = "evil.example"
	badHostReq.Header.Set("Authorization", "Bearer "+token)
	badHostRec := httptest.NewRecorder()
	handler.ServeHTTP(badHostRec, badHostReq)
	if badHostRec.Code != http.StatusForbidden {
		t.Errorf("bad Host steer = %d, want 403", badHostRec.Code)
	}

	// 3. Cross-origin CSRF rejected -> 403
	csrfReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions/steer",
		strings.NewReader(`{"session_id":"12345678","note":"hijack"}`))
	csrfReq.Header.Set("Authorization", "Bearer "+token)
	csrfReq.Header.Set("Origin", "https://evil.example.com")
	csrfResp, err := http.DefaultClient.Do(csrfReq)
	if err != nil {
		t.Fatalf("csrf steer: %v", err)
	}
	_ = csrfResp.Body.Close()
	if csrfResp.StatusCode != http.StatusForbidden {
		t.Errorf("csrf steer status = %d, want 403", csrfResp.StatusCode)
	}

	// 4. Wrong method -> 405 JSON; oversize (>1 MiB) -> 413; traversal/empty -> 400; missing session -> 404
	getReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/sessions/steer", nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getResp, _ := http.DefaultClient.Do(getReq)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET steer status = %d, want 405", getResp.StatusCode)
	}

	bigReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions/steer",
		strings.NewReader(`{"session_id":"12345678","note":"`+strings.Repeat("x", (1<<20)+16)+`"}`))
	bigReq.Header.Set("Authorization", "Bearer "+token)
	bigResp, _ := http.DefaultClient.Do(bigReq)
	_ = bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize steer status = %d, want 413", bigResp.StatusCode)
	}

	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"traversal", `{"session_id":"../etc","note":"hi"}`, http.StatusBadRequest},
		{"empty_payload", `{"session_id":"12345678","note":"   ","pause_after_wave":false}`, http.StatusBadRequest},
		{"missing_session", `{"session_id":"deadbeef9999","note":"missing"}`, http.StatusNotFound},
	} {
		rq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions/steer", strings.NewReader(tc.body))
		rq.Header.Set("Authorization", "Bearer "+token)
		rp, rerr := http.DefaultClient.Do(rq)
		if rerr != nil {
			t.Fatalf("%s: %v", tc.name, rerr)
		}
		_ = rp.Body.Close()
		if rp.StatusCode != tc.want {
			t.Errorf("%s status = %d, want %d", tc.name, rp.StatusCode, tc.want)
		}
	}

	// 5. Connect authenticated SSE stream and verify live redacted operator_steer broadcast
	sseCtx, sseCancel := context.WithTimeout(ctx, 4*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/events/stream?session=12345678", nil)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("connect SSE: %v", err)
	}
	defer sseResp.Body.Close()

	lines := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()

	// Drain initial snapshot so SSE subscription is registered before POST.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case line := <-lines:
			if strings.HasPrefix(line, "event: hitl_updated") {
				goto sseReady
			}
		case <-deadline:
			t.Fatal("timed out waiting for initial SSE frames")
		}
	}
sseReady:

	steerPayload, _ := json.Marshal(map[string]any{
		"session_id":       "12345678",
		"note":             "prefer table-driven tests and Redis with token " + secret,
		"pause_after_wave": true,
	})
	steerReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions/steer", bytes.NewReader(steerPayload))
	steerReq.Header.Set("Authorization", "Bearer "+token)
	steerReq.Header.Set("Content-Type", "application/json")
	steerResp, err := http.DefaultClient.Do(steerReq)
	if err != nil {
		t.Fatalf("POST /api/sessions/steer: %v", err)
	}
	defer steerResp.Body.Close()
	if steerResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(steerResp.Body)
		t.Fatalf("POST steer status = %d, want 200: %s", steerResp.StatusCode, string(b))
	}
	var steerOut struct {
		OK             bool   `json:"ok"`
		SessionID      string `json:"session_id"`
		NoteRecorded   bool   `json:"note_recorded"`
		PauseAfterWave bool   `json:"pause_after_wave"`
	}
	if err := json.NewDecoder(steerResp.Body).Decode(&steerOut); err != nil {
		t.Fatalf("decode steer response: %v", err)
	}
	if !steerOut.OK || steerOut.SessionID != sid || !steerOut.NoteRecorded || !steerOut.PauseAfterWave {
		t.Errorf("unexpected steer response: %+v", steerOut)
	}

	// Verify whiteboard persistence.
	wb := whiteboard.New(st.DB)
	noteEntry, ok, err := wb.Get(engine.LiveSteerNotesKey(sid))
	if err != nil || !ok || !strings.Contains(noteEntry.ValueJSON, "prefer table-driven tests and Redis") {
		t.Errorf("whiteboard steer note not persisted: entry=%+v ok=%v err=%v", noteEntry, ok, err)
	}
	pauseEntry, ok, err := wb.Get(engine.LiveSteerPauseKey(sid))
	if err != nil || !ok || !strings.Contains(pauseEntry.ValueJSON, `"pause_after_wave":true`) {
		t.Errorf("whiteboard steer pause not persisted: entry=%+v ok=%v err=%v", pauseEntry, ok, err)
	}

	// Verify redacted SSE operator_steer delivery.
	sawSteer := false
	sseDeadline := time.After(2 * time.Second)
	for !sawSteer {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatal("SSE closed before operator_steer")
			}
			if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"operator_steer"`) {
				if strings.Contains(line, secret) || strings.Contains(line, "api03-") {
					t.Errorf("SSE operator_steer leaked unredacted secret: %s", line)
				}
				if !strings.Contains(line, "prefer table-driven tests and Redis") {
					t.Errorf("SSE operator_steer missing note text: %s", line)
				}
				sawSteer = true
			}
		case <-sseDeadline:
			t.Fatal("timed out waiting for SSE operator_steer event")
		}
	}
	sseCancel()
}

// ---------------------------------------------------------------------------
// Feature 2: DAG planSessionFork (transitive needs, result_ref, dry_run, live execute)

func TestPlanSessionFork_TransitiveNeedsAndDryRun(t *testing.T) {
	app, _ := newTestWebApp(t)
	st := app.Store
	blobs := app.Blobs

	const sid = "55555555-1111-2222-3333-444444444444"
	if err := st.CreateSession(store.Session{
		ID:        sid,
		Goal:      "build cache pipeline",
		Worker:    "claude",
		Status:    "failed",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Deliberately place dependency s2 at ord=2 AFTER s3 at ord=1, where
	// s3 needs [s1, s2] and s2 needs [s1]. Forking through s3 must preserve
	// transitive ancestors {s1, s2, s3} even though s2 has higher ord!
	// Also add s4 (ord=3, failed, needs [s3]) with a Gate, Isolation, FilesTouched, Timeout
	// and s5 (ord=4, completed, needs [s4]) which MUST NOT be preserved because s4 is unpreserved.
	s1Ref, _ := blobs.Put([]byte("full untruncated s1 schema artifact"), "txt")
	s2Ref, _ := blobs.Put([]byte("full untruncated s2 helper artifact"), "txt")
	s3Ref, _ := blobs.Put([]byte("full untruncated s3 integration artifact"), "txt")
	p4Ref, _ := blobs.Put([]byte("run s4 verification step"), "txt")
	p5Ref, _ := blobs.Put([]byte("run s5 rollout step"), "txt")

	s1Meta, _ := json.Marshal(map[string]any{"result_ref": s1Ref})
	s3Meta, _ := json.Marshal(map[string]any{"result_ref": s3Ref, "needs": []string{"s1", "s2"}})
	s2Meta, _ := json.Marshal(map[string]any{"result_ref": s2Ref, "needs": []string{"s1"}})
	s4Meta, _ := json.Marshal(map[string]any{
		"needs":         []string{"s3"},
		"files_touched": []string{"cache.go"},
		"gate":          map[string]any{"cmd": "go test ./..."},
		"isolation":     "worktree",
		"timeout_ns":    int64(2 * time.Minute),
	})
	s5Meta, _ := json.Marshal(map[string]any{"needs": []string{"s4"}})

	seedSub := func(id string, ord int, specID, title, promptRef, status, resText, meta string) {
		t.Helper()
		if err := st.CreateSubtask(store.Subtask{
			ID:        id,
			SessionID: sid,
			Ord:       ord,
			SpecID:    specID,
			Title:     title,
			PromptRef: promptRef,
			Worker:    "claude",
			Status:    "pending",
			MetaJSON:  meta,
		}); err != nil {
			t.Fatalf("create %s: %v", specID, err)
		}
		if err := st.UpdateSubtask(store.Subtask{
			ID:         id,
			Status:     status,
			ResultText: resText,
			MetaJSON:   meta,
		}); err != nil {
			t.Fatalf("update %s: %v", specID, err)
		}
	}
	seedSub("sub-1", 0, "s1", "Schema", "p1", "completed", "short1", string(s1Meta))
	seedSub("sub-3", 1, "s3", "Integrate", "p3", "completed", "short3", string(s3Meta))
	seedSub("sub-2", 2, "s2", "Helper", "p2", "completed", "short2", string(s2Meta))
	seedSub("sub-4", 3, "s4", "Verify", p4Ref, "failed", "", string(s4Meta))
	seedSub("sub-5", 4, "s5", "Rollout", p5Ref, "completed", "should not survive", string(s5Meta))

	// 1. Direct unit test of planSessionFork: transitive closure + result_ref + RerunSpecs
	plan, code, err := planSessionFork(st, blobs, sid, "s3", "")
	if err != nil || code != http.StatusOK {
		t.Fatalf("planSessionFork: code=%d err=%v", code, err)
	}
	if !plan.WasDAG {
		t.Errorf("expected WasDAG=true")
	}
	if len(plan.PriorOutcomes) != 3 {
		t.Fatalf("PriorOutcomes len = %d, want 3 (s1, s3, s2): %+v", len(plan.PriorOutcomes), plan.PriorOutcomes)
	}
	byID := map[string]engine.SubtaskOutcome{}
	for _, po := range plan.PriorOutcomes {
		byID[po.ID] = po
	}
	if byID["s1"].Result != "full untruncated s1 schema artifact" ||
		byID["s2"].Result != "full untruncated s2 helper artifact" ||
		byID["s3"].Result != "full untruncated s3 integration artifact" {
		t.Errorf("expected full result_ref payloads in PriorOutcomes, got %+v", byID)
	}
	if len(plan.RerunSpecs) != 2 || plan.RerunSpecs[0].ID != "s4" || plan.RerunSpecs[1].ID != "s5" {
		t.Fatalf("RerunSpecs = %+v, want [s4, s5]", plan.RerunSpecs)
	}
	if len(plan.RerunSpecs[0].Needs) != 0 || len(plan.RerunSpecs[0].PriorNeeds) != 1 || plan.RerunSpecs[0].PriorNeeds[0] != "s3" {
		t.Errorf("s4 needs/priorNeeds = %v / %v, want [] / [s3]", plan.RerunSpecs[0].Needs, plan.RerunSpecs[0].PriorNeeds)
	}
	if plan.RerunSpecs[0].Gate == nil || plan.RerunSpecs[0].Gate.Cmd != "go test ./..." || plan.RerunSpecs[0].Isolation != "worktree" || plan.RerunSpecs[0].Timeout != 2*time.Minute {
		t.Errorf("s4 metadata not preserved: %+v", plan.RerunSpecs[0])
	}
	if len(plan.RerunSpecs[1].Needs) != 1 || plan.RerunSpecs[1].Needs[0] != "s4" || len(plan.RerunSpecs[1].PriorNeeds) != 0 {
		t.Errorf("s5 needs/priorNeeds = %v / %v, want [s4] / []", plan.RerunSpecs[1].Needs, plan.RerunSpecs[1].PriorNeeds)
	}

	// Dependency closure when throughSpecID is empty: s5 depends on failed s4,
	// so s5 must be evicted from preservedSet and re-run alongside s4.
	allPlan, code, err := planSessionFork(st, blobs, sid, "", "")
	if err != nil || code != http.StatusOK {
		t.Fatalf("planSessionFork all: code=%d err=%v", code, err)
	}
	if len(allPlan.PriorOutcomes) != 3 || len(allPlan.RerunSpecs) != 2 {
		t.Errorf("dependency closure failed: preserved=%d rerun=%d (want 3, 2)", len(allPlan.PriorOutcomes), len(allPlan.RerunSpecs))
	}

	// Goal override clears RerunSpecs so fresh planning runs.
	goalPlan, code, err := planSessionFork(st, blobs, sid, "s3", "switch to Redis")
	if err != nil || code != http.StatusOK {
		t.Fatalf("planSessionFork revised goal: code=%d err=%v", code, err)
	}
	if !goalPlan.GoalChanged || goalPlan.EffectiveGoal != "switch to Redis" || len(goalPlan.RerunSpecs) != 0 {
		t.Errorf("revised goal plan = %+v", goalPlan)
	}

	// 2. HTTP POST /api/sessions/fork dry_run: true + error paths
	var errOut bytes.Buffer
	handler, _, _ := newWebServerHandler(context.Background(), app, &errOut, "")

	dryRec := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork",
		`{"session_id":"55555555","through_spec_id":"s3","goal":"use Redis cache instead","worker":"auto","dry_run":true}`, "")
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dry_run status = %d, want 200: %s", dryRec.Code, dryRec.Body.String())
	}
	var preview struct {
		OK                bool   `json:"ok"`
		DryRun            bool   `json:"dry_run"`
		ParentSessionID   string `json:"parent_session_id"`
		ThroughSpecID     string `json:"through_spec_id"`
		RerunGoal         string `json:"rerun_goal"`
		Worker            string `json:"worker"`
		PreservedSubtasks []struct {
			SpecID string `json:"spec_id"`
			Result string `json:"result"`
		} `json:"preserved_subtasks"`
		RerunSubtasks []struct {
			SpecID string `json:"spec_id"`
		} `json:"rerun_subtasks"`
	}
	if err := json.Unmarshal(dryRec.Body.Bytes(), &preview); err != nil {
		t.Fatalf("decode dry_run preview: %v", err)
	}
	if !preview.OK || !preview.DryRun || preview.ParentSessionID != sid || preview.ThroughSpecID != "s3" || preview.RerunGoal != "use Redis cache instead" || preview.Worker != "claude" {
		t.Errorf("unexpected dry_run preview header: %+v", preview)
	}
	if len(preview.PreservedSubtasks) != 3 || len(preview.RerunSubtasks) != 2 {
		t.Fatalf("dry_run preserved=%d rerun=%d, want 3 and 2", len(preview.PreservedSubtasks), len(preview.RerunSubtasks))
	}
	// dry_run must not create any new session rows.
	if countTotalSessions(st) != 1 {
		t.Errorf("dry_run mutated sessions table: count=%d, want 1", countTotalSessions(st))
	}

	// Unknown session -> 404; unknown subtask -> 404; execute=true with 0 providers -> 503.
	if r := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork", `{"session_id":"deadbeef9999","through_spec_id":"s1","dry_run":true}`, ""); r.Code != http.StatusNotFound {
		t.Errorf("unknown session fork = %d, want 404", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork", `{"session_id":"55555555","through_spec_id":"s999","dry_run":true}`, ""); r.Code != http.StatusNotFound {
		t.Errorf("unknown subtask fork = %d, want 404", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork", `{"session_id":"55555555","through_spec_id":"s1","execute":true}`, ""); r.Code != http.StatusServiceUnavailable {
		t.Errorf("execute=true with 0 providers = %d, want 503", r.Code)
	}
}

type stubForkProvider struct {
	name string
}

func (p *stubForkProvider) Name() string { return p.name }

func (p *stubForkProvider) Detect(_ context.Context) provider.Detection {
	return provider.Detection{Available: true, Version: "stub-1.0"}
}

func (p *stubForkProvider) RunHeadless(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	if strings.Contains(prompt, `"subtasks"`) {
		return provider.RunResult{
			FinalText: `{"subtasks":[{"id":"s1","title":"Redis layer","prompt":"Implement Redis cache"}]}`,
			TokensIn:  50,
			TokensOut: 30,
		}, nil
	}
	return provider.RunResult{
		FinalText: "forked output seeing: " + fmt.Sprintf("has_s1=%v", strings.Contains(prompt, "preserved-s1-payload")),
		TokensIn:  100,
		TokensOut: 40,
	}, nil
}

func TestRunWebServer_ForkLiveExecution(t *testing.T) {
	app, _ := newTestWebApp(t)
	st := app.Store
	blobs := app.Blobs

	const parentID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := st.CreateSession(store.Session{
		ID:        parentID,
		Goal:      "original cache mission",
		Worker:    "stub",
		Status:    "completed",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create parent session: %v", err)
	}
	s1Ref, _ := blobs.Put([]byte("preserved-s1-payload"), "txt")
	s1Meta, _ := json.Marshal(map[string]any{"result_ref": s1Ref})
	p2Ref, _ := blobs.Put([]byte("re-execute s2 downstream step"), "txt")
	s2Meta, _ := json.Marshal(map[string]any{"needs": []string{"s1"}})

	_ = st.CreateSubtask(store.Subtask{ID: "p-s1", SessionID: parentID, Ord: 0, SpecID: "s1", Title: "Step 1", PromptRef: "p1", Worker: "stub", Status: "pending"})
	_ = st.UpdateSubtask(store.Subtask{ID: "p-s1", Status: "completed", ResultText: "short", MetaJSON: string(s1Meta)})
	_ = st.CreateSubtask(store.Subtask{ID: "p-s2", SessionID: parentID, Ord: 1, SpecID: "s2", Title: "Step 2", PromptRef: p2Ref, Worker: "stub", Status: "pending", MetaJSON: string(s2Meta)})
	_ = st.UpdateSubtask(store.Subtask{ID: "p-s2", Status: "failed", Error: "timeout"})

	reg := provider.NewRegistry()
	reg.Register(&stubForkProvider{name: "stub"}, false)
	app.Registry = reg

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var errOut bytes.Buffer
	handler, _, _ := newWebServerHandler(ctx, app, &errOut, "")

	// Unknown worker returns 400.
	badWorkerRec := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork",
		`{"session_id":"aaaaaaaa","through_spec_id":"s1","worker":"nonexistent","execute":true}`, "")
	if badWorkerRec.Code != http.StatusBadRequest {
		t.Errorf("unknown worker status = %d, want 400", badWorkerRec.Code)
	}

	// Valid execute=true fork captures session_id synchronously, completes s2 with
	// preserved full s1 result_ref outcome, and seals Surface=web.
	forkRec := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork",
		`{"session_id":"aaaaaaaa","through_spec_id":"s1","worker":"stub","execute":true}`, "")
	if forkRec.Code != http.StatusOK {
		t.Fatalf("live fork status = %d, want 200: %s", forkRec.Code, forkRec.Body.String())
	}
	var liveResp struct {
		OK                bool   `json:"ok"`
		SessionID         string `json:"session_id"`
		ParentSessionID   string `json:"parent_session_id"`
		Status            string `json:"status"`
		RecoveredSubtasks int    `json:"recovered_subtasks"`
	}
	if err := json.Unmarshal(forkRec.Body.Bytes(), &liveResp); err != nil {
		t.Fatalf("decode live fork: %v", err)
	}
	if !liveResp.OK || liveResp.SessionID == "" || liveResp.ParentSessionID != parentID || liveResp.Status != "dispatched" || liveResp.RecoveredSubtasks != 1 {
		t.Fatalf("unexpected live fork response: %+v", liveResp)
	}

	var child store.Session
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s, gerr := st.GetSession(liveResp.SessionID)
		if gerr == nil && s.Status == "completed" {
			child = s
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if child.Status != "completed" {
		t.Fatalf("forked child session %s did not complete within 5s", liveResp.SessionID)
	}
	if !strings.Contains(child.MetaJSON, parentID) {
		t.Errorf("child session meta_json = %s, want resumed_from_session=%s", child.MetaJSON, parentID)
	}
	if led, lerr := st.LedgerSession(child.ID); lerr != nil || led.Surface != principal.SurfaceWeb {
		t.Errorf("child session surface = %q (err=%v), want %q", led.Surface, lerr, principal.SurfaceWeb)
	}
	subs, _ := st.SubtaskListBySession(child.ID, 0, 0)
	if len(subs) != 1 || subs[0].SpecID != "s2" {
		t.Fatalf("child subtasks = %+v, want only re-executed s2", subs)
	}
	if !strings.Contains(subs[0].ResultText, "has_s1=true") {
		t.Errorf("re-executed s2 did not receive preserved s1 outcome: %q", subs[0].ResultText)
	}

	// Fork with a revised goal triggers fresh planning via forkApprovePlanHook
	// while still injecting preserved s1 context.
	replanRec := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork",
		`{"session_id":"aaaaaaaa","through_spec_id":"s1","goal":"migrate cache to Redis","worker":"stub","execute":true}`, "")
	if replanRec.Code != http.StatusOK {
		t.Fatalf("revised-goal fork status = %d, want 200: %s", replanRec.Code, replanRec.Body.String())
	}
	var replanResp struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(replanRec.Body.Bytes(), &replanResp); err != nil || replanResp.SessionID == "" {
		t.Fatalf("decode revised-goal fork: %+v, err=%v", replanResp, err)
	}

	var replanChild store.Session
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s, gerr := st.GetSession(replanResp.SessionID)
		if gerr == nil && s.Status == "completed" {
			replanChild = s
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if replanChild.Status != "completed" {
		t.Fatalf("revised-goal forked session %s did not complete within 5s", replanResp.SessionID)
	}
	if replanChild.Goal != "migrate cache to Redis" {
		t.Errorf("replanChild.Goal = %q, want %q", replanChild.Goal, "migrate cache to Redis")
	}
	if led, lerr := st.LedgerSession(replanChild.ID); lerr != nil || led.Surface != principal.SurfaceWeb {
		t.Errorf("replanChild surface = %q (err=%v), want %q", led.Surface, lerr, principal.SurfaceWeb)
	}
	replanSubs, _ := st.SubtaskListBySession(replanChild.ID, 0, 0)
	if len(replanSubs) != 1 || replanSubs[0].SpecID != "fork-s1" {
		t.Fatalf("replanSubs = %+v, want disambiguated fork-s1", replanSubs)
	}
	if !strings.Contains(replanSubs[0].ResultText, "has_s1=true") {
		t.Errorf("replanned fork-s1 did not receive preserved s1 outcome: %q", replanSubs[0].ResultText)
	}

	// Verify parent session ledger remains 100% immutable and verified.
	if rep, lerr := verifyStoredSession(st, parentID, ""); lerr != nil || rep.Status != "verified" {
		t.Errorf("parent session ledger after forks = %+v, err=%v (want verified)", rep, lerr)
	}
}

// ---------------------------------------------------------------------------
// Feature 3: Co-hosted Streamable HTTP /mcp on --web

func TestWebServer_CoHostedMCP(t *testing.T) {
	t.Setenv("UTA_MCP_TOKEN", "")
	app, _ := newTestWebApp(t)
	var errOut bytes.Buffer

	// 1. Open localhost mode (no token)
	openHandler, _, _ := newWebServerHandler(context.Background(), app, &errOut, "")

	// /.well-known/oauth-protected-resource returns 404 when no token is configured.
	meta404 := doWebReq(t, openHandler, http.MethodGet, "/.well-known/oauth-protected-resource", "", "")
	if meta404.Code != http.StatusNotFound {
		t.Errorf("oauth-protected-resource without token = %d, want 404", meta404.Code)
	}

	// Initialize session on /mcp and verify Mcp-Session-Id + protocol version headers.
	initRec := doWebReq(t, openHandler, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"test","version":"1.0"}}}`, "")
	if initRec.Code != http.StatusOK {
		t.Fatalf("POST /mcp initialize = %d: %s", initRec.Code, initRec.Body.String())
	}
	sid := initRec.Header().Get(mcp.SessionHeader)
	if sid == "" {
		t.Fatalf("expected %s header on /mcp initialize", mcp.SessionHeader)
	}

	// tools/list returns registered uta MCP tools.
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

	// DELETE /mcp tears down the session cleanly.
	delReq := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:8080/mcp", nil)
	delReq.Host = "127.0.0.1:8080"
	delReq.Header.Set(mcp.SessionHeader, sid)
	delRec := httptest.NewRecorder()
	openHandler.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Errorf("DELETE /mcp = %d, want 204", delRec.Code)
	}

	// Host DNS-rebinding & Origin guards on /mcp.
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
	authHandler, _, _ := newWebServerHandler(context.Background(), app, &errOut, tok)

	// Unauthenticated POST /mcp returns 401 with RFC 9728 WWW-Authenticate header.
	noTokRec := doWebReq(t, authHandler, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`, "")
	if noTokRec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /mcp without token = %d, want 401", noTokRec.Code)
	}
	if www := noTokRec.Header().Get("WWW-Authenticate"); !strings.Contains(www, "/.well-known/oauth-protected-resource") {
		t.Errorf("WWW-Authenticate = %q, want resource_metadata URL", www)
	}

	// /.well-known/oauth-protected-resource advertises the co-hosted /mcp resource.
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

	// Valid Bearer token succeeds on /mcp.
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
	fbHandler, _, _ := newWebServerHandler(context.Background(), app, &errOut, "")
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

func TestWebAssets_GzipETagCacheControlAnd304(t *testing.T) {
	app, _ := newTestWebApp(t)
	handler, _, _ := newWebServerHandler(context.Background(), app, &bytes.Buffer{}, "")

	// 1. Compressible asset with Accept-Encoding: gzip -> gzipped + ETag + Cache-Control + 304.
	for _, tc := range []struct {
		urlPath string
		fsPath  string
		wantCT  string
	}{
		{"/", "index.html", "text/html"},
		{"/js/app.js", "js/app.js", "application/javascript"},
		{"/css/layout.css", "css/layout.css", "text/css"},
		{"/assets/mark.svg", "assets/mark.svg", "image/svg+xml"},
	} {
		rawWant, err := web.Assets.ReadFile(tc.fsPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", tc.fsPath, err)
		}

		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+tc.urlPath, nil)
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Accept-Encoding", "gzip, deflate")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", tc.urlPath, rec.Code)
		}
		if ce := rec.Header().Get("Content-Encoding"); ce != "gzip" {
			t.Errorf("GET %s Content-Encoding = %q, want gzip", tc.urlPath, ce)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != webAssetCacheControl {
			t.Errorf("GET %s Cache-Control = %q, want %q", tc.urlPath, cc, webAssetCacheControl)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), tc.wantCT) {
			t.Errorf("GET %s Content-Type = %q, want %q", tc.urlPath, rec.Header().Get("Content-Type"), tc.wantCT)
		}
		etag := rec.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("GET %s missing ETag", tc.urlPath)
		}
		gzr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("gzip.NewReader(%s): %v", tc.urlPath, err)
		}
		unzipped, err := io.ReadAll(gzr)
		_ = gzr.Close()
		if err != nil {
			t.Fatalf("gunzip(%s): %v", tc.urlPath, err)
		}
		if !bytes.Equal(unzipped, rawWant) {
			t.Errorf("GET %s decompressed body mismatch (got %d bytes, want %d)", tc.urlPath, len(unzipped), len(rawWant))
		}

		// Conditional If-None-Match -> 304 Not Modified with empty body.
		condReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+tc.urlPath, nil)
		condReq.Host = "127.0.0.1:8080"
		condReq.Header.Set("Accept-Encoding", "gzip")
		condReq.Header.Set("If-None-Match", etag)
		condRec := httptest.NewRecorder()
		handler.ServeHTTP(condRec, condReq)
		if condRec.Code != http.StatusNotModified {
			t.Errorf("GET %s If-None-Match = %d, want 304", tc.urlPath, condRec.Code)
		}
		if condRec.Body.Len() != 0 {
			t.Errorf("304 response for %s should have empty body, got %d bytes", tc.urlPath, condRec.Body.Len())
		}
	}

	// 2. Without Accept-Encoding: gzip -> raw bytes served uncompressed.
	plainReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/js/app.js", nil)
	plainReq.Host = "127.0.0.1:8080"
	plainRec := httptest.NewRecorder()
	handler.ServeHTTP(plainRec, plainReq)
	if plainRec.Code != http.StatusOK || plainRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("plain GET /js/app.js = %d encoding=%q", plainRec.Code, plainRec.Header().Get("Content-Encoding"))
	}

	// 3. Pre-compressed woff2 font is NOT re-gzipped, but still sets ETag & Cache-Control & supports 304.
	fontReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/fonts/geist-latin.woff2", nil)
	fontReq.Host = "127.0.0.1:8080"
	fontReq.Header.Set("Accept-Encoding", "gzip")
	fontRec := httptest.NewRecorder()
	handler.ServeHTTP(fontRec, fontReq)
	if fontRec.Code != http.StatusOK {
		t.Fatalf("GET woff2 = %d, want 200", fontRec.Code)
	}
	if ce := fontRec.Header().Get("Content-Encoding"); ce != "" {
		t.Errorf("woff2 should not be gzipped, got Content-Encoding=%q", ce)
	}
	if fontRec.Header().Get("ETag") == "" || fontRec.Header().Get("Cache-Control") != webAssetCacheControl {
		t.Errorf("woff2 missing ETag/Cache-Control: etag=%q cc=%q", fontRec.Header().Get("ETag"), fontRec.Header().Get("Cache-Control"))
	}
}

func TestWebSecurityGuards_SameOriginHostAndPort(t *testing.T) {
	cases := []struct {
		name   string
		host   string
		origin string
		sec    string
		want   bool
	}{
		{"no_origin_cli", "127.0.0.1:8080", "", "", true},
		{"exact_match_ipv4", "127.0.0.1:8080", "http://127.0.0.1:8080", "same-origin", true},
		{"exact_match_localhost", "localhost:8080", "http://localhost:8080", "", true},
		{"exact_match_ipv6", "[::1]:8080", "http://[::1]:8080", "", true},
		{"default_port_match", "127.0.0.1", "http://127.0.0.1", "", true},
		{"cross_port_localhost", "localhost:8080", "http://localhost:9999", "", false},
		{"cross_port_ipv4", "127.0.0.1:8080", "http://127.0.0.1:3000", "", false},
		{"missing_origin_port_mismatch", "127.0.0.1:8080", "http://127.0.0.1", "", false},
		{"cross_host_loopback", "127.0.0.1:8080", "http://localhost:8080", "", false},
		{"evil_origin", "127.0.0.1:8080", "https://evil.example.com", "", false},
		{"null_origin", "127.0.0.1:8080", "null", "", false},
		{"cross_site_fetch_hdr", "127.0.0.1:8080", "http://127.0.0.1:8080", "cross-site", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/runs", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.sec != "" {
				req.Header.Set("Sec-Fetch-Site", tc.sec)
			}
			if got := isSameOriginLocalRequest(req); got != tc.want {
				t.Errorf("isSameOriginLocalRequest(host=%q origin=%q sec=%q) = %v, want %v", tc.host, tc.origin, tc.sec, got, tc.want)
			}
		})
	}
}

func TestWebJSONError_RedactsSecrets(t *testing.T) {
	secret := webTestRedactionFixtureToken()
	dbURI := strings.Join([]string{"postgres://", "bob", ":", "topSecretDB9", "@db.local:5432/uta"}, "")
	rec := httptest.NewRecorder()
	writeJSONError(rec, http.StatusInternalServerError, "upstream failed: "+secret+" dsn="+dbURI)

	body := rec.Body.String()
	if strings.Contains(body, secret) || strings.Contains(body, "api03-") {
		t.Errorf("writeJSONError leaked secret token: %s", body)
	}
	if strings.Contains(body, "topSecretDB9") {
		t.Errorf("writeJSONError leaked db password: %s", body)
	}
	if !strings.Contains(body, "[REDACTED:") {
		t.Errorf("writeJSONError missing redaction marker: %s", body)
	}
}

func TestWebLedgerCache_LRUCap(t *testing.T) {
	app, _ := newTestWebApp(t)
	st := app.Store
	rec := trajectory.NewRecorder(st)

	sids := make([]string, 5)
	for i := 0; i < 5; i++ {
		sid := fmt.Sprintf("dddddddd-0000-0000-0000-%012d", i)
		sids[i] = sid
		if err := st.CreateSession(store.Session{
			ID:        sid,
			Goal:      fmt.Sprintf("lru-%d", i),
			Worker:    "claude",
			Status:    "completed",
			CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("create session %d: %v", i, err)
		}
		rec.PersistSync(trajectory.Event{
			SessionID: sid,
			Seq:       1,
			Ts:        time.Now(),
			Kind:      trajectory.GoalReceived,
			Payload:   json.RawMessage(`{}`),
		})
	}

	cache := newWebLedgerCacheWithLimit(3)
	// Populate sids[0], sids[1], sids[2].
	for i := 0; i < 3; i++ {
		if _, err := cache.verify(st, sids[i]); err != nil {
			t.Fatalf("verify %d: %v", i, err)
		}
	}
	// Touch sids[0] so sids[1] becomes LRU.
	if _, err := cache.verify(st, sids[0]); err != nil {
		t.Fatalf("re-verify 0: %v", err)
	}
	// Insert sids[3] and sids[4] -> evicts sids[1] and sids[2], keeping {sids[0], sids[3], sids[4]}.
	for i := 3; i < 5; i++ {
		if _, err := cache.verify(st, sids[i]); err != nil {
			t.Fatalf("verify %d: %v", i, err)
		}
	}
	if got := cache.size(); got != 3 {
		t.Fatalf("cache size = %d, want 3", got)
	}
	hitsBefore := cache.hits.Load()
	if _, err := cache.verify(st, sids[0]); err != nil {
		t.Fatalf("verify sids[0] after evictions: %v", err)
	}
	if cache.hits.Load() != hitsBefore+1 {
		t.Errorf("expected sids[0] to remain hot in LRU cache")
	}
	missesBefore := cache.misses.Load()
	if _, err := cache.verify(st, sids[1]); err != nil {
		t.Fatalf("verify evicted sids[1]: %v", err)
	}
	if cache.misses.Load() != missesBefore+1 {
		t.Errorf("expected evicted sids[1] to miss LRU cache")
	}
}

func TestWebConcurrencyCaps_RunsAndSSE(t *testing.T) {
	// 1. Concurrent web runs semaphore cap rejects excess POST /api/runs with 429.
	app, _ := newTestWebApp(t)
	reg := provider.NewRegistry()
	_ = reg.Register(&stubForkProvider{name: "stub"}, false)
	app.Registry = reg

	activeRuns := newWebActiveRunRegistryWithLimit(1)
	if !activeRuns.acquireSlot() {
		t.Fatal("expected initial slot acquisition to succeed")
	}
	handler, _, _ := newWebServerHandlerWithP2(context.Background(), app, &bytes.Buffer{}, "", activeRuns, nil)

	capRec := doWebReq(t, handler, http.MethodPost, "/api/runs", `{"goal":"blocked by cap","worker":"stub"}`, "")
	if capRec.Code != http.StatusTooManyRequests {
		t.Errorf("over-capacity POST /api/runs = %d, want 429 (%s)", capRec.Code, capRec.Body.String())
	}

	// Fork execute=true shares the same concurrency semaphore cap.
	const parentID = "eeeeeeee-1111-2222-3333-444444444444"
	_ = app.Store.CreateSession(store.Session{
		ID:        parentID,
		Goal:      "cap fork parent",
		Worker:    "stub",
		Status:    "completed",
		CreatedAt: time.Now(),
	})
	forkCapRec := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork",
		`{"session_id":"eeeeeeee","worker":"stub","execute":true}`, "")
	if forkCapRec.Code != http.StatusTooManyRequests {
		t.Errorf("over-capacity POST /api/sessions/fork execute=true = %d, want 429 (%s)", forkCapRec.Code, forkCapRec.Body.String())
	}
	activeRuns.releaseSlot()

	// 2. Concurrent SSE client cap rejects excess subscribers with 429.
	hub := newWebNotifyHubWithLimit(2)
	c1, ok1 := hub.trySubscribe()
	c2, ok2 := hub.trySubscribe()
	if !ok1 || !ok2 {
		t.Fatalf("expected first 2 SSE subscriptions to succeed")
	}
	if _, ok3 := hub.trySubscribe(); ok3 {
		t.Fatalf("expected 3rd SSE subscription to be rejected at cap=2")
	}
	ws := &webServer{
		app:         app,
		errOut:      &bytes.Buffer{},
		hub:         hub,
		activeRuns:  activeRuns,
		ledgerCache: newWebLedgerCache(),
		opts:        webServerOpts{ctx: context.Background()},
	}
	sseReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/events/stream", nil)
	sseReq.Host = "127.0.0.1:8080"
	sseRec := httptest.NewRecorder()
	ws.handleEventsStream(sseRec, sseReq)
	if sseRec.Code != http.StatusTooManyRequests {
		t.Errorf("over-capacity /api/events/stream = %d, want 429", sseRec.Code)
	}
	aguiReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/ag-ui/stream", nil)
	aguiReq.Host = "127.0.0.1:8080"
	aguiRec := httptest.NewRecorder()
	handleWebAGUIStream(context.Background(), aguiRec, aguiReq, app, hub)
	if aguiRec.Code != http.StatusTooManyRequests {
		t.Errorf("over-capacity /api/ag-ui/stream = %d, want 429", aguiRec.Code)
	}
	hub.unsubscribe(c1)
	hub.unsubscribe(c2)
}

func TestWebServer_SingletonMCPServerReusedConcurrently(t *testing.T) {
	app, _ := newTestWebApp(t)
	ws := &webServer{
		app:         app,
		errOut:      &bytes.Buffer{},
		hub:         newWebNotifyHub(),
		activeRuns:  newWebActiveRunRegistry(),
		ledgerCache: newWebLedgerCache(),
		opts:        webServerOpts{ctx: context.Background()},
	}

	ptrs := make([]*mcp.Server, 12)
	var wg sync.WaitGroup
	for i := range ptrs {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			ptrs[i] = ws.mcpServer()
		}()
	}
	wg.Wait()
	for i := 1; i < len(ptrs); i++ {
		if ptrs[i] == nil || ptrs[i] != ptrs[0] {
			t.Fatalf("mcpServer() returned distinct instance at %d: %p != %p", i, ptrs[i], ptrs[0])
		}
	}

	// Hit schema, invoke, card, and A2A RPC concurrently on the shared handler under -race.
	handler, _, _ := newWebServerHandler(context.Background(), app, &bytes.Buffer{}, "")
	var reqWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		reqWG.Add(4)
		go func() {
			defer reqWG.Done()
			if r := doWebReq(t, handler, http.MethodGet, "/api/mcp/schema", "", ""); r.Code != http.StatusOK {
				t.Errorf("concurrent /api/mcp/schema = %d", r.Code)
			}
		}()
		go func() {
			defer reqWG.Done()
			if r := doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_providers_list"}`, ""); r.Code != http.StatusOK {
				t.Errorf("concurrent /api/mcp/invoke = %d", r.Code)
			}
		}()
		go func() {
			defer reqWG.Done()
			if r := doWebReq(t, handler, http.MethodGet, "/api/a2a/card", "", ""); r.Code != http.StatusOK {
				t.Errorf("concurrent /api/a2a/card = %d", r.Code)
			}
		}()
		go func() {
			defer reqWG.Done()
			if r := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc", `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"skill":"uta_providers_list"}}`, ""); r.Code != http.StatusOK {
				t.Errorf("concurrent /api/a2a/rpc = %d", r.Code)
			}
		}()
	}
	reqWG.Wait()
}
