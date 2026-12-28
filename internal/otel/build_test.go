package otel

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

func ts(sec int64) time.Time { return time.Unix(1_700_000_000+sec, 0).UTC() }

func sampleSession() (store.Session, []store.Subtask, []store.EventRow) {
	created := ts(0)
	completed := ts(100)
	sess := store.Session{
		ID: "sess-1", Goal: "do the thing", Worker: "claude",
		Status: "completed", CreatedAt: created, CompletedAt: &completed,
		ModeName: "dev",
	}
	st1Start, st1End := ts(10), ts(40)
	st2Start, st2End := ts(12), ts(55)
	subtasks := []store.Subtask{
		{
			ID: "st-1", SessionID: "sess-1", Title: "first part", Worker: "claude",
			Status: "completed", StartedAt: &st1Start, CompletedAt: &st1End,
			MetaJSON: `{"tokens_in":120,"tokens_out":80,"usd_cents":3}`,
		},
		{
			ID: "st-2", SessionID: "sess-1", Title: "second part", Worker: "gemini",
			Status: "failed", StartedAt: &st2Start, CompletedAt: &st2End,
			Error: "provider timeout", ErrorKind: "transport",
		},
		{
			ID: "st-3", SessionID: "sess-1", Title: "never ran", Worker: "claude",
			Status: "skipped", // no StartedAt — must not produce a span
		},
	}
	events := []store.EventRow{
		{SessionID: "sess-1", Seq: 1, Ts: ts(0), Kind: "goal_received"},
		{SessionID: "sess-1", Seq: 2, Ts: ts(2), Kind: "plan_requested"},
		{SessionID: "sess-1", Seq: 3, Ts: ts(8), Kind: "plan_proposed"},
		{SessionID: "sess-1", SubtaskID: "st-1", Seq: 4, Ts: ts(15), Kind: "subtask_tool_call"},
		{SessionID: "sess-1", SubtaskID: "st-1", Seq: 5, Ts: ts(16), Kind: "subtask_tool_result"},
		{SessionID: "sess-1", Seq: 6, Ts: ts(60), Kind: "synthesis_started"},
		{SessionID: "sess-1", Seq: 7, Ts: ts(90), Kind: "synthesis_completed"},
		{SessionID: "sess-1", Seq: 8, Ts: ts(100), Kind: "run_completed"},
	}
	return sess, subtasks, events
}

func allSpans(req ExportTraceServiceRequest) []Span {
	var out []Span
	for _, rs := range req.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			out = append(out, ss.Spans...)
		}
	}
	return out
}

func findSpan(t *testing.T, spans []Span, name string) Span {
	t.Helper()
	for _, s := range spans {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("span %q not found in %d spans", name, len(spans))
	return Span{}
}

func attrString(s Span, key string) (string, bool) {
	for _, kv := range s.Attributes {
		if kv.Key == key && kv.Value.StringValue != nil {
			return *kv.Value.StringValue, true
		}
	}
	return "", false
}

func attrInt(s Span, key string) (string, bool) {
	for _, kv := range s.Attributes {
		if kv.Key == key && kv.Value.IntValue != nil {
			return *kv.Value.IntValue, true
		}
	}
	return "", false
}

func attrFloat(s Span, key string) (float64, bool) {
	for _, kv := range s.Attributes {
		if kv.Key == key && kv.Value.DoubleValue != nil {
			return *kv.Value.DoubleValue, true
		}
	}
	return 0, false
}

func TestBuildTrace_SpanHierarchy(t *testing.T) {
	sess, subtasks, events := sampleSession()
	req := BuildTrace(sess, subtasks, events)
	spans := allSpans(req)

	// Root + plan + synthesis + 2 dispatched subtasks (st-3 skipped) +
	// 2 LLM child spans (st-1, st-2) + 1 tool child span (st-1) = 8 spans.
	if len(spans) != 8 {
		names := make([]string, len(spans))
		for i, s := range spans {
			names[i] = s.Name
		}
		t.Fatalf("got %d spans %v, want 8", len(spans), names)
	}

	root := findSpan(t, spans, "invoke_agent uta")
	if root.ParentSpanID != "" {
		t.Errorf("root has parent %q", root.ParentSpanID)
	}
	if root.Status.Code != StatusOK {
		t.Errorf("root status = %d, want OK", root.Status.Code)
	}
	if v, _ := attrString(root, "gen_ai.operation.name"); v != "invoke_agent" {
		t.Errorf("root gen_ai.operation.name = %q", v)
	}
	if v, _ := attrString(root, AttrOpenInferenceSpanKind); v != OpenInferenceSpanKindAgent {
		t.Errorf("root openinference.span.kind = %q, want AGENT", v)
	}
	if v, _ := attrString(root, "uta.mode"); v != "dev" {
		t.Errorf("root uta.mode = %q", v)
	}

	for _, name := range []string{"plan", "synthesis", "subtask first part", "subtask second part"} {
		s := findSpan(t, spans, name)
		if s.ParentSpanID != root.SpanID {
			t.Errorf("%s parent = %q, want root %q", name, s.ParentSpanID, root.SpanID)
		}
		if s.TraceID != root.TraceID {
			t.Errorf("%s traceId = %q, want %q", name, s.TraceID, root.TraceID)
		}
	}

	st1 := findSpan(t, spans, "subtask first part")
	llm1 := findSpan(t, spans, "llm claude")
	if llm1.ParentSpanID != st1.SpanID {
		t.Errorf("llm claude parent = %q, want %q", llm1.ParentSpanID, st1.SpanID)
	}
	if v, _ := attrString(llm1, AttrOpenInferenceSpanKind); v != OpenInferenceSpanKindLLM {
		t.Errorf("llm1 openinference.span.kind = %q, want LLM", v)
	}
	tool1 := findSpan(t, spans, "tool unknown")
	if tool1.ParentSpanID != st1.SpanID {
		t.Errorf("tool parent = %q, want %q", tool1.ParentSpanID, st1.SpanID)
	}
	if v, _ := attrString(tool1, AttrOpenInferenceSpanKind); v != OpenInferenceSpanKindTool {
		t.Errorf("tool1 openinference.span.kind = %q, want TOOL", v)
	}

	st2 := findSpan(t, spans, "subtask second part")
	llm2 := findSpan(t, spans, "llm gemini")
	if llm2.ParentSpanID != st2.SpanID {
		t.Errorf("llm gemini parent = %q, want %q", llm2.ParentSpanID, st2.SpanID)
	}
	if llm2.Status.Code != StatusError {
		t.Errorf("llm2 status = %d, want ERROR", llm2.Status.Code)
	}
}

func TestBuildTrace_SubtaskAttributesAndStatus(t *testing.T) {
	sess, subtasks, events := sampleSession()
	spans := allSpans(BuildTrace(sess, subtasks, events))

	ok := findSpan(t, spans, "subtask first part")
	if v, _ := attrString(ok, "gen_ai.agent.name"); v != "claude" {
		t.Errorf("agent.name = %q", v)
	}
	if v, found := attrInt(ok, "gen_ai.usage.input_tokens"); !found || v != "120" {
		t.Errorf("input_tokens = %q found=%v", v, found)
	}
	if v, found := attrInt(ok, "gen_ai.usage.output_tokens"); !found || v != "80" {
		t.Errorf("output_tokens = %q found=%v", v, found)
	}
	if len(ok.Events) != 2 {
		t.Errorf("expected 2 tool span-events, got %d", len(ok.Events))
	}

	failed := findSpan(t, spans, "subtask second part")
	if failed.Status.Code != StatusError {
		t.Errorf("failed subtask status = %d, want ERROR", failed.Status.Code)
	}
	if failed.Status.Message != "provider timeout" {
		t.Errorf("status message = %q", failed.Status.Message)
	}
	if _, found := attrInt(failed, "gen_ai.usage.input_tokens"); found {
		t.Error("subtask without usage meta must not carry token attributes")
	}
}

func TestBuildTrace_DeterministicIDs(t *testing.T) {
	sess, subtasks, events := sampleSession()
	a := BuildTrace(sess, subtasks, events)
	b := BuildTrace(sess, subtasks, events)
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Error("two exports of the same session differ — ids must be deterministic")
	}
	if TraceIDFromSession("x") == TraceIDFromSession("y") {
		t.Error("different sessions produced the same trace id")
	}
	if len(TraceIDFromSession("x")) != 32 || len(SpanIDFrom("x")) != 16 {
		t.Errorf("id lengths: trace=%d span=%d, want 32/16 hex chars",
			len(TraceIDFromSession("x")), len(SpanIDFrom("x")))
	}
}

// TestBuildTrace_OTLPJSONShape pins the wire-format details collectors
// are strict about: uint64 timestamps as strings, attribute values
// wrapped in {stringValue}/{intValue}, resource carrying service.name.
func TestBuildTrace_OTLPJSONShape(t *testing.T) {
	sess, subtasks, events := sampleSession()
	raw, err := json.Marshal(BuildTrace(sess, subtasks, events))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(raw)
	for _, want := range []string{
		`"resourceSpans"`, `"scopeSpans"`, `"traceId"`, `"spanId"`,
		`"startTimeUnixNano":"`, // string-encoded nanos
		`"stringValue":"uta"`,   // service.name attr
		`"intValue":"120"`,      // int64 as string
	} {
		if !strings.Contains(s, want) {
			t.Errorf("OTLP JSON missing %s", want)
		}
	}
}

func TestBuildTrace_EmptyTrajectory(t *testing.T) {
	created := ts(0)
	sess := store.Session{ID: "s", Goal: "g", Worker: "w", Status: "running", CreatedAt: created}
	spans := allSpans(BuildTrace(sess, nil, nil))
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1 (root only)", len(spans))
	}
	if spans[0].Status.Code != StatusUnset {
		t.Errorf("running session status = %d, want UNSET", spans[0].Status.Code)
	}
}

func attrBool(s Span, key string) (bool, bool) {
	for _, kv := range s.Attributes {
		if kv.Key == key && kv.Value.BoolValue != nil {
			return *kv.Value.BoolValue, true
		}
	}
	return false, false
}

func TestBuildTrace_LedgerAndPrincipalAttributes(t *testing.T) {
	sess, subtasks, events := sampleSession()
	head := strings.Repeat("c", 64)
	led := store.LedgerSession{
		ID:              sess.ID,
		Head:            head,
		Count:           8,
		PrincipalID:     "ci-bot",
		PrincipalSource: "env",
		Surface:         "ci",
	}
	extra := append(LedgerAttributes(led), LedgerSignatureAttributes("0123456789abcdef")...)
	spans := allSpans(BuildTrace(sess, subtasks, events, extra...))
	root := findSpan(t, spans, "invoke_agent uta")

	if v, ok := attrString(root, AttrLedgerHead); !ok || v != head {
		t.Errorf("%s = %q (ok=%v), want %q", AttrLedgerHead, v, ok, head)
	}
	if v, ok := attrInt(root, AttrLedgerEvents); !ok || v != "8" {
		t.Errorf("%s = %q (ok=%v), want 8", AttrLedgerEvents, v, ok)
	}
	if v, ok := attrString(root, AttrPrincipalID); !ok || v != "ci-bot" {
		t.Errorf("%s = %q (ok=%v), want ci-bot", AttrPrincipalID, v, ok)
	}
	if v, ok := attrString(root, AttrPrincipalSource); !ok || v != "env" {
		t.Errorf("%s = %q (ok=%v), want env", AttrPrincipalSource, v, ok)
	}
	if v, ok := attrString(root, AttrPrincipalSurface); !ok || v != "ci" {
		t.Errorf("%s = %q (ok=%v), want ci", AttrPrincipalSurface, v, ok)
	}
	if v, ok := attrString(root, AttrSurface); !ok || v != "ci" {
		t.Errorf("%s = %q (ok=%v), want ci", AttrSurface, v, ok)
	}
	if v, ok := attrBool(root, AttrLedgerSigned); !ok || !v {
		t.Errorf("%s = %v (ok=%v), want true", AttrLedgerSigned, v, ok)
	}
	if v, ok := attrString(root, AttrLedgerKeyID); !ok || v != "0123456789abcdef" {
		t.Errorf("%s = %q (ok=%v)", AttrLedgerKeyID, v, ok)
	}

	// Non-env principal (git/os) omits uta.principal.id while preserving source and surface.
	gitAttrs := PrincipalAttributes("dev@example.com", "git", "cli")
	for _, kv := range gitAttrs {
		if kv.Key == AttrPrincipalID {
			t.Fatal("git-sourced principal id must not be emitted into OTLP attributes")
		}
	}
	if LedgerAttributes(store.LedgerSession{ID: "legacy"}) != nil {
		t.Fatal("unchained session must return nil LedgerAttributes")
	}
	if LedgerSignatureAttributes("") != nil {
		t.Fatal("empty keyID must return nil LedgerSignatureAttributes")
	}
}

func TestBuildTrace_OpenInferenceChildSpansAndRedaction(t *testing.T) {
	secret := strings.Join([]string{"sk-ant-api03-", "secretvalueabcdefghijklmno12345"}, "")
	created := ts(0)
	completed := ts(60)
	stStart := ts(5)
	stEnd := ts(50)
	head := strings.Repeat("a", 64)

	sess := store.Session{
		ID: "sess-oi", Goal: "audit repo with " + secret, Worker: "nebius",
		Status: "completed", CreatedAt: created, CompletedAt: &completed,
	}
	subtasks := []store.Subtask{
		{
			ID: "st-oi", SessionID: "sess-oi", Title: "inspect codebase", Worker: "nebius",
			Status: "completed", StartedAt: &stStart, CompletedAt: &stEnd,
			MetaJSON: `{"tokens_in":500,"tokens_out":250,"usd_cents":4,"usd":0.0375}`,
		},
	}
	events := []store.EventRow{
		{SessionID: "sess-oi", SubtaskID: "st-oi", Seq: 1, Ts: ts(10), Kind: "subtask_tool_call",
			Payload: json.RawMessage(`{"id":"tc-1","tool_name":"read_file","arguments":"{\"path\":\".env\",\"token\":\"` + secret + `\"}","model":"nemotron-super"}`)},
		{SessionID: "sess-oi", SubtaskID: "st-oi", Seq: 2, Ts: ts(12), Kind: "subtask_tool_result",
			Payload: json.RawMessage(`{"id":"tc-1","tool_name":"read_file","output":"API_KEY=` + secret + `","is_error":false}`)},
		{SessionID: "sess-oi", SubtaskID: "st-oi", Seq: 3, Ts: ts(20), Kind: "subtask_tool_call",
			Payload: json.RawMessage(`{"id":"tc-2","tool_name":"run_command","arguments":"{\"cmd\":\"deploy\"}"}`)},
		{SessionID: "sess-oi", SubtaskID: "st-oi", Seq: 4, Ts: ts(25), Kind: "subtask_tool_result",
			Payload: json.RawMessage(`{"id":"tc-2","tool_name":"run_command","is_error":true,"error":"auth failed with ` + secret + `"}`)},
		{SessionID: "sess-oi", SubtaskID: "st-oi", Seq: 5, Ts: ts(30), Kind: "capability_gate_denied",
			Payload: json.RawMessage(`{"tool":"delete_file","reason":"denied by profile"}`)},
		{SessionID: "sess-oi", SubtaskID: "st-oi", Seq: 6, Ts: ts(45), Kind: "subtask_assistant_text",
			Payload: json.RawMessage(`{"model":"nemotron-super","text":"Finished audit; never expose ` + secret + `"}`)},
	}

	led := store.LedgerSession{ID: sess.ID, Head: head, Count: 6}
	req := BuildTrace(sess, subtasks, events, LedgerAttributes(led)...)
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("OTLP JSON leaked raw secret:\n%s", string(raw))
	}

	spans := allSpans(req)
	stSpan := findSpan(t, spans, "subtask inspect codebase")

	llmSpan := findSpan(t, spans, "llm nemotron-super")
	if llmSpan.ParentSpanID != stSpan.SpanID {
		t.Errorf("llm parent = %q, want %q", llmSpan.ParentSpanID, stSpan.SpanID)
	}
	if v, _ := attrString(llmSpan, AttrOpenInferenceSpanKind); v != OpenInferenceSpanKindLLM {
		t.Errorf("llm kind = %q", v)
	}
	if v, _ := attrString(llmSpan, AttrLLMModelName); v != "nemotron-super" {
		t.Errorf("llm.model_name = %q", v)
	}
	if v, _ := attrInt(llmSpan, AttrLLMTokenCountPrompt); v != "500" {
		t.Errorf("llm.token_count.prompt = %q", v)
	}
	if v, _ := attrInt(llmSpan, AttrLLMTokenCountCompletion); v != "250" {
		t.Errorf("llm.token_count.completion = %q", v)
	}
	if v, _ := attrInt(llmSpan, AttrLLMTokenCountTotal); v != "750" {
		t.Errorf("llm.token_count.total = %q", v)
	}
	if cost, ok := attrFloat(llmSpan, AttrUTACostUSD); !ok || cost != 0.0375 {
		t.Errorf("uta.usage.cost_usd = %v (ok=%v), want 0.0375", cost, ok)
	}
	if v, _ := attrString(llmSpan, AttrLedgerHead); v != head {
		t.Errorf("llm ledger head = %q, want %q", v, head)
	}

	readTool := findSpan(t, spans, "tool read_file")
	if readTool.ParentSpanID != stSpan.SpanID || readTool.Status.Code != StatusOK {
		t.Errorf("read_file span invalid: parent=%q status=%+v", readTool.ParentSpanID, readTool.Status)
	}
	if v, _ := attrString(readTool, AttrToolName); v != "read_file" {
		t.Errorf("tool.name = %q", v)
	}
	if v, _ := attrString(readTool, AttrGenAIToolCallID); v != "tc-1" {
		t.Errorf("tool.call.id = %q", v)
	}
	if out, _ := attrString(readTool, AttrUTAToolOutcome); !strings.Contains(out, "[REDACTED:") {
		t.Errorf("expected redacted tool outcome, got %q", out)
	}

	cmdTool := findSpan(t, spans, "tool run_command")
	if cmdTool.Status.Code != StatusError || !strings.Contains(cmdTool.Status.Message, "[REDACTED:") {
		t.Errorf("expected redacted error on run_command span, got %+v", cmdTool.Status)
	}
	if errAttr, _ := attrString(cmdTool, AttrUTAToolError); !strings.Contains(errAttr, "[REDACTED:") {
		t.Errorf("expected redacted uta.tool.error, got %q", errAttr)
	}

	deniedTool := findSpan(t, spans, "tool delete_file")
	if deniedTool.Status.Code != StatusError {
		t.Errorf("expected denied tool span to have ERROR status, got %+v", deniedTool.Status)
	}
}
