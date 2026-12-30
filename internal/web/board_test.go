package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/store"
)

func TestBoard_AggregationAndAutomationQueueActions(t *testing.T) {
	mainDir, _ := initTempGitRepoWithWorktree(t, "board-wt")
	deps, tmp := newTestDeps(t)
	deps.ProjectRoot = mainDir
	deps.Workdir = mainDir

	now := time.Now().UTC()
	secret := webTestRedactionFixtureToken()

	// 1. Empty queue when file does not exist yet.
	handler := NewHandler(deps)
	emptyQ := doWebReq(t, handler, http.MethodGet, "/api/automations/queue", "", "")
	if emptyQ.Code != http.StatusOK {
		t.Fatalf("GET empty queue = %d: %s", emptyQ.Code, emptyQ.Body.String())
	}
	var emptyQResp struct {
		Items []QueueItem `json:"items"`
		Count int         `json:"count"`
	}
	if err := json.Unmarshal(emptyQ.Body.Bytes(), &emptyQResp); err != nil || emptyQResp.Count != 0 {
		t.Fatalf("unexpected empty queue response: %s", emptyQ.Body.String())
	}

	// 2. Seed <stateDir>/automations/queue.json matching Track 3 schema (including empty timestamp resilience).
	qf := QueueFile{
		UpdatedAt: now.Format(time.RFC3339),
		Items: []QueueItem{
			{
				ID:         "q-queued-1",
				Automation: "nightly-deps",
				Source:     "cron",
				SourceRef:  "0 2 * * *",
				Title:      "Bump Go deps",
				Goal:       "Update minor versions safely",
				Status:     "queued",
				CreatedAt:  now.Add(-30 * time.Minute).Format(time.RFC3339),
				UpdatedAt:  "",
			},
			{
				ID:           "q-review-1",
				Automation:   "issue-triage",
				Source:       "github_issue",
				SourceRef:    "#42",
				Title:        "Fix auth token leak " + secret,
				Goal:         "Scrub auth header in proxy",
				Status:       "review",
				WorktreeID:   "wt-aabbccddeeff",
				SessionID:    "sess-board-review-1",
				VerifyPassed: true,
				CostUSD:      0.14,
				CreatedAt:    now.Add(-10 * time.Minute).Format(time.RFC3339),
				UpdatedAt:    now.Add(-5 * time.Minute).Format(time.RFC3339),
			},
			{
				ID:         "q-failed-1",
				Automation: "ci-autofix",
				Source:     "webhook",
				Title:      "Retry flaky lint",
				Status:     "failed",
				Error:      "exit status 1",
				CreatedAt:  now.Add(-20 * time.Minute).Format(time.RFC3339),
				UpdatedAt:  now.Add(-15 * time.Minute).Format(time.RFC3339),
			},
		},
	}
	qPath := filepath.Join(tmp, "automations", "queue.json")
	if err := writeAutomationQueueFileAtomic(qPath, qf); err != nil {
		t.Fatalf("seed queue.json: %v", err)
	}

	// 3. Seed SQLite sessions (running, awaiting_signature, completed).
	for _, sess := range []store.Session{
		{ID: "sess-board-run-1", Goal: "Implement board view", Worker: "claude", Status: "running", CreatedAt: now.Add(-3 * time.Minute)},
		{ID: "sess-board-hitl-1", Goal: "Deploy to prod", Worker: "codex", Status: "awaiting_signature", CreatedAt: now.Add(-2 * time.Minute)},
		{ID: "sess-board-done-1", Goal: "Fix typo", Worker: "gemini", Status: "completed", CreatedAt: now.Add(-1 * time.Minute)},
	} {
		if err := deps.Store.CreateSession(sess); err != nil {
			t.Fatalf("CreateSession(%s): %v", sess.ID, err)
		}
	}

	// 4. Seed Best-of-N race (unpicked completed -> in_review; picked -> done).
	racesDir := filepath.Join(tmp, "races")
	if err := os.MkdirAll(racesDir, 0o755); err != nil {
		t.Fatalf("mkdir races: %v", err)
	}
	raceA, _ := json.Marshal(RaceRecord{
		ID:            "race-review-1",
		Goal:          "Optimize SQL query",
		Status:        "completed",
		RecommendedID: "cand-1",
		CreatedAt:     now.Add(-8 * time.Minute),
		Candidates:    []RaceCandidate{{ID: "cand-1", Worker: "claude", VerifyPassed: true}},
	})
	raceB, _ := json.Marshal(RaceRecord{
		ID:         "race-done-1",
		Goal:       "Add cache headers",
		Status:     "completed",
		PickedID:   "cand-2",
		CreatedAt:  now.Add(-40 * time.Minute),
		Candidates: []RaceCandidate{{ID: "cand-2", Worker: "codex", VerifyPassed: true}},
	})
	_ = os.WriteFile(filepath.Join(racesDir, "race-review-1.json"), raceA, 0o644)
	_ = os.WriteFile(filepath.Join(racesDir, "race-done-1.json"), raceB, 0o644)

	// 5. Seed backlog idea -> queued.
	if err := improve.NewBoard(deps.Store).Insert(&improve.Idea{
		Title:  "Add keyboard nav on Kanban",
		Status: "open",
		Tags:   []string{"mode:dev"},
	}); err != nil {
		t.Fatalf("insert idea: %v", err)
	}

	// 6. Verify GET /api/board aggregates all 5 sources into 4 columns + redacts secrets.
	boardRec := doWebReq(t, handler, http.MethodGet, "/api/board", "", "")
	if boardRec.Code != http.StatusOK {
		t.Fatalf("GET /api/board = %d: %s", boardRec.Code, boardRec.Body.String())
	}
	if strings.Contains(boardRec.Body.String(), secret) {
		t.Fatalf("GET /api/board leaked unredacted secret")
	}
	if strings.Contains(boardRec.Body.String(), "0001-01-01") {
		t.Errorf("GET /api/board serialized zero time.Time timestamp: %s", boardRec.Body.String())
	}
	var rawBoard struct {
		Columns map[string][]map[string]any `json:"columns"`
	}
	if err := json.Unmarshal(boardRec.Body.Bytes(), &rawBoard); err != nil {
		t.Fatalf("decode raw /api/board: %v", err)
	}
	foundWorktree := false
	for _, cards := range rawBoard.Columns {
		for _, c := range cards {
			if c["kind"] == "worktree" {
				foundWorktree = true
				if _, ok := c["created_at"]; ok {
					t.Errorf("worktree card unexpectedly included zero created_at: %+v", c)
				}
				if _, ok := c["updated_at"]; ok {
					t.Errorf("worktree card unexpectedly included zero updated_at: %+v", c)
				}
			}
		}
	}
	if !foundWorktree {
		t.Errorf("expected at least one worktree card in /api/board")
	}
	var boardResp struct {
		Columns    map[string][]BoardCard `json:"columns"`
		Counts     map[string]int         `json:"counts"`
		KindCounts map[string]int         `json:"kind_counts"`
	}
	if err := json.Unmarshal(boardRec.Body.Bytes(), &boardResp); err != nil {
		t.Fatalf("decode /api/board: %v", err)
	}

	for _, col := range []string{"queued", "in_progress", "in_review", "done"} {
		if len(boardResp.Columns[col]) == 0 {
			t.Errorf("expected non-empty column %q, got 0 cards (counts=%+v)", col, boardResp.Counts)
		}
	}
	if boardResp.KindCounts["queue"] != 3 ||
		boardResp.KindCounts["session"] != 3 ||
		boardResp.KindCounts["worktree"] != 1 ||
		boardResp.KindCounts["race"] != 2 ||
		boardResp.KindCounts["idea"] != 1 {
		t.Errorf("unexpected kind_counts: %+v", boardResp.KindCounts)
	}

	hasCard := func(col, id string) bool {
		for _, c := range boardResp.Columns[col] {
			if c.ID == id {
				return true
			}
		}
		return false
	}
	if !hasCard("queued", "q-queued-1") {
		t.Errorf("expected q-queued-1 in queued")
	}
	if !hasCard("in_progress", "sess-board-run-1") {
		t.Errorf("expected sess-board-run-1 in in_progress")
	}
	if !hasCard("in_review", "q-review-1") || !hasCard("in_review", "race-review-1") || !hasCard("in_review", "sess-board-hitl-1") {
		t.Errorf("expected review items in in_review: %+v", boardResp.Columns["in_review"])
	}
	if !hasCard("done", "q-failed-1") || !hasCard("done", "race-done-1") || !hasCard("done", "sess-board-done-1") {
		t.Errorf("expected terminal items in done: %+v", boardResp.Columns["done"])
	}

	// 7. GET /api/automations/queue?status=review filters cleanly.
	qFilt := doWebReq(t, handler, http.MethodGet, "/api/automations/queue?status=review", "", "")
	if qFilt.Code != http.StatusOK {
		t.Fatalf("GET queue?status=review = %d", qFilt.Code)
	}
	var qFiltResp struct {
		Items []QueueItem `json:"items"`
		Count int         `json:"count"`
	}
	_ = json.Unmarshal(qFilt.Body.Bytes(), &qFiltResp)
	if qFiltResp.Count != 1 || qFiltResp.Items[0].ID != "q-review-1" {
		t.Fatalf("unexpected filtered queue: %+v", qFiltResp)
	}

	// 8. POST /api/automations/queue/{id}/action transitions & atomic write checks.
	// Cross-origin CSRF blocked -> 403.
	csrfAct := doWebReq(t, handler, http.MethodPost, "/api/automations/queue/q-review-1/action", `{"action":"dismiss"}`, "https://evil.example")
	if csrfAct.Code != http.StatusForbidden {
		t.Fatalf("cross-origin queue action = %d, want 403", csrfAct.Code)
	}
	// Invalid action -> 400.
	badAct := doWebReq(t, handler, http.MethodPost, "/api/automations/queue/q-review-1/action", `{"action":"nuke"}`, "")
	if badAct.Code != http.StatusBadRequest {
		t.Fatalf("invalid queue action = %d, want 400", badAct.Code)
	}
	// Unknown item -> 404.
	missingAct := doWebReq(t, handler, http.MethodPost, "/api/automations/queue/does-not-exist/action", `{"action":"dismiss"}`, "")
	if missingAct.Code != http.StatusNotFound {
		t.Fatalf("unknown queue item = %d, want 404", missingAct.Code)
	}

	// mark_merged on q-review-1.
	mergeAct := doWebReq(t, handler, http.MethodPost, "/api/automations/queue/q-review-1/action", `{"action":"mark_merged"}`, "")
	if mergeAct.Code != http.StatusOK {
		t.Fatalf("mark_merged = %d: %s", mergeAct.Code, mergeAct.Body.String())
	}
	// requeue on q-failed-1 clears error and sets status=queued.
	requeueAct := doWebReq(t, handler, http.MethodPost, "/api/automations/queue/q-failed-1/action", `{"action":"requeue"}`, "")
	if requeueAct.Code != http.StatusOK {
		t.Fatalf("requeue = %d: %s", requeueAct.Code, requeueAct.Body.String())
	}
	// dismiss on q-queued-1.
	dismissAct := doWebReq(t, handler, http.MethodPost, "/api/automations/queue/q-queued-1/action", `{"action":"dismiss"}`, "")
	if dismissAct.Code != http.StatusOK {
		t.Fatalf("dismiss = %d: %s", dismissAct.Code, dismissAct.Body.String())
	}

	// Re-read queue.json directly from disk to verify atomic persistence.
	persisted, err := readAutomationQueueFile(qPath)
	if err != nil {
		t.Fatalf("readAutomationQueueFile: %v", err)
	}
	statusByID := map[string]QueueItem{}
	for _, it := range persisted.Items {
		statusByID[it.ID] = it
	}
	if statusByID["q-review-1"].Status != "merged" {
		t.Errorf("q-review-1 status = %q, want merged", statusByID["q-review-1"].Status)
	}
	if statusByID["q-failed-1"].Status != "queued" || statusByID["q-failed-1"].Error != "" {
		t.Errorf("q-failed-1 after requeue = %+v, want status=queued error=''", statusByID["q-failed-1"])
	}
	if statusByID["q-queued-1"].Status != "dismissed" {
		t.Errorf("q-queued-1 status = %q, want dismissed", statusByID["q-queued-1"].Status)
	}
}
