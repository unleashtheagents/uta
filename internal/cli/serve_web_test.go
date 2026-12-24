package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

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

func TestRunWebServer_Endpoints(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(tmp + "/uta.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if err := os.MkdirAll(tmp+"/blobs", 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	blobs := store.NewBlobs(tmp + "/blobs")

	// Seed a session with a secret in the goal to verify redaction.
	const seededSessionID = "12345678-1111-2222-3333-444444444444"
	if err := st.CreateSession(store.Session{
		ID:        seededSessionID,
		Goal:      "deploy with token sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEF",
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	fullS1Ref, err := blobs.Put([]byte("full untruncated s1 design artifact"), "txt")
	if err != nil {
		t.Fatalf("put s1 blob: %v", err)
	}
	s1Meta, _ := json.Marshal(map[string]any{"result_ref": fullS1Ref})
	if err := st.CreateSubtask(store.Subtask{
		ID:        "sub-s1",
		SessionID: seededSessionID,
		Ord:       0,
		SpecID:    "s1",
		Title:     "Design schema",
		PromptRef: "p1",
		Worker:    "claude",
		Status:    "pending",
	}); err != nil {
		t.Fatalf("create subtask s1: %v", err)
	}
	if err := st.UpdateSubtask(store.Subtask{
		ID:         "sub-s1",
		Status:     "completed",
		ResultText: "truncated s1",
		MetaJSON:   string(s1Meta),
	}); err != nil {
		t.Fatalf("update subtask s1: %v", err)
	}

	s2Meta, _ := json.Marshal(map[string]any{"needs": []string{"s1"}})
	if err := st.CreateSubtask(store.Subtask{
		ID:        "sub-s2",
		SessionID: seededSessionID,
		Ord:       1,
		SpecID:    "s2",
		Title:     "Implement cache",
		PromptRef: "p2",
		Worker:    "claude",
		Status:    "pending",
		MetaJSON:  string(s2Meta),
	}); err != nil {
		t.Fatalf("create subtask s2: %v", err)
	}
	if err := st.UpdateSubtask(store.Subtask{
		ID:         "sub-s2",
		Status:     "completed",
		ResultText: "initial s2 result",
	}); err != nil {
		t.Fatalf("update subtask s2: %v", err)
	}

	app := &App{
		StateDir:    tmp,
		ProjectRoot: tmp,
		ProjectName: `test-proj<script>alert(1)</script>`,
		Store:       st,
		Blobs:       blobs,
		Registry:    provider.NewRegistry(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var errOut bytes.Buffer
	port := pickFreePort(t)

	go func() {
		_ = runWebServer(ctx, app, port, &errOut)
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	var resp *http.Response
	for i := 0; i < 30; i++ {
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
	body, _ := io.ReadAll(resp.Body)
	htmlStr := string(body)
	if !strings.Contains(htmlStr, "uta dashboard") {
		t.Errorf("HTML body missing 'uta dashboard': %s", htmlStr)
	}
	if strings.Contains(htmlStr, "<script>alert(1)</script>") {
		t.Errorf("HTML body did not escape ProjectName XSS payload")
	}
	if !strings.Contains(htmlStr, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Errorf("HTML body missing escaped ProjectName")
	}
	if !strings.Contains(htmlStr, "⑂ Fork from here") || !strings.Contains(htmlStr, "forkFromNode(") {
		t.Errorf("HTML body missing DAG node fork controls")
	}
	for _, steerUI := range []string{"Live Director Steer", `id="steer-note"`, "Send Guidance", "Pause Next Wave", "sendLiveSteer("} {
		if !strings.Contains(htmlStr, steerUI) {
			t.Errorf("HTML body missing Live Director Steer UI element %q", steerUI)
		}
	}

	// 2. Test API Dash Endpoint (summary + panes)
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
	summary, ok := dashPayload["summary"].(map[string]any)
	if !ok {
		t.Fatalf("/api/dash missing summary object: %v", dashPayload)
	}
	if got, _ := summary["sessions_total"].(float64); got != 1 {
		t.Errorf("summary.sessions_total = %v, want 1", got)
	}

	// 3. Test API Sessions Endpoint (redaction)
	respSess, err := http.Get(baseURL + "/api/sessions")
	if err != nil {
		t.Fatalf("GET /api/sessions: %v", err)
	}
	defer respSess.Body.Close()
	if respSess.StatusCode != http.StatusOK {
		t.Errorf("GET /api/sessions status = %d, want 200", respSess.StatusCode)
	}
	sessBody, _ := io.ReadAll(respSess.Body)
	if strings.Contains(string(sessBody), "sk-ant-api03-") {
		t.Errorf("/api/sessions leaked unredacted secret: %s", string(sessBody))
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

	// 5. Test API HITL Action security (path traversal + cross-origin)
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

	// 6. Test API Replay Endpoint
	respReplay, err := http.Get(baseURL + "/api/replay?session=12345678")
	if err != nil {
		t.Fatalf("GET /api/replay: %v", err)
	}
	defer respReplay.Body.Close()
	if respReplay.StatusCode != http.StatusOK {
		t.Errorf("GET /api/replay status = %d, want 200", respReplay.StatusCode)
	}

	// 7. Test A2A Agent Card Endpoint
	respCard, err := http.Get(baseURL + "/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("GET /.well-known/agent-card.json: %v", err)
	}
	defer respCard.Body.Close()
	if respCard.StatusCode != http.StatusOK {
		t.Errorf("agent-card status = %d, want 200", respCard.StatusCode)
	}
	var card map[string]any
	if err := json.NewDecoder(respCard.Body).Decode(&card); err != nil || card["name"] != "uta" {
		t.Errorf("agent-card decode = %+v, err=%v", card, err)
	}

	// 8. Test Dynamic Modes Endpoint (embedded builtin modes)
	respModes, err := http.Get(baseURL + "/api/modes")
	if err != nil {
		t.Fatalf("GET /api/modes: %v", err)
	}
	defer respModes.Body.Close()
	var modes []map[string]any
	if err := json.NewDecoder(respModes.Body).Decode(&modes); err != nil || len(modes) < 5 {
		t.Errorf("/api/modes len = %d, err=%v (want >= 5 embedded profiles)", len(modes), err)
	}

	// 9. Test Session Detail Endpoint (redacted + ledger report)
	respDetail, err := http.Get(baseURL + "/api/sessions/detail?session=12345678")
	if err != nil {
		t.Fatalf("GET /api/sessions/detail: %v", err)
	}
	defer respDetail.Body.Close()
	detailBytes, _ := io.ReadAll(respDetail.Body)
	if respDetail.StatusCode != http.StatusOK || strings.Contains(string(detailBytes), "sk-ant-api03-") {
		t.Errorf("/api/sessions/detail status=%d or leaked secret: %s", respDetail.StatusCode, string(detailBytes))
	}

	// 10. Test Streamable HTTP MCP Endpoint mounted on /mcp
	respMCP, err := http.Post(baseURL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer respMCP.Body.Close()
	mcpBytes, _ := io.ReadAll(respMCP.Body)
	if respMCP.StatusCode != http.StatusOK || !strings.Contains(string(mcpBytes), "uta_run") {
		t.Errorf("POST /mcp status=%d body=%s", respMCP.StatusCode, string(mcpBytes))
	}

	// 11. Test SSE Stream Endpoint handshake
	sseCtx, sseCancel := context.WithTimeout(ctx, 2*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, baseURL+"/api/events/stream", nil)
	respSSE, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/events/stream: %v", err)
	}
	buf := make([]byte, 128)
	n, _ := respSSE.Body.Read(buf)
	_ = respSSE.Body.Close()
	if !strings.Contains(string(buf[:n]), "event: ready") {
		t.Errorf("SSE initial frame = %q, want event: ready", string(buf[:n]))
	}

	// 12. Test POST /api/sessions/fork (dry_run preserving s1 full result_ref outcome, CSRF 403, 404 unknown)
	forkDryResp, err := http.Post(
		baseURL+"/api/sessions/fork",
		"application/json",
		strings.NewReader(`{"session_id":"12345678","through_spec_id":"s1","goal":"use Redis cache instead","worker":"auto","dry_run":true}`),
	)
	if err != nil {
		t.Fatalf("POST /api/sessions/fork dry_run: %v", err)
	}
	defer forkDryResp.Body.Close()
	if forkDryResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(forkDryResp.Body)
		t.Fatalf("POST /api/sessions/fork dry_run status = %d, want 200: %s", forkDryResp.StatusCode, string(b))
	}
	var forkPreview struct {
		ParentSessionID   string `json:"parent_session_id"`
		RerunGoal         string `json:"rerun_goal"`
		Worker            string `json:"worker"`
		PreservedSubtasks []struct {
			SpecID string `json:"spec_id"`
			Result string `json:"result"`
		} `json:"preserved_subtasks"`
	}
	if err := json.NewDecoder(forkDryResp.Body).Decode(&forkPreview); err != nil {
		t.Fatalf("decode fork preview: %v", err)
	}
	if forkPreview.ParentSessionID != seededSessionID {
		t.Errorf("parent_session_id = %q, want %q", forkPreview.ParentSessionID, seededSessionID)
	}
	if forkPreview.RerunGoal != "use Redis cache instead" {
		t.Errorf("rerun_goal = %q, want %q", forkPreview.RerunGoal, "use Redis cache instead")
	}
	if forkPreview.Worker != "claude" {
		t.Errorf("worker = %q, want %q", forkPreview.Worker, "claude")
	}
	if len(forkPreview.PreservedSubtasks) != 1 || forkPreview.PreservedSubtasks[0].SpecID != "s1" {
		t.Fatalf("preserved_subtasks = %+v, want only s1", forkPreview.PreservedSubtasks)
	}
	if forkPreview.PreservedSubtasks[0].Result != "full untruncated s1 design artifact" {
		t.Errorf("s1 preserved result = %q, want full result_ref blob", forkPreview.PreservedSubtasks[0].Result)
	}

	forkCSRFReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/fork",
		strings.NewReader(`{"session_id":"12345678","through_spec_id":"s1","dry_run":true}`))
	forkCSRFReq.Header.Set("Origin", "https://evil.example.com")
	forkCSRFResp, err := http.DefaultClient.Do(forkCSRFReq)
	if err != nil {
		t.Fatalf("POST /api/sessions/fork csrf: %v", err)
	}
	_ = forkCSRFResp.Body.Close()
	if forkCSRFResp.StatusCode != http.StatusForbidden {
		t.Errorf("fork csrf status = %d, want 403", forkCSRFResp.StatusCode)
	}

	fork404Resp, err := http.Post(
		baseURL+"/api/sessions/fork",
		"application/json",
		strings.NewReader(`{"session_id":"deadbeef9999","through_spec_id":"s1","dry_run":true}`),
	)
	if err != nil {
		t.Fatalf("POST /api/sessions/fork 404: %v", err)
	}
	_ = fork404Resp.Body.Close()
	if fork404Resp.StatusCode != http.StatusNotFound {
		t.Errorf("fork unknown session status = %d, want 404", fork404Resp.StatusCode)
	}

	fork503Resp, err := http.Post(
		baseURL+"/api/sessions/fork",
		"application/json",
		strings.NewReader(`{"session_id":"12345678","through_spec_id":"s1","dry_run":false}`),
	)
	if err != nil {
		t.Fatalf("POST /api/sessions/fork 503: %v", err)
	}
	_ = fork503Resp.Body.Close()
	if fork503Resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("fork with 0 providers status = %d, want 503", fork503Resp.StatusCode)
	}

	// 13. Test POST /api/sessions/steer (note + pause persistence in whiteboard, SSE broadcast, CSRF 403, 404 unknown)
	steerSSEtransformCtx, steerSSECancel := context.WithTimeout(ctx, 2*time.Second)
	defer steerSSECancel()
	steerSSEReq, _ := http.NewRequestWithContext(steerSSEtransformCtx, http.MethodGet, baseURL+"/api/events/stream", nil)
	steerSSEResp, err := http.DefaultClient.Do(steerSSEReq)
	if err != nil {
		t.Fatalf("GET /api/events/stream for steer: %v", err)
	}
	defer steerSSEResp.Body.Close()

	steerResp, err := http.Post(
		baseURL+"/api/sessions/steer",
		"application/json",
		strings.NewReader(`{"session_id":"12345678","note":"prefer table-driven tests and Redis","pause_after_wave":true}`),
	)
	if err != nil {
		t.Fatalf("POST /api/sessions/steer: %v", err)
	}
	defer steerResp.Body.Close()
	if steerResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(steerResp.Body)
		t.Fatalf("POST /api/sessions/steer status = %d, want 200: %s", steerResp.StatusCode, string(b))
	}
	var steerOut struct {
		OK        bool   `json:"ok"`
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(steerResp.Body).Decode(&steerOut); err != nil {
		t.Fatalf("decode steer response: %v", err)
	}
	if !steerOut.OK || steerOut.SessionID != seededSessionID {
		t.Errorf("steer response = %+v, want ok=true session_id=%s", steerOut, seededSessionID)
	}

	wb := whiteboard.New(st.DB)
	noteEntry, ok, err := wb.Get(engine.LiveSteerNotesKey(seededSessionID))
	if err != nil || !ok || !strings.Contains(noteEntry.ValueJSON, "prefer table-driven tests and Redis") {
		t.Errorf("whiteboard steer note not persisted: entry=%+v ok=%v err=%v", noteEntry, ok, err)
	}
	pauseEntry, ok, err := wb.Get(engine.LiveSteerPauseKey(seededSessionID))
	if err != nil || !ok || !strings.Contains(pauseEntry.ValueJSON, `"pause_after_wave":true`) {
		t.Errorf("whiteboard steer pause not persisted: entry=%+v ok=%v err=%v", pauseEntry, ok, err)
	}

	sseChunk := make([]byte, 1024)
	sawSteerSSE := false
	for attempt := 0; attempt < 4; attempt++ {
		nr, _ := steerSSEResp.Body.Read(sseChunk)
		if strings.Contains(string(sseChunk[:nr]), "operator_steer") {
			sawSteerSSE = true
			break
		}
	}
	if !sawSteerSSE {
		t.Errorf("expected live SSE operator_steer broadcast after POST /api/sessions/steer")
	}

	steerCSRFReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/steer",
		strings.NewReader(`{"session_id":"12345678","note":"hijack"}`))
	steerCSRFReq.Header.Set("Origin", "https://evil.example.com")
	steerCSRFResp, err := http.DefaultClient.Do(steerCSRFReq)
	if err != nil {
		t.Fatalf("POST /api/sessions/steer csrf: %v", err)
	}
	_ = steerCSRFResp.Body.Close()
	if steerCSRFResp.StatusCode != http.StatusForbidden {
		t.Errorf("steer csrf status = %d, want 403", steerCSRFResp.StatusCode)
	}

	steer404Resp, err := http.Post(
		baseURL+"/api/sessions/steer",
		"application/json",
		strings.NewReader(`{"session_id":"deadbeef9999","note":"missing"}`),
	)
	if err != nil {
		t.Fatalf("POST /api/sessions/steer 404: %v", err)
	}
	_ = steer404Resp.Body.Close()
	if steer404Resp.StatusCode != http.StatusNotFound {
		t.Errorf("steer unknown session status = %d, want 404", steer404Resp.StatusCode)
	}

	cancel() // shutdown web server cleanly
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
	tmp := t.TempDir()
	st, err := store.Open(tmp + "/uta.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if err := os.MkdirAll(tmp+"/blobs", 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	blobs := store.NewBlobs(tmp + "/blobs")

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

	app := &App{
		StateDir:    tmp,
		ProjectRoot: tmp,
		ProjectName: "fork-live-test",
		Store:       st,
		Blobs:       blobs,
		Registry:    reg,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	port := pickFreePort(t)
	var errOut bytes.Buffer
	go func() { _ = runWebServer(ctx, app, port, &errOut) }()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	for i := 0; i < 30; i++ {
		if r, gerr := http.Get(baseURL + "/api/providers"); gerr == nil {
			_ = r.Body.Close()
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Unknown worker returns 400.
	badWorkerResp, err := http.Post(
		baseURL+"/api/sessions/fork",
		"application/json",
		strings.NewReader(`{"session_id":"aaaaaaaa","through_spec_id":"s1","worker":"nonexistent","dry_run":false}`),
	)
	if err != nil {
		t.Fatalf("POST fork unknown worker: %v", err)
	}
	_ = badWorkerResp.Body.Close()
	if badWorkerResp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown worker status = %d, want 400", badWorkerResp.StatusCode)
	}

	// Valid fork returns 202 Accepted and completes a child session linked to parentID.
	forkResp, err := http.Post(
		baseURL+"/api/sessions/fork",
		"application/json",
		strings.NewReader(`{"session_id":"aaaaaaaa","through_spec_id":"s1","worker":"stub","dry_run":false}`),
	)
	if err != nil {
		t.Fatalf("POST fork live: %v", err)
	}
	_ = forkResp.Body.Close()
	if forkResp.StatusCode != http.StatusAccepted {
		t.Fatalf("live fork status = %d, want 202", forkResp.StatusCode)
	}

	var child *store.Session
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sessions, _ := st.ListSessions(10, 0, "")
		for i := range sessions {
			if sessions[i].ID != parentID && sessions[i].Status == "completed" {
				child = &sessions[i]
				break
			}
		}
		if child != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if child == nil {
		t.Fatal("forked child session did not complete within 5s")
	}
	if !strings.Contains(child.MetaJSON, parentID) {
		t.Errorf("child session meta_json = %s, want resumed_from_session=%s", child.MetaJSON, parentID)
	}
	subs, _ := st.SubtaskListBySession(child.ID, 0, 0)
	if len(subs) != 1 || subs[0].SpecID != "s2" {
		t.Fatalf("child subtasks = %+v, want only re-executed s2", subs)
	}
	if !strings.Contains(subs[0].ResultText, "has_s1=true") {
		t.Errorf("re-executed s2 did not receive preserved s1 outcome: %q", subs[0].ResultText)
	}

	// Fork with a revised goal triggers fresh planning while still injecting preserved s1 context.
	replanResp, err := http.Post(
		baseURL+"/api/sessions/fork",
		"application/json",
		strings.NewReader(`{"session_id":"aaaaaaaa","through_spec_id":"s1","goal":"migrate cache to Redis","worker":"stub","dry_run":false}`),
	)
	if err != nil {
		t.Fatalf("POST fork revised goal: %v", err)
	}
	_ = replanResp.Body.Close()
	if replanResp.StatusCode != http.StatusAccepted {
		t.Fatalf("revised-goal fork status = %d, want 202", replanResp.StatusCode)
	}

	var replanChild *store.Session
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sessions, _ := st.ListSessions(10, 0, "")
		for i := range sessions {
			if sessions[i].ID != parentID && sessions[i].ID != child.ID && sessions[i].Status == "completed" {
				replanChild = &sessions[i]
				break
			}
		}
		if replanChild != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if replanChild == nil {
		t.Fatal("revised-goal forked session did not complete within 5s")
	}
	if replanChild.Goal != "migrate cache to Redis" {
		t.Errorf("replanChild.Goal = %q, want %q", replanChild.Goal, "migrate cache to Redis")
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
	cancel()
}
