package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func TestLiveSteer_MidFlightNoteInjectedIntoWave2AndSynthesisAndTrajectory(t *testing.T) {
	deps := newTestDeps(t)
	deps.Whiteboard = whiteboard.New(deps.Store.DB)

	// Open a second independent SQLite connection on the same DB file to verify
	// cross-process operator steering (e.g. a second terminal or web server).
	externalStore, err := store.Open(deps.Store.Path)
	if err != nil {
		t.Fatalf("open external store: %v", err)
	}
	defer externalStore.Close()
	externalWB := whiteboard.New(externalStore.DB)

	evCh := deps.Bus.Subscribe(128)
	wave1Started := make(chan string, 1)
	wave1Release := make(chan struct{})

	var mu sync.Mutex
	var wave2Prompts []string
	var synthPrompt string

	worker := &fakeProvider{
		name: "worker",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			if opts.Role == provider.RoleSynthesis {
				mu.Lock()
				synthPrompt = prompt
				mu.Unlock()
				return provider.RunResult{FinalText: "SYNTH_WITH_STEER_OK"}, nil
			}
			if strings.Contains(prompt, "WAVE1_DESIGN") {
				select {
				case <-wave1Release:
				case <-ctx.Done():
					return provider.RunResult{}, ctx.Err()
				}
				return provider.RunResult{FinalText: "WAVE1_SCHEMA_OUT"}, nil
			}
			if strings.Contains(prompt, "WAVE2_IMPL") {
				mu.Lock()
				wave2Prompts = append(wave2Prompts, prompt)
				mu.Unlock()
				return provider.RunResult{FinalText: "WAVE2_REDIS_DONE"}, nil
			}
			return provider.RunResult{FinalText: "ok"}, nil
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatalf("register worker: %v", err)
	}

	const steerNote = "Switch caching layer to Redis Sentinel and avoid CGO dependencies"

	// Monitor bus for GoalReceived + SubtaskStarted on Wave 1, then post the
	// mid-flight steering note via the separate SQLite connection before
	// allowing Wave 1 to complete.
	var watcherWG sync.WaitGroup
	var steerEvents int
	watcherWG.Add(1)
	go func() {
		defer watcherWG.Done()
		posted := false
		for ev := range evCh {
			if ev.Kind == trajectory.SubtaskStarted && !posted {
				posted = true
				wave1Started <- ev.SessionID
			}
			if ev.Kind == trajectory.SubtaskStdout {
				var p struct {
					Type string `json:"type"`
					Note string `json:"note"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && p.Type == "operator_steer" && p.Note == steerNote {
					steerEvents++
				}
			}
		}
	}()

	go func() {
		sid := <-wave1Started
		if perr := PostLiveSteerNote(externalWB, sid, steerNote); perr != nil {
			t.Errorf("PostLiveSteerNote: %v", perr)
		}
		close(wave1Release)
	}()

	res, err := New(deps).Run(context.Background(), RunRequest{
		Goal:       "Design and implement distributed cache",
		WorkerName: "worker",
		Strategy:   "dag",
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "Wave 1 Design", Prompt: "WAVE1_DESIGN"},
			{ID: "s2a", Title: "Wave 2 Cache Store", Prompt: "WAVE2_IMPL_STORE", Needs: []string{"s1"}},
			{ID: "s2b", Title: "Wave 2 Cache Tests", Prompt: "WAVE2_IMPL_TESTS", Needs: []string{"s1"}},
		},
	})
	deps.Bus.Shutdown()
	watcherWG.Wait()

	if err != nil {
		t.Fatalf("Supervisor.Run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("Status = %q, want completed", res.Status)
	}
	if len(res.Subtasks) != 3 {
		t.Fatalf("persisted subtasks = %d, want 3 (no synthetic steer row in SQLite)", len(res.Subtasks))
	}

	mu.Lock()
	gotWave2 := append([]string(nil), wave2Prompts...)
	gotSynth := synthPrompt
	mu.Unlock()

	if len(gotWave2) != 2 {
		t.Fatalf("expected 2 Wave 2 subtasks to run, got %d", len(gotWave2))
	}
	for i, p := range gotWave2 {
		if !strings.Contains(p, "## Live Operator Steering") || !strings.Contains(p, steerNote) {
			t.Errorf("Wave 2 subtask[%d] prompt missing steering block:\n%s", i, p)
		}
		if !strings.Contains(p, "WAVE1_SCHEMA_OUT") {
			t.Errorf("Wave 2 subtask[%d] prompt missing Wave 1 upstream outcome:\n%s", i, p)
		}
	}
	if !strings.Contains(gotSynth, steerNote) {
		t.Errorf("Synthesis prompt missing live steering note %q:\n%s", steerNote, gotSynth)
	}
	if steerEvents != 1 {
		t.Errorf("expected operator_steer trajectory event emitted exactly once on bus, got %d", steerEvents)
	}

	// Verify persisted trajectory_events in SQLite also contains the exact
	// `{"type":"operator_steer","note":...}` record once.
	storedEvents, err := deps.Store.ListEvents(res.SessionID, 0, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	persistedSteerCount := 0
	for _, ev := range storedEvents {
		if ev.Kind != string(trajectory.SubtaskStdout) {
			continue
		}
		var p struct {
			Type string `json:"type"`
			Note string `json:"note"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Type == "operator_steer" && p.Note == steerNote {
			persistedSteerCount++
		}
	}
	if persistedSteerCount != 1 {
		t.Errorf("persisted operator_steer events = %d, want 1", persistedSteerCount)
	}
}

func TestLiveSteer_PauseAfterWaveStopsCleanlyAndPreservesOutcomesForResumeRun(t *testing.T) {
	deps := newTestDeps(t)
	wb := whiteboard.New(deps.Store.DB)
	deps.Whiteboard = wb

	evCh := deps.Bus.Subscribe(128)
	wave1Started := make(chan string, 1)
	wave1Release := make(chan struct{})

	var wave1Calls atomic.Int32
	var wave2Calls atomic.Int32
	var wave3Calls atomic.Int32

	longWave1Artifact := "WAVE1_FULL_DESIGN_ARTIFACT_" + strings.Repeat("X", 9500)

	worker := &fakeProvider{
		name: "worker",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			if opts.Role == provider.RoleSynthesis {
				return provider.RunResult{FinalText: "SYNTH_COMPLETED_AFTER_RESUME"}, nil
			}
			switch {
			case strings.Contains(prompt, "WAVE1_PROMPT"):
				wave1Calls.Add(1)
				select {
				case <-wave1Release:
				case <-ctx.Done():
					return provider.RunResult{}, ctx.Err()
				}
				return provider.RunResult{FinalText: longWave1Artifact}, nil
			case strings.Contains(prompt, "WAVE2_PROMPT"):
				wave2Calls.Add(1)
				if !strings.Contains(prompt, longWave1Artifact) {
					t.Errorf("resumed Wave 2 prompt missing untruncated Wave 1 PriorOutcome")
				}
				return provider.RunResult{FinalText: "WAVE2_CODE_RESULT"}, nil
			case strings.Contains(prompt, "WAVE3_PROMPT"):
				wave3Calls.Add(1)
				if !strings.Contains(prompt, "WAVE2_CODE_RESULT") {
					t.Errorf("resumed Wave 3 prompt missing Wave 2 outcome")
				}
				return provider.RunResult{FinalText: "WAVE3_VERIFY_RESULT"}, nil
			default:
				return provider.RunResult{FinalText: "ok"}, nil
			}
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatalf("register worker: %v", err)
	}

	var drainWG sync.WaitGroup
	drainWG.Add(1)
	go func() {
		defer drainWG.Done()
		sent := false
		for ev := range evCh {
			if ev.Kind == trajectory.SubtaskStarted && !sent {
				sent = true
				wave1Started <- ev.SessionID
			}
		}
	}()

	go func() {
		sid := <-wave1Started
		if perr := RequestPauseAfterWave(wb, sid); perr != nil {
			t.Errorf("RequestPauseAfterWave: %v", perr)
		}
		close(wave1Release)
	}()

	pausedRes, pauseErr := New(deps).Run(context.Background(), RunRequest{
		Goal:       "Three-wave resumable migration",
		WorkerName: "worker",
		Strategy:   "dag",
		PreSetSubtasks: []SubtaskSpec{
			{ID: "w1", Title: "Wave 1 Architecture", Prompt: "WAVE1_PROMPT"},
			{ID: "w2", Title: "Wave 2 Implementation", Prompt: "WAVE2_PROMPT", Needs: []string{"w1"}},
			{ID: "w3", Title: "Wave 3 Verification", Prompt: "WAVE3_PROMPT", Needs: []string{"w2"}},
		},
	})
	deps.Bus.Shutdown()
	drainWG.Wait()

	if pauseErr == nil || !errors.Is(pauseErr, context.Canceled) {
		t.Fatalf("expected context.Canceled error on pause-after-wave, got %v", pauseErr)
	}
	if !strings.Contains(pauseErr.Error(), "paused after wave by operator") || !strings.Contains(pauseErr.Error(), "--resume-session") {
		t.Errorf("pause error should contain clear operator resume hint, got %q", pauseErr.Error())
	}
	if wave1Calls.Load() != 1 {
		t.Fatalf("wave1Calls = %d, want 1", wave1Calls.Load())
	}
	if wave2Calls.Load() != 0 || wave3Calls.Load() != 0 {
		t.Fatalf("Wave 2/3 must NOT launch after pause-after-wave: wave2=%d wave3=%d", wave2Calls.Load(), wave3Calls.Load())
	}

	subs, err := deps.Store.SubtaskListBySession(pausedRes.SessionID, 0, 0)
	if err != nil {
		t.Fatalf("SubtaskListBySession: %v", err)
	}
	if len(subs) != 3 {
		t.Fatalf("subtasks count = %d, want 3", len(subs))
	}
	if subs[0].Status != "completed" || subs[1].Status != "cancelled" || subs[2].Status != "cancelled" {
		t.Fatalf("unexpected subtask statuses after pause: [%s, %s, %s]", subs[0].Status, subs[1].Status, subs[2].Status)
	}

	// Now verify BuildResumeRunRequest recovers Wave 1's full untruncated
	// outcome and re-runs ONLY Wave 2 and Wave 3 with zero wasted tokens!
	resumeReq, info, rerr := BuildResumeRunRequest(deps.Store, deps.Blobs, pausedRes.SessionID)
	if rerr != nil {
		t.Fatalf("BuildResumeRunRequest on paused session: %v", rerr)
	}
	if info.Completed != 1 || info.Rerun != 2 {
		t.Fatalf("ResumeRunInfo = %+v, want Completed=1 Rerun=2", info)
	}
	if len(resumeReq.PriorOutcomes) != 1 || resumeReq.PriorOutcomes[0].Result != longWave1Artifact {
		t.Fatalf("Wave 1 untruncated PriorOutcome not preserved (got len=%d, want %d)",
			len(resumeReq.PriorOutcomes[0].Result), len(longWave1Artifact))
	}

	deps.Bus = trajectory.NewBus()
	resumedRes, runErr := New(deps).Run(context.Background(), resumeReq)
	deps.Bus.Shutdown()
	if runErr != nil {
		t.Fatalf("resumed Supervisor.Run: %v", runErr)
	}
	if resumedRes.Status != "completed" {
		t.Fatalf("resumed Status = %q, want completed", resumedRes.Status)
	}
	if wave1Calls.Load() != 1 {
		t.Errorf("Wave 1 must NOT re-execute on resume: wave1Calls=%d, want 1", wave1Calls.Load())
	}
	if wave2Calls.Load() != 1 || wave3Calls.Load() != 1 {
		t.Errorf("Wave 2 and Wave 3 must execute once on resume: wave2=%d wave3=%d", wave2Calls.Load(), wave3Calls.Load())
	}
	if resumedRes.FinalAnswer != "SYNTH_COMPLETED_AFTER_RESUME" {
		t.Errorf("FinalAnswer = %q", resumedRes.FinalAnswer)
	}
}

func TestDrainLiveSteer_ValidationAndDeduplication(t *testing.T) {
	deps := newTestDeps(t)
	wb := whiteboard.New(deps.Store.DB)
	deps.Whiteboard = wb
	sup := New(deps)

	if err := PostLiveSteerNote(nil, "s1", "note"); err == nil {
		t.Error("expected error for nil whiteboard")
	}
	if err := PostLiveSteerNote(wb, "", "note"); err == nil {
		t.Error("expected error for empty sessionID")
	}
	if err := PostLiveSteerNote(wb, "s1", "   "); err == nil {
		t.Error("expected error for blank note")
	}
	if err := RequestPauseAfterWave(nil, "s1"); err == nil {
		t.Error("expected error for nil whiteboard on pause")
	}
	if err := RequestPauseAfterWave(wb, "  "); err == nil {
		t.Error("expected error for blank sessionID on pause")
	}

	const sid = "sess-drain-unit"
	if err := deps.Store.CreateSession(store.Session{
		ID: sid, Goal: "g", Worker: "w", Status: "running", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	defer sup.clearLiveSteerSession(sid)

	if err := PostLiveSteerNote(wb, sid, "first note"); err != nil {
		t.Fatalf("PostLiveSteerNote 1: %v", err)
	}
	notes, pause := sup.drainLiveSteer(sid)
	if pause || len(notes) != 1 || notes[0] != "first note" {
		t.Fatalf("first drain = (%v, %v), want ([first note], false)", notes, pause)
	}

	// Draining again with no new posts returns zero new notes.
	notes, pause = sup.drainLiveSteer(sid)
	if pause || len(notes) != 0 {
		t.Fatalf("second drain = (%v, %v), want ([], false)", notes, pause)
	}

	if err := PostLiveSteerNote(wb, sid, "second note"); err != nil {
		t.Fatalf("PostLiveSteerNote 2: %v", err)
	}
	if err := RequestPauseAfterWave(wb, sid); err != nil {
		t.Fatalf("RequestPauseAfterWave: %v", err)
	}
	notes, pause = sup.drainLiveSteer(sid)
	if !pause || len(notes) != 1 || notes[0] != "second note" {
		t.Fatalf("third drain = (%v, %v), want ([second note], true)", notes, pause)
	}
}
