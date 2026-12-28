// resume_run.go — re-enter a crashed, cancelled, or HITL-suspended run.
//
// A multi-subtask run that dies 4 subtasks into 6 has already paid for
// those 4 results; they're persisted (subtask rows + prompt/result blobs +
// DAG spec metadata). BuildResumeRunRequest recovers that state into a
// RunRequest that re-executes ONLY the unfinished subtasks while preserving
// remaining DAG dependencies, upstream dependency context, verification
// gates, and untruncated completed outcomes for synthesis — or performs
// synthesis-only recovery when every subtask completed before the crash.
//
// Zero-process HITL suspension (`SuspendOnHITL: true`) checkpoints durable
// DAG and Reflector state into `suspended_runs` and exits with
// *ErrRunSuspended instead of holding a live polling goroutine hostage.
package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/store"
)

// ErrSuspended is the sentinel error matched by ErrRunSuspended.Unwrap so
// callers can check errors.Is(err, ErrSuspended) as well as errors.As(err, &susp).
var ErrSuspended = errors.New("run suspended awaiting human approval")

// ErrHITLDeadlineExpired marks a suspended HITL request whose deadline elapsed
// without an approval or denial marker on disk.
var ErrHITLDeadlineExpired = errors.New("hitl approval deadline expired")

// ErrRunSuspended is returned when a DAG or Reflector run suspends cleanly on
// an async HITL gate instead of holding a live polling goroutine across
// crashes or sleep. Use errors.As(err, &susp) (var susp *ErrRunSuspended) to
// inspect SessionID, ActionID, Kind, and Deadline.
type ErrRunSuspended struct {
	SessionID string
	ActionID  string
	Kind      string    // "dag" | "reflector"
	Deadline  time.Time // zero when no deadline is set
	Reason    string
}

func (e *ErrRunSuspended) Error() string {
	if e == nil {
		return ErrSuspended.Error()
	}
	msg := fmt.Sprintf("run suspended (%s session=%s action=%s)", e.Kind, e.SessionID, e.ActionID)
	if !e.Deadline.IsZero() {
		msg += fmt.Sprintf(" deadline=%s", e.Deadline.UTC().Format(time.RFC3339))
	}
	if strings.TrimSpace(e.Reason) != "" {
		msg += ": " + strings.TrimSpace(e.Reason)
	}
	return msg
}

func (e *ErrRunSuspended) Unwrap() error { return ErrSuspended }

func (e *ErrRunSuspended) Is(target error) bool {
	if target == ErrSuspended {
		return true
	}
	if _, ok := target.(*ErrRunSuspended); ok {
		return true
	}
	return false
}

// DAGSuspendedState is the durable checkpoint persisted in
// suspended_runs.state_json when a DAG/Supervisor.Run suspends on async HITL.
type DAGSuspendedState struct {
	SessionID          string   `json:"session_id"`
	ActionID           string   `json:"action_id"`
	TriggerKey         string   `json:"trigger_key,omitempty"`
	SubtaskID          string   `json:"subtask_id,omitempty"`
	SubtaskSpecID      string   `json:"subtask_spec_id,omitempty"`
	Goal               string   `json:"goal"`
	WorkerName         string   `json:"worker_name"`
	PlannerName        string   `json:"planner_name,omitempty"`
	SynthName          string   `json:"synth_name,omitempty"`
	Strategy           string   `json:"strategy,omitempty"`
	ModeName           string   `json:"mode_name,omitempty"`
	Workdir            string   `json:"workdir,omitempty"`
	WorkflowPath       string   `json:"workflow_path,omitempty"`
	SkipSynthesis      bool     `json:"skip_synthesis,omitempty"`
	CompactOutputsOver int      `json:"compact_outputs_over,omitempty"`
	FailFast           bool     `json:"fail_fast,omitempty"`
	MaxParallel        int      `json:"max_parallel,omitempty"`
	MaxSubtasks        int      `json:"max_subtasks,omitempty"`
	PreApproveTools    []string `json:"pre_approve_tools,omitempty"`
	AllowedTools       []string `json:"allowed_tools,omitempty"`
	DeniedTools        []string `json:"denied_tools,omitempty"`
	HITLTriggers       []string `json:"hitl_triggers,omitempty"`
	HITLTokenThreshold int      `json:"hitl_token_threshold,omitempty"`
	HITLSeverity       string   `json:"hitl_severity,omitempty"`
	HITLStateDir       string   `json:"hitl_state_dir,omitempty"`
	MaxTokens          int64    `json:"max_tokens,omitempty"`
	PerCallMaxTokens   int64    `json:"per_call_max_tokens,omitempty"`
	MaxUSDCents        int64    `json:"max_usd_cents,omitempty"`
	ApprovedTriggers   []string `json:"approved_triggers,omitempty"`
}

// ReflectorCheckpoint persists the iteration state of a RunReflector loop so
// crashed or HITL-suspended Reflector runs can resume cleanly.
type ReflectorCheckpoint struct {
	SessionID        string          `json:"session_id"`
	Iteration        int             `json:"iteration"`
	Phase            string          `json:"phase"` // "critics" | "revise" | "iter_completed"
	Findings         *FindingsReport `json:"findings,omitempty"`
	CurrentDraft     string          `json:"current_draft,omitempty"`
	HistoryRefs      []string        `json:"history_refs,omitempty"`
	Ord              int             `json:"ord,omitempty"`
	ActionID         string          `json:"action_id,omitempty"`
	TriggerKey       string          `json:"trigger_key,omitempty"`
	ApprovedTriggers []string        `json:"approved_triggers,omitempty"`

	// Request configuration needed to resume without callers re-specifying it.
	Goal               string        `json:"goal,omitempty"`
	InputSummary       string        `json:"input_summary,omitempty"`
	Critics            []CriticSpec  `json:"critics,omitempty"`
	Tools              []ToolSpec    `json:"tools,omitempty"`
	Reviser            *ReviserSpec  `json:"reviser,omitempty"`
	MaxIterations      int           `json:"max_iterations,omitempty"`
	StopWhen           StopCondition `json:"stop_when,omitempty"`
	ToolsOnly          bool          `json:"tools_only,omitempty"`
	DefaultWorker      string        `json:"default_worker,omitempty"`
	MaxParallel        int           `json:"max_parallel,omitempty"`
	Workdir            string        `json:"workdir,omitempty"`
	ContextDir         string        `json:"context_dir,omitempty"`
	WorkflowPath       string        `json:"workflow_path,omitempty"`
	ModeName           string        `json:"mode_name,omitempty"`
	Vibe               string        `json:"vibe,omitempty"`
	PreApproveTools    []string      `json:"pre_approve_tools,omitempty"`
	AllowedTools       []string      `json:"allowed_tools,omitempty"`
	DeniedTools        []string      `json:"denied_tools,omitempty"`
	HITLTriggers       []string      `json:"hitl_triggers,omitempty"`
	HITLTokenThreshold int           `json:"hitl_token_threshold,omitempty"`
	HITLSeverity       string        `json:"hitl_severity,omitempty"`
	HITLStateDir       string        `json:"hitl_state_dir,omitempty"`
	MaxTokens          int64         `json:"max_tokens,omitempty"`
	PerCallMaxTokens   int64         `json:"per_call_max_tokens,omitempty"`
	MaxUSDCents        int64         `json:"max_usd_cents,omitempty"`
}

// ResumeRunInfo summarizes what BuildResumeRunRequest recovered, so the
// CLI or web server can report recovery details before dispatch.
type ResumeRunInfo struct {
	PriorSessionID      string
	PriorStatus         string
	Kind                string // "fanout" | "dag" | "synthesis" | "reflector"
	Completed           int    // outcomes recovered, will not re-run
	Rerun               int    // subtasks that will execute again
	SynthesisOnly       bool   // true when all subtasks completed and only final synthesis remains
	SuspendedActionID   string
	ReflectorCheckpoint *ReflectorCheckpoint
}

type persistedSubtaskMeta struct {
	ResultRef    string   `json:"result_ref"`
	Needs        []string `json:"needs"`
	FilesTouched []string `json:"files_touched"`
	Gate         *Gate    `json:"gate"`
	Isolation    string   `json:"isolation"`
	TimeoutNS    int64    `json:"timeout_ns"`
}

func parsePersistedSubtaskMeta(raw string) persistedSubtaskMeta {
	var m persistedSubtaskMeta
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &m)
	}
	return m
}

func isReflectorSessionMeta(metaJSON string) bool {
	if strings.TrimSpace(metaJSON) == "" {
		return false
	}
	var m struct {
		Strategy string `json:"strategy"`
	}
	return json.Unmarshal([]byte(metaJSON), &m) == nil && m.Strategy == "reflector"
}

// BuildResumeRunRequest reads the prior session's plan back out of the
// store and splits it: completed subtasks become PriorOutcomes (reading full
// untruncated result_ref blobs when available), and unfinished subtasks
// become PreSetSubtasks with intact DAG dependencies and verification gates.
// When all subtasks already completed (e.g., crash during final synthesis),
// returns a synthesis-only RunRequest (SynthesisOnly=true) instead of failing.
func BuildResumeRunRequest(st *store.Store, blobs *store.Blobs, sessionID string) (RunRequest, ResumeRunInfo, error) {
	var info ResumeRunInfo
	sess, err := st.GetSession(sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RunRequest{}, info, fmt.Errorf("session not found: %s", sessionID)
		}
		return RunRequest{}, info, err
	}
	if sess.Status == "completed" {
		return RunRequest{}, info, fmt.Errorf(
			"session %s already completed — use `uta resume %s -g \"...\"` for a follow-up turn",
			sessionID, sessionID)
	}

	info.PriorSessionID = sessionID
	info.PriorStatus = sess.Status

	// Check if this session has a durable suspended_runs checkpoint.
	var (
		suspRow  store.SuspendedRun
		hasSusp  bool
		dagState *DAGSuspendedState
	)
	if sr, serr := st.GetSuspendedRun(sessionID); serr == nil {
		suspRow = sr
		hasSusp = true
		info.SuspendedActionID = sr.ActionID
		info.Kind = sr.Kind
	}

	// Reflector sessions resume via BuildResumeReflectorRequest / ResumeReflector.
	if (hasSusp && suspRow.Kind == "reflector") || isReflectorSessionMeta(sess.MetaJSON) {
		info.Kind = "reflector"
		if _, cp, rerr := BuildResumeReflectorRequest(st, blobs, sessionID); rerr == nil {
			info.ReflectorCheckpoint = cp
		}
		return RunRequest{}, info, fmt.Errorf(
			"session %s is a reflector session — resume it with ResumeReflector",
			sessionID)
	}

	if hasSusp && suspRow.Kind == "dag" && strings.TrimSpace(suspRow.StateJSON) != "" {
		var ds DAGSuspendedState
		if json.Unmarshal([]byte(suspRow.StateJSON), &ds) == nil {
			dagState = &ds
		}
	}

	subs, err := st.SubtaskListBySession(sessionID, 0, 0)
	if err != nil {
		return RunRequest{}, info, fmt.Errorf("read subtasks: %w", err)
	}
	if len(subs) == 0 {
		return RunRequest{}, info, fmt.Errorf(
			"session %s has no recorded subtasks (it died before planning finished) — re-run the goal with `uta run`",
			sessionID)
	}

	completedIDs := map[string]bool{}
	wasDAG := false
	metas := make([]persistedSubtaskMeta, len(subs))
	for i, sub := range subs {
		metas[i] = parsePersistedSubtaskMeta(sub.MetaJSON)
		if len(metas[i].Needs) > 0 || metas[i].Gate != nil {
			wasDAG = true
		}
		specID := sub.SpecID
		if specID == "" {
			specID = sub.ID
		}
		switch sub.Status {
		case "completed", "ok", "done":
			completedIDs[specID] = true
		}
	}

	var prior []SubtaskOutcome
	var rerun []SubtaskSpec
	rerunSet := map[string]bool{}

	for i, sub := range subs {
		specID := sub.SpecID
		if specID == "" {
			specID = sub.ID
		}
		m := metas[i]
		switch sub.Status {
		case "completed", "ok", "done":
			resText := sub.ResultText
			if m.ResultRef != "" && blobs != nil {
				if full, berr := readPromptBlob(blobs, m.ResultRef); berr == nil && full != "" {
					resText = full
				}
			}
			prior = append(prior, SubtaskOutcome{
				ID:     specID,
				Title:  sub.Title,
				Worker: sub.Worker,
				Result: resText,
			})
			info.Completed++
		default:
			prompt, perr := readPromptBlob(blobs, sub.PromptRef)
			if perr != nil {
				return RunRequest{}, info, fmt.Errorf(
					"cannot resume session %s: prompt blob missing for unfinished subtask %q (%s, ref=%q): %w",
					sessionID, specID, sub.Title, sub.PromptRef, perr)
			}
			if strings.TrimSpace(prompt) == "" {
				return RunRequest{}, info, fmt.Errorf(
					"cannot resume session %s: prompt blob is empty for unfinished subtask %q (%s, ref=%q)",
					sessionID, specID, sub.Title, sub.PromptRef)
			}
			spec := SubtaskSpec{
				ID:           specID,
				Title:        sub.Title,
				Prompt:       prompt,
				Worker:       sub.Worker,
				FilesTouched: m.FilesTouched,
				Gate:         m.Gate,
				Isolation:    m.Isolation,
				Needs:        m.Needs,
			}
			if m.TimeoutNS > 0 {
				spec.Timeout = time.Duration(m.TimeoutNS)
			}
			rerunSet[specID] = true
			rerun = append(rerun, spec)
			info.Rerun++
		}
	}

	// All subtasks completed before crash (e.g., failure during final synthesis):
	// resume synthesis-only using the recovered completed outcomes.
	if info.Rerun == 0 {
		info.SynthesisOnly = true
		info.Kind = "synthesis"
		req := RunRequest{
			Goal:               sess.Goal,
			WorkerName:         sess.Worker,
			PlannerName:        sess.Planner,
			ModeName:           sess.ModeName,
			PriorOutcomes:      prior,
			ResumedFromSession: sessionID,
			SynthesisOnly:      true,
		}
		applyDAGSuspendedState(&req, dagState)
		return req, info, nil
	}

	// Partition each re-run subtask's dependencies: completed dependencies go
	// into PriorNeeds (so runDAG injects their PriorOutcomes upstream summary
	// without failing validateDAG), while still-unrun dependencies remain in Needs.
	for i := range rerun {
		if len(rerun[i].Needs) == 0 {
			continue
		}
		var activeNeeds, priorNeeds []string
		for _, dep := range rerun[i].Needs {
			switch {
			case rerunSet[dep]:
				activeNeeds = append(activeNeeds, dep)
			case completedIDs[dep]:
				priorNeeds = append(priorNeeds, dep)
			default:
				return RunRequest{}, info, fmt.Errorf(
					"cannot resume session %s: unfinished subtask %q depends on missing upstream subtask %q",
					sessionID, rerun[i].ID, dep)
			}
		}
		rerun[i].Needs = activeNeeds
		rerun[i].PriorNeeds = priorNeeds
	}

	strategy := ""
	if wasDAG {
		strategy = "dag"
	}
	if info.Kind == "" {
		if wasDAG {
			info.Kind = "dag"
		} else {
			info.Kind = "fanout"
		}
	}

	req := RunRequest{
		Goal:               sess.Goal,
		WorkerName:         sess.Worker,
		PlannerName:        sess.Planner,
		ModeName:           sess.ModeName,
		Strategy:           strategy,
		PreSetSubtasks:     rerun,
		PriorOutcomes:      prior,
		ResumedFromSession: sessionID,
	}
	applyDAGSuspendedState(&req, dagState)
	return req, info, nil
}

func applyDAGSuspendedState(req *RunRequest, ds *DAGSuspendedState) {
	if req == nil || ds == nil {
		return
	}
	if req.Goal == "" {
		req.Goal = ds.Goal
	}
	if req.WorkerName == "" {
		req.WorkerName = ds.WorkerName
	}
	if req.PlannerName == "" {
		req.PlannerName = ds.PlannerName
	}
	if req.SynthName == "" {
		req.SynthName = ds.SynthName
	}
	if req.Strategy == "" && ds.Strategy != "" {
		req.Strategy = ds.Strategy
	}
	if req.ModeName == "" {
		req.ModeName = ds.ModeName
	}
	if req.Workdir == "" {
		req.Workdir = ds.Workdir
	}
	if req.WorkflowPath == "" {
		req.WorkflowPath = ds.WorkflowPath
	}
	if ds.SkipSynthesis {
		req.SkipSynthesis = true
	}
	if req.CompactOutputsOver == 0 {
		req.CompactOutputsOver = ds.CompactOutputsOver
	}
	if ds.FailFast {
		req.FailFast = true
	}
	if req.MaxParallel == 0 {
		req.MaxParallel = ds.MaxParallel
	}
	if req.MaxSubtasks == 0 {
		req.MaxSubtasks = ds.MaxSubtasks
	}
	if len(req.PreApproveTools) == 0 && len(ds.PreApproveTools) > 0 {
		req.PreApproveTools = append([]string(nil), ds.PreApproveTools...)
	}
	if len(req.AllowedTools) == 0 && len(ds.AllowedTools) > 0 {
		req.AllowedTools = append([]string(nil), ds.AllowedTools...)
	}
	if len(req.DeniedTools) == 0 && len(ds.DeniedTools) > 0 {
		req.DeniedTools = append([]string(nil), ds.DeniedTools...)
	}
	if len(req.HITLTriggers) == 0 && len(ds.HITLTriggers) > 0 {
		req.HITLTriggers = append([]string(nil), ds.HITLTriggers...)
	}
	if req.HITLTokenThreshold == 0 {
		req.HITLTokenThreshold = ds.HITLTokenThreshold
	}
	if req.HITLSeverity == "" {
		req.HITLSeverity = ds.HITLSeverity
	}
	if req.HITLStateDir == "" {
		req.HITLStateDir = ds.HITLStateDir
	}
	if req.MaxTokens == 0 {
		req.MaxTokens = ds.MaxTokens
	}
	if req.PerCallMaxTokens == 0 {
		req.PerCallMaxTokens = ds.PerCallMaxTokens
	}
	if req.MaxUSDCents == 0 {
		req.MaxUSDCents = ds.MaxUSDCents
	}
	req.SuspendOnHITL = true
	if len(ds.ApprovedTriggers) > 0 {
		req.ApprovedTriggers = append(append([]string(nil), req.ApprovedTriggers...), ds.ApprovedTriggers...)
	}
}

// BuildResumeReflectorRequest recovers a persisted ReflectorCheckpoint and its
// ReflectorRequest from suspended_runs or the session's persisted reflector
// state blob.
func BuildResumeReflectorRequest(st *store.Store, blobs *store.Blobs, sessionID string) (ReflectorRequest, *ReflectorCheckpoint, error) {
	sess, err := st.GetSession(sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ReflectorRequest{}, nil, fmt.Errorf("session not found: %s", sessionID)
		}
		return ReflectorRequest{}, nil, err
	}
	if sess.Status == "completed" {
		return ReflectorRequest{}, nil, fmt.Errorf("reflector session %s already completed", sessionID)
	}

	var (
		cp      ReflectorCheckpoint
		loaded  bool
		hasSusp bool
	)
	if sr, serr := st.GetSuspendedRun(sessionID); serr == nil && sr.Kind == "reflector" {
		hasSusp = true
		if err := json.Unmarshal([]byte(sr.StateJSON), &cp); err != nil {
			return ReflectorRequest{}, nil, fmt.Errorf("decode suspended reflector state for %s: %w", sessionID, err)
		}
		if cp.ActionID == "" {
			cp.ActionID = sr.ActionID
		}
		loaded = true
	}

	if !loaded && strings.TrimSpace(sess.MetaJSON) != "" {
		var meta struct {
			ReflectorStateRef string               `json:"reflector_state_ref"`
			ReflectorState    *ReflectorCheckpoint `json:"reflector_state"`
		}
		if json.Unmarshal([]byte(sess.MetaJSON), &meta) == nil {
			if meta.ReflectorState != nil {
				cp = *meta.ReflectorState
				loaded = true
			} else if meta.ReflectorStateRef != "" && blobs != nil {
				raw, berr := readPromptBlob(blobs, meta.ReflectorStateRef)
				if berr != nil {
					return ReflectorRequest{}, nil, fmt.Errorf("read reflector checkpoint blob %q: %w", meta.ReflectorStateRef, berr)
				}
				if err := json.Unmarshal([]byte(raw), &cp); err != nil {
					return ReflectorRequest{}, nil, fmt.Errorf("decode reflector checkpoint blob: %w", err)
				}
				loaded = true
			}
		}
	}

	if !loaded {
		return ReflectorRequest{}, nil, fmt.Errorf("session %s has no persisted reflector state to resume", sessionID)
	}
	if cp.SessionID == "" {
		cp.SessionID = sessionID
	}

	req := ReflectorRequest{
		Goal:               firstNonEmpty(cp.Goal, sess.Goal),
		InputSummary:       cp.InputSummary,
		Critics:            append([]CriticSpec(nil), cp.Critics...),
		Tools:              append([]ToolSpec(nil), cp.Tools...),
		Reviser:            cp.Reviser,
		MaxIterations:      cp.MaxIterations,
		StopWhen:           cp.StopWhen,
		ToolsOnly:          cp.ToolsOnly,
		DefaultWorker:      firstNonEmpty(cp.DefaultWorker, sess.Worker),
		MaxParallel:        cp.MaxParallel,
		PreApproveTools:    append([]string(nil), cp.PreApproveTools...),
		Workdir:            cp.Workdir,
		ContextDir:         cp.ContextDir,
		WorkflowPath:       firstNonEmpty(cp.WorkflowPath, sess.WorkflowPath),
		ModeName:           firstNonEmpty(cp.ModeName, sess.ModeName),
		Vibe:               cp.Vibe,
		AllowedTools:       append([]string(nil), cp.AllowedTools...),
		DeniedTools:        append([]string(nil), cp.DeniedTools...),
		HITLTriggers:       append([]string(nil), cp.HITLTriggers...),
		HITLTokenThreshold: cp.HITLTokenThreshold,
		HITLSeverity:       cp.HITLSeverity,
		HITLStateDir:       cp.HITLStateDir,
		SuspendOnHITL:      hasSusp,
		MaxTokens:          cp.MaxTokens,
		PerCallMaxTokens:   cp.PerCallMaxTokens,
		MaxUSDCents:        cp.MaxUSDCents,
		ApprovedTriggers:   append([]string(nil), cp.ApprovedTriggers...),
		ResumeFromSession:  sessionID,
	}
	return req, &cp, nil
}

// ResumeDAG loads a crashed or HITL-suspended DAG/fanout/synthesis session and
// resumes it cleanly, applying optional runtime overrides (such as HITL,
// ToolGate, Env, or timeouts).
func (s *Supervisor) ResumeDAG(ctx context.Context, sessionID string, override *RunRequest) (RunResult, error) {
	req, _, err := BuildResumeRunRequest(s.deps.Store, s.deps.Blobs, sessionID)
	if err != nil {
		return RunResult{}, err
	}
	if override != nil {
		if override.WorkerName != "" {
			req.WorkerName = override.WorkerName
		}
		if override.PlannerName != "" {
			req.PlannerName = override.PlannerName
		}
		if override.SynthName != "" {
			req.SynthName = override.SynthName
		}
		if override.Workdir != "" {
			req.Workdir = override.Workdir
		}
		if len(override.Env) > 0 {
			req.Env = append([]string(nil), override.Env...)
		}
		if override.SubtaskTimeout > 0 {
			req.SubtaskTimeout = override.SubtaskTimeout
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
		if override.GateGuard != nil {
			req.GateGuard = override.GateGuard
		}
		if override.NodeCacheTTL > 0 {
			req.NodeCacheTTL = override.NodeCacheTTL
		}
		if override.SkipSynthesis {
			req.SkipSynthesis = true
		}
		if len(override.ApprovedTriggers) > 0 {
			req.ApprovedTriggers = append(req.ApprovedTriggers, override.ApprovedTriggers...)
		}
	}
	return s.Run(ctx, req)
}

type suspendedDecisionKind int

const (
	suspendedDecisionNone suspendedDecisionKind = iota
	suspendedDecisionApproved
	suspendedDecisionDenied
	suspendedDecisionExpired
	suspendedDecisionPending
)

type suspendedDecision struct {
	kind       suspendedDecisionKind
	row        store.SuspendedRun
	option     string
	reason     string
	triggerKey string
}

// resolveSuspendedHITLDecision inspects suspended_runs and the on-disk HITL
// approval/denial markers for priorSessionID. When a decision is present (or
// expired), it consumes the markers and deletes the suspended_runs row.
func resolveSuspendedHITLDecision(st *store.Store, stateDir, priorSessionID string) (suspendedDecision, error) {
	if st == nil || strings.TrimSpace(priorSessionID) == "" {
		return suspendedDecision{kind: suspendedDecisionNone}, nil
	}
	sr, err := st.GetSuspendedRun(priorSessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return suspendedDecision{kind: suspendedDecisionNone}, nil
		}
		return suspendedDecision{}, err
	}

	// Extract stateDir and triggerKey fallback from stored state_json.
	var meta struct {
		HITLStateDir string `json:"hitl_state_dir"`
		TriggerKey   string `json:"trigger_key"`
	}
	_ = json.Unmarshal([]byte(sr.StateJSON), &meta)
	if strings.TrimSpace(stateDir) == "" {
		stateDir = meta.HITLStateDir
	}

	dec := suspendedDecision{
		row:        sr,
		triggerKey: meta.TriggerKey,
	}
	if strings.TrimSpace(stateDir) != "" {
		dir := hitl.SessionDir(stateDir, priorSessionID)
		if b, rerr := os.ReadFile(hitl.ApprovedPath(dir, sr.ActionID)); rerr == nil {
			hitl.ConsumeMarkers(dir, sr.ActionID)
			_ = st.DeleteSuspendedRun(priorSessionID)
			dec.kind = suspendedDecisionApproved
			dec.option = strings.TrimSpace(string(b))
			return dec, nil
		}
		if b, rerr := os.ReadFile(hitl.DeniedPath(dir, sr.ActionID)); rerr == nil {
			reason := strings.TrimSpace(string(b))
			if reason == "" {
				reason = "denied via file-drop"
			}
			hitl.ConsumeMarkers(dir, sr.ActionID)
			_ = st.DeleteSuspendedRun(priorSessionID)
			dec.kind = suspendedDecisionDenied
			dec.reason = reason
			return dec, nil
		}
	}

	if sr.DeadlineAt != nil && !sr.DeadlineAt.IsZero() && time.Now().UTC().After(*sr.DeadlineAt) {
		if strings.TrimSpace(stateDir) != "" {
			hitl.ConsumeMarkers(hitl.SessionDir(stateDir, priorSessionID), sr.ActionID)
		}
		_ = st.DeleteSuspendedRun(priorSessionID)
		dec.kind = suspendedDecisionExpired
		dec.reason = "unanswered past deadline " + sr.DeadlineAt.UTC().Format(time.RFC3339)
		return dec, nil
	}

	dec.kind = suspendedDecisionPending
	return dec, nil
}

// ComputeNodeCacheKey returns the deterministic SHA-256 hex digest over
// (prompt, git_head_or_tree, worker, gate) for content-addressed DAG node caching.
func ComputeNodeCacheKey(ctx context.Context, workdir, prompt, worker string, gate *Gate) string {
	tree := workdirTreeFingerprint(ctx, workdir)
	var gateKey struct {
		Cmd           string        `json:"cmd,omitempty"`
		Args          []string      `json:"args,omitempty"`
		Timeout       time.Duration `json:"timeout,omitempty"`
		RetryProducer bool          `json:"retry_producer,omitempty"`
		MaxRetries    int           `json:"max_retries,omitempty"`
	}
	if gate != nil {
		gateKey.Cmd = gate.Cmd
		gateKey.Args = gate.Args
		gateKey.Timeout = gate.Timeout
		gateKey.RetryProducer = gate.RetryProducer
		gateKey.MaxRetries = gate.MaxRetries
	}
	payload, _ := json.Marshal(struct {
		Prompt string `json:"prompt"`
		Tree   string `json:"tree"`
		Worker string `json:"worker"`
		Gate   any    `json:"gate,omitempty"`
	}{
		Prompt: prompt,
		Tree:   tree,
		Worker: worker,
		Gate:   gateKey,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func workdirTreeFingerprint(ctx context.Context, workdir string) string {
	wd := strings.TrimSpace(workdir)
	if wd == "" {
		return ""
	}
	gctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	headOut, err := runGitQuick(gctx, wd, "rev-parse", "HEAD")
	if err != nil {
		return "nogit:" + filepath.Clean(wd)
	}
	statusOut, serr := runGitQuick(gctx, wd, "status", "--porcelain")
	if serr != nil || strings.TrimSpace(statusOut) == "" {
		return "git:" + headOut
	}
	// Working tree is dirty: include diff against HEAD + untracked file digests
	// so any local modification invalidates cached node outputs immediately.
	h := sha256.New()
	_, _ = io.WriteString(h, "git:"+headOut+"\x00")
	_, _ = io.WriteString(h, statusOut+"\x00")
	if diffOut, derr := runGitQuick(gctx, wd, "diff", "HEAD"); derr == nil {
		_, _ = io.WriteString(h, diffOut+"\x00")
	}
	lines := strings.Split(statusOut, "\n")
	sort.Strings(lines)
	for _, line := range lines {
		if strings.HasPrefix(line, "?? ") {
			rel := strings.TrimSpace(strings.TrimPrefix(line, "?? "))
			if rel == "" || strings.HasPrefix(rel, ".uta/") {
				continue
			}
			full := filepath.Join(wd, filepath.FromSlash(rel))
			if f, ferr := os.Open(full); ferr == nil {
				_, _ = io.WriteString(h, rel+"\x00")
				_, _ = io.Copy(h, io.LimitReader(f, 1<<20))
				_ = f.Close()
			}
		}
	}
	return "git-dirty:" + headOut + ":" + hex.EncodeToString(h.Sum(nil))
}

func runGitQuick(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// readPromptBlob loads a blob's text by ref. Empty ref or nil blob store is
// returned as an error so callers fail closed on missing prompt blobs.
func readPromptBlob(blobs *store.Blobs, ref string) (string, error) {
	if blobs == nil {
		return "", errors.New("blob store is nil")
	}
	if strings.TrimSpace(ref) == "" {
		return "", errors.New("empty prompt ref")
	}
	var buf bytes.Buffer
	if err := blobs.Get(ref, &buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}
