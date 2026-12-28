package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestCreateAndGetSession(t *testing.T) {
	s := newTestStore(t)

	created := time.Unix(1_700_000_000, 0).UTC()
	in := Session{
		ID:           "sess-1",
		Goal:         "do the thing",
		Worker:       "claude",
		Planner:      "claude",
		Status:       "running",
		CreatedAt:    created,
		WorkflowPath: "/tmp/wf.yaml",
		MetaJSON:     `{"k":"v"}`,
	}
	if err := s.CreateSession(in); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	got, err := s.GetSession("sess-1")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.ID != in.ID || got.Goal != in.Goal || got.Worker != in.Worker ||
		got.Planner != in.Planner || got.Status != in.Status ||
		got.WorkflowPath != in.WorkflowPath || got.MetaJSON != in.MetaJSON {
		t.Fatalf("round-trip mismatch:\n got=%+v\nwant=%+v", got, in)
	}
	if !got.CreatedAt.Equal(created) {
		t.Fatalf("CreatedAt: got %v want %v", got.CreatedAt, created)
	}
	if got.CompletedAt != nil {
		t.Fatalf("CompletedAt: expected nil, got %v", *got.CompletedAt)
	}
	if got.FinalAnswerRef != "" {
		t.Fatalf("FinalAnswerRef: expected empty, got %q", got.FinalAnswerRef)
	}
}

func TestCreateSession_NullableFieldsAndMetaDefault(t *testing.T) {
	s := newTestStore(t)

	created := time.Unix(1_700_000_001, 0).UTC()
	// Planner, WorkflowPath, MetaJSON intentionally empty.
	in := Session{
		ID:        "sess-2",
		Goal:      "bare",
		Worker:    "gemini",
		Status:    "running",
		CreatedAt: created,
	}
	if err := s.CreateSession(in); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Verify the underlying row stores NULLs for the optional fields and
	// substitutes the default JSON object for meta_json.
	var planner, workflowPath sql.NullString
	var metaJSON string
	err := s.DB.QueryRow(
		`SELECT planner, workflow_path, meta_json FROM sessions WHERE id = ?`, in.ID,
	).Scan(&planner, &workflowPath, &metaJSON)
	if err != nil {
		t.Fatalf("scan raw row: %v", err)
	}
	if planner.Valid {
		t.Fatalf("planner: expected NULL, got %q", planner.String)
	}
	if workflowPath.Valid {
		t.Fatalf("workflow_path: expected NULL, got %q", workflowPath.String)
	}
	if metaJSON != "{}" {
		t.Fatalf("meta_json: expected default %q, got %q", "{}", metaJSON)
	}

	// And the high-level getter should normalize NULLs back to empty strings.
	got, err := s.GetSession(in.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.Planner != "" || got.WorkflowPath != "" {
		t.Fatalf("expected empty optional strings, got planner=%q workflow=%q",
			got.Planner, got.WorkflowPath)
	}
	if got.MetaJSON != "{}" {
		t.Fatalf("MetaJSON default: got %q", got.MetaJSON)
	}
}

func TestGetSession_NotFound(t *testing.T) {
	s := newTestStore(t)
	_, err := s.GetSession("missing")
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows, got %v", err)
	}
}

func TestCreateAndUpdateSubtask(t *testing.T) {
	s := newTestStore(t)

	// Subtasks require a parent session row (FK enforced).
	if err := s.CreateSession(Session{
		ID:        "sess-3",
		Goal:      "parent",
		Worker:    "claude",
		Status:    "running",
		CreatedAt: time.Unix(1_700_000_002, 0).UTC(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	pending := Subtask{
		ID:        "st-1",
		SessionID: "sess-3",
		Ord:       0,
		Title:     "first",
		PromptRef: "blob:abc",
		Worker:    "claude",
		Status:    "pending",
	}
	if err := s.CreateSubtask(pending); err != nil {
		t.Fatalf("CreateSubtask: %v", err)
	}

	// Read it back via SubtaskListBySession and assert pending-state fields
	// are zero-valued / nil as expected.
	subs, err := s.SubtaskListBySession("sess-3", 0, 0)
	if err != nil {
		t.Fatalf("SubtaskListBySession: %v", err)
	}
	if len(subs) != 1 {
		t.Fatalf("expected 1 subtask, got %d", len(subs))
	}
	if subs[0].StartedAt != nil || subs[0].CompletedAt != nil {
		t.Fatalf("expected nil timestamps on pending subtask, got %+v", subs[0])
	}
	if subs[0].ResultText != "" || subs[0].Error != "" || subs[0].ProviderSessionID != "" {
		t.Fatalf("expected empty optional fields on pending subtask, got %+v", subs[0])
	}

	// Now apply terminal-state update.
	started := time.Unix(1_700_000_010, 0).UTC()
	completed := time.Unix(1_700_000_020, 0).UTC()
	done := Subtask{
		ID:                "st-1",
		ProviderSessionID: "prov-xyz",
		Status:            "ok",
		StartedAt:         &started,
		CompletedAt:       &completed,
		ResultText:        "the result",
		RawOutputRef:      "blob:def",
	}
	if err := s.UpdateSubtask(done); err != nil {
		t.Fatalf("UpdateSubtask: %v", err)
	}

	subs, err = s.SubtaskListBySession("sess-3", 0, 0)
	if err != nil {
		t.Fatalf("SubtaskListBySession after update: %v", err)
	}
	if len(subs) != 1 {
		t.Fatalf("expected 1 subtask after update, got %d", len(subs))
	}
	g := subs[0]
	if g.Status != "ok" || g.ProviderSessionID != "prov-xyz" ||
		g.ResultText != "the result" || g.RawOutputRef != "blob:def" {
		t.Fatalf("update did not persist as expected: %+v", g)
	}
	if g.StartedAt == nil || !g.StartedAt.Equal(started) {
		t.Fatalf("StartedAt: got %v want %v", g.StartedAt, started)
	}
	if g.CompletedAt == nil || !g.CompletedAt.Equal(completed) {
		t.Fatalf("CompletedAt: got %v want %v", g.CompletedAt, completed)
	}
	// Error fields cleared on successful terminal update.
	if g.Error != "" || g.ErrorKind != "" {
		t.Fatalf("expected cleared error fields, got error=%q kind=%q", g.Error, g.ErrorKind)
	}
}

func TestUpdateSubtask_NullableTimestampsAndErrorFields(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession(Session{
		ID:        "sess-4",
		Goal:      "parent",
		Worker:    "claude",
		Status:    "running",
		CreatedAt: time.Unix(1_700_000_003, 0).UTC(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := s.CreateSubtask(Subtask{
		ID: "st-2", SessionID: "sess-4", Ord: 0,
		Title: "boom", PromptRef: "blob:x", Worker: "claude", Status: "pending",
	}); err != nil {
		t.Fatalf("CreateSubtask: %v", err)
	}

	// Failed terminal state: no timestamps, error fields populated.
	if err := s.UpdateSubtask(Subtask{
		ID:        "st-2",
		Status:    "error",
		Error:     "exit 1",
		ErrorKind: "provider",
	}); err != nil {
		t.Fatalf("UpdateSubtask: %v", err)
	}

	// Verify raw row stores NULLs for the unset timestamp fields.
	var startedAt, completedAt sql.NullInt64
	var providerSessionID, resultText, errStr, errKind sql.NullString
	err := s.DB.QueryRow(
		`SELECT started_at, completed_at, provider_session_id, result_text, error, error_kind
		   FROM subtasks WHERE id = ?`, "st-2",
	).Scan(&startedAt, &completedAt, &providerSessionID, &resultText, &errStr, &errKind)
	if err != nil {
		t.Fatalf("scan raw subtask: %v", err)
	}
	if startedAt.Valid || completedAt.Valid {
		t.Fatalf("expected NULL timestamps, got started=%v completed=%v", startedAt, completedAt)
	}
	if providerSessionID.Valid || resultText.Valid {
		t.Fatalf("expected NULL provider/result fields, got prov=%v res=%v", providerSessionID, resultText)
	}
	if !errStr.Valid || errStr.String != "exit 1" {
		t.Fatalf("error field: got %v want %q", errStr, "exit 1")
	}
	if !errKind.Valid || errKind.String != "provider" {
		t.Fatalf("error_kind: got %v want %q", errKind, "provider")
	}
}

// TestCostRollups verifies the per-(day, mode, provider) usage rollup
// the new `uta perf --cost` and `uta dash` cost pane both consume. The
// query lives in dao.go; this test pins its grouping semantics.
func TestCostRollups(t *testing.T) {
	s := newTestStore(t)

	now := time.Now()
	// Two sessions in the dev mode, one in ops, one with no mode.
	mkSession := func(id, mode string, age time.Duration) {
		t.Helper()
		err := s.CreateSession(Session{
			ID: id, Goal: "g", Worker: "claude", Status: "completed",
			CreatedAt: now.Add(-age), ModeName: mode,
		})
		if err != nil {
			t.Fatalf("CreateSession(%s): %v", id, err)
		}
	}
	mkSession("sess-dev-a", "dev", 1*time.Hour)
	mkSession("sess-dev-b", "dev", 2*time.Hour)
	mkSession("sess-ops", "ops", 1*time.Hour)
	mkSession("sess-nomode", "", 1*time.Hour)

	mkSubtask := func(id, sessID, worker string, tokensIn, tokensOut, usdCents int64) {
		t.Helper()
		start := now.Add(-30 * time.Minute)
		done := now.Add(-29 * time.Minute)
		if err := s.CreateSubtask(Subtask{
			ID: id, SessionID: sessID, Ord: 0,
			Title: "t", PromptRef: "ref", Worker: worker, Status: "running",
		}); err != nil {
			t.Fatalf("CreateSubtask(%s): %v", id, err)
		}
		meta := `{"tokens_in":` + itoa(tokensIn) + `,"tokens_out":` + itoa(tokensOut) + `,"usd_cents":` + itoa(usdCents) + `}`
		if err := s.UpdateSubtask(Subtask{
			ID: id, Status: "completed",
			StartedAt: &start, CompletedAt: &done,
			MetaJSON: meta,
		}); err != nil {
			t.Fatalf("UpdateSubtask(%s): %v", id, err)
		}
	}
	// dev/claude — two subtasks → 300/180 tokens, 5c total
	mkSubtask("st-1", "sess-dev-a", "claude", 100, 60, 2)
	mkSubtask("st-2", "sess-dev-b", "claude", 200, 120, 3)
	// dev/gemini — single subtask
	mkSubtask("st-3", "sess-dev-a", "gemini", 500, 200, 1)
	// ops/claude
	mkSubtask("st-4", "sess-ops", "claude", 50, 50, 1)
	// no-mode/claude
	mkSubtask("st-5", "sess-nomode", "claude", 1, 1, 0)

	cutoff := now.Add(-24 * time.Hour)
	buckets, err := s.CostRollups(cutoff, "")
	if err != nil {
		t.Fatalf("CostRollups: %v", err)
	}
	// Find (mode=dev, provider=claude). Expect calls=2, tokens_in=300, usd_cents=5.
	var devClaude *CostBucket
	for i := range buckets {
		if buckets[i].ModeName == "dev" && buckets[i].Provider == "claude" {
			devClaude = &buckets[i]
		}
	}
	if devClaude == nil {
		t.Fatalf("missing dev/claude bucket in %+v", buckets)
	}
	if devClaude.Calls != 2 || devClaude.TokensIn != 300 || devClaude.TokensOut != 180 || devClaude.USDCents != 5 {
		t.Errorf("dev/claude rollup wrong: %+v", devClaude)
	}

	// Mode filter "dev" should drop ops + no-mode rows.
	devOnly, err := s.CostRollups(cutoff, "dev")
	if err != nil {
		t.Fatalf("CostRollups(dev): %v", err)
	}
	for _, b := range devOnly {
		if b.ModeName != "dev" {
			t.Errorf("CostRollups(dev) returned non-dev row: %+v", b)
		}
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	sign := ""
	if n < 0 {
		sign = "-"
		n = -n
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+(n%10))) + digits
		n /= 10
	}
	return sign + digits
}

func TestCreateSubtask_OrphanFailsFK(t *testing.T) {
	s := newTestStore(t)
	err := s.CreateSubtask(Subtask{
		ID:        "orphan",
		SessionID: "does-not-exist",
		Ord:       0,
		Title:     "x",
		PromptRef: "blob:y",
		Worker:    "claude",
		Status:    "pending",
	})
	if err == nil {
		t.Fatalf("expected FK violation, got nil")
	}
}

// TestResolveSessionID pins the prefix-resolution contract behind every
// CLI surface that accepts the 8-char short ids `uta sessions` prints.
// This was the hello-tour startup bug: step 2 printed short ids that
// step 3 (uta trajectory <id>) rejected.
func TestResolveSessionID(t *testing.T) {
	s := newTestStore(t)
	mk := func(id string) {
		t.Helper()
		if err := s.CreateSession(Session{
			ID: id, Goal: "g", Worker: "w", Status: "completed", CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("CreateSession(%s): %v", id, err)
		}
	}
	mk("aabbccdd-1111-2222-3333-444455556666")
	mk("aabbffff-1111-2222-3333-444455556666")
	mk("zz99zz99-1111-2222-3333-444455556666")

	t.Run("exact-match", func(t *testing.T) {
		got, err := s.ResolveSessionID("zz99zz99-1111-2222-3333-444455556666")
		if err != nil || got != "zz99zz99-1111-2222-3333-444455556666" {
			t.Fatalf("got %q err %v", got, err)
		}
	})
	t.Run("unique-prefix", func(t *testing.T) {
		got, err := s.ResolveSessionID("zz99")
		if err != nil || got != "zz99zz99-1111-2222-3333-444455556666" {
			t.Fatalf("got %q err %v", got, err)
		}
	})
	t.Run("short-id-8-chars", func(t *testing.T) {
		got, err := s.ResolveSessionID("aabbccdd")
		if err != nil || got != "aabbccdd-1111-2222-3333-444455556666" {
			t.Fatalf("got %q err %v", got, err)
		}
	})
	t.Run("ambiguous-prefix", func(t *testing.T) {
		_, err := s.ResolveSessionID("aabb")
		if err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("want ambiguous error, got %v", err)
		}
	})
	t.Run("not-found", func(t *testing.T) {
		_, err := s.ResolveSessionID("ffff")
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("want not-found error, got %v", err)
		}
	})
	t.Run("empty", func(t *testing.T) {
		if _, err := s.ResolveSessionID("  "); err == nil {
			t.Fatal("want error for empty id")
		}
	})
	t.Run("like-metachar-escaped", func(t *testing.T) {
		// A % in the input must not act as a wildcard and match everything.
		_, err := s.ResolveSessionID("%")
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("LIKE metachars must be escaped, got %v", err)
		}
	})
}

// TestResolveSessionID_LatestAlias pins the "latest"/"last" aliases: both
// resolve to the most recently created session, and error cleanly on an
// empty store.
func TestResolveSessionID_LatestAlias(t *testing.T) {
	s := newTestStore(t)

	t.Run("empty-store", func(t *testing.T) {
		_, err := s.ResolveSessionID("latest")
		if err == nil || !strings.Contains(err.Error(), "no sessions") {
			t.Fatalf("want no-sessions error, got %v", err)
		}
	})

	base := time.Now().Add(-time.Hour)
	for i, id := range []string{
		"older111-1111-2222-3333-444455556666",
		"newer222-1111-2222-3333-444455556666",
	} {
		if err := s.CreateSession(Session{
			ID: id, Goal: "g", Worker: "w", Status: "completed",
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatalf("CreateSession(%s): %v", id, err)
		}
	}

	for _, alias := range []string{"latest", "last"} {
		got, err := s.ResolveSessionID(alias)
		if err != nil || got != "newer222-1111-2222-3333-444455556666" {
			t.Fatalf("ResolveSessionID(%q) = %q, %v; want newest session", alias, got, err)
		}
	}
}

func TestMigration0012_PerfIndexesExist(t *testing.T) {
	s := newTestStore(t)

	want := map[string]string{
		"idx_traj_kind_ts":           "trajectory_events",
		"idx_traj_session_id":        "trajectory_events",
		"idx_subtasks_completed_at":  "subtasks",
		"idx_sessions_mode_created":  "sessions",
		"idx_file_checkpoints_ts":    "file_checkpoints",
		"idx_rag_documents_ref_only": "rag_documents",
	}
	for idx, wantTbl := range want {
		var gotTbl string
		err := s.ReadDB().QueryRow(
			`SELECT tbl_name FROM sqlite_master WHERE type = 'index' AND name = ?`, idx,
		).Scan(&gotTbl)
		if err != nil {
			t.Fatalf("index %q missing from sqlite_master: %v", idx, err)
		}
		if gotTbl != wantTbl {
			t.Errorf("index %q on table %q, want %q", idx, gotTbl, wantTbl)
		}
	}

	// Verify EXPLAIN QUERY PLAN picks idx_traj_session_id for LedgerEvents ordering.
	rows, err := s.ReadDB().Query(
		`EXPLAIN QUERY PLAN SELECT id, session_id FROM trajectory_events WHERE session_id = ? ORDER BY id ASC`,
		"sess-plan",
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var planLines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		planLines = append(planLines, detail)
	}
	joined := strings.Join(planLines, "\n")
	if !strings.Contains(joined, "idx_traj_session_id") {
		t.Errorf("expected query plan to use idx_traj_session_id, got:\n%s", joined)
	}
}

func TestListSessions_StatusFilterAndPagination(t *testing.T) {
	s := newTestStore(t)
	base := time.Unix(1_700_000_000, 0).UTC()
	seed := []Session{
		{ID: "s1", Goal: "g1", Worker: "claude", Status: "completed", CreatedAt: base},
		{ID: "s2", Goal: "g2", Worker: "claude", Status: "failed", CreatedAt: base.Add(time.Minute)},
		{ID: "s3", Goal: "g3", Worker: "claude", Status: "completed", CreatedAt: base.Add(2 * time.Minute)},
		{ID: "s4", Goal: "g4", Worker: "claude", Status: "running", CreatedAt: base.Add(3 * time.Minute)},
	}
	for _, sess := range seed {
		if err := s.CreateSession(sess); err != nil {
			t.Fatalf("CreateSession(%s): %v", sess.ID, err)
		}
	}

	// Unbounded newest-first.
	all, err := s.ListSessions(0, 0, "")
	if err != nil || len(all) != 4 || all[0].ID != "s4" || all[3].ID != "s1" {
		t.Fatalf("ListSessions all = %+v, err=%v", all, err)
	}

	// Status filter.
	completed, err := s.ListSessions(0, 0, "completed")
	if err != nil || len(completed) != 2 || completed[0].ID != "s3" || completed[1].ID != "s1" {
		t.Fatalf("ListSessions completed = %+v, err=%v", completed, err)
	}

	// Limit only.
	limOnly, err := s.ListSessions(2, 0, "")
	if err != nil || len(limOnly) != 2 || limOnly[0].ID != "s4" || limOnly[1].ID != "s3" {
		t.Fatalf("ListSessions limit=2: %+v err=%v", limOnly, err)
	}

	// Offset only.
	offOnly, err := s.ListSessions(0, 2, "")
	if err != nil || len(offOnly) != 2 || offOnly[0].ID != "s2" || offOnly[1].ID != "s1" {
		t.Fatalf("ListSessions offset=2: %+v err=%v", offOnly, err)
	}

	// Limit + offset.
	paged, err := s.ListSessions(2, 1, "")
	if err != nil || len(paged) != 2 || paged[0].ID != "s3" || paged[1].ID != "s2" {
		t.Fatalf("ListSessions limit=2 offset=1: %+v err=%v", paged, err)
	}
}

func TestMarkSession(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession(Session{
		ID: "s-mark", Goal: "finish", Worker: "claude", Status: "running", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := s.MarkSession("s-mark", "completed", "blob:answer"); err != nil {
		t.Fatalf("MarkSession: %v", err)
	}
	got, err := s.GetSession("s-mark")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.Status != "completed" || got.FinalAnswerRef != "blob:answer" || got.CompletedAt == nil {
		t.Fatalf("MarkSession did not persist: %+v", got)
	}
}

func TestInsertAndListEvents_AndLastSubtask(t *testing.T) {
	s := newTestStore(t)
	now := time.Unix(1_700_000_000, 0).UTC()
	if err := s.CreateSession(Session{
		ID: "s-ev", Goal: "events", Worker: "claude", Status: "running", CreatedAt: now,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// LastSubtask on session with no subtasks -> sql.ErrNoRows.
	if _, err := s.LastSubtask("s-ev"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("LastSubtask empty: got %v, want sql.ErrNoRows", err)
	}

	// Insert two subtasks and verify LastSubtask returns highest ord.
	for i, id := range []string{"st-0", "st-1"} {
		if err := s.CreateSubtask(Subtask{
			ID: id, SessionID: "s-ev", Ord: i, SpecID: "s" + itoa(int64(i+1)),
			Title: id, PromptRef: "p", Worker: "claude", Status: "pending",
			MetaJSON: `{"keep":true}`,
		}); err != nil {
			t.Fatalf("CreateSubtask(%s): %v", id, err)
		}
	}
	// Empty MetaJSON on UpdateSubtask must preserve previously stored meta_json.
	if err := s.UpdateSubtask(Subtask{ID: "st-1", ProviderSessionID: "ps-99", Status: "running"}); err != nil {
		t.Fatalf("UpdateSubtask: %v", err)
	}
	last, err := s.LastSubtask("s-ev")
	if err != nil {
		t.Fatalf("LastSubtask: %v", err)
	}
	if last.ID != "st-1" || last.Ord != 1 || last.ProviderSessionID != "ps-99" || last.MetaJSON != `{"keep":true}` {
		t.Fatalf("LastSubtask = %+v", last)
	}

	// Insert events (including nil payload -> "{}") out of seq order, list in seq ASC.
	if err := s.InsertEvent("s-ev", "st-1", 2, now.Add(2*time.Second), "step_b", json.RawMessage(`{"n":2}`)); err != nil {
		t.Fatalf("InsertEvent 2: %v", err)
	}
	if err := s.InsertEvent("s-ev", "", 1, now.Add(time.Second), "step_a", nil); err != nil {
		t.Fatalf("InsertEvent 1: %v", err)
	}
	if err := s.InsertEvent("s-ev", "st-1", 3, now.Add(3*time.Second), "step_c", json.RawMessage(`{"n":3}`)); err != nil {
		t.Fatalf("InsertEvent 3: %v", err)
	}

	evs, err := s.ListEvents("s-ev", 0, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evs) != 3 || evs[0].Seq != 1 || string(evs[0].Payload) != "{}" || evs[2].Seq != 3 {
		t.Fatalf("ListEvents = %+v", evs)
	}
	paged, err := s.ListEvents("s-ev", 1, 1)
	if err != nil || len(paged) != 1 || paged[0].Seq != 2 || paged[0].SubtaskID != "st-1" {
		t.Fatalf("ListEvents paged = %+v, err=%v", paged, err)
	}
}

func TestRecordProvidersSeen(t *testing.T) {
	s := newTestStore(t)
	if err := s.RecordProvidersSeen("claude", "/usr/local/bin/claude", "1.0.0", []string{"tools", "stream"}, "initial"); err != nil {
		t.Fatalf("RecordProvidersSeen insert: %v", err)
	}
	if err := s.RecordProvidersSeen("claude", "/opt/bin/claude", "1.1.0", []string{"tools", "stream", "mcp"}, "updated"); err != nil {
		t.Fatalf("RecordProvidersSeen upsert: %v", err)
	}

	var bin, ver, caps, notes string
	err := s.ReadDB().QueryRow(
		`SELECT binary_path, version, capabilities, notes FROM providers_seen WHERE name = ?`, "claude",
	).Scan(&bin, &ver, &caps, &notes)
	if err != nil {
		t.Fatalf("query providers_seen: %v", err)
	}
	if bin != "/opt/bin/claude" || ver != "1.1.0" || caps != "tools,stream,mcp" || notes != "updated" {
		t.Fatalf("providers_seen row = (%q, %q, %q, %q)", bin, ver, caps, notes)
	}
}

func TestModeStats_CountRecentAndSentinelAlerts(t *testing.T) {
	s := newTestStore(t)
	now := time.Now().UTC()

	for _, sess := range []Session{
		{ID: "dev-1", Goal: "d1", Worker: "claude", Status: "completed", CreatedAt: now.Add(-3 * time.Hour), ModeName: "dev"},
		{ID: "dev-2", Goal: "d2", Worker: "claude", Status: "completed", CreatedAt: now.Add(-1 * time.Hour), ModeName: "dev"},
		{ID: "audit-1", Goal: "a1", Worker: "claude", Status: "completed", CreatedAt: now.Add(-2 * time.Hour), ModeName: "audit"},
		{ID: "plain-1", Goal: "p1", Worker: "claude", Status: "completed", CreatedAt: now.Add(-30 * time.Minute), ModeName: ""},
	} {
		if err := s.CreateSession(sess); err != nil {
			t.Fatalf("CreateSession(%s): %v", sess.ID, err)
		}
	}

	// Add a 10-second subtask to dev-1 and an in-flight subtask (ignored in seconds) to dev-2.
	t0 := now.Add(-2 * time.Hour)
	t1 := t0.Add(10 * time.Second)
	if err := s.CreateSubtask(Subtask{ID: "st-d1", SessionID: "dev-1", Ord: 0, Title: "t", PromptRef: "p", Worker: "claude", Status: "pending"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSubtask(Subtask{ID: "st-d1", Status: "completed", StartedAt: &t0, CompletedAt: &t1}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSubtask(Subtask{ID: "st-d2", SessionID: "dev-2", Ord: 0, Title: "t", PromptRef: "p", Worker: "claude", Status: "running"}); err != nil {
		t.Fatal(err)
	}

	// Sentinel alerts: one recent valid JSON on dev-2, one recent malformed JSON on audit-1, one >24h old on dev-1.
	if err := s.InsertEvent("dev-2", "", 1, now.Add(-10*time.Minute), "sentinel_alert",
		json.RawMessage(`{"rule":"loop","severity":"warn","message":"repeating call"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertEvent("audit-1", "", 1, now.Add(-5*time.Minute), "sentinel_alert",
		json.RawMessage(`not-json-alert`)); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertEvent("dev-1", "", 1, now.Add(-48*time.Hour), "sentinel_alert",
		json.RawMessage(`{"rule":"old","severity":"info","message":"stale"}`)); err != nil {
		t.Fatal(err)
	}

	stats, err := s.ModeStats(0) // tests default recentLimit=5
	if err != nil {
		t.Fatalf("ModeStats: %v", err)
	}
	devStat := stats["dev"]
	if devStat == nil || devStat.TotalSessions != 2 || devStat.SentinelAlerts24h != 1 || len(devStat.RecentSessions) != 2 {
		t.Fatalf("dev ModeStat = %+v", devStat)
	}
	if devStat.SubtaskSeconds < 9.9 || devStat.SubtaskSeconds > 10.1 {
		t.Errorf("dev SubtaskSeconds = %v, want ~10", devStat.SubtaskSeconds)
	}
	if devStat.RecentSessions[0].ID != "dev-2" {
		t.Errorf("dev newest recent session = %q, want dev-2", devStat.RecentSessions[0].ID)
	}
	if stats[""] == nil || stats[""].TotalSessions != 1 {
		t.Fatalf("no-mode stat = %+v", stats[""])
	}

	// CountSessionsByMode (named and no-mode).
	if n, err := s.CountSessionsByMode("dev"); err != nil || n != 2 {
		t.Fatalf("CountSessionsByMode(dev) = %d, %v", n, err)
	}
	if n, err := s.CountSessionsByMode(""); err != nil || n != 1 {
		t.Fatalf("CountSessionsByMode('') = %d, %v", n, err)
	}

	// RecentSessionsByMode (named with limit, no-mode with default limit<=0).
	recentDev, err := s.RecentSessionsByMode("dev", 1)
	if err != nil || len(recentDev) != 1 || recentDev[0].ID != "dev-2" {
		t.Fatalf("RecentSessionsByMode(dev, 1) = %+v, err=%v", recentDev, err)
	}
	recentPlain, err := s.RecentSessionsByMode("", 0)
	if err != nil || len(recentPlain) != 1 || recentPlain[0].ID != "plain-1" {
		t.Fatalf("RecentSessionsByMode('', 0) = %+v, err=%v", recentPlain, err)
	}

	// ListSentinelAlertsSince (both valid JSON and malformed JSON fallback, newest-first).
	alerts, err := s.ListSentinelAlertsSince(now.Add(-24*time.Hour), 0)
	if err != nil {
		t.Fatalf("ListSentinelAlertsSince: %v", err)
	}
	if len(alerts) != 2 {
		t.Fatalf("expected 2 recent alerts, got %d: %+v", len(alerts), alerts)
	}
	if alerts[0].SessionID != "audit-1" || alerts[0].ModeName != "audit" || alerts[0].Message != "not-json-alert" {
		t.Errorf("newest malformed alert = %+v", alerts[0])
	}
	if alerts[1].SessionID != "dev-2" || alerts[1].Rule != "loop" || alerts[1].Severity != "warn" || alerts[1].Message != "repeating call" {
		t.Errorf("second parsed alert = %+v", alerts[1])
	}
}

func TestFileCheckpoints_InsertListAndLatest(t *testing.T) {
	s := newTestStore(t)

	// Empty table -> "" with nil error.
	latest, err := s.LatestCheckpointSession()
	if err != nil || latest != "" {
		t.Fatalf("LatestCheckpointSession empty = %q, %v", latest, err)
	}

	t1 := time.Unix(1_700_000_100, 0).UTC()
	t2 := time.Unix(1_700_000_200, 0).UTC()

	id1, err := s.InsertFileCheckpoint(FileCheckpoint{
		SessionID: "cp-s1", SubtaskID: "st-1", Ts: t1,
		Tool: "write_file", Path: "a.go", Workdir: "/repo", Existed: true, BeforeRef: "blob:1",
	})
	if err != nil || id1 <= 0 {
		t.Fatalf("InsertFileCheckpoint 1: id=%d err=%v", id1, err)
	}
	// Zero Ts should default to time.Now(), Existed=false should round-trip as false, seq should be 2.
	id2, err := s.InsertFileCheckpoint(FileCheckpoint{
		SessionID: "cp-s1", Tool: "write_file", Path: "b.go", Workdir: "/repo", Existed: false,
	})
	if err != nil || id2 <= id1 {
		t.Fatalf("InsertFileCheckpoint 2: id=%d err=%v", id2, err)
	}
	// Earlier timestamp on another session so cp-s1 (with time.Now()) wins latest.
	if _, err := s.InsertFileCheckpoint(FileCheckpoint{
		SessionID: "cp-s2", Ts: t2, Tool: "edit_file", Path: "c.go", Workdir: "/repo", Existed: true, BeforeRef: "blob:3",
	}); err != nil {
		t.Fatalf("InsertFileCheckpoint 3: %v", err)
	}

	cps, err := s.ListFileCheckpoints("cp-s1")
	if err != nil {
		t.Fatalf("ListFileCheckpoints: %v", err)
	}
	if len(cps) != 2 {
		t.Fatalf("len(cps) = %d, want 2", len(cps))
	}
	if cps[0].Seq != 1 || !cps[0].Existed || cps[0].BeforeRef != "blob:1" || cps[0].SubtaskID != "st-1" {
		t.Errorf("cp[0] = %+v", cps[0])
	}
	if cps[1].Seq != 2 || cps[1].Existed || cps[1].Ts.IsZero() {
		t.Errorf("cp[1] = %+v", cps[1])
	}

	latest, err = s.LatestCheckpointSession()
	if err != nil || latest != "cp-s1" {
		t.Fatalf("LatestCheckpointSession = %q, %v; want cp-s1", latest, err)
	}
}

func TestSuspendedRuns_CRUDAndActionLookup(t *testing.T) {
	s := newTestStore(t)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	dl := now.Add(24 * time.Hour)

	// Validation checks.
	if err := s.SaveSuspendedRun(SuspendedRun{Kind: "dag", ActionID: "a1"}); err == nil {
		t.Error("expected error on missing session_id")
	}
	if err := s.SaveSuspendedRun(SuspendedRun{SessionID: "s1", Kind: "invalid", ActionID: "a1"}); err == nil {
		t.Error("expected error on invalid kind")
	}
	if err := s.SaveSuspendedRun(SuspendedRun{SessionID: "s1", Kind: "dag"}); err == nil {
		t.Error("expected error on missing action_id")
	}

	// Save a DAG run with deadline and a Reflector run without deadline.
	if err := s.SaveSuspendedRun(SuspendedRun{
		SessionID:  "sess-dag-1",
		Kind:       "dag",
		ActionID:   "act-dag-1",
		StateJSON:  `{"wave":2}`,
		DeadlineAt: &dl,
		CreatedAt:  now,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("SaveSuspendedRun(dag): %v", err)
	}
	if err := s.SaveSuspendedRun(SuspendedRun{
		SessionID: "sess-ref-1",
		Kind:      "reflector",
		ActionID:  "act-ref-1",
		StateJSON: `{"iteration":2}`,
		CreatedAt: now.Add(time.Minute),
		UpdatedAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("SaveSuspendedRun(reflector): %v", err)
	}

	got, err := s.GetSuspendedRun("sess-dag-1")
	if err != nil {
		t.Fatalf("GetSuspendedRun: %v", err)
	}
	if got.Kind != "dag" || got.ActionID != "act-dag-1" || got.StateJSON != `{"wave":2}` || got.DeadlineAt == nil || !got.DeadlineAt.Equal(dl) {
		t.Fatalf("GetSuspendedRun mismatch: %+v", got)
	}

	byAct, err := s.GetSuspendedRunByAction("act-ref-1")
	if err != nil {
		t.Fatalf("GetSuspendedRunByAction: %v", err)
	}
	if byAct.SessionID != "sess-ref-1" || byAct.Kind != "reflector" || byAct.DeadlineAt != nil {
		t.Fatalf("GetSuspendedRunByAction mismatch: %+v", byAct)
	}

	// Upsert updates state_json and action_id while preserving created_at.
	later := now.Add(5 * time.Minute)
	if err := s.SaveSuspendedRun(SuspendedRun{
		SessionID: "sess-dag-1",
		Kind:      "dag",
		ActionID:  "act-dag-2",
		StateJSON: `{"wave":3}`,
		CreatedAt: later,
		UpdatedAt: later,
	}); err != nil {
		t.Fatalf("SaveSuspendedRun(upsert): %v", err)
	}
	updated, err := s.GetSuspendedRun("sess-dag-1")
	if err != nil || updated.ActionID != "act-dag-2" || updated.StateJSON != `{"wave":3}` || !updated.CreatedAt.Equal(now) {
		t.Fatalf("upserted run = (%+v, %v)", updated, err)
	}

	// List all (newest first) and filtered by kind.
	all, err := s.ListSuspendedRuns("", 0, 0)
	if err != nil || len(all) != 2 || all[0].SessionID != "sess-dag-1" || all[1].SessionID != "sess-ref-1" {
		t.Fatalf("ListSuspendedRuns(all) = (%+v, %v)", all, err)
	}
	onlyRef, err := s.ListSuspendedRuns("reflector", 10, 0)
	if err != nil || len(onlyRef) != 1 || onlyRef[0].SessionID != "sess-ref-1" {
		t.Fatalf("ListSuspendedRuns(reflector) = (%+v, %v)", onlyRef, err)
	}

	// Delete is idempotent.
	if err := s.DeleteSuspendedRun("sess-dag-1"); err != nil {
		t.Fatalf("DeleteSuspendedRun: %v", err)
	}
	if err := s.DeleteSuspendedRun("sess-dag-1"); err != nil {
		t.Fatalf("DeleteSuspendedRun(second): %v", err)
	}
	if _, err := s.GetSuspendedRun("sess-dag-1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected ErrNoRows after delete, got %v", err)
	}
}

func TestNodeCache_PutGetExpiryAndPrune(t *testing.T) {
	s := newTestStore(t)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	if err := s.PutNodeCache(NodeCacheEntry{CacheKey: "", OutputBlobID: "b1", ExpiresAt: now.Add(time.Hour)}); err == nil {
		t.Error("expected error on empty cache_key")
	}
	if err := s.PutNodeCache(NodeCacheEntry{CacheKey: "k1", OutputBlobID: "", ExpiresAt: now.Add(time.Hour)}); err == nil {
		t.Error("expected error on empty output_blob_id")
	}
	if err := s.PutNodeCache(NodeCacheEntry{CacheKey: "k1", OutputBlobID: "b1"}); err == nil {
		t.Error("expected error on zero expires_at")
	}

	if err := s.PutNodeCache(NodeCacheEntry{
		CacheKey:     "sha256:fresh",
		OutputBlobID: "/blobs/fresh.txt",
		Provider:     "claude",
		Model:        "sonnet",
		ExpiresAt:    now.Add(30 * time.Minute),
		CreatedAt:    now,
	}); err != nil {
		t.Fatalf("PutNodeCache(fresh): %v", err)
	}
	if err := s.PutNodeCache(NodeCacheEntry{
		CacheKey:     "sha256:expired",
		OutputBlobID: "/blobs/old.txt",
		Provider:     "codex",
		ExpiresAt:    now.Add(-time.Minute),
		CreatedAt:    now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("PutNodeCache(expired): %v", err)
	}

	// Hit on fresh entry.
	got, hit, err := s.GetNodeCache("sha256:fresh", now)
	if err != nil || !hit || got.OutputBlobID != "/blobs/fresh.txt" || got.Provider != "claude" || got.Model != "sonnet" {
		t.Fatalf("GetNodeCache(fresh) = (%+v, %v, %v)", got, hit, err)
	}
	// Miss on expired entry.
	if _, hit, err := s.GetNodeCache("sha256:expired", now); err != nil || hit {
		t.Fatalf("GetNodeCache(expired) = (hit=%v, err=%v), want miss", hit, err)
	}
	// Miss on unknown key.
	if _, hit, err := s.GetNodeCache("sha256:missing", now); err != nil || hit {
		t.Fatalf("GetNodeCache(missing) = (hit=%v, err=%v), want miss", hit, err)
	}

	// Prune removes expired entry while preserving fresh entry.
	pruned, err := s.PruneNodeCache(now)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneNodeCache = (%d, %v), want (1, nil)", pruned, err)
	}
	if _, hit, err := s.GetNodeCache("sha256:fresh", now); err != nil || !hit {
		t.Fatalf("fresh entry should remain after prune: hit=%v err=%v", hit, err)
	}
}

func TestA2ATasks_CRUDFilterAndPagination(t *testing.T) {
	s := newTestStore(t)
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	if err := s.SaveA2ATask(A2ATaskRow{State: "working"}); err == nil {
		t.Error("expected error on missing task_id")
	}
	if err := s.SaveA2ATask(A2ATaskRow{TaskID: "t1"}); err == nil {
		t.Error("expected error on missing state")
	}

	rows := []A2ATaskRow{
		{TaskID: "t1", ContextID: "ctx-a", State: "working", PayloadJSON: `{"id":"t1","status":{"state":"working"}}`, UpdatedAt: t0},
		{TaskID: "t2", ContextID: "ctx-a", State: "completed", PayloadJSON: `{"id":"t2","status":{"state":"completed"}}`, UpdatedAt: t0.Add(time.Minute)},
		{TaskID: "t3", ContextID: "ctx-b", State: "completed", PayloadJSON: `{"id":"t3","status":{"state":"completed"}}`, UpdatedAt: t0.Add(2 * time.Minute)},
	}
	for _, r := range rows {
		if err := s.SaveA2ATask(r); err != nil {
			t.Fatalf("SaveA2ATask(%s): %v", r.TaskID, err)
		}
	}

	got, err := s.GetA2ATask("t2")
	if err != nil || got.ContextID != "ctx-a" || got.State != "completed" || got.PayloadJSON != rows[1].PayloadJSON {
		t.Fatalf("GetA2ATask(t2) = (%+v, %v)", got, err)
	}

	// Update state via SaveA2ATask upsert.
	if err := s.SaveA2ATask(A2ATaskRow{
		TaskID:      "t1",
		ContextID:   "ctx-a",
		State:       "canceled",
		PayloadJSON: `{"id":"t1","status":{"state":"canceled"}}`,
		UpdatedAt:   t0.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("SaveA2ATask(update t1): %v", err)
	}

	// List all ordered newest-first -> t1, t3, t2.
	all, err := s.ListA2ATasks("", "", 0, 0)
	if err != nil || len(all) != 3 || all[0].TaskID != "t1" || all[1].TaskID != "t3" || all[2].TaskID != "t2" {
		t.Fatalf("ListA2ATasks(all) = (%+v, %v)", all, err)
	}
	// Filter by contextID.
	ctxA, err := s.ListA2ATasks("ctx-a", "", 0, 0)
	if err != nil || len(ctxA) != 2 || ctxA[0].TaskID != "t1" || ctxA[1].TaskID != "t2" {
		t.Fatalf("ListA2ATasks(ctx-a) = (%+v, %v)", ctxA, err)
	}
	// Filter by state + limit.
	completed, err := s.ListA2ATasks("", "completed", 1, 0)
	if err != nil || len(completed) != 1 || completed[0].TaskID != "t3" {
		t.Fatalf("ListA2ATasks(completed, 1) = (%+v, %v)", completed, err)
	}

	// Delete and verify gone.
	if err := s.DeleteA2ATask("t2"); err != nil {
		t.Fatalf("DeleteA2ATask(t2): %v", err)
	}
	if _, err := s.GetA2ATask("t2"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected ErrNoRows after delete, got %v", err)
	}
}
