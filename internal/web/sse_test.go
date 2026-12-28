package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestSSEStream_SnapshotHITLTrajectoryAndTamperBadge(t *testing.T) {
	deps, tmp := newTestDeps(t)
	st := deps.Store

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
	deps.Context = ctx
	srv := NewServer(deps)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	sseCtx, sseCancel := context.WithTimeout(ctx, 4*time.Second)
	defer sseCancel()

	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/events/stream", nil)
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
	srv.Hub().Notify()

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
	respSess, err := http.Get(ts.URL + "/api/sessions")
	if err != nil {
		t.Fatalf("GET /api/sessions after tamper: %v", err)
	}
	defer respSess.Body.Close()
	var rows []SessionRow
	if err := json.NewDecoder(respSess.Body).Decode(&rows); err != nil {
		t.Fatalf("decode /api/sessions after tamper: %v", err)
	}
	var found *SessionRow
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

func TestAGUIStream_EventMapping(t *testing.T) {
	deps, _ := newTestDeps(t)
	sid := "77777777-1111-2222-3333-444444444444"
	secret := webTestRedactionFixtureToken()
	_ = deps.Store.CreateSession(store.Session{
		ID:        sid,
		Goal:      "ag-ui test",
		Worker:    "nebius",
		Status:    "completed",
		CreatedAt: time.Now(),
	})

	rec := trajectory.NewRecorder(deps.Store)
	events := []struct {
		kind    trajectory.Kind
		payload string
	}{
		{trajectory.GoalReceived, `{"goal":"ship it","worker":"nebius"}`},
		{trajectory.SubtaskToolCall, `{"tool_call_id":"tc-1","tool":"read_file"}`},
		{trajectory.SubtaskToolResult, `{"tool_call_id":"tc-1","tool":"read_file"}`},
		{trajectory.SubtaskAssistantText, `{"text":"hello ` + secret + `"}`},
		{trajectory.PlanProposed, `{"subtasks":[]}`},
		{trajectory.RunCompleted, `{"final_answer":"done"}`},
		{trajectory.RunFailed, `{"error":"boom"}`},
	}
	for i, e := range events {
		rec.PersistSync(trajectory.Event{
			SessionID: sid,
			SubtaskID: "sub-1",
			Seq:       int64(i + 1),
			Ts:        time.Now(),
			Kind:      e.kind,
			Payload:   json.RawMessage(e.payload),
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deps.Context = ctx
	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/ag-ui/stream?session="+sid+"&after_id=0", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/ag-ui/stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected stream response: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	wantTypes := []string{
		"RUN_STARTED",
		"TOOL_CALL_START",
		"TOOL_CALL_END",
		"TEXT_MESSAGE_CONTENT",
		"STATE_DELTA",
		"RUN_FINISHED",
		"RUN_ERROR",
	}
	gotTypes := []string{}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() && len(gotTypes) < len(wantTypes) {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		raw := strings.TrimPrefix(line, "data: ")
		if strings.Contains(raw, secret) {
			t.Fatalf("AG-UI stream leaked secret: %s", raw)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("invalid AG-UI JSON: %v (%s)", err, raw)
		}
		if typ, ok := env["type"].(string); ok {
			gotTypes = append(gotTypes, typ)
		}
	}
	cancel()

	if len(gotTypes) != len(wantTypes) {
		t.Fatalf("got %d AG-UI events %v, want %v", len(gotTypes), gotTypes, wantTypes)
	}
	for i := range wantTypes {
		if gotTypes[i] != wantTypes[i] {
			t.Errorf("event[%d].type = %q, want %q", i, gotTypes[i], wantTypes[i])
		}
	}
}
