package engine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/budget"
	"github.com/unleashtheagents/uta/internal/engine/capability"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

// ResumeRequest continues a prior orchestration: a new uta session is created
// but the underlying worker call goes to Resumable.ResumeHeadless against the
// provider session id captured on the prior run's last subtask. There is no
// planner step and no synthesis — this is one-shot follow-up.
//
// Policy enforcement (HITL, capability gates, budget caps) follows the same
// rules as RunRequest. Set via ApplyProfileToResume from the active
// MissionProfile; supervisor.Resume honors HITLTriggers, MaxTokens,
// MaxUSDCents, and PerCallMaxTokens identically to Run.
type ResumeRequest struct {
	PriorSessionID  string
	Goal            string
	WorkerName      string // optional override; defaults to prior session's worker
	SubtaskTimeout  time.Duration
	RunTimeout      time.Duration
	PreApproveTools []string
	Workdir         string
	Env             []string // additional env vars for the provider call

	// ToolGate mirrors RunRequest.ToolGate for the resumed turn.
	ToolGate provider.ToolGate

	// AllowedTools / DeniedTools are the capability-gate lists active for
	// the resumed turn. Same semantics as RunRequest's fields. Both empty
	// disables enforcement.
	AllowedTools []string
	DeniedTools  []string

	// ModeName is the active MissionProfile's name. Persisted on the new
	// session row so `uta mode list` and `uta dash` can attribute usage
	// per mode. Empty when the resume ran without a profile attached.
	ModeName string

	// Surface identifies the entry surface (cli, shell, mcp, acp, web)
	// sealed into the session's genesis ledger entry. Empty inherits the
	// store's default surface.
	Surface string

	// Vibe carries optional per-mode steering text loaded from
	// <project>/.uta/profiles/<mode>.vibe.md. Appended to the follow-up
	// prompt as a "## Current vibe" section when non-empty.
	Vibe string

	// HITL is the human-in-the-loop approver for tool-call gating during
	// the resumed turn. Nil disables HITL entirely (the gate is a no-op).
	// Mirrors RunRequest.HITL.
	HITL hitl.Approver

	// HITLTriggers, HITLTokenThreshold, HITLSeverity mirror RunRequest's
	// HITL config. Set by ApplyProfileToResume from the active profile.
	HITLTriggers       []string
	HITLTokenThreshold int
	HITLSeverity       string

	// MaxTokens / PerCallMaxTokens / MaxUSDCents mirror RunRequest. 0
	// disables the corresponding cap. ErrBudgetExceeded fires the same
	// way it does in Run when any cap is exceeded.
	MaxTokens        int64
	PerCallMaxTokens int64
	MaxUSDCents      int64

	// MemoryConsolidate and MemoryTopK mirror RunRequest's institutional
	// memory settings. When MemoryConsolidate is true and the supervisor's
	// Memory dep is non-nil, consolidateResumeOutcome writes a
	// session_outcome fact after the resumed session completes.
	MemoryConsolidate bool
	MemoryTopK        int

	// TransportMaxRetries mirrors RunRequest.TransportMaxRetries for
	// ResumeHeadless calls routed through callProvider.
	TransportMaxRetries int

	// MCPConfigPath is an absolute path to a synthesized `.mcp.json`-style
	// file describing the MCP servers the resumed turn should see. Set by
	// ApplyProfileToResume from the active MissionProfile after probing,
	// or empty when no servers are wired. Forwarded onto RunOptions so
	// providers with CapMCP (claude, gemini) can pass it as --mcp-config.
	MCPConfigPath string
}

// buildPortableSessionBriefing packages a prior orchestrated (multi-subtask)
// or cross-provider session's context into a self-contained prompt envelope so
// follow-up turns (`uta resume`, `@other-agent` in `uta shell`) see the prior
// goal, subtask outcomes, and synthesized final answer even when crossing
// DAG boundaries or switching agent providers.
func buildPortableSessionBriefing(prior store.Session, subs []store.Subtask, finalAnswer, followUpGoal string) string {
	var b strings.Builder
	b.WriteString("You are continuing an earlier orchestrated session in uta.\n\n")
	b.WriteString("## Prior Session Context\n")
	b.WriteString("- Prior Goal: " + strings.TrimSpace(prior.Goal) + "\n")
	if prior.Worker != "" {
		b.WriteString("- Prior Worker: " + prior.Worker + "\n")
	}
	if len(subs) > 0 {
		b.WriteString("\n### Prior Subtask Outcomes\n")
		for i, st := range subs {
			label := st.SpecID
			if label == "" {
				label = fmt.Sprintf("s%d", i+1)
			}
			fmt.Fprintf(&b, "- [%s] %s (%s, status=%s)\n", label, st.Title, st.Worker, st.Status)
			if txt := strings.TrimSpace(st.ResultText); txt != "" {
				b.WriteString("  Summary: " + Truncate(txt, 1500) + "\n")
			}
		}
	}
	if ans := strings.TrimSpace(finalAnswer); ans != "" {
		b.WriteString("\n### Prior Synthesized Final Answer\n")
		b.WriteString(Truncate(ans, 6000) + "\n")
	}
	b.WriteString("\n---\n\n## Follow-Up Goal\n")
	b.WriteString(strings.TrimSpace(followUpGoal))
	return b.String()
}

// Resume executes a follow-up turn. Returns the new session's RunResult.
func (s *Supervisor) Resume(ctx context.Context, req ResumeRequest) (RunResult, error) {
	if strings.TrimSpace(req.Goal) == "" {
		return RunResult{}, errors.New("--goal is required for resume")
	}
	prior, err := s.deps.Store.GetSession(req.PriorSessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RunResult{}, fmt.Errorf("prior session not found: %s", req.PriorSessionID)
		}
		return RunResult{}, err
	}
	last, err := s.deps.Store.LastSubtask(req.PriorSessionID)
	if err != nil {
		return RunResult{}, fmt.Errorf("read prior subtask: %w", err)
	}
	allSubs, _ := s.deps.Store.SubtaskListBySession(req.PriorSessionID, 0, 0)
	priorFinalAnswer := ""
	if prior.FinalAnswerRef != "" && s.deps.Blobs != nil {
		var buf bytes.Buffer
		if berr := s.deps.Blobs.Get(prior.FinalAnswerRef, &buf); berr == nil {
			priorFinalAnswer = buf.String()
		}
	}

	workerName := req.WorkerName
	if workerName == "" {
		workerName = prior.Worker
	}
	prov, ok := s.deps.Registry.Get(workerName)
	if !ok {
		return RunResult{}, fmt.Errorf("worker %q not registered", workerName)
	}

	crossProvider := last.Worker != "" && !strings.EqualFold(last.Worker, workerName)
	multiSubtask := len(allSubs) > 1
	hasRecordedContext := priorFinalAnswer != "" || last.ResultText != ""
	portableHandoff := multiSubtask || (crossProvider && hasRecordedContext)

	_, isResumable := prov.(provider.Resumable)
	if !portableHandoff {
		if last.ProviderSessionID == "" {
			if crossProvider {
				portableHandoff = true
			} else {
				return RunResult{}, errors.New("prior session has no recorded provider session id; can't resume")
			}
		} else if !isResumable {
			if crossProvider {
				portableHandoff = true
			} else {
				return RunResult{}, fmt.Errorf("provider %q does not support resume", workerName)
			}
		}
	}

	if req.SubtaskTimeout <= 0 {
		req.SubtaskTimeout = 10 * time.Minute
	}
	if req.RunTimeout <= 0 {
		req.RunTimeout = 30 * time.Minute
	}

	ctx, cancel := context.WithTimeout(ctx, req.RunTimeout)
	defer cancel()

	newSession := uuid.NewString()
	meta, _ := json.Marshal(map[string]string{"resumed_from": req.PriorSessionID})
	if err := s.deps.Store.CreateSession(store.Session{
		ID:        newSession,
		Goal:      req.Goal,
		Worker:    workerName,
		Status:    "running",
		CreatedAt: time.Now(),
		MetaJSON:  string(meta),
		ModeName:  req.ModeName,
		Surface:   req.Surface,
	}); err != nil {
		return RunResult{}, err
	}
	s.emit(newSession, "", trajectory.GoalReceived, map[string]any{
		"goal": req.Goal, "worker": workerName, "resumed_from": req.PriorSessionID,
		"prior_provider_session_id": last.ProviderSessionID,
	})

	prompt := appendVibePrompt(req.Goal, req.Vibe)
	subtaskID := uuid.NewString()
	promptRef, _ := s.deps.Blobs.Put([]byte(prompt), "txt")
	startedAt := time.Now()
	if err := s.deps.Store.CreateSubtask(store.Subtask{
		ID: subtaskID, SessionID: newSession, Ord: 0,
		Title: "resume turn", PromptRef: promptRef, Worker: workerName, Status: "running",
	}); err != nil {
		return RunResult{}, err
	}
	s.emit(newSession, subtaskID, trajectory.SubtaskStarted, map[string]any{
		"title": "resume turn", "worker": workerName, "resume_id": last.ProviderSessionID,
	})

	subCtx, subCancel := context.WithTimeout(ctx, req.SubtaskTimeout)
	defer subCancel()

	hitlCtx, hitlCancel := context.WithCancelCause(subCtx)
	defer hitlCancel(nil)
	subCtx = withRunCancel(hitlCtx, hitlCancel)
	subCtx = withRole(subCtx, provider.RoleWorker)

	// HITL state and resource budget mirror Supervisor.Run and flow into
	// s.callProvider via context so capability gates, usage hooks,
	// token/USD/per-call caps, DeniedTools, workdir checkpoints, and HITL
	// tool + token-threshold gates fire identically on resumed turns.
	hState := &hitlState{
		approver:       req.HITL,
		triggers:       capability.NewGate(nil, req.HITLTriggers),
		severity:       req.HITLSeverity,
		tokenThreshold: req.HITLTokenThreshold,
		maxTokens:      req.MaxTokens,
	}
	subCtx = withHitlState(subCtx, hState)

	runBudget := &budget.Budget{
		MaxTokens:        req.MaxTokens,
		MaxUSDCents:      req.MaxUSDCents,
		PerCallMaxTokens: req.PerCallMaxTokens,
	}
	subCtx = withBudget(subCtx, runBudget)

	callReq := RunRequest{
		Goal:                req.Goal,
		WorkerName:          workerName,
		SubtaskTimeout:      req.SubtaskTimeout,
		RunTimeout:          req.RunTimeout,
		PreApproveTools:     req.PreApproveTools,
		Workdir:             req.Workdir,
		Env:                 req.Env,
		ToolGate:            req.ToolGate,
		AllowedTools:        req.AllowedTools,
		DeniedTools:         req.DeniedTools,
		ModeName:            req.ModeName,
		Surface:             req.Surface,
		Vibe:                req.Vibe,
		HITL:                req.HITL,
		HITLTriggers:        req.HITLTriggers,
		HITLTokenThreshold:  req.HITLTokenThreshold,
		HITLSeverity:        req.HITLSeverity,
		MaxTokens:           req.MaxTokens,
		PerCallMaxTokens:    req.PerCallMaxTokens,
		MaxUSDCents:         req.MaxUSDCents,
		MemoryConsolidate:   req.MemoryConsolidate,
		MemoryTopK:          req.MemoryTopK,
		MCPConfigPath:       req.MCPConfigPath,
		TransportMaxRetries: req.TransportMaxRetries,
	}

	var (
		result  provider.RunResult
		callErr error
	)
	if portableHandoff {
		briefing := buildPortableSessionBriefing(prior, allSubs, priorFinalAnswer, prompt)
		result, callErr = s.callProvider(subCtx, newSession, subtaskID, prov, briefing, callReq)
	} else {
		callReq.resumeProviderSessionID = last.ProviderSessionID
		result, callErr = s.callProvider(subCtx, newSession, subtaskID, prov, prompt, callReq)
		if callErr != nil && crossProvider && subCtx.Err() == nil &&
			!errors.Is(callErr, budget.ErrBudgetExceeded) &&
			!errors.Is(callErr, ErrHITLDenied) {
			fallbackReq := callReq
			fallbackReq.resumeProviderSessionID = ""
			briefing := buildPortableSessionBriefing(prior, allSubs, priorFinalAnswer, prompt)
			result, callErr = s.callProvider(subCtx, newSession, subtaskID, prov, briefing, fallbackReq)
		}
	}
	completedAt := time.Now()

	rawRef := ""
	if len(result.RawOutput) > 0 {
		if r, perr := s.deps.Blobs.Put(result.RawOutput, providerBlobExt(workerName)); perr == nil {
			rawRef = r
		}
	}

	if callErr != nil {
		kind := classifyError(callErr, ctx)
		if errors.Is(callErr, budget.ErrBudgetExceeded) {
			kind = "budget_exhausted"
		} else if errors.Is(callErr, ErrHITLDenied) || errors.Is(context.Cause(subCtx), ErrHITLDenied) {
			kind = "hitl_denied"
		}
		s.emit(newSession, subtaskID, trajectory.SubtaskFailed, map[string]any{"error": callErr.Error(), "kind": kind})
		s.dbErr(newSession, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
			ID: subtaskID, ProviderSessionID: result.SessionID, Status: "failed",
			StartedAt: &startedAt, CompletedAt: &completedAt,
			ResultText: Truncate(result.FinalText, 8000), RawOutputRef: rawRef,
			Error: callErr.Error(), ErrorKind: kind,
		}))
		if errors.Is(callErr, budget.ErrBudgetExceeded) {
			return s.terminateBudgetExhausted(newSession, callErr)
		}
		if errors.Is(callErr, ErrHITLDenied) || errors.Is(context.Cause(subCtx), ErrHITLDenied) {
			cause := callErr
			if c := context.Cause(subCtx); c != nil && errors.Is(c, ErrHITLDenied) {
				cause = c
			}
			return s.terminateHITLDenied(newSession, cause)
		}
		s.emit(newSession, "", trajectory.RunFailed, map[string]any{"reason": callErr.Error()})
		s.dbErr(newSession, "", "mark_session", s.deps.Store.MarkSession(newSession, "failed", ""))
		return RunResult{SessionID: newSession, Status: "failed"}, callErr
	}

	s.emit(newSession, subtaskID, trajectory.SubtaskCompleted, map[string]any{
		"chars": len(result.FinalText), "provider_session_id": result.SessionID,
		"tokens_in": result.TokensIn, "tokens_out": result.TokensOut, "usd_cents": result.ApproxUSDCents,
		"exact_usd": result.ExactUSD,
	})
	s.dbErr(newSession, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
		ID: subtaskID, ProviderSessionID: result.SessionID, Status: "completed",
		StartedAt: &startedAt, CompletedAt: &completedAt,
		ResultText: Truncate(result.FinalText, 8000), RawOutputRef: rawRef,
		MetaJSON: subtaskUsageMeta(result.TokensIn, result.TokensOut, result.ApproxUSDCents),
	}))
	finalRef, _ := s.deps.Blobs.Put([]byte(result.FinalText), "txt")
	s.dbErr(newSession, "", "mark_session", s.deps.Store.MarkSession(newSession, "completed", finalRef))
	s.emit(newSession, "", trajectory.RunCompleted, map[string]any{"status": "completed", "subtasks": 1})

	subs, listErr := s.deps.Store.SubtaskListBySession(newSession, 0, 0)
	s.dbErr(newSession, "", "subtask_list", listErr)
	res := RunResult{
		SessionID:   newSession,
		Status:      "completed",
		FinalAnswer: result.FinalText,
		Subtasks:    subs,
	}
	s.consolidateResumeOutcome(newSession, req, &res)
	return res, nil
}
