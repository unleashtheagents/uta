package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/budget"
	"github.com/unleashtheagents/uta/internal/engine/capability"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

// CriticSpec is one auditor persona run during a Reflector iteration.
type CriticSpec struct {
	ID     string // stable identifier
	Title  string // display name
	Prompt string // appended after the standard auditor preamble
	Worker string // provider name; defaults to ReflectorRequest.DefaultWorker
}

// ReviserSpec is the optional fixer step run after findings aggregate.
type ReviserSpec struct {
	Prompt string // appended after the standard reviser preamble
	Worker string
	Gate   *Gate // optional verification gate after each revise (e.g. forge test)
}

// StopCondition decides when the Reflector loop terminates.
type StopCondition string

const (
	StopAtMaxIterations StopCondition = "max_iterations"
	StopAtNoHigh        StopCondition = "no_high_findings"
	StopAtNoMedOrAbove  StopCondition = "no_med_or_above"
	StopAtNoFindings    StopCondition = "no_findings"
)

// ReflectorRequest configures a producer → critics → revise loop.
type ReflectorRequest struct {
	Goal          string        // overall objective; appears in critic preamble
	InputSummary  string        // e.g. "the Solidity code under ./contracts"
	Critics       []CriticSpec  // ≥1 unless Tools is non-empty
	Tools         []ToolSpec    // external analysis tools that join the findings stream
	Reviser       *ReviserSpec  // optional; nil = audit-only (single iteration)
	MaxIterations int           // hard ceiling; default 3
	StopWhen      StopCondition // default StopAtNoHigh
	ToolsOnly     bool          // when true, skip critics and run only tools each iter

	DefaultWorker string
	MaxParallel   int // critic parallelism within an iteration
	CriticTimeout time.Duration
	ReviseTimeout time.Duration
	RunTimeout    time.Duration

	PreApproveTools []string
	Workdir         string
	Env             []string
	WorkflowPath    string

	// ContextDir is where iteration findings get persisted. Empty when not
	// running inside a project — findings are then only available via the
	// trajectory.
	ContextDir string

	// ModeName is the active MissionProfile's name. Persisted on the
	// session row so `uta mode list` and `uta dash` can attribute usage
	// per mode. Empty when the audit ran without a profile attached.
	ModeName string

	// Surface identifies the entry surface (cli, shell, mcp, acp, web)
	// sealed into the session's genesis ledger entry. Empty inherits the
	// store's default surface.
	Surface string

	// Vibe carries optional per-mode steering text loaded from
	// <project>/.uta/profiles/<mode>.vibe.md. Appended idempotently as a
	// "## Current vibe" section to critic lenses and the reviser charter.
	Vibe string

	// MemoryConsolidate and MemoryTopK mirror RunRequest's institutional
	// memory settings. When MemoryConsolidate is true and the supervisor's
	// Memory dep is non-nil, a final session_outcome fact is written after
	// the reflector terminates. HIGH findings are always written as
	// lint_rule facts regardless of this flag.
	MemoryConsolidate bool
	MemoryTopK        int

	// ToolGate mirrors RunRequest.ToolGate for native-tool providers
	// executing critics or the reviser.
	ToolGate provider.ToolGate

	// AllowedTools / DeniedTools mirror RunRequest. Set by
	// ApplyProfileToReflector and enforced via s.callProvider.
	AllowedTools []string
	DeniedTools  []string

	// HITL is the human-in-the-loop approver for tool-call and
	// budget-threshold gating during the audit run. Nil approver keeps the
	// gate inert.
	HITL hitl.Approver

	// HITLTriggers / HITLTokenThreshold / HITLSeverity mirror
	// RunRequest.
	HITLTriggers       []string
	HITLTokenThreshold int
	HITLSeverity       string

	// SuspendOnHITL, when true, persists durable Reflector state into
	// suspended_runs and exits cleanly with *ErrRunSuspended on async HITL
	// gates instead of holding a live polling goroutine hostage.
	SuspendOnHITL bool

	// HITLStateDir overrides the state directory used for async HITL files
	// when SuspendOnHITL is true (falls back to gate.StateDir if HITL is *hitl.Gate).
	HITLStateDir string

	// HITLDeadline optionally bounds how long a suspended HITL request remains
	// valid before expiring on resume. Zero means no deadline.
	HITLDeadline time.Duration

	// ApprovedTriggers carries trigger keys already approved on resume from a
	// suspended Reflector session.
	ApprovedTriggers []string

	// ResumeFromSession records the prior Reflector session ID when resuming.
	ResumeFromSession string

	// MaxTokens / PerCallMaxTokens / MaxUSDCents mirror RunRequest and are
	// enforced across all critic and reviser calls via s.callProvider.
	MaxTokens        int64
	PerCallMaxTokens int64
	MaxUSDCents      int64

	// MCPConfigPath is an absolute path to a synthesized `.mcp.json`-style
	// file describing the MCP servers critics (and the reviser, when set)
	// should see. Set by ApplyMCPBridgeToReflector from the active
	// MissionProfile after probing. Empty when no servers are wired.
	// Forwarded onto RunOptions so providers with CapMCP (claude, gemini)
	// can pass it as --mcp-config.
	MCPConfigPath string
}

// ReflectorResult summarizes the run.
type ReflectorResult struct {
	SessionID         string
	Status            string // "completed" | "failed" | "cancelled" | "partial" | "awaiting_signature" | "hitl_denied" | "budget_exhausted"
	Iterations        int
	StoppedBecause    string
	FinalFindings     *FindingsReport
	CurrentDraft      string
	HistoryRefs       []string // blob refs for findings.<N>.json
	FindingsLatestRef string   // ctx path to latest findings.json (if in project)
}

const criticPreambleTmpl = `You are an auditor running in the uta orchestration engine.

Goal of this audit: %s

Material under review: %s

Workdir for any file inspection: %s

Return ONLY a single JSON object with this shape — no prose, no markdown, no code fences:

{"findings": [
  {
    "id": "<short stable identifier>",
    "severity": "HIGH" | "MEDIUM" | "LOW" | "INFO",
    "title": "<one-line summary>",
    "body": "<expanded explanation; what is wrong and why it matters>",
    "file": "<relative path; optional>",
    "line": <integer; optional>,
    "snippet": "<minimal offending code; optional>"
  }
]}

If you find nothing, return {"findings": []} — do not invent issues.

Your specific lens:
%s`

const reviserPreambleTmpl = `You are the reviser in an audit loop. The findings below were produced by
auditors reviewing this codebase. Apply concrete fixes to the source files,
preserving public API where possible. Be specific. After your edits the same
auditors will re-run.

Goal: %s

Workdir: %s

Findings to address (severity-sorted):
%s

Your reviser charter:
%s`

// RunReflector executes the audit / reflect loop end-to-end. Sessions and
// subtasks are persisted to the supervisor's store. Each iteration writes a
// FindingsReport to the project context directory if one is set and persists
// a durable ReflectorCheckpoint so interrupted or HITL-suspended loops can be
// resumed cleanly via ResumeReflector.
func (s *Supervisor) RunReflector(ctx context.Context, req ReflectorRequest) (ReflectorResult, error) {
	return s.runReflectorLoop(ctx, req, nil)
}

// ResumeReflector reloads a crashed or HITL-suspended Reflector session from
// suspended_runs or its persisted ReflectorCheckpoint and continues from the
// exact interrupted iteration/phase without repeating completed work.
func (s *Supervisor) ResumeReflector(ctx context.Context, sessionID string, override *ReflectorRequest) (ReflectorResult, error) {
	req, cp, err := BuildResumeReflectorRequest(s.deps.Store, s.deps.Blobs, sessionID)
	if err != nil {
		return ReflectorResult{}, err
	}
	if override != nil {
		if override.DefaultWorker != "" {
			req.DefaultWorker = override.DefaultWorker
		}
		if override.MaxIterations > 0 {
			req.MaxIterations = override.MaxIterations
		}
		if override.StopWhen != "" {
			req.StopWhen = override.StopWhen
		}
		if override.Workdir != "" {
			req.Workdir = override.Workdir
		}
		if override.ContextDir != "" {
			req.ContextDir = override.ContextDir
		}
		if len(override.Env) > 0 {
			req.Env = append([]string(nil), override.Env...)
		}
		if override.CriticTimeout > 0 {
			req.CriticTimeout = override.CriticTimeout
		}
		if override.ReviseTimeout > 0 {
			req.ReviseTimeout = override.ReviseTimeout
		}
		if override.RunTimeout > 0 {
			req.RunTimeout = override.RunTimeout
		}
		if override.HITL != nil {
			req.HITL = override.HITL
		}
		if override.HITLStateDir != "" {
			req.HITLStateDir = override.HITLStateDir
		}
		if override.HITLDeadline > 0 {
			req.HITLDeadline = override.HITLDeadline
		}
		if override.SuspendOnHITL {
			req.SuspendOnHITL = true
		}
		if override.ToolGate != nil {
			req.ToolGate = override.ToolGate
		}
		if len(override.ApprovedTriggers) > 0 {
			req.ApprovedTriggers = append(req.ApprovedTriggers, override.ApprovedTriggers...)
		}
	}

	hitlStateDir := resolveHITLStateDir(req.HITLStateDir, req.HITL)
	if s.deps.Store != nil {
		dec, derr := resolveSuspendedHITLDecision(s.deps.Store, hitlStateDir, sessionID)
		if derr != nil {
			return ReflectorResult{}, fmt.Errorf("resolve suspended reflector %s: %w", sessionID, derr)
		}
		switch dec.kind {
		case suspendedDecisionPending:
			var dl time.Time
			if dec.row.DeadlineAt != nil {
				dl = *dec.row.DeadlineAt
			}
			return ReflectorResult{
				SessionID:      sessionID,
				Status:         "awaiting_signature",
				Iterations:     cp.Iteration,
				StoppedBecause: "awaiting_signature",
				FinalFindings:  cp.Findings,
				CurrentDraft:   cp.CurrentDraft,
				HistoryRefs:    append([]string(nil), cp.HistoryRefs...),
			}, &ErrRunSuspended{
				SessionID: sessionID,
				ActionID:  dec.row.ActionID,
				Kind:      "reflector",
				Deadline:  dl,
				Reason:    "still awaiting human approval",
			}
		case suspendedDecisionDenied:
			s.emit(sessionID, "", trajectory.HITLDenied, map[string]any{
				"action_id": dec.row.ActionID,
				"approver":  "async",
				"reason":    dec.reason,
			})
			cause := fmt.Errorf("%s: %w", dec.reason, ErrHITLDenied)
			s.emit(sessionID, "", trajectory.RunFailed, map[string]any{
				"reason":    "hitl denied",
				"error":     cause.Error(),
				"iteration": cp.Iteration,
			})
			s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "hitl_denied", ""))
			return ReflectorResult{
				SessionID:      sessionID,
				Status:         "hitl_denied",
				Iterations:     cp.Iteration,
				StoppedBecause: "hitl_denied",
				FinalFindings:  cp.Findings,
				CurrentDraft:   cp.CurrentDraft,
				HistoryRefs:    append([]string(nil), cp.HistoryRefs...),
			}, cause
		case suspendedDecisionExpired:
			s.emit(sessionID, "", trajectory.HITLDenied, map[string]any{
				"action_id": dec.row.ActionID,
				"approver":  "async",
				"reason":    dec.reason,
			})
			cause := fmt.Errorf("%s: %w: %w", dec.reason, ErrHITLDeadlineExpired, ErrHITLDenied)
			s.emit(sessionID, "", trajectory.RunFailed, map[string]any{
				"reason":    "hitl deadline expired",
				"error":     cause.Error(),
				"iteration": cp.Iteration,
			})
			s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "hitl_denied", ""))
			return ReflectorResult{
				SessionID:      sessionID,
				Status:         "hitl_denied",
				Iterations:     cp.Iteration,
				StoppedBecause: "hitl_denied",
				FinalFindings:  cp.Findings,
				CurrentDraft:   cp.CurrentDraft,
				HistoryRefs:    append([]string(nil), cp.HistoryRefs...),
			}, cause
		case suspendedDecisionApproved:
			if dec.triggerKey != "" {
				req.ApprovedTriggers = append(append([]string(nil), req.ApprovedTriggers...), dec.triggerKey)
			}
			cp.ActionID = dec.row.ActionID
		}
	}
	return s.runReflectorLoop(ctx, req, cp)
}

func (s *Supervisor) runReflectorLoop(ctx context.Context, req ReflectorRequest, resumeCP *ReflectorCheckpoint) (ReflectorResult, error) {
	if !req.ToolsOnly && len(req.Critics) == 0 && len(req.Tools) == 0 {
		return ReflectorResult{}, errors.New("reflector: at least one critic or tool is required")
	}
	if req.ToolsOnly && len(req.Tools) == 0 {
		return ReflectorResult{}, errors.New("reflector: tools-only mode requires at least one tool")
	}
	if strings.TrimSpace(req.InputSummary) == "" {
		return ReflectorResult{}, errors.New("reflector: input_summary is required")
	}
	if req.MaxIterations <= 0 {
		req.MaxIterations = 3
	}
	if req.StopWhen == "" {
		req.StopWhen = StopAtNoHigh
	}
	if req.DefaultWorker == "" && !req.ToolsOnly {
		return ReflectorResult{}, errors.New("reflector: default_worker is required (unless tools-only)")
	}
	if req.MaxParallel <= 0 {
		req.MaxParallel = 4
	}
	if req.CriticTimeout <= 0 {
		req.CriticTimeout = 10 * time.Minute
	}
	if req.ReviseTimeout <= 0 {
		req.ReviseTimeout = 15 * time.Minute
	}
	if req.RunTimeout <= 0 {
		req.RunTimeout = 2 * time.Hour
	}

	if req.DefaultWorker != "" {
		if _, ok := s.deps.Registry.Get(req.DefaultWorker); !ok {
			return ReflectorResult{}, fmt.Errorf("reflector: default worker %q not registered", req.DefaultWorker)
		}
	}

	ctx, cancel := context.WithTimeout(ctx, req.RunTimeout)
	defer cancel()

	hitlCtx, hitlCancel := context.WithCancelCause(ctx)
	defer hitlCancel(nil)
	ctx = withRunCancel(hitlCtx, hitlCancel)

	// Per-run resource budget. Installed on ctx so every callProvider
	// inside critics + reviser sees the same shared accumulator. Mirrors
	// what Supervisor.Run does. When a cap is reached, callProvider
	// returns budget.ErrBudgetExceeded; the loop below short-circuits to
	// terminateBudgetExhausted instead of letting it bubble up as a
	// generic "failed" run.
	runBudget := &budget.Budget{
		MaxTokens:        req.MaxTokens,
		MaxUSDCents:      req.MaxUSDCents,
		PerCallMaxTokens: req.PerCallMaxTokens,
	}
	ctx = withBudget(ctx, runBudget)

	// Per-run HITL state. Same shape as Run / Resume — built from the
	// MissionProfile policies that ApplyProfileToReflector copied onto
	// the request. callProvider reads via hitlStateFromContext on every
	// tool_call event. Nil approver (without SuspendOnHITL+StateDir) leaves
	// the gate inert.
	runHITL := &hitlState{
		approver:       req.HITL,
		triggers:       capability.NewGate(nil, req.HITLTriggers),
		severity:       req.HITLSeverity,
		tokenThreshold: req.HITLTokenThreshold,
		maxTokens:      req.MaxTokens,
		suspendOnHITL:  req.SuspendOnHITL,
		stateDir:       resolveHITLStateDir(req.HITLStateDir, req.HITL),
		kind:           "reflector",
		deadline:       req.HITLDeadline,
		approved:       approvedTriggerSet(req.ApprovedTriggers),
	}
	ctx = withHitlState(ctx, runHITL)

	sessionID := uuid.NewString()
	if err := s.deps.Store.CreateSession(store.Session{
		ID:           sessionID,
		Goal:         req.Goal,
		Worker:       req.DefaultWorker,
		Status:       "running",
		CreatedAt:    time.Now(),
		WorkflowPath: req.WorkflowPath,
		MetaJSON:     reflectorMeta(req),
		ModeName:     req.ModeName,
		Surface:      req.Surface,
	}); err != nil {
		return ReflectorResult{}, fmt.Errorf("create session: %w", err)
	}

	s.emit(sessionID, "", trajectory.GoalReceived, map[string]any{
		"goal": req.Goal, "worker": req.DefaultWorker, "strategy": "reflector",
		"critics":        len(req.Critics),
		"tools":          len(req.Tools),
		"tools_only":     req.ToolsOnly,
		"max_iterations": req.MaxIterations,
		"stop_when":      string(req.StopWhen),
		"reviser":        req.Reviser != nil,
	})
	if resumeCP != nil && resumeCP.ActionID != "" {
		s.emit(sessionID, "", trajectory.HITLApproved, map[string]any{
			"action_id":      resumeCP.ActionID,
			"approver":       "async",
			"recovered":      true,
			"recovered_from": req.ResumeFromSession,
		})
	}

	res := ReflectorResult{SessionID: sessionID}
	ord := 0 // sequential subtask ord across iterations
	currentDraft := ""
	startIter := 1
	skipCriticsFirstIter := false

	if resumeCP != nil {
		res.HistoryRefs = append([]string(nil), resumeCP.HistoryRefs...)
		res.FinalFindings = resumeCP.Findings
		res.CurrentDraft = resumeCP.CurrentDraft
		currentDraft = resumeCP.CurrentDraft
		ord = resumeCP.Ord
		switch resumeCP.Phase {
		case "iter_completed":
			startIter = resumeCP.Iteration + 1
			res.Iterations = resumeCP.Iteration
		case "revise":
			if resumeCP.Iteration > 0 && resumeCP.Findings != nil {
				startIter = resumeCP.Iteration
				skipCriticsFirstIter = true
				res.Iterations = resumeCP.Iteration
			} else if resumeCP.Iteration > 0 {
				startIter = resumeCP.Iteration
			}
		default:
			if resumeCP.Iteration > 0 {
				startIter = resumeCP.Iteration
			}
		}
	}

	for iter := startIter; iter <= req.MaxIterations; iter++ {
		var report FindingsReport
		if skipCriticsFirstIter && iter == startIter && resumeCP != nil && resumeCP.Findings != nil {
			skipCriticsFirstIter = false
			report = *resumeCP.Findings
			res.FinalFindings = &report
			res.Iterations = iter
		} else {
			s.emit(sessionID, "", trajectory.IterationStarted, map[string]any{"iteration": iter})

			// --- run critics + tools in parallel ---
			perCritic := map[string][]Finding{}
			var perCriticMu sync.Mutex
			sem := make(chan struct{}, req.MaxParallel)
			var wg sync.WaitGroup
			anyCriticErr := false
			var firstBudgetErr error
			var firstHITLDeniedErr error
			var firstSuspendedErr *ErrRunSuspended

			// Critics first (unless we're in tools-only mode).
			critics := req.Critics
			if req.ToolsOnly {
				critics = nil
			}
			for _, c := range critics {
				c := c
				ord++
				subtaskID := uuid.NewString()
				worker := c.Worker
				if worker == "" {
					worker = req.DefaultWorker
				}
				prov, ok := s.deps.Registry.Get(worker)
				if !ok {
					anyCriticErr = true
					s.emit(sessionID, subtaskID, trajectory.SubtaskFailed, map[string]any{
						"critic": c.ID, "error": "worker not registered", "worker": worker,
					})
					continue
				}
				prompt := fmt.Sprintf(criticPreambleTmpl, req.Goal, req.InputSummary, req.Workdir, appendVibePrompt(c.Prompt, req.Vibe))
				promptRef, _ := s.deps.Blobs.Put([]byte(prompt), "txt")
				s.dbErr(sessionID, subtaskID, "create_subtask", s.deps.Store.CreateSubtask(store.Subtask{
					ID: subtaskID, SessionID: sessionID, Ord: ord,
					Title:     fmt.Sprintf("iter %d · critic %s", iter, c.ID),
					PromptRef: promptRef, Worker: worker, Status: "running",
				}))
				s.emit(sessionID, subtaskID, trajectory.CriticStarted, map[string]any{
					"iteration": iter, "critic": c.ID, "worker": worker,
				})

				wg.Add(1)
				go func() {
					defer wg.Done()
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						return
					}
					defer func() { <-sem }()

					start := time.Now()
					specID := fmt.Sprintf("iter:%d:critic:%s", iter, c.ID)
					subCtx, subCancel := context.WithTimeout(withSubtaskSpecID(withRole(ctx, provider.RoleJudge), specID), req.CriticTimeout)
					result, err := s.callProvider(subCtx, sessionID, subtaskID, prov, prompt, RunRequest{
						Workdir: req.Workdir, Env: req.Env, SubtaskTimeout: req.CriticTimeout,
						PreApproveTools: req.PreApproveTools,
						ToolGate:        req.ToolGate,
						AllowedTools:    req.AllowedTools,
						DeniedTools:     req.DeniedTools,
						MCPConfigPath:   req.MCPConfigPath,
					})
					subCancel()
					done := time.Now()

					rawRef := ""
					if len(result.RawOutput) > 0 {
						if ref, perr := s.deps.Blobs.Put(result.RawOutput, providerBlobExt(worker)); perr == nil {
							rawRef = ref
						}
					}

					if err != nil {
						if susp := suspendedFromErrOrContext(err, ctx); susp != nil {
							perCriticMu.Lock()
							if firstSuspendedErr == nil {
								firstSuspendedErr = susp
							}
							perCriticMu.Unlock()
							s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
								ID: subtaskID, ProviderSessionID: result.SessionID, Status: "awaiting_signature",
								StartedAt: &start, CompletedAt: &done,
								ResultText: Truncate(result.FinalText, 8000), RawOutputRef: rawRef,
								Error: susp.Error(), ErrorKind: "suspended",
							}))
							return
						}
						perCriticMu.Lock()
						anyCriticErr = true
						if errors.Is(err, budget.ErrBudgetExceeded) && firstBudgetErr == nil {
							firstBudgetErr = err
						}
						if errors.Is(err, ErrHITLDenied) && firstHITLDeniedErr == nil {
							firstHITLDeniedErr = err
						}
						perCriticMu.Unlock()
						kind := classifyError(err, ctx)
						s.emit(sessionID, subtaskID, trajectory.SubtaskFailed, map[string]any{
							"critic": c.ID, "error": err.Error(), "kind": kind,
						})
						s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
							ID: subtaskID, ProviderSessionID: result.SessionID, Status: "failed",
							StartedAt: &start, CompletedAt: &done,
							ResultText: Truncate(result.FinalText, 8000), RawOutputRef: rawRef,
							Error: err.Error(), ErrorKind: kind,
						}))
						return
					}

					findings, parseErr := ParseFindings(result.FinalText)
					if parseErr != nil {
						perCriticMu.Lock()
						anyCriticErr = true
						perCriticMu.Unlock()
						s.emit(sessionID, subtaskID, trajectory.SubtaskFailed, map[string]any{
							"critic": c.ID, "error": parseErr.Error(), "kind": "parse",
						})
						s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
							ID: subtaskID, ProviderSessionID: result.SessionID, Status: "failed",
							StartedAt: &start, CompletedAt: &done,
							ResultText: Truncate(result.FinalText, 8000), RawOutputRef: rawRef,
							Error: parseErr.Error(), ErrorKind: "parse",
						}))
						return
					}

					for i := range findings {
						findings[i].SubtaskID = subtaskID
					}
					perCriticMu.Lock()
					perCritic[c.ID] = findings
					perCriticMu.Unlock()
					s.emit(sessionID, subtaskID, trajectory.CriticCompleted, map[string]any{
						"critic": c.ID, "findings": len(findings),
						"tokens_in": result.TokensIn, "tokens_out": result.TokensOut, "usd_cents": result.ApproxUSDCents,
					})
					s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
						ID: subtaskID, ProviderSessionID: result.SessionID, Status: "completed",
						StartedAt: &start, CompletedAt: &done,
						ResultText: Truncate(result.FinalText, 8000), RawOutputRef: rawRef,
						MetaJSON: subtaskUsageMeta(result.TokensIn, result.TokensOut, result.ApproxUSDCents),
					}))
				}()
			}

			// --- launch tools in the same wave ---
			for _, t := range req.Tools {
				spec := ResolveToolSpec(t)
				if spec.Workdir == "" {
					spec.Workdir = req.Workdir
				}
				ord++
				subtaskID := uuid.NewString()
				promptRef, _ := s.deps.Blobs.Put(
					[]byte(fmt.Sprintf("tool: %s %s\n(adapter: %s)\n", spec.Cmd, strings.Join(spec.Args, " "), spec.Adapter)),
					"txt",
				)
				s.dbErr(sessionID, subtaskID, "create_subtask", s.deps.Store.CreateSubtask(store.Subtask{
					ID: subtaskID, SessionID: sessionID, Ord: ord,
					Title:     fmt.Sprintf("iter %d · tool %s", iter, spec.ID),
					PromptRef: promptRef, Worker: "tool:" + spec.ID, Status: "running",
				}))
				s.emit(sessionID, subtaskID, trajectory.ToolStarted, map[string]any{
					"iteration": iter, "tool": spec.ID, "cmd": spec.Cmd, "adapter": spec.Adapter,
				})

				wg.Add(1)
				specCopy := spec
				subID := subtaskID
				go func() {
					defer wg.Done()
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						return
					}
					defer func() { <-sem }()

					start := time.Now()
					result := runTool(ctx, specCopy)
					done := time.Now()

					var rawRef string
					if len(result.Stdout) > 0 {
						if r, perr := s.deps.Blobs.Put([]byte(result.Stdout), "txt"); perr == nil {
							rawRef = r
						}
					}

					if result.Err != nil {
						perCriticMu.Lock()
						anyCriticErr = true
						perCriticMu.Unlock()
						s.emit(sessionID, subID, trajectory.ToolFailed, map[string]any{
							"tool":  specCopy.ID,
							"error": result.Err.Error(),
							"exit":  result.ExitCode,
						})
						s.dbErr(sessionID, subID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
							ID: subID, Status: "failed",
							StartedAt: &start, CompletedAt: &done,
							ResultText:   Truncate(result.Stdout, 8000),
							RawOutputRef: rawRef,
							Error:        result.Err.Error(),
							ErrorKind:    "tool",
						}))
						return
					}

					for i := range result.Findings {
						result.Findings[i].SubtaskID = subID
					}
					perCriticMu.Lock()
					perCritic[specCopy.ID] = result.Findings
					perCriticMu.Unlock()
					s.emit(sessionID, subID, trajectory.ToolCompleted, map[string]any{
						"tool":        specCopy.ID,
						"findings":    len(result.Findings),
						"exit":        result.ExitCode,
						"duration_ms": result.Duration.Milliseconds(),
					})
					s.dbErr(sessionID, subID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
						ID: subID, Status: "completed",
						StartedAt: &start, CompletedAt: &done,
						ResultText:   Truncate(result.Stdout, 8000),
						RawOutputRef: rawRef,
					}))
				}()
			}

			wg.Wait()

			if susp := firstSuspendedErr; susp != nil || suspendedFromErrOrContext(nil, ctx) != nil {
				if susp == nil {
					susp = suspendedFromErrOrContext(nil, ctx)
				}
				return s.suspendReflector(sessionID, req, iter, "critics", res.FinalFindings, currentDraft, res.HistoryRefs, ord, susp, runHITL)
			}

			// Budget exhaustion is a run-level signal: a critic tripping the
			// cap means subsequent provider calls would all fail at
			// CheckPreCall, so there's no useful work left. Terminate the
			// session cleanly with status=budget_exhausted, matching the
			// behavior of Supervisor.Run on the same error.
			if firstBudgetErr != nil {
				res.Iterations = iter
				res.Status = "budget_exhausted"
				res.StoppedBecause = "budget_exhausted"
				s.emit(sessionID, "", trajectory.RunFailed, map[string]any{
					"reason":    "budget exhausted",
					"error":     firstBudgetErr.Error(),
					"iteration": iter,
				})
				s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "budget_exhausted", ""))
				return res, firstBudgetErr
			}
			hitlCause := firstHITLDeniedErr
			if hitlCause == nil {
				if c := context.Cause(ctx); c != nil && errors.Is(c, ErrHITLDenied) {
					hitlCause = c
				}
			}
			if hitlCause != nil {
				res.Iterations = iter
				res.Status = "hitl_denied"
				res.StoppedBecause = "hitl_denied"
				s.emit(sessionID, "", trajectory.RunFailed, map[string]any{
					"reason":    "hitl denied",
					"error":     hitlCause.Error(),
					"iteration": iter,
				})
				s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "hitl_denied", ""))
				return res, hitlCause
			}

			// --- aggregate ---
			report = Aggregate(iter, perCritic)
			ref, _ := s.persistFindings(req.ContextDir, &report)
			if ref != "" {
				res.HistoryRefs = append(res.HistoryRefs, ref)
				res.FindingsLatestRef = filepath.Join(req.ContextDir, "findings.json")
			}
			res.FinalFindings = &report
			res.Iterations = iter
			s.persistReflectorCheckpoint(sessionID, req, iter, "revise", &report, currentDraft, res.HistoryRefs, ord, "", "")
			s.writeHighFindingsToMemory(sessionID, req.ModeName, &report)
			s.emit(sessionID, "", trajectory.FindingsAggregated, map[string]any{
				"iteration": iter, "stats": report.Stats, "highest": string(report.HighestSeverity()),
				"critics_failed": anyCriticErr,
			})
			s.emit(sessionID, "", trajectory.IterationCompleted, map[string]any{
				"iteration": iter, "stats": report.Stats,
			})
		}

		// --- stop conditions ---
		stop, why := shouldStop(req.StopWhen, &report, iter, req.MaxIterations)
		if stop {
			res.StoppedBecause = why
			break
		}
		if req.Reviser == nil {
			res.StoppedBecause = "no_reviser"
			break
		}

		// --- revise ---
		draftOut, revErr := s.runReviser(ctx, sessionID, &ord, iter, &report, req)
		if revErr != nil {
			if susp := suspendedFromErrOrContext(revErr, ctx); susp != nil {
				return s.suspendReflector(sessionID, req, iter, "revise", &report, currentDraft, res.HistoryRefs, ord, susp, runHITL)
			}
			// Budget exhaustion on the reviser is the same signal as on a
			// critic — abort cleanly with status=budget_exhausted instead
			// of the generic failed path.
			if errors.Is(revErr, budget.ErrBudgetExceeded) {
				res.Iterations = iter
				res.Status = "budget_exhausted"
				res.StoppedBecause = "budget_exhausted"
				s.emit(sessionID, "", trajectory.RunFailed, map[string]any{
					"reason":    "budget exhausted (reviser)",
					"error":     revErr.Error(),
					"iteration": iter,
				})
				s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "budget_exhausted", ""))
				return res, revErr
			}
			if errors.Is(revErr, ErrHITLDenied) || errors.Is(context.Cause(ctx), ErrHITLDenied) {
				cause := revErr
				if c := context.Cause(ctx); c != nil && errors.Is(c, ErrHITLDenied) {
					cause = c
				}
				res.Iterations = iter
				res.Status = "hitl_denied"
				res.StoppedBecause = "hitl_denied"
				s.emit(sessionID, "", trajectory.RunFailed, map[string]any{
					"reason":    "hitl denied (reviser)",
					"error":     cause.Error(),
					"iteration": iter,
				})
				s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "hitl_denied", ""))
				return res, cause
			}
			s.emit(sessionID, "", trajectory.RunFailed, map[string]any{"reason": revErr.Error(), "iteration": iter})
			s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "failed", ""))
			res.Status = "failed"
			return res, revErr
		}
		currentDraft = draftOut
		res.CurrentDraft = currentDraft
		s.persistReflectorCheckpoint(sessionID, req, iter, "iter_completed", &report, currentDraft, res.HistoryRefs, ord, "", "")
	}

	if res.StoppedBecause == "" {
		res.StoppedBecause = "max_iterations"
	}
	if res.Status == "" {
		res.Status = "completed"
	}
	res.CurrentDraft = currentDraft
	finalRef := ""
	if res.FinalFindings != nil {
		if b, err := json.MarshalIndent(res.FinalFindings, "", "  "); err == nil {
			if r, perr := s.deps.Blobs.Put(b, "json"); perr == nil {
				finalRef = r
			}
		}
	}
	s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, res.Status, finalRef))
	if req.MemoryConsolidate {
		s.consolidateAuditOutcome(sessionID, req, &res)
	}
	s.emit(sessionID, "", trajectory.ReflectorCompleted, map[string]any{
		"iterations": res.Iterations, "stopped_because": res.StoppedBecause,
		"final_stats": func() map[string]int {
			if res.FinalFindings != nil {
				return res.FinalFindings.Stats
			}
			return nil
		}(),
	})
	s.emit(sessionID, "", trajectory.RunCompleted, map[string]any{
		"status": res.Status, "iterations": res.Iterations,
	})
	return res, nil
}

func (s *Supervisor) buildReflectorCheckpoint(
	sessionID string,
	req ReflectorRequest,
	iter int,
	phase string,
	findings *FindingsReport,
	currentDraft string,
	historyRefs []string,
	ord int,
	actionID, triggerKey string,
) ReflectorCheckpoint {
	return ReflectorCheckpoint{
		SessionID:          sessionID,
		Iteration:          iter,
		Phase:              phase,
		Findings:           findings,
		CurrentDraft:       currentDraft,
		HistoryRefs:        append([]string(nil), historyRefs...),
		Ord:                ord,
		ActionID:           actionID,
		TriggerKey:         triggerKey,
		ApprovedTriggers:   append([]string(nil), req.ApprovedTriggers...),
		Goal:               req.Goal,
		InputSummary:       req.InputSummary,
		Critics:            append([]CriticSpec(nil), req.Critics...),
		Tools:              append([]ToolSpec(nil), req.Tools...),
		Reviser:            req.Reviser,
		MaxIterations:      req.MaxIterations,
		StopWhen:           req.StopWhen,
		ToolsOnly:          req.ToolsOnly,
		DefaultWorker:      req.DefaultWorker,
		MaxParallel:        req.MaxParallel,
		Workdir:            req.Workdir,
		ContextDir:         req.ContextDir,
		WorkflowPath:       req.WorkflowPath,
		ModeName:           req.ModeName,
		Vibe:               req.Vibe,
		PreApproveTools:    append([]string(nil), req.PreApproveTools...),
		AllowedTools:       append([]string(nil), req.AllowedTools...),
		DeniedTools:        append([]string(nil), req.DeniedTools...),
		HITLTriggers:       append([]string(nil), req.HITLTriggers...),
		HITLTokenThreshold: req.HITLTokenThreshold,
		HITLSeverity:       req.HITLSeverity,
		HITLStateDir:       resolveHITLStateDir(req.HITLStateDir, req.HITL),
		MaxTokens:          req.MaxTokens,
		PerCallMaxTokens:   req.PerCallMaxTokens,
		MaxUSDCents:        req.MaxUSDCents,
	}
}

func (s *Supervisor) persistReflectorCheckpoint(
	sessionID string,
	req ReflectorRequest,
	iter int,
	phase string,
	findings *FindingsReport,
	currentDraft string,
	historyRefs []string,
	ord int,
	actionID, triggerKey string,
) []byte {
	cp := s.buildReflectorCheckpoint(sessionID, req, iter, phase, findings, currentDraft, historyRefs, ord, actionID, triggerKey)
	raw, err := json.Marshal(cp)
	if err != nil {
		return nil
	}
	var stateRef string
	if s.deps.Blobs != nil {
		if ref, berr := s.deps.Blobs.Put(raw, "json"); berr == nil {
			stateRef = ref
		}
	}
	if s.deps.Store != nil {
		meta := map[string]any{
			"strategy":       "reflector",
			"critics":        len(req.Critics),
			"max_iterations": req.MaxIterations,
			"stop_when":      string(req.StopWhen),
			"has_reviser":    req.Reviser != nil,
			"iteration":      iter,
			"phase":          phase,
		}
		if req.ResumeFromSession != "" {
			meta["resumed_from_session"] = req.ResumeFromSession
		}
		if stateRef != "" {
			meta["reflector_state_ref"] = stateRef
		} else {
			meta["reflector_state"] = cp
		}
		if mb, merr := json.Marshal(meta); merr == nil {
			s.dbErr(sessionID, "", "update_session_meta", s.deps.Store.UpdateSessionMeta(sessionID, string(mb)))
		}
	}
	return raw
}

func (s *Supervisor) suspendReflector(
	sessionID string,
	req ReflectorRequest,
	iter int,
	phase string,
	findings *FindingsReport,
	currentDraft string,
	historyRefs []string,
	ord int,
	susp *ErrRunSuspended,
	hState *hitlState,
) (ReflectorResult, error) {
	trigKey, _, _ := hState.suspendedMeta()
	raw := s.persistReflectorCheckpoint(sessionID, req, iter, phase, findings, currentDraft, historyRefs, ord, susp.ActionID, trigKey)
	now := time.Now().UTC()
	var deadlinePtr *time.Time
	if !susp.Deadline.IsZero() {
		dl := susp.Deadline.UTC()
		deadlinePtr = &dl
	}
	if s.deps.Store != nil {
		s.dbErr(sessionID, "", "save_suspended_run", s.deps.Store.SaveSuspendedRun(store.SuspendedRun{
			SessionID:  sessionID,
			Kind:       "reflector",
			ActionID:   susp.ActionID,
			StateJSON:  string(raw),
			DeadlineAt: deadlinePtr,
			CreatedAt:  now,
			UpdatedAt:  now,
		}))
		s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "awaiting_signature", ""))
	}
	return ReflectorResult{
		SessionID:      sessionID,
		Status:         "awaiting_signature",
		Iterations:     iter,
		StoppedBecause: "awaiting_signature",
		FinalFindings:  findings,
		CurrentDraft:   currentDraft,
		HistoryRefs:    append([]string(nil), historyRefs...),
	}, susp
}

func (s *Supervisor) runReviser(ctx context.Context, sessionID string, ord *int, iter int, report *FindingsReport, req ReflectorRequest) (string, error) {
	*ord++
	subtaskID := uuid.NewString()
	worker := req.Reviser.Worker
	if worker == "" {
		worker = req.DefaultWorker
	}
	prov, ok := s.deps.Registry.Get(worker)
	if !ok {
		return "", fmt.Errorf("reviser worker %q not registered", worker)
	}

	findingsBlob, _ := json.MarshalIndent(report, "", "  ")
	prompt := fmt.Sprintf(reviserPreambleTmpl, req.Goal, req.Workdir, string(findingsBlob), appendVibePrompt(req.Reviser.Prompt, req.Vibe))
	promptRef, _ := s.deps.Blobs.Put([]byte(prompt), "txt")
	s.dbErr(sessionID, subtaskID, "create_subtask", s.deps.Store.CreateSubtask(store.Subtask{
		ID: subtaskID, SessionID: sessionID, Ord: *ord,
		Title:     fmt.Sprintf("iter %d · revise", iter),
		PromptRef: promptRef, Worker: worker, Status: "running",
	}))
	s.emit(sessionID, subtaskID, trajectory.ReviseStarted, map[string]any{
		"iteration": iter, "worker": worker, "findings_to_address": len(report.Findings),
	})

	start := time.Now()
	specID := fmt.Sprintf("iter:%d:reviser", iter)
	subCtx, subCancel := context.WithTimeout(withSubtaskSpecID(ctx, specID), req.ReviseTimeout)
	result, err := s.callProvider(subCtx, sessionID, subtaskID, prov, prompt, RunRequest{
		Workdir: req.Workdir, Env: req.Env, SubtaskTimeout: req.ReviseTimeout,
		PreApproveTools: req.PreApproveTools,
		ToolGate:        req.ToolGate,
		AllowedTools:    req.AllowedTools,
		DeniedTools:     req.DeniedTools,
		MCPConfigPath:   req.MCPConfigPath,
	})
	subCancel()
	done := time.Now()

	rawRef := ""
	if len(result.RawOutput) > 0 {
		if r, perr := s.deps.Blobs.Put(result.RawOutput, providerBlobExt(worker)); perr == nil {
			rawRef = r
		}
	}

	if err != nil {
		if susp := suspendedFromErrOrContext(err, ctx); susp != nil {
			s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
				ID: subtaskID, ProviderSessionID: result.SessionID, Status: "awaiting_signature",
				StartedAt: &start, CompletedAt: &done,
				ResultText: Truncate(result.FinalText, 8000), RawOutputRef: rawRef,
				Error: susp.Error(), ErrorKind: "suspended",
			}))
			return "", susp
		}
		kind := classifyError(err, ctx)
		s.emit(sessionID, subtaskID, trajectory.SubtaskFailed, map[string]any{
			"iteration": iter, "error": err.Error(), "kind": kind,
		})
		s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
			ID: subtaskID, ProviderSessionID: result.SessionID, Status: "failed",
			StartedAt: &start, CompletedAt: &done,
			ResultText: Truncate(result.FinalText, 8000), RawOutputRef: rawRef,
			Error: err.Error(), ErrorKind: kind,
		}))
		return "", err
	}

	// Optional gate after revise (e.g., forge test).
	if req.Reviser.Gate != nil {
		s.emit(sessionID, subtaskID, trajectory.GateStarted, map[string]any{
			"cmd": req.Reviser.Gate.Cmd, "iteration": iter,
		})
		gr := runGate(ctx, req.Reviser.Gate, req.Workdir, req.Env)
		evKind := trajectory.GateFailed
		if gr.Passed() {
			evKind = trajectory.GatePassed
		}
		s.emit(sessionID, subtaskID, evKind, map[string]any{
			"cmd": req.Reviser.Gate.Cmd, "exit": gr.ExitCode,
			"duration_ms": gr.Duration.Milliseconds(),
			"stdout_tail": Truncate(gr.Stdout, 2000),
			"stderr_tail": Truncate(gr.Stderr, 2000),
		})
		if !gr.Passed() {
			// Mark revise as failed if its post-gate didn't pass; the next
			// audit iteration will likely catch the regression too.
			s.emit(sessionID, subtaskID, trajectory.SubtaskFailed, map[string]any{
				"iteration": iter, "kind": "revise_gate_failed",
			})
			s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
				ID: subtaskID, ProviderSessionID: result.SessionID, Status: "failed",
				StartedAt: &start, CompletedAt: &done,
				ResultText: Truncate(result.FinalText, 8000), RawOutputRef: rawRef,
				Error:     fmt.Sprintf("reviser gate %q failed (exit %d)", req.Reviser.Gate.Cmd, gr.ExitCode),
				ErrorKind: "gate",
			}))
			return "", fmt.Errorf("reviser gate failed at iteration %d", iter)
		}
	}

	s.emit(sessionID, subtaskID, trajectory.ReviseCompleted, map[string]any{
		"iteration": iter, "chars": len(result.FinalText),
		"tokens_in": result.TokensIn, "tokens_out": result.TokensOut, "usd_cents": result.ApproxUSDCents,
	})
	s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
		ID: subtaskID, ProviderSessionID: result.SessionID, Status: "completed",
		StartedAt: &start, CompletedAt: &done,
		ResultText: Truncate(result.FinalText, 8000), RawOutputRef: rawRef,
		MetaJSON: subtaskUsageMeta(result.TokensIn, result.TokensOut, result.ApproxUSDCents),
	}))
	return result.FinalText, nil
}

// persistFindings writes a FindingsReport to:
//   - <contextDir>/findings.<iter>.json   (history)
//   - <contextDir>/findings.json          (latest, mirrors the most recent iter)
//
// Returns the absolute path to the history file (or "" if contextDir is empty).
func (s *Supervisor) persistFindings(contextDir string, rep *FindingsReport) (string, error) {
	if contextDir == "" {
		return "", nil
	}
	if err := os.MkdirAll(contextDir, 0o755); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return "", err
	}
	histPath := filepath.Join(contextDir, fmt.Sprintf("findings.%d.json", rep.Iteration))
	if err := paths.WriteFileAtomic(histPath, data, 0o644); err != nil {
		return "", err
	}
	latest := filepath.Join(contextDir, "findings.json")
	if err := paths.WriteFileAtomic(latest, data, 0o644); err != nil {
		return histPath, err
	}
	return histPath, nil
}

func shouldStop(cond StopCondition, rep *FindingsReport, iter, max int) (bool, string) {
	if iter >= max {
		return true, "max_iterations"
	}
	switch cond {
	case StopAtMaxIterations:
		// keep going until max
		return false, ""
	case StopAtNoFindings:
		if len(rep.Findings) == 0 {
			return true, "no_findings"
		}
	case StopAtNoMedOrAbove:
		if rep.HighestSeverity().Rank() < SevMedium.Rank() {
			return true, "no_med_or_above"
		}
	case StopAtNoHigh, "":
		if rep.HighestSeverity().Rank() < SevHigh.Rank() {
			return true, "no_high_findings"
		}
	}
	return false, ""
}

func reflectorMeta(req ReflectorRequest) string {
	meta := map[string]any{
		"strategy":       "reflector",
		"critics":        len(req.Critics),
		"max_iterations": req.MaxIterations,
		"stop_when":      string(req.StopWhen),
		"has_reviser":    req.Reviser != nil,
	}
	b, _ := json.Marshal(meta)
	return string(b)
}
