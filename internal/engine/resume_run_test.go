package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/hitl"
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

func TestBuildResumeRunRequest_SynthesisOnlyCrashRecovery(t *testing.T) {
	deps := newTestDeps(t)
	// Failed session whose subtasks all completed: crash occurred during final
	// synthesis. BuildResumeRunRequest must return a synthesis-only RunRequest
	// instead of an error, preserving untruncated blob results.
	if err := deps.Store.CreateSession(store.Session{
		ID: "synth-fail", Goal: "produce final summary", Worker: "worker", Status: "failed", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	longOut := strings.Repeat("Z", 9500)
	resRef, _ := deps.Blobs.Put([]byte(longOut), "txt")
	pRef, _ := deps.Blobs.Put([]byte("p"), "txt")
	spec := SubtaskSpec{ID: "s1", Title: "gather", Prompt: "p"}
	if err := deps.Store.CreateSubtask(store.Subtask{
		ID: "st-1", SessionID: "synth-fail", Ord: 0, SpecID: "s1",
		Title: "gather", PromptRef: pRef, Worker: "worker", Status: "pending",
		MetaJSON: subtaskSpecMeta(spec),
	}); err != nil {
		t.Fatalf("CreateSubtask: %v", err)
	}
	start, done := time.Now(), time.Now()
	if err := deps.Store.UpdateSubtask(store.Subtask{
		ID: "st-1", Status: "completed", StartedAt: &start, CompletedAt: &done,
		ResultText: Truncate(longOut, 8000),
		MetaJSON:   subtaskFullMeta(spec, 5, 5, 0, 0, resRef),
	}); err != nil {
		t.Fatalf("UpdateSubtask: %v", err)
	}

	req, info, err := BuildResumeRunRequest(deps.Store, deps.Blobs, "synth-fail")
	if err != nil {
		t.Fatalf("BuildResumeRunRequest: %v", err)
	}
	if !info.SynthesisOnly || info.Kind != "synthesis" || info.Completed != 1 || info.Rerun != 0 {
		t.Fatalf("unexpected info: %+v", info)
	}
	if !req.SynthesisOnly || len(req.PreSetSubtasks) != 0 || len(req.PriorOutcomes) != 1 || len(req.PriorOutcomes[0].Result) != 9500 {
		t.Fatalf("unexpected synthesis-only req: %+v", req)
	}

	var calls int
	var gotSynthPrompt string
	worker := &fakeProvider{
		name: "worker",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			calls++
			gotSynthPrompt = prompt
			return provider.RunResult{FinalText: "recovered synthesis answer"}, nil
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatal(err)
	}

	res, err := New(deps).Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run(synthesis-only): %v", err)
	}
	if res.Status != "completed" || res.FinalAnswer != "recovered synthesis answer" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if calls != 1 {
		t.Fatalf("expected exactly 1 provider call (synthesis only), got %d", calls)
	}
	if !strings.Contains(gotSynthPrompt, "synthesis step") || !strings.Contains(gotSynthPrompt, strings.Repeat("Z", 100)) {
		t.Fatalf("synthesis prompt missing expected content")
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

func TestDAG_SuspendOnHITL_ZeroProcessCheckpointAndResume(t *testing.T) {
	deps := newTestDeps(t)
	stateDir := t.TempDir()

	var s1Calls, s2Calls, s3Calls atomic.Int32
	worker := &fakeProvider{
		name: "worker",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			switch {
			case strings.Contains(prompt, "STEP_ONE"):
				s1Calls.Add(1)
				return provider.RunResult{FinalText: "one-output"}, nil
			case strings.Contains(prompt, "STEP_TWO"):
				s2Calls.Add(1)
				events <- provider.Event{
					Kind:    provider.EventToolCall,
					Payload: []byte(`{"name":"Bash","input":{"command":"git push origin main"}}`),
				}
				return provider.RunResult{FinalText: "two-pushed"}, nil
			case strings.Contains(prompt, "STEP_THREE"):
				s3Calls.Add(1)
				return provider.RunResult{FinalText: "three-final"}, nil
			default:
				return provider.RunResult{FinalText: "ok"}, nil
			}
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatal(err)
	}

	sup := New(deps)
	res1, err1 := sup.Run(context.Background(), RunRequest{
		Goal:          "deploy pipeline",
		WorkerName:    "worker",
		Strategy:      "dag",
		SkipSynthesis: true,
		SuspendOnHITL: true,
		HITLStateDir:  stateDir,
		HITLDeadline:  time.Hour,
		HITLTriggers:  []string{"Bash(* push *)"},
		HITLSeverity:  "high",
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "build", Prompt: "STEP_ONE"},
			{ID: "s2", Title: "push", Prompt: "STEP_TWO", Needs: []string{"s1"}},
			{ID: "s3", Title: "verify", Prompt: "STEP_THREE", Needs: []string{"s2"}},
		},
	})
	if err1 == nil {
		t.Fatalf("expected *ErrRunSuspended, got nil (res=%+v)", res1)
	}
	var susp *ErrRunSuspended
	if !errors.As(err1, &susp) || !errors.Is(err1, ErrSuspended) {
		t.Fatalf("expected ErrRunSuspended/ErrSuspended, got %T: %v", err1, err1)
	}
	if susp.SessionID != res1.SessionID || susp.ActionID == "" || susp.Kind != "dag" || susp.Deadline.IsZero() {
		t.Fatalf("unexpected ErrRunSuspended fields: %+v", susp)
	}
	if res1.Status != "awaiting_signature" {
		t.Fatalf("status = %q, want awaiting_signature", res1.Status)
	}
	if s1Calls.Load() != 1 || s3Calls.Load() != 0 {
		t.Fatalf("expected s1=1 s3=0 before resume, got s1=%d s2=%d s3=%d", s1Calls.Load(), s2Calls.Load(), s3Calls.Load())
	}

	// Verify durable suspended_runs row and pending HITL file exist.
	sr, err := deps.Store.GetSuspendedRunByAction(susp.ActionID)
	if err != nil || sr.SessionID != res1.SessionID || sr.Kind != "dag" {
		t.Fatalf("GetSuspendedRunByAction = (%+v, %v)", sr, err)
	}
	pending, err := hitl.ReadPendingAction(hitl.SessionDir(stateDir, res1.SessionID), susp.ActionID)
	if err != nil || pending == nil || pending.ActionID != susp.ActionID {
		t.Fatalf("ReadPendingAction = (%+v, %v)", pending, err)
	}

	// Resuming before approval returns *ErrRunSuspended again without calling provider.
	if _, errPending := sup.ResumeDAG(context.Background(), res1.SessionID, nil); !errors.Is(errPending, ErrSuspended) {
		t.Fatalf("expected ErrSuspended before approval, got %v", errPending)
	}
	if s1Calls.Load() != 1 || s3Calls.Load() != 0 {
		t.Fatalf("resume before approval should not execute subtasks")
	}

	// Approve the pending HITL action and resume.
	if err := hitl.WriteApproval(hitl.SessionDir(stateDir, res1.SessionID), susp.ActionID); err != nil {
		t.Fatalf("WriteApproval: %v", err)
	}
	res2, err2 := sup.ResumeDAG(context.Background(), res1.SessionID, nil)
	if err2 != nil {
		t.Fatalf("ResumeDAG after approval: %v", err2)
	}
	if res2.Status != "completed" {
		t.Fatalf("resumed status = %q, want completed", res2.Status)
	}
	// s1 must NOT have re-run; s3 must have run once.
	if s1Calls.Load() != 1 || s3Calls.Load() != 1 {
		t.Fatalf("expected s1=1 s3=1 after resume, got s1=%d s2=%d s3=%d", s1Calls.Load(), s2Calls.Load(), s3Calls.Load())
	}
	for _, want := range []string{"one-output", "two-pushed", "three-final"} {
		if !strings.Contains(res2.FinalAnswer, want) {
			t.Errorf("FinalAnswer missing %q:\n%s", want, res2.FinalAnswer)
		}
	}
	// suspended_runs row must be cleaned up after consumption.
	if _, err := deps.Store.GetSuspendedRun(res1.SessionID); err == nil {
		t.Errorf("expected suspended_runs row to be deleted after resume")
	}
}

func TestDAG_SuspendOnHITL_DenialTerminatesWithoutRerun(t *testing.T) {
	deps := newTestDeps(t)
	stateDir := t.TempDir()
	var calls atomic.Int32
	worker := &fakeProvider{
		name: "worker",
		run: func(_ context.Context, _ string, _ provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			calls.Add(1)
			events <- provider.Event{
				Kind:    provider.EventToolCall,
				Payload: []byte(`{"name":"Bash","input":{"command":"helm deploy prod"}}`),
			}
			return provider.RunResult{FinalText: "deployed"}, nil
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatal(err)
	}

	sup := New(deps)
	res1, err1 := sup.Run(context.Background(), RunRequest{
		Goal:           "deploy",
		WorkerName:     "worker",
		Strategy:       "dag",
		SkipSynthesis:  true,
		SuspendOnHITL:  true,
		HITL:           &hitl.Gate{StateDir: stateDir, ForceAsync: true},
		HITLTriggers:   []string{"Bash(* deploy *)"},
		PreSetSubtasks: []SubtaskSpec{{ID: "s1", Title: "deploy", Prompt: "run deploy"}},
	})
	var susp *ErrRunSuspended
	if !errors.As(err1, &susp) {
		t.Fatalf("expected ErrRunSuspended, got %v", err1)
	}
	if err := hitl.WriteDenial(hitl.SessionDir(stateDir, res1.SessionID), susp.ActionID, "change freeze"); err != nil {
		t.Fatal(err)
	}
	res2, err2 := sup.ResumeDAG(context.Background(), res1.SessionID, nil)
	if !errors.Is(err2, ErrHITLDenied) || !strings.Contains(err2.Error(), "change freeze") {
		t.Fatalf("expected ErrHITLDenied with reason, got res=%+v err=%v", res2, err2)
	}
	if res2.Status != "hitl_denied" {
		t.Fatalf("status = %q, want hitl_denied", res2.Status)
	}
	if calls.Load() != 1 {
		t.Fatalf("provider should not re-run when denied, got %d calls", calls.Load())
	}
}

func TestReflector_SuspendOnHITL_AndResumePersistsIterationFindingsDraft(t *testing.T) {
	deps := newTestDeps(t)
	stateDir := t.TempDir()

	var criticCalls, reviserCalls atomic.Int32
	worker := &fakeProvider{
		name: "worker",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			if strings.HasPrefix(prompt, "You are the reviser") {
				reviserCalls.Add(1)
				events <- provider.Event{
					Kind:    provider.EventToolCall,
					Payload: []byte(`{"name":"Bash","input":{"command":"git push origin fix"}}`),
				}
				return provider.RunResult{FinalText: "draft-v1-patched"}, nil
			}
			n := criticCalls.Add(1)
			if n == 1 {
				return provider.RunResult{FinalText: `{"findings":[{"id":"f1","severity":"HIGH","title":"reentrancy"}]}`}, nil
			}
			return provider.RunResult{FinalText: `{"findings":[]}`}, nil
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatal(err)
	}

	sup := New(deps)
	res1, err1 := sup.RunReflector(context.Background(), ReflectorRequest{
		Goal:          "audit vault",
		InputSummary:  "contracts/Vault.sol",
		DefaultWorker: "worker",
		Critics:       []CriticSpec{{ID: "sec", Title: "Security", Prompt: "check reentrancy"}},
		Reviser:       &ReviserSpec{Prompt: "patch high findings"},
		MaxIterations: 3,
		StopWhen:      StopAtNoHigh,
		SuspendOnHITL: true,
		HITLStateDir:  stateDir,
		HITLDeadline:  2 * time.Hour,
		HITLTriggers:  []string{"Bash(* push *)"},
		HITLSeverity:  "high",
	})
	var susp *ErrRunSuspended
	if !errors.As(err1, &susp) || susp.Kind != "reflector" || susp.SessionID != res1.SessionID || susp.ActionID == "" {
		t.Fatalf("expected reflector ErrRunSuspended, got res=%+v err=%v", res1, err1)
	}
	if res1.Status != "awaiting_signature" || res1.Iterations != 1 {
		t.Fatalf("res1 = %+v", res1)
	}
	if criticCalls.Load() != 1 || reviserCalls.Load() != 1 {
		t.Fatalf("expected critic=1 reviser=1 before suspend, got critic=%d reviser=%d", criticCalls.Load(), reviserCalls.Load())
	}

	// BuildResumeRunRequest detects reflector session and exposes checkpoint info.
	_, runInfo, bErr := BuildResumeRunRequest(deps.Store, deps.Blobs, res1.SessionID)
	if bErr == nil || runInfo.Kind != "reflector" || runInfo.ReflectorCheckpoint == nil || runInfo.ReflectorCheckpoint.Iteration != 1 {
		t.Fatalf("expected reflector info from BuildResumeRunRequest, got info=%+v err=%v", runInfo, bErr)
	}

	// Approve and resume: iter 1 critics must NOT re-run; reviser completes draft,
	// then iter 2 critics run and find zero issues -> completed!
	if err := hitl.WriteApproval(hitl.SessionDir(stateDir, res1.SessionID), susp.ActionID); err != nil {
		t.Fatal(err)
	}
	res2, err2 := sup.ResumeReflector(context.Background(), res1.SessionID, nil)
	if err2 != nil {
		t.Fatalf("ResumeReflector: %v", err2)
	}
	if res2.Status != "completed" || res2.Iterations != 2 || res2.StoppedBecause != "no_high_findings" {
		t.Fatalf("unexpected resumed reflector result: %+v", res2)
	}
	if res2.CurrentDraft != "draft-v1-patched" {
		t.Errorf("CurrentDraft = %q, want draft-v1-patched", res2.CurrentDraft)
	}
	// Iter 1 critic ran once (before suspend) + Iter 2 critic ran once (after resume) = 2 total.
	if criticCalls.Load() != 2 {
		t.Errorf("expected 2 total critic calls (iter 1 not repeated), got %d", criticCalls.Load())
	}
	if reviserCalls.Load() != 2 {
		t.Errorf("expected 2 reviser calls (1 suspended + 1 resumed), got %d", reviserCalls.Load())
	}
}

func TestReflector_CrashRecoveryResumesAtNextIterationWithDraft(t *testing.T) {
	deps := newTestDeps(t)
	var criticCalls, reviserCalls atomic.Int32
	worker := &fakeProvider{
		name: "worker",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			if strings.HasPrefix(prompt, "You are the reviser") {
				reviserCalls.Add(1)
				return provider.RunResult{FinalText: "iter1-draft-fix"}, nil
			}
			n := criticCalls.Add(1)
			if n == 1 {
				return provider.RunResult{FinalText: `{"findings":[{"id":"f1","severity":"HIGH","title":"issue 1"}]}`}, nil
			}
			if n == 2 {
				// Simulate crash on iteration 2 critic (after iter 1 completed & checkpointed!).
				return provider.RunResult{}, errors.New("simulated worker crash")
			}
			// On resumed iteration 2, findings are clean.
			return provider.RunResult{FinalText: `{"findings":[]}`}, nil
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatal(err)
	}

	sup := New(deps)
	// First run: iter 1 succeeds + revises (persisting phase=iter_completed, currentDraft=iter1-draft-fix).
	// On iter 2, critic returns error (treated as 0 findings unless reviser fails; force a cancel/crash instead).
	ctx1, cancel1 := context.WithCancel(context.Background())
	var failAfterIter1 atomic.Bool
	worker.run = func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		if strings.HasPrefix(prompt, "You are the reviser") {
			reviserCalls.Add(1)
			if !failAfterIter1.Swap(true) {
				return provider.RunResult{FinalText: "iter1-draft-fix"}, nil
			}
			return provider.RunResult{}, errors.New("reviser crash on iter 2")
		}
		n := criticCalls.Add(1)
		if n <= 2 {
			return provider.RunResult{FinalText: `{"findings":[{"id":"f1","severity":"HIGH","title":"issue"}]}`}, nil
		}
		return provider.RunResult{FinalText: `{"findings":[]}`}, nil
	}
	res1, err1 := sup.RunReflector(ctx1, ReflectorRequest{
		Goal:          "audit",
		InputSummary:  "pkg/",
		DefaultWorker: "worker",
		Critics:       []CriticSpec{{ID: "c1", Prompt: "audit"}},
		Reviser:       &ReviserSpec{Prompt: "fix"},
		MaxIterations: 3,
		StopWhen:      StopAtNoHigh,
	})
	cancel1()
	if err1 == nil || res1.Status != "failed" {
		t.Fatalf("expected failed run on iter 2 reviser crash, got res=%+v err=%v", res1, err1)
	}
	if criticCalls.Load() != 2 || reviserCalls.Load() != 2 {
		t.Fatalf("before resume: critic=%d reviser=%d", criticCalls.Load(), reviserCalls.Load())
	}

	// Now fix reviser and resume: iter 2 critics already completed and saved phase="revise",
	// so ResumeReflector skips iter 2 critics, runs iter 2 reviser, then runs iter 3 critic (clean!).
	worker.run = func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		if strings.HasPrefix(prompt, "You are the reviser") {
			reviserCalls.Add(1)
			return provider.RunResult{FinalText: "iter2-draft-fix"}, nil
		}
		criticCalls.Add(1)
		return provider.RunResult{FinalText: `{"findings":[]}`}, nil
	}

	res2, err2 := sup.ResumeReflector(context.Background(), res1.SessionID, nil)
	if err2 != nil {
		t.Fatalf("ResumeReflector: %v", err2)
	}
	if res2.Status != "completed" || res2.Iterations != 3 || res2.CurrentDraft != "iter2-draft-fix" {
		t.Fatalf("res2 = %+v", res2)
	}
	// Only 1 more critic call (iter 3) and 1 more reviser call (iter 2) should have run.
	if criticCalls.Load() != 3 || reviserCalls.Load() != 3 {
		t.Fatalf("expected critic=3 reviser=3 after resume, got critic=%d reviser=%d", criticCalls.Load(), reviserCalls.Load())
	}
}

func TestDAG_NodeCacheTTL_ContentAddressedHitsAndGitInvalidation(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	repo := t.TempDir()
	for _, kv := range []string{
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e.com",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_SYSTEM=" + os.DevNull,
	} {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	runGit := func(args ...string) {
		t.Helper()
		out, err := runGitQuick(context.Background(), repo, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "v1")

	deps := newTestDeps(t)
	var providerCalls atomic.Int32
	worker := &fakeProvider{
		name: "worker",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			n := providerCalls.Add(1)
			return provider.RunResult{FinalText: "computed-result-" + string(rune('0'+n))}, nil
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatal(err)
	}

	sup := New(deps)
	baseReq := RunRequest{
		Goal:          "cacheable dag",
		WorkerName:    "worker",
		Strategy:      "dag",
		Workdir:       repo,
		SkipSynthesis: true,
		NodeCacheTTL:  time.Hour,
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "analyze", Prompt: "analyze repo"},
		},
	}

	// Run 1: cache miss -> calls provider.
	r1, err := sup.Run(context.Background(), baseReq)
	if err != nil || r1.Status != "completed" || providerCalls.Load() != 1 {
		t.Fatalf("run 1: res=%+v calls=%d err=%v", r1, providerCalls.Load(), err)
	}

	// Run 2: identical prompt + git HEAD + worker + gate -> cache hit (0 extra provider calls).
	r2, err := sup.Run(context.Background(), baseReq)
	if err != nil || r2.Status != "completed" || providerCalls.Load() != 1 {
		t.Fatalf("run 2 should hit cache: res=%+v calls=%d err=%v", r2, providerCalls.Load(), err)
	}
	if r2.FinalAnswer != r1.FinalAnswer {
		t.Errorf("cached FinalAnswer %q != original %q", r2.FinalAnswer, r1.FinalAnswer)
	}

	// Commit a change -> git HEAD changes -> cache miss!
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "v2")

	r3, err := sup.Run(context.Background(), baseReq)
	if err != nil || r3.Status != "completed" || providerCalls.Load() != 2 {
		t.Fatalf("run 3 after git commit should miss cache: res=%+v calls=%d err=%v", r3, providerCalls.Load(), err)
	}

	// Changing gate invalidates cache key even at same git HEAD.
	kNoGate := ComputeNodeCacheKey(context.Background(), repo, "analyze repo", "worker", nil)
	kWithGate := ComputeNodeCacheKey(context.Background(), repo, "analyze repo", "worker", &Gate{Cmd: "go test ./..."})
	if kNoGate == kWithGate {
		t.Errorf("cache key must change when gate changes: %s", kNoGate)
	}
}
