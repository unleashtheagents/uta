package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/sandbox"
)

// EvaluatorFunc is an in-process lifecycle evaluator (such as engine.GoalLoop)
// registered on a Manager for a given Event.
type EvaluatorFunc func(ctx context.Context, payload HookPayload) (HookResponse, error)

type registeredEvaluator struct {
	name    string
	event   Event
	matcher *Matcher
	fn      EvaluatorFunc
}

// ManagerOptions configures Manager construction and loading.
type ManagerOptions struct {
	RepoDir          string
	UTAHome          string
	AllowedHTTPHosts []string
	ExtraEnv         []string
	OnAudit          func(AuditRecord)
}

// TestOptions configures Manager.TestHook execution.
type TestOptions struct {
	DryRun bool
}

// Manager discovers, stores, audits, and fires universal runtime lifecycle hooks.
// Safe for concurrent use.
type Manager struct {
	repoDir          string
	utaHome          string
	repoTrusted      bool
	allowedHTTPHosts []string
	extraEnv         []string
	onAudit          func(AuditRecord)

	mu         sync.RWMutex
	hooks      []HookSpec
	sources    []SourceInfo
	evaluators []registeredEvaluator
	auditLog   []AuditRecord
}

// Load discovers and loads user-level (~/.uta/hooks.json) and repo-local
// (.uta/hooks.json, .agents/hooks.json, .claude/settings.json) hooks for repoDir.
// Repo-local hooks are strictly gated by sandbox.IsRepoTrusted(repoDir, utaHome).
func Load(repoDir, utaHome string) (*Manager, error) {
	return NewManager(ManagerOptions{RepoDir: repoDir, UTAHome: utaHome})
}

// NewManager creates and loads a Manager using opts.
func NewManager(opts ManagerOptions) (*Manager, error) {
	home := resolveUTAHome(opts.UTAHome)
	repoTrusted := false
	if strings.TrimSpace(opts.RepoDir) != "" {
		repoTrusted = sandbox.IsRepoTrusted(opts.RepoDir, home)
	}

	m := &Manager{
		repoDir:          opts.RepoDir,
		utaHome:          home,
		repoTrusted:      repoTrusted,
		allowedHTTPHosts: append([]string(nil), opts.AllowedHTTPHosts...),
		extraEnv:         append([]string(nil), opts.ExtraEnv...),
		onAudit:          opts.OnAudit,
	}

	// 1. User-level hooks (~/.uta/hooks.json) — ALWAYS trusted.
	userPath := UserHooksFile(home)
	if userPath != "" {
		m.loadSource(userPath, ScopeUser, "uta", true, false)
	}

	// 2. Repo-local hooks — STRICTLY gated by sandbox.IsRepoTrusted(repoDir, home).
	for _, cand := range RepoHookCandidates(opts.RepoDir) {
		if userPath != "" && sameRealPath(userPath, cand.Path) {
			continue
		}
		m.loadSource(cand.Path, ScopeRepo, cand.Ecosystem, repoTrusted, cand.ClaudeSettings)
	}

	return m, nil
}

// FromSpecs constructs an in-memory Manager from explicit HookSpecs (useful in
// tests and programmatic wiring).
func FromSpecs(specs []HookSpec, opts ManagerOptions) *Manager {
	m := &Manager{
		repoDir:          opts.RepoDir,
		utaHome:          resolveUTAHome(opts.UTAHome),
		repoTrusted:      opts.RepoDir != "" && sandbox.IsRepoTrusted(opts.RepoDir, resolveUTAHome(opts.UTAHome)),
		allowedHTTPHosts: append([]string(nil), opts.AllowedHTTPHosts...),
		extraEnv:         append([]string(nil), opts.ExtraEnv...),
		onAudit:          opts.OnAudit,
	}
	for _, s := range specs {
		if s.compiledMatcher == nil {
			cm, err := CompileMatcher(s.Matcher)
			if err == nil {
				s.compiledMatcher = cm
			}
		}
		s.TimeoutMS = NormalizeTimeoutMS(s.TimeoutMS)
		s.Mode = s.EffectiveMode()
		m.hooks = append(m.hooks, s)
	}
	return m
}

func (m *Manager) loadSource(path string, scope Scope, ecosystem string, trusted bool, claudeSettings bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		m.sources = append(m.sources, SourceInfo{
			Path:      path,
			Scope:     scope,
			Ecosystem: ecosystem,
			Trusted:   trusted,
			Error:     err.Error(),
		})
		return
	}

	parsed, err := parseHooksJSON(data, path, scope, ecosystem, trusted, claudeSettings, m.allowedHTTPHosts)
	if err != nil {
		m.sources = append(m.sources, SourceInfo{
			Path:      path,
			Scope:     scope,
			Ecosystem: ecosystem,
			Trusted:   trusted,
			Error:     err.Error(),
		})
		return
	}

	if len(parsed.Hooks) == 0 && claudeSettings && len(parsed.Issues) == 0 {
		// .claude/settings.json exists without a hooks section; don't clutter sources.
		return
	}

	// Only user-level or trusted repo-level configs may expand allowed HTTP hosts.
	if trusted && len(parsed.AllowedHTTPHosts) > 0 {
		m.allowedHTTPHosts = append(m.allowedHTTPHosts, parsed.AllowedHTTPHosts...)
	}

	m.hooks = append(m.hooks, parsed.Hooks...)
	m.sources = append(m.sources, SourceInfo{
		Path:      path,
		Scope:     scope,
		Ecosystem: ecosystem,
		Trusted:   trusted,
		HookCount: len(parsed.Hooks),
	})
}

// RegisterEvaluator registers an in-process Go hook evaluator (e.g., GoalLoop
// for EventStop) on the Manager. Evaluators are always trusted in-process code.
func (m *Manager) RegisterEvaluator(event Event, name, matcherPattern string, fn EvaluatorFunc) error {
	if fn == nil {
		return errors.New("hooks: nil evaluator")
	}
	if !IsValidEvent(event) {
		return fmt.Errorf("hooks: unsupported event %q", event)
	}
	cm, err := CompileMatcher(matcherPattern)
	if err != nil {
		return err
	}
	if strings.TrimSpace(name) == "" {
		name = "evaluator:" + string(event)
	}
	m.mu.Lock()
	m.evaluators = append(m.evaluators, registeredEvaluator{
		name:    name,
		event:   event,
		matcher: cm,
		fn:      fn,
	})
	m.mu.Unlock()
	return nil
}

// RepoDir returns the repository directory configured on this Manager.
func (m *Manager) RepoDir() string { return m.repoDir }

// UTAHome returns the resolved UTA home directory used by this Manager.
func (m *Manager) UTAHome() string { return m.utaHome }

// RepoTrusted reports whether repo-local hooks are trusted for this Manager.
func (m *Manager) RepoTrusted() bool { return m.repoTrusted }

// Hooks returns a copy of all loaded hooks (both trusted and untrusted).
func (m *Manager) Hooks() []HookSpec {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]HookSpec, len(m.hooks))
	copy(out, m.hooks)
	return out
}

// Sources returns a copy of all discovered hook configuration sources.
func (m *Manager) Sources() []SourceInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]SourceInfo, len(m.sources))
	copy(out, m.sources)
	return out
}

// AuditLog returns a copy of all recorded audit notices.
func (m *Manager) AuditLog() []AuditRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AuditRecord, len(m.auditLog))
	copy(out, m.auditLog)
	return out
}

func (m *Manager) recordAudit(rec AuditRecord) {
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	}
	m.mu.Lock()
	m.auditLog = append(m.auditLog, rec)
	cb := m.onAudit
	m.mu.Unlock()
	if cb != nil {
		cb(rec)
	}
}

// Matching returns all hooks configured for event whose matcher matches toolName.
func (m *Manager) Matching(event Event, toolName string) []HookSpec {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []HookSpec
	for _, h := range m.hooks {
		if h.Event != event {
			continue
		}
		if h.matchesTool(toolName) {
			out = append(out, h)
		}
	}
	return out
}

func (h HookSpec) matchesTool(toolName string) bool {
	if h.compiledMatcher != nil {
		return h.compiledMatcher.Match(toolName)
	}
	cm, err := CompileMatcher(h.Matcher)
	if err != nil {
		return false
	}
	return cm.Match(toolName)
}

// Fire executes all matching hooks and registered in-process evaluators for event.
//
// Security invariant: repo-local hooks with Trusted == false are NEVER executed;
// an explicit blocked_untrusted AuditRecord and HookOutcome are emitted instead.
//
// Blocking hooks execute sequentially and may short-circuit on DecisionDeny or
// propagate Overwrite/OverwriteResult to downstream hooks. Parallel hooks run
// concurrently as async tripwires; if any parallel hook returns DecisionDeny,
// sibling hooks are cancelled immediately and FireResult.Tripped is set to true.
func (m *Manager) Fire(ctx context.Context, event Event, payload HookPayload) FireResult {
	return m.run(ctx, event, payload, TestOptions{DryRun: false})
}

// TestHook evaluates matching hooks for event, supporting both dry-run inspection
// and live execution with latency and decision reporting. Untrusted repo hooks
// are ALWAYS blocked even during live test runs.
func (m *Manager) TestHook(ctx context.Context, event Event, payload HookPayload, opts TestOptions) FireResult {
	return m.run(ctx, event, payload, opts)
}

func (m *Manager) run(ctx context.Context, event Event, payload HookPayload, opts TestOptions) FireResult {
	start := time.Now()
	payload = payload.normalized(event)
	if payload.Workdir == "" {
		payload.Workdir = m.repoDir
	}

	res := FireResult{
		Event:    event,
		Decision: DecisionAllow,
	}

	m.mu.RLock()
	var matchedBlocking []HookSpec
	var matchedParallel []HookSpec
	for _, h := range m.hooks {
		if h.Event != event || !h.matchesTool(payload.Tool) {
			continue
		}
		if h.EffectiveMode() == ModeParallel {
			matchedParallel = append(matchedParallel, h)
		} else {
			matchedBlocking = append(matchedBlocking, h)
		}
	}
	var matchedEvals []registeredEvaluator
	for _, ev := range m.evaluators {
		if ev.event == event && ev.matcher.Match(payload.Tool) {
			matchedEvals = append(matchedEvals, ev)
		}
	}
	allowedHosts := append([]string(nil), m.allowedHTTPHosts...)
	extraEnv := append([]string(nil), m.extraEnv...)
	m.mu.RUnlock()

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	// 1. Launch trusted parallel tripwire hooks concurrently (or record blocked/dry-run).
	type parallelSlot struct {
		outcome HookOutcome
		audit   *AuditRecord
	}
	parSlots := make([]parallelSlot, len(matchedParallel))
	var parWG sync.WaitGroup
	for i, h := range matchedParallel {
		if !h.Trusted {
			o, a := m.blockedUntrustedOutcome(h, payload)
			parSlots[i] = parallelSlot{outcome: o, audit: &a}
			continue
		}
		if opts.DryRun {
			parSlots[i] = parallelSlot{outcome: HookOutcome{
				Hook:     h,
				Status:   "dry_run",
				Decision: DecisionAllow,
				Reason:   "matched (dry-run; not executed)",
			}}
			continue
		}
		parWG.Add(1)
		go func(idx int, spec HookSpec, p HookPayload) {
			defer parWG.Done()
			o := m.execOne(runCtx, spec, p, allowedHosts, extraEnv)
			var a *AuditRecord
			if o.Decision == DecisionDeny {
				cancelRun()
				rec := AuditRecord{
					Timestamp: time.Now().UTC(),
					Event:     event,
					HookName:  spec.Name,
					Source:    spec.Source,
					Scope:     spec.Scope,
					Status:    "tripwire_aborted",
					Tool:      p.Tool,
					Reason:    o.Reason,
				}
				a = &rec
			} else if strings.Contains(o.Error, ErrSSRFBlocked.Error()) {
				rec := AuditRecord{
					Timestamp: time.Now().UTC(),
					Event:     event,
					HookName:  spec.Name,
					Source:    spec.Source,
					Scope:     spec.Scope,
					Status:    "ssrf_blocked",
					Tool:      p.Tool,
					Reason:    o.Error,
				}
				a = &rec
			}
			parSlots[idx] = parallelSlot{outcome: o, audit: a}
		}(i, h, payload)
	}

	// 2. Run blocking hooks sequentially.
	curPayload := payload
	blocked := false
	for _, h := range matchedBlocking {
		if !h.Trusted {
			o, a := m.blockedUntrustedOutcome(h, curPayload)
			m.recordAudit(a)
			res.AuditNotices = append(res.AuditNotices, a)
			res.Outcomes = append(res.Outcomes, o)
			continue
		}
		if opts.DryRun {
			res.Outcomes = append(res.Outcomes, HookOutcome{
				Hook:     h,
				Status:   "dry_run",
				Decision: DecisionAllow,
				Reason:   "matched (dry-run; not executed)",
			})
			continue
		}
		if runCtx.Err() != nil {
			break
		}
		o := m.execOne(runCtx, h, curPayload, allowedHosts, extraEnv)
		res.Outcomes = append(res.Outcomes, o)
		if strings.Contains(o.Error, ErrSSRFBlocked.Error()) {
			rec := AuditRecord{
				Timestamp: time.Now().UTC(),
				Event:     event,
				HookName:  h.Name,
				Source:    h.Source,
				Scope:     h.Scope,
				Status:    "ssrf_blocked",
				Tool:      curPayload.Tool,
				Reason:    o.Error,
			}
			m.recordAudit(rec)
			res.AuditNotices = append(res.AuditNotices, rec)
		}
		applyOutcomeToResult(&res, &curPayload, o)
		if o.Decision == DecisionDeny {
			rec := AuditRecord{
				Timestamp: time.Now().UTC(),
				Event:     event,
				HookName:  h.Name,
				Source:    h.Source,
				Scope:     h.Scope,
				Status:    "denied",
				Tool:      curPayload.Tool,
				Reason:    o.Reason,
			}
			m.recordAudit(rec)
			res.AuditNotices = append(res.AuditNotices, rec)
			blocked = true
			cancelRun()
			break
		}
	}

	// 3. Wait for all parallel hooks and fold their outcomes/audits in deterministic order.
	parWG.Wait()
	for _, slot := range parSlots {
		res.Outcomes = append(res.Outcomes, slot.outcome)
		if slot.audit != nil {
			m.recordAudit(*slot.audit)
			res.AuditNotices = append(res.AuditNotices, *slot.audit)
		}
		if slot.outcome.Decision == DecisionDeny {
			res.Tripped = true
			if res.Decision != DecisionDeny {
				res.Decision = DecisionDeny
				res.Reason = slot.outcome.Reason
			}
			blocked = true
		} else if !blocked {
			applyOutcomeToResult(&res, &curPayload, slot.outcome)
		}
	}

	// 4. Run registered in-process evaluators (e.g., GoalLoop Stop evaluator).
	if !blocked && !opts.DryRun {
		for _, ev := range matchedEvals {
			evStart := time.Now()
			resp, err := ev.fn(runCtx, curPayload)
			o := HookOutcome{
				EvaluatorName:      ev.name,
				Status:             "executed",
				Decision:           resp.Decision,
				Reason:             resp.Reason,
				Overwrite:          resp.Overwrite,
				OverwriteResult:    resp.OverwriteResult,
				HasOverwriteResult: resp.HasOverwriteResult,
				DurationMS:         time.Since(evStart).Milliseconds(),
			}
			if o.Decision == "" {
				o.Decision = DecisionAllow
			}
			if err != nil {
				o.Status = "error"
				o.Error = err.Error()
			}
			res.Outcomes = append(res.Outcomes, o)
			applyOutcomeToResult(&res, &curPayload, o)
			if o.Decision == DecisionDeny {
				break
			}
		}
	}

	res.DurationMS = time.Since(start).Milliseconds()
	return res
}

func (m *Manager) execOne(ctx context.Context, h HookSpec, payload HookPayload, allowedHosts, extraEnv []string) HookOutcome {
	// Defense-in-depth: never execute untrusted hook even if execOne is called directly.
	if !h.Trusted {
		o, _ := m.blockedUntrustedOutcome(h, payload)
		return o
	}
	switch h.Type {
	case HandlerCommand:
		return execCommandHook(ctx, h, payload, m.repoDir, extraEnv)
	case HandlerHTTP:
		return execHTTPHook(ctx, h, payload, allowedHosts)
	default:
		return HookOutcome{
			Hook:     h,
			Status:   "error",
			Decision: DecisionAllow,
			Error:    fmt.Sprintf("unsupported hook type %q", h.Type),
		}
	}
}

func (m *Manager) blockedUntrustedOutcome(h HookSpec, payload HookPayload) (HookOutcome, AuditRecord) {
	reason := fmt.Sprintf(
		"blocked untrusted repo-local %s hook %q from %s (repository is not trusted; set %s=1 or trust %s in %s)",
		h.Type, h.Name, h.Source, sandbox.TrustRepoEnv, m.repoDir, sandbox.TrustedReposFile(m.utaHome),
	)
	o := HookOutcome{
		Hook:             h,
		Status:           "blocked_untrusted",
		Decision:         DecisionAllow,
		Reason:           reason,
		BlockedUntrusted: true,
		Error:            ErrUntrustedRepo.Error(),
	}
	a := AuditRecord{
		Timestamp: time.Now().UTC(),
		Event:     payload.Event,
		HookName:  h.Name,
		Source:    h.Source,
		Scope:     h.Scope,
		Status:    "blocked_untrusted",
		Untrusted: true,
		Tool:      payload.Tool,
		Reason:    reason,
	}
	return o, a
}

func applyOutcomeToResult(res *FireResult, curPayload *HookPayload, o HookOutcome) {
	if len(o.Overwrite) > 0 {
		res.Overwrite = append(json.RawMessage(nil), o.Overwrite...)
		curPayload.Input = res.Overwrite
		curPayload.ToolInput = res.Overwrite
	}
	if o.HasOverwriteResult {
		res.OverwriteResult = o.OverwriteResult
		res.HasOverwriteResult = true
		curPayload.Result = o.OverwriteResult
	}
	switch o.Decision {
	case DecisionDeny:
		res.Decision = DecisionDeny
		res.Reason = o.Reason
	case DecisionContinue:
		if res.Decision != DecisionDeny {
			res.Decision = DecisionContinue
			if o.Reason != "" {
				res.Reason = o.Reason
			}
		}
	}
}
