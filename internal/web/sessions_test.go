package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func TestLedgerCache(t *testing.T) {
	deps, _ := newTestDeps(t)
	st := deps.Store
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

	cache := NewLedgerCache()
	if _, err := buildSessionRowsCached(st, 20, cache); err != nil {
		t.Fatalf("first cached call: %v", err)
	}
	if _, err := buildSessionRowsCached(st, 20, cache); err != nil {
		t.Fatalf("second cached call: %v", err)
	}
	if cache.Misses() != 1 || cache.Hits() != 1 {
		t.Errorf("expected misses=1 hits=1, got misses=%d hits=%d", cache.Misses(), cache.Hits())
	}

	// Appending an event changes (event_count, last_id) -> cache miss.
	rec.PersistSync(trajectory.Event{
		SessionID: sid,
		Seq:       rec.AllocSeq(sid),
		Ts:        time.Now(),
		Kind:      trajectory.PlanProposed,
		Payload:   json.RawMessage(`{}`),
	})
	if _, err := buildSessionRowsCached(st, 20, cache); err != nil {
		t.Fatalf("third cached call: %v", err)
	}
	if cache.Misses() != 2 || cache.Hits() != 1 {
		t.Errorf("after append expected misses=2 hits=1, got misses=%d hits=%d", cache.Misses(), cache.Hits())
	}

	// Explicit invalidate forces fresh verify.
	cache.Invalidate(sid)
	if _, err := buildSessionRowsCached(st, 20, cache); err != nil {
		t.Fatalf("fourth cached call: %v", err)
	}
	if cache.Misses() != 3 {
		t.Errorf("after invalidate expected misses=3, got misses=%d", cache.Misses())
	}
}

func TestLedgerCache_LRUCap(t *testing.T) {
	deps, _ := newTestDeps(t)
	st := deps.Store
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

	cache := NewLedgerCacheWithLimit(3)
	for i := 0; i < 3; i++ {
		if _, err := cache.Verify(st, sids[i]); err != nil {
			t.Fatalf("verify %d: %v", i, err)
		}
	}
	// Touch sids[0] so sids[1] becomes LRU.
	if _, err := cache.Verify(st, sids[0]); err != nil {
		t.Fatalf("re-verify 0: %v", err)
	}
	// Insert sids[3] and sids[4] -> evicts sids[1] and sids[2], keeping {sids[0], sids[3], sids[4]}.
	for i := 3; i < 5; i++ {
		if _, err := cache.Verify(st, sids[i]); err != nil {
			t.Fatalf("verify %d: %v", i, err)
		}
	}
	if got := cache.Size(); got != 3 {
		t.Fatalf("cache size = %d, want 3", got)
	}
	hitsBefore := cache.Hits()
	if _, err := cache.Verify(st, sids[0]); err != nil {
		t.Fatalf("verify sids[0] after evictions: %v", err)
	}
	if cache.Hits() != hitsBefore+1 {
		t.Errorf("expected sids[0] to remain hot in LRU cache")
	}
	missesBefore := cache.Misses()
	if _, err := cache.Verify(st, sids[1]); err != nil {
		t.Fatalf("verify evicted sids[1]: %v", err)
	}
	if cache.Misses() != missesBefore+1 {
		t.Errorf("expected evicted sids[1] to miss LRU cache")
	}
}

func TestSessions_ListWaterfallGraphVerifyAndCheckpoints(t *testing.T) {
	deps, _ := newTestDeps(t)
	st := deps.Store
	secret := webTestRedactionFixtureToken()
	sid := "33333333-3333-3333-3333-444444444444"
	now := time.Now()
	endTs := now.Add(250 * time.Millisecond)

	if err := st.CreateSession(store.Session{
		ID:        sid,
		Goal:      "dag session with " + secret,
		Worker:    "claude",
		Status:    "completed",
		ModeName:  "dev",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	_ = st.CreateSubtask(store.Subtask{ID: "node-1", SessionID: sid, Ord: 0, SpecID: "s1", Title: "plan", Worker: "claude", Status: "completed"})
	_ = st.UpdateSubtask(store.Subtask{ID: "node-1", Status: "completed", StartedAt: &now, CompletedAt: &endTs, ResultText: "plan ok", MetaJSON: `{"tokens_in":120,"tokens_out":80,"usd_cents":5}`})
	_ = st.CreateSubtask(store.Subtask{ID: "node-2", SessionID: sid, Ord: 1, SpecID: "s2", Title: "build", Worker: "claude", Status: "completed"})
	rec := trajectory.NewRecorder(st)
	rec.PersistSync(trajectory.Event{
		SessionID: sid,
		SubtaskID: "node-1",
		Seq:       rec.AllocSeq(sid),
		Ts:        now.Add(50 * time.Millisecond),
		Kind:      trajectory.PlanProposed,
		Payload:   json.RawMessage(fmt.Sprintf(`{"secret":%q,"subtasks":[{"id":"s1"},{"id":"s2","needs":["s1"]}]}`, secret)),
	})
	if _, err := st.InsertFileCheckpoint(store.FileCheckpoint{
		SessionID: sid,
		SubtaskID: "node-1",
		Tool:      "write_file",
		Path:      "config.env",
		Workdir:   "/repo/" + secret,
		Existed:   true,
		BeforeRef: "blob-123",
	}); err != nil {
		t.Fatalf("insert checkpoint: %v", err)
	}

	srv := NewServer(deps)
	handler := srv.Handler()
	_, _ = buildSessionRowsCached(st, 20, srv.LedgerCache())

	// 1. /api/sessions redaction + verified badge
	rs := doWebReq(t, handler, http.MethodGet, "/api/sessions", "", "")
	if rs.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions = %d: %s", rs.Code, rs.Body.String())
	}
	if strings.Contains(rs.Body.String(), secret) || strings.Contains(rs.Body.String(), "api03-") {
		t.Errorf("/api/sessions leaked unredacted secret")
	}
	var sessRows []SessionRow
	if err := json.Unmarshal(rs.Body.Bytes(), &sessRows); err != nil {
		t.Fatalf("decode /api/sessions: %v", err)
	}
	if len(sessRows) != 1 || sessRows[0].LedgerStatus != "verified" || sessRows[0].LedgerEvents != 1 {
		t.Errorf("unexpected /api/sessions ledger status: %+v", sessRows)
	}

	// 2. /api/sessions/waterfall redaction + spans + ledger
	rwf := doWebReq(t, handler, http.MethodGet, "/api/sessions/waterfall?session=33333333", "", "")
	if rwf.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions/waterfall = %d: %s", rwf.Code, rwf.Body.String())
	}
	if strings.Contains(rwf.Body.String(), secret) {
		t.Errorf("/api/sessions/waterfall leaked secret")
	}
	var wfBody struct {
		Spans  []WaterfallSpan `json:"spans"`
		Ledger struct {
			Status string `json:"status"`
		} `json:"ledger"`
	}
	if err := json.Unmarshal(rwf.Body.Bytes(), &wfBody); err != nil {
		t.Fatalf("decode waterfall: %v", err)
	}
	if len(wfBody.Spans) != 2 || wfBody.Spans[0].SpecID != "s1" || wfBody.Ledger.Status != "verified" {
		t.Errorf("unexpected waterfall payload: %+v", wfBody)
	}

	// 3. /api/ledger/verify validation + verified
	if r := doWebReq(t, handler, http.MethodGet, "/api/ledger/verify", "", ""); r.Code != http.StatusBadRequest {
		t.Errorf("missing session status = %d, want 400", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodGet, "/api/ledger/verify?session=deadbeef", "", ""); r.Code != http.StatusNotFound {
		t.Errorf("unknown session status = %d, want 404", r.Code)
	}
	rv := doWebReq(t, handler, http.MethodGet, "/api/ledger/verify?session=33333333", "", "")
	if rv.Code != http.StatusOK {
		t.Fatalf("GET /api/ledger/verify = %d: %s", rv.Code, rv.Body.String())
	}
	var rep ledger.Report
	if err := json.Unmarshal(rv.Body.Bytes(), &rep); err != nil {
		t.Fatalf("decode ledger report: %v", err)
	}
	if rep.Status != ledger.StatusVerified || rep.Events != 1 {
		t.Errorf("unexpected ledger report: %+v", rep)
	}

	// 4. /api/sessions/graph
	rg := doWebReq(t, handler, http.MethodGet, "/api/sessions/graph?session=33333333", "", "")
	if rg.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions/graph = %d: %s", rg.Code, rg.Body.String())
	}
	var graph struct {
		SessionID string      `json:"session_id"`
		Nodes     []GraphNode `json:"nodes"`
		Edges     []GraphEdge `json:"edges"`
	}
	if err := json.Unmarshal(rg.Body.Bytes(), &graph); err != nil {
		t.Fatalf("decode graph: %v", err)
	}
	if graph.SessionID != sid || len(graph.Nodes) != 2 || len(graph.Edges) != 1 {
		t.Errorf("unexpected graph: %+v", graph)
	}
	if len(graph.Edges) == 1 && (graph.Edges[0].From != "node-1" || graph.Edges[0].To != "node-2") {
		t.Errorf("unexpected edge: %+v", graph.Edges[0])
	}

	// 5. /api/sessions/{id}/checkpoints + redaction + 404
	cpRec := doWebReq(t, handler, http.MethodGet, "/api/sessions/"+sid+"/checkpoints", "", "")
	if cpRec.Code != http.StatusOK {
		t.Fatalf("GET checkpoints = %d: %s", cpRec.Code, cpRec.Body.String())
	}
	if strings.Contains(cpRec.Body.String(), secret) {
		t.Fatalf("checkpoints response leaked secret")
	}
	var cpResp struct {
		SessionID   string          `json:"session_id"`
		Checkpoints []CheckpointRow `json:"checkpoints"`
	}
	if err := json.Unmarshal(cpRec.Body.Bytes(), &cpResp); err != nil {
		t.Fatalf("decode checkpoints: %v", err)
	}
	if cpResp.SessionID != sid || len(cpResp.Checkpoints) != 1 || cpResp.Checkpoints[0].Path != "config.env" {
		t.Fatalf("unexpected checkpoints response: %+v", cpResp)
	}
	if miss := doWebReq(t, handler, http.MethodGet, "/api/sessions/does-not-exist/checkpoints", "", ""); miss.Code != http.StatusNotFound {
		t.Fatalf("missing session checkpoints = %d, want 404", miss.Code)
	}

	// 6. Tamper payload and confirm /api/ledger/verify reports broken problems.
	_, _ = st.DB.Exec(`UPDATE trajectory_events SET payload_json = '{"tampered":true}' WHERE session_id = ?`, sid)
	rvBad := doWebReq(t, handler, http.MethodGet, "/api/ledger/verify?session=33333333", "", "")
	var repBad ledger.Report
	if err := json.Unmarshal(rvBad.Body.Bytes(), &repBad); err != nil {
		t.Fatalf("decode tampered ledger report: %v", err)
	}
	if repBad.Status != ledger.StatusBroken || len(repBad.Problems) == 0 {
		t.Errorf("expected broken ledger report with problems, got %+v", repBad)
	}
}

func TestSessionSteer_EndpointAndSecurity(t *testing.T) {
	deps, _ := newTestDeps(t)
	st := deps.Store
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
	const token = "steer-secret-tok"
	deps.Context = ctx
	deps.Token = token
	handler := NewHandler(deps)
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

	// 4. Wrong method -> 405; oversize -> 413; traversal/empty -> 400; missing -> 404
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

	wb := whiteboard.New(st.DB)
	noteEntry, ok, err := wb.Get(engine.LiveSteerNotesKey(sid))
	if err != nil || !ok || !strings.Contains(noteEntry.ValueJSON, "prefer table-driven tests and Redis") {
		t.Errorf("whiteboard steer note not persisted: entry=%+v ok=%v err=%v", noteEntry, ok, err)
	}
	pauseEntry, ok, err := wb.Get(engine.LiveSteerPauseKey(sid))
	if err != nil || !ok || !strings.Contains(pauseEntry.ValueJSON, `"pause_after_wave":true`) {
		t.Errorf("whiteboard steer pause not persisted: entry=%+v ok=%v err=%v", pauseEntry, ok, err)
	}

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

func TestPlanSessionFork_TransitiveNeedsAndDryRun(t *testing.T) {
	deps, _ := newTestDeps(t)
	st := deps.Store
	blobs := deps.Blobs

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

	allPlan, code, err := planSessionFork(st, blobs, sid, "", "")
	if err != nil || code != http.StatusOK {
		t.Fatalf("planSessionFork all: code=%d err=%v", code, err)
	}
	if len(allPlan.PriorOutcomes) != 3 || len(allPlan.RerunSpecs) != 2 {
		t.Errorf("dependency closure failed: preserved=%d rerun=%d (want 3, 2)", len(allPlan.PriorOutcomes), len(allPlan.RerunSpecs))
	}

	goalPlan, code, err := planSessionFork(st, blobs, sid, "s3", "switch to Redis")
	if err != nil || code != http.StatusOK {
		t.Fatalf("planSessionFork revised goal: code=%d err=%v", code, err)
	}
	if !goalPlan.GoalChanged || goalPlan.EffectiveGoal != "switch to Redis" || len(goalPlan.RerunSpecs) != 0 {
		t.Errorf("revised goal plan = %+v", goalPlan)
	}

	handler := NewHandler(deps)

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
	if countTotalSessions(st) != 1 {
		t.Errorf("dry_run mutated sessions table: count=%d, want 1", countTotalSessions(st))
	}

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

func TestFork_StaticAndLiveExecution(t *testing.T) {
	deps, _ := newTestDeps(t)
	st := deps.Store
	blobs := deps.Blobs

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
	deps.Registry = reg

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deps.Context = ctx
	handler := NewHandler(deps)

	// CSRF, traversal, and cross-port guards.
	if r := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork", `{"session_id":"aaaaaaaa"}`, "https://evil.example.com"); r.Code != http.StatusForbidden {
		t.Errorf("fork csrf status = %d, want 403", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork", `{"session_id":"../bad"}`, ""); r.Code != http.StatusBadRequest {
		t.Errorf("fork traversal status = %d, want 400", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork", `{"session_id":"aaaaaaaa"}`, "http://127.0.0.1:9999"); r.Code != http.StatusForbidden {
		t.Errorf("fork cross-port status = %d, want 403", r.Code)
	}

	// Deterministic static fork (execute:false) with hash-chained ledger + Surface=web.
	staticRec := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork",
		`{"session_id":"aaaaaaaa","subtask_id":"s1","goal":"forked deploy follow-up","execute":false}`, "http://127.0.0.1:8080")
	if staticRec.Code != http.StatusOK {
		t.Fatalf("static fork status = %d, want 200: %s", staticRec.Code, staticRec.Body.String())
	}
	var staticBody struct {
		OK                bool   `json:"ok"`
		SessionID         string `json:"session_id"`
		RecoveredSubtasks int    `json:"recovered_subtasks"`
		Status            string `json:"status"`
		ResumeCmd         string `json:"resume_cmd"`
	}
	if err := json.Unmarshal(staticRec.Body.Bytes(), &staticBody); err != nil {
		t.Fatalf("decode static fork: %v", err)
	}
	if !staticBody.OK || staticBody.SessionID == "" || staticBody.RecoveredSubtasks != 1 || staticBody.Status != "pending" || !strings.Contains(staticBody.ResumeCmd, "uta run --resume-session") {
		t.Errorf("unexpected static fork body: %+v", staticBody)
	}
	if rep, verr := verifyStoredSession(st, staticBody.SessionID, ""); verr != nil || string(rep.Status) != "verified" {
		t.Errorf("static forked session ledger verify = %+v, err=%v", rep, verr)
	}
	if led, lerr := st.LedgerSession(staticBody.SessionID); lerr != nil || led.Surface != principal.SurfaceWeb {
		t.Errorf("static forked session surface = %q (err=%v), want %q", led.Surface, lerr, principal.SurfaceWeb)
	}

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

	// Fork with a revised goal triggers fresh planning via forkApprovePlanHook.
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
