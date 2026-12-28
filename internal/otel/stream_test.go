package otel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestStartStreamExporterFromEnv_DisabledAndPresets(t *testing.T) {
	bus := trajectory.NewBus()
	defer bus.Shutdown()

	// Unset env -> disabled (nil, nil), and nil Close is safe.
	exp, err := StartStreamExporterFromLookup(bus, mapEnv(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error when env unset: %v", err)
	}
	if exp != nil {
		t.Fatalf("expected nil exporter when env unset, got %+v", exp)
	}
	if err := exp.Close(context.Background()); err != nil {
		t.Fatalf("nil Close returned error: %v", err)
	}

	// Missing preset creds -> actionable error.
	if _, err := StartStreamExporterFromLookup(bus, mapEnv(map[string]string{
		"UTA_OTEL_PRESET": "langfuse",
	})); err == nil || !strings.Contains(err.Error(), "LANGFUSE_SECRET_KEY") {
		t.Fatalf("expected missing Langfuse creds error, got %v", err)
	}

	// OTEL_EXPORTER_OTLP_ENDPOINT enables streaming automatically.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("UTA_OTEL_PRESET", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-env-test=ok")

	envExp, err := StartStreamExporterFromEnv(bus)
	if err != nil {
		t.Fatalf("StartStreamExporterFromEnv: %v", err)
	}
	if envExp == nil {
		t.Fatal("expected active exporter when OTEL_EXPORTER_OTLP_ENDPOINT is set")
	}
	if err := envExp.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestStreamExporter_LiveStreamingAndOpenInferenceSpans(t *testing.T) {
	secret := strings.Join([]string{"sk-ant-api03-", "streamsecretabcdefghijklmnop123"}, "")
	head := strings.Repeat("b", 64)

	var mu sync.Mutex
	var received []ExportTraceServiceRequest
	var gotAuth string
	var gotContentType string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		var doc ExportTraceServiceRequest
		if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		received = append(received, doc)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	bus := trajectory.NewBus()
	defer bus.Shutdown()

	exp, err := NewStreamExporter(bus, StreamConfig{
		Endpoint:      srv.URL + "/v1/traces",
		Headers:       map[string]string{"Authorization": "Bearer test-token"},
		QueueSize:     64,
		SpanQueueSize: 128,
		BatchSize:     3,
		FlushInterval: 30 * time.Millisecond,
		HTTPTimeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewStreamExporter: %v", err)
	}

	base := time.Unix(1_700_000_000, 0).UTC()
	pub := func(seq int64, sec int64, subtaskID string, kind trajectory.Kind, payload any) {
		raw, _ := json.Marshal(payload)
		bus.Publish(trajectory.Event{
			SessionID: "sess-stream-1",
			SubtaskID: subtaskID,
			Seq:       seq,
			Ts:        base.Add(time.Duration(sec) * time.Second),
			Kind:      kind,
			Payload:   raw,
		})
	}

	pub(1, 0, "", trajectory.GoalReceived, map[string]any{"goal": "audit with " + secret, "worker": "nebius", "mode": "dev", "ledger_head": head})
	pub(2, 1, "", trajectory.PlanRequested, map[string]any{})
	pub(3, 2, "", trajectory.PlanProposed, map[string]any{"model": "nemotron-ultra"})
	pub(4, 3, "st-1", trajectory.SubtaskStarted, map[string]any{"title": "analyze", "worker": "nebius", "model": "nemotron-super"})
	pub(5, 4, "st-1", trajectory.SubtaskToolCall, map[string]any{"id": "c1", "tool_name": "read_file", "arguments": `{"path":"main.go"}`})
	pub(6, 5, "st-1", trajectory.SubtaskToolResult, map[string]any{"id": "c1", "tool_name": "read_file", "output": "loaded " + secret, "is_error": false})
	pub(7, 6, "st-1", trajectory.SubtaskToolCall, map[string]any{"id": "c2", "tool_name": "run_command", "arguments": `{"cmd":"go test"}`})
	pub(8, 7, "st-1", trajectory.SubtaskToolResult, map[string]any{"id": "c2", "tool_name": "run_command", "is_error": true, "error": "boom " + secret})
	pub(9, 8, "st-1", trajectory.SubtaskAssistantText, map[string]any{"model": "nemotron-super", "text": "analysis complete"})
	pub(10, 9, "st-1", trajectory.SubtaskCompleted, map[string]any{"tokens_in": 300, "tokens_out": 150, "usd_cents": 2, "exact_usd": 0.018})
	pub(11, 10, "", trajectory.SynthesisStarted, map[string]any{})
	pub(12, 11, "", trajectory.SynthesisCompleted, map[string]any{"chars": 120})
	pub(13, 12, "", trajectory.RunCompleted, map[string]any{"ledger_head": head})

	// Close BEFORE bus.Shutdown() (matches preamble.Close() defer ordering).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exp.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	docs := append([]ExportTraceServiceRequest(nil), received...)
	auth := gotAuth
	ct := gotContentType
	mu.Unlock()

	if len(docs) == 0 {
		t.Fatal("expected at least one OTLP batch posted to collector")
	}
	if auth != "Bearer test-token" || ct != "application/json" {
		t.Errorf("headers mismatch: auth=%q content-type=%q", auth, ct)
	}

	var spans []Span
	for _, d := range docs {
		raw, _ := json.Marshal(d)
		if strings.Contains(string(raw), secret) {
			t.Fatalf("streamed OTLP batch leaked raw secret:\n%s", string(raw))
		}
		spans = append(spans, allSpans(d)...)
	}

	stats := exp.Stats()
	if stats.EventsProcessed != 13 || stats.ExportErrors != 0 || stats.SpansExported != uint64(len(spans)) {
		t.Errorf("unexpected stats: %+v (received spans=%d)", stats, len(spans))
	}

	root := findSpan(t, spans, "invoke_agent uta")
	st := findSpan(t, spans, "subtask analyze")
	readTool := findSpan(t, spans, "tool read_file")
	cmdTool := findSpan(t, spans, "tool run_command")
	planSpan := findSpan(t, spans, "plan")
	synthSpan := findSpan(t, spans, "synthesis")

	if st.ParentSpanID != root.SpanID || planSpan.ParentSpanID != root.SpanID || synthSpan.ParentSpanID != root.SpanID {
		t.Errorf("root children parent mismatch")
	}
	if readTool.ParentSpanID != st.SpanID || cmdTool.ParentSpanID != st.SpanID {
		t.Errorf("tool children parent mismatch")
	}
	if v, _ := attrString(root, AttrOpenInferenceSpanKind); v != OpenInferenceSpanKindAgent {
		t.Errorf("root span kind = %q", v)
	}
	if v, _ := attrString(readTool, AttrOpenInferenceSpanKind); v != OpenInferenceSpanKindTool {
		t.Errorf("read_file span kind = %q", v)
	}
	if v, _ := attrString(readTool, AttrToolName); v != "read_file" {
		t.Errorf("read_file tool.name = %q", v)
	}
	if cmdTool.Status.Code != StatusError || !strings.Contains(cmdTool.Status.Message, "[REDACTED:") {
		t.Errorf("run_command expected redacted error, got %+v", cmdTool.Status)
	}
	if v, _ := attrString(root, AttrLedgerHead); v != head {
		t.Errorf("root ledger head = %q, want %q", v, head)
	}

	// Verify an LLM child span with token counts & cost USD was emitted under subtask analyze.
	foundLLMWithUsage := false
	for _, sp := range spans {
		if sp.ParentSpanID != st.SpanID {
			continue
		}
		if kind, _ := attrString(sp, AttrOpenInferenceSpanKind); kind != OpenInferenceSpanKindLLM {
			continue
		}
		if model, _ := attrString(sp, AttrLLMModelName); model != "nemotron-super" {
			t.Errorf("llm.model_name = %q, want nemotron-super", model)
		}
		if total, ok := attrInt(sp, AttrLLMTokenCountTotal); ok && total == "450" {
			if cost, ok := attrFloat(sp, AttrUTACostUSD); ok && cost == 0.018 {
				foundLLMWithUsage = true
			}
		}
	}
	if !foundLLMWithUsage {
		t.Fatalf("expected LLM child span under subtask with total=450 and cost_usd=0.018; spans=%+v", spans)
	}
}

func TestStreamExporter_NonBlockingBoundedQueue(t *testing.T) {
	gate := make(chan struct{})
	var closeGateOnce sync.Once
	releaseGate := func() { closeGateOnce.Do(func() { close(gate) }) }
	defer releaseGate()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	bus := trajectory.NewBus()
	defer bus.Shutdown()

	exp, err := NewStreamExporter(bus, StreamConfig{
		Endpoint:      srv.URL + "/v1/traces",
		QueueSize:     4,
		SpanQueueSize: 2,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		HTTPTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewStreamExporter: %v", err)
	}

	start := time.Now()
	for i := 0; i < 200; i++ {
		bus.Publish(trajectory.Event{
			SessionID: "sess-flood",
			SubtaskID: "st-flood",
			Seq:       int64(i + 1),
			Ts:        time.Now(),
			Kind:      trajectory.SubtaskAssistantText,
			Payload:   json.RawMessage(`{"model":"fast","text":"chunk"}`),
		})
	}
	elapsed := time.Since(start)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("hot bus Publish blocked for %s under slow collector", elapsed)
	}

	// Allow ingestLoop to saturate the bounded span queue while collector is blocked.
	time.Sleep(30 * time.Millisecond)
	stats := exp.Stats()
	if stats.SpansDropped == 0 && bus.Dropped() == 0 {
		t.Errorf("expected bounded queue drops under stalled collector, got spansDropped=%d busDropped=%d",
			stats.SpansDropped, bus.Dropped())
	}

	releaseGate()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exp.Close(ctx); err != nil {
		t.Fatalf("Close after unblocking collector: %v", err)
	}
}
