package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
)

// seedCrashedRun creates a session that died mid-flight: two completed
// subtasks with results, one that was still running at crash, one never
// started. Prompt blobs are written for all four so re-run recovery has
// real prompts to read. Returns the session id.
func seedCrashedRun(t *testing.T, deps Deps) string {
	t.Helper()
	const sessionID = "crashed-1"
	if err := deps.Store.CreateSession(store.Session{
		ID: sessionID, Goal: "build the report", Worker: "worker",
		Planner: "worker", Status: "failed", CreatedAt: time.Now().Add(-time.Hour),
		ModeName: "dev",
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	type row struct {
		id, spec, title, prompt, status, result string
	}
	rows := []row{
		{"st-a", "s1", "gather data", "prompt: gather the data", "completed", "the gathered data"},
		{"st-b", "s2", "analyze", "prompt: analyze it", "completed", "the analysis"},
		{"st-c", "s3", "draft report", "prompt: draft the report", "running", ""},
		{"st-d", "s4", "review", "prompt: review the draft", "pending", ""},
	}
	start := time.Now().Add(-30 * time.Minute)
	done := time.Now().Add(-20 * time.Minute)
	for i, r := range rows {
		promptRef, err := deps.Blobs.Put([]byte(r.prompt), "txt")
		if err != nil {
			t.Fatalf("blob put: %v", err)
		}
		if err := deps.Store.CreateSubtask(store.Subtask{
			ID: r.id, SessionID: sessionID, Ord: i, SpecID: r.spec,
			Title: r.title, PromptRef: promptRef, Worker: "worker", Status: "pending",
		}); err != nil {
			t.Fatalf("CreateSubtask(%s): %v", r.id, err)
		}
		switch r.status {
		case "completed":
			if err := deps.Store.UpdateSubtask(store.Subtask{
				ID: r.id, Status: "completed",
				StartedAt: &start, CompletedAt: &done, ResultText: r.result,
			}); err != nil {
				t.Fatalf("UpdateSubtask(%s): %v", r.id, err)
			}
		case "running":
			if err := deps.Store.UpdateSubtask(store.Subtask{
				ID: r.id, Status: "running", StartedAt: &start,
			}); err != nil {
				t.Fatalf("UpdateSubtask(%s): %v", r.id, err)
			}
		}
	}
	return sessionID
}

func TestBuildResumeRunRequest_PreservesDAGTopologyGatesAndUntruncatedBlobs(t *testing.T) {
	deps := newTestDeps(t)
	const sessionID = "crashed-dag-1"
	if err := deps.Store.CreateSession(store.Session{
		ID: sessionID, Goal: "ship feature", Worker: "worker",
		Planner: "worker", Status: "failed", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	longOut := strings.Repeat("A", 12000) // exceeds 8,000-char ResultText truncation
	resRef, _ := deps.Blobs.Put([]byte(longOut), "txt")
	p1, _ := deps.Blobs.Put([]byte("step 1"), "txt")
	p2, _ := deps.Blobs.Put([]byte("step 2"), "txt")
	p3, _ := deps.Blobs.Put([]byte("step 3"), "txt")

	spec1 := SubtaskSpec{ID: "s1", Title: "design", Prompt: "step 1"}
	spec2 := SubtaskSpec{ID: "s2", Title: "code", Prompt: "step 2", Needs: []string{"s1"}, Gate: &Gate{Cmd: "go test ./...", RetryProducer: true}}
	spec3 := SubtaskSpec{ID: "s3", Title: "docs", Prompt: "step 3", Needs: []string{"s2"}}

	now := time.Now()
	_ = deps.Store.CreateSubtask(store.Subtask{ID: "id1", SessionID: sessionID, Ord: 0, SpecID: "s1", Title: "design", PromptRef: p1, Worker: "worker", Status: "pending", MetaJSON: subtaskSpecMeta(spec1)})
	_ = deps.Store.UpdateSubtask(store.Subtask{ID: "id1", Status: "completed", StartedAt: &now, CompletedAt: &now, ResultText: Truncate(longOut, 8000), MetaJSON: subtaskFullMeta(spec1, 10, 20, 0, 0, resRef)})

	_ = deps.Store.CreateSubtask(store.Subtask{ID: "id2", SessionID: sessionID, Ord: 1, SpecID: "s2", Title: "code", PromptRef: p2, Worker: "worker", Status: "pending", MetaJSON: subtaskSpecMeta(spec2)})
	// Simulate crash after marking s2 running (with empty MetaJSON on UpdateSubtask!).
	_ = deps.Store.UpdateSubtask(store.Subtask{ID: "id2", Status: "running", StartedAt: &now})

	_ = deps.Store.CreateSubtask(store.Subtask{ID: "id3", SessionID: sessionID, Ord: 2, SpecID: "s3", Title: "docs", PromptRef: p3, Worker: "worker", Status: "pending", MetaJSON: subtaskSpecMeta(spec3)})

	req, info, err := BuildResumeRunRequest(deps.Store, deps.Blobs, sessionID)
	if err != nil {
		t.Fatalf("BuildResumeRunRequest: %v", err)
	}
	if info.Completed != 1 || info.Rerun != 2 {
		t.Fatalf("info = %+v", info)
	}
	if req.Strategy != "dag" {
		t.Errorf("Strategy = %q, want dag", req.Strategy)
	}
	if len(req.PriorOutcomes) != 1 || len(req.PriorOutcomes[0].Result) != 12000 {
		t.Errorf("expected untruncated 12000-char PriorOutcome from result_ref blob, got len=%d", len(req.PriorOutcomes[0].Result))
	}
	// s2 depended on completed s1 -> Needs=[], PriorNeeds=["s1"], Gate preserved!
	if len(req.PreSetSubtasks[0].Needs) != 0 || len(req.PreSetSubtasks[0].PriorNeeds) != 1 || req.PreSetSubtasks[0].PriorNeeds[0] != "s1" {
		t.Errorf("s2 needs/priorNeeds wrong: %+v", req.PreSetSubtasks[0])
	}
	if req.PreSetSubtasks[0].Gate == nil || req.PreSetSubtasks[0].Gate.Cmd != "go test ./..." {
		t.Errorf("s2 gate lost after running update: %+v", req.PreSetSubtasks[0].Gate)
	}
	// s3 still depends on uncompleted s2 -> Needs=["s2"]!
	if len(req.PreSetSubtasks[1].Needs) != 1 || req.PreSetSubtasks[1].Needs[0] != "s2" {
		t.Errorf("s3 needs wrong: %+v", req.PreSetSubtasks[1].Needs)
	}
}

func TestBuildResumeRunRequest_SplitsCompletedAndRemainder(t *testing.T) {
	deps := newTestDeps(t)
	sessionID := seedCrashedRun(t, deps)

	req, info, err := BuildResumeRunRequest(deps.Store, deps.Blobs, sessionID)
	if err != nil {
		t.Fatalf("BuildResumeRunRequest: %v", err)
	}
	if info.Completed != 2 || info.Rerun != 2 {
		t.Errorf("info = %+v, want Completed=2 Rerun=2", info)
	}
	if req.Goal != "build the report" || req.WorkerName != "worker" || req.ModeName != "dev" {
		t.Errorf("recovered identity wrong: %+v", req)
	}
	if req.ResumedFromSession != sessionID {
		t.Errorf("ResumedFromSession = %q", req.ResumedFromSession)
	}
	if len(req.PriorOutcomes) != 2 || req.PriorOutcomes[0].Result != "the gathered data" {
		t.Errorf("prior outcomes wrong: %+v", req.PriorOutcomes)
	}
	if len(req.PreSetSubtasks) != 2 {
		t.Fatalf("preset subtasks = %d, want 2", len(req.PreSetSubtasks))
	}
	// Prompts must come back from the blobs verbatim.
	if req.PreSetSubtasks[0].Prompt != "prompt: draft the report" {
		t.Errorf("recovered prompt = %q", req.PreSetSubtasks[0].Prompt)
	}
}

func TestBuildResumeRunRequest_RejectsCompletedSession(t *testing.T) {
	deps := newTestDeps(t)
	if err := deps.Store.CreateSession(store.Session{
		ID: "done-1", Goal: "g", Worker: "w", Status: "completed", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	_, _, err := BuildResumeRunRequest(deps.Store, deps.Blobs, "done-1")
	if err == nil || !strings.Contains(err.Error(), "already completed") {
		t.Fatalf("expected already-completed error, got %v", err)
	}
}

func TestBuildResumeRunRequest_UnknownSession(t *testing.T) {
	deps := newTestDeps(t)
	_, _, err := BuildResumeRunRequest(deps.Store, deps.Blobs, "ghost")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not-found error, got %v", err)
	}
}

func TestBuildResumeRunRequest_NothingToRerun(t *testing.T) {
	deps := newTestDeps(t)
	// Failed session whose only subtask completed: synthesis was the
	// failure. Must point the operator at `uta resume`, not re-run.
	if err := deps.Store.CreateSession(store.Session{
		ID: "synth-fail", Goal: "g", Worker: "w", Status: "failed", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	ref, _ := deps.Blobs.Put([]byte("p"), "txt")
	if err := deps.Store.CreateSubtask(store.Subtask{
		ID: "st-1", SessionID: "synth-fail", Ord: 0, SpecID: "s1",
		Title: "t", PromptRef: ref, Worker: "w", Status: "pending",
	}); err != nil {
		t.Fatalf("CreateSubtask: %v", err)
	}
	start, done := time.Now(), time.Now()
	if err := deps.Store.UpdateSubtask(store.Subtask{
		ID: "st-1", Status: "completed", StartedAt: &start, CompletedAt: &done, ResultText: "r",
	}); err != nil {
		t.Fatalf("UpdateSubtask: %v", err)
	}
	_, _, err := BuildResumeRunRequest(deps.Store, deps.Blobs, "synth-fail")
	if err == nil || !strings.Contains(err.Error(), "no unfinished subtasks") {
		t.Fatalf("expected nothing-to-rerun error, got %v", err)
	}
}

// TestResumeRun_EndToEnd drives the full loop: seed a crashed session,
// build the resume request, run it against a fake provider, and assert
// (a) only the 2 unfinished subtasks were executed, (b) the synthesis
// prompt contained ALL FOUR results — recovered and fresh.
func TestResumeRun_EndToEnd(t *testing.T) {
	deps := newTestDeps(t)
	sessionID := seedCrashedRun(t, deps)

	var executedPrompts []string
	var synthPrompt string
	worker := &fakeProvider{
		name: "worker",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			if strings.Contains(prompt, "synthesis step") {
				synthPrompt = prompt
				return provider.RunResult{FinalText: "the final report"}, nil
			}
			executedPrompts = append(executedPrompts, prompt)
			return provider.RunResult{FinalText: "fresh result for: " + prompt}, nil
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	req, _, err := BuildResumeRunRequest(deps.Store, deps.Blobs, sessionID)
	if err != nil {
		t.Fatalf("BuildResumeRunRequest: %v", err)
	}
	req.SubtaskTimeout = 30 * time.Second
	req.RunTimeout = time.Minute

	res, err := New(deps).Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "completed" {
		t.Errorf("status = %q", res.Status)
	}
	if len(executedPrompts) != 2 {
		t.Errorf("executed %d subtask prompts, want 2 (completed ones must not re-run): %v",
			len(executedPrompts), executedPrompts)
	}
	for _, leak := range []string{"prompt: gather the data", "prompt: analyze it"} {
		for _, p := range executedPrompts {
			if p == leak {
				t.Errorf("completed subtask re-executed: %q", leak)
			}
		}
	}
	// Synthesis must see recovered + fresh results.
	for _, want := range []string{"the gathered data", "the analysis", "fresh result for"} {
		if !strings.Contains(synthPrompt, want) {
			t.Errorf("synthesis prompt missing %q", want)
		}
	}
	// Provenance: the new session's meta links back.
	sess, err := deps.Store.GetSession(res.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if !strings.Contains(sess.MetaJSON, sessionID) {
		t.Errorf("meta_json missing resumed_from link: %q", sess.MetaJSON)
	}
}

func TestBuildResumeRunRequest_FailsClosedOnMissingPromptBlob(t *testing.T) {
	deps := newTestDeps(t)
	const sessionID = "crashed-missing-blob"
	if err := deps.Store.CreateSession(store.Session{
		ID: sessionID, Goal: "ship feature", Worker: "worker",
		Planner: "worker", Status: "failed", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	p1, _ := deps.Blobs.Put([]byte("step 1"), "txt")
	p2, _ := deps.Blobs.Put([]byte("step 2"), "txt")
	p3, _ := deps.Blobs.Put([]byte("step 3"), "txt")

	spec1 := SubtaskSpec{ID: "s1", Title: "design", Prompt: "step 1"}
	spec2 := SubtaskSpec{ID: "s2", Title: "code", Prompt: "step 2", Needs: []string{"s1"}}
	spec3 := SubtaskSpec{ID: "s3", Title: "docs", Prompt: "step 3", Needs: []string{"s2"}}

	now := time.Now()
	_ = deps.Store.CreateSubtask(store.Subtask{ID: "mb1", SessionID: sessionID, Ord: 0, SpecID: "s1", Title: "design", PromptRef: p1, Worker: "worker", Status: "pending", MetaJSON: subtaskSpecMeta(spec1)})
	_ = deps.Store.UpdateSubtask(store.Subtask{ID: "mb1", Status: "completed", StartedAt: &now, CompletedAt: &now, ResultText: "done"})
	_ = deps.Store.CreateSubtask(store.Subtask{ID: "mb2", SessionID: sessionID, Ord: 1, SpecID: "s2", Title: "code", PromptRef: p2, Worker: "worker", Status: "pending", MetaJSON: subtaskSpecMeta(spec2)})
	_ = deps.Store.CreateSubtask(store.Subtask{ID: "mb3", SessionID: sessionID, Ord: 2, SpecID: "s3", Title: "docs", PromptRef: p3, Worker: "worker", Status: "pending", MetaJSON: subtaskSpecMeta(spec3)})

	// Delete s2's prompt blob so s2 cannot be re-run. BuildResumeRunRequest must
	// fail closed rather than dropping s2 from s3.Needs and running s3 on missing
	// upstream work.
	if err := deps.Blobs.Delete(p2); err != nil {
		t.Fatalf("Blobs.Delete(%s): %v", p2, err)
	}

	_, _, err := BuildResumeRunRequest(deps.Store, deps.Blobs, sessionID)
	if err == nil {
		t.Fatal("expected BuildResumeRunRequest to fail closed when pending subtask prompt blob is missing, got nil")
	}
	if !strings.Contains(err.Error(), "prompt blob missing") || !strings.Contains(err.Error(), "s2") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBuildResumeRunRequest_FailsClosedOnEmptyPromptBlob(t *testing.T) {
	deps := newTestDeps(t)
	const sessionID = "crashed-empty-blob"
	if err := deps.Store.CreateSession(store.Session{
		ID: sessionID, Goal: "ship", Worker: "worker", Status: "failed", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	emptyRef, _ := deps.Blobs.Put([]byte("   \n\t  "), "txt")
	_ = deps.Store.CreateSubtask(store.Subtask{
		ID: "eb1", SessionID: sessionID, Ord: 0, SpecID: "s1",
		Title: "empty", PromptRef: emptyRef, Worker: "worker", Status: "pending",
	})

	_, _, err := BuildResumeRunRequest(deps.Store, deps.Blobs, sessionID)
	if err == nil || !strings.Contains(err.Error(), "prompt blob is empty") {
		t.Fatalf("expected fail-closed empty prompt error, got %v", err)
	}
}

func TestBuildResumeRunRequest_FailsClosedOnMissingUpstreamDependency(t *testing.T) {
	deps := newTestDeps(t)
	const sessionID = "crashed-missing-dep"
	if err := deps.Store.CreateSession(store.Session{
		ID: sessionID, Goal: "ship", Worker: "worker", Status: "failed", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	p1, _ := deps.Blobs.Put([]byte("step downstream"), "txt")
	spec := SubtaskSpec{ID: "s2", Title: "downstream", Prompt: "step downstream", Needs: []string{"ghost-upstream"}}
	_ = deps.Store.CreateSubtask(store.Subtask{
		ID: "md1", SessionID: sessionID, Ord: 0, SpecID: "s2",
		Title: "downstream", PromptRef: p1, Worker: "worker", Status: "pending",
		MetaJSON: subtaskSpecMeta(spec),
	})

	_, _, err := BuildResumeRunRequest(deps.Store, deps.Blobs, sessionID)
	if err == nil || !strings.Contains(err.Error(), "missing upstream subtask") || !strings.Contains(err.Error(), "ghost-upstream") {
		t.Fatalf("expected fail-closed missing upstream error, got %v", err)
	}
}
