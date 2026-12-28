package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/steer"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestMissionContext_LoadsFileSnapshotsBlobAndInterpolates(t *testing.T) {
	workdir := t.TempDir()
	specText := "Service spec: strict rate limit of 120 req/min.\n"
	if err := os.MkdirAll(filepath.Join(workdir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "docs", "SPEC.md"), []byte(specText), 0o644); err != nil {
		t.Fatal(err)
	}

	const src = `
agent fn summarize(doc: Text) -> Text
  prompt """
  SUMMARIZE:
  ${doc}
  """

agent fn cross_check(summary: Text) -> Text
  prompt """
  CROSS_CHECK against ${brief}:
  ${summary}
  """

mission ctx_demo {
  budget 50k tokens
  context brief = load("docs/SPEC.md")
  let s = summarize(brief)
  let checked = cross_check(s)
  emit checked
}
`
	deps := newTestDeps(t)
	var mu sync.Mutex
	var prompts []string
	prov := &fakeProvider{name: "claude", run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		mu.Lock()
		prompts = append(prompts, prompt)
		mu.Unlock()
		if strings.Contains(prompt, "SUMMARIZE:") {
			return provider.RunResult{FinalText: "rate limit is 120/min", TokensIn: 4, TokensOut: 4}, nil
		}
		return provider.RunResult{FinalText: "verified against spec", TokensIn: 4, TokensOut: 4}, nil
	}}
	if err := deps.Registry.Register(prov, false); err != nil {
		t.Fatal(err)
	}

	res, err := New(deps).RunMission(context.Background(), MissionRequest{
		Program:       parseMission(t, src),
		SourceFile:    "ctx_demo.steer",
		DefaultWorker: "claude",
		Available:     []string{"claude"},
		Workdir:       workdir,
	})
	if err != nil {
		t.Fatalf("RunMission: %v", err)
	}
	if res.FinalAnswer != "verified against spec" {
		t.Errorf("FinalAnswer = %q, want %q", res.FinalAnswer, "verified against spec")
	}
	if len(prompts) != 2 {
		t.Fatalf("prompts = %d, want 2", len(prompts))
	}
	for i, p := range prompts {
		if !strings.Contains(p, strings.TrimSpace(specText)) {
			t.Errorf("prompt[%d] missing context text:\n%s", i, p)
		}
	}

	evs := isoEvents(t, deps, res.SessionID, trajectory.ContextLoaded)
	if len(evs) != 1 {
		t.Fatalf("ContextLoaded events = %d, want 1", len(evs))
	}
	var payload struct {
		Name    string `json:"name"`
		Path    string `json:"path"`
		BlobRef string `json:"blob_ref"`
		Chars   int    `json:"chars"`
	}
	if err := json.Unmarshal([]byte(evs[0]), &payload); err != nil {
		t.Fatalf("unmarshal ContextLoaded: %v", err)
	}
	if payload.Name != "brief" || payload.Path != "docs/SPEC.md" || payload.Chars != len(specText) {
		t.Errorf("ContextLoaded payload = %+v", payload)
	}
	if payload.BlobRef == "" {
		t.Fatal("expected ContextLoaded to snapshot content into Blobs")
	}
	var buf bytes.Buffer
	if err := deps.Blobs.Get(payload.BlobRef, &buf); err != nil {
		t.Fatalf("Blobs.Get(%q): %v", payload.BlobRef, err)
	}
	if buf.String() != specText {
		t.Errorf("blob content = %q, want %q", buf.String(), specText)
	}
}

func TestMissionContext_ConfinesToWorkdirAndRejectsSymlinkEscape(t *testing.T) {
	const baseSrc = `
agent fn echo(doc: Text) -> Text
  prompt """${doc}"""

mission confine {
  budget 10k tokens
  context brief = load("SPEC.md")
  emit echo(brief)
}
`

	t.Run("dotdot_escape", func(t *testing.T) {
		workdir := t.TempDir()
		deps := newTestDeps(t)
		var calls int32
		if err := deps.Registry.Register(&fakeProvider{name: "claude", run: func(_ context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			atomic.AddInt32(&calls, 1)
			return provider.RunResult{FinalText: "unexpected"}, nil
		}}, false); err != nil {
			t.Fatal(err)
		}
		prog := parseMission(t, baseSrc)
		// Mutate AST directly to verify runtime confinement even if static Check were bypassed.
		prog.Mission.Stmts[0].(*steer.ContextStmt).Path = "../outside.md"

		_, err := New(deps).RunMission(context.Background(), MissionRequest{
			Program:       prog,
			SourceFile:    "confine.steer",
			DefaultWorker: "claude",
			Available:     []string{"claude"},
			Workdir:       workdir,
		})
		if err == nil || !strings.Contains(err.Error(), "escapes the mission working directory") {
			t.Fatalf("err = %v, want workdir escape rejection", err)
		}
		if atomic.LoadInt32(&calls) != 0 {
			t.Errorf("provider calls = %d, want 0", calls)
		}
	})

	t.Run("symlink_escape", func(t *testing.T) {
		workdir := t.TempDir()
		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "outside.txt")
		if err := os.WriteFile(outsideFile, []byte("outside workdir\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(workdir, "SPEC.md")
		if err := os.Symlink(outsideFile, linkPath); err != nil {
			t.Skipf("symlinks unavailable in this environment: %v", err)
		}

		deps := newTestDeps(t)
		var calls int32
		if err := deps.Registry.Register(&fakeProvider{name: "claude", run: func(_ context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			atomic.AddInt32(&calls, 1)
			return provider.RunResult{FinalText: "unexpected"}, nil
		}}, false); err != nil {
			t.Fatal(err)
		}

		_, err := New(deps).RunMission(context.Background(), MissionRequest{
			Program:       parseMission(t, baseSrc),
			SourceFile:    "confine.steer",
			DefaultWorker: "claude",
			Available:     []string{"claude"},
			Workdir:       workdir,
		})
		if err == nil || !strings.Contains(err.Error(), "symlink escape") {
			t.Fatalf("err = %v, want symlink escape rejection", err)
		}
		if atomic.LoadInt32(&calls) != 0 {
			t.Errorf("provider calls = %d, want 0", calls)
		}
	})

	t.Run("intra_workdir_symlink_allowed", func(t *testing.T) {
		workdir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(workdir, "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		realFile := filepath.Join(workdir, "docs", "REAL.md")
		if err := os.WriteFile(realFile, []byte("confined content"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realFile, filepath.Join(workdir, "SPEC.md")); err != nil {
			t.Skipf("symlinks unavailable in this environment: %v", err)
		}

		deps := newTestDeps(t)
		if err := deps.Registry.Register(&fakeProvider{name: "claude", run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{FinalText: strings.TrimSpace(prompt)}, nil
		}}, false); err != nil {
			t.Fatal(err)
		}

		res, err := New(deps).RunMission(context.Background(), MissionRequest{
			Program:       parseMission(t, baseSrc),
			SourceFile:    "confine.steer",
			DefaultWorker: "claude",
			Available:     []string{"claude"},
			Workdir:       workdir,
		})
		if err != nil {
			t.Fatalf("RunMission: %v", err)
		}
		if res.FinalAnswer != "confined content" {
			t.Errorf("FinalAnswer = %q, want %q", res.FinalAnswer, "confined content")
		}
	})
}

func TestMissionContext_DeterministicReplayAcrossFileEdits(t *testing.T) {
	workdir := t.TempDir()
	specPath := filepath.Join(workdir, "SPEC.md")
	if err := os.WriteFile(specPath, []byte("v1 frozen specification"), 0o644); err != nil {
		t.Fatal(err)
	}

	const src = `
agent fn draft(doc: Text) -> Text
  prompt """DRAFT ${doc}"""

agent fn publish(plan: Text, doc: Text) -> Text
  prompt """PUBLISH ${plan} | ${doc}"""

mission replay_ctx {
  budget 50k tokens
  context brief = load("SPEC.md")
  let p = draft(brief)
  gate human "Approve release?"
  let out = publish(p, brief)
  emit out
}
`
	deps := newTestDeps(t)
	var mu sync.Mutex
	var calls []string
	if err := deps.Registry.Register(&fakeProvider{name: "claude", run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		p := strings.TrimSpace(prompt)
		mu.Lock()
		calls = append(calls, p)
		mu.Unlock()
		if strings.HasPrefix(p, "DRAFT ") {
			return provider.RunResult{FinalText: "drafted-plan", TokensIn: 2, TokensOut: 2}, nil
		}
		return provider.RunResult{FinalText: "published: " + p, TokensIn: 2, TokensOut: 2}, nil
	}}, false); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	req := MissionRequest{
		Program:       parseMission(t, src),
		SourceFile:    "replay_ctx.steer",
		DefaultWorker: "claude",
		Available:     []string{"claude"},
		Workdir:       workdir,
		HITLStateDir:  stateDir,
	}
	res1, err := New(deps).RunMission(context.Background(), req)
	if !errors.Is(err, ErrMissionSuspended) {
		t.Fatalf("first run err = %v, want ErrMissionSuspended", err)
	}

	// Mutate and remove SPEC.md while suspended: replay must read the journaled snapshot.
	if err := os.WriteFile(specPath, []byte("MUTATED SPECIFICATION"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(specPath); err != nil {
		t.Fatal(err)
	}
	if err := hitl.WriteApproval(hitl.SessionDir(stateDir, res1.SessionID), "g1-gate"); err != nil {
		t.Fatal(err)
	}

	calls = nil
	req.ResumeSessionID = res1.SessionID
	res2, err := New(deps).RunMission(context.Background(), req)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(calls) != 1 || calls[0] != "PUBLISH drafted-plan | v1 frozen specification" {
		t.Fatalf("resumed provider calls = %q, want only PUBLISH with original snapshotted context", calls)
	}
	if !strings.Contains(res2.FinalAnswer, "v1 frozen specification") {
		t.Errorf("FinalAnswer = %q", res2.FinalAnswer)
	}
	evs := isoEvents(t, deps, res2.SessionID, trajectory.ContextLoaded)
	if len(evs) != 1 || !strings.Contains(evs[0], `"recovered":true`) {
		t.Errorf("ContextLoaded on resume = %v, want recovered:true", evs)
	}
}

func TestMissionRecall_HybridSearchMaxAgeAndNilMemory(t *testing.T) {
	const src = `
agent fn with_memory(facts: Text) -> Text
  prompt """FACTS: ${facts}"""

agent fn without_memory(reason: Text) -> Text
  prompt """EMPTY: ${reason}"""

mission recall_demo {
  budget 50k tokens
  let facts = recall "rate limiter token bucket" top 2 max_age 30d
  if facts == "" {
    emit without_memory("none")
  } else {
    emit with_memory(facts)
  }
}
`

	t.Run("nil_memory_returns_empty_cleanly", func(t *testing.T) {
		deps := newTestDeps(t)
		deps.Memory = nil
		if err := deps.Registry.Register(&fakeProvider{name: "claude", run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{FinalText: strings.TrimSpace(prompt)}, nil
		}}, false); err != nil {
			t.Fatal(err)
		}

		res, err := New(deps).RunMission(context.Background(), MissionRequest{
			Program:       parseMission(t, src),
			SourceFile:    "recall_demo.steer",
			DefaultWorker: "claude",
			Available:     []string{"claude"},
		})
		if err != nil {
			t.Fatalf("RunMission: %v", err)
		}
		if res.FinalAnswer != "EMPTY: none" {
			t.Errorf("FinalAnswer = %q, want EMPTY: none", res.FinalAnswer)
		}
		evs := isoEvents(t, deps, res.SessionID, trajectory.MemoryRecalled)
		if len(evs) != 1 || !strings.Contains(evs[0], `"hits":0`) {
			t.Errorf("MemoryRecalled events = %v, want 1 event with hits:0", evs)
		}
	})

	t.Run("hybrid_search_filters_by_max_age_and_active_facts", func(t *testing.T) {
		deps := newTestDeps(t)
		deps.Memory = memory.New(deps.Store.DB)

		now := time.Now()
		// Stale fact (45 days old > max_age 30d) must be excluded.
		if _, err := deps.Memory.Write(memory.Fact{
			Kind:      "architecture",
			Body:      "Legacy v0 rate limiter token bucket burst was 20.",
			Tags:      []string{"rate", "limiter", "bucket"},
			CreatedAt: now.Add(-45 * 24 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		// Superseded fact must be excluded even though it is recent.
		oldID, err := deps.Memory.Write(memory.Fact{
			Kind:      "architecture",
			Body:      "Draft rate limiter token bucket burst was 60.",
			Tags:      []string{"rate", "limiter", "bucket"},
			CreatedAt: now.Add(-3 * 24 * time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := deps.Memory.Supersede(oldID, memory.Fact{
			Kind:      "architecture",
			Body:      "Active rate limiter token bucket burst is 120 per tenant.",
			Tags:      []string{"rate", "limiter", "bucket"},
			CreatedAt: now.Add(-2 * 24 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := deps.Memory.Write(memory.Fact{
			Kind:      "ops",
			Body:      "Rate limiter token bucket fails closed when store is unreachable.",
			Tags:      []string{"rate", "limiter", "ops"},
			CreatedAt: now.Add(-24 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}

		if err := deps.Registry.Register(&fakeProvider{name: "claude", run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{FinalText: strings.TrimSpace(prompt)}, nil
		}}, false); err != nil {
			t.Fatal(err)
		}

		res, err := New(deps).RunMission(context.Background(), MissionRequest{
			Program:       parseMission(t, src),
			SourceFile:    "recall_demo.steer",
			DefaultWorker: "claude",
			Available:     []string{"claude"},
		})
		if err != nil {
			t.Fatalf("RunMission: %v", err)
		}
		if strings.Contains(res.FinalAnswer, "burst was 20") {
			t.Errorf("stale fact leaked past max_age 30d:\n%s", res.FinalAnswer)
		}
		if strings.Contains(res.FinalAnswer, "burst was 60") {
			t.Errorf("superseded fact leaked into recall:\n%s", res.FinalAnswer)
		}
		if !strings.Contains(res.FinalAnswer, "burst is 120 per tenant") ||
			!strings.Contains(res.FinalAnswer, "fails closed when store is unreachable") {
			t.Errorf("FinalAnswer missing expected fresh facts:\n%s", res.FinalAnswer)
		}
		evs := isoEvents(t, deps, res.SessionID, trajectory.MemoryRecalled)
		if len(evs) != 1 || !strings.Contains(evs[0], `"hits":2`) {
			t.Errorf("MemoryRecalled events = %v, want hits:2", evs)
		}
	})
}

func TestMissionRecall_DeterministicReplay(t *testing.T) {
	const src = `
agent fn summarize(facts: Text) -> Text
  prompt """SUMMARIZE: ${facts}"""

mission replay_recall {
  budget 50k tokens
  let facts = recall "canary rollout" top 3
  gate human "Proceed with canary?"
  let out = summarize(facts)
  emit out
}
`
	deps := newTestDeps(t)
	deps.Memory = memory.New(deps.Store.DB)
	if _, err := deps.Memory.Write(memory.Fact{
		Kind: "ops",
		Body: "Canary rollout starts at 5 percent traffic.",
		Tags: []string{"canary", "rollout"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := deps.Registry.Register(&fakeProvider{name: "claude", run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		return provider.RunResult{FinalText: strings.TrimSpace(prompt)}, nil
	}}, false); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	req := MissionRequest{
		Program:       parseMission(t, src),
		SourceFile:    "replay_recall.steer",
		DefaultWorker: "claude",
		Available:     []string{"claude"},
		HITLStateDir:  stateDir,
	}
	res1, err := New(deps).RunMission(context.Background(), req)
	if !errors.Is(err, ErrMissionSuspended) {
		t.Fatalf("first run err = %v, want ErrMissionSuspended", err)
	}

	// Write another matching fact while suspended: replay must return the journaled recall result.
	if _, err := deps.Memory.Write(memory.Fact{
		Kind: "ops",
		Body: "Canary rollout jumped to 50 percent traffic.",
		Tags: []string{"canary", "rollout"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := hitl.WriteApproval(hitl.SessionDir(stateDir, res1.SessionID), "g1-gate"); err != nil {
		t.Fatal(err)
	}

	req.ResumeSessionID = res1.SessionID
	res2, err := New(deps).RunMission(context.Background(), req)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if !strings.Contains(res2.FinalAnswer, "5 percent traffic") {
		t.Errorf("FinalAnswer = %q, want original recalled fact", res2.FinalAnswer)
	}
	if strings.Contains(res2.FinalAnswer, "50 percent traffic") {
		t.Errorf("post-suspension fact leaked into deterministic replay: %q", res2.FinalAnswer)
	}
	evs := isoEvents(t, deps, res2.SessionID, trajectory.MemoryRecalled)
	if len(evs) != 1 || !strings.Contains(evs[0], `"recovered":true`) {
		t.Errorf("MemoryRecalled on resume = %v, want recovered:true", evs)
	}
}

func TestMission_ReleaseV1Example(t *testing.T) {
	prog := loadExample(t, "release-v1.steer")

	for _, tc := range []struct {
		option   string
		wantText string
	}{
		{option: "ship", wantText: "Release notes: ready to ship"},
		{option: "hold", wantText: "Hold checklist: verify edge cases"},
	} {
		t.Run(tc.option, func(t *testing.T) {
			workdir := t.TempDir()
			if err := os.WriteFile(filepath.Join(workdir, "README.md"), []byte("Project overview: uta control plane.\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			var sawReadme atomic.Bool
			var sawHistory atomic.Bool
			deps, calls := scriptedDeps(t, func(prompt string) string {
				switch {
				case strings.Contains(prompt, "Inspect the repository through the"):
					if strings.Contains(prompt, "Project overview: uta control plane.") {
						sawReadme.Store(true)
					}
					return `[{"title":"migrations","detail":"all clean","blocking":false}]`
				case strings.Contains(prompt, "Try hard to refute"):
					return "Verified.\nSTANDS"
				case strings.Contains(prompt, "Prepare a concise release readiness plan"):
					if strings.Contains(prompt, "Previous release verification required clean migrations.") {
						sawHistory.Store(true)
					}
					return "Synthesized release plan"
				case strings.Contains(prompt, "Draft concise release notes"):
					return "Release notes: ready to ship"
				case strings.Contains(prompt, "List the blocking remediation items"):
					return "Hold checklist: verify edge cases"
				default:
					return "unexpected prompt"
				}
			})
			deps.Memory = memory.New(deps.Store.DB)
			if _, err := deps.Memory.Write(memory.Fact{
				Kind: "release",
				Body: "Previous release verification required clean migrations.",
				Tags: []string{"release", "verification"},
			}); err != nil {
				t.Fatal(err)
			}

			res, err := New(deps).RunMission(context.Background(), MissionRequest{
				Program:    prog,
				SourceFile: "release-v1.steer",
				Available:  []string{"claude"},
				Workdir:    workdir,
				HITL:       &hitl.StaticApprover{Approve: true, Option: tc.option},
			})
			if err != nil {
				t.Fatalf("RunMission: %v", err)
			}
			if res.Status != "completed" {
				t.Errorf("status = %q, want completed", res.Status)
			}
			if res.FinalAnswer != tc.wantText {
				t.Errorf("FinalAnswer = %q, want %q", res.FinalAnswer, tc.wantText)
			}
			// 2 scan branches + 2 refute verifiers + 1 synthesize_plan + 1 branch action = 6 calls.
			if got := atomic.LoadInt64(calls); got != 6 {
				t.Errorf("provider calls = %d, want 6", got)
			}
			if !sawReadme.Load() {
				t.Error("scan prompt did not receive loaded README.md context")
			}
			if !sawHistory.Load() {
				t.Error("synthesize_plan prompt did not receive recalled institutional memory")
			}
		})
	}
}

type noopMissionToolGate struct{}

func (noopMissionToolGate) Check(context.Context, provider.ToolRequest) (provider.ToolDecision, error) {
	return provider.ToolDecision{Allow: true}, nil
}

func (noopMissionToolGate) After(context.Context, provider.ToolRequest, string, bool) string {
	return ""
}

func TestMission_SurfaceToolGateAndExactUSD(t *testing.T) {
	const src = `
agent fn greet(name: Text) -> Text
  prompt """Hello ${name}"""

mission surface_check {
  budget 10k tokens
  emit greet("world")
}
`
	deps := newTestDeps(t)
	deps.Store.SetSurface("cli")
	var sawGate atomic.Bool
	if err := deps.Registry.Register(&fakeProvider{name: "claude", run: func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		if opts.ToolGate != nil {
			sawGate.Store(true)
		}
		return provider.RunResult{
			FinalText:      "hi world",
			TokensIn:       100,
			TokensOut:      50,
			ApproxUSDCents: 0,
			ExactUSD:       0.0018,
		}, nil
	}}, false); err != nil {
		t.Fatal(err)
	}

	res, err := New(deps).RunMission(context.Background(), MissionRequest{
		Program:       parseMission(t, src),
		SourceFile:    "surface_check.steer",
		DefaultWorker: "claude",
		Available:     []string{"claude"},
		ToolGate:      noopMissionToolGate{},
		Surface:       "mcp",
	})
	if err != nil {
		t.Fatalf("RunMission: %v", err)
	}
	if !sawGate.Load() {
		t.Error("MissionRequest.ToolGate was not propagated to provider.RunOptions")
	}
	led, err := deps.Store.LedgerSession(res.SessionID)
	if err != nil {
		t.Fatalf("LedgerSession: %v", err)
	}
	if led.Surface != "mcp" {
		t.Errorf("LedgerSession.Surface = %q, want %q", led.Surface, "mcp")
	}
	subs, err := deps.Store.SubtaskListBySession(res.SessionID, 0, 0)
	if err != nil || len(subs) != 1 {
		t.Fatalf("SubtaskListBySession = %d, %v", len(subs), err)
	}
	if !strings.Contains(subs[0].MetaJSON, `"exact_usd":0.0018`) {
		t.Errorf("subtask MetaJSON = %s, want exact_usd 0.0018", subs[0].MetaJSON)
	}
}
