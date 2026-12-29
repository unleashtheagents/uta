package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
)

// PromptContext carries prompt-stage data passed through Middleware.BeforePrompt.
type PromptContext struct {
	SessionID string
	SubtaskID string
	Workdir   string
	Prompt    string
	Metadata  map[string]any
}

// Clone returns a shallow copy safe for concurrent inspection by parallel tripwires.
func (p *PromptContext) Clone() *PromptContext {
	if p == nil {
		return &PromptContext{}
	}
	cp := *p
	if len(p.Metadata) > 0 {
		cp.Metadata = make(map[string]any, len(p.Metadata))
		for k, v := range p.Metadata {
			cp.Metadata[k] = v
		}
	}
	return &cp
}

// ToolContext carries tool-call data passed through Middleware.BeforeTool and AfterTool.
type ToolContext struct {
	SessionID string
	SubtaskID string
	Workdir   string
	Tool      string
	Input     json.RawMessage
	Result    string
	IsError   bool
	Metadata  map[string]any
}

// Clone returns a shallow copy safe for concurrent inspection by parallel tripwires.
func (t *ToolContext) Clone() *ToolContext {
	if t == nil {
		return &ToolContext{}
	}
	cp := *t
	if len(t.Input) > 0 {
		cp.Input = append(json.RawMessage(nil), t.Input...)
	}
	if len(t.Metadata) > 0 {
		cp.Metadata = make(map[string]any, len(t.Metadata))
		for k, v := range t.Metadata {
			cp.Metadata[k] = v
		}
	}
	return &cp
}

// OutputContext carries final-output data passed through Middleware.AfterOutput.
type OutputContext struct {
	SessionID string
	SubtaskID string
	Workdir   string
	Output    string
	Iteration int
	Metadata  map[string]any
}

// Clone returns a shallow copy safe for concurrent inspection by parallel tripwires.
func (o *OutputContext) Clone() *OutputContext {
	if o == nil {
		return &OutputContext{}
	}
	cp := *o
	if len(o.Metadata) > 0 {
		cp.Metadata = make(map[string]any, len(o.Metadata))
		for k, v := range o.Metadata {
			cp.Metadata[k] = v
		}
	}
	return &cp
}

// MiddlewareAction is the decision returned by any Middleware phase.
type MiddlewareAction struct {
	Decision           Decision        `json:"decision"`
	Abort              bool            `json:"abort,omitempty"` // hard-abort tripwire signal
	Reason             string          `json:"reason,omitempty"`
	Source             string          `json:"source,omitempty"`
	RewritePrompt      string          `json:"rewrite_prompt,omitempty"`
	HasRewritePrompt   bool            `json:"-"`
	OverwriteInput     json.RawMessage `json:"overwrite_input,omitempty"`
	OverwriteResult    string          `json:"overwrite_result,omitempty"`
	HasOverwriteResult bool            `json:"-"`
	RewriteOutput      string          `json:"rewrite_output,omitempty"`
	HasRewriteOutput   bool            `json:"-"`
}

// AllowAction returns a default allow MiddlewareAction.
func AllowAction() MiddlewareAction {
	return MiddlewareAction{Decision: DecisionAllow}
}

// DenyAction returns a deny MiddlewareAction with source and reason.
func DenyAction(source, reason string) MiddlewareAction {
	return MiddlewareAction{Decision: DecisionDeny, Source: source, Reason: reason}
}

// AbortAction returns a hard-abort tripwire MiddlewareAction (DecisionDeny + Abort: true).
func AbortAction(source, reason string) MiddlewareAction {
	return MiddlewareAction{Decision: DecisionDeny, Abort: true, Source: source, Reason: reason}
}

// ContinueAction returns a continue MiddlewareAction (e.g. from AfterOutput / Stop).
func ContinueAction(source, reason string) MiddlewareAction {
	return MiddlewareAction{Decision: DecisionContinue, Source: source, Reason: reason}
}

// Middleware is the composable runtime lifecycle interception interface.
// Implementations may be composed sequentially (BlockingRunner) or concurrently
// as hard-abort tripwires (ParallelTripwireRunner).
type Middleware interface {
	Name() string
	BeforePrompt(ctx context.Context, pctx *PromptContext) (MiddlewareAction, error)
	BeforeTool(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error)
	AfterTool(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error)
	AfterOutput(ctx context.Context, octx *OutputContext) (MiddlewareAction, error)
}

// FuncMiddleware adapts optional phase callbacks into a Middleware.
type FuncMiddleware struct {
	MiddlewareName string
	OnBeforePrompt func(ctx context.Context, pctx *PromptContext) (MiddlewareAction, error)
	OnBeforeTool   func(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error)
	OnAfterTool    func(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error)
	OnAfterOutput  func(ctx context.Context, octx *OutputContext) (MiddlewareAction, error)
}

func (f FuncMiddleware) Name() string {
	if f.MiddlewareName != "" {
		return f.MiddlewareName
	}
	return "func-middleware"
}

func (f FuncMiddleware) BeforePrompt(ctx context.Context, pctx *PromptContext) (MiddlewareAction, error) {
	if f.OnBeforePrompt == nil {
		return AllowAction(), nil
	}
	return f.OnBeforePrompt(ctx, pctx)
}

func (f FuncMiddleware) BeforeTool(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error) {
	if f.OnBeforeTool == nil {
		return AllowAction(), nil
	}
	return f.OnBeforeTool(ctx, tctx)
}

func (f FuncMiddleware) AfterTool(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error) {
	if f.OnAfterTool == nil {
		return AllowAction(), nil
	}
	return f.OnAfterTool(ctx, tctx)
}

func (f FuncMiddleware) AfterOutput(ctx context.Context, octx *OutputContext) (MiddlewareAction, error) {
	if f.OnAfterOutput == nil {
		return AllowAction(), nil
	}
	return f.OnAfterOutput(ctx, octx)
}

// ManagerMiddleware bridges a *Manager into the composable Middleware interface:
//   - BeforePrompt -> SessionStart
//   - BeforeTool   -> PreToolUse
//   - AfterTool    -> PostToolUse (or PostToolUseFailure when tctx.IsError is true)
//   - AfterOutput  -> Stop
type ManagerMiddleware struct {
	manager *Manager
}

// NewManagerMiddleware wraps m as a Middleware.
func NewManagerMiddleware(m *Manager) *ManagerMiddleware {
	return &ManagerMiddleware{manager: m}
}

func (mm *ManagerMiddleware) Name() string { return "hooks-manager" }

func (mm *ManagerMiddleware) BeforePrompt(ctx context.Context, pctx *PromptContext) (MiddlewareAction, error) {
	if mm == nil || mm.manager == nil || pctx == nil {
		return AllowAction(), nil
	}
	res := mm.manager.Fire(ctx, EventSessionStart, HookPayload{
		Event:     EventSessionStart,
		SessionID: pctx.SessionID,
		SubtaskID: pctx.SubtaskID,
		Workdir:   pctx.Workdir,
		Summary:   pctx.Prompt,
		Metadata:  pctx.Metadata,
	})
	act := fireResultToAction(mm.Name(), res)
	if res.HasOverwriteResult {
		act.RewritePrompt = res.OverwriteResult
		act.HasRewritePrompt = true
	}
	return act, nil
}

func (mm *ManagerMiddleware) BeforeTool(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error) {
	if mm == nil || mm.manager == nil || tctx == nil {
		return AllowAction(), nil
	}
	res := mm.manager.Fire(ctx, EventPreToolUse, HookPayload{
		Event:     EventPreToolUse,
		SessionID: tctx.SessionID,
		SubtaskID: tctx.SubtaskID,
		Workdir:   tctx.Workdir,
		Tool:      tctx.Tool,
		Input:     tctx.Input,
		Metadata:  tctx.Metadata,
	})
	return fireResultToAction(mm.Name(), res), nil
}

func (mm *ManagerMiddleware) AfterTool(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error) {
	if mm == nil || mm.manager == nil || tctx == nil {
		return AllowAction(), nil
	}
	ev := EventPostToolUse
	if tctx.IsError {
		ev = EventPostToolUseFailure
	}
	res := mm.manager.Fire(ctx, ev, HookPayload{
		Event:     ev,
		SessionID: tctx.SessionID,
		SubtaskID: tctx.SubtaskID,
		Workdir:   tctx.Workdir,
		Tool:      tctx.Tool,
		Input:     tctx.Input,
		Result:    tctx.Result,
		IsError:   tctx.IsError,
		Metadata:  tctx.Metadata,
	})
	return fireResultToAction(mm.Name(), res), nil
}

func (mm *ManagerMiddleware) AfterOutput(ctx context.Context, octx *OutputContext) (MiddlewareAction, error) {
	if mm == nil || mm.manager == nil || octx == nil {
		return AllowAction(), nil
	}
	res := mm.manager.Fire(ctx, EventStop, HookPayload{
		Event:     EventStop,
		SessionID: octx.SessionID,
		SubtaskID: octx.SubtaskID,
		Workdir:   octx.Workdir,
		Summary:   octx.Output,
		Iteration: octx.Iteration,
		Metadata:  octx.Metadata,
	})
	act := fireResultToAction(mm.Name(), res)
	if res.HasOverwriteResult {
		act.RewriteOutput = res.OverwriteResult
		act.HasRewriteOutput = true
	}
	return act, nil
}

func fireResultToAction(source string, res FireResult) MiddlewareAction {
	return MiddlewareAction{
		Decision:           res.Decision,
		Abort:              res.Tripped,
		Reason:             res.Reason,
		Source:             source,
		OverwriteInput:     res.Overwrite,
		OverwriteResult:    res.OverwriteResult,
		HasOverwriteResult: res.HasOverwriteResult,
	}
}

// BlockingRunner executes a list of Middlewares sequentially in registration
// order, applying rewrites along the chain and short-circuiting immediately on
// DecisionDeny, Abort, or error. BlockingRunner itself implements Middleware.
type BlockingRunner struct {
	name        string
	middlewares []Middleware
}

// NewBlockingRunner creates a sequential blocking middleware chain.
func NewBlockingRunner(middlewares ...Middleware) *BlockingRunner {
	filtered := make([]Middleware, 0, len(middlewares))
	for _, mw := range middlewares {
		if mw != nil {
			filtered = append(filtered, mw)
		}
	}
	return &BlockingRunner{name: "blocking-runner", middlewares: filtered}
}

func (r *BlockingRunner) Name() string { return r.name }

func (r *BlockingRunner) BeforePrompt(ctx context.Context, pctx *PromptContext) (MiddlewareAction, error) {
	agg := AllowAction()
	for _, mw := range r.middlewares {
		act, err := mw.BeforePrompt(ctx, pctx)
		if err != nil {
			return MiddlewareAction{Decision: DecisionDeny, Abort: true, Source: mw.Name(), Reason: err.Error()}, err
		}
		if act.HasRewritePrompt {
			pctx.Prompt = act.RewritePrompt
			agg.RewritePrompt = act.RewritePrompt
			agg.HasRewritePrompt = true
		}
		if act.Decision == DecisionDeny || act.Abort {
			if act.Source == "" {
				act.Source = mw.Name()
			}
			return act, nil
		}
		if act.Decision == DecisionContinue {
			agg.Decision = DecisionContinue
			agg.Reason = act.Reason
			agg.Source = firstNonEmpty(act.Source, mw.Name())
		}
	}
	return agg, nil
}

func (r *BlockingRunner) BeforeTool(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error) {
	agg := AllowAction()
	for _, mw := range r.middlewares {
		act, err := mw.BeforeTool(ctx, tctx)
		if err != nil {
			return MiddlewareAction{Decision: DecisionDeny, Abort: true, Source: mw.Name(), Reason: err.Error()}, err
		}
		if len(act.OverwriteInput) > 0 {
			tctx.Input = append(json.RawMessage(nil), act.OverwriteInput...)
			agg.OverwriteInput = tctx.Input
		}
		if act.HasOverwriteResult {
			agg.OverwriteResult = act.OverwriteResult
			agg.HasOverwriteResult = true
		}
		if act.Decision == DecisionDeny || act.Abort {
			if act.Source == "" {
				act.Source = mw.Name()
			}
			return act, nil
		}
		if act.Decision == DecisionContinue {
			agg.Decision = DecisionContinue
			agg.Reason = act.Reason
			agg.Source = firstNonEmpty(act.Source, mw.Name())
		}
	}
	return agg, nil
}

func (r *BlockingRunner) AfterTool(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error) {
	agg := AllowAction()
	for _, mw := range r.middlewares {
		act, err := mw.AfterTool(ctx, tctx)
		if err != nil {
			return MiddlewareAction{Decision: DecisionDeny, Abort: true, Source: mw.Name(), Reason: err.Error()}, err
		}
		if act.HasOverwriteResult {
			tctx.Result = act.OverwriteResult
			agg.OverwriteResult = act.OverwriteResult
			agg.HasOverwriteResult = true
		}
		if act.Decision == DecisionDeny || act.Abort {
			if act.Source == "" {
				act.Source = mw.Name()
			}
			return act, nil
		}
		if act.Decision == DecisionContinue {
			agg.Decision = DecisionContinue
			agg.Reason = act.Reason
			agg.Source = firstNonEmpty(act.Source, mw.Name())
		}
	}
	return agg, nil
}

func (r *BlockingRunner) AfterOutput(ctx context.Context, octx *OutputContext) (MiddlewareAction, error) {
	agg := AllowAction()
	for _, mw := range r.middlewares {
		act, err := mw.AfterOutput(ctx, octx)
		if err != nil {
			return MiddlewareAction{Decision: DecisionDeny, Abort: true, Source: mw.Name(), Reason: err.Error()}, err
		}
		if act.HasRewriteOutput {
			octx.Output = act.RewriteOutput
			agg.RewriteOutput = act.RewriteOutput
			agg.HasRewriteOutput = true
		}
		if act.Decision == DecisionDeny || act.Abort {
			if act.Source == "" {
				act.Source = mw.Name()
			}
			return act, nil
		}
		if act.Decision == DecisionContinue {
			agg.Decision = DecisionContinue
			agg.Reason = act.Reason
			agg.Source = firstNonEmpty(act.Source, mw.Name())
		}
	}
	return agg, nil
}

// ParallelTripwireRunner runs all attached Middlewares concurrently as
// tripwires. The first middleware that returns DecisionDeny, Abort: true, or
// an error immediately cancels the shared context, aborting both sibling
// tripwires and any in-flight operation started via RunWithTripwire.
// ParallelTripwireRunner itself implements Middleware so it composes cleanly
// with BlockingRunner.
type ParallelTripwireRunner struct {
	name        string
	middlewares []Middleware
	onTrip      func(action MiddlewareAction)
}

// NewParallelTripwireRunner creates a concurrent tripwire runner.
func NewParallelTripwireRunner(middlewares ...Middleware) *ParallelTripwireRunner {
	filtered := make([]Middleware, 0, len(middlewares))
	for _, mw := range middlewares {
		if mw != nil {
			filtered = append(filtered, mw)
		}
	}
	return &ParallelTripwireRunner{name: "parallel-tripwire-runner", middlewares: filtered}
}

// WithOnTrip registers a callback invoked immediately when any tripwire trips.
func (r *ParallelTripwireRunner) WithOnTrip(fn func(MiddlewareAction)) *ParallelTripwireRunner {
	r.onTrip = fn
	return r
}

func (r *ParallelTripwireRunner) Name() string { return r.name }

func (r *ParallelTripwireRunner) BeforePrompt(ctx context.Context, pctx *PromptContext) (MiddlewareAction, error) {
	return r.runConcurrent(ctx, func(mctx context.Context, mw Middleware) (MiddlewareAction, error) {
		return mw.BeforePrompt(mctx, pctx.Clone())
	})
}

func (r *ParallelTripwireRunner) BeforeTool(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error) {
	return r.runConcurrent(ctx, func(mctx context.Context, mw Middleware) (MiddlewareAction, error) {
		return mw.BeforeTool(mctx, tctx.Clone())
	})
}

func (r *ParallelTripwireRunner) AfterTool(ctx context.Context, tctx *ToolContext) (MiddlewareAction, error) {
	return r.runConcurrent(ctx, func(mctx context.Context, mw Middleware) (MiddlewareAction, error) {
		return mw.AfterTool(mctx, tctx.Clone())
	})
}

func (r *ParallelTripwireRunner) AfterOutput(ctx context.Context, octx *OutputContext) (MiddlewareAction, error) {
	return r.runConcurrent(ctx, func(mctx context.Context, mw Middleware) (MiddlewareAction, error) {
		return mw.AfterOutput(mctx, octx.Clone())
	})
}

// RunWithTripwire executes work concurrently alongside all tripwires invoked
// via checkFn. If any tripwire trips (DecisionDeny, Abort: true, or error)
// while work is still running, the context passed to work is immediately
// cancelled and ErrTripwireAborted (wrapped with source & reason) is returned.
func (r *ParallelTripwireRunner) RunWithTripwire(
	ctx context.Context,
	checkFn func(ctx context.Context, mw Middleware) (MiddlewareAction, error),
	work func(ctx context.Context) error,
) (MiddlewareAction, error) {
	if len(r.middlewares) == 0 {
		return AllowAction(), work(ctx)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		tripMu    sync.Mutex
		tripped   bool
		tripAct   MiddlewareAction
		tripErr   error
		tripWG    sync.WaitGroup
		workDone  = make(chan error, 1)
	)

	recordTrip := func(act MiddlewareAction, err error) {
		tripMu.Lock()
		if !tripped {
			tripped = true
			tripAct = act
			tripErr = err
			cb := r.onTrip
			tripMu.Unlock()
			cancel()
			if cb != nil {
				cb(act)
			}
			return
		}
		tripMu.Unlock()
	}

	for _, mw := range r.middlewares {
		tripWG.Add(1)
		go func(m Middleware) {
			defer tripWG.Done()
			act, err := checkFn(runCtx, m)
			if err != nil {
				if runCtx.Err() != nil {
					return
				}
				a := AbortAction(m.Name(), err.Error())
				recordTrip(a, fmt.Errorf("%w (%s): %v", ErrTripwireAborted, m.Name(), err))
				return
			}
			if act.Decision == DecisionDeny || act.Abort {
				if act.Source == "" {
					act.Source = m.Name()
				}
				act.Abort = true
				act.Decision = DecisionDeny
				recordTrip(act, fmt.Errorf("%w (%s): %s", ErrTripwireAborted, act.Source, act.Reason))
			}
		}(mw)
	}

	go func() {
		workDone <- work(runCtx)
	}()

	workErr := <-workDone
	// Cancel any still-running tripwires once work finishes, then wait cleanly.
	cancel()
	tripWG.Wait()

	tripMu.Lock()
	wasTripped, act, tErr := tripped, tripAct, tripErr
	tripMu.Unlock()

	if wasTripped {
		return act, tErr
	}
	return AllowAction(), workErr
}

func (r *ParallelTripwireRunner) runConcurrent(
	ctx context.Context,
	invoke func(ctx context.Context, mw Middleware) (MiddlewareAction, error),
) (MiddlewareAction, error) {
	if len(r.middlewares) == 0 {
		return AllowAction(), nil
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu       sync.Mutex
		tripped  bool
		firstAct = AllowAction()
		firstErr error
		wg       sync.WaitGroup
	)

	for _, mw := range r.middlewares {
		wg.Add(1)
		go func(m Middleware) {
			defer wg.Done()
			act, err := invoke(runCtx, m)
			if err != nil {
				mu.Lock()
				if !tripped && runCtx.Err() == nil {
					tripped = true
					firstAct = AbortAction(m.Name(), err.Error())
					firstErr = fmt.Errorf("%w (%s): %v", ErrTripwireAborted, m.Name(), err)
					cb := r.onTrip
					mu.Unlock()
					cancel()
					if cb != nil {
						cb(firstAct)
					}
					return
				}
				mu.Unlock()
				return
			}
			if act.Decision == DecisionDeny || act.Abort {
				if act.Source == "" {
					act.Source = m.Name()
				}
				act.Abort = true
				act.Decision = DecisionDeny
				mu.Lock()
				if !tripped {
					tripped = true
					firstAct = act
					firstErr = fmt.Errorf("%w (%s): %s", ErrTripwireAborted, act.Source, act.Reason)
					cb := r.onTrip
					mu.Unlock()
					cancel()
					if cb != nil {
						cb(act)
					}
					return
				}
				mu.Unlock()
				return
			}
			if act.Decision == DecisionContinue {
				mu.Lock()
				if !tripped && firstAct.Decision == DecisionAllow {
					firstAct = act
					if firstAct.Source == "" {
						firstAct.Source = m.Name()
					}
				}
				mu.Unlock()
			}
		}(mw)
	}
	wg.Wait()
	return firstAct, firstErr
}

// Compose combines blocking and parallel middlewares into one top-level Middleware
// (running blocking middlewares first, then parallel tripwires).
func Compose(blocking []Middleware, parallel []Middleware) Middleware {
	var chain []Middleware
	if len(blocking) > 0 {
		chain = append(chain, NewBlockingRunner(blocking...))
	}
	if len(parallel) > 0 {
		chain = append(chain, NewParallelTripwireRunner(parallel...))
	}
	return NewBlockingRunner(chain...)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
