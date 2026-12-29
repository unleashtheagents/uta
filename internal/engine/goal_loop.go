package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/hooks"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/verifyguard"
)

// DefaultGoalLoopMaxIterations caps the evidence-enforced goal loop when
// GoalLoopPolicy.MaxIterations is zero or negative so runs never loop forever.
const DefaultGoalLoopMaxIterations = 5

// defaultGoalVerifyTimeout bounds RequireVerifyCmd execution when VerifyTimeout
// is unset.
const defaultGoalVerifyTimeout = 5 * time.Minute

// GoalLoopPolicy controls evidence-enforced completion verification (`--goal-loop`).
// When Enabled is true, a run cannot stop until:
//  1. A non-empty evidence summary is provided.
//  2. All declared RequireEvidencePaths deliverables exist on disk.
//  3. RequireVerifyCmd (when set) passes cleanly with zero verifyguard tampering.
//  4. Optional JudgeProvider (when set) affirms completion.
//
// Evaluation is strictly bounded by MaxIterations (default 5) so an unresolvable
// requirement terminates gracefully rather than looping indefinitely.
type GoalLoopPolicy struct {
	Enabled              bool                   `json:"enabled" yaml:"enabled"`
	MaxIterations        int                    `json:"max_iterations,omitempty" yaml:"max_iterations,omitempty"`
	RequireVerifyCmd     string                 `json:"require_verify_cmd,omitempty" yaml:"require_verify_cmd,omitempty"`
	VerifyTimeout        time.Duration          `json:"verify_timeout,omitempty" yaml:"verify_timeout,omitempty"`
	RequireEvidencePaths []string               `json:"require_evidence_paths,omitempty" yaml:"require_evidence_paths,omitempty"`
	JudgeProvider        provider.AgentProvider `json:"-" yaml:"-"`
	JudgePrompt          string                 `json:"judge_prompt,omitempty" yaml:"judge_prompt,omitempty"`
	MinSummaryChars      int                    `json:"min_summary_chars,omitempty" yaml:"min_summary_chars,omitempty"`
}

// EffectiveMaxIterations returns MaxIterations or DefaultGoalLoopMaxIterations (5).
func (p GoalLoopPolicy) EffectiveMaxIterations() int {
	if p.MaxIterations <= 0 {
		return DefaultGoalLoopMaxIterations
	}
	return p.MaxIterations
}

// GoalStopInput carries everything EvaluateGoalStop needs to verify completion
// evidence for one Stop lifecycle evaluation.
type GoalStopInput struct {
	Goal            string
	SessionID       string
	Workdir         string
	Env             []string
	Iteration       int // 1-based iteration counter (<= 0 normalized to 1)
	EvidenceSummary string

	// VerifyGuard, when non-nil and Ready(), is audited before running
	// RequireVerifyCmd so any check/test tampering is detected and restored.
	VerifyGuard *verifyguard.Guard

	// VerifyGuardReport optionally supplies a pre-computed verifyguard.Report
	// (e.g., when the caller already ran Audit() or in deterministic tests).
	VerifyGuardReport *verifyguard.Report

	// VerifyResult optionally supplies a pre-computed GateResult; when nil and
	// Policy.RequireVerifyCmd is non-empty, EvaluateGoalStop runs RequireVerifyCmd
	// via runGate (honoring sandbox.Current().Checks).
	VerifyResult *GateResult

	Policy GoalLoopPolicy
}

// GoalStopVerdict is the structured decision returned by EvaluateGoalStop.
type GoalStopVerdict struct {
	Complete             bool                    `json:"complete"`
	Continue             bool                    `json:"continue"`
	StopReason           string                  `json:"stop_reason,omitempty"`
	FeedbackPrompt       string                  `json:"feedback_prompt,omitempty"`
	Iteration            int                     `json:"iteration"`
	MaxIterations        int                     `json:"max_iterations"`
	MaxIterationsReached bool                    `json:"max_iterations_reached,omitempty"`
	MissingPaths         []string                `json:"missing_paths,omitempty"`
	SummaryMissing       bool                    `json:"summary_missing,omitempty"`
	VerifyRan            bool                    `json:"verify_ran,omitempty"`
	VerifyPassed         bool                    `json:"verify_passed,omitempty"`
	VerifyExitCode       int                     `json:"verify_exit_code,omitempty"`
	VerifyOutputTail     string                  `json:"verify_output_tail,omitempty"`
	TamperViolations     []verifyguard.Violation `json:"tamper_violations,omitempty"`
	JudgeRan             bool                    `json:"judge_ran,omitempty"`
	JudgePassed          bool                    `json:"judge_passed,omitempty"`
	JudgeFeedback        string                  `json:"judge_feedback,omitempty"`
}

// EvaluateGoalStop checks all required completion evidence for a Stop hook.
// If any required deliverable is missing, the evidence summary is blank,
// `--verify` fails, verifyguard reports tampering, or JudgeProvider rejects
// completion, it returns Continue: true with a concrete FeedbackPrompt until
// MaxIterations is reached.
func EvaluateGoalStop(ctx context.Context, input GoalStopInput) GoalStopVerdict {
	maxIter := input.Policy.EffectiveMaxIterations()
	iter := input.Iteration
	if iter <= 0 {
		iter = 1
	}

	verdict := GoalStopVerdict{
		Iteration:     iter,
		MaxIterations: maxIter,
	}

	if !input.Policy.Enabled {
		verdict.Complete = true
		verdict.Continue = false
		verdict.StopReason = "goal loop disabled"
		return verdict
	}

	var issues []string

	// 1. Non-empty evidence summary check.
	trimmedSummary := strings.TrimSpace(input.EvidenceSummary)
	minChars := input.Policy.MinSummaryChars
	if minChars <= 0 {
		minChars = 1
	}
	if len(trimmedSummary) < minChars {
		verdict.SummaryMissing = true
		if minChars == 1 {
			issues = append(issues, "Evidence summary is empty: provide a concrete summary of the work completed, deliverables produced, and verification run.")
		} else {
			issues = append(issues, fmt.Sprintf("Evidence summary is too brief (%d chars; minimum %d): provide concrete evidence of deliverables and verification.", len(trimmedSummary), minChars))
		}
	}

	// 2. Declared deliverable / evidence paths check.
	for _, rawPath := range input.Policy.RequireEvidencePaths {
		reqPath := strings.TrimSpace(rawPath)
		if reqPath == "" {
			continue
		}
		if !evidencePathExists(input.Workdir, reqPath) {
			verdict.MissingPaths = append(verdict.MissingPaths, reqPath)
			issues = append(issues, fmt.Sprintf("Required deliverable/evidence path does not exist: %s", reqPath))
		}
	}

	// 3. VerifyGuard anti-tamper audit (run BEFORE verify command so any restored
	// check files are exercised by the verify gate immediately).
	var tamperReport verifyguard.Report
	if input.VerifyGuardReport != nil {
		tamperReport = *input.VerifyGuardReport
	} else if input.VerifyGuard != nil && input.VerifyGuard.Ready() {
		rep, err := input.VerifyGuard.Audit()
		if err != nil {
			issues = append(issues, fmt.Sprintf("VerifyGuard audit failed (cannot confirm zero check tampering): %v", err))
		} else {
			tamperReport = rep
		}
	}
	if !tamperReport.Clean() {
		verdict.TamperViolations = append([]verifyguard.Violation(nil), tamperReport.Violations...)
		issues = append(issues, "VerifyGuard detected test/check tampering:\n"+tamperReport.Feedback())
	}

	// 4. Required `--verify` command gate check.
	verifyCmd := strings.TrimSpace(input.Policy.RequireVerifyCmd)
	if verifyCmd != "" || input.VerifyResult != nil {
		verdict.VerifyRan = true
		var gateRes GateResult
		if input.VerifyResult != nil {
			gateRes = *input.VerifyResult
		} else {
			timeout := input.Policy.VerifyTimeout
			if timeout <= 0 {
				timeout = defaultGoalVerifyTimeout
			}
			gateRes = runGate(ctx, &Gate{Cmd: verifyCmd, Timeout: timeout}, input.Workdir, input.Env)
		}
		verdict.VerifyExitCode = gateRes.ExitCode
		verdict.VerifyOutputTail = strings.TrimSpace(gateRes.CombinedOutputTail(4000))
		verdict.VerifyPassed = gateRes.Passed() && len(verdict.TamperViolations) == 0

		if !gateRes.Passed() {
			label := verifyCmd
			if label == "" {
				label = gateRes.Cmd
			}
			if gateRes.Err != nil {
				issues = append(issues, fmt.Sprintf("Verification command %q failed to run cleanly: %v", label, gateRes.Err))
			} else {
				msg := fmt.Sprintf("Verification command %q failed with exit code %d.", label, gateRes.ExitCode)
				if verdict.VerifyOutputTail != "" {
					msg += "\nVerification output tail:\n" + verdict.VerifyOutputTail
				}
				issues = append(issues, msg)
			}
		} else if len(verdict.TamperViolations) > 0 {
			issues = append(issues, "Verification command exited 0, but check tampering was detected by verifyguard; passing checks under tampered tests do not count.")
		}
	}

	// 5. Optional JudgeProvider evaluation (only when deterministic checks pass).
	if len(issues) == 0 && input.Policy.JudgeProvider != nil {
		verdict.JudgeRan = true
		passed, feedback := runGoalJudge(ctx, input)
		verdict.JudgePassed = passed
		verdict.JudgeFeedback = feedback
		if !passed {
			msg := "Judge verification rejected completion."
			if feedback != "" {
				msg = "Judge verification rejected completion: " + feedback
			}
			issues = append(issues, msg)
		}
	}

	// All evidence checks satisfied.
	if len(issues) == 0 {
		verdict.Complete = true
		verdict.Continue = false
		verdict.StopReason = "all goal evidence requirements satisfied"
		return verdict
	}

	verdict.FeedbackPrompt = formatGoalLoopFeedback(iter, maxIter, input.Goal, issues)

	// Hard bound on iterations to guarantee termination.
	if iter >= maxIter {
		verdict.Complete = false
		verdict.Continue = false
		verdict.MaxIterationsReached = true
		verdict.StopReason = fmt.Sprintf("goal loop reached max iterations (%d/%d) with unmet evidence requirements", iter, maxIter)
		return verdict
	}

	verdict.Complete = false
	verdict.Continue = true
	verdict.StopReason = fmt.Sprintf("goal evidence requirements unmet (iteration %d/%d); continuing", iter, maxIter)
	return verdict
}

func evidencePathExists(workdir, target string) bool {
	resolved := target
	if !filepath.IsAbs(target) && strings.TrimSpace(workdir) != "" {
		resolved = filepath.Join(workdir, filepath.FromSlash(target))
	}
	if strings.ContainsAny(target, "*?[") {
		matches, err := filepath.Glob(resolved)
		return err == nil && len(matches) > 0
	}
	_, err := os.Stat(resolved)
	return err == nil
}

func runGoalJudge(ctx context.Context, input GoalStopInput) (bool, string) {
	prompt := buildGoalJudgePrompt(input)
	res, err := input.Policy.JudgeProvider.RunHeadless(ctx, prompt, provider.RunOptions{
		Workdir: input.Workdir,
		Env:     input.Env,
		Role:    provider.RoleJudge,
	}, nil)
	if err != nil {
		return false, fmt.Sprintf("judge provider error: %v", err)
	}
	return parseGoalJudgeOutput(res.FinalText)
}

func buildGoalJudgePrompt(input GoalStopInput) string {
	var b strings.Builder
	if strings.TrimSpace(input.Policy.JudgePrompt) != "" {
		b.WriteString(strings.TrimSpace(input.Policy.JudgePrompt))
		b.WriteString("\n\n")
	} else {
		b.WriteString("You are a strict completion judge. Decide whether the evidence below proves the goal is completely satisfied.\n")
		b.WriteString("Respond ONLY with JSON: {\"complete\": true|false, \"feedback\": \"concrete missing work if false\"}.\n\n")
	}
	if strings.TrimSpace(input.Goal) != "" {
		b.WriteString("Goal:\n")
		b.WriteString(strings.TrimSpace(input.Goal))
		b.WriteString("\n\n")
	}
	b.WriteString("Evidence Summary:\n")
	b.WriteString(strings.TrimSpace(input.EvidenceSummary))
	b.WriteString("\n")
	if len(input.Policy.RequireEvidencePaths) > 0 {
		b.WriteString("\nVerified Deliverables Present:\n")
		for _, p := range input.Policy.RequireEvidencePaths {
			b.WriteString("- " + p + "\n")
		}
	}
	if strings.TrimSpace(input.Policy.RequireVerifyCmd) != "" {
		b.WriteString("\nVerification Command Passed: " + input.Policy.RequireVerifyCmd + "\n")
	}
	return b.String()
}

func parseGoalJudgeOutput(raw string) (bool, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false, "judge returned empty response"
	}

	// Extract JSON object if wrapped in markdown fences or surrounding prose.
	jsonCandidate := trimmed
	if start := strings.IndexByte(trimmed, '{'); start >= 0 {
		if end := strings.LastIndexByte(trimmed, '}'); end > start {
			jsonCandidate = trimmed[start : end+1]
		}
	}

	var parsed struct {
		Complete *bool  `json:"complete"`
		Pass     *bool  `json:"pass"`
		Approved *bool  `json:"approved"`
		Feedback string `json:"feedback"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(jsonCandidate), &parsed); err == nil {
		fb := strings.TrimSpace(parsed.Feedback)
		if fb == "" {
			fb = strings.TrimSpace(parsed.Reason)
		}
		if parsed.Complete != nil {
			return *parsed.Complete, fb
		}
		if parsed.Pass != nil {
			return *parsed.Pass, fb
		}
		if parsed.Approved != nil {
			return *parsed.Approved, fb
		}
	}

	upper := strings.ToUpper(trimmed)
	if strings.HasPrefix(upper, "PASS") || strings.HasPrefix(upper, "COMPLETE") || strings.HasPrefix(upper, "APPROVED") {
		return true, trimmed
	}
	return false, trimmed
}

func formatGoalLoopFeedback(iter, maxIter int, goal string, issues []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Completion blocked by --goal-loop evidence gate (iteration %d/%d).\n", iter, maxIter)
	if strings.TrimSpace(goal) != "" {
		fmt.Fprintf(&b, "Goal: %s\n", strings.TrimSpace(goal))
	}
	b.WriteString("Resolve ALL missing evidence requirements before finishing:\n")
	for i, iss := range issues {
		fmt.Fprintf(&b, "%d. %s\n", i+1, iss)
	}
	b.WriteString("Do not claim completion until every required deliverable exists, verification passes with zero check tampering, and a concise evidence summary is included.")
	return b.String()
}

// GoalLoopOption configures a GoalLoopStopHook.
type GoalLoopOption func(*GoalLoopStopHook)

// WithGoalLoopGoal sets the goal description attached to stop evaluations.
func WithGoalLoopGoal(goal string) GoalLoopOption {
	return func(h *GoalLoopStopHook) { h.goal = goal }
}

// WithGoalLoopWorkdir sets the default working directory for path/verify checks.
func WithGoalLoopWorkdir(workdir string) GoalLoopOption {
	return func(h *GoalLoopStopHook) { h.workdir = workdir }
}

// WithGoalLoopEnv sets extra environment variables forwarded to RequireVerifyCmd.
func WithGoalLoopEnv(env []string) GoalLoopOption {
	return func(h *GoalLoopStopHook) { h.env = append([]string(nil), env...) }
}

// WithGoalLoopVerifyGuard attaches a verifyguard.Guard for tamper enforcement.
func WithGoalLoopVerifyGuard(g *verifyguard.Guard) GoalLoopOption {
	return func(h *GoalLoopStopHook) { h.guard = g }
}

// GoalLoopStopHook adapts EvaluateGoalStop as both a hooks.EventStop evaluator
// (via RegisterOn / EvaluateStop) and a composable hooks.Middleware (AfterOutput).
// Safe for concurrent use.
type GoalLoopStopHook struct {
	policy  GoalLoopPolicy
	goal    string
	workdir string
	env     []string
	guard   *verifyguard.Guard

	mu          sync.Mutex
	iterations  int
	lastVerdict *GoalStopVerdict
}

// NewGoalLoopStopHook constructs a Stop hook evaluator for policy.
func NewGoalLoopStopHook(policy GoalLoopPolicy, opts ...GoalLoopOption) *GoalLoopStopHook {
	h := &GoalLoopStopHook{policy: policy}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// RegisterOn registers this GoalLoopStopHook as an EventStop evaluator on m.
func (h *GoalLoopStopHook) RegisterOn(m *hooks.Manager) error {
	if m == nil {
		return nil
	}
	return m.RegisterEvaluator(hooks.EventStop, "goal-loop", "*", h.EvaluateStop)
}

// EvaluateStop implements hooks.EvaluatorFunc for hooks.EventStop.
// Returns DecisionContinue with FeedbackPrompt when evidence is incomplete and
// iterations remain; returns DecisionAllow when complete or when MaxIterations
// is reached (preventing infinite loops).
func (h *GoalLoopStopHook) EvaluateStop(ctx context.Context, payload hooks.HookPayload) (hooks.HookResponse, error) {
	h.mu.Lock()
	iter := payload.Iteration
	if iter <= 0 {
		h.iterations++
		iter = h.iterations
	} else if iter > h.iterations {
		h.iterations = iter
	}
	workdir := payload.Workdir
	if workdir == "" {
		workdir = h.workdir
	}
	goal := h.goal
	if goal == "" && payload.Metadata != nil {
		if g, ok := payload.Metadata["goal"].(string); ok {
			goal = g
		}
	}
	guard := h.guard
	env := append([]string(nil), h.env...)
	policy := h.policy
	h.mu.Unlock()

	verdict := EvaluateGoalStop(ctx, GoalStopInput{
		Goal:            goal,
		SessionID:       payload.SessionID,
		Workdir:         workdir,
		Env:             env,
		Iteration:       iter,
		EvidenceSummary: payload.Summary,
		VerifyGuard:     guard,
		Policy:          policy,
	})

	h.mu.Lock()
	cp := verdict
	h.lastVerdict = &cp
	h.mu.Unlock()

	if verdict.Continue {
		return hooks.HookResponse{
			Decision: hooks.DecisionContinue,
			Reason:   verdict.FeedbackPrompt,
		}, nil
	}
	return hooks.HookResponse{
		Decision: hooks.DecisionAllow,
		Reason:   verdict.StopReason,
	}, nil
}

// LastVerdict returns a copy of the most recent GoalStopVerdict, or nil before
// any evaluation has occurred.
func (h *GoalLoopStopHook) LastVerdict() *GoalStopVerdict {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastVerdict == nil {
		return nil
	}
	cp := *h.lastVerdict
	return &cp
}

// Iterations returns how many stop evaluations have been recorded.
func (h *GoalLoopStopHook) Iterations() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.iterations
}

// Name implements hooks.Middleware.
func (h *GoalLoopStopHook) Name() string { return "goal-loop" }

// BeforePrompt snapshots VerifyGuard (if configured and not yet snapshotted) so
// subsequent stop checks catch any tampering introduced during the run.
func (h *GoalLoopStopHook) BeforePrompt(_ context.Context, _ *hooks.PromptContext) (hooks.MiddlewareAction, error) {
	h.mu.Lock()
	g := h.guard
	h.mu.Unlock()
	if g != nil && !g.Ready() {
		_ = g.Snapshot()
	}
	return hooks.AllowAction(), nil
}

// BeforeTool is a no-op for GoalLoopStopHook.
func (h *GoalLoopStopHook) BeforeTool(_ context.Context, _ *hooks.ToolContext) (hooks.MiddlewareAction, error) {
	return hooks.AllowAction(), nil
}

// AfterTool is a no-op for GoalLoopStopHook.
func (h *GoalLoopStopHook) AfterTool(_ context.Context, _ *hooks.ToolContext) (hooks.MiddlewareAction, error) {
	return hooks.AllowAction(), nil
}

// AfterOutput implements hooks.Middleware by delegating to EvaluateStop.
func (h *GoalLoopStopHook) AfterOutput(ctx context.Context, octx *hooks.OutputContext) (hooks.MiddlewareAction, error) {
	if octx == nil {
		return hooks.AllowAction(), nil
	}
	resp, err := h.EvaluateStop(ctx, hooks.HookPayload{
		Event:     hooks.EventStop,
		SessionID: octx.SessionID,
		SubtaskID: octx.SubtaskID,
		Workdir:   octx.Workdir,
		Summary:   octx.Output,
		Iteration: octx.Iteration,
		Metadata:  octx.Metadata,
	})
	if err != nil {
		return hooks.DenyAction(h.Name(), err.Error()), err
	}
	return hooks.MiddlewareAction{
		Decision: resp.Decision,
		Reason:   resp.Reason,
		Source:   h.Name(),
	}, nil
}
