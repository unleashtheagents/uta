package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/hooks"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/verifyguard"
)

const defaultMaxDynamicSubtasks = 12

// ParseReplanDirective inspects a completed worker subtask's output for an
// explicit `UTA_REPLAN:` JSON directive requesting dynamic DAG expansion:
//
//   - Single-line: `UTA_REPLAN: {"add":[{"id":"...","title":"...","prompt":"..."}]}`
//   - Multi-line:  `UTA_REPLAN:\n{ "add": [ ... ] }`
//   - Fenced:      ```json UTA_REPLAN\n{ "add": [ ... ] }\n``` or `UTA_REPLAN:` followed by ```json
//
// String-literal-aware brace matching ensures `{` / `}` inside prompt text do
// not truncate extraction. Returns (specs, true) only when at least one valid
// SubtaskSpec with a non-empty prompt is present in "add".
func ParseReplanDirective(output string) ([]SubtaskSpec, bool) {
	const marker = "UTA_REPLAN"
	searchFrom := 0
	for searchFrom < len(output) {
		rel := strings.Index(output[searchFrom:], marker)
		if rel < 0 {
			return nil, false
		}
		pos := searchFrom + rel
		afterMarker := pos + len(marker)
		searchFrom = afterMarker

		if pos > 0 && isReplanIdentByte(output[pos-1]) {
			continue
		}
		if afterMarker < len(output) && isReplanIdentByte(output[afterMarker]) {
			continue
		}

		lineStart := strings.LastIndexByte(output[:pos], '\n') + 1
		linePrefix := strings.TrimSpace(output[lineStart:pos])
		inFenceHeader := strings.HasPrefix(linePrefix, "```")

		rest := output[afterMarker:]
		i := 0
		for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t') {
			i++
		}
		hasColon := i < len(rest) && rest[i] == ':'
		if hasColon {
			i++
		} else if !inFenceHeader {
			continue
		}

		for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == '\r' || rest[i] == '\n') {
			i++
		}
		if strings.HasPrefix(rest[i:], "```") {
			nl := strings.IndexByte(rest[i:], '\n')
			if nl < 0 {
				continue
			}
			i += nl + 1
			for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == '\r' || rest[i] == '\n') {
				i++
			}
		}
		if i >= len(rest) || rest[i] != '{' {
			continue
		}
		end := matchCloseBrace(rest, i)
		if end <= i {
			continue
		}
		var payload struct {
			Add []SubtaskSpec `json:"add"`
		}
		if err := json.Unmarshal([]byte(rest[i:end+1]), &payload); err != nil || len(payload.Add) == 0 {
			continue
		}
		specs := make([]SubtaskSpec, len(payload.Add))
		valid := true
		for k, sp := range payload.Add {
			sp.ID = strings.TrimSpace(sp.ID)
			sp.Title = strings.TrimSpace(sp.Title)
			sp.Prompt = strings.TrimSpace(sp.Prompt)
			sp.Worker = strings.TrimSpace(sp.Worker)
			if sp.Prompt == "" {
				valid = false
				break
			}
			specs[k] = sp
		}
		if !valid {
			continue
		}
		return specs, true
	}
	return nil, false
}

func isReplanIdentByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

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
	defer s.clearLiveSteerSession(sessionID)

	plan.Subtasks = append([]SubtaskSpec(nil), plan.Subtasks...)
	n := len(plan.Subtasks)
	outcomes := make([]SubtaskOutcome, n)
	dbIDs := make([]string, n)
	workers := make([]string, n)
	provs := make([]provider.AgentProvider, n)

	maxTotal := req.MaxSubtasks
	if maxTotal <= 0 {
		maxTotal = defaultMaxDynamicSubtasks
	}
	replannedParents := map[string]bool{}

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

	var liveSteerNotes []string
	wavesCompleted := 0
	pausedByOperator := false

	// Ephemeral loopback Peer Mailbox MCP server: lazily started when
	// EnablePeerMailbox is true and a wave runs (especially >= 2 parallel
	// subtasks). Deferred Close ensures clean shutdown and temp file cleanup.
	var pmSess *peerMailboxSession
	defer func() {
		if pmSess != nil {
			pmSess.Close()
		}
	}()
	baseWorkerReq := req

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

		if wavesCompleted > 0 {
			moreNotes, morePause := s.drainLiveSteer(sessionID)
			if len(moreNotes) > 0 {
				liveSteerNotes = append(liveSteerNotes, moreNotes...)
			}
			if pausedByOperator || morePause {
				pauseMsg := fmt.Sprintf("paused after wave by operator — resume with: uta run --resume-session %s", sessionID)
				now := time.Now()
				for i, spec := range plan.Subtasks {
					if completed[spec.ID] || failed[spec.ID] || skipped[spec.ID] {
						continue
					}
					skipped[spec.ID] = true
					outcomes[i] = SubtaskOutcome{
						ID: spec.ID, Title: spec.Title, Worker: workers[i], Skipped: true,
						Result: "cancelled: " + pauseMsg,
					}
					s.emit(sessionID, dbIDs[i], trajectory.SubtaskSkipped, map[string]any{
						"spec_id": spec.ID, "reason": "operator_pause",
					})
					s.dbErr(sessionID, dbIDs[i], "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
						ID: dbIDs[i], Status: "cancelled", CompletedAt: &now,
						Error: pauseMsg, ErrorKind: "cancelled",
					}))
				}
				s.emit(sessionID, "", trajectory.SubtaskStdout, map[string]any{
					"type": "operator_pause", "message": pauseMsg,
				})
				return outcomes, anyFailed, false, fmt.Errorf("%s: %w", pauseMsg, context.Canceled)
			}
		} else {
			if preNotes, _ := s.drainLiveSteer(sessionID); len(preNotes) > 0 {
				liveSteerNotes = append(liveSteerNotes, preNotes...)
			}
		}

		waveSteerCtx := formatLiveSteerContext(liveSteerNotes)

		// Start ephemeral loopback Peer Mailbox MCP server when enabled and a
		// parallel wave (>= 2 subtasks) runs (or once already started for the session).
		waveReq := baseWorkerReq
		var wavePeerIDs []string
		if req.EnablePeerMailbox && (len(wave) >= 2 || pmSess != nil) {
			if pmSess == nil {
				pm, pmErr := s.startPeerMailboxSession(ctx, sessionID, req)
				if pmErr != nil {
					s.emit(sessionID, "", trajectory.SubtaskStdout, map[string]any{
						"peer_mailbox_error": pmErr.Error(),
					})
				} else {
					pmSess = pm
					pmSess.applyToRequest(&baseWorkerReq)
					waveReq = baseWorkerReq
				}
			}
			if pmSess != nil {
				wavePeerIDs = make([]string, len(wave))
				for k, idx := range wave {
					wavePeerIDs[k] = plan.Subtasks[idx].ID
				}
			}
		}

		// Execute the wave concurrently.
		var wg sync.WaitGroup
		var mu sync.Mutex
		var bpAbortErr error
		for _, idx := range wave {
			i := idx
			origSpecID := plan.Subtasks[i].ID
			origTitle := plan.Subtasks[i].Title
			wg.Add(1)
			go func() {
				defer wg.Done()
				if sem != nil {
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						if suspendedFromErrOrContext(nil, ctx) != nil {
							return
						}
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
							"spec_id": origSpecID, "error": cancelErr.Error(), "kind": "cancelled",
						})
						mu.Lock()
						outcomes[i] = SubtaskOutcome{
							ID: origSpecID, Title: origTitle, Worker: workers[i], Failed: true,
							Result: fmt.Sprintf("failed (cancelled): %v", cancelErr),
						}
						failed[origSpecID] = true
						anyFailed = true
						mu.Unlock()
						return
					}
					defer func() { <-sem }()
				}
				mu.Lock()
				spec := cloneSubtaskSpec(plan.Subtasks[i])
				snap := make([]SubtaskOutcome, 0, len(req.PriorOutcomes)+len(outcomes))
				snap = append(snap, req.PriorOutcomes...)
				snap = append(snap, outcomes...)
				mu.Unlock()
				allNeeds := append(append([]string(nil), spec.PriorNeeds...), spec.Needs...)
				upstreamSummary := buildUpstreamOutcomeSummary(snap, allNeeds) + waveSteerCtx

				// Node Breakpoint Gate: pause cleanly right before executing
				// spec if configured in BreakpointGate.PauseBefore.
				if waveReq.BreakpointGate != nil && waveReq.BreakpointGate.ShouldPause(spec.ID) {
					dec, berr := waveReq.BreakpointGate.WaitIfNeeded(ctx, BreakpointSnapshot{
						SessionID:     sessionID,
						SpecID:        spec.ID,
						Title:         spec.Title,
						Worker:        workers[i],
						Prompt:        spec.Prompt,
						Needs:         append([]string(nil), spec.Needs...),
						PriorOutcomes: snap,
						PausedAt:      time.Now().UTC(),
					})
					if berr != nil || dec.Action == BreakpointAbort {
						abortErr := berr
						if abortErr == nil {
							abortErr = ErrBreakpointAborted
						}
						now := time.Now()
						s.dbErr(sessionID, dbIDs[i], "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
							ID: dbIDs[i], Status: "cancelled", CompletedAt: &now,
							Error: abortErr.Error(), ErrorKind: "cancelled",
						}))
						s.emit(sessionID, dbIDs[i], trajectory.SubtaskFailed, map[string]any{
							"spec_id": spec.ID, "error": abortErr.Error(), "kind": "cancelled", "breakpoint": true,
						})
						mu.Lock()
						outcomes[i] = SubtaskOutcome{
							ID: spec.ID, Title: spec.Title, Worker: workers[i], Failed: true,
							Result: "cancelled: " + abortErr.Error(),
						}
						failed[spec.ID] = true
						anyFailed = true
						if bpAbortErr == nil {
							bpAbortErr = abortErr
						}
						mu.Unlock()
						return
					}
					if !dec.StatePatches.IsEmpty() {
						if patchedPrompt, ok := dec.StatePatches.SubtaskPrompts[spec.ID]; ok && strings.TrimSpace(patchedPrompt) != "" {
							spec.Prompt = patchedPrompt
						}
						if len(dec.StatePatches.SubtaskPrompts) > 0 {
							mu.Lock()
							plan.Subtasks = dec.StatePatches.ApplyToSubtasks(plan.Subtasks)
							mu.Unlock()
						}
						if len(dec.StatePatches.SubtaskOutputs) > 0 {
							if updatedSnap, _, perr := dec.StatePatches.ApplyToOutcomeSlice(snap, nil); perr == nil {
								snap = updatedSnap
								upstreamSummary = buildUpstreamOutcomeSummary(snap, allNeeds) + waveSteerCtx
							}
							mu.Lock()
							for j := range outcomes {
								if patchedOut, ok := dec.StatePatches.SubtaskOutputs[outcomes[j].ID]; ok {
									outcomes[j].Result = patchedOut
									outcomes[j].Failed = false
									outcomes[j].Skipped = false
								}
							}
							mu.Unlock()
						}
						if len(dec.StatePatches.WhiteboardKV) > 0 {
							s.applyWhiteboardPatchKV(sessionID, dec.StatePatches.WhiteboardKV)
						}
					}
				}

				if pmSess != nil {
					upstreamSummary = PeerMailboxPromptHint(spec.ID, wavePeerIDs) + "\n" + upstreamSummary
				}

				outcome := s.runDAGSubtask(ctx, sessionID, dbIDs[i], spec, provs[i], workers[i], waveReq, upstreamSummary)
				mu.Lock()
				outcomes[i] = outcome
				if outcome.Failed {
					failed[origSpecID] = true
					anyFailed = true
				} else if suspendedFromErrOrContext(nil, ctx) == nil {
					completed[origSpecID] = true
				}
				mu.Unlock()
			}()
		}
		wg.Wait()
		if susp := suspendedFromErrOrContext(nil, ctx); susp != nil {
			return outcomes, anyFailed, false, susp
		}
		if bpAbortErr != nil {
			return outcomes, anyFailed, false, bpAbortErr
		}
		wavesCompleted++

		// Universal lifecycle hook: WaveComplete.
		if hookMgr := s.effectiveHooks(req); hookMgr != nil {
			waveSpecIDs := make([]string, len(wave))
			waveFailed := 0
			for k, idx := range wave {
				waveSpecIDs[k] = plan.Subtasks[idx].ID
				if outcomes[idx].Failed {
					waveFailed++
				}
			}
			waveRes := hookMgr.Fire(ctx, hooks.EventWaveComplete, hooks.HookPayload{
				Event:     hooks.EventWaveComplete,
				SessionID: sessionID,
				Workdir:   req.Workdir,
				Wave:      wavesCompleted,
				IsError:   waveFailed > 0,
				Metadata: map[string]any{
					"spec_ids":    waveSpecIDs,
					"wave_size":   len(wave),
					"wave_failed": waveFailed,
				},
			})
			if waveRes.Decision == hooks.DecisionDeny {
				return outcomes, true, false, fmt.Errorf("wave %d denied by WaveComplete hook: %s", wavesCompleted, firstNonEmpty(strings.TrimSpace(waveRes.Reason), "denied"))
			}
		}

		// Mid-wave dynamic DAG replanning: inspect completed subtasks in this
		// wave for explicit `UTA_REPLAN:` directives before compaction so
		// raw directives are never stripped and newly spawned downstream nodes
		// trigger inter-wave compaction when CompactOutputsOver is set.
		if !(anyFailed && req.FailFast) {
			for _, idx := range wave {
				parentSpec := plan.Subtasks[idx]
				if outcomes[idx].Failed || outcomes[idx].Skipped || replannedParents[parentSpec.ID] {
					continue
				}
				rawAdded, ok := ParseReplanDirective(outcomes[idx].Result)
				if !ok {
					continue
				}
				// Hard-cap at max 1 replan expansion per parent subtask so runaway
				// expansion loops are impossible.
				replannedParents[parentSpec.ID] = true

				remaining := maxTotal - len(plan.Subtasks)
				if remaining <= 0 {
					continue
				}
				if len(rawAdded) > remaining {
					rawAdded = rawAdded[:remaining]
				}

				existingIDs := make(map[string]bool, len(plan.Subtasks))
				reservedIDs := make(map[string]bool, len(plan.Subtasks)+len(rawAdded))
				for _, existing := range plan.Subtasks {
					existingIDs[existing.ID] = true
					reservedIDs[existing.ID] = true
				}
				for _, sp := range rawAdded {
					if sp.ID != "" {
						reservedIDs[sp.ID] = true
					}
				}

				added := make([]SubtaskSpec, 0, len(rawAdded))
				validBatch := true
				seq := 1
				prefix := parentSpec.ID
				if len(prefix) > 48 {
					prefix = prefix[:48]
				}
				for _, sp := range rawAdded {
					if sp.ID == "" {
						for {
							cand := fmt.Sprintf("%s.r%d", prefix, seq)
							seq++
							if !reservedIDs[cand] && isValidSubtaskID(cand) {
								sp.ID = cand
								reservedIDs[cand] = true
								break
							}
						}
					} else if !isValidSubtaskID(sp.ID) || existingIDs[sp.ID] {
						validBatch = false
						break
					}
					if sp.Title == "" {
						sp.Title = sp.ID
					}
					if !validSubtaskIsolation(sp.Isolation) {
						sp.Isolation = ""
					}
					if sp.Worker != "" && s.deps.Registry != nil {
						if _, regOK := s.deps.Registry.Get(sp.Worker); !regOK {
							sp.Worker = ""
						}
					}

					// Every dynamically spawned subtask automatically depends on at
					// least its parent subtask ID, deduplicating repeated entries.
					needs := make([]string, 0, len(sp.Needs)+1)
					seenNeed := map[string]bool{parentSpec.ID: true}
					needs = append(needs, parentSpec.ID)
					for _, dep := range sp.Needs {
						dep = strings.TrimSpace(dep)
						if dep == "" || seenNeed[dep] {
							continue
						}
						seenNeed[dep] = true
						needs = append(needs, dep)
					}
					sp.Needs = needs
					added = append(added, sp)
				}
				if !validBatch || len(added) == 0 {
					continue
				}

				candidatePlan := Plan{
					Subtasks: append(append([]SubtaskSpec(nil), plan.Subtasks...), added...),
				}
				if err := validateDAG(candidatePlan); err != nil {
					continue
				}

				baseOrd := len(plan.Subtasks)
				plan.Subtasks = candidatePlan.Subtasks
				for k, sp := range added {
					ord := baseOrd + k
					subID := uuid.NewString()
					workerName := req.WorkerName
					var prov provider.AgentProvider
					if sp.Worker != "" && s.deps.Registry != nil {
						if p, regOK := s.deps.Registry.Get(sp.Worker); regOK {
							prov = p
							workerName = sp.Worker
						}
					}
					if prov == nil && s.deps.Registry != nil {
						if p, regOK := s.deps.Registry.Get(workerName); regOK {
							prov = p
						}
					}
					dbIDs = append(dbIDs, subID)
					workers = append(workers, workerName)
					provs = append(provs, prov)
					outcomes = append(outcomes, SubtaskOutcome{})

					var promptRef string
					if s.deps.Blobs != nil {
						promptRef, _ = s.deps.Blobs.Put([]byte(sp.Prompt), "txt")
					}
					s.dbErr(sessionID, subID, "create_subtask", s.deps.Store.CreateSubtask(store.Subtask{
						ID: subID, SessionID: sessionID, Ord: ord, SpecID: sp.ID,
						Title: sp.Title, PromptRef: promptRef, Worker: workerName, Status: "pending",
						MetaJSON: subtaskSpecMeta(sp),
					}))
				}

				s.emit(sessionID, "", trajectory.PlanProposed, map[string]any{
					"source":         "dynamic-replan",
					"parent_spec_id": parentSpec.ID,
					"added":          added,
					"subtasks":       plan.Subtasks,
				})
			}
		}

		drainedNotes, pauseAfterWave := s.drainLiveSteer(sessionID)
		if len(drainedNotes) > 0 {
			liveSteerNotes = append(liveSteerNotes, drainedNotes...)
		}
		if pauseAfterWave {
			pausedByOperator = true
		}

		// Inter-wave compaction: when CompactOutputsOver is set and downstream
		// waves remain, distill oversized wave results now so downstream
		// workers receive crisp findings instead of raw transcripts.
		if req.CompactOutputsOver > 0 && !pausedByOperator {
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

	if len(liveSteerNotes) > 0 && !req.SkipSynthesis {
		outcomes = append(outcomes, SubtaskOutcome{
			ID:     "operator-steer",
			Title:  "Live Operator Steering",
			Result: formatLiveSteerContext(liveSteerNotes),
		})
	}

	return outcomes, anyFailed, false, nil
}

// runDAGSubtask runs one subtask, then (if present) the gate, with optional
// retry-producer loop on gate failure.
func (s *Supervisor) runDAGSubtask(ctx context.Context, sessionID, subtaskID string, spec SubtaskSpec, prov provider.AgentProvider, workerName string, req RunRequest, upstreamSummary string) SubtaskOutcome {
	startedAt := time.Now()
	if prov == nil {
		errMsg := fmt.Sprintf("worker %q not registered", workerName)
		s.emit(sessionID, subtaskID, trajectory.SubtaskFailed, map[string]any{
			"spec_id": spec.ID, "error": errMsg, "kind": "config",
		})
		s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
			ID: subtaskID, Status: "failed", StartedAt: &startedAt, CompletedAt: &startedAt,
			Error: errMsg, ErrorKind: "config",
		}))
		return SubtaskOutcome{
			ID: spec.ID, Title: spec.Title, Worker: workerName,
			Result: "failed (config): " + errMsg, Failed: true,
		}
	}
	s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{ID: subtaskID, Status: "running", StartedAt: &startedAt}))
	s.emit(sessionID, subtaskID, trajectory.SubtaskStarted, map[string]any{
		"spec_id": spec.ID, "title": spec.Title, "worker": workerName, "needs": spec.Needs,
	})

	var cacheKey string
	if req.NodeCacheTTL > 0 {
		cacheKey = ComputeNodeCacheKey(ctx, req.Workdir, upstreamSummary+spec.Prompt, workerName, spec.Gate)
		if cachedText, blobRef, hit := s.lookupNodeCache(cacheKey); hit {
			completedAt := time.Now()
			s.emit(sessionID, subtaskID, trajectory.SubtaskCompleted, map[string]any{
				"spec_id": spec.ID, "chars": len(cachedText), "result_ref": blobRef,
				"cache_hit": true, "cache_key": cacheKey,
			})
			s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
				ID: subtaskID, Status: "completed", StartedAt: &startedAt, CompletedAt: &completedAt,
				ResultText: Truncate(cachedText, 8000),
				MetaJSON:   subtaskFullMeta(spec, 0, 0, 0, 0, blobRef),
			}))
			outcome := SubtaskOutcome{ID: spec.ID, Title: spec.Title, Worker: workerName, Result: cachedText}
			s.fireTaskCompletedHook(ctx, sessionID, subtaskID, spec, workerName, req, outcome)
			return outcome
		}
	}

	maxRetries := 0
	if spec.Gate != nil && spec.Gate.RetryProducer {
		maxRetries = spec.Gate.MaxRetries
		if maxRetries <= 0 {
			maxRetries = 1
		}
	}

	subtaskCtx := withSubtaskSpecID(ctx, spec.ID)
	lastResult, lastErr := s.runInWorkspace(subtaskCtx, sessionID, subtaskID, spec, req, func(wreq RunRequest, note string) (provider.RunResult, error) {
		return s.runGatedAttempts(subtaskCtx, sessionID, subtaskID, spec, prov, wreq, upstreamSummary, note, maxRetries)
	})

	completedAt := time.Now()
	rawRef := ""
	if len(lastResult.RawOutput) > 0 {
		if ref, perr := s.deps.Blobs.Put(lastResult.RawOutput, providerBlobExt(workerName)); perr == nil {
			rawRef = ref
		}
	}

	if lastErr != nil {
		if susp := suspendedFromErrOrContext(lastErr, ctx); susp != nil {
			s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
				ID: subtaskID, ProviderSessionID: lastResult.SessionID, Status: "awaiting_signature",
				StartedAt: &startedAt, CompletedAt: &completedAt,
				ResultText: Truncate(lastResult.FinalText, 8000), RawOutputRef: rawRef,
				Error: susp.Error(), ErrorKind: "suspended",
			}))
			return SubtaskOutcome{
				ID: spec.ID, Title: spec.Title, Worker: workerName,
				Result: susp.Error(),
			}
		}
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
		outcome := SubtaskOutcome{
			ID: spec.ID, Title: spec.Title, Worker: workerName,
			Result: fmt.Sprintf("failed (%s): %v", kind, lastErr), Failed: true,
		}
		s.fireTaskCompletedHook(ctx, sessionID, subtaskID, spec, workerName, req, outcome)
		return outcome
	}

	resultRef := ""
	if s.deps.Blobs != nil && (lastResult.FinalText != "" || req.NodeCacheTTL > 0) {
		if ref, perr := s.deps.Blobs.Put([]byte(lastResult.FinalText), "txt"); perr == nil {
			resultRef = ref
		}
	}
	if req.NodeCacheTTL > 0 && cacheKey != "" && resultRef != "" {
		s.storeNodeCache(cacheKey, resultRef, workerName, "", req.NodeCacheTTL)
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
	outcome := SubtaskOutcome{ID: spec.ID, Title: spec.Title, Worker: workerName, Result: lastResult.FinalText}
	s.fireTaskCompletedHook(ctx, sessionID, subtaskID, spec, workerName, req, outcome)
	return outcome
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
