package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/verifyguard"
)

// runDAG executes a plan whose subtasks have dependencies (Needs) and may
// have verification gates. Wave-by-wave execution: each wave is the set of
// not-yet-run subtasks whose deps are all completed. Within a wave, subtasks
// run in parallel under MaxParallel. A failed subtask cascades — its
// transitive dependents get marked skipped.
//
// Returns (outcomes, anyFailed, abortedByFailFast, err).
func (s *Supervisor) runDAG(ctx context.Context, sessionID string, plan Plan, req RunRequest) ([]SubtaskOutcome, bool, bool, error) {
	if err := validateDAG(plan); err != nil {
		return nil, true, true, fmt.Errorf("invalid DAG: %w", err)
	}

	n := len(plan.Subtasks)
	outcomes := make([]SubtaskOutcome, n)
	dbIDs := make([]string, n)
	workers := make([]string, n)
	provs := make([]provider.AgentProvider, n)

	for i, spec := range plan.Subtasks {
		subID := uuid.NewString()
		dbIDs[i] = subID

		workerName := req.WorkerName
		var prov provider.AgentProvider
		if spec.Worker != "" {
			if p, ok := s.deps.Registry.Get(spec.Worker); ok {
				prov = p
				workerName = spec.Worker
			}
		}
		if prov == nil {
			if p, ok := s.deps.Registry.Get(workerName); ok {
				prov = p
			}
		}
		workers[i] = workerName
		provs[i] = prov

		promptRef, _ := s.deps.Blobs.Put([]byte(spec.Prompt), "txt")
		s.dbErr(sessionID, subID, "create_subtask", s.deps.Store.CreateSubtask(store.Subtask{
			ID: subID, SessionID: sessionID, Ord: i, SpecID: spec.ID,
			Title: spec.Title, PromptRef: promptRef, Worker: workerName, Status: "pending",
			MetaJSON: subtaskSpecMeta(spec),
		}))
	}

	completed := map[string]bool{}
	failed := map[string]bool{}
	skipped := map[string]bool{}
	anyFailed := false

	var sem chan struct{}
	if req.MaxParallel > 0 {
		sem = make(chan struct{}, req.MaxParallel)
	}

	for {
		// Find all runnable in this wave; mark skips for tasks with failed deps.
		var wave []int
		allDone := true
		for i, spec := range plan.Subtasks {
			if completed[spec.ID] || failed[spec.ID] || skipped[spec.ID] {
				continue
			}
			allDone = false

			depBlocked := false
			depPending := false
			for _, dep := range spec.Needs {
				if failed[dep] || skipped[dep] {
					depBlocked = true
					break
				}
				if !completed[dep] {
					depPending = true
				}
			}
			if depBlocked {
				skipped[spec.ID] = true
				outcomes[i] = SubtaskOutcome{
					ID: spec.ID, Title: spec.Title, Worker: workers[i], Skipped: true,
					Result: "skipped: an upstream dependency failed",
				}
				s.emit(sessionID, dbIDs[i], trajectory.SubtaskSkipped, map[string]any{
					"reason": "upstream_failed", "deps": spec.Needs,
				})
				now := time.Now()
				s.dbErr(sessionID, dbIDs[i], "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
					ID:          dbIDs[i],
					Status:      "skipped",
					CompletedAt: &now,
					Error:       "upstream dependency failed",
					ErrorKind:   "blocked",
				}))
				continue
			}
			if depPending {
				continue
			}
			wave = append(wave, i)
		}

		if allDone {
			break
		}
		if len(wave) == 0 {
			// Defensive — validateDAG already caught cycles, but if we got
			// here something's off.
			return outcomes, true, false, fmt.Errorf("DAG execution stuck: no runnable subtasks remain")
		}

		// Execute the wave concurrently.
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, idx := range wave {
			i := idx
			wg.Add(1)
			go func() {
				defer wg.Done()
				if sem != nil {
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						// Context cancelled before we could acquire a slot —
						// mark the subtask as failed so the outer wave loop
						// makes progress instead of spinning on the same wave.
						cancelErr := ctx.Err()
						now := time.Now()
						s.dbErr(sessionID, dbIDs[i], "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
							ID: dbIDs[i], Status: "failed", CompletedAt: &now,
							Error: cancelErr.Error(), ErrorKind: "cancelled",
						}))
						s.emit(sessionID, dbIDs[i], trajectory.SubtaskFailed, map[string]any{
							"spec_id": plan.Subtasks[i].ID, "error": cancelErr.Error(), "kind": "cancelled",
						})
						mu.Lock()
						outcomes[i] = SubtaskOutcome{
							ID: plan.Subtasks[i].ID, Title: plan.Subtasks[i].Title, Worker: workers[i], Failed: true,
							Result: fmt.Sprintf("failed (cancelled): %v", cancelErr),
						}
						failed[plan.Subtasks[i].ID] = true
						anyFailed = true
						mu.Unlock()
						return
					}
					defer func() { <-sem }()
				}
				mu.Lock()
				snap := make([]SubtaskOutcome, 0, len(req.PriorOutcomes)+len(outcomes))
				snap = append(snap, req.PriorOutcomes...)
				snap = append(snap, outcomes...)
				mu.Unlock()
				allNeeds := append(append([]string(nil), plan.Subtasks[i].PriorNeeds...), plan.Subtasks[i].Needs...)
				upstreamSummary := buildUpstreamOutcomeSummary(snap, allNeeds)
				outcome := s.runDAGSubtask(ctx, sessionID, dbIDs[i], plan.Subtasks[i], provs[i], workers[i], req, upstreamSummary)
				mu.Lock()
				outcomes[i] = outcome
				if outcome.Failed {
					failed[plan.Subtasks[i].ID] = true
					anyFailed = true
				} else {
					completed[plan.Subtasks[i].ID] = true
				}
				mu.Unlock()
			}()
		}
		wg.Wait()

		// Inter-wave compaction: when CompactOutputsOver is set and downstream
		// waves remain, distill oversized wave results now so downstream
		// workers receive crisp findings instead of raw transcripts.
		if req.CompactOutputsOver > 0 {
			hasDownstream := false
			for _, spec := range plan.Subtasks {
				if !completed[spec.ID] && !failed[spec.ID] && !skipped[spec.ID] {
					hasDownstream = true
					break
				}
			}
			if hasDownstream {
				synthName := firstNonEmpty(req.SynthName, req.WorkerName)
				synthProv, _ := s.deps.Registry.Get(synthName)
				waveOutcomes := make([]SubtaskOutcome, len(wave))
				for k, idx := range wave {
					waveOutcomes[k] = outcomes[idx]
				}
				compacted := s.compactOutcomes(ctx, sessionID, synthProv, waveOutcomes, req)
				for k, idx := range wave {
					outcomes[idx] = compacted[k]
				}
			}
		}

		if anyFailed && req.FailFast {
			// Cascade skips for everything still pending.
			for i, spec := range plan.Subtasks {
				if completed[spec.ID] || failed[spec.ID] || skipped[spec.ID] {
					continue
				}
				skipped[spec.ID] = true
				outcomes[i] = SubtaskOutcome{
					ID: spec.ID, Title: spec.Title, Worker: workers[i], Skipped: true,
					Result: "skipped: fail-fast triggered by a sibling failure",
				}
				s.emit(sessionID, dbIDs[i], trajectory.SubtaskSkipped, map[string]any{"reason": "fail_fast"})
				now := time.Now()
				s.dbErr(sessionID, dbIDs[i], "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
					ID: dbIDs[i], Status: "skipped", CompletedAt: &now,
					Error: "fail-fast triggered", ErrorKind: "blocked",
				}))
			}
			return outcomes, anyFailed, true, nil
		}
	}

	return outcomes, anyFailed, false, nil
}

// runDAGSubtask runs one subtask, then (if present) the gate, with optional
// retry-producer loop on gate failure.
func (s *Supervisor) runDAGSubtask(ctx context.Context, sessionID, subtaskID string, spec SubtaskSpec, prov provider.AgentProvider, workerName string, req RunRequest, upstreamSummary string) SubtaskOutcome {
	startedAt := time.Now()
	s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{ID: subtaskID, Status: "running", StartedAt: &startedAt}))
	s.emit(sessionID, subtaskID, trajectory.SubtaskStarted, map[string]any{
		"spec_id": spec.ID, "title": spec.Title, "worker": workerName, "needs": spec.Needs,
	})

	maxRetries := 0
	if spec.Gate != nil && spec.Gate.RetryProducer {
		maxRetries = spec.Gate.MaxRetries
		if maxRetries <= 0 {
			maxRetries = 1
		}
	}

	lastResult, lastErr := s.runInWorkspace(ctx, sessionID, subtaskID, spec, req, func(wreq RunRequest, note string) (provider.RunResult, error) {
		return s.runGatedAttempts(ctx, sessionID, subtaskID, spec, prov, wreq, upstreamSummary, note, maxRetries)
	})

	completedAt := time.Now()
	rawRef := ""
	if len(lastResult.RawOutput) > 0 {
		if ref, perr := s.deps.Blobs.Put(lastResult.RawOutput, providerBlobExt(workerName)); perr == nil {
			rawRef = ref
		}
	}

	if lastErr != nil {
		kind := classifyError(lastErr, ctx)
		s.emit(sessionID, subtaskID, trajectory.SubtaskFailed, map[string]any{
			"spec_id": spec.ID, "error": lastErr.Error(), "kind": kind,
		})
		s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
			ID: subtaskID, ProviderSessionID: lastResult.SessionID, Status: "failed",
			StartedAt: &startedAt, CompletedAt: &completedAt,
			ResultText: Truncate(lastResult.FinalText, 8000), RawOutputRef: rawRef,
			Error: lastErr.Error(), ErrorKind: kind,
		}))
		return SubtaskOutcome{
			ID: spec.ID, Title: spec.Title, Worker: workerName,
			Result: fmt.Sprintf("failed (%s): %v", kind, lastErr), Failed: true,
		}
	}

	resultRef := ""
	if lastResult.FinalText != "" && s.deps.Blobs != nil {
		if ref, perr := s.deps.Blobs.Put([]byte(lastResult.FinalText), "txt"); perr == nil {
			resultRef = ref
		}
	}
	s.emit(sessionID, subtaskID, trajectory.SubtaskCompleted, map[string]any{
		"spec_id": spec.ID, "chars": len(lastResult.FinalText), "provider_session_id": lastResult.SessionID,
		"tokens_in": lastResult.TokensIn, "tokens_out": lastResult.TokensOut, "usd_cents": lastResult.ApproxUSDCents,
		"exact_usd": lastResult.ExactUSD, "result_ref": resultRef,
	})
	s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
		ID: subtaskID, ProviderSessionID: lastResult.SessionID, Status: "completed",
		StartedAt: &startedAt, CompletedAt: &completedAt,
		ResultText: Truncate(lastResult.FinalText, 8000), RawOutputRef: rawRef,
		MetaJSON: subtaskFullMeta(spec, lastResult.TokensIn, lastResult.TokensOut, lastResult.ApproxUSDCents, lastResult.ExactUSD, resultRef),
	}))
	return SubtaskOutcome{ID: spec.ID, Title: spec.Title, Worker: workerName, Result: lastResult.FinalText}
}

// runGatedAttempts runs the subtask's worker and then its gate, re-running
// the worker with the gate's output while the gate fails and retries remain.
// Both run in req.Workdir — the shared working directory, or the subtask's
// own workspace. note is appended to the worker's prompt (it explains a
// re-run after a workspace conflict).
func (s *Supervisor) runGatedAttempts(ctx context.Context, sessionID, subtaskID string, spec SubtaskSpec, prov provider.AgentProvider, req RunRequest, upstreamSummary, note string, maxRetries int) (provider.RunResult, error) {
	var lastResult provider.RunResult
	var lastErr error
	var gateOutput string

	// guard watches the checks from the first failed gate on. The first
	// attempt was the work itself and may write tests freely; a retry is a
	// repair and has to satisfy the checks as they stand.
	var guard *verifyguard.Guard
	var guardFeedback string
	var outstanding []verifyguard.Violation

	for attempt := 0; attempt <= maxRetries; attempt++ {
		prompt := upstreamSummary + spec.Prompt + note
		if attempt > 0 {
			// A gate that fails without printing anything (`test -f out.txt`)
			// still has to tell the worker that it failed.
			captured := gateOutput
			if strings.TrimSpace(captured) == "" {
				captured = "(the command printed nothing)"
			}
			prompt += "\n\n---\nYour previous attempt failed the verification gate (`" + spec.Gate.Cmd + "`). Captured output:\n\n" +
				captured +
				"\n\nFix the underlying issue and produce a corrected result. Do not just restate the task."
			if guardFeedback != "" {
				prompt += "\n\n" + guardFeedback
			}
			s.emit(sessionID, subtaskID, trajectory.ProducerRetried, map[string]any{
				"attempt": attempt, "max_retries": maxRetries, "gate_cmd": spec.Gate.Cmd,
			})
		}

		subCtx, subCancel := context.WithTimeout(ctx, subtaskTimeout(spec, req))
		res, err := s.callProvider(subCtx, sessionID, subtaskID, prov, prompt, req)
		subCancel()
		lastResult = res
		lastErr = err

		if err != nil {
			break
		}

		if spec.Gate == nil {
			break
		}

		guardFeedback, outstanding = "", nil
		if guard != nil {
			rep, gerr := guard.Audit()
			switch {
			case gerr != nil:
				s.emit(sessionID, subtaskID, trajectory.GateTampered, map[string]any{
					"cmd": spec.Gate.Cmd, "attempt": attempt, "error": gerr.Error(),
				})
			case !rep.Clean():
				outstanding = rep.Outstanding()
				guardFeedback = rep.Feedback()
				s.emit(sessionID, subtaskID, trajectory.GateTampered, map[string]any{
					"cmd": spec.Gate.Cmd, "attempt": attempt, "spec_id": spec.ID,
					"violations": rep.Violations,
					"restored":   len(rep.Violations) - len(outstanding),
					"left":       len(outstanding),
				})
			}
		}

		s.emit(sessionID, subtaskID, trajectory.GateStarted, map[string]any{
			"cmd": spec.Gate.Cmd, "attempt": attempt,
		})
		gateRes := runGate(ctx, spec.Gate, req.Workdir, req.Env)
		// A gate that exits 0 only because of a change the guard could not
		// undo has not passed.
		passed := gateRes.Passed() && len(outstanding) == 0
		evKind := trajectory.GateFailed
		if passed {
			evKind = trajectory.GatePassed
		}
		payload := map[string]any{
			"cmd":         spec.Gate.Cmd,
			"exit":        gateRes.ExitCode,
			"duration_ms": gateRes.Duration.Milliseconds(),
			"stdout_tail": Truncate(gateRes.Stdout, 2000),
			"stderr_tail": Truncate(gateRes.Stderr, 2000),
			"err":         errString(gateRes.Err),
		}
		if gateRes.Sandbox != "" {
			payload["sandbox"] = gateRes.Sandbox
		}
		if gateRes.Passed() && !passed {
			payload["weakened_checks"] = len(outstanding)
		}
		s.emit(sessionID, subtaskID, evKind, payload)

		if passed {
			break
		}

		gateOutput = gateRes.CombinedOutputTail(4000)
		if gateRes.Passed() {
			gateOutput = "The gate now exits 0, but only with changes that weaken the checks still in place. That does not count as a fix."
		}

		if attempt == maxRetries {
			if gateRes.Passed() {
				lastErr = fmt.Errorf("gate %q passes only with weakened checks after %d attempt(s): %s",
					spec.Gate.Cmd, attempt+1, outstanding[0])
			} else {
				lastErr = fmt.Errorf("gate %q failed after %d attempt(s): exit %d", spec.Gate.Cmd, attempt+1, gateRes.ExitCode)
			}
			break
		}

		if guard == nil && req.GateGuard != nil {
			g := verifyguard.New(req.GateGuard, req.Workdir)
			if serr := g.Snapshot(); serr != nil {
				s.emit(sessionID, subtaskID, trajectory.GateTampered, map[string]any{
					"cmd": spec.Gate.Cmd, "attempt": attempt, "error": "snapshot failed, guard off: " + serr.Error(),
				})
			} else {
				guard = g
			}
		}
	}
	return lastResult, lastErr
}

// validateDAG checks the plan for missing dep references and cycles.
func validateDAG(plan Plan) error {
	idx := map[string]int{}
	for i, s := range plan.Subtasks {
		if s.ID == "" {
			return fmt.Errorf("subtask %d has empty id", i)
		}
		if _, dup := idx[s.ID]; dup {
			return fmt.Errorf("duplicate subtask id %q", s.ID)
		}
		idx[s.ID] = i
	}
	for _, s := range plan.Subtasks {
		for _, dep := range s.Needs {
			if _, ok := idx[dep]; !ok {
				return fmt.Errorf("subtask %q needs %q which does not exist", s.ID, dep)
			}
		}
	}
	// DFS cycle detection.
	color := map[string]int{} // 0=white 1=gray 2=black
	var dfs func(id string, path []string) error
	dfs = func(id string, path []string) error {
		switch color[id] {
		case 1:
			return fmt.Errorf("cycle: %s -> %s", strings.Join(append(path, id), " -> "), id)
		case 2:
			return nil
		}
		color[id] = 1
		for _, dep := range plan.Subtasks[idx[id]].Needs {
			if err := dfs(dep, append(path, id)); err != nil {
				return err
			}
		}
		color[id] = 2
		return nil
	}
	for _, s := range plan.Subtasks {
		if err := dfs(s.ID, nil); err != nil {
			return err
		}
	}
	return nil
}

func errString(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

// buildUpstreamOutcomeSummary formats the results of completed upstream subtasks
// listed in needs into a Markdown section that is prepended to a dependent subtask's prompt.
func buildUpstreamOutcomeSummary(outcomes []SubtaskOutcome, needs []string) string {
	if len(needs) == 0 {
		return ""
	}
	outcomeMap := make(map[string]SubtaskOutcome, len(outcomes))
	for _, o := range outcomes {
		if o.ID != "" {
			outcomeMap[o.ID] = o
		}
	}

	var sb strings.Builder
	sb.WriteString("## Upstream Dependency Outcomes\n\n")
	written := 0
	for _, depID := range needs {
		out, ok := outcomeMap[depID]
		if !ok || strings.TrimSpace(out.Result) == "" || out.Skipped || out.Failed {
			continue
		}
		title := out.Title
		if title == "" {
			title = depID
		}
		fmt.Fprintf(&sb, "### Output from subtask %s (%s):\n%s\n\n", depID, title, strings.TrimSpace(out.Result))
		written++
	}
	if written == 0 {
		return ""
	}
	sb.WriteString("---\n\n")
	return sb.String()
}
