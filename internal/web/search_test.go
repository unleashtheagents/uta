package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestSearch_EmptyQueryLimitClampingAndSecurity(t *testing.T) {
	deps, _ := newTestDeps(t)
	deps.Token = "search-tok-123"
	now := time.Now()
	for i := 0; i < 4; i++ {
		_ = deps.Store.CreateSession(store.Session{
			ID:        fmt.Sprintf("aaaa000%d-1111-2222-3333-444444444444", i),
			Goal:      fmt.Sprintf("deploy cluster alpha-%d", i),
			Worker:    "claude",
			Status:    "completed",
			ModeName:  "dev",
			CreatedAt: now.Add(time.Duration(i) * time.Second),
		})
	}
	handler := NewHandler(deps)

	// Host rebinding -> 403.
	badHostReq := httptest.NewRequest(http.MethodGet, "http://evil.example/api/search?q=alpha", nil)
	badHostReq.Host = "evil.example"
	badHostReq.Header.Set("Authorization", "Bearer search-tok-123")
	badHostRec := httptest.NewRecorder()
	handler.ServeHTTP(badHostRec, badHostReq)
	if badHostRec.Code != http.StatusForbidden {
		t.Fatalf("evil host /api/search = %d, want 403", badHostRec.Code)
	}

	// Missing Bearer token -> 401.
	if rec := doWebReq(t, handler, http.MethodGet, "/api/search?q=alpha", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token /api/search = %d, want 401", rec.Code)
	}

	doAuthGet := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+target, nil)
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Authorization", "Bearer search-tok-123")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Empty q returns clean empty groups with total 0.
	emptyRec := doAuthGet("/api/search?q=%20%20")
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("empty q status = %d: %s", emptyRec.Code, emptyRec.Body.String())
	}
	var emptyResp SearchResponse
	if err := json.Unmarshal(emptyRec.Body.Bytes(), &emptyResp); err != nil {
		t.Fatalf("decode empty search: %v", err)
	}
	if emptyResp.Query != "" || emptyResp.Total != 0 {
		t.Errorf("unexpected empty search envelope: %+v", emptyResp)
	}
	if emptyResp.Groups.Sessions == nil || emptyResp.Groups.Memory == nil || emptyResp.Groups.Events == nil || emptyResp.Groups.Ideas == nil || emptyResp.Groups.Worktrees == nil {
		t.Errorf("expected all empty group slices to be non-nil JSON arrays, got %+v", emptyResp.Groups)
	}

	// Query too long -> 400.
	longRec := doAuthGet("/api/search?q=" + strings.Repeat("a", maxSearchQueryBytes+1))
	if longRec.Code != http.StatusBadRequest {
		t.Errorf("overlong query = %d, want 400", longRec.Code)
	}

	// Limit clamping: limit=0 clamps to 1, limit=2 returns 2, limit=999 clamps cleanly to 50.
	if rec := doAuthGet("/api/search?q=alpha&limit=0"); rec.Code != http.StatusOK {
		t.Fatalf("limit=0 status = %d", rec.Code)
	} else {
		var r SearchResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &r)
		if len(r.Groups.Sessions) != 1 {
			t.Errorf("limit=0 sessions len = %d, want 1", len(r.Groups.Sessions))
		}
	}
	if rec := doAuthGet("/api/search?q=alpha&limit=2"); rec.Code != http.StatusOK {
		t.Fatalf("limit=2 status = %d", rec.Code)
	} else {
		var r SearchResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &r)
		if len(r.Groups.Sessions) != 2 || r.Total != 2 {
			t.Errorf("limit=2 got sessions=%d total=%d, want 2/2", len(r.Groups.Sessions), r.Total)
		}
	}
	if rec := doAuthGet("/api/search?q=alpha&limit=999"); rec.Code != http.StatusOK {
		t.Fatalf("limit=999 status = %d", rec.Code)
	} else {
		var r SearchResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &r)
		if len(r.Groups.Sessions) != 4 {
			t.Errorf("limit=999 sessions len = %d, want 4", len(r.Groups.Sessions))
		}
	}
}

func TestSearch_AllCategoriesAndRedaction(t *testing.T) {
	secret := webTestRedactionFixtureToken()
	mainDir, _ := initTempGitRepoWithWorktree(t, "clean-wt")

	deps, _ := newTestDeps(t)
	deps.ProjectRoot = mainDir
	deps.Workdir = mainDir
	st := deps.Store
	now := time.Now().UTC()

	// 1. Sessions (goal + secret, prefix match).
	sessID := "beef1234-1111-2222-3333-444444444444"
	if err := st.CreateSession(store.Session{
		ID:        sessID,
		Goal:      "Refactor feat/p2 auth middleware using " + secret,
		Worker:    "claude",
		Status:    "failed",
		ModeName:  "security",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// 2. Active bi-temporal memory fact + superseded historical fact (must be excluded).
	mem := memory.New(st.DB)
	activeFactID, err := mem.Write(memory.Fact{
		SourceMode: "security",
		Kind:       "decision",
		Body:       "Always rotate feat/p2 tokens instead of hardcoding " + secret,
		Tags:       []string{"auth", "feat-p2"},
		CreatedAt:  now,
		ValidFrom:  now,
	})
	if err != nil {
		t.Fatalf("write active fact: %v", err)
	}
	oldFactID, err := mem.Write(memory.Fact{
		SourceMode: "security",
		Kind:       "note",
		Body:       "Deprecated feat/p2 legacy note should never appear",
		Tags:       []string{"legacy"},
		CreatedAt:  now.Add(-time.Hour),
		ValidFrom:  now.Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("write old fact: %v", err)
	}
	if err := mem.Forget(oldFactID); err != nil {
		t.Fatalf("forget old fact: %v", err)
	}

	// 3. Trajectory events (tool error, sentinel alert, run_failed) with secret.
	rec := trajectory.NewRecorder(st)
	rec.PersistSync(trajectory.Event{
		SessionID: sessID,
		Seq:       1,
		Ts:        now,
		Kind:      trajectory.SubtaskToolCall,
		Payload:   json.RawMessage(fmt.Sprintf(`{"tool":"bash","command":"git status feat/p2 token=%s"}`, secret)),
	})
	rec.PersistSync(trajectory.Event{
		SessionID: sessID,
		Seq:       2,
		Ts:        now.Add(time.Second),
		Kind:      trajectory.SentinelAlert,
		Payload:   json.RawMessage(fmt.Sprintf(`{"rule":"secret_leak","severity":"high","message":"Detected feat/p2 key %s"}`, secret)),
	})
	rec.PersistSync(trajectory.Event{
		SessionID: sessID,
		Seq:       3,
		Ts:        now.Add(2 * time.Second),
		Kind:      trajectory.RunFailed,
		Payload:   json.RawMessage(`{"error":"feat/p2 verification failed"}`),
	})

	// 4. Improvement ideas backlog with mode tag + secret.
	board := improve.NewBoard(st)
	if err := board.Insert(&improve.Idea{
		Title:    "Harden feat/p2 diff parser",
		Body:     "Scrub credential " + secret + " from diff previews",
		Severity: "high",
		Tags:     []string{"mode:dev", "security"},
	}); err != nil {
		t.Fatalf("insert idea: %v", err)
	}

	// 5. Worktrees already has branch "feat/p2" from initTempGitRepoWithWorktree!
	handler := NewHandler(deps)

	res := doWebReq(t, handler, http.MethodGet, "/api/search?q=feat/p2&limit=20", "", "")
	if res.Code != http.StatusOK {
		t.Fatalf("GET /api/search?q=feat/p2 = %d: %s", res.Code, res.Body.String())
	}

	rawBody := res.Body.String()
	if strings.Contains(rawBody, secret) || strings.Contains(rawBody, "api03-") {
		t.Fatalf("/api/search leaked unredacted secret:\n%s", rawBody)
	}
	if strings.Contains(rawBody, "Deprecated feat/p2 legacy note") {
		t.Fatalf("/api/search returned forgotten historical memory fact:\n%s", rawBody)
	}

	var parsed SearchResponse
	if err := json.Unmarshal(res.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode search response: %v", err)
	}
	if parsed.Query != "feat/p2" {
		t.Errorf("query = %q, want feat/p2", parsed.Query)
	}
	if len(parsed.Groups.Sessions) != 1 || parsed.Groups.Sessions[0].ID != sessID || parsed.Groups.Sessions[0].ModeName != "security" {
		t.Errorf("unexpected sessions hits: %+v", parsed.Groups.Sessions)
	}
	if len(parsed.Groups.Memory) != 1 || parsed.Groups.Memory[0].ID != activeFactID || !strings.Contains(parsed.Groups.Memory[0].Body, "[REDACTED:") {
		t.Errorf("unexpected memory hits: %+v", parsed.Groups.Memory)
	}
	if len(parsed.Groups.Events) != 3 {
		t.Errorf("expected 3 event hits (tool_call, sentinel_alert, run_failed), got %d: %+v", len(parsed.Groups.Events), parsed.Groups.Events)
	}
	if len(parsed.Groups.Ideas) != 1 || parsed.Groups.Ideas[0].Mode != "dev" || !strings.Contains(parsed.Groups.Ideas[0].Title, "feat/p2") {
		t.Errorf("unexpected ideas hits: %+v", parsed.Groups.Ideas)
	}
	if len(parsed.Groups.Worktrees) != 1 || parsed.Groups.Worktrees[0].Branch != "feat/p2" || !parsed.Groups.Worktrees[0].Dirty {
		t.Errorf("unexpected worktrees hits: %+v", parsed.Groups.Worktrees)
	}
	wantTotal := len(parsed.Groups.Sessions) + len(parsed.Groups.Memory) + len(parsed.Groups.Events) + len(parsed.Groups.Ideas) + len(parsed.Groups.Worktrees)
	if parsed.Total != wantTotal || parsed.Total != 7 {
		t.Errorf("total = %d, want %d (7)", parsed.Total, wantTotal)
	}

	// Session ID prefix match works cleanly.
	prefRes := doWebReq(t, handler, http.MethodGet, "/api/search?q=beef1234", "", "")
	if prefRes.Code != http.StatusOK {
		t.Fatalf("prefix search = %d", prefRes.Code)
	}
	var prefParsed SearchResponse
	_ = json.Unmarshal(prefRes.Body.Bytes(), &prefParsed)
	if len(prefParsed.Groups.Sessions) != 1 || prefParsed.Groups.Sessions[0].ID != sessID {
		t.Errorf("session id prefix search = %+v, want %s", prefParsed.Groups.Sessions, sessID)
	}

	// SQLite LIKE wildcards (% and _) must be escaped, not act as match-all.
	wildRes := doWebReq(t, handler, http.MethodGet, "/api/search?q=%25", "", "")
	if wildRes.Code != http.StatusOK {
		t.Fatalf("wildcard search = %d", wildRes.Code)
	}
	var wildParsed SearchResponse
	_ = json.Unmarshal(wildRes.Body.Bytes(), &wildParsed)
	if wildParsed.Total != 0 {
		t.Errorf("literal '%%' query should not match unrelated rows, got total=%d: %+v", wildParsed.Total, wildParsed.Groups)
	}

	// Nil store degrades cleanly without panicking.
	nilStoreDeps := deps
	nilStoreDeps.Store = nil
	nilHandler := NewHandler(nilStoreDeps)
	nilRes := doWebReq(t, nilHandler, http.MethodGet, "/api/search?q=feat/p2", "", "")
	if nilRes.Code != http.StatusOK {
		t.Fatalf("nil-store search = %d: %s", nilRes.Code, nilRes.Body.String())
	}
	var nilParsed SearchResponse
	_ = json.Unmarshal(nilRes.Body.Bytes(), &nilParsed)
	if len(nilParsed.Groups.Worktrees) != 1 || len(nilParsed.Groups.Sessions) != 0 {
		t.Errorf("nil-store search unexpected groups: %+v", nilParsed.Groups)
	}
}
