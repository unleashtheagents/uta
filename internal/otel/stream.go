package otel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/unleashtheagents/uta/internal/trajectory"
)

const (
	defaultStreamEventQueueSize = 512
	defaultStreamSpanQueueSize  = 1024
	defaultStreamBatchSize      = 64
	defaultStreamFlushInterval  = 2 * time.Second
	defaultStreamHTTPTimeout    = 10 * time.Second
)

// StreamConfig configures a live asynchronous OTLP/JSON StreamExporter.
type StreamConfig struct {
	// Endpoint is the full OTLP/HTTP traces URL (e.g. http://localhost:4318/v1/traces).
	Endpoint string
	// Headers are optional HTTP headers added to every OTLP POST (auth, tenant, etc.).
	Headers map[string]string
	// QueueSize is the bounded trajectory.Bus subscriber channel size. Default: 512.
	QueueSize int
	// SpanQueueSize is the bounded outbound span queue size. Spans produced when
	// full are dropped non-blockingly rather than stalling the event bus. Default: 1024.
	SpanQueueSize int
	// BatchSize is the maximum number of spans packed into one OTLP POST. Default: 64.
	BatchSize int
	// FlushInterval bounds how long buffered spans wait before an async POST. Default: 2s.
	FlushInterval time.Duration
	// HTTPTimeout bounds each individual OTLP POST. Default: 10s.
	HTTPTimeout time.Duration
	// Client optionally overrides the HTTP client used for OTLP POSTs.
	Client *http.Client
	// OnError optionally receives asynchronous export errors (must be non-blocking).
	OnError func(error)
}

// StreamStats reports lock-free operational counters for a StreamExporter.
type StreamStats struct {
	EventsProcessed uint64
	SpansExported   uint64
	SpansDropped    uint64
	BatchesSent     uint64
	ExportErrors    uint64
}

type flushRequest struct {
	ctx  context.Context
	done chan error
}

// StreamExporter subscribes to a trajectory.Bus and exports hierarchical
// OTLP/JSON spans (including OpenInference AGENT/LLM/TOOL child spans)
// asynchronously in bounded batches. It never performs blocking I/O on the
// hot event bus goroutine.
type StreamExporter struct {
	cfg     StreamConfig
	client  *http.Client
	evCh    <-chan trajectory.Event
	spanCh  chan Span
	stopCh  chan struct{}
	flushCh chan flushRequest
	doneCh  chan struct{}

	closeOnce sync.Once
	closeMu   sync.Mutex
	closeErr  error

	eventsProcessed atomic.Uint64
	spansExported   atomic.Uint64
	spansDropped    atomic.Uint64
	batchesSent     atomic.Uint64
	exportErrors    atomic.Uint64
}

// StartStreamExporterFromEnv starts a live async StreamExporter subscribing to
// bus when UTA_OTEL_PRESET or OTEL_EXPORTER_OTLP(_TRACES)_ENDPOINT is set in
// the environment. When none of those variables are configured, it returns
// (nil, nil) without spawning any goroutines. Callers should defer
// exporter.Close(ctx) (safe on a nil receiver).
func StartStreamExporterFromEnv(bus *trajectory.Bus) (*StreamExporter, error) {
	return StartStreamExporterFromLookup(bus, os.Getenv)
}

// StartStreamExporterFromLookup is StartStreamExporterFromEnv with an
// injectable environment lookup (useful for deterministic unit tests).
func StartStreamExporterFromLookup(bus *trajectory.Bus, lookupEnv func(string) string) (*StreamExporter, error) {
	preset, enabled, err := ResolveFromEnv(lookupEnv)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, nil
	}
	return NewStreamExporter(bus, StreamConfig{
		Endpoint: preset.Endpoint,
		Headers:  preset.Headers,
	})
}

// NewStreamExporter constructs and starts a non-blocking, bounded-queue,
// batched StreamExporter subscribed to bus.
func NewStreamExporter(bus *trajectory.Bus, cfg StreamConfig) (*StreamExporter, error) {
	if bus == nil {
		return nil, errors.New("otel stream: trajectory bus is nil")
	}
	cfg.Endpoint = strings.TrimSpace(cfg.Endpoint)
	if cfg.Endpoint == "" {
		return nil, errors.New("otel stream: endpoint is required")
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultStreamEventQueueSize
	}
	if cfg.SpanQueueSize <= 0 {
		cfg.SpanQueueSize = defaultStreamSpanQueueSize
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultStreamBatchSize
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultStreamFlushInterval
	}
	if cfg.HTTPTimeout <= 0 {
		cfg.HTTPTimeout = defaultStreamHTTPTimeout
	}
	headers := make(map[string]string, len(cfg.Headers))
	for k, v := range cfg.Headers {
		headers[k] = v
	}
	cfg.Headers = headers

	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: cfg.HTTPTimeout}
	}

	exp := &StreamExporter{
		cfg:     cfg,
		client:  client,
		evCh:    bus.Subscribe(cfg.QueueSize),
		spanCh:  make(chan Span, cfg.SpanQueueSize),
		stopCh:  make(chan struct{}),
		flushCh: make(chan flushRequest, 4),
		doneCh:  make(chan struct{}),
	}

	go exp.ingestLoop()
	go exp.flushLoop()
	return exp, nil
}

// Stats returns a snapshot of the exporter's counters. Safe on nil receiver.
func (e *StreamExporter) Stats() StreamStats {
	if e == nil {
		return StreamStats{}
	}
	return StreamStats{
		EventsProcessed: e.eventsProcessed.Load(),
		SpansExported:   e.spansExported.Load(),
		SpansDropped:    e.spansDropped.Load(),
		BatchesSent:     e.batchesSent.Load(),
		ExportErrors:    e.exportErrors.Load(),
	}
}

// Flush forces an immediate flush of all currently queued spans. Safe on nil.
func (e *StreamExporter) Flush(ctx context.Context) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req := flushRequest{ctx: ctx, done: make(chan error, 1)}
	select {
	case e.flushCh <- req:
	case <-e.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.done:
		return err
	case <-e.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close drains currently buffered events, finalizes any open spans, flushes
// remaining batches to the collector, and stops background goroutines.
// Safe to call on a nil receiver and safe to call multiple times or before
// bus.Shutdown().
func (e *StreamExporter) Close(ctx context.Context) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), e.cfg.HTTPTimeout)
		defer cancel()
	}

	e.closeOnce.Do(func() {
		close(e.stopCh)
	})

	select {
	case <-e.doneCh:
		e.closeMu.Lock()
		err := e.closeErr
		e.closeMu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *StreamExporter) enqueueSpan(sp Span) {
	select {
	case e.spanCh <- sp:
	default:
		e.spansDropped.Add(1)
	}
}

type liveSessionState struct {
	sessionID  string
	traceID    string
	rootSpanID string
	goal       string
	worker     string
	mode       string
	ledgerHead string
	start      time.Time
	lastTs     time.Time

	planStart  *time.Time
	synthStart *time.Time

	totalIn      int64
	totalOut     int64
	totalCostUSD float64
	hasUsage     bool

	subtasks map[string]*liveSubtaskState
}

type liveSubtaskState struct {
	id             string
	spanID         string
	title          string
	worker         string
	model          string
	start          time.Time
	lastTurnCursor time.Time
	llmSeq         int
	toolSeq        int
	emittedLLM     bool
	pendingTools   []pendingToolSpan
}

func (e *StreamExporter) ingestLoop() {
	defer close(e.spanCh)

	sessions := map[string]*liveSessionState{}

	drainRemaining := func() {
		for {
			select {
			case ev, ok := <-e.evCh:
				if !ok {
					return
				}
				e.handleEvent(sessions, ev)
			default:
				return
			}
		}
	}

	for {
		select {
		case ev, ok := <-e.evCh:
			if !ok {
				e.finalizeOpenSessions(sessions)
				return
			}
			e.handleEvent(sessions, ev)
		case <-e.stopCh:
			drainRemaining()
			e.finalizeOpenSessions(sessions)
			return
		}
	}
}

func (e *StreamExporter) getOrCreateSession(sessions map[string]*liveSessionState, ev trajectory.Event) *liveSessionState {
	sid := ev.SessionID
	if sid == "" {
		sid = "unknown"
	}
	st, ok := sessions[sid]
	if !ok {
		ts := ev.Ts
		if ts.IsZero() {
			ts = time.Now()
		}
		st = &liveSessionState{
			sessionID:  sid,
			traceID:    TraceIDFromSession(sid),
			rootSpanID: SpanIDFrom("session:" + sid),
			start:      ts,
			lastTs:     ts,
			subtasks:   map[string]*liveSubtaskState{},
		}
		sessions[sid] = st
	}
	if !ev.Ts.IsZero() && ev.Ts.After(st.lastTs) {
		st.lastTs = ev.Ts
	}
	return st
}

func (e *StreamExporter) getOrCreateSubtask(sess *liveSessionState, subtaskID string, ts time.Time) *liveSubtaskState {
	st, ok := sess.subtasks[subtaskID]
	if !ok {
		if ts.IsZero() {
			ts = time.Now()
		}
		st = &liveSubtaskState{
			id:             subtaskID,
			spanID:         SpanIDFrom("subtask:" + subtaskID),
			title:          subtaskID,
			worker:         sess.worker,
			start:          ts,
			lastTurnCursor: ts,
		}
		sess.subtasks[subtaskID] = st
	}
	return st
}

func (e *StreamExporter) handleEvent(sessions map[string]*liveSessionState, ev trajectory.Event) {
	e.eventsProcessed.Add(1)
	ts := ev.Ts
	if ts.IsZero() {
		ts = time.Now()
	}
	sess := e.getOrCreateSession(sessions, ev)

	var payloadMap map[string]any
	if len(ev.Payload) > 0 {
		_ = json.Unmarshal(ev.Payload, &payloadMap)
	}
	if head := pickJSONString(payloadMap, "ledger_head", "head"); head != "" {
		sess.ledgerHead = head
	}

	switch ev.Kind {
	case trajectory.GoalReceived:
		sess.start = ts
		if g := pickJSONString(payloadMap, "goal"); g != "" {
			sess.goal = g
		}
		if w := pickJSONString(payloadMap, "worker"); w != "" {
			sess.worker = w
		}
		if m := pickJSONString(payloadMap, "mode", "mode_name"); m != "" {
			sess.mode = m
		}

	case trajectory.PlanRequested:
		t := ts
		sess.planStart = &t

	case trajectory.PlanProposed:
		start := ts
		if sess.planStart != nil {
			start = *sess.planStart
			sess.planStart = nil
		}
		model := firstNonEmpty(pickJSONString(payloadMap, "model", "planner"), sess.worker)
		attrs := []KeyValue{
			Str(AttrOpenInferenceSpanKind, OpenInferenceSpanKindLLM),
			Str(AttrGenAIOperationName, "plan"),
		}
		if model != "" {
			attrs = append(attrs, Str(AttrLLMModelName, model), Str(AttrGenAIRequestModel, model))
		}
		if sess.ledgerHead != "" {
			attrs = append(attrs, Str(AttrLedgerHead, sess.ledgerHead))
		}
		e.enqueueSpan(Span{
			TraceID:           sess.traceID,
			SpanID:            SpanIDFrom("plan:" + sess.sessionID),
			ParentSpanID:      sess.rootSpanID,
			Name:              "plan",
			Kind:              SpanKindClient,
			StartTimeUnixNano: nanos(start),
			EndTimeUnixNano:   nanos(ts),
			Attributes:        attrs,
			Status:            SpanStatus{Code: StatusOK},
		})

	case trajectory.SynthesisStarted:
		t := ts
		sess.synthStart = &t

	case trajectory.SynthesisCompleted:
		start := ts
		if sess.synthStart != nil {
			start = *sess.synthStart
			sess.synthStart = nil
		}
		errMsg := pickJSONString(payloadMap, "error")
		status := SpanStatus{Code: StatusOK}
		attrs := []KeyValue{
			Str(AttrOpenInferenceSpanKind, OpenInferenceSpanKindLLM),
			Str(AttrGenAIOperationName, "synthesize"),
		}
		if sess.worker != "" {
			attrs = append(attrs, Str(AttrLLMModelName, sess.worker), Str(AttrGenAIRequestModel, sess.worker))
		}
		if errMsg != "" {
			redacted := scrubAttrText(errMsg)
			status = SpanStatus{Code: StatusError, Message: redacted}
			attrs = append(attrs, Str(AttrUTAToolError, redacted))
		}
		if sess.ledgerHead != "" {
			attrs = append(attrs, Str(AttrLedgerHead, sess.ledgerHead))
		}
		e.enqueueSpan(Span{
			TraceID:           sess.traceID,
			SpanID:            SpanIDFrom("synthesis:" + sess.sessionID),
			ParentSpanID:      sess.rootSpanID,
			Name:              "synthesis",
			Kind:              SpanKindClient,
			StartTimeUnixNano: nanos(start),
			EndTimeUnixNano:   nanos(ts),
			Attributes:        attrs,
			Status:            status,
		})

	case trajectory.SubtaskStarted:
		if ev.SubtaskID == "" {
			return
		}
		st := e.getOrCreateSubtask(sess, ev.SubtaskID, ts)
		st.start = ts
		st.lastTurnCursor = ts
		if title := pickJSONString(payloadMap, "title"); title != "" {
			st.title = title
		}
		if worker := pickJSONString(payloadMap, "worker"); worker != "" {
			st.worker = worker
		}
		if model := pickJSONString(payloadMap, "model"); model != "" {
			st.model = model
		}

	case trajectory.SubtaskAssistantText:
		if ev.SubtaskID == "" {
			return
		}
		st := e.getOrCreateSubtask(sess, ev.SubtaskID, ts)
		parsed := parseAssistantPayload(ev.Payload)
		if parsed.Model != "" {
			st.model = parsed.Model
		}
		model := firstNonEmpty(parsed.Model, st.model, st.worker, sess.worker)
		turnStart := st.lastTurnCursor
		if ts.Before(turnStart) {
			turnStart = ts
		}
		st.lastTurnCursor = ts
		st.emittedLLM = true
		e.enqueueSpan(makeLLMChildSpan(
			sess.traceID,
			SpanIDFrom(fmt.Sprintf("llm:%s:%d", st.id, st.llmSeq)),
			st.spanID,
			model,
			parsed.Text,
			parsed.TokensIn, parsed.TokensOut, parsed.CostUSD,
			parsed.HasUsage,
			turnStart, ts,
			SpanStatus{Code: StatusOK},
			"",
			sess.ledgerHead,
		))
		st.llmSeq++

	case trajectory.SubtaskToolCall, trajectory.ToolStarted:
		if ev.SubtaskID == "" {
			return
		}
		st := e.getOrCreateSubtask(sess, ev.SubtaskID, ts)
		parsed := parseToolCallPayload(ev.Payload)
		if parsed.Model != "" {
			st.model = parsed.Model
		}
		st.pendingTools = append(st.pendingTools, pendingToolSpan{
			index:    st.toolSeq,
			callID:   parsed.CallID,
			toolName: parsed.ToolName,
			params:   parsed.Params,
			start:    ts,
		})
		st.toolSeq++

	case trajectory.SubtaskToolResult, trajectory.ToolCompleted, trajectory.ToolFailed:
		if ev.SubtaskID == "" {
			return
		}
		st := e.getOrCreateSubtask(sess, ev.SubtaskID, ts)
		parsed := parseToolResultPayload(ev.Payload)
		isErr := parsed.IsError || ev.Kind == trajectory.ToolFailed
		idx := matchLiveTool(st.pendingTools, parsed.CallID, parsed.ToolName)
		if idx >= 0 {
			p := st.pendingTools[idx]
			st.pendingTools = append(st.pendingTools[:idx], st.pendingTools[idx+1:]...)
			e.enqueueSpan(makeToolChildSpan(
				sess.traceID,
				SpanIDFrom(fmt.Sprintf("tool:%s:%d", st.id, p.index)),
				st.spanID,
				p.toolName, p.callID, p.params, parsed.Outcome, parsed.ErrMsg, isErr,
				p.start, ts, sess.ledgerHead,
			))
		} else {
			name := firstNonEmpty(parsed.ToolName, "unknown")
			e.enqueueSpan(makeToolChildSpan(
				sess.traceID,
				SpanIDFrom(fmt.Sprintf("tool:%s:%d", st.id, st.toolSeq)),
				st.spanID,
				name, parsed.CallID, "", parsed.Outcome, parsed.ErrMsg, isErr,
				ts, ts, sess.ledgerHead,
			))
			st.toolSeq++
		}
		if ts.After(st.lastTurnCursor) {
			st.lastTurnCursor = ts
		}

	case trajectory.CapabilityGateDenied:
		parent := sess.rootSpanID
		spanKey := fmt.Sprintf("denied:%s:%d", sess.sessionID, ev.Seq)
		if ev.SubtaskID != "" {
			st := e.getOrCreateSubtask(sess, ev.SubtaskID, ts)
			parent = st.spanID
			spanKey = fmt.Sprintf("tool:%s:%d", st.id, st.toolSeq)
			st.toolSeq++
		}
		parsed := parseToolResultPayload(ev.Payload)
		e.enqueueSpan(makeToolChildSpan(
			sess.traceID,
			SpanIDFrom(spanKey),
			parent,
			firstNonEmpty(parsed.ToolName, "denied_tool"),
			parsed.CallID, "", "denied",
			firstNonEmpty(parsed.ErrMsg, "denied by capability gate"),
			true, ts, ts, sess.ledgerHead,
		))

	case trajectory.JudgeCompleted:
		parent := sess.rootSpanID
		if ev.SubtaskID != "" {
			parent = e.getOrCreateSubtask(sess, ev.SubtaskID, ts).spanID
		}
		parsed := parseAssistantPayload(ev.Payload)
		e.enqueueSpan(makeLLMChildSpan(
			sess.traceID,
			SpanIDFrom(fmt.Sprintf("judge:%s:%d", sess.sessionID, ev.Seq)),
			parent,
			firstNonEmpty(parsed.Model, sess.worker),
			parsed.Text,
			parsed.TokensIn, parsed.TokensOut, parsed.CostUSD,
			parsed.HasUsage,
			ts, ts,
			SpanStatus{Code: StatusOK},
			"",
			sess.ledgerHead,
		))

	case trajectory.SubtaskCompleted, trajectory.SubtaskFailed:
		if ev.SubtaskID == "" {
			return
		}
		st := e.getOrCreateSubtask(sess, ev.SubtaskID, ts)
		statusStr := "completed"
		errMsg := ""
		errKind := ""
		if ev.Kind == trajectory.SubtaskFailed {
			statusStr = "failed"
			errMsg = pickJSONString(payloadMap, "error")
			errKind = pickJSONString(payloadMap, "kind")
		}
		e.finishSubtask(sess, st, ts, statusStr, errMsg, errKind, payloadMap)
		delete(sess.subtasks, ev.SubtaskID)

	case trajectory.RunCompleted, trajectory.RunFailed, trajectory.RunCancelled:
		statusStr := "completed"
		switch ev.Kind {
		case trajectory.RunFailed:
			statusStr = "failed"
		case trajectory.RunCancelled:
			statusStr = "cancelled"
		}
		e.finishSession(sess, ts, statusStr, pickJSONString(payloadMap, "error"))
		delete(sessions, sess.sessionID)
	}
}

func (e *StreamExporter) finishSubtask(
	sess *liveSessionState,
	st *liveSubtaskState,
	endTs time.Time,
	statusStr, errMsg, errKind string,
	payloadMap map[string]any,
) {
	if endTs.Before(st.start) {
		endTs = st.start
	}
	for _, p := range st.pendingTools {
		e.enqueueSpan(makeToolChildSpan(
			sess.traceID,
			SpanIDFrom(fmt.Sprintf("tool:%s:%d", st.id, p.index)),
			st.spanID,
			p.toolName, p.callID, p.params, "", errMsg, statusStr == "failed",
			p.start, endTs, sess.ledgerHead,
		))
	}
	st.pendingTools = nil

	var tokensIn, tokensOut, cents int64
	var costUSD float64
	hasUsage := false
	if v, ok := pickJSONInt64(payloadMap, "tokens_in"); ok {
		tokensIn = v
		hasUsage = true
	}
	if v, ok := pickJSONInt64(payloadMap, "tokens_out"); ok {
		tokensOut = v
		hasUsage = true
	}
	if v, ok := pickJSONInt64(payloadMap, "usd_cents"); ok {
		cents = v
	}
	if v, ok := pickJSONFloat64(payloadMap, "exact_usd", "usd", "cost_usd"); ok && v > 0 {
		costUSD = v
		hasUsage = true
	} else if cents > 0 {
		costUSD = float64(cents) / 100.0
		hasUsage = true
	}
	if hasUsage {
		sess.hasUsage = true
		sess.totalIn += tokensIn
		sess.totalOut += tokensOut
		sess.totalCostUSD += costUSD
	}

	isExternalTool := strings.HasPrefix(st.worker, "tool:")
	if !isExternalTool && (!st.emittedLLM || hasUsage) {
		model := firstNonEmpty(pickJSONString(payloadMap, "model"), st.model, st.worker, sess.worker)
		llmStatus := statusFor(statusStr)
		redactedErr := ""
		if errMsg != "" {
			redactedErr = scrubAttrText(errMsg)
			llmStatus.Message = redactedErr
		}
		turnStart := st.start
		if st.emittedLLM && !st.lastTurnCursor.Before(st.start) {
			turnStart = st.lastTurnCursor
		}
		e.enqueueSpan(makeLLMChildSpan(
			sess.traceID,
			SpanIDFrom(fmt.Sprintf("llm:%s:%d", st.id, st.llmSeq)),
			st.spanID,
			model,
			"",
			tokensIn, tokensOut, costUSD,
			hasUsage,
			turnStart, endTs,
			llmStatus,
			redactedErr,
			sess.ledgerHead,
		))
		st.llmSeq++
	}

	oiKind := OpenInferenceSpanKindAgent
	if isExternalTool {
		oiKind = OpenInferenceSpanKindTool
	}
	attrs := []KeyValue{
		Str(AttrOpenInferenceSpanKind, oiKind),
		Str(AttrGenAIOperationName, "execute_task"),
		Str(AttrGenAIAgentName, firstNonEmpty(st.worker, sess.worker)),
		Str("uta.subtask.id", st.id),
		Str("uta.subtask.status", statusStr),
	}
	status := statusFor(statusStr)
	if errMsg != "" {
		redacted := scrubAttrText(errMsg)
		status.Message = redacted
		attrs = append(attrs, Str(AttrUTAToolError, redacted))
		if errKind != "" {
			attrs = append(attrs, Str("uta.subtask.error_kind", errKind))
		}
	}
	if hasUsage {
		if cents > 0 {
			attrs = append(attrs, Int("uta.usage.usd_cents", cents))
		}
		attrs = append(attrs, usageAttributes(tokensIn, tokensOut, costUSD)...)
	}
	if sess.ledgerHead != "" {
		attrs = append(attrs, Str(AttrLedgerHead, sess.ledgerHead))
	}

	e.enqueueSpan(Span{
		TraceID:           sess.traceID,
		SpanID:            st.spanID,
		ParentSpanID:      sess.rootSpanID,
		Name:              "subtask " + st.title,
		Kind:              SpanKindInternal,
		StartTimeUnixNano: nanos(st.start),
		EndTimeUnixNano:   nanos(endTs),
		Attributes:        attrs,
		Status:            status,
	})
}

func (e *StreamExporter) finishSession(sess *liveSessionState, endTs time.Time, statusStr, errMsg string) {
	if endTs.Before(sess.start) {
		endTs = sess.start
	}
	for id, st := range sess.subtasks {
		e.finishSubtask(sess, st, endTs, statusStr, errMsg, "", nil)
		delete(sess.subtasks, id)
	}
	attrs := []KeyValue{
		Str(AttrOpenInferenceSpanKind, OpenInferenceSpanKindAgent),
		Str(AttrGenAIOperationName, "invoke_agent"),
		Str(AttrGenAIAgentName, "uta"),
		Str("uta.session.id", sess.sessionID),
		Str("uta.session.goal", scrubAttrText(sess.goal)),
		Str("uta.session.status", statusStr),
		Str("uta.worker", sess.worker),
	}
	if sess.mode != "" {
		attrs = append(attrs, Str("uta.mode", sess.mode))
	}
	if sess.hasUsage {
		attrs = append(attrs, usageAttributes(sess.totalIn, sess.totalOut, sess.totalCostUSD)...)
	}
	if sess.ledgerHead != "" {
		attrs = append(attrs, Str(AttrLedgerHead, sess.ledgerHead))
	}
	status := statusFor(statusStr)
	if errMsg != "" {
		redacted := scrubAttrText(errMsg)
		status.Message = redacted
		attrs = append(attrs, Str(AttrUTAToolError, redacted))
	}
	e.enqueueSpan(Span{
		TraceID:           sess.traceID,
		SpanID:            sess.rootSpanID,
		Name:              "invoke_agent uta",
		Kind:              SpanKindInternal,
		StartTimeUnixNano: nanos(sess.start),
		EndTimeUnixNano:   nanos(endTs),
		Attributes:        attrs,
		Status:            status,
	})
}

func (e *StreamExporter) finalizeOpenSessions(sessions map[string]*liveSessionState) {
	for id, sess := range sessions {
		e.finishSession(sess, sess.lastTs, "running", "")
		delete(sessions, id)
	}
}

func matchLiveTool(pending []pendingToolSpan, callID, toolName string) int {
	if callID != "" {
		for i := range pending {
			if pending[i].callID == callID {
				return i
			}
		}
	}
	if toolName != "" {
		for i := range pending {
			if pending[i].toolName == toolName {
				return i
			}
		}
	}
	if len(pending) > 0 {
		return 0
	}
	return -1
}

func (e *StreamExporter) flushLoop() {
	defer close(e.doneCh)

	ticker := time.NewTicker(e.cfg.FlushInterval)
	defer ticker.Stop()

	batch := make([]Span, 0, e.cfg.BatchSize)
	send := func(ctx context.Context) error {
		if len(batch) == 0 {
			return nil
		}
		err := e.postBatch(ctx, batch)
		batch = batch[:0]
		if err != nil {
			e.exportErrors.Add(1)
			if e.cfg.OnError != nil {
				e.cfg.OnError(err)
			}
		}
		return err
	}

	for {
		select {
		case sp, ok := <-e.spanCh:
			if !ok {
				if len(batch) > 0 {
					ctx, cancel := context.WithTimeout(context.Background(), e.cfg.HTTPTimeout)
					err := send(ctx)
					cancel()
					if err != nil {
						e.closeMu.Lock()
						e.closeErr = err
						e.closeMu.Unlock()
					}
				}
				return
			}
			batch = append(batch, sp)
			if len(batch) >= e.cfg.BatchSize {
				ctx, cancel := context.WithTimeout(context.Background(), e.cfg.HTTPTimeout)
				_ = send(ctx)
				cancel()
			}

		case <-ticker.C:
			if len(batch) > 0 {
				ctx, cancel := context.WithTimeout(context.Background(), e.cfg.HTTPTimeout)
				_ = send(ctx)
				cancel()
			}

		case req := <-e.flushCh:
			// Drain any spans already sitting in spanCh before flushing.
			var firstErr error
		drain:
			for {
				select {
				case sp, ok := <-e.spanCh:
					if !ok {
						if err := send(req.ctx); err != nil && firstErr == nil {
							firstErr = err
						}
						req.done <- firstErr
						return
					}
					batch = append(batch, sp)
					if len(batch) >= e.cfg.BatchSize {
						if err := send(req.ctx); err != nil && firstErr == nil {
							firstErr = err
						}
					}
				default:
					break drain
				}
			}
			if err := send(req.ctx); err != nil && firstErr == nil {
				firstErr = err
			}
			req.done <- firstErr
		}
	}
}

func (e *StreamExporter) postBatch(ctx context.Context, spans []Span) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), e.cfg.HTTPTimeout)
		defer cancel()
	}
	doc := wrapResourceSpans(spans)
	body, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("otel stream: marshal batch: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("otel stream: create request: %w", err)
	}
	for k, v := range e.cfg.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("otel stream: post %s: %w", e.cfg.Endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("otel stream: collector returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	e.batchesSent.Add(1)
	e.spansExported.Add(uint64(len(spans)))
	return nil
}
