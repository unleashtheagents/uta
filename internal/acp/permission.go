package acp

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

	"github.com/unleashtheagents/uta/internal/acp/proto"
	"github.com/unleashtheagents/uta/internal/engine/capability"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
)

func defaultPermissionOptions() []proto.PermissionOption {
	return []proto.PermissionOption{
		{OptionID: proto.OptionAllowOnce, Name: "Allow once", Kind: proto.OptionAllowOnce},
		{OptionID: proto.OptionAllowAlways, Name: "Allow always", Kind: proto.OptionAllowAlways},
		{OptionID: proto.OptionRejectOnce, Name: "Reject", Kind: proto.OptionRejectOnce},
	}
}

func toolKindFor(tool string) string {
	switch tool {
	case "read_file", "list_dir", "Read":
		return "read"
	case "write_file", "edit_file", "Write", "Edit":
		return "edit"
	case "run_command", "Bash":
		return "execute"
	case "search_files", "glob", "tavily_search", "tavily_extract", "Grep", "Glob":
		return "search"
	default:
		return "other"
	}
}

func selectedOptionID(res proto.PermissionResult) (string, bool) {
	if strings.EqualFold(res.Outcome.Outcome, "cancelled") {
		return "", false
	}
	if res.Outcome.OptionID != "" {
		return res.Outcome.OptionID, true
	}
	if res.OptionID != "" {
		return res.OptionID, true
	}
	return "", false
}

// ToolGate implements provider.ToolGate by enforcing MissionProfile capability
// rules (AllowedTools / DeniedTools), evaluating .uta/permissions.yaml rules,
// and forwarding "ask" prompts over ACP session/request_permission.
type ToolGate struct {
	server       *Server
	sess         *acpSession
	acpSessionID string
	workdir      string
	home         string
	store        *store.Store
	blobs        *store.Blobs
	timeout      time.Duration
	preApprove   map[string]bool

	mu           sync.Mutex
	policy       *policy.Policy
	capGate      *capability.Gate
	sessionAllow map[string]bool
}

// SetCapabilityRules configures MissionProfile AllowedTools / DeniedTools
// enforced synchronously before policy allow, pre-approve, session allow, or
// IDE permission prompts.
func (g *ToolGate) SetCapabilityRules(allowed, denied []string) *ToolGate {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(allowed) == 0 && len(denied) == 0 {
		g.capGate = nil
		return g
	}
	g.capGate = capability.NewGate(allowed, denied)
	return g
}

// newSessionToolGate builds a turn ToolGate AFTER engine.ApplyProfile /
// engine.ApplyProfileToResume so filtered PreApproveTools plus profile
// AllowedTools / DeniedTools are enforced synchronously before execution.
func newSessionToolGate(
	s *Server,
	sess *acpSession,
	acpSessionID, workdir string,
	preApprove, allowedTools, deniedTools []string,
) (*ToolGate, error) {
	if strings.TrimSpace(workdir) == "" {
		if cwd, err := os.Getwd(); err == nil {
			workdir = cwd
		}
	}
	pol, err := policy.LoadMerged(s.deps.GlobalHome, workdir)
	if err != nil {
		return nil, err
	}
	pre := make(map[string]bool, len(preApprove))
	for _, t := range preApprove {
		if t = strings.TrimSpace(t); t != "" {
			pre[t] = true
		}
	}
	timeout := s.deps.PermissionTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	tg := &ToolGate{
		server:       s,
		sess:         sess,
		acpSessionID: acpSessionID,
		workdir:      workdir,
		home:         s.deps.GlobalHome,
		store:        s.deps.Store,
		blobs:        s.deps.Blobs,
		timeout:      timeout,
		preApprove:   pre,
		policy:       pol,
		sessionAllow: map[string]bool{},
	}
	tg.SetCapabilityRules(allowedTools, deniedTools)
	return tg, nil
}

func (g *ToolGate) isPreApproved(tool string) bool {
	return g.preApprove["*"] || g.preApprove["all"] || g.preApprove[tool]
}

func (g *ToolGate) hasSessionAllow(tool, pattern string) bool {
	if g.sess != nil && g.sess.hasSessionAllow(tool, pattern) {
		return true
	}
	g.mu.Lock()
	ok := g.sessionAllow[tool] || g.sessionAllow[pattern]
	g.mu.Unlock()
	return ok
}

func (g *ToolGate) recordSessionAllow(pattern string) {
	if g.sess != nil {
		g.sess.recordSessionAllow(pattern)
	}
	g.mu.Lock()
	g.sessionAllow[pattern] = true
	g.mu.Unlock()
}

// Check implements provider.ToolGate.
func (g *ToolGate) Check(ctx context.Context, req provider.ToolRequest) (provider.ToolDecision, error) {
	decision := g.decide(ctx, req)
	if !decision.Allow {
		return decision, nil
	}
	g.mu.Lock()
	pol := g.policy
	g.mu.Unlock()
	if block, _ := pol.RunPreHooks(ctx, g.hookEnv(req, "", false)); block != nil {
		reason := strings.TrimSpace(block.Output)
		if reason == "" {
			reason = "blocked by pre_tool hook " + block.Hook.Run
		}
		return provider.ToolDecision{Allow: false, Reason: reason, Source: "hook"}, nil
	}
	if !req.Isolated && (req.Tool == "write_file" || req.Tool == "edit_file") {
		_ = g.checkpoint(req)
	}
	return decision, nil
}

func (g *ToolGate) decide(ctx context.Context, req provider.ToolRequest) provider.ToolDecision {
	args := json.RawMessage(req.Arguments)
	if !json.Valid(args) {
		args = json.RawMessage("{}")
	}
	g.mu.Lock()
	capGate := g.capGate
	pol := g.policy
	g.mu.Unlock()

	if capGate != nil && !capGate.Empty() {
		if dec, matched := capGate.Inspect(req.Tool, args); dec == capability.Deny {
			if matched != "" {
				return provider.ToolDecision{Allow: false, Reason: "matches profile denied_tools rule " + matched, Source: "profile"}
			}
			return provider.ToolDecision{Allow: false, Reason: "tool call not permitted by profile allowed_tools", Source: "profile"}
		}
	}

	verdict, rule := pol.Decide(req.Tool, args)
	switch verdict {
	case policy.Deny:
		return provider.ToolDecision{Allow: false, Reason: "matches deny rule " + rule, Source: "policy"}
	case policy.Allow:
		if rule == "default" {
			return provider.ToolDecision{Allow: true, Reason: "read-only tool", Source: "default"}
		}
		return provider.ToolDecision{Allow: true, Reason: "allow rule " + rule, Source: "policy"}
	}

	if g.isPreApproved(req.Tool) {
		return provider.ToolDecision{Allow: true, Reason: "--pre-approve", Source: "pre-approve"}
	}
	pattern := policy.AlwaysPattern(req.Tool, req.Summary)
	if g.hasSessionAllow(req.Tool, pattern) {
		return provider.ToolDecision{Allow: true, Reason: "approved earlier in session", Source: "prompt"}
	}

	title := req.Tool
	if strings.TrimSpace(req.Summary) != "" {
		title = req.Tool + ": " + strings.TrimSpace(req.Summary)
	}
	var rawInput any
	_ = json.Unmarshal(args, &rawInput)

	pctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	res, err := g.server.RequestPermission(pctx, proto.PermissionParams{
		SessionID: g.acpSessionID,
		ToolCall: proto.PermissionToolCall{
			ToolCallID: "perm-" + uuid.NewString(),
			Title:      title,
			Kind:       toolKindFor(req.Tool),
			Status:     "pending",
			RawInput:   rawInput,
		},
		Options: defaultPermissionOptions(),
	})
	if err != nil {
		if ctx.Err() != nil {
			return provider.ToolDecision{Allow: false, Reason: "cancelled", Source: "prompt"}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return provider.ToolDecision{Allow: false, Reason: "permission request timed out", Source: "prompt"}
		}
		return provider.ToolDecision{Allow: false, Reason: "permission error: " + err.Error(), Source: "prompt"}
	}

	optID, ok := selectedOptionID(res)
	if !ok {
		return provider.ToolDecision{Allow: false, Reason: "permission request cancelled", Source: "prompt"}
	}
	switch optID {
	case proto.OptionAllowOnce:
		return provider.ToolDecision{Allow: true, Reason: "approved once via ACP", Source: "prompt"}
	case proto.OptionAllowAlways:
		g.recordSessionAllow(pattern)
		g.mu.Lock()
		target := g.rulesFile()
		if err := policy.AddRule(target, policy.Allow, pattern); err == nil {
			if merged, lerr := policy.LoadMerged(g.home, g.workdir); lerr == nil {
				g.policy = merged
			}
		}
		g.mu.Unlock()
		return provider.ToolDecision{Allow: true, Reason: "approved always via ACP", Source: "prompt"}
	default:
		return provider.ToolDecision{Allow: false, Reason: "rejected by user in editor", Source: "prompt"}
	}
}

func (g *ToolGate) rulesFile() string {
	if st, err := os.Stat(filepath.Join(g.workdir, ".uta")); err == nil && st.IsDir() {
		return policy.ProjectFile(g.workdir)
	}
	if strings.TrimSpace(g.home) != "" {
		return policy.GlobalFile(g.home)
	}
	return policy.ProjectFile(g.workdir)
}

// After implements provider.ToolGate.
func (g *ToolGate) After(ctx context.Context, req provider.ToolRequest, output string, isErr bool) string {
	g.mu.Lock()
	pol := g.policy
	g.mu.Unlock()
	feedback, _ := pol.RunPostHooks(ctx, g.hookEnv(req, output, isErr))
	var parts []string
	for _, f := range feedback {
		if strings.TrimSpace(f.Output) != "" {
			parts = append(parts, "[hook feedback] "+strings.TrimSpace(f.Output))
		}
	}
	return strings.Join(parts, "\n")
}

func (g *ToolGate) hookEnv(req provider.ToolRequest, output string, isErr bool) policy.HookEnv {
	workdir := g.workdir
	if req.Isolated && req.Workdir != "" {
		workdir = req.Workdir
	}
	return policy.HookEnv{
		Tool:    req.Tool,
		Args:    req.Arguments,
		Summary: req.Summary,
		Session: req.SessionID,
		Workdir: workdir,
		Output:  output,
		IsErr:   isErr,
	}
}

func (g *ToolGate) checkpoint(req provider.ToolRequest) error {
	sessionID := req.SessionID
	if sessionID == "" {
		sessionID = g.acpSessionID
	}
	if g.store == nil || g.blobs == nil || sessionID == "" {
		return nil
	}
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(req.Arguments), &args); err != nil || strings.TrimSpace(args.Path) == "" {
		return nil
	}
	rel := filepath.Clean(args.Path)
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") {
		return nil
	}
	cp := store.FileCheckpoint{
		SessionID: sessionID,
		SubtaskID: req.SubtaskID,
		Tool:      req.Tool,
		Path:      filepath.ToSlash(rel),
		Workdir:   g.workdir,
	}
	data, err := os.ReadFile(filepath.Join(g.workdir, rel))
	switch {
	case err == nil:
		ref, perr := g.blobs.Put(data, "checkpoint")
		if perr != nil {
			return perr
		}
		cp.Existed = true
		cp.BeforeRef = ref
	case os.IsNotExist(err):
		cp.Existed = false
	default:
		return err
	}
	_, err = g.store.InsertFileCheckpoint(cp)
	return err
}

// HITLApprover implements hitl.Approver by dispatching session/request_permission
// to the IDE client.
type HITLApprover struct {
	server       *Server
	acpSessionID string
	timeout      time.Duration
}

func newSessionHITLApprover(s *Server, acpSessionID string) *HITLApprover {
	timeout := s.deps.PermissionTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	return &HITLApprover{
		server:       s,
		acpSessionID: acpSessionID,
		timeout:      timeout,
	}
}

// Request implements hitl.Approver.
func (a *HITLApprover) Request(ctx context.Context, r hitl.Request) (hitl.Decision, error) {
	actionID := uuid.NewString()
	title := strings.TrimSpace(r.PromptText)
	if title == "" {
		title = fmt.Sprintf("Approve %s (%s)", r.Action, r.Severity)
	}

	var opts []proto.PermissionOption
	if len(r.Options) > 0 {
		opts = make([]proto.PermissionOption, 0, len(r.Options)+1)
		for _, opt := range r.Options {
			opts = append(opts, proto.PermissionOption{
				OptionID: "choice:" + opt,
				Name:     opt,
				Kind:     proto.OptionAllowOnce,
			})
		}
		opts = append(opts, proto.PermissionOption{
			OptionID: proto.OptionRejectOnce,
			Name:     "Reject",
			Kind:     proto.OptionRejectOnce,
		})
	} else {
		opts = defaultPermissionOptions()
	}

	pctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	res, err := a.server.RequestPermission(pctx, proto.PermissionParams{
		SessionID: a.acpSessionID,
		ToolCall: proto.PermissionToolCall{
			ToolCallID: "hitl-" + actionID,
			Title:      title,
			Kind:       "other",
			Status:     "pending",
			RawInput:   r.Detail,
		},
		Options: opts,
	})
	if err != nil {
		if ctx.Err() != nil {
			return hitl.Decision{Approver: "acp", ActionID: actionID, Reason: "cancelled"}, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return hitl.Decision{Approver: "acp", ActionID: actionID, Reason: "permission request timed out"}, nil
		}
		return hitl.Decision{Approver: "acp", ActionID: actionID, Reason: err.Error()}, nil
	}

	optID, ok := selectedOptionID(res)
	if !ok {
		return hitl.Decision{Approver: "acp", ActionID: actionID, Reason: "cancelled in editor"}, nil
	}
	if strings.HasPrefix(optID, "choice:") {
		chosen := strings.TrimPrefix(optID, "choice:")
		return hitl.Decision{
			Approved: true,
			Approver: "acp",
			ActionID: actionID,
			Option:   chosen,
		}, nil
	}
	switch optID {
	case proto.OptionAllowOnce, proto.OptionAllowAlways:
		return hitl.Decision{
			Approved: true,
			Approver: "acp",
			ActionID: actionID,
		}, nil
	default:
		return hitl.Decision{
			Approved: false,
			Approver: "acp",
			ActionID: actionID,
			Reason:   "rejected in editor",
		}, nil
	}
}
