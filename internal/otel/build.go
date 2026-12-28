package otel

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/version"
)

const maxSpanTextLen = 512

// BuildTrace converts one uta session (row + subtasks + trajectory
// events) into a hierarchical OTLP trace carrying both OTel GenAI semantic
// conventions and OpenInference attributes:
//
//	invoke_agent uta                 <- root AGENT span, whole session
//	├─ plan                          <- LLM span (plan_requested .. plan_proposed)
//	├─ subtask <title>               <- AGENT span per dispatched subtask
//	│   ├─ llm <model>               <- per-LLM-call child span (openinference.span.kind=LLM)
//	│   ├─ tool <name>               <- per-tool-call child span (openinference.span.kind=TOOL)
//	│   └─ events: tool calls, gate outcomes
//	├─ ...
//	└─ synthesis                     <- LLM span (synthesis_started .. synthesis_completed)
//
// rootAttrs are appended to the session span. The CLI uses them for the
// ledger head (see LedgerAttributes), which makes the telemetry backend an
// independent witness of what the session's event chain ended in.
func BuildTrace(sess store.Session, subtasks []store.Subtask, events []store.EventRow, rootAttrs ...KeyValue) ExportTraceServiceRequest {
	traceID := TraceIDFromSession(sess.ID)
	rootSpanID := SpanIDFrom("session:" + sess.ID)
	ledgerHead := findStringAttr(rootAttrs, AttrLedgerHead)

	start, end := sessionWindow(sess, events)
	redactedGoal := scrubAttrText(sess.Goal)

	var totalIn, totalOut int64
	var totalCostUSD float64
	var hasUsage bool
	for _, st := range subtasks {
		if u, ok := usageFromMeta(st.MetaJSON); ok {
			hasUsage = true
			totalIn += u.TokensIn
			totalOut += u.TokensOut
			totalCostUSD += u.CostUSD()
		}
	}

	root := Span{
		TraceID:           traceID,
		SpanID:            rootSpanID,
		Name:              "invoke_agent uta",
		Kind:              SpanKindInternal,
		StartTimeUnixNano: nanos(start),
		EndTimeUnixNano:   nanos(end),
		Attributes: []KeyValue{
			Str(AttrOpenInferenceSpanKind, OpenInferenceSpanKindAgent),
			Str(AttrGenAIOperationName, "invoke_agent"),
			Str(AttrGenAIAgentName, "uta"),
			Str("uta.session.id", sess.ID),
			Str("uta.session.goal", redactedGoal),
			Str("uta.session.status", sess.Status),
			Str("uta.worker", sess.Worker),
		},
		Status: statusFor(sess.Status),
	}
	if sess.ModeName != "" {
		root.Attributes = append(root.Attributes, Str("uta.mode", sess.ModeName))
	}
	if hasUsage {
		root.Attributes = append(root.Attributes, usageAttributes(totalIn, totalOut, totalCostUSD)...)
	}
	root.Attributes = append(root.Attributes, rootAttrs...)

	spans := []Span{root}
	spans = append(spans, phaseSpans(sess, events, traceID, rootSpanID, ledgerHead)...)
	spans = append(spans, subtaskSpans(sess, subtasks, events, traceID, rootSpanID, ledgerHead)...)

	return wrapResourceSpans(spans)
}

func wrapResourceSpans(spans []Span) ExportTraceServiceRequest {
	return ExportTraceServiceRequest{
		ResourceSpans: []ResourceSpans{{
			Resource: Resource{Attributes: []KeyValue{
				Str("service.name", "uta"),
				Str("service.version", version.Version),
			}},
			ScopeSpans: []ScopeSpans{{
				Scope: Scope{Name: "github.com/unleashtheagents/uta", Version: version.Version},
				Spans: spans,
			}},
		}},
	}
}

// sessionWindow is [first event ts, last event ts]; falls back to the
// session row's timestamps when the trajectory is empty.
func sessionWindow(sess store.Session, events []store.EventRow) (time.Time, time.Time) {
	if len(events) > 0 {
		return events[0].Ts, events[len(events)-1].Ts
	}
	start := sess.CreatedAt
	end := start
	if sess.CompletedAt != nil {
		end = *sess.CompletedAt
	}
	return start, end
}

// phaseSpans extracts the planner and synthesis windows from the event
// stream. Either may be absent (preset subtasks skip planning;
// SkipSynthesis runs have no synthesis window).
func phaseSpans(sess store.Session, events []store.EventRow, traceID, rootSpanID, ledgerHead string) []Span {
	var out []Span
	if span, ok := windowSpan(events, "plan_requested", "plan_proposed", "plan",
		sess.ID, traceID, rootSpanID); ok {
		model := sess.Planner
		if model == "" {
			model = sess.Worker
		}
		span.Kind = SpanKindClient
		span.Attributes = append(span.Attributes,
			Str(AttrOpenInferenceSpanKind, OpenInferenceSpanKindLLM),
			Str(AttrGenAIOperationName, "plan"),
		)
		if model != "" {
			span.Attributes = append(span.Attributes,
				Str(AttrLLMModelName, model),
				Str(AttrGenAIRequestModel, model),
			)
		}
		if ledgerHead != "" {
			span.Attributes = append(span.Attributes, Str(AttrLedgerHead, ledgerHead))
		}
		out = append(out, span)
	}
	if span, ok := windowSpan(events, "synthesis_started", "synthesis_completed", "synthesis",
		sess.ID, traceID, rootSpanID); ok {
		span.Kind = SpanKindClient
		span.Attributes = append(span.Attributes,
			Str(AttrOpenInferenceSpanKind, OpenInferenceSpanKindLLM),
			Str(AttrGenAIOperationName, "synthesize"),
		)
		if sess.Worker != "" {
			span.Attributes = append(span.Attributes,
				Str(AttrLLMModelName, sess.Worker),
				Str(AttrGenAIRequestModel, sess.Worker),
			)
		}
		if ledgerHead != "" {
			span.Attributes = append(span.Attributes, Str(AttrLedgerHead, ledgerHead))
		}
		out = append(out, span)
	}
	return out
}

// windowSpan builds a span covering the first startKind .. first
// endKind-after-it pair. ok=false when either edge is missing.
func windowSpan(events []store.EventRow, startKind, endKind, name, sessionID, traceID, parent string) (Span, bool) {
	var start, end *time.Time
	for i := range events {
		if events[i].Kind == startKind && start == nil {
			start = &events[i].Ts
			continue
		}
		if events[i].Kind == endKind && start != nil {
			end = &events[i].Ts
			break
		}
	}
	if start == nil || end == nil {
		return Span{}, false
	}
	return Span{
		TraceID:           traceID,
		SpanID:            SpanIDFrom(name + ":" + sessionID),
		ParentSpanID:      parent,
		Name:              name,
		Kind:              SpanKindInternal,
		StartTimeUnixNano: nanos(*start),
		EndTimeUnixNano:   nanos(*end),
		Status:            SpanStatus{Code: StatusOK},
	}, true
}

// subtaskSpans renders one AGENT span per dispatched subtask row plus
// hierarchical per-LLM-call (LLM) and per-tool-call (TOOL) child spans.
func subtaskSpans(sess store.Session, subtasks []store.Subtask, events []store.EventRow, traceID, rootSpanID, ledgerHead string) []Span {
	eventsBySubtask := map[string][]store.EventRow{}
	for _, ev := range events {
		if ev.SubtaskID != "" {
			eventsBySubtask[ev.SubtaskID] = append(eventsBySubtask[ev.SubtaskID], ev)
		}
	}

	var out []Span
	for _, st := range subtasks {
		if st.StartedAt == nil {
			continue // never dispatched (skipped DAG nodes)
		}
		end := *st.StartedAt
		if st.CompletedAt != nil && !st.CompletedAt.Before(*st.StartedAt) {
			end = *st.CompletedAt
		}
		subtaskSpanID := SpanIDFrom("subtask:" + st.ID)
		isExternalTool := strings.HasPrefix(st.Worker, "tool:")
		oiKind := OpenInferenceSpanKindAgent
		if isExternalTool {
			oiKind = OpenInferenceSpanKindTool
		}

		span := Span{
			TraceID:           traceID,
			SpanID:            subtaskSpanID,
			ParentSpanID:      rootSpanID,
			Name:              "subtask " + st.Title,
			Kind:              SpanKindInternal,
			StartTimeUnixNano: nanos(*st.StartedAt),
			EndTimeUnixNano:   nanos(end),
			Attributes: []KeyValue{
				Str(AttrOpenInferenceSpanKind, oiKind),
				Str(AttrGenAIOperationName, "execute_task"),
				Str(AttrGenAIAgentName, st.Worker),
				Str("uta.subtask.id", st.ID),
				Str("uta.subtask.status", st.Status),
			},
			Status: statusFor(st.Status),
		}
		if st.Error != "" {
			redactedErr := scrubAttrText(st.Error)
			span.Status.Message = redactedErr
			span.Attributes = append(span.Attributes,
				Str("uta.subtask.error_kind", st.ErrorKind),
				Str(AttrUTAToolError, redactedErr),
			)
		}
		usage, hasUsage := usageFromMeta(st.MetaJSON)
		if hasUsage {
			span.Attributes = append(span.Attributes,
				Int("uta.usage.usd_cents", usage.USDCents),
			)
			span.Attributes = append(span.Attributes, usageAttributes(usage.TokensIn, usage.TokensOut, usage.CostUSD())...)
		}
		if ledgerHead != "" {
			span.Attributes = append(span.Attributes, Str(AttrLedgerHead, ledgerHead))
		}

		stEvents := eventsBySubtask[st.ID]
		for _, ev := range stEvents {
			if isSubtaskPointEvent(ev.Kind) {
				span.Events = append(span.Events, SpanEvent{
					TimeUnixNano: nanos(ev.Ts),
					Name:         ev.Kind,
				})
			}
		}

		out = append(out, span)

		children := buildSubtaskChildSpans(st, *st.StartedAt, end, stEvents, usage, hasUsage, traceID, subtaskSpanID, ledgerHead)
		out = append(out, children...)
	}
	return out
}

func isSubtaskPointEvent(kind string) bool {
	switch kind {
	case "subtask_tool_call", "subtask_tool_result", "gate_started", "gate_passed",
		"gate_failed", "capability_gate_denied", "budget_warning",
		"hitl_requested", "hitl_approved", "hitl_denied":
		return true
	default:
		return false
	}
}

type pendingToolSpan struct {
	index    int
	callID   string
	toolName string
	params   string
	start    time.Time
}

func buildSubtaskChildSpans(
	st store.Subtask,
	subtaskStart, subtaskEnd time.Time,
	events []store.EventRow,
	usage subtaskUsage,
	hasUsage bool,
	traceID, parentSpanID, ledgerHead string,
) []Span {
	var children []Span
	var llmSpans []Span
	var pendingTools []pendingToolSpan
	toolSeq := 0
	llmSeq := 0
	lastTurnCursor := subtaskStart
	observedModel := ""

	closePendingTool := func(idx int, endTs time.Time, outcome, errMsg string, isErr bool) {
		p := pendingTools[idx]
		pendingTools = append(pendingTools[:idx], pendingTools[idx+1:]...)
		if endTs.Before(p.start) {
			endTs = p.start
		}
		children = append(children, makeToolChildSpan(
			traceID,
			SpanIDFrom(fmt.Sprintf("tool:%s:%d", st.ID, p.index)),
			parentSpanID,
			p.toolName, p.callID, p.params, outcome, errMsg, isErr,
			p.start, endTs, ledgerHead,
		))
	}

	matchPendingTool := func(callID, toolName string) int {
		if callID != "" {
			for i := range pendingTools {
				if pendingTools[i].callID == callID {
					return i
				}
			}
		}
		if toolName != "" {
			for i := range pendingTools {
				if pendingTools[i].toolName == toolName {
					return i
				}
			}
		}
		if len(pendingTools) > 0 {
			return 0
		}
		return -1
	}

	for _, ev := range events {
		switch ev.Kind {
		case "subtask_assistant_text":
			parsed := parseAssistantPayload(ev.Payload)
			model := firstNonEmpty(parsed.Model, observedModel, usage.Model, st.Worker)
			if parsed.Model != "" {
				observedModel = parsed.Model
			}
			turnStart := lastTurnCursor
			turnEnd := ev.Ts
			if turnEnd.Before(turnStart) {
				turnStart = turnEnd
			}
			lastTurnCursor = turnEnd

			llmSpans = append(llmSpans, makeLLMChildSpan(
				traceID,
				SpanIDFrom(fmt.Sprintf("llm:%s:%d", st.ID, llmSeq)),
				parentSpanID,
				model,
				parsed.Text,
				parsed.TokensIn, parsed.TokensOut, parsed.CostUSD,
				parsed.HasUsage,
				turnStart, turnEnd,
				SpanStatus{Code: StatusOK},
				"",
				ledgerHead,
			))
			llmSeq++

		case "subtask_tool_call":
			parsed := parseToolCallPayload(ev.Payload)
			if parsed.Model != "" {
				observedModel = parsed.Model
			}
			pendingTools = append(pendingTools, pendingToolSpan{
				index:    toolSeq,
				callID:   parsed.CallID,
				toolName: parsed.ToolName,
				params:   parsed.Params,
				start:    ev.Ts,
			})
			toolSeq++

		case "subtask_tool_result":
			parsed := parseToolResultPayload(ev.Payload)
			if idx := matchPendingTool(parsed.CallID, parsed.ToolName); idx >= 0 {
				closePendingTool(idx, ev.Ts, parsed.Outcome, parsed.ErrMsg, parsed.IsError)
			} else {
				name := firstNonEmpty(parsed.ToolName, "unknown")
				children = append(children, makeToolChildSpan(
					traceID,
					SpanIDFrom(fmt.Sprintf("tool:%s:%d", st.ID, toolSeq)),
					parentSpanID,
					name, parsed.CallID, "", parsed.Outcome, parsed.ErrMsg, parsed.IsError,
					ev.Ts, ev.Ts, ledgerHead,
				))
				toolSeq++
			}
			if ev.Ts.After(lastTurnCursor) {
				lastTurnCursor = ev.Ts
			}

		case "tool_started":
			parsed := parseToolCallPayload(ev.Payload)
			pendingTools = append(pendingTools, pendingToolSpan{
				index:    toolSeq,
				callID:   parsed.CallID,
				toolName: parsed.ToolName,
				params:   parsed.Params,
				start:    ev.Ts,
			})
			toolSeq++

		case "tool_completed", "tool_failed":
			parsed := parseToolResultPayload(ev.Payload)
			isErr := parsed.IsError || ev.Kind == "tool_failed"
			if idx := matchPendingTool(parsed.CallID, parsed.ToolName); idx >= 0 {
				closePendingTool(idx, ev.Ts, parsed.Outcome, parsed.ErrMsg, isErr)
			} else {
				name := firstNonEmpty(parsed.ToolName, strings.TrimPrefix(st.Worker, "tool:"), "tool")
				children = append(children, makeToolChildSpan(
					traceID,
					SpanIDFrom(fmt.Sprintf("tool:%s:%d", st.ID, toolSeq)),
					parentSpanID,
					name, parsed.CallID, "", parsed.Outcome, parsed.ErrMsg, isErr,
					ev.Ts, ev.Ts, ledgerHead,
				))
				toolSeq++
			}

		case "capability_gate_denied":
			parsed := parseToolResultPayload(ev.Payload)
			name := firstNonEmpty(parsed.ToolName, "denied_tool")
			errMsg := firstNonEmpty(parsed.ErrMsg, "denied by capability gate")
			children = append(children, makeToolChildSpan(
				traceID,
				SpanIDFrom(fmt.Sprintf("tool:%s:%d", st.ID, toolSeq)),
				parentSpanID,
				name, parsed.CallID, "", "denied", errMsg, true,
				ev.Ts, ev.Ts, ledgerHead,
			))
			toolSeq++

		case "judge_completed":
			parsed := parseAssistantPayload(ev.Payload)
			model := firstNonEmpty(parsed.Model, observedModel, usage.Model, st.Worker)
			children = append(children, makeLLMChildSpan(
				traceID,
				SpanIDFrom(fmt.Sprintf("judge:%s:%d", st.ID, ev.Seq)),
				parentSpanID,
				model,
				parsed.Text,
				parsed.TokensIn, parsed.TokensOut, parsed.CostUSD,
				parsed.HasUsage,
				ev.Ts, ev.Ts,
				SpanStatus{Code: StatusOK},
				"",
				ledgerHead,
			))
		}
	}

	// Close any tool calls that never saw an explicit result event.
	for len(pendingTools) > 0 {
		closePendingTool(0, subtaskEnd, "", scrubAttrText(st.Error), st.Status == "failed")
	}

	isExternalTool := strings.HasPrefix(st.Worker, "tool:")
	if len(llmSpans) > 0 {
		// If per-turn usage wasn't reported on assistant_text events, attribute
		// the subtask's rolled-up token/cost usage onto the final LLM turn span
		// so downstream totals (Langfuse/Phoenix) match without double counting.
		anyTurnUsage := false
		for _, s := range llmSpans {
			if _, ok := findIntAttr(s.Attributes, AttrLLMTokenCountTotal); ok {
				anyTurnUsage = true
				break
			}
		}
		if hasUsage && !anyTurnUsage {
			last := &llmSpans[len(llmSpans)-1]
			last.Attributes = append(last.Attributes, usageAttributes(usage.TokensIn, usage.TokensOut, usage.CostUSD())...)
		}
		if st.Status == "failed" && st.Error != "" {
			last := &llmSpans[len(llmSpans)-1]
			redactedErr := scrubAttrText(st.Error)
			last.Status = SpanStatus{Code: StatusError, Message: redactedErr}
			last.Attributes = append(last.Attributes, Str(AttrUTAToolError, redactedErr))
		}
		children = append(llmSpans, children...)
	} else if !isExternalTool {
		// Emit a single LLM child span for the subtask's provider invocation.
		model := firstNonEmpty(observedModel, usage.Model, st.Worker)
		status := statusFor(st.Status)
		redactedErr := ""
		if st.Error != "" {
			redactedErr = scrubAttrText(st.Error)
			status.Message = redactedErr
		}
		llmSpan := makeLLMChildSpan(
			traceID,
			SpanIDFrom(fmt.Sprintf("llm:%s:0", st.ID)),
			parentSpanID,
			model,
			scrubAttrText(st.ResultText),
			usage.TokensIn, usage.TokensOut, usage.CostUSD(),
			hasUsage,
			subtaskStart, subtaskEnd,
			status,
			redactedErr,
			ledgerHead,
		)
		children = append([]Span{llmSpan}, children...)
	}

	return children
}

func makeLLMChildSpan(
	traceID, spanID, parentSpanID, model, outputText string,
	tokensIn, tokensOut int64,
	costUSD float64,
	hasUsage bool,
	start, end time.Time,
	status SpanStatus,
	errMsg string,
	ledgerHead string,
) Span {
	if end.Before(start) {
		end = start
	}
	name := "llm"
	if model != "" {
		name = "llm " + model
	}
	attrs := []KeyValue{
		Str(AttrOpenInferenceSpanKind, OpenInferenceSpanKindLLM),
		Str(AttrGenAIOperationName, "chat"),
	}
	if model != "" {
		attrs = append(attrs,
			Str(AttrLLMModelName, model),
			Str(AttrGenAIRequestModel, model),
			Str(AttrGenAIResponseModel, model),
		)
	}
	if hasUsage {
		attrs = append(attrs, usageAttributes(tokensIn, tokensOut, costUSD)...)
	}
	if outputText != "" {
		attrs = append(attrs, Str(AttrOutputValue, scrubAttrText(outputText)))
	}
	if errMsg != "" {
		attrs = append(attrs, Str(AttrUTAToolError, scrubAttrText(errMsg)))
	}
	if ledgerHead != "" {
		attrs = append(attrs, Str(AttrLedgerHead, ledgerHead))
	}
	return Span{
		TraceID:           traceID,
		SpanID:            spanID,
		ParentSpanID:      parentSpanID,
		Name:              name,
		Kind:              SpanKindClient,
		StartTimeUnixNano: nanos(start),
		EndTimeUnixNano:   nanos(end),
		Attributes:        attrs,
		Status:            status,
	}
}

func makeToolChildSpan(
	traceID, spanID, parentSpanID, toolName, callID, params, outcome, errMsg string,
	isError bool,
	start, end time.Time,
	ledgerHead string,
) Span {
	if end.Before(start) {
		end = start
	}
	toolName = firstNonEmpty(toolName, "unknown")
	attrs := []KeyValue{
		Str(AttrOpenInferenceSpanKind, OpenInferenceSpanKindTool),
		Str(AttrGenAIOperationName, "execute_tool"),
		Str(AttrToolName, toolName),
		Str(AttrGenAIToolName, toolName),
	}
	if callID != "" {
		attrs = append(attrs, Str(AttrGenAIToolCallID, callID))
	}
	if params != "" {
		attrs = append(attrs, Str(AttrToolParameters, scrubAttrText(params)))
	}
	status := SpanStatus{Code: StatusOK}
	if outcome != "" {
		redactedOutcome := scrubAttrText(outcome)
		attrs = append(attrs,
			Str(AttrUTAToolOutcome, redactedOutcome),
			Str(AttrOutputValue, redactedOutcome),
		)
	}
	if isError {
		redactedErr := scrubAttrText(firstNonEmpty(errMsg, outcome, "tool error"))
		status = SpanStatus{Code: StatusError, Message: redactedErr}
		attrs = append(attrs, Str(AttrUTAToolError, redactedErr))
		if outcome == "" {
			attrs = append(attrs, Str(AttrUTAToolOutcome, "error"))
		}
	} else if outcome == "" {
		attrs = append(attrs, Str(AttrUTAToolOutcome, "ok"))
	}
	if ledgerHead != "" {
		attrs = append(attrs, Str(AttrLedgerHead, ledgerHead))
	}
	return Span{
		TraceID:           traceID,
		SpanID:            spanID,
		ParentSpanID:      parentSpanID,
		Name:              "tool " + toolName,
		Kind:              SpanKindInternal,
		StartTimeUnixNano: nanos(start),
		EndTimeUnixNano:   nanos(end),
		Attributes:        attrs,
		Status:            status,
	}
}

func usageAttributes(in, out int64, costUSD float64) []KeyValue {
	attrs := []KeyValue{
		Int(AttrGenAIInputTokens, in),
		Int(AttrGenAIOutputTokens, out),
		Int(AttrLLMTokenCountPrompt, in),
		Int(AttrLLMTokenCountCompletion, out),
		Int(AttrLLMTokenCountTotal, in+out),
	}
	if costUSD > 0 {
		attrs = append(attrs,
			Float(AttrUTACostUSD, costUSD),
			Float(AttrLLMCostTotal, costUSD),
		)
	}
	return attrs
}

type subtaskUsage struct {
	TokensIn  int64
	TokensOut int64
	USDCents  int64
	ExactUSD  float64
	Model     string
}

func (u subtaskUsage) CostUSD() float64 {
	if u.ExactUSD > 0 {
		return u.ExactUSD
	}
	if u.USDCents > 0 {
		return float64(u.USDCents) / 100.0
	}
	return 0
}

// usageFromMeta reads the tokens_in/tokens_out/usd_cents/usd fields the
// supervisor stores in subtask meta_json. ok=false for rows from before
// usage persistence (meta "{}").
func usageFromMeta(meta string) (subtaskUsage, bool) {
	if meta == "" || meta == "{}" {
		return subtaskUsage{}, false
	}
	var m struct {
		In       *int64   `json:"tokens_in"`
		Out      *int64   `json:"tokens_out"`
		Cents    *int64   `json:"usd_cents"`
		USD      *float64 `json:"usd"`
		ExactUSD *float64 `json:"exact_usd"`
		Model    string   `json:"model"`
	}
	if err := json.Unmarshal([]byte(meta), &m); err != nil || m.In == nil {
		return subtaskUsage{}, false
	}
	u := subtaskUsage{TokensIn: *m.In, Model: strings.TrimSpace(m.Model)}
	if m.Out != nil {
		u.TokensOut = *m.Out
	}
	if m.Cents != nil {
		u.USDCents = *m.Cents
	}
	if m.USD != nil && *m.USD > 0 {
		u.ExactUSD = *m.USD
	} else if m.ExactUSD != nil && *m.ExactUSD > 0 {
		u.ExactUSD = *m.ExactUSD
	}
	return u, true
}

type parsedAssistant struct {
	Model     string
	Text      string
	TokensIn  int64
	TokensOut int64
	CostUSD   float64
	HasUsage  bool
}

func parseAssistantPayload(raw json.RawMessage) parsedAssistant {
	if len(raw) == 0 {
		return parsedAssistant{}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return parsedAssistant{}
	}
	p := parsedAssistant{
		Model: pickJSONString(m, "model", "model_name"),
		Text:  pickJSONString(m, "text", "content", "rationale", "summary"),
	}
	if in, ok := pickJSONInt64(m, "tokens_in", "input_tokens", "prompt_tokens"); ok {
		p.TokensIn = in
		p.HasUsage = true
	}
	if out, ok := pickJSONInt64(m, "tokens_out", "output_tokens", "completion_tokens"); ok {
		p.TokensOut = out
		p.HasUsage = true
	}
	if usd, ok := pickJSONFloat64(m, "exact_usd", "cost_usd", "usd"); ok && usd > 0 {
		p.CostUSD = usd
	} else if cents, ok := pickJSONInt64(m, "usd_cents"); ok && cents > 0 {
		p.CostUSD = float64(cents) / 100.0
	}
	return p
}

type parsedToolCall struct {
	CallID   string
	ToolName string
	Params   string
	Model    string
}

func parseToolCallPayload(raw json.RawMessage) parsedToolCall {
	if len(raw) == 0 {
		return parsedToolCall{ToolName: "unknown"}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return parsedToolCall{ToolName: "unknown"}
	}
	name := pickJSONString(m, "tool_name", "name", "tool")
	if name == "" {
		if fn, ok := m["function"].(map[string]any); ok {
			name = pickJSONString(fn, "name")
		}
	}
	if name == "" {
		name = "unknown"
	}
	callID := pickJSONString(m, "id", "tool_use_id", "tool_call_id", "call_id")
	model := pickJSONString(m, "model")

	var params string
	for _, k := range []string{"arguments", "input", "args", "cmd"} {
		if v, exists := m[k]; exists && v != nil {
			params = compactJSONValue(v)
			if params != "" {
				break
			}
		}
	}
	return parsedToolCall{
		CallID:   callID,
		ToolName: name,
		Params:   params,
		Model:    model,
	}
}

type parsedToolResult struct {
	CallID   string
	ToolName string
	Outcome  string
	ErrMsg   string
	IsError  bool
}

func parseToolResultPayload(raw json.RawMessage) parsedToolResult {
	if len(raw) == 0 {
		return parsedToolResult{}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return parsedToolResult{}
	}
	p := parsedToolResult{
		CallID:   pickJSONString(m, "tool_use_id", "tool_call_id", "id", "call_id"),
		ToolName: pickJSONString(m, "tool_name", "name", "tool"),
		ErrMsg:   pickJSONString(m, "error", "reason"),
	}
	for _, k := range []string{"output", "content", "result", "summary"} {
		if v, exists := m[k]; exists && v != nil {
			p.Outcome = compactJSONValue(v)
			if p.Outcome != "" {
				break
			}
		}
	}
	if b, ok := m["is_error"].(bool); ok && b {
		p.IsError = true
	}
	if st := strings.ToLower(pickJSONString(m, "status")); st == "error" || st == "failed" || st == "denied" {
		p.IsError = true
	}
	if p.ErrMsg != "" {
		p.IsError = true
	}
	if exitCode, ok := pickJSONInt64(m, "exit"); ok && exitCode != 0 {
		p.IsError = true
		if p.ErrMsg == "" {
			p.ErrMsg = fmt.Sprintf("exit status %d", exitCode)
		}
	}
	return p
}

func pickJSONString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok {
				s = strings.TrimSpace(s)
				if s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func pickJSONInt64(m map[string]any, keys ...string) (int64, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			switch n := v.(type) {
			case float64:
				return int64(n), true
			case int64:
				return n, true
			case int:
				return int64(n), true
			}
		}
	}
	return 0, false
}

func pickJSONFloat64(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if f, ok := v.(float64); ok {
				return f, true
			}
		}
	}
	return 0, false
}

func compactJSONValue(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return ""
		}
		s := strings.TrimSpace(string(b))
		if s == "null" || s == "{}" || s == `""` {
			return ""
		}
		return s
	}
}

func scrubAttrText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	clean, _ := redact.String(s)
	if len(clean) > maxSpanTextLen {
		return clean[:maxSpanTextLen] + "…"
	}
	return clean
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func findStringAttr(attrs []KeyValue, key string) string {
	for _, kv := range attrs {
		if kv.Key == key && kv.Value.StringValue != nil {
			return *kv.Value.StringValue
		}
	}
	return ""
}

func findIntAttr(attrs []KeyValue, key string) (string, bool) {
	for _, kv := range attrs {
		if kv.Key == key && kv.Value.IntValue != nil {
			return *kv.Value.IntValue, true
		}
	}
	return "", false
}

// statusFor maps uta's status strings onto OTLP status codes. Unknown
// strings stay UNSET rather than guessing.
func statusFor(status string) SpanStatus {
	switch status {
	case "completed", "done", "ok":
		return SpanStatus{Code: StatusOK}
	case "failed", "cancelled", "budget_exhausted":
		return SpanStatus{Code: StatusError, Message: status}
	default:
		return SpanStatus{Code: StatusUnset}
	}
}

func nanos(t time.Time) string {
	return itoa64(t.UnixNano())
}

// LedgerAttributes describes a session's hash chain and attribution for the
// session span. The principal itself is included only when it was declared
// through UTA_PRINCIPAL: an address uta merely found in the git
// configuration stays on the machine unless its owner says otherwise.
func LedgerAttributes(led store.LedgerSession) []KeyValue {
	if led.Head == "" {
		return nil
	}
	attrs := []KeyValue{
		Str(AttrLedgerHead, led.Head),
		Int(AttrLedgerEvents, led.Count),
	}
	attrs = append(attrs, PrincipalAttributes(led.PrincipalID, led.PrincipalSource, led.Surface)...)
	return attrs
}

// PrincipalAttributes builds OTLP attributes for a session's dispatching
// principal and caller surface. To avoid leaking local workstation git/OS
// addresses into remote telemetry, uta.principal.id is emitted only when
// explicitly declared via UTA_PRINCIPAL (source == "env").
func PrincipalAttributes(id, source, surface string) []KeyValue {
	var attrs []KeyValue
	if surface != "" {
		attrs = append(attrs,
			Str(AttrSurface, surface),
			Str(AttrPrincipalSurface, surface),
		)
	}
	if source != "" {
		attrs = append(attrs, Str(AttrPrincipalSource, source))
	}
	if source == "env" && id != "" {
		attrs = append(attrs, Str(AttrPrincipalID, id))
	}
	return attrs
}

// LedgerSignatureAttributes builds optional OTLP attributes recording that a
// session's ledger head was attested by an Ed25519 signing key.
func LedgerSignatureAttributes(keyID string) []KeyValue {
	if keyID == "" {
		return nil
	}
	return []KeyValue{
		Bool(AttrLedgerSigned, true),
		Str(AttrLedgerKeyID, keyID),
	}
}
