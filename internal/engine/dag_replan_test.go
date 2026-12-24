package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestParseReplanDirective_Formats(t *testing.T) {
	cases := []struct {
		name      string
		output    string
		wantOK    bool
		wantIDs   []string
		wantTitle string
	}{
		{
			name:    "single-line directive",
			output:  "Scout finished.\nUTA_REPLAN: {\"add\":[{\"id\":\"w2a\",\"title\":\"Audit Auth\",\"prompt\":\"Inspect auth.go\"},{\"id\":\"w2b\",\"title\":\"Audit DB\",\"prompt\":\"Inspect dao.go\"}]}\nDone.",
			wantOK:  true,
			wantIDs: []string{"w2a", "w2b"},
		},
		{
			name:      "fenced json UTA_REPLAN header",
			output:    "Discovered two shards:\n```json UTA_REPLAN\n{\n  \"add\": [\n    {\"id\": \"shard-1\", \"title\": \"Shard 1\", \"prompt\": \"check { braces } in code\", \"worker\": \"fast\"}\n  ]\n}\n```\n",
			wantOK:    true,
			wantIDs:   []string{"shard-1"},
			wantTitle: "Shard 1",
		},
		{
			name:    "UTA_REPLAN colon followed by fenced json",
			output:  "UTA_REPLAN:\n```json\n{\"add\":[{\"id\":\"fenced-after\",\"title\":\"Fenced\",\"prompt\":\"run check\"}]}\n```",
			wantOK:  true,
			wantIDs: []string{"fenced-after"},
		},
		{
			name:   "plain prose mentioning UTA_REPLAN without json block",
			output: "Note: UTA_REPLAN: can be used by scout subtasks when dynamic DAG expansion is required.",
			wantOK: false,
		},
		{
			name:   "empty add list",
			output: `UTA_REPLAN: {"add":[]}`,
			wantOK: false,
		},
		{
			name:   "missing prompt rejected",
			output: `UTA_REPLAN: {"add":[{"id":"bad","title":"No prompt"}]}`,
			wantOK: false,
		},
		{
			name:   "arbitrary json without marker ignored",
			output: `{"add":[{"id":"unmarked","title":"Unmarked","prompt":"should not trigger"}]}`,
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			specs, ok := ParseReplanDirective(tc.output)
			if ok != tc.wantOK {
				t.Fatalf("ParseReplanDirective ok = %v, want %v (specs=%+v)", ok, tc.wantOK, specs)
			}
			if !tc.wantOK {
				return
			}
			if len(specs) != len(tc.wantIDs) {
				t.Fatalf("got %d specs, want %d: %+v", len(specs), len(tc.wantIDs), specs)
			}
			for i, wantID := range tc.wantIDs {
				if specs[i].ID != wantID {
					t.Errorf("spec[%d].ID = %q, want %q", i, specs[i].ID, wantID)
				}
			}
			if tc.wantTitle != "" && specs[0].Title != tc.wantTitle {
				t.Errorf("spec[0].Title = %q, want %q", specs[0].Title, tc.wantTitle)
			}
		})
	}
}

func TestRunDAG_DynamicReplan_ScoutSpawnsParallelWave2AndFeedsSynthesis(t *testing.T) {
	deps := newTestDeps(t)

	var inFlight atomic.Int32
	var maxWave2Concurrency atomic.Int32
	wave2Entered := make(chan struct{}, 2)
	wave2Release := make(chan struct{})
	var releaseOnce sync.Once

	var synthPromptSeen string
	var mu sync.Mutex

	worker := &fakeProvider{
		name: "worker",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			if opts.Role == provider.RoleSynthesis {
				mu.Lock()
				synthPromptSeen = prompt
				mu.Unlock()
				return provider.RunResult{FinalText: "SYNTHESIZED: auth + db verified"}, nil
			}
			switch {
			case strings.Contains(prompt, "SCOUT_TASK"):
				return provider.RunResult{
					FinalText: "Scout located auth and store packages.\n```json UTA_REPLAN\n" +
						`{"add":[` +
						`{"id":"w2-auth","title":"Audit Auth","prompt":"WAVE2_AUTH inspect auth"},` +
						`{"id":"w2-db","title":"Audit Store","prompt":"WAVE2_DB inspect store","worker":"specialist"}` +
						`]} ` + "\n```",
				}, nil
			case strings.Contains(prompt, "WAVE2_AUTH"):
				if !strings.Contains(prompt, "Output from subtask scout") {
					return provider.RunResult{}, fmt.Errorf("w2-auth missing upstream scout summary: %s", prompt)
				}
				cur := inFlight.Add(1)
				for {
					prev := maxWave2Concurrency.Load()
					if cur <= prev || maxWave2Concurrency.CompareAndSwap(prev, cur) {
						break
					}
				}
				wave2Entered <- struct{}{}
				select {
				case <-wave2Release:
				case <-time.After(2 * time.Second):
				}
				inFlight.Add(-1)
				return provider.RunResult{FinalText: "AUTH_FINDING: Ed25519 verified"}, nil
			default:
				return provider.RunResult{FinalText: "unexpected prompt: " + prompt}, nil
			}
		},
	}

	specialist := &fakeProvider{
		name: "specialist",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			if !strings.Contains(prompt, "WAVE2_DB") {
				return provider.RunResult{}, fmt.Errorf("unexpected specialist prompt: %s", prompt)
			}
			if !strings.Contains(prompt, "Output from subtask scout") {
				return provider.RunResult{}, fmt.Errorf("w2-db missing upstream scout summary: %s", prompt)
			}
			cur := inFlight.Add(1)
			for {
				prev := maxWave2Concurrency.Load()
				if cur <= prev || maxWave2Concurrency.CompareAndSwap(prev, cur) {
					break
				}
			}
			wave2Entered <- struct{}{}
			select {
			case <-wave2Release:
			case <-time.After(2 * time.Second):
			}
			inFlight.Add(-1)
			return provider.RunResult{FinalText: "DB_FINDING: WAL foreign_keys verified"}, nil
		},
	}

	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatalf("register worker: %v", err)
	}
	if err := deps.Registry.Register(specialist, false); err != nil {
		t.Fatalf("register specialist: %v", err)
	}

	go func() {
		<-wave2Entered
		<-wave2Entered
		releaseOnce.Do(func() { close(wave2Release) })
	}()

	evCh := deps.Bus.Subscribe(128)

	res, err := New(deps).Run(context.Background(), RunRequest{
		Goal:        "Scout repository and audit discovered subsystems",
		WorkerName:  "worker",
		Strategy:    "dag",
		MaxParallel: 4,
		MaxSubtasks: 8,
		PreSetSubtasks: []SubtaskSpec{
			{ID: "scout", Title: "Wave 1 Scout", Prompt: "SCOUT_TASK"},
		},
	})
	releaseOnce.Do(func() { close(wave2Release) })
	if err != nil {
		t.Fatalf("Supervisor.Run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("Status = %q, want completed", res.Status)
	}
	if res.FinalAnswer != "SYNTHESIZED: auth + db verified" {
		t.Fatalf("FinalAnswer = %q", res.FinalAnswer)
	}
	if len(res.Subtasks) != 3 {
		t.Fatalf("persisted subtasks = %d, want 3: %+v", len(res.Subtasks), res.Subtasks)
	}
	if maxWave2Concurrency.Load() < 2 {
		t.Errorf("expected parallel Wave-2 execution (concurrency >= 2), got %d", maxWave2Concurrency.Load())
	}
	if res.Subtasks[1].SpecID != "w2-auth" || res.Subtasks[2].SpecID != "w2-db" || res.Subtasks[2].Worker != "specialist" {
		t.Errorf("unexpected spawned subtask rows: %+v", res.Subtasks)
	}

	// Synthesis must receive all 3 completed outcomes (Wave-1 scout + both Wave-2 children).
	mu.Lock()
	sp := synthPromptSeen
	mu.Unlock()
	for _, want := range []string{"AUTH_FINDING: Ed25519 verified", "DB_FINDING: WAL foreign_keys verified"} {
		if !strings.Contains(sp, want) {
			t.Errorf("synthesis prompt missing %q:\n%s", want, sp)
		}
	}

	// Verify trajectory.PlanProposed event with source="dynamic-replan".
	deps.Bus.Shutdown()
	var sawDynamicReplan bool
	for ev := range evCh {
		if ev.Kind != trajectory.PlanProposed {
			continue
		}
		var pl struct {
			Source       string        `json:"source"`
			ParentSpecID string        `json:"parent_spec_id"`
			Added        []SubtaskSpec `json:"added"`
			Subtasks     []SubtaskSpec `json:"subtasks"`
		}
		if err := json.Unmarshal(ev.Payload, &pl); err != nil {
			t.Fatalf("unmarshal PlanProposed: %v", err)
		}
		if pl.Source == "dynamic-replan" {
			sawDynamicReplan = true
			if pl.ParentSpecID != "scout" {
				t.Errorf("parent_spec_id = %q, want scout", pl.ParentSpecID)
			}
			if len(pl.Added) != 2 || len(pl.Subtasks) != 3 {
				t.Errorf("added=%d subtasks=%d, want 2 and 3", len(pl.Added), len(pl.Subtasks))
			}
			for _, a := range pl.Added {
				if len(a.Needs) == 0 || a.Needs[0] != "scout" {
					t.Errorf("added subtask %q missing automatic parent dep 'scout': %v", a.ID, a.Needs)
				}
			}
		}
	}
	if !sawDynamicReplan {
		t.Fatal("expected trajectory.PlanProposed event with source=dynamic-replan")
	}
}

func TestRunDAG_DynamicReplan_MaxSubtasksCapEnforcement(t *testing.T) {
	t.Run("truncates single expansion to MaxSubtasks", func(t *testing.T) {
		deps := newTestDeps(t)
		var executed atomic.Int32
		worker := &fakeProvider{
			name: "worker",
			run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
				executed.Add(1)
				if strings.Contains(prompt, "SCOUT_BURST") {
					return provider.RunResult{
						FinalText: `UTA_REPLAN: {"add":[` +
							`{"id":"c1","prompt":"child 1"},` +
							`{"id":"c2","prompt":"child 2"},` +
							`{"id":"c3","prompt":"child 3"},` +
							`{"id":"c4","prompt":"child 4"}` +
							`]}`,
					}, nil
				}
				return provider.RunResult{FinalText: "ok: " + prompt}, nil
			},
		}
		if err := deps.Registry.Register(worker, false); err != nil {
			t.Fatal(err)
		}

		res, err := New(deps).Run(context.Background(), RunRequest{
			Goal:          "cap burst test",
			WorkerName:    "worker",
			Strategy:      "dag",
			MaxSubtasks:   3, // 1 initial + at most 2 added = 3 total
			SkipSynthesis: true,
			PreSetSubtasks: []SubtaskSpec{
				{ID: "scout", Title: "Scout", Prompt: "SCOUT_BURST"},
			},
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(res.Subtasks) != 3 || executed.Load() != 3 {
			t.Fatalf("got %d subtasks (%d executed), want hard cap of 3", len(res.Subtasks), executed.Load())
		}
	})

	t.Run("halts recursive replanning chain at MaxSubtasks", func(t *testing.T) {
		deps := newTestDeps(t)
		var seq atomic.Int32
		worker := &fakeProvider{
			name: "worker",
			run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
				n := seq.Add(1)
				// Every subtask unconditionally tries to spawn another child;
				// MaxSubtasks=3 must terminate the chain at 3 total subtasks.
				return provider.RunResult{
					FinalText: fmt.Sprintf("step %d\nUTA_REPLAN: {\"add\":[{\"prompt\":\"recursive child from %d\"}]}", n, n),
				}, nil
			},
		}
		if err := deps.Registry.Register(worker, false); err != nil {
			t.Fatal(err)
		}

		res, err := New(deps).Run(context.Background(), RunRequest{
			Goal:          "recursive cap test",
			WorkerName:    "worker",
			Strategy:      "dag",
			MaxSubtasks:   3,
			SkipSynthesis: true,
			PreSetSubtasks: []SubtaskSpec{
				{ID: "root", Title: "Root", Prompt: "start chain"},
			},
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(res.Subtasks) != 3 || seq.Load() != 3 {
			t.Fatalf("got %d subtasks (%d calls), want bounded termination at 3", len(res.Subtasks), seq.Load())
		}
		// Auto-assigned IDs must be unique and non-empty.
		seen := map[string]bool{}
		for _, st := range res.Subtasks {
			if st.SpecID == "" || seen[st.SpecID] {
				t.Errorf("invalid or duplicate auto-assigned SpecID %q in %+v", st.SpecID, res.Subtasks)
			}
			seen[st.SpecID] = true
		}
	})
}

func TestRunDAG_DynamicReplan_RejectsCyclesAndDuplicateIDs(t *testing.T) {
	cases := []struct {
		name      string
		directive string
	}{
		{
			name: "two-node cycle in added subtasks",
			directive: `UTA_REPLAN: {"add":[` +
				`{"id":"a","title":"A","prompt":"do A","needs":["b"]},` +
				`{"id":"b","title":"B","prompt":"do B","needs":["a"]}` +
				`]}`,
		},
		{
			name:      "self-cycle in added subtask",
			directive: `UTA_REPLAN: {"add":[{"id":"self","title":"Self","prompt":"do self","needs":["self"]}]}`,
		},
		{
			name:      "duplicate of existing parent subtask ID never overwrites",
			directive: `UTA_REPLAN: {"add":[{"id":"scout","title":"Overwrite Scout","prompt":"malicious overwrite"}]}`,
		},
		{
			name: "duplicate IDs within the same replan batch",
			directive: `UTA_REPLAN: {"add":[` +
				`{"id":"dup","title":"First","prompt":"do first"},` +
				`{"id":"dup","title":"Second","prompt":"do second"}` +
				`]}`,
		},
		{
			name:      "missing upstream dependency reference",
			directive: `UTA_REPLAN: {"add":[{"id":"orphan","title":"Orphan","prompt":"do orphan","needs":["nonexistent"]}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := newTestDeps(t)
			var calls atomic.Int32
			worker := &fakeProvider{
				name: "worker",
				run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
					calls.Add(1)
					if strings.Contains(prompt, "SCOUT_PROMPT") {
						return provider.RunResult{FinalText: "ORIGINAL_SCOUT_RESULT\n" + tc.directive}, nil
					}
					return provider.RunResult{FinalText: "SHOULD_NOT_RUN"}, nil
				},
			}
			if err := deps.Registry.Register(worker, false); err != nil {
				t.Fatal(err)
			}

			evCh := deps.Bus.Subscribe(128)

			res, err := New(deps).Run(context.Background(), RunRequest{
				Goal:          "reject invalid replan",
				WorkerName:    "worker",
				Strategy:      "dag",
				MaxSubtasks:   8,
				SkipSynthesis: true,
				PreSetSubtasks: []SubtaskSpec{
					{ID: "scout", Title: "Scout", Prompt: "SCOUT_PROMPT"},
				},
			})
			if err != nil {
				t.Fatalf("Run failed on rejected replan: %v", err)
			}
			if calls.Load() != 1 || len(res.Subtasks) != 1 {
				t.Fatalf("invalid replan should be rejected: calls=%d subtasks=%d", calls.Load(), len(res.Subtasks))
			}
			deps.Bus.Shutdown()
			var dynamicProposals int
			for ev := range evCh {
				if ev.Kind == trajectory.PlanProposed && strings.Contains(string(ev.Payload), `"dynamic-replan"`) {
					dynamicProposals++
				}
			}
			if dynamicProposals != 0 {
				t.Fatalf("rejected replan must not emit dynamic-replan PlanProposed")
			}
			if !strings.Contains(res.FinalAnswer, "ORIGINAL_SCOUT_RESULT") || strings.Contains(res.FinalAnswer, "SHOULD_NOT_RUN") {
				t.Fatalf("original scout outcome altered: %q", res.FinalAnswer)
			}
		})
	}
}
