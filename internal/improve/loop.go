package improve

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/verifyguard"
)

// ApplyProfile transforms req in-place using the supplied MissionProfile.
// Mirrors engine.ApplyProfile but writes to LoopRequest fields. Each
// iteration's inner RunRequest inherits these values, so capability gates,
// HITL triggers, and budget caps fire identically to a top-level
// `uta run --mode <name>` invocation.
func ApplyProfile(req *LoopRequest, p *profile.MissionProfile) {
	if req == nil || p == nil {
		return
	}
	req.Env = engine.MergeProfileEnv(req.Env, p.Env)
	req.PreApproveTools = engine.IntersectAllowedTools(req.PreApproveTools, p.AllowedTools)
	req.PreApproveTools = engine.SubtractDeniedTools(req.PreApproveTools, p.DeniedTools)
	req.AllowedTools = append([]string(nil), p.AllowedTools...)
	req.DeniedTools = append([]string(nil), p.DeniedTools...)
	req.ModeName = p.Name
	req.MaxTokens = int64(p.Policies.TokenBudget)
	req.PerCallMaxTokens = int64(p.Policies.PerCallBudget)
	req.MaxUSDCents = int64(p.Policies.DollarBudgetCents)
	req.HITLTriggers = append([]string(nil), p.Policies.HITLTriggers...)
	req.HITLTokenThreshold = p.Policies.HITLTokenThreshold
	req.HITLSeverity = p.Policies.HITLSeverity
	req.MemoryConsolidate = p.Memory.Consolidate
	req.MemoryTopK = p.Memory.TopK
	req.OnComplete = append([]profile.Handoff(nil), p.OnComplete...)
	req.MaxHandoffDepth = p.MaxHandoffDepth
}

// ApplyProfileToLoop is a named alias for ApplyProfile matching the
// engine.ApplyProfileToResume / ApplyProfileToReflector naming convention.
func ApplyProfileToLoop(req *LoopRequest, p *profile.MissionProfile) {
	ApplyProfile(req, p)
}

// LoopRequest configures a self-improvement loop. Designed to be
// language-agnostic: the verify command, worker, and timeouts are operator-
// supplied. Common verify commands for different ecosystems:
//
//	Go        go test ./...
//	Node      npm test    (or)  pnpm test
//	Python    pytest -q
//	Rust      cargo test
//	Solidity  forge test
//	Generic   make verify (or whatever project ships)
//
// The loop itself is the same regardless.
type LoopRequest struct {
	Worker        string   // provider that implements each idea (default: claude)
	GatherWorker  string   // provider that gathers fresh ideas when the board is empty (default: gemini)
	Workdir       string   // workdir for every subtask (defaults to current working dir)
	Env           []string // extra env for every subtask
	VerifyCommand string   // gate command run after each iteration. REQUIRED — there is no default;
	// the loop is language-agnostic, so the operator must say what "passing" means.
	// GateGuard watches the checks while the worker retries after a failed
	// gate, so a red gate cannot be turned green by deleting or skipping a
	// test (internal/verifyguard). Nil switches it off.
	GateGuard       *verifyguard.Rules
	PerIdeaTimeout  time.Duration // per-iteration cap; default 20m
	GatherTimeout   time.Duration // cap for one gather call; default 10m
	Budget          time.Duration // total wall-clock budget; 0 = no cap
	MaxIterations   int           // hard ceiling on iterations regardless of budget; 0 = no cap
	GatherWhenEmpty bool          // call gather automatically when the board empties
	GatherGoal      string        // optional steering text passed to gather
	GatherMaxIdeas  int           // max ideas per gather call; default 10
	DryRun          bool          // pick + execute but skip the gate (smoke-test mode)
	MaxRetries      int           // gate retries per iteration; default 1
	PreApproveTools []string      // forwarded to providers

	// HITL is the human-in-the-loop approver for tool-call gating during
	// each iteration.
	HITL hitl.Approver

	// ToolGate mirrors engine.RunRequest.ToolGate for native-tool
	// providers executing improvement iterations.
	ToolGate provider.ToolGate

	// Vibe carries optional per-mode steering text loaded from
	// <project>/.uta/profiles/<mode>.vibe.md. Injected into each
	// iteration's implementer prompt and into gather prompts when
	// GatherWhenEmpty is active.
	Vibe string

	// Surface identifies the entry surface (cli, shell, mcp, acp, web)
	// forwarded onto each iteration's inner RunRequest.
	Surface string

	// Profile-derived policy fields. Each iteration's inner RunRequest is
	// constructed with these so capability gates, HITL triggers, and
	// budget caps flow through to the supervisor identically to a
	// top-level `uta run --mode <name>` invocation. Populated via
	// engine.ApplyProfileToLoop from the active MissionProfile.
	ModeName           string
	AllowedTools       []string
	DeniedTools        []string
	HITLTriggers       []string
	HITLTokenThreshold int
	HITLSeverity       string
	MaxTokens          int64
	PerCallMaxTokens   int64
	MaxUSDCents        int64
	MemoryConsolidate  bool
	MemoryTopK         int
	OnComplete         []profile.Handoff
	MaxHandoffDepth    int

	// MCPConfigPath is the path to a `.mcp.json` describing the MCP
	// servers each iteration should see, materialized by the engine's
	// MCP bridge before Loop is called. Forwarded onto every inner
	// RunRequest so providers with CapMCP (claude, gemini) pick it up
	// via --mcp-config.
	MCPConfigPath string

	// OnIterationSession, if set, is invoked once per iteration with the
	// session id produced by sup.Run for that idea. The CLI uses this
	// hook to record each session against the active thread (state.json)
	// so a Ctrl-C mid-loop still leaves the most-recent session
	// recoverable via `uta resume` with no args. The hook is called
	// best-effort — its error is ignored.
	OnIterationSession func(sessionID string)
}

// LoopResult summarizes one improve invocation.
type LoopResult struct {
	Iterations     int
	IdeasCompleted int
	IdeasFailed    int
	IdeasGathered  int
	GatherCalls    int
	StoppedBecause string // "no_ideas" | "budget_exhausted" | "max_iterations" | "cancelled" | "error"
	Elapsed        time.Duration
	LastError      error
}

// Loop runs the picker → executor → recorder cycle until a stop condition is
// hit. It uses the supplied Supervisor for each idea's execution and Board
// for state. Cancelled cleanly via ctx.
func Loop(ctx context.Context, sup *engine.Supervisor, board *Board, reg *provider.Registry, req LoopRequest) (*LoopResult, error) {
	if sup == nil {
		return nil, errors.New("loop: supervisor is nil")
	}
	if board == nil {
		return nil, errors.New("loop: board is nil")
	}
	if reg == nil {
		return nil, errors.New("loop: registry is nil")
	}
	if req.Worker == "" {
		req.Worker = "claude"
	}
	if req.GatherWorker == "" {
		req.GatherWorker = "gemini"
	}
	if !req.DryRun && strings.TrimSpace(req.VerifyCommand) == "" {
		return nil, errors.New("loop: VerifyCommand is required (e.g. 'go test ./...', 'npm test', 'pytest -q', 'forge test') — pass --verify or set it in a workflow file")
	}
	if req.PerIdeaTimeout <= 0 {
		req.PerIdeaTimeout = 20 * time.Minute
	}
	if req.GatherTimeout <= 0 {
		req.GatherTimeout = 10 * time.Minute
	}
	if req.GatherMaxIdeas <= 0 {
		req.GatherMaxIdeas = 10
	}
	if req.MaxRetries < 0 {
		req.MaxRetries = 0
	}

	gatherer := &Gatherer{Registry: reg}

	res := &LoopResult{}
	start := time.Now()
	defer func() { res.Elapsed = time.Since(start) }()

	for {
		if err := ctx.Err(); err != nil {
			res.StoppedBecause = "cancelled"
			return res, nil
		}
		if req.Budget > 0 && time.Since(start) >= req.Budget {
			res.StoppedBecause = "budget_exhausted"
			return res, nil
		}
		if req.MaxIterations > 0 && res.Iterations >= req.MaxIterations {
			res.StoppedBecause = "max_iterations"
			return res, nil
		}

		idea, err := board.NextActionable()
		if errors.Is(err, sql.ErrNoRows) {
			// Try to gather more, if allowed and budget remains.
			if !req.GatherWhenEmpty {
				res.StoppedBecause = "no_ideas"
				return res, nil
			}
			gathered, gerr := runGatherStep(ctx, gatherer, board, reg, req)
			if gerr != nil {
				res.LastError = gerr
				// Quota-exhausted gather is a graceful stop, not a crash —
				// the iterations we've already completed are real work.
				if errors.Is(gerr, provider.ErrQuota) {
					res.StoppedBecause = "quota_exhausted"
					return res, nil
				}
				res.StoppedBecause = "error"
				return res, gerr
			}
			res.GatherCalls++
			res.IdeasGathered += gathered
			if gathered == 0 {
				res.StoppedBecause = "no_ideas"
				return res, nil
			}
			continue
		}
		if err != nil {
			res.LastError = err
			res.StoppedBecause = "error"
			return res, err
		}

		// Execute this idea.
		res.Iterations++
		outcome, runErr := executeIdea(ctx, sup, board, req, idea)
		if runErr != nil {
			res.LastError = runErr
		}
		if outcome == StatusDone {
			res.IdeasCompleted++
		} else if outcome == StatusFailed {
			res.IdeasFailed++
		}
	}
}

// gatherQuotaRetries is how many additional attempts we make after the first
// quota-classified failure. Total attempts = 1 + this.
const gatherQuotaRetries = 2

// gatherBackoffBase is the wall-clock pause before the first retry. Doubles
// each subsequent retry (5m → 10m → 20m if you raise gatherQuotaRetries).
const gatherBackoffBase = 5 * time.Minute

func runGatherStep(ctx context.Context, g *Gatherer, board *Board, reg *provider.Registry, req LoopRequest) (int, error) {
	if _, ok := reg.Get(req.GatherWorker); !ok {
		return 0, fmt.Errorf("gatherer worker %q not registered", req.GatherWorker)
	}

	var lastErr error
	for attempt := 0; attempt <= gatherQuotaRetries; attempt++ {
		if attempt > 0 {
			backoff := gatherBackoffBase * time.Duration(1<<(attempt-1))
			fmt.Fprintf(os.Stderr,
				"[uta improve] gather hit quota (attempt %d/%d); waiting %s before retry…\n",
				attempt, gatherQuotaRetries+1, backoff)
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(backoff):
			}
		}

		existing, _ := board.List(ListOptions{Limit: 200, Newest: true})
		gatherGoal := req.GatherGoal
		if section := profile.VibePromptSection(req.Vibe); section != "" && !strings.Contains(gatherGoal, "## Current vibe") {
			if strings.TrimSpace(gatherGoal) == "" {
				gatherGoal = section
			} else {
				gatherGoal = strings.TrimRight(gatherGoal, "\n") + "\n\n" + section
			}
		}
		gres, err := g.Run(ctx, GatherRequest{
			WorkerName: req.GatherWorker,
			Workdir:    req.Workdir,
			Env:        req.Env,
			Timeout:    req.GatherTimeout,
			MaxIdeas:   req.GatherMaxIdeas,
			Goal:       gatherGoal,
			Existing:   existing,
		})

		if err == nil {
			n := 0
			for _, idea := range gres.Ideas {
				if ierr := board.Insert(idea); ierr != nil {
					return n, fmt.Errorf("persist gathered idea: %w", ierr)
				}
				n++
			}
			return n, nil
		}

		lastErr = err
		// Quota / capacity errors get retried with backoff. Anything else
		// (auth, transport, parse, worker-failed) is permanent — return
		// immediately so the loop can stop with a real reason.
		if !errors.Is(err, provider.ErrQuota) {
			return 0, err
		}
	}

	// Exhausted quota retries. Wrap the last error so the loop can detect it
	// via errors.Is(..., provider.ErrQuota) and stop gracefully rather than
	// reporting it as a hard failure.
	return 0, fmt.Errorf("gather quota exhausted after %d attempts: %w", gatherQuotaRetries+1, lastErr)
}

// executeIdea drives one idea through the DAG: a single subtask whose prompt
// embodies the design + implementation, gated by GoTestCommand (or whatever
// the operator chose). retry_producer is enabled so a failing gate hands its
// output back to the worker for another pass.
//
// Returns the terminal status of the idea (Done | Failed) and any error.
func executeIdea(ctx context.Context, sup *engine.Supervisor, board *Board, req LoopRequest, idea *Idea) (Status, error) {
	now := time.Now()
	// Durably record the attempt before doing any work. If we can't persist
	// the InProgress transition + attempts bump, abort early — otherwise a
	// crash mid-execution would leave the idea looking untouched and we'd
	// re-pick it on restart, burning the same cycles forever.
	if err := board.SetStatus(idea.ID, StatusInProgress, SetStatusOpts{IncrementAttempts: true}); err != nil {
		return idea.Status, fmt.Errorf("mark idea in-progress: %w", err)
	}

	// Build the one-shot DAG.
	prompt := renderImplementPrompt(idea, req.Workdir, req.VerifyCommand)
	if section := profile.VibePromptSection(req.Vibe); section != "" && !strings.Contains(prompt, "## Current vibe") {
		prompt = strings.TrimRight(prompt, "\n") + "\n\n" + section
	}
	var gate *engine.Gate
	if !req.DryRun {
		gate = &engine.Gate{
			Cmd:           req.VerifyCommand,
			Timeout:       req.PerIdeaTimeout,
			RetryProducer: true,
			MaxRetries:    req.MaxRetries,
		}
	}

	subtask := engine.SubtaskSpec{
		ID:     "impl-" + idea.ID,
		Title:  fmt.Sprintf("idea %s: %s", idea.ID[:min(8, len(idea.ID))], engine.TruncateWithMarker(idea.Title, 60, "…")),
		Prompt: prompt,
		Worker: req.Worker,
		Gate:   gate,
	}

	result, runErr := sup.Run(ctx, engine.RunRequest{
		Goal:            "Implement idea: " + idea.Title,
		WorkerName:      req.Worker,
		PlannerName:     req.Worker,
		SynthName:       req.Worker,
		MaxParallel:     1,
		MaxSubtasks:     1,
		SubtaskTimeout:  req.PerIdeaTimeout,
		RunTimeout:      req.PerIdeaTimeout + 5*time.Minute,
		PreApproveTools: req.PreApproveTools,
		Workdir:         req.Workdir,
		Env:             req.Env,
		PreSetSubtasks:  []engine.SubtaskSpec{subtask},
		SkipSynthesis:   true,
		Strategy:        "dag",
		GateGuard:       req.GateGuard,
		ToolGate:        req.ToolGate,
		Vibe:            req.Vibe,
		Surface:         req.Surface,
		// Profile-derived policy: forward unchanged to the inner Run so
		// capability gates, HITL triggers, and budget caps fire on each
		// iteration. Set by improve.ApplyProfile from the active
		// MissionProfile when --mode is in play.
		ModeName:           req.ModeName,
		AllowedTools:       req.AllowedTools,
		DeniedTools:        req.DeniedTools,
		HITL:               req.HITL,
		HITLTriggers:       req.HITLTriggers,
		HITLTokenThreshold: req.HITLTokenThreshold,
		HITLSeverity:       req.HITLSeverity,
		MaxTokens:          req.MaxTokens,
		PerCallMaxTokens:   req.PerCallMaxTokens,
		MaxUSDCents:        req.MaxUSDCents,
		MemoryConsolidate:  req.MemoryConsolidate,
		MemoryTopK:         req.MemoryTopK,
		OnComplete:         req.OnComplete,
		MaxHandoffDepth:    req.MaxHandoffDepth,
		MCPConfigPath:      req.MCPConfigPath,
	})

	terminal := StatusFailed
	errMsg := ""
	summary := ""
	if runErr != nil {
		errMsg = runErr.Error()
	} else if result.Status == "completed" {
		// Inspect the lone subtask for its status.
		if len(result.Subtasks) == 1 {
			st := result.Subtasks[0]
			if st.Status == "completed" {
				terminal = StatusDone
				summary = fmt.Sprintf("completed in %s; prompt %d chars; result %d chars",
					stringifyDuration(st.CompletedAt, st.StartedAt),
					len(prompt), len(st.ResultText))
			} else {
				errMsg = st.Error
				if errMsg == "" {
					errMsg = "subtask status: " + st.Status
				}
			}
		}
	} else if result.Status == "partial" || result.Status == "failed" {
		errMsg = "supervisor reported status=" + result.Status
	}
	_ = now

	if req.OnIterationSession != nil && result.SessionID != "" {
		req.OnIterationSession(result.SessionID)
	}

	opts := SetStatusOpts{LastSession: result.SessionID}
	if errMsg != "" {
		opts.LastError = strPtr(engine.TruncateWithMarker(errMsg, 4000, "…"))
	}
	if summary != "" {
		opts.Summary = strPtr(summary)
	}
	if err := board.SetStatus(idea.ID, terminal, opts); err != nil {
		return terminal, fmt.Errorf("persist outcome: %w", err)
	}
	return terminal, runErr
}

const implementPromptTmpl = `You are the implementer in the uta self-improvement loop.

Idea to apply
-------------
Title:    %s
Severity: %s
Source:   %s
Body:
%s

Working directory: %s
Verification command (will run automatically after your edits): %s

Procedure
---------
1. Read whatever files you need to confirm the idea is still applicable in
   this codebase. Language and toolchain agnostic — discover what's there
   before assuming.
2. Apply the smallest correct change that fully addresses the idea. Do NOT
   introduce unrelated edits. Do NOT push, commit, or run destructive shell
   commands.
3. After your edits the verification command will run automatically. If it
   fails you'll be handed its output for another attempt.
4. When you're confident the change is complete and the verification will
   pass, stop and report a one-paragraph summary of what you changed and why.

If on inspection the idea is no longer valid (e.g. the file moved, the
behavior changed, the idea was a hallucination, or it conflicts with a
constraint you can now see), say so plainly and make no edits. The
orchestrator will mark the idea as failed and move on — that's a valid
outcome, not a problem.`

func renderImplementPrompt(idea *Idea, workdir, verify string) string {
	if workdir == "" {
		workdir = "."
	}
	if verify == "" {
		verify = "(none — dry-run mode)"
	}
	body := strings.TrimSpace(idea.Body)
	if body == "" {
		body = "(no body — work from title alone)"
	}
	return fmt.Sprintf(implementPromptTmpl, idea.Title, idea.Severity, idea.Source, body, workdir, verify)
}

func stringifyDuration(end, startp interface{}) string {
	endT, ok1 := end.(*time.Time)
	startT, ok2 := startp.(*time.Time)
	if !ok1 || !ok2 || endT == nil || startT == nil {
		return "?"
	}
	return endT.Sub(*startT).Round(time.Second).String()
}

func strPtr(s string) *string { return &s }

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
