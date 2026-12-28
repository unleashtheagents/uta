package cli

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
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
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

func TestWebA2A_CardAdvertisesRPCEndpoint(t *testing.T) {
	app, _ := newTestWebApp(t)
	var errBuf strings.Builder
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "")

	rec := doWebReq(t, handler, http.MethodGet, "/.well-known/agent-card.json", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("agent card = %d: %s", rec.Code, rec.Body.String())
	}
	var card a2aAgentCard
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatalf("decode card: %v", err)
	}
	if card.RPCEndpoint != "/api/a2a/rpc" {
		t.Fatalf("card.RPCEndpoint = %q, want /api/a2a/rpc", card.RPCEndpoint)
	}
}

func TestWebA2A_MessageSend(t *testing.T) {
	app, _ := newTestWebApp(t)
	secret := webTestRedactionFixtureToken()
	now := time.Now().UTC()
	sessionID := "cccc1111-2222-3333-4444-555555555555"

	if err := app.Store.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "a2a session secret " + secret,
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	var errBuf strings.Builder
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "")

	// 1. Read-only via direct skill param -> completed task with artifacts
	rec := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"skill":"uta_providers_list"}}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("message/send providers = %d: %s", rec.Code, rec.Body.String())
	}
	resp := decodeA2ARPCResponse(t, rec)
	if resp.JSONRPC != "2.0" || string(resp.ID) != "1" {
		t.Fatalf("unexpected envelope: %+v", resp)
	}
	task := decodeA2ATaskResult(t, resp)
	if task.ID == "" || task.Status.State != a2aTaskStateCompleted || task.Status.Timestamp == "" {
		t.Fatalf("unexpected task: %+v", task)
	}
	if len(task.Artifacts) == 0 || len(task.Artifacts[0].Parts) == 0 {
		t.Fatalf("expected artifacts on completed task, got %+v", task)
	}

	// 2. Read-only via message.parts data part + secret redaction
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":"req-2","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"data","data":{"tool":"uta_sessions_list","arguments":{"limit":10}}}]}}}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("message/send sessions = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("message/send leaked secret in response")
	}
	sessTask := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec))
	if sessTask.Status.State != a2aTaskStateCompleted {
		t.Fatalf("expected completed sessions task, got %+v", sessTask)
	}
	if !strings.Contains(sessTask.Artifacts[0].Parts[0].Text, sessionID) {
		t.Fatalf("expected session ID %s in artifact, got %+v", sessionID, sessTask.Artifacts[0].Parts)
	}

	// 3. Read-only via message.parts JSON text part
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":3,"method":"message/send","params":{"message":{"role":"user","parts":[{"type":"text","text":"{\"tool\":\"uta_providers_list\"}"}]}}}`, "")
	textJSONTask := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec))
	if textJSONTask.Status.State != a2aTaskStateCompleted {
		t.Fatalf("text JSON part task = %+v, want completed", textJSONTask)
	}

	// 4. Read-only via bare text part
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":4,"method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"uta_providers_list"}]}}}`, "")
	bareTask := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec))
	if bareTask.Status.State != a2aTaskStateCompleted {
		t.Fatalf("bare text part task = %+v, want completed", bareTask)
	}

	// 5. Mutating tools without confirm -> input-required (no DB mutation)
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
		if rec.Code != http.StatusOK {
			t.Fatalf("%s HTTP = %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		mTask := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec))
		if mTask.Status.State != a2aTaskStateInputRequired {
			t.Fatalf("%s state = %q (want input-required): %+v", tc.name, mTask.Status.State, mTask)
		}
		if mTask.Metadata["requires_confirm"] != true {
			t.Fatalf("%s expected requires_confirm:true in metadata: %+v", tc.name, mTask.Metadata)
		}
	}

	// Verify unconfirmed uta_ideas_add did NOT write to DB
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":15,"method":"message/send","params":{"tool":"uta_ideas_list","arguments":{}}}`, "")
	if strings.Contains(rec.Body.String(), "blocked-a2a-idea") {
		t.Fatalf("unconfirmed uta_ideas_add mutated DB: %s", rec.Body.String())
	}

	// 6. Confirmed mutating uta_ideas_add -> completed and persisted
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":16,"method":"message/send","params":{"tool":"uta_ideas_add","arguments":{"title":"confirmed-a2a-idea"},"confirm":true}}`, "")
	addTask := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, rec))
	if addTask.Status.State != a2aTaskStateCompleted {
		t.Fatalf("confirmed uta_ideas_add = %+v, want completed", addTask)
	}
	if !strings.Contains(rec.Body.String(), "confirmed-a2a-idea") {
		t.Fatalf("expected confirmed-a2a-idea in response: %s", rec.Body.String())
	}

	// 7. Missing / unknown tool -> -32602
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":20,"method":"message/send","params":{}}`,
		`{"jsonrpc":"2.0","id":21,"method":"message/send","params":{"tool":"uta_no_such_tool"}}`,
		`{"jsonrpc":"2.0","id":22,"method":"message/send","params":{"tool":"uta_providers_list","arguments":[1,2]}}`,
	} {
		rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc", body, "")
		errResp := decodeA2ARPCResponse(t, rec)
		if errResp.Error == nil || errResp.Error.Code != a2aCodeInvalidParams {
			t.Fatalf("body %s -> expected -32602, got %+v", body, errResp)
		}
	}
}

func TestWebA2A_TasksGet(t *testing.T) {
	app, _ := newTestWebApp(t)
	secret := webTestRedactionFixtureToken()
	now := time.Now().UTC()
	sessionID := "dddd1111-2222-3333-4444-555555555555"

	if err := app.Store.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "durable goal " + secret,
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	recMgr := trajectory.NewRecorder(app.Store)
	recMgr.PersistSync(trajectory.Event{
		SessionID: sessionID,
		Seq:       1,
		Ts:        now,
		Kind:      trajectory.GoalReceived,
		Payload:   []byte(`{"msg":"ok"}`),
	})

	var errBuf strings.Builder
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "")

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
	if gotSess.ID != sessionID || gotSess.Status.State != a2aTaskStateCompleted {
		t.Fatalf("unexpected durable task: %+v", gotSess)
	}
	if gotSess.Metadata["source"] != "store.session" {
		t.Fatalf("expected source=store.session, got %+v", gotSess.Metadata)
	}
	if gotSess.Metadata["ledger_status"] != string(ledger.StatusVerified) {
		t.Fatalf("expected ledger_status=%s, got %+v", ledger.StatusVerified, gotSess.Metadata)
	}

	// 3. Unknown task/session -> -32001
	missRec := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":4,"method":"tasks/get","params":{"id":"no-such-task-or-session"}}`, "")
	missResp := decodeA2ARPCResponse(t, missRec)
	if missResp.Error == nil || missResp.Error.Code != a2aCodeTaskNotFound {
		t.Fatalf("expected -32001 for missing task, got %+v", missResp)
	}
}

func TestWebA2A_TasksCancel(t *testing.T) {
	app, _ := newTestWebApp(t)
	tasks := newA2ATaskRegistry(8)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/a2a/rpc", func(w http.ResponseWriter, r *http.Request) {
		handleWebA2ARPC(w, r, app, nil, tasks)
	})
	handler := wrapWebMiddleware("", mux)

	// 1. Cancel running in-memory task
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

	// 2. Canceling terminal task -> -32002
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":2,"method":"tasks/cancel","params":{"id":"run-123"}}`, "")
	termResp := decodeA2ARPCResponse(t, rec)
	if termResp.Error == nil || termResp.Error.Code != a2aCodeTaskNotCancelable {
		t.Fatalf("expected -32002 for terminal task cancel, got %+v", termResp)
	}

	// 3. Canceling unknown task -> -32001
	rec = doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":3,"method":"tasks/cancel","params":{"id":"missing-task"}}`, "")
	missResp := decodeA2ARPCResponse(t, rec)
	if missResp.Error == nil || missResp.Error.Code != a2aCodeTaskNotFound {
		t.Fatalf("expected -32001 for unknown task cancel, got %+v", missResp)
	}
}

func TestWebA2A_ProtocolAndSecurityGuards(t *testing.T) {
	app, _ := newTestWebApp(t)
	var errBuf strings.Builder
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "tok-xyz")

	// 1. Missing bearer token -> 401
	rec := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":1,"method":"unknown/op"}`, "")
	if rec.Code != http.StatusUnauthorized {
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

	// 2. Unknown method -> -32601
	rec = authPost(`{"jsonrpc":"2.0","id":1,"method":"does/not/exist"}`, "", "127.0.0.1:8080")
	if rec.Code != http.StatusOK {
		t.Fatalf("unknown method HTTP = %d: %s", rec.Code, rec.Body.String())
	}
	errResp := decodeA2ARPCResponse(t, rec)
	if errResp.Error == nil || errResp.Error.Code != a2aCodeMethodNotFound {
		t.Fatalf("expected -32601, got %+v", errResp)
	}

	// 3. Invalid jsonrpc version -> -32600
	rec = authPost(`{"jsonrpc":"1.0","id":2,"method":"tasks/get","params":{"id":"x"}}`, "", "127.0.0.1:8080")
	errResp = decodeA2ARPCResponse(t, rec)
	if errResp.Error == nil || errResp.Error.Code != a2aCodeInvalidRequest {
		t.Fatalf("expected -32600, got %+v", errResp)
	}

	// 4. Malformed JSON -> -32700
	rec = authPost(`{not json`, "", "127.0.0.1:8080")
	errResp = decodeA2ARPCResponse(t, rec)
	if errResp.Error == nil || errResp.Error.Code != a2aCodeParseError {
		t.Fatalf("expected -32700, got %+v", errResp)
	}

	// 5. CSRF cross-origin -> 403
	rec = authPost(`{"jsonrpc":"2.0","id":3,"method":"does/not/exist"}`, "https://evil.example", "127.0.0.1:8080")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin RPC = %d (want 403): %s", rec.Code, rec.Body.String())
	}

	// 6. DNS rebinding Host -> 403
	rec = authPost(`{"jsonrpc":"2.0","id":4,"method":"does/not/exist"}`, "", "evil.example:8080")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evil host RPC = %d (want 403): %s", rec.Code, rec.Body.String())
	}
}

func TestWebA2A_TaskRegistryBounded(t *testing.T) {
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
