package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

func openDreamTestStore(t *testing.T) (*store.Store, *Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "dream.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st, New(st.DB)
}

func seedGateRecoverySession(t *testing.T, st *store.Store, sessID, mode, goal, gateCmd, failTail, fixSummary string, when time.Time) {
	t.Helper()
	if err := st.CreateSession(store.Session{
		ID:        sessID,
		Goal:      goal,
		Worker:    "nebius",
		Status:    "completed",
		CreatedAt: when,
		ModeName:  mode,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	subID := sessID + "-sub1"
	if err := st.CreateSubtask(store.Subtask{
		ID:        subID,
		SessionID: sessID,
		Ord:       0,
		SpecID:    "s1",
		Title:     "implement and verify",
		Worker:    "nebius",
		Status:    "completed",
	}); err != nil {
		t.Fatalf("CreateSubtask: %v", err)
	}
	if err := st.UpdateSubtask(store.Subtask{
		ID:         subID,
		Status:     "completed",
		ResultText: fixSummary,
	}); err != nil {
		t.Fatalf("UpdateSubtask: %v", err)
	}
	failPayload, _ := json.Marshal(map[string]any{
		"cmd":         gateCmd,
		"exit":        1,
		"stderr_tail": failTail,
	})
	passPayload, _ := json.Marshal(map[string]any{
		"cmd":  gateCmd,
		"exit": 0,
	})
	if err := st.InsertEvent(sessID, subID, 1, when.Add(time.Second), "gate_failed", failPayload); err != nil {
		t.Fatalf("InsertEvent gate_failed: %v", err)
	}
	if err := st.InsertEvent(sessID, subID, 2, when.Add(2*time.Second), "gate_passed", passPayload); err != nil {
		t.Fatalf("InsertEvent gate_passed: %v", err)
	}
}

func TestDream_OfflineMergesDuplicatesAndExtractsGateRecoveries(t *testing.T) {
	st, m := openDreamTestStore(t)
	ctx := context.Background()
	now := time.Unix(1_720_000_000, 0).UTC()

	// Two near-duplicate lint_rule facts in mode "dev" should merge.
	idDupA, err := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "lint_rule",
		Body:       "always run go test with CGO_ENABLED=0 across packages",
		CreatedAt:  now.Add(-2 * time.Hour),
		Tags:       []string{"golang", "sqlite"},
		Confidence: 0.85,
	})
	if err != nil {
		t.Fatalf("Write dupA: %v", err)
	}
	idDupB, err := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "lint_rule",
		Body:       "always run go test with CGO_ENABLED=0 across all packages",
		CreatedAt:  now.Add(-time.Hour),
		Tags:       []string{"ci"},
		Confidence: 0.90,
	})
	if err != nil {
		t.Fatalf("Write dupB: %v", err)
	}
	// Opposite polarity fact must NOT be merged into the positive rule.
	idNeg, err := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "lint_rule",
		Body:       "never run go test without CGO_ENABLED=0 across packages",
		CreatedAt:  now.Add(-30 * time.Minute),
		Tags:       []string{"golang"},
	})
	if err != nil {
		t.Fatalf("Write neg: %v", err)
	}

	fakeSecret := strings.Join([]string{"AKIA", "IOSFODNN7EXAMPLE"}, "")
	seedGateRecoverySession(
		t,
		st,
		"sess-gate-fix-01",
		"dev",
		"fix sqlite busy timeout in migration runner",
		"go test ./internal/store/...",
		"SQLITE_BUSY leaked env "+fakeSecret,
		"pinned db.SetMaxOpenConns(1) before running migrations",
		now.Add(-45*time.Minute),
	)

	var emittedKind string
	rep, err := Dream(ctx, DreamDeps{
		Store:     m,
		GitCommit: "deadbeef",
		Emit: func(kind string, _ map[string]any) {
			emittedKind = kind
		},
	}, DreamOptions{
		Since: 7 * 24 * time.Hour,
		Now:   now,
	})
	if err != nil {
		t.Fatalf("Dream offline: %v", err)
	}
	if emittedKind != "memory_dream_completed" {
		t.Errorf("Emit kind = %q, want memory_dream_completed", emittedKind)
	}
	if rep.ScannedSessions != 1 || rep.GateRecoveries != 1 {
		t.Errorf("scanned sessions=%d recoveries=%d, want 1 and 1", rep.ScannedSessions, rep.GateRecoveries)
	}
	if len(rep.Merged) != 1 {
		t.Fatalf("Merged = %+v, want 1 cluster", rep.Merged)
	}
	if rep.Merged[0].NewFactID <= 0 {
		t.Errorf("expected positive NewFactID on merge: %+v", rep.Merged[0])
	}
	if len(rep.NewFacts) != 1 || rep.NewFacts[0].Kind != "gate_recovery" {
		t.Fatalf("NewFacts = %+v, want 1 gate_recovery fact", rep.NewFacts)
	}
	if strings.Contains(rep.NewFacts[0].Body, fakeSecret) {
		t.Fatalf("secret leaked into dreamed fact body: %q", rep.NewFacts[0].Body)
	}
	if len(rep.CandidateSkills) != 1 {
		t.Fatalf("CandidateSkills = %+v, want 1 candidate skill", rep.CandidateSkills)
	}

	// Verify old duplicate rows are inactive and point to NewFactID, while idNeg remains active.
	for _, oldID := range []int64{idDupA, idDupB} {
		f, err := m.Get(oldID)
		if err != nil {
			t.Fatalf("Get(%d): %v", oldID, err)
		}
		if f.Active() || f.SupersededBy == nil || *f.SupersededBy != rep.Merged[0].NewFactID {
			t.Errorf("source fact %d not superseded by %d: %+v", oldID, rep.Merged[0].NewFactID, f)
		}
	}
	negFact, err := m.Get(idNeg)
	if err != nil || !negFact.Active() {
		t.Errorf("negation fact should remain active: %+v err=%v", negFact, err)
	}

	// Active facts now: merged rule + negFact + gate_recovery = 3.
	if total, err := m.Total(); err != nil || total != 3 {
		t.Errorf("active Total = (%d, %v), want (3, nil)", total, err)
	}
}

func TestDream_DryRunLeavesDatabaseUntouched(t *testing.T) {
	_, m := openDreamTestStore(t)
	ctx := context.Background()
	now := time.Unix(1_720_000_000, 0).UTC()

	for i := 0; i < 2; i++ {
		if _, err := m.Write(Fact{
			SourceMode: "audit",
			Kind:       "lint_rule",
			Body:       "validate external call return values before updating balances",
			CreatedAt:  now.Add(-time.Duration(i) * time.Minute),
			Tags:       []string{"solidity"},
		}); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	rep, err := Dream(ctx, DreamDeps{Store: m}, DreamOptions{
		Since:  24 * time.Hour,
		Now:    now,
		DryRun: true,
	})
	if err != nil {
		t.Fatalf("Dream dry-run: %v", err)
	}
	if !rep.DryRun || len(rep.Merged) != 1 || rep.Merged[0].NewFactID != 0 {
		t.Fatalf("unexpected dry-run report: %+v", rep)
	}
	// Both original facts must still be active.
	if total, err := m.Total(); err != nil || total != 2 {
		t.Errorf("Total after dry-run = (%d, %v), want (2, nil)", total, err)
	}
}

func TestDream_WithCompletionCallbackSupersedesAndRebuildsRAG(t *testing.T) {
	st, m := openDreamTestStore(t)
	ctx := context.Background()
	now := time.Unix(1_720_000_000, 0).UTC()

	idStale, _ := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "architecture",
		Body:       "mcp server supports only 2024-11-05 over stdio",
		CreatedAt:  now.Add(-3 * time.Hour),
		Tags:       []string{"mcp", "transport"},
	})
	idDup1, _ := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "note",
		Body:       "use WriteFileAtomic for state mutations",
		CreatedAt:  now.Add(-2 * time.Hour),
		Tags:       []string{"paths"},
	})
	idDup2, _ := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "note",
		Body:       "prefer WriteFileAtomic for state mutations on disk",
		CreatedAt:  now.Add(-time.Hour),
		Tags:       []string{"paths", "atomic"},
	})

	seedGateRecoverySession(
		t,
		st,
		"sess-mcp-01",
		"dev",
		"upgrade mcp server to streamable http",
		"go test ./internal/mcp/...",
		"missing Origin check",
		"added localhost Origin check and 2025-06-18 negotiation",
		now.Add(-30*time.Minute),
	)

	completeCalled := false
	rep, err := Dream(ctx, DreamDeps{
		Store: m,
		Complete: func(_ context.Context, prompt string) (string, error) {
			completeCalled = true
			if !strings.Contains(prompt, "mcp server supports only 2024-11-05") {
				t.Errorf("prompt missing active fact:\n%s", prompt)
			}
			return fmt.Sprintf("```json\n{\n"+
				"  \"merge\": [{\"source_ids\": [%d, %d], \"kind\": \"note\", \"body\": \"always use paths.WriteFileAtomic for atomic state writes\", \"tags\": [\"paths\", \"atomic\"], \"confidence\": 0.95}],\n"+
				"  \"supersede\": [{\"old_id\": %d, \"OldBogus\": 0, \"kind\": \"architecture\", \"body\": \"mcp server negotiates 2025-06-18 and supports stdio plus streamable HTTP\", \"tags\": [\"mcp\", \"http\"], \"confidence\": 0.98}, {\"old_id\": 999999, \"body\": \"hallucinated id ignored\"}],\n"+
				"  \"new_facts\": [{\"kind\": \"lint_rule\", \"body\": \"streamable HTTP endpoints must validate Origin headers\", \"tags\": [\"mcp\", \"security\"], \"confidence\": 0.9, \"source_session_id\": \"sess-mcp-01\"}],\n"+
				"  \"candidate_skills\": [{\"slug\": \"mcp-streamable-http\", \"name\": \"mcp-streamable-http\", \"description\": \"Add and verify MCP Streamable HTTP handlers\", \"session_ids\": [\"sess-mcp-01\"], \"gate_cmd\": \"go test ./internal/mcp/...\"}]\n"+
				"}\n```", idDup1, idDup2, idStale), nil
		},
	}, DreamOptions{
		Since: 7 * 24 * time.Hour,
		Now:   now,
	})
	if err != nil {
		t.Fatalf("Dream with LLM: %v", err)
	}
	if !completeCalled {
		t.Fatal("expected Complete callback to be invoked")
	}
	if len(rep.Merged) != 1 || len(rep.Superseded) != 1 || len(rep.NewFacts) != 1 {
		t.Fatalf("unexpected report counts: merged=%d superseded=%d new=%d",
			len(rep.Merged), len(rep.Superseded), len(rep.NewFacts))
	}
	if rep.ReindexedDocuments != 3 {
		t.Errorf("ReindexedDocuments = %d, want 3", rep.ReindexedDocuments)
	}

	// SearchHybrid must no longer return the superseded 2024-11-05 stdio-only fact.
	hits, err := m.SearchHybrid(ctx, "mcp server 2025-06-18 streamable HTTP", 5)
	if err != nil {
		t.Fatalf("SearchHybrid: %v", err)
	}
	if len(hits) == 0 || !strings.Contains(hits[0].Body, "2025-06-18") {
		t.Fatalf("expected updated MCP fact at top of RAG search, got %+v", hits)
	}
	staleHits, err := m.SearchHybrid(ctx, "2024-11-05", 5)
	if err != nil {
		t.Fatalf("SearchHybrid stale: %v", err)
	}
	if len(staleHits) != 0 {
		t.Errorf("stale superseded fact should be absent from active RAG index, got %+v", staleHits)
	}
}
