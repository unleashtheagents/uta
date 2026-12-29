package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStatePatches_EmptyCloneMergeAndValidate(t *testing.T) {
	var empty StatePatches
	if !empty.IsEmpty() {
		t.Fatalf("zero StatePatches should be empty")
	}
	if err := empty.Validate(); err != nil {
		t.Fatalf("empty.Validate() = %v, want nil", err)
	}

	orig := StatePatches{
		SubtaskOutputs: map[string]string{"s1": "patched output"},
		SubtaskPrompts: map[string]string{"s2": "use Redis instead of Memcached"},
		WhiteboardKV:   map[string]string{"cache_backend": "redis"},
	}
	if orig.IsEmpty() {
		t.Fatalf("non-empty StatePatches reported empty")
	}
	if err := orig.Validate(); err != nil {
		t.Fatalf("valid orig.Validate() = %v", err)
	}

	cloned := orig.Clone()
	cloned.SubtaskOutputs["s1"] = "mutated"
	cloned.SubtaskPrompts["s2"] = "mutated"
	cloned.WhiteboardKV["cache_backend"] = "mutated"
	if orig.SubtaskOutputs["s1"] != "patched output" ||
		orig.SubtaskPrompts["s2"] != "use Redis instead of Memcached" ||
		orig.WhiteboardKV["cache_backend"] != "redis" {
		t.Fatalf("Clone() aliased underlying maps: %+v", orig)
	}

	merged := orig.Merge(StatePatches{
		SubtaskOutputs: map[string]string{"s1": "newer output", "s3": "extra"},
		WhiteboardKV:   map[string]string{"env": "staging"},
	})
	if merged.SubtaskOutputs["s1"] != "newer output" || merged.SubtaskOutputs["s3"] != "extra" || merged.WhiteboardKV["cache_backend"] != "redis" || merged.WhiteboardKV["env"] != "staging" {
		t.Fatalf("Merge() unexpected result: %+v", merged)
	}

	// Validation rejections: bad keys, empty prompt, oversize value, too many entries, total bytes.
	cases := []struct {
		name string
		p    StatePatches
	}{
		{"invalid output key traversal", StatePatches{SubtaskOutputs: map[string]string{"../s1": "x"}}},
		{"invalid output key space", StatePatches{SubtaskOutputs: map[string]string{"s 1": "x"}}},
		{"invalid prompt key", StatePatches{SubtaskPrompts: map[string]string{"bad/id": "prompt"}}},
		{"empty prompt value", StatePatches{SubtaskPrompts: map[string]string{"s2": "   "}}},
		{"invalid whiteboard key control char", StatePatches{WhiteboardKV: map[string]string{"bad\nkey": "v"}}},
		{"invalid whiteboard key traversal", StatePatches{WhiteboardKV: map[string]string{"a..b": "v"}}},
		{"oversize single output", StatePatches{SubtaskOutputs: map[string]string{"s1": strings.Repeat("a", MaxStatePatchValueBytes+1)}}},
	}
	for _, tc := range cases {
		if err := tc.p.Validate(); err == nil {
			t.Errorf("%s: Validate() = nil, want error", tc.name)
		}
	}

	tooMany := StatePatches{SubtaskOutputs: map[string]string{}}
	for i := 0; i <= MaxStatePatchEntries; i++ {
		tooMany.SubtaskOutputs[fmt.Sprintf("s%d", i)] = "ok"
	}
	if err := tooMany.Validate(); err == nil {
		t.Errorf("too many entries: Validate() = nil, want error")
	}

	tooBigTotal := StatePatches{SubtaskOutputs: map[string]string{}}
	chunk := strings.Repeat("z", MaxStatePatchValueBytes)
	for i := 0; i < (MaxStatePatchTotalBytes/MaxStatePatchValueBytes)+1; i++ {
		tooBigTotal.SubtaskOutputs[fmt.Sprintf("s%d", i)] = chunk
	}
	if err := tooBigTotal.Validate(); err == nil {
		t.Errorf("aggregate total bytes overflow: Validate() = nil, want error")
	}
}

func TestStatePatches_ApplyToSubtasksAndOutcomes(t *testing.T) {
	specs := []SubtaskSpec{
		{
			ID:           "s1",
			Title:        "Build",
			Prompt:       "original s1 prompt",
			Needs:        []string{},
			FilesTouched: []string{"a.go"},
			Gate:         &Gate{Cmd: "go test ./...", Args: []string{"-v"}},
		},
		{
			ID:     "s2",
			Title:  "Verify",
			Prompt: "original s2 prompt",
			Needs:  []string{"s1"},
		},
	}

	patches := StatePatches{
		SubtaskPrompts: map[string]string{
			"s2": "patched s2 prompt with extra assertions",
		},
		SubtaskOutputs: map[string]string{
			"s1": "counterfactual s1 output",
			"s0": "injected synthetic upstream artifact",
		},
	}

	patchedSpecs := patches.ApplyToSubtasks(specs)
	if len(patchedSpecs) != 2 {
		t.Fatalf("ApplyToSubtasks len = %d, want 2", len(patchedSpecs))
	}
	if patchedSpecs[0].Prompt != "original s1 prompt" {
		t.Errorf("s1 prompt unexpectedly changed: %q", patchedSpecs[0].Prompt)
	}
	if patchedSpecs[1].Prompt != "patched s2 prompt with extra assertions" {
		t.Errorf("s2 prompt = %q, want patched", patchedSpecs[1].Prompt)
	}
	if specs[1].Prompt != "original s2 prompt" {
		t.Errorf("ApplyToSubtasks mutated caller input slice")
	}
	// Mutating returned Gate/Needs must not alias input.
	patchedSpecs[0].Gate.Cmd = "mutated"
	patchedSpecs[1].Needs[0] = "mutated"
	if specs[0].Gate.Cmd != "go test ./..." || specs[1].Needs[0] != "s1" {
		t.Errorf("ApplyToSubtasks aliased nested Gate or Needs")
	}

	var storedBlobs []string
	blobPut := func(data []byte, ext string) (string, error) {
		ref := fmt.Sprintf("blob://%d.%s", len(storedBlobs)+1, ext)
		storedBlobs = append(storedBlobs, string(data))
		return ref, nil
	}

	origOutcomes := map[string]SubtaskOutcome{
		"s1": {ID: "s1", Title: "Build", Worker: "claude", Result: "old failed output", Failed: true},
	}
	updated, records, err := patches.ApplyToOutcomes(origOutcomes, blobPut)
	if err != nil {
		t.Fatalf("ApplyToOutcomes error: %v", err)
	}
	if origOutcomes["s1"].Result != "old failed output" {
		t.Fatalf("ApplyToOutcomes mutated input map")
	}
	if updated["s1"].Result != "counterfactual s1 output" || updated["s1"].Failed || updated["s1"].Worker != "claude" {
		t.Errorf("unexpected updated s1 outcome: %+v", updated["s1"])
	}
	if updated["s0"].Result != "injected synthetic upstream artifact" || updated["s0"].ID != "s0" {
		t.Errorf("unexpected injected s0 outcome: %+v", updated["s0"])
	}
	if len(records) != 2 || records[0].Target != "s0" || records[1].Target != "s1" {
		t.Fatalf("expected deterministic sorted records [s0, s1], got %+v", records)
	}
	if records[1].OriginalHash == "" || records[1].PatchedRef == "" || records[1].PatchedHash == "" || records[1].OriginalLen != len("old failed output") {
		t.Errorf("incomplete provenance record for s1: %+v", records[1])
	}
	if len(storedBlobs) != 2 {
		t.Errorf("blobPut calls = %d, want 2", len(storedBlobs))
	}

	// Propagates blobPut errors cleanly.
	_, _, putErr := patches.ApplyToOutcomes(origOutcomes, func([]byte, string) (string, error) {
		return "", errors.New("disk full")
	})
	if putErr == nil || !strings.Contains(putErr.Error(), "disk full") {
		t.Errorf("expected blobPut error propagation, got %v", putErr)
	}

	// ApplyToOutcomeSlice preserves order and appends injected IDs sorted.
	sliceOut, sliceRecs, err := patches.ApplyToOutcomeSlice([]SubtaskOutcome{
		{ID: "s1", Title: "Build", Result: "old"},
	}, nil)
	if err != nil {
		t.Fatalf("ApplyToOutcomeSlice error: %v", err)
	}
	if len(sliceOut) != 2 || sliceOut[0].ID != "s1" || sliceOut[0].Result != "counterfactual s1 output" || sliceOut[1].ID != "s0" {
		t.Errorf("unexpected ApplyToOutcomeSlice: %+v", sliceOut)
	}
	if len(sliceRecs) != 2 {
		t.Errorf("sliceRecs len = %d, want 2", len(sliceRecs))
	}
}

func TestStatePatch_ValidatePauseBeforeAndPlanDAG(t *testing.T) {
	cleaned, err := ValidatePauseBefore([]string{" s2 ", "s1", "s2"})
	if err != nil {
		t.Fatalf("ValidatePauseBefore valid: %v", err)
	}
	if len(cleaned) != 2 || cleaned[0] != "s2" || cleaned[1] != "s1" {
		t.Errorf("unexpected cleaned pause_before: %v", cleaned)
	}
	if _, err := ValidatePauseBefore([]string{"../evil"}); err == nil {
		t.Errorf("expected invalid pause_before id to fail")
	}

	if err := ValidatePlanDAG(Plan{}); err == nil {
		t.Errorf("empty plan should fail ValidatePlanDAG")
	}
	if err := ValidatePlanDAG(Plan{Subtasks: []SubtaskSpec{
		{ID: "s1", Prompt: "a", Needs: []string{"s2"}},
		{ID: "s2", Prompt: "b", Needs: []string{"s1"}},
	}}); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("cyclic plan should fail with cycle error, got %v", err)
	}
	if err := ValidatePlanDAG(Plan{Subtasks: []SubtaskSpec{
		{ID: "s1", Prompt: "a"},
		{ID: "s2", Prompt: "b", Needs: []string{"s1"}},
	}}); err != nil {
		t.Errorf("valid DAG failed ValidatePlanDAG: %v", err)
	}
}

func TestBreakpointGate_PauseContinueWithPatches(t *testing.T) {
	gate := NewBreakpointGate([]string{"s2"})
	var states []string
	var mu sync.Mutex
	pausedCh := make(chan BreakpointSnapshot, 1)
	gate.SetOnStateChange(func(state string, snap *BreakpointSnapshot) {
		mu.Lock()
		states = append(states, state)
		mu.Unlock()
		if state == "awaiting_breakpoint" && snap != nil {
			pausedCh <- *snap
		}
	})

	// Non-breakpoint node passes straight through immediately.
	dec1, err := gate.WaitIfNeeded(context.Background(), BreakpointSnapshot{SpecID: "s1"})
	if err != nil || dec1.Action != BreakpointContinue {
		t.Fatalf("non-breakpoint node returned dec=%+v err=%v", dec1, err)
	}

	// Continue while idle fails cleanly.
	if err := gate.Continue(StatePatches{}); !errors.Is(err, ErrNoActiveBreakpoint) {
		t.Fatalf("Continue when idle = %v, want ErrNoActiveBreakpoint", err)
	}

	doneCh := make(chan struct {
		dec BreakpointDecision
		err error
	}, 1)
	go func() {
		dec, werr := gate.WaitIfNeeded(context.Background(), BreakpointSnapshot{
			SessionID: "sess-1",
			SpecID:    "s2",
			Title:     "Run migrations",
			Worker:    "claude",
			Prompt:    "apply schema v2",
		})
		doneCh <- struct {
			dec BreakpointDecision
			err error
		}{dec, werr}
	}()

	select {
	case snap := <-pausedCh:
		if snap.SpecID != "s2" || snap.SessionID != "sess-1" {
			t.Fatalf("unexpected paused snapshot: %+v", snap)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for breakpoint pause")
	}

	if gate.State() != "awaiting_breakpoint" {
		t.Errorf("gate.State() = %q, want awaiting_breakpoint", gate.State())
	}
	cur, ok := gate.Current()
	if !ok || cur.SpecID != "s2" || cur.Title != "Run migrations" {
		t.Fatalf("gate.Current() = (%+v, %v)", cur, ok)
	}

	// Invalid patches rejected without releasing the breakpoint.
	if err := gate.Continue(StatePatches{SubtaskPrompts: map[string]string{"s2": "   "}}); err == nil {
		t.Fatalf("expected invalid patches to be rejected")
	}
	if _, stillPaused := gate.Current(); !stillPaused {
		t.Fatalf("breakpoint should remain paused after rejected invalid patches")
	}

	// Resume with valid counterfactual patches.
	if err := gate.Continue(StatePatches{
		SubtaskPrompts: map[string]string{"s2": "dry-run schema v2 only"},
		SubtaskOutputs: map[string]string{"s1": "overridden s1 result"},
	}); err != nil {
		t.Fatalf("gate.Continue failed: %v", err)
	}

	select {
	case res := <-doneCh:
		if res.err != nil || res.dec.Action != BreakpointContinue {
			t.Fatalf("WaitIfNeeded returned dec=%+v err=%v", res.dec, res.err)
		}
		if res.dec.StatePatches.SubtaskPrompts["s2"] != "dry-run schema v2 only" ||
			res.dec.StatePatches.SubtaskOutputs["s1"] != "overridden s1 result" {
			t.Errorf("unexpected patches delivered on continue: %+v", res.dec.StatePatches)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WaitIfNeeded release")
	}

	if gate.State() != "idle" {
		t.Errorf("gate.State() after continue = %q, want idle", gate.State())
	}
	if _, ok := gate.Current(); ok {
		t.Errorf("gate.Current() should be false after continue")
	}
	mu.Lock()
	gotStates := append([]string(nil), states...)
	mu.Unlock()
	if len(gotStates) != 2 || gotStates[0] != "awaiting_breakpoint" || gotStates[1] != "running" {
		t.Errorf("state transitions = %v, want [awaiting_breakpoint running]", gotStates)
	}
}

func TestBreakpointGate_AbortAndContextCancelAndConcurrency(t *testing.T) {
	// 1. Abort flow.
	gate := NewBreakpointGate([]string{"s2"})
	pausedCh := make(chan struct{}, 1)
	gate.SetOnStateChange(func(state string, _ *BreakpointSnapshot) {
		if state == "awaiting_breakpoint" {
			select {
			case pausedCh <- struct{}{}:
			default:
			}
		}
	})

	errCh := make(chan error, 1)
	go func() {
		_, err := gate.WaitIfNeeded(context.Background(), BreakpointSnapshot{SpecID: "s2"})
		errCh <- err
	}()
	<-pausedCh
	if err := gate.Abort("operator stopped"); err != nil {
		t.Fatalf("gate.Abort: %v", err)
	}
	err := <-errCh
	if !errors.Is(err, ErrBreakpointAborted) {
		t.Fatalf("WaitIfNeeded err = %v, want ErrBreakpointAborted", err)
	}
	if gate.State() != "aborted" {
		t.Errorf("state after abort = %q, want aborted", gate.State())
	}

	// 2. Context cancellation releases cleanly without leaking goroutine.
	gate2 := NewBreakpointGate([]string{"s3"})
	p2 := make(chan struct{}, 1)
	gate2.SetOnStateChange(func(state string, _ *BreakpointSnapshot) {
		if state == "awaiting_breakpoint" {
			select {
			case p2 <- struct{}{}:
			default:
			}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancelErrCh := make(chan error, 1)
	go func() {
		_, werr := gate2.WaitIfNeeded(ctx, BreakpointSnapshot{SpecID: "s3"})
		cancelErrCh <- werr
	}()
	<-p2
	cancel()
	select {
	case werr := <-cancelErrCh:
		if !errors.Is(werr, context.Canceled) {
			t.Fatalf("cancelled WaitIfNeeded err = %v, want context.Canceled", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cancelled breakpoint to unblock")
	}

	// 3. Concurrent breakpoints serialize cleanly with dynamic Add/Remove.
	gate3 := NewBreakpointGate(nil)
	if err := gate3.AddBreakpoint("sA"); err != nil {
		t.Fatalf("AddBreakpoint sA: %v", err)
	}
	if err := gate3.AddBreakpoint("sB"); err != nil {
		t.Fatalf("AddBreakpoint sB: %v", err)
	}
	if ids := gate3.PauseBefore(); len(ids) != 2 || ids[0] != "sA" || ids[1] != "sB" {
		t.Fatalf("PauseBefore = %v, want [sA sB]", ids)
	}
	pausedSpecs := make(chan string, 2)
	gate3.SetOnStateChange(func(state string, snap *BreakpointSnapshot) {
		if state == "awaiting_breakpoint" && snap != nil {
			pausedSpecs <- snap.SpecID
		}
	})
	var wg sync.WaitGroup
	wg.Add(2)
	for _, id := range []string{"sA", "sB"} {
		id := id
		go func() {
			defer wg.Done()
			if _, werr := gate3.WaitIfNeeded(context.Background(), BreakpointSnapshot{SpecID: id}); werr != nil {
				t.Errorf("WaitIfNeeded(%s): %v", id, werr)
			}
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-pausedSpecs:
			if err := gate3.Continue(StatePatches{}); err != nil {
				t.Errorf("Continue #%d: %v", i, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for concurrent breakpoint #%d", i)
		}
	}
	wg.Wait()
	gate3.RemoveBreakpoint("sA")
	if gate3.ShouldPause("sA") || !gate3.ShouldPause("sB") {
		t.Errorf("RemoveBreakpoint failed: PauseBefore=%v", gate3.PauseBefore())
	}
}
