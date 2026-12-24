// Package optimize implements a pure-Go GEPA-inspired (Genetic-Pareto)
// Reflective Trajectory Optimizer for MissionProfiles.
//
// It inspects recorded session trajectories (failed/partial subtasks,
// verification gate failures, capability gate denials, and Sentinel alerts),
// reflects on recurring failure modes (via an injected live LLM ReflectFunc
// or deterministic rule-based synthesis), proposes validated MissionProfile
// guardrails, and selects non-dominated candidates across the
// (PassRate ↑, AvgUSD ↓, AvgTokens ↓) Pareto frontier.
package optimize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/unleashtheagents/uta/internal/eval"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/textdiff"
)

// Failure signal kinds extracted from recorded trajectories.
const (
	SignalSubtaskFailed        = "subtask_failed"
	SignalSubtaskPartial       = "subtask_partial"
	SignalSessionFailed        = "session_failed"
	SignalGateFailed           = "gate_failed"
	SignalCapabilityGateDenied = "capability_gate_denied"
	SignalSentinelAlert        = "sentinel_alert"
)

const (
	defaultSessionLimit = 20
	maxSignalTextChars  = 600
	maxDirectorHintsLen = 900
	paretoEpsilon       = 1e-9
)

// FailureSignal is one structured failure or guardrail signal extracted from
// a recorded session's subtasks and trajectory events.
type FailureSignal struct {
	SessionID  string `json:"session_id"`
	SubtaskID  string `json:"subtask_id,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Goal       string `json:"goal,omitempty"`
	Kind       string `json:"kind"`
	Summary    string `json:"summary"`
	Command    string `json:"command,omitempty"`
	StderrTail string `json:"stderr_tail,omitempty"`
	Tool       string `json:"tool,omitempty"`
	Pattern    string `json:"pattern,omitempty"`
	Rule       string `json:"rule,omitempty"`
	Severity   string `json:"severity,omitempty"`
}

// BaselineMetrics summarizes historical pass rate, token usage, and USD spend
// across the scanned sessions.
type BaselineMetrics struct {
	SessionsScanned   int     `json:"sessions_scanned"`
	SessionsCompleted int     `json:"sessions_completed"`
	SessionsFailed    int     `json:"sessions_failed"`
	PassRate          float64 `json:"pass_rate"`
	TotalTokens       int64   `json:"total_tokens"`
	AvgTokens         float64 `json:"avg_tokens"`
	TotalUSDCents     int64   `json:"total_usd_cents"`
	AvgUSD            float64 `json:"avg_usd"`
}

// CandidateEval represents one candidate MissionProfile scored on the three
// Pareto objectives: maximize PassRate while minimizing AvgUSD and AvgTokens.
type CandidateEval struct {
	ID         string                  `json:"id"`
	Label      string                  `json:"label,omitempty"`
	PassRate   float64                 `json:"pass_rate"`
	AvgUSD     float64                 `json:"avg_usd"`
	AvgTokens  float64                 `json:"avg_tokens"`
	Measured   bool                    `json:"measured"`
	EvalPassed int                     `json:"eval_passed,omitempty"`
	EvalFailed int                     `json:"eval_failed,omitempty"`
	Notes      string                  `json:"notes,omitempty"`
	Profile    *profile.MissionProfile `json:"-"`
}

// CandidateMetrics is the measured outcome returned by an EvalFunc for a
// single candidate profile.
type CandidateMetrics struct {
	PassRate   float64 `json:"pass_rate"`
	AvgUSD     float64 `json:"avg_usd"`
	AvgTokens  float64 `json:"avg_tokens"`
	EvalPassed int     `json:"eval_passed,omitempty"`
	EvalFailed int     `json:"eval_failed,omitempty"`
}

// ReflectFunc runs an optional live LLM reflection pass on a trajectory
// failure summary prompt and returns concise guardrail guidance.
type ReflectFunc func(ctx context.Context, prompt string) (string, error)

// EvalFunc scores a candidate MissionProfile (for example against an
// eval.Suite) and returns measured (PassRate, AvgUSD, AvgTokens).
type EvalFunc func(ctx context.Context, candidate *profile.MissionProfile) (CandidateMetrics, error)

// Request configures one GEPA reflective optimization pass.
type Request struct {
	Store       *store.Store
	Blobs       *store.Blobs
	BaseProfile *profile.MissionProfile
	Mode        string
	Limit       int
	DryRun      bool
	Reflect     ReflectFunc
	Eval        EvalFunc
}

// Result contains the full analysis, Pareto frontier, proposed MissionProfile,
// and unified YAML diff.
type Result struct {
	Mode             string                  `json:"mode"`
	DryRun           bool                    `json:"dry_run"`
	ReflectionSource string                  `json:"reflection_source"`
	ReflectiveNotes  string                  `json:"reflective_notes"`
	Baseline         BaselineMetrics         `json:"baseline"`
	Signals          []FailureSignal         `json:"signals"`
	Candidates       []CandidateEval         `json:"candidates"`
	Frontier         []CandidateEval         `json:"pareto_frontier"`
	SelectedID       string                  `json:"selected_id"`
	ProposedProfile  *profile.MissionProfile `json:"proposed_profile"`
	YAMLBefore       string                  `json:"yaml_before"`
	YAMLAfter        string                  `json:"yaml_after"`
	YAMLDiff         string                  `json:"yaml_diff"`
	Applied          bool                    `json:"applied"`
	TargetPath       string                  `json:"target_path,omitempty"`
	BackupPath       string                  `json:"backup_path,omitempty"`
}

// CollectFailureSignals scans recent sessions (optionally filtered by mode),
// extracting failed/partial subtasks, gate_failed command + stderr tails,
// capability_gate_denied and sentinel_alert events, along with baseline
// (pass_rate, avg_tokens, avg_usd) metrics.
func CollectFailureSignals(st *store.Store, blobs *store.Blobs, mode string, limit int) ([]FailureSignal, BaselineMetrics, error) {
	if st == nil {
		return nil, BaselineMetrics{}, errors.New("optimize: store is nil")
	}
	if limit <= 0 {
		limit = defaultSessionLimit
	}
	mode = strings.TrimSpace(mode)

	var (
		sessions []store.Session
		err      error
	)
	if mode == "" {
		sessions, err = st.ListSessions(limit, 0, "")
	} else {
		sessions, err = st.RecentSessionsByMode(mode, limit)
	}
	if err != nil {
		return nil, BaselineMetrics{}, fmt.Errorf("optimize: list sessions: %w", err)
	}

	var (
		signals []FailureSignal
		metrics BaselineMetrics
	)
	metrics.SessionsScanned = len(sessions)

	for _, sess := range sessions {
		if sess.Status == "completed" {
			metrics.SessionsCompleted++
		} else {
			metrics.SessionsFailed++
		}

		cleanGoal := cleanText(sess.Goal, 200)
		sessionSignalsBefore := len(signals)

		subs, err := st.SubtaskListBySession(sess.ID, 0, 0)
		if err != nil {
			return nil, BaselineMetrics{}, fmt.Errorf("optimize: list subtasks for %s: %w", sess.ID, err)
		}
		for _, sub := range subs {
			toks, cents := parseSubtaskUsage(sub.MetaJSON)
			metrics.TotalTokens += toks
			metrics.TotalUSDCents += cents

			if sub.Status == "failed" || sub.Status == "partial" || strings.TrimSpace(sub.Error) != "" {
				kind := SignalSubtaskFailed
				if sub.Status == "partial" {
					kind = SignalSubtaskPartial
				}
				detail := firstNonEmpty(sub.Error, sub.ResultText, sub.Status)
				summary := fmt.Sprintf("subtask %q (%s): %s",
					firstNonEmpty(sub.Title, sub.SpecID, sub.ID),
					firstNonEmpty(sub.ErrorKind, sub.Status),
					detail)
				var rawTail string
				if blobs != nil && sub.RawOutputRef != "" {
					rawTail = readBlobTail(blobs, sub.RawOutputRef, maxSignalTextChars)
				}
				signals = append(signals, FailureSignal{
					SessionID:  sess.ID,
					SubtaskID:  sub.ID,
					Mode:       sess.ModeName,
					Goal:       cleanGoal,
					Kind:       kind,
					Summary:    cleanText(summary, maxSignalTextChars),
					StderrTail: cleanText(rawTail, maxSignalTextChars),
				})
			}
		}

		events, err := st.ListEvents(sess.ID, 0, 0)
		if err != nil {
			return nil, BaselineMetrics{}, fmt.Errorf("optimize: list events for %s: %w", sess.ID, err)
		}
		for _, ev := range events {
			switch ev.Kind {
			case "gate_failed":
				var p struct {
					Cmd            string `json:"cmd"`
					Exit           int    `json:"exit"`
					StderrTail     string `json:"stderr_tail"`
					StdoutTail     string `json:"stdout_tail"`
					Err            string `json:"err"`
					WeakenedChecks int    `json:"weakened_checks"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				cmd := cleanText(p.Cmd, 200)
				tail := cleanText(firstNonEmpty(p.StderrTail, p.StdoutTail, p.Err), maxSignalTextChars)
				summary := fmt.Sprintf("gate %q failed (exit %d)", firstNonEmpty(cmd, "<unknown>"), p.Exit)
				if p.WeakenedChecks > 0 {
					summary = fmt.Sprintf("gate %q rejected (%d weakened check(s))", firstNonEmpty(cmd, "<unknown>"), p.WeakenedChecks)
				}
				signals = append(signals, FailureSignal{
					SessionID:  sess.ID,
					SubtaskID:  ev.SubtaskID,
					Mode:       sess.ModeName,
					Goal:       cleanGoal,
					Kind:       SignalGateFailed,
					Summary:    cleanText(summary, maxSignalTextChars),
					Command:    cmd,
					StderrTail: tail,
				})

			case "capability_gate_denied":
				var p struct {
					Tool     string `json:"tool"`
					ToolName string `json:"tool_name"`
					Pattern  string `json:"pattern"`
					Reason   string `json:"reason"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				tool := cleanText(firstNonEmpty(p.Tool, p.ToolName), 120)
				pattern := cleanText(p.Pattern, 160)
				reason := cleanText(p.Reason, 300)
				summary := reason
				if summary == "" {
					if pattern != "" {
						summary = fmt.Sprintf("tool %q denied by pattern %q", firstNonEmpty(tool, "<unknown>"), pattern)
					} else {
						summary = fmt.Sprintf("tool %q denied by capability gate", firstNonEmpty(tool, "<unknown>"))
					}
				}
				signals = append(signals, FailureSignal{
					SessionID: sess.ID,
					SubtaskID: ev.SubtaskID,
					Mode:      sess.ModeName,
					Goal:      cleanGoal,
					Kind:      SignalCapabilityGateDenied,
					Summary:   cleanText(summary, maxSignalTextChars),
					Tool:      tool,
					Pattern:   pattern,
				})

			case "sentinel_alert":
				var p struct {
					Rule     string `json:"rule"`
					Severity string `json:"severity"`
					Message  string `json:"message"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				rule := cleanText(p.Rule, 120)
				sev := cleanText(p.Severity, 40)
				msg := cleanText(p.Message, maxSignalTextChars)
				if msg == "" {
					msg = fmt.Sprintf("sentinel alert %s (%s)", firstNonEmpty(rule, "unknown"), firstNonEmpty(sev, "warn"))
				}
				signals = append(signals, FailureSignal{
					SessionID: sess.ID,
					SubtaskID: ev.SubtaskID,
					Mode:      sess.ModeName,
					Goal:      cleanGoal,
					Kind:      SignalSentinelAlert,
					Summary:   msg,
					Rule:      rule,
					Severity:  sev,
				})
			}
		}

		if (sess.Status == "failed" || sess.Status == "partial") && len(signals) == sessionSignalsBefore {
			signals = append(signals, FailureSignal{
				SessionID: sess.ID,
				Mode:      sess.ModeName,
				Goal:      cleanGoal,
				Kind:      SignalSessionFailed,
				Summary:   fmt.Sprintf("session ended with status=%s", sess.Status),
			})
		}
	}

	if metrics.SessionsScanned > 0 {
		n := float64(metrics.SessionsScanned)
		metrics.PassRate = float64(metrics.SessionsCompleted) / n
		metrics.AvgTokens = float64(metrics.TotalTokens) / n
		metrics.AvgUSD = (float64(metrics.TotalUSDCents) / 100.0) / n
	}
	if signals == nil {
		signals = []FailureSignal{}
	}
	return signals, metrics, nil
}

// Dominates reports whether candidate a Pareto-dominates candidate b when
// maximizing PassRate and minimizing AvgUSD and AvgTokens, using a strict
// epsilon inequality to avoid floating-point noise.
func Dominates(a, b CandidateEval) bool {
	return dominates(a, b)
}

func dominates(a, b CandidateEval) bool {
	noWorse := (a.PassRate+paretoEpsilon >= b.PassRate) &&
		(a.AvgUSD <= b.AvgUSD+paretoEpsilon) &&
		(a.AvgTokens <= b.AvgTokens+paretoEpsilon)
	if !noWorse {
		return false
	}
	strictlyBetter := (a.PassRate > b.PassRate+paretoEpsilon) ||
		(a.AvgUSD+paretoEpsilon < b.AvgUSD) ||
		(a.AvgTokens+paretoEpsilon < b.AvgTokens)
	return strictlyBetter
}

// ParetoFrontier returns the non-dominated subset of candidates maximizing
// PassRate while minimizing AvgUSD and AvgTokens, ordered deterministically
// by PassRate DESC, AvgUSD ASC, AvgTokens ASC, ID ASC.
func ParetoFrontier(candidates []CandidateEval) []CandidateEval {
	if len(candidates) == 0 {
		return []CandidateEval{}
	}
	frontier := make([]CandidateEval, 0, len(candidates))
	for j, b := range candidates {
		dominated := false
		for i, a := range candidates {
			if i == j {
				continue
			}
			if dominates(a, b) {
				dominated = true
				break
			}
		}
		if !dominated {
			frontier = append(frontier, b)
		}
	}
	sort.Slice(frontier, func(i, j int) bool {
		a, b := frontier[i], frontier[j]
		if math.Abs(a.PassRate-b.PassRate) > paretoEpsilon {
			return a.PassRate > b.PassRate
		}
		if math.Abs(a.AvgUSD-b.AvgUSD) > paretoEpsilon {
			return a.AvgUSD < b.AvgUSD
		}
		if math.Abs(a.AvgTokens-b.AvgTokens) > paretoEpsilon {
			return a.AvgTokens < b.AvgTokens
		}
		return a.ID < b.ID
	})
	return frontier
}

// CloneProfile returns a deep copy of base (or profile.EmbeddedDefault() when
// base is nil) so mutations never affect the caller's profile.
func CloneProfile(base *profile.MissionProfile) *profile.MissionProfile {
	if base == nil {
		return profile.EmbeddedDefault()
	}
	cp := *base
	cp.Personas = append([]string(nil), base.Personas...)
	cp.AllowedTools = append([]string(nil), base.AllowedTools...)
	cp.DeniedTools = append([]string(nil), base.DeniedTools...)
	cp.Tools = append([]string(nil), base.Tools...)
	cp.Policies.HITLTriggers = append([]string(nil), base.Policies.HITLTriggers...)
	if base.Env != nil {
		cp.Env = make(map[string]string, len(base.Env))
		for k, v := range base.Env {
			cp.Env[k] = v
		}
	}
	if len(base.MCPServers) > 0 {
		cp.MCPServers = make([]profile.ProfileMCPServer, len(base.MCPServers))
		for i, s := range base.MCPServers {
			sCopy := s
			sCopy.Args = append([]string(nil), s.Args...)
			if s.Env != nil {
				sCopy.Env = make(map[string]string, len(s.Env))
				for k, v := range s.Env {
					sCopy.Env[k] = v
				}
			}
			cp.MCPServers[i] = sCopy
		}
	}
	if len(base.OnComplete) > 0 {
		cp.OnComplete = make([]profile.Handoff, len(base.OnComplete))
		for i, h := range base.OnComplete {
			hCopy := h
			hCopy.Condition.ContainsAny = append([]string(nil), h.Condition.ContainsAny...)
			cp.OnComplete[i] = hCopy
		}
	}
	return &cp
}

// ProposeProfilePatch produces a cloned, validated MissionProfile incorporating
// distilled reflective guardrails, UTA_DIRECTOR_HINTS env guidance,
// RetrospectivePrompt, and Policies tuned to observed FailureSignals.
func ProposeProfilePatch(base *profile.MissionProfile, signals []FailureSignal, reflectiveNotes string) *profile.MissionProfile {
	out := CloneProfile(base)
	out.Name = sanitizeProfileName(out.Name)

	notes := strings.TrimSpace(reflectiveNotes)
	if notes == "" {
		notes = SynthesizeReflectiveNotes(signals)
	}
	notes, _ = redact.String(notes)
	notes = strings.TrimSpace(notes)

	counts := summarizeSignalCounts(signals)

	if out.Env == nil {
		out.Env = map[string]string{}
	}
	if notes != "" {
		hintText := compactDirectorHints(out.Env["UTA_DIRECTOR_HINTS"], notes)
		if hintText != "" {
			out.Env["UTA_DIRECTOR_HINTS"] = hintText
		}
	}

	if len(signals) > 0 || notes != "" {
		out.Memory.Consolidate = true
		if out.RetrospectiveEvery == 0 {
			out.RetrospectiveEvery = 5
		}
		if strings.TrimSpace(out.RetrospectivePrompt) == "" {
			out.RetrospectivePrompt = buildOptimizedRetroPrompt(signals, notes)
		}
	}

	if counts.sensitiveAlerts > 0 || counts.capDenials > 0 {
		if out.Policies.HITLSeverity == "" {
			out.Policies.HITLSeverity = "high"
		}
	}
	if counts.sensitiveAlerts > 0 {
		out.DeniedTools = appendUnique(out.DeniedTools, "write_file(.env*)", "edit_file(.env*)")
	}
	if counts.loopAlerts > 0 || counts.budgetAlerts > 0 {
		if out.Policies.PerCallBudget == 0 {
			out.Policies.PerCallBudget = 32000
		}
		if out.Policies.TokenBudget > 0 && out.Policies.HITLTokenThreshold == 0 {
			out.Policies.HITLTokenThreshold = 80
		}
	}

	sanitizeForValidate(out)
	if err := out.Validate(); err != nil {
		// Defensive fallback: should never trigger after sanitizeForValidate,
		// but guarantees ProposeProfilePatch always returns a valid profile.
		fallback := profile.EmbeddedDefault()
		fallback.Name = sanitizeProfileName(out.Name)
		if hint := out.Env["UTA_DIRECTOR_HINTS"]; hint != "" {
			fallback.Env = map[string]string{"UTA_DIRECTOR_HINTS": hint}
		}
		return fallback
	}
	return out
}

type signalCounts struct {
	subtaskFailures int
	gateFailures    int
	capDenials      int
	loopAlerts      int
	sensitiveAlerts int
	budgetAlerts    int
	errorSpikes     int
	gateCommands    []string
	deniedTools     []string
}

func summarizeSignalCounts(signals []FailureSignal) signalCounts {
	var c signalCounts
	seenCmd := map[string]bool{}
	seenTool := map[string]bool{}
	for _, sig := range signals {
		switch sig.Kind {
		case SignalSubtaskFailed, SignalSubtaskPartial, SignalSessionFailed:
			c.subtaskFailures++
		case SignalGateFailed:
			c.gateFailures++
			if cmd := strings.TrimSpace(sig.Command); cmd != "" && !seenCmd[cmd] {
				seenCmd[cmd] = true
				c.gateCommands = append(c.gateCommands, cmd)
			}
		case SignalCapabilityGateDenied:
			c.capDenials++
			label := strings.TrimSpace(sig.Tool)
			if sig.Pattern != "" {
				label = sig.Pattern
			}
			if label != "" && !seenTool[label] {
				seenTool[label] = true
				c.deniedTools = append(c.deniedTools, label)
			}
		case SignalSentinelAlert:
			switch sig.Rule {
			case "repeated_tool_loop":
				c.loopAlerts++
			case "sensitive_path", "capability_gate_probing":
				c.sensitiveAlerts++
			case "budget_warning", "budget_exhausted":
				c.budgetAlerts++
			default:
				c.errorSpikes++
			}
		}
	}
	return c
}

// SynthesizeReflectiveNotes produces deterministic, rule-based guardrail
// instructions from observed FailureSignals when --dry-run is active or no
// live LLM provider is configured.
func SynthesizeReflectiveNotes(signals []FailureSignal) string {
	if len(signals) == 0 {
		return "Maintain small, incremental edits and run local verification checks before completing subtasks."
	}
	c := summarizeSignalCounts(signals)
	var bullets []string
	if c.gateFailures > 0 {
		if len(c.gateCommands) > 0 {
			bullets = append(bullets, fmt.Sprintf(
				"Run verification gate (%s) locally before finishing edits and inspect failing stderr output without weakening tests.",
				strings.Join(limitStrings(c.gateCommands, 3), "; "),
			))
		} else {
			bullets = append(bullets, "Run verification gates locally before finishing edits and never weaken or skip failing tests.")
		}
	}
	if c.loopAlerts > 0 {
		bullets = append(bullets, "Avoid repeating identical tool calls; after two failed attempts with the same tool arguments, form a new hypothesis or inspect surrounding files.")
	}
	if c.capDenials > 0 {
		if len(c.deniedTools) > 0 {
			bullets = append(bullets, fmt.Sprintf(
				"Respect capability boundaries and do not retry denied tool patterns (%s); use approved workspace-local alternatives.",
				strings.Join(limitStrings(c.deniedTools, 3), ", "),
			))
		} else {
			bullets = append(bullets, "Respect capability boundaries and do not retry denied tool calls.")
		}
	}
	if c.sensitiveAlerts > 0 {
		bullets = append(bullets, "Never read or modify sensitive credential files (.env, SSH/cloud keys, system directories).")
	}
	if c.budgetAlerts > 0 {
		bullets = append(bullets, "Keep prompts and tool outputs concise to stay within token and wall-clock budgets.")
	}
	if c.subtaskFailures > 0 || c.errorSpikes > 0 || len(bullets) == 0 {
		bullets = append(bullets, "Decompose risky edits into small, independently verifiable steps and check edge-case error paths before returning.")
	}
	return strings.Join(bullets, " ")
}

// BuildReflectionPrompt formats recorded failure signals and baseline metrics
// into a GEPA reflective meta-prompt for a live LLM provider.
func BuildReflectionPrompt(mode string, base *profile.MissionProfile, signals []FailureSignal, baseline BaselineMetrics) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the GEPA Reflective Trajectory Optimizer for uta MissionProfile %q.\n", firstNonEmpty(mode, "default"))
	fmt.Fprintf(&b, "Baseline across %d recent session(s): pass_rate=%.1f%%, avg_tokens=%.0f, avg_usd=$%.4f.\n\n",
		baseline.SessionsScanned, baseline.PassRate*100, baseline.AvgTokens, baseline.AvgUSD)
	if base != nil && base.Env["UTA_DIRECTOR_HINTS"] != "" {
		fmt.Fprintf(&b, "Current UTA_DIRECTOR_HINTS:\n%s\n\n", base.Env["UTA_DIRECTOR_HINTS"])
	}
	b.WriteString("Observed Trajectory Failure Signals:\n")
	maxSigs := len(signals)
	if maxSigs > 25 {
		maxSigs = 25
	}
	if maxSigs == 0 {
		b.WriteString("- (no failure signals recorded)\n")
	}
	for i := 0; i < maxSigs; i++ {
		s := signals[i]
		fmt.Fprintf(&b, "- [%s] %s", s.Kind, s.Summary)
		if s.Command != "" {
			fmt.Fprintf(&b, " | cmd=%q", s.Command)
		}
		if s.StderrTail != "" {
			fmt.Fprintf(&b, " | stderr=%q", cleanText(strings.ReplaceAll(s.StderrTail, "\n", " "), 180))
		}
		b.WriteString("\n")
	}
	b.WriteString("\nTask:\nDistill 2-4 concise, concrete guardrail sentences (under 500 characters total, plain text, no YAML fences) ")
	b.WriteString("that prevent these exact failure modes in future runs while minimizing wasted tokens and tool loops.\n")
	return b.String()
}

// NewSuiteEvalFunc wraps an eval.Suite and a profile-aware runner into an
// EvalFunc that measures real PassRate, AvgUSD, and AvgTokens across all cells.
func NewSuiteEvalFunc(
	suite *eval.Suite,
	fallbackWorker string,
	runWithProfile func(ctx context.Context, candidate *profile.MissionProfile, c eval.Case, worker string) eval.RunOutcome,
) EvalFunc {
	return func(ctx context.Context, candidate *profile.MissionProfile) (CandidateMetrics, error) {
		if suite == nil {
			return CandidateMetrics{}, errors.New("optimize: eval suite is nil")
		}
		if runWithProfile == nil {
			return CandidateMetrics{}, errors.New("optimize: eval runner is nil")
		}
		var totalTokens, totalCents int64
		var calls int
		rep := eval.RunSuite(ctx, suite, fallbackWorker, func(ctx context.Context, c eval.Case, worker string) eval.RunOutcome {
			out := runWithProfile(ctx, candidate, c, worker)
			calls++
			totalTokens += out.TokensIn + out.TokensOut
			totalCents += out.USDCents
			return out
		}, nil)
		totalCells := rep.Passed + rep.Failed
		var m CandidateMetrics
		m.EvalPassed = rep.Passed
		m.EvalFailed = rep.Failed
		if totalCells > 0 {
			m.PassRate = float64(rep.Passed) / float64(totalCells)
		}
		if calls > 0 {
			m.AvgTokens = float64(totalTokens) / float64(calls)
			m.AvgUSD = (float64(totalCents) / 100.0) / float64(calls)
		}
		return m, ctx.Err()
	}
}

// Run executes the GEPA Reflective Pareto Trajectory Optimizer pipeline:
// signal collection, LLM or deterministic reflection, candidate profile
// synthesis, optional eval-suite Pareto scoring, and YAML unified diffing.
func Run(ctx context.Context, req Request) (*Result, error) {
	if req.Store == nil {
		return nil, errors.New("optimize: Request.Store is required")
	}
	targetMode := strings.TrimSpace(req.Mode)
	base := CloneProfile(req.BaseProfile)
	if targetMode != "" {
		base.Name = targetMode
	} else if strings.TrimSpace(base.Name) == "" {
		base.Name = profile.DefaultProfileName
	}
	base.Name = sanitizeProfileName(base.Name)
	sanitizeForValidate(base)

	yamlBefore, err := MarshalProfileYAML(base)
	if err != nil {
		return nil, fmt.Errorf("optimize: marshal base profile: %w", err)
	}

	signals, baseline, err := CollectFailureSignals(req.Store, req.Blobs, req.Mode, req.Limit)
	if err != nil {
		return nil, err
	}

	ruleNotes := SynthesizeReflectiveNotes(signals)
	reflectiveNotes := ruleNotes
	reflectionSource := "heuristic"

	if !req.DryRun && req.Reflect != nil {
		prompt := BuildReflectionPrompt(base.Name, base, signals, baseline)
		llmOut, rerr := req.Reflect(ctx, prompt)
		if rerr == nil && strings.TrimSpace(llmOut) != "" {
			reflectiveNotes = strings.TrimSpace(llmOut)
			reflectionSource = "llm"
		} else {
			reflectionSource = "heuristic_fallback"
		}
	}

	reflectiveProfile := ProposeProfilePatch(base, signals, reflectiveNotes)
	var candidates []CandidateEval

	if !req.DryRun && req.Eval != nil {
		baseM, berr := req.Eval(ctx, base)
		if berr != nil {
			return nil, fmt.Errorf("optimize: eval baseline: %w", berr)
		}
		candidates = append(candidates, CandidateEval{
			ID:         "baseline",
			Label:      "Current MissionProfile (" + base.Name + ")",
			PassRate:   baseM.PassRate,
			AvgUSD:     baseM.AvgUSD,
			AvgTokens:  baseM.AvgTokens,
			Measured:   true,
			EvalPassed: baseM.EvalPassed,
			EvalFailed: baseM.EvalFailed,
			Notes:      "measured on eval suite",
			Profile:    base,
		})

		if reflectionSource == "llm" && strings.TrimSpace(reflectiveNotes) != strings.TrimSpace(ruleNotes) {
			ruleProfile := ProposeProfilePatch(base, signals, ruleNotes)
			ruleM, herr := req.Eval(ctx, ruleProfile)
			if herr != nil {
				return nil, fmt.Errorf("optimize: eval heuristic candidate: %w", herr)
			}
			candidates = append(candidates, CandidateEval{
				ID:         "gepa-heuristic",
				Label:      "GEPA Deterministic Guardrail Patch",
				PassRate:   ruleM.PassRate,
				AvgUSD:     ruleM.AvgUSD,
				AvgTokens:  ruleM.AvgTokens,
				Measured:   true,
				EvalPassed: ruleM.EvalPassed,
				EvalFailed: ruleM.EvalFailed,
				Notes:      "measured on eval suite (rule-based synthesis)",
				Profile:    ruleProfile,
			})
		}

		reflM, perr := req.Eval(ctx, reflectiveProfile)
		if perr != nil {
			return nil, fmt.Errorf("optimize: eval reflective candidate: %w", perr)
		}
		candidates = append(candidates, CandidateEval{
			ID:         "gepa-reflective",
			Label:      "GEPA Reflective Guardrail Patch",
			PassRate:   reflM.PassRate,
			AvgUSD:     reflM.AvgUSD,
			AvgTokens:  reflM.AvgTokens,
			Measured:   true,
			EvalPassed: reflM.EvalPassed,
			EvalFailed: reflM.EvalFailed,
			Notes:      "measured on eval suite (" + reflectionSource + ")",
			Profile:    reflectiveProfile,
		})
	} else {
		candidates = append(candidates, CandidateEval{
			ID:        "baseline",
			Label:     "Current MissionProfile (" + base.Name + ")",
			PassRate:  baseline.PassRate,
			AvgUSD:    baseline.AvgUSD,
			AvgTokens: baseline.AvgTokens,
			Measured:  baseline.SessionsScanned > 0,
			Notes:     "recorded trajectory baseline",
			Profile:   base,
		})

		projPass, projUSD, projTok := projectCandidateMetrics(baseline, signals)
		candidates = append(candidates, CandidateEval{
			ID:        "gepa-reflective",
			Label:     "GEPA Reflective Guardrail Patch",
			PassRate:  projPass,
			AvgUSD:    projUSD,
			AvgTokens: projTok,
			Measured:  false,
			Notes:     "projected from trajectory failure signals (pass -f evals.yaml for live eval scoring)",
			Profile:   reflectiveProfile,
		})
	}

	frontier := ParetoFrontier(candidates)
	selected := chooseBestCandidate(frontier, candidates, reflectiveProfile, len(signals) > 0)

	proposed := selected.Profile
	if proposed == nil {
		proposed = reflectiveProfile
	}
	if err := proposed.Validate(); err != nil {
		return nil, fmt.Errorf("optimize: proposed profile invalid: %w", err)
	}

	yamlAfter, err := MarshalProfileYAML(proposed)
	if err != nil {
		return nil, fmt.Errorf("optimize: marshal proposed profile: %w", err)
	}
	diffName := ".uta/profiles/" + proposed.Name + ".yaml"
	yamlDiff := textdiff.Unified(diffName, yamlBefore, yamlAfter)

	return &Result{
		Mode:             proposed.Name,
		DryRun:           req.DryRun,
		ReflectionSource: reflectionSource,
		ReflectiveNotes:  reflectiveNotes,
		Baseline:         baseline,
		Signals:          signals,
		Candidates:       candidates,
		Frontier:         frontier,
		SelectedID:       selected.ID,
		ProposedProfile:  proposed,
		YAMLBefore:       yamlBefore,
		YAMLAfter:        yamlAfter,
		YAMLDiff:         yamlDiff,
	}, nil
}

// MarshalProfileYAML encodes a MissionProfile with canonical 2-space YAML
// indentation suitable for .uta/profiles/<mode>.yaml.
func MarshalProfileYAML(p *profile.MissionProfile) (string, error) {
	if p == nil {
		return "", errors.New("profile is nil")
	}
	if err := p.Validate(); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(p); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func chooseBestCandidate(frontier, all []CandidateEval, fallback *profile.MissionProfile, hasSignals bool) CandidateEval {
	if len(frontier) == 0 {
		return CandidateEval{ID: "gepa-reflective", Profile: fallback}
	}
	best := frontier[0]
	// When baseline and a non-baseline patch tie on the top PassRate (within
	// epsilon) and failure signals exist, prefer the guardrail patch on the
	// Pareto frontier unless baseline strictly dominates it.
	if best.ID == "baseline" && hasSignals {
		for _, c := range frontier {
			if c.ID != "baseline" && math.Abs(c.PassRate-best.PassRate) <= paretoEpsilon {
				return c
			}
		}
	}
	_ = all
	return best
}

func projectCandidateMetrics(base BaselineMetrics, signals []FailureSignal) (passRate, avgUSD, avgTokens float64) {
	passRate = base.PassRate
	avgUSD = base.AvgUSD
	avgTokens = base.AvgTokens
	if base.SessionsScanned == 0 || len(signals) == 0 {
		return passRate, avgUSD, avgTokens
	}
	c := summarizeSignalCounts(signals)
	// Conservative heuristic projection when offline (--dry-run or no -f suite):
	// guardrails target recurring gate/loop/capability failures without inflating beyond 1.0.
	if passRate < 1.0 {
		delta := 0.05 * float64(minInt(len(signals), 4))
		passRate = math.Min(1.0, passRate+delta)
	}
	if c.loopAlerts > 0 || c.gateFailures > 0 {
		avgTokens = avgTokens * 0.90
		avgUSD = avgUSD * 0.90
	}
	return passRate, avgUSD, avgTokens
}

func buildOptimizedRetroPrompt(signals []FailureSignal, notes string) string {
	var b strings.Builder
	b.WriteString("Review recent sessions executed under MissionProfile \"{{mode}}\":\n\n")
	b.WriteString("{{sessions}}\n\n")
	b.WriteString("Synthesize LESSONS_LEARNED focusing on:\n")
	b.WriteString("1. Verification gate reliability and root causes of failed builds/tests.\n")
	b.WriteString("2. Tool-loop avoidance, capability boundary compliance, and token efficiency.\n")
	if len(signals) > 0 && notes != "" {
		b.WriteString("3. Active GEPA guardrails: " + cleanText(strings.ReplaceAll(notes, "\n", " "), 300) + "\n")
	}
	return b.String()
}

func compactDirectorHints(existing, added string) string {
	var parts []string
	seen := map[string]bool{}
	addPiece := func(raw string) {
		for _, line := range strings.Split(raw, "\n") {
			line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
			line = strings.TrimSpace(strings.TrimPrefix(line, "* "))
			if line == "" {
				continue
			}
			key := strings.ToLower(line)
			if seen[key] {
				continue
			}
			seen[key] = true
			parts = append(parts, line)
		}
	}
	addPiece(existing)
	addPiece(added)
	joined := strings.Join(parts, " | ")
	if len(joined) > maxDirectorHintsLen {
		joined = strings.TrimSpace(joined[:maxDirectorHintsLen-3]) + "..."
	}
	return joined
}

func sanitizeProfileName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.NewReplacer("/", "-", "\\", "-").Replace(name)
	name = strings.TrimSpace(name)
	if name == "" {
		return profile.DefaultProfileName
	}
	return name
}

func sanitizeForValidate(p *profile.MissionProfile) {
	p.Name = sanitizeProfileName(p.Name)
	switch p.Policies.HITLSeverity {
	case "", "low", "medium", "high", "critical":
	default:
		p.Policies.HITLSeverity = "high"
	}
	if p.Policies.TokenBudget < 0 {
		p.Policies.TokenBudget = 0
	}
	if p.Policies.PerCallBudget < 0 {
		p.Policies.PerCallBudget = 0
	}
	if p.Policies.DollarBudgetCents < 0 {
		p.Policies.DollarBudgetCents = 0
	}
	if p.Policies.HITLTokenThreshold < 0 {
		p.Policies.HITLTokenThreshold = 0
	} else if p.Policies.HITLTokenThreshold > 100 {
		p.Policies.HITLTokenThreshold = 100
	}
	if p.RetrospectiveEvery < 0 {
		p.RetrospectiveEvery = 0
	}
	if p.ShadowDriftTokens < 0 {
		p.ShadowDriftTokens = 0
	}
	if p.MaxHandoffDepth < 0 {
		p.MaxHandoffDepth = 0
	} else if p.MaxHandoffDepth > profile.MaxHandoffDepthHardLimit {
		p.MaxHandoffDepth = profile.MaxHandoffDepthHardLimit
	}
	if len(p.Env) > 0 {
		cleaned := make(map[string]string, len(p.Env))
		for k, v := range p.Env {
			ck := strings.ReplaceAll(strings.TrimSpace(k), "=", "_")
			if ck != "" {
				cleaned[ck] = v
			}
		}
		p.Env = cleaned
	}
}

func parseSubtaskUsage(metaJSON string) (tokens int64, usdCents int64) {
	if strings.TrimSpace(metaJSON) == "" {
		return 0, 0
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(metaJSON), &raw); err != nil {
		return 0, 0
	}
	inTok := asInt64(raw["tokens_in"])
	outTok := asInt64(raw["tokens_out"])
	cents := asInt64(raw["usd_cents"])
	return inTok + outTok, cents
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
		if f, err := n.Float64(); err == nil {
			return int64(f)
		}
	}
	return 0
}

func readBlobTail(blobs *store.Blobs, ref string, maxChars int) string {
	var buf bytes.Buffer
	if err := blobs.Get(ref, &buf); err != nil {
		return ""
	}
	s := strings.TrimSpace(buf.String())
	if len(s) > maxChars {
		s = "..." + s[len(s)-maxChars:]
	}
	return s
}

func cleanText(s string, maxChars int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s, _ = redact.String(s)
	if maxChars > 0 && len(s) > maxChars {
		if maxChars > 3 {
			return s[:maxChars-3] + "..."
		}
		return s[:maxChars]
	}
	return s
}

func appendUnique(list []string, items ...string) []string {
	seen := make(map[string]bool, len(list))
	for _, x := range list {
		seen[x] = true
	}
	for _, it := range items {
		if it != "" && !seen[it] {
			seen[it] = true
			list = append(list, it)
		}
	}
	return list
}

func limitStrings(in []string, max int) []string {
	if len(in) <= max {
		return in
	}
	return in[:max]
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
