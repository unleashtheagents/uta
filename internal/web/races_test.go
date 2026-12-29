package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeRaceFixture(t *testing.T, stateDir string, rec RaceRecord) {
	t.Helper()
	dir := filepath.Join(stateDir, "races")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir races: %v", err)
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		t.Fatalf("marshal race fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, rec.ID+".json"), b, 0o600); err != nil {
		t.Fatalf("write race fixture: %v", err)
	}
}

func TestRaces_ListDetailPickSecurityAndRedaction(t *testing.T) {
	deps, tmp := newTestDeps(t)
	handler := NewHandler(deps)

	// 1. Empty state dir -> 200 with empty non-nil races array.
	emptyRec := doWebReq(t, handler, http.MethodGet, "/api/races", "", "")
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("GET /api/races empty = %d: %s", emptyRec.Code, emptyRec.Body.String())
	}
	var emptyOut struct {
		Races []RaceRecord `json:"races"`
		Count int          `json:"count"`
	}
	if err := json.Unmarshal(emptyRec.Body.Bytes(), &emptyOut); err != nil {
		t.Fatalf("decode empty races: %v", err)
	}
	if emptyOut.Races == nil || len(emptyOut.Races) != 0 || emptyOut.Count != 0 {
		t.Fatalf("expected empty non-nil races slice, got %+v", emptyOut)
	}

	// 2. Seed two races (older & newer), including verify_tampered and a secret to verify redaction.
	secret := webTestRedactionFixtureToken()
	now := time.Now().UTC().Truncate(time.Second)
	olderTime := now.Add(-10 * time.Minute)
	doneTime := now.Add(5 * time.Second)

	writeRaceFixture(t, tmp, RaceRecord{
		ID:            "race-old-001",
		Goal:          "older tournament",
		VerifyCmd:     "go test ./...",
		CreatedAt:     olderTime,
		Status:        "completed",
		RecommendedID: "claude-1",
		Candidates: []RaceCandidate{
			{ID: "claude-1", Worker: "claude", Status: "completed", VerifyPassed: true, JudgeScore: 0.88},
		},
	})
	writeRaceFixture(t, tmp, RaceRecord{
		ID:            "race-new-002",
		Goal:          "optimize cache with " + secret,
		VerifyCmd:     "go test ./internal/cache/...",
		JudgeWorker:   "claude",
		CreatedAt:     now,
		CompletedAt:   &doneTime,
		Status:        "completed",
		RecommendedID: "codex-1",
		Candidates: []RaceCandidate{
			{
				ID:             "codex-1",
				Worker:         "codex",
				Model:          "gpt-5-codex",
				Status:         "completed",
				DiffStat:       "cache.go | 12 +++++++-----",
				DiffUnified:    "diff --git a/cache.go b/cache.go\n--- a/cache.go\n+++ b/cache.go\n@@ -1 +1 @@\n-old\n+new " + secret,
				ChangedFiles:   []string{"cache.go"},
				VerifyPassed:   true,
				VerifyTampered: false,
				JudgeScore:     0.94,
				JudgeRationale: "Clean atomic implementation with full test coverage.",
				CostUSD:        0.042,
				LatencyMs:      3200,
			},
			{
				ID:             "gemini-1",
				Worker:         "gemini",
				Model:          "gemini-2.5-pro",
				Status:         "completed",
				DiffStat:       "cache_test.go | 8 --------",
				DiffUnified:    "diff --git a/cache_test.go b/cache_test.go\n--- a/cache_test.go\n+++ b/cache_test.go\n@@ -1 +1 @@\n-t.Fatal()\n+t.Skip()",
				ChangedFiles:   []string{"cache_test.go"},
				VerifyPassed:   false,
				VerifyTampered: true,
				JudgeScore:     0.0,
				JudgeRationale: "Disqualified: tampered with tests.",
				CostUSD:        0.018,
				LatencyMs:      2100,
				Error:          "verifyguard detected test skip",
			},
		},
	})

	// 3. GET /api/races returns newest-first and redacts secrets.
	listRec := doWebReq(t, handler, http.MethodGet, "/api/races", "", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/races = %d: %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), secret) || strings.Contains(listRec.Body.String(), "api03-") {
		t.Fatalf("GET /api/races leaked unredacted secret")
	}
	var listOut struct {
		Races []RaceRecord `json:"races"`
		Count int          `json:"count"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listOut); err != nil {
		t.Fatalf("decode races list: %v", err)
	}
	if listOut.Count != 2 || len(listOut.Races) != 2 || listOut.Races[0].ID != "race-new-002" || listOut.Races[1].ID != "race-old-001" {
		t.Fatalf("unexpected races ordering: %+v", listOut)
	}

	// 4. GET /api/races/{id} returns detail with all fields & redaction; unknown -> 404; traversal -> 400.
	detRec := doWebReq(t, handler, http.MethodGet, "/api/races/race-new-002", "", "")
	if detRec.Code != http.StatusOK {
		t.Fatalf("GET /api/races/race-new-002 = %d: %s", detRec.Code, detRec.Body.String())
	}
	if strings.Contains(detRec.Body.String(), secret) {
		t.Fatalf("GET /api/races/{id} leaked secret")
	}
	var det RaceRecord
	if err := json.Unmarshal(detRec.Body.Bytes(), &det); err != nil {
		t.Fatalf("decode race detail: %v", err)
	}
	if det.ID != "race-new-002" || det.RecommendedID != "codex-1" || len(det.Candidates) != 2 {
		t.Fatalf("unexpected race detail: %+v", det)
	}
	if !det.Candidates[0].VerifyPassed || !det.Candidates[1].VerifyTampered || det.Candidates[0].JudgeScore != 0.94 {
		t.Errorf("unexpected candidates metadata: %+v", det.Candidates)
	}

	if miss := doWebReq(t, handler, http.MethodGet, "/api/races/does-not-exist", "", ""); miss.Code != http.StatusNotFound {
		t.Errorf("missing race status = %d, want 404", miss.Code)
	}
	if bad := doWebReq(t, handler, http.MethodGet, "/api/races/..%2Fsecret", "", ""); bad.Code != http.StatusBadRequest {
		t.Errorf("traversal race id status = %d, want 400", bad.Code)
	}

	// 5. POST /api/races/{id}/pick: CSRF, validation, and crisp 501 when hook unset.
	if r := doWebReq(t, handler, http.MethodPost, "/api/races/race-new-002/pick",
		`{"candidate_id":"codex-1"}`, "https://evil.example"); r.Code != http.StatusForbidden {
		t.Errorf("CSRF race pick = %d, want 403", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/races/race-new-002/pick",
		`{"candidate_id":""}`, ""); r.Code != http.StatusBadRequest {
		t.Errorf("empty candidate_id pick = %d, want 400", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/races/race-new-002/pick",
		`{"candidate_id":"unknown-cand"}`, ""); r.Code != http.StatusBadRequest {
		t.Errorf("unknown candidate pick = %d, want 400", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/races/missing-race/pick",
		`{"candidate_id":"codex-1"}`, ""); r.Code != http.StatusNotFound {
		t.Errorf("missing race pick = %d, want 404", r.Code)
	}
	// Unconfigured PickRaceWinner hook -> 501 Not Implemented.
	unwired := doWebReq(t, handler, http.MethodPost, "/api/races/race-new-002/pick",
		`{"candidate_id":"codex-1","cleanup_losers":true}`, "")
	if unwired.Code != http.StatusNotImplemented {
		t.Fatalf("unwired PickRaceWinner = %d (%s), want 501", unwired.Code, unwired.Body.String())
	}

	// 6. Mocked Deps.PickRaceWinner hook receives exact args & returns updated record.
	var (
		gotRaceID   string
		gotCandID   string
		gotCleanup  bool
		returnError error
	)
	deps.PickRaceWinner = func(_ context.Context, raceID, candidateID string, cleanupLosers bool) (any, error) {
		gotRaceID = raceID
		gotCandID = candidateID
		gotCleanup = cleanupLosers
		if returnError != nil {
			return nil, returnError
		}
		return &RaceRecord{
			ID:       raceID,
			PickedID: candidateID,
			Status:   "picked",
		}, nil
	}
	wiredHandler := NewHandler(deps)

	// Default cleanup_losers=true when omitted.
	pickRec := doWebReq(t, wiredHandler, http.MethodPost, "/api/races/race-new-002/pick",
		`{"candidate_id":"codex-1"}`, "")
	if pickRec.Code != http.StatusOK {
		t.Fatalf("wired race pick = %d: %s", pickRec.Code, pickRec.Body.String())
	}
	if gotRaceID != "race-new-002" || gotCandID != "codex-1" || !gotCleanup {
		t.Errorf("PickRaceWinner args = (%q, %q, %v), want (race-new-002, codex-1, true)", gotRaceID, gotCandID, gotCleanup)
	}
	var pickOut struct {
		OK            bool       `json:"ok"`
		RaceID        string     `json:"race_id"`
		CandidateID   string     `json:"candidate_id"`
		CleanupLosers bool       `json:"cleanup_losers"`
		Race          RaceRecord `json:"race"`
	}
	if err := json.Unmarshal(pickRec.Body.Bytes(), &pickOut); err != nil {
		t.Fatalf("decode pick response: %v", err)
	}
	if !pickOut.OK || pickOut.Race.PickedID != "codex-1" || !pickOut.CleanupLosers {
		t.Errorf("unexpected pick response: %+v", pickOut)
	}

	// Explicit cleanup_losers=false.
	pickNoClean := doWebReq(t, wiredHandler, http.MethodPost, "/api/races/race-new-002/pick",
		`{"candidate_id":"codex-1","cleanup_losers":false}`, "")
	if pickNoClean.Code != http.StatusOK || gotCleanup {
		t.Errorf("cleanup_losers=false failed: code=%d gotCleanup=%v", pickNoClean.Code, gotCleanup)
	}

	// Merge conflict / dirty working tree maps to 409 Conflict.
	returnError = errors.New("main working tree is dirty: uncommitted changes")
	conflictRec := doWebReq(t, wiredHandler, http.MethodPost, "/api/races/race-new-002/pick",
		`{"candidate_id":"codex-1"}`, "")
	if conflictRec.Code != http.StatusConflict {
		t.Errorf("dirty tree pick status = %d, want 409 (%s)", conflictRec.Code, conflictRec.Body.String())
	}
}
