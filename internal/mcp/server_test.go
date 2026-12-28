package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func decodeAll(t *testing.T, r io.Reader) []Message {
	t.Helper()
	dec := json.NewDecoder(r)
	var out []Message
	for {
		var m Message
		if err := dec.Decode(&m); err != nil {
			if err == io.EOF {
				return out
			}
			t.Fatalf("decode: %v", err)
		}
		out = append(out, m)
	}
}

func runOne(t *testing.T, s *Server, req string) Message {
	t.Helper()
	var out bytes.Buffer
	if err := s.Serve(context.Background(), strings.NewReader(req+"\n"), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	msgs := decodeAll(t, &out)
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 response, got %d: %s", len(msgs), out.String())
	}
	return msgs[0]
}

func TestNewServerInitializesEmpty(t *testing.T) {
	s := NewServer("uta", "0.0.0-test")
	if s.ToolCount() != 0 {
		t.Fatalf("expected 0 tools, got %d", s.ToolCount())
	}
	if s.name != "uta" || s.version != "0.0.0-test" {
		t.Fatalf("name/version not stored: %q %q", s.name, s.version)
	}
	if s.handlers == nil {
		t.Fatalf("handlers map should be non-nil")
	}
}

func TestRegisterToolRejectsEmptyName(t *testing.T) {
	s := NewServer("uta", "v")
	err := s.RegisterTool(Tool{Name: "  "}, func(context.Context, json.RawMessage) ToolResult { return TextResult("") })
	if err == nil {
		t.Fatal("expected error for blank name")
	}
}

func TestRegisterToolRejectsNilHandler(t *testing.T) {
	s := NewServer("uta", "v")
	err := s.RegisterTool(Tool{Name: "x"}, nil)
	if err == nil {
		t.Fatal("expected error for nil handler")
	}
}

func TestRegisterToolFillsDefaultSchema(t *testing.T) {
	s := NewServer("uta", "v")
	err := s.RegisterTool(Tool{Name: "x"}, func(context.Context, json.RawMessage) ToolResult { return TextResult("ok") })
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if len(s.tools) != 1 {
		t.Fatalf("want 1 tool, got %d", len(s.tools))
	}
	if len(s.tools[0].InputSchema) == 0 {
		t.Fatal("default schema should be filled in")
	}
	var schema map[string]any
	if err := json.Unmarshal(s.tools[0].InputSchema, &schema); err != nil {
		t.Fatalf("default schema not valid JSON: %v", err)
	}
	if schema["type"] != "object" {
		t.Fatalf("default schema type=%v", schema["type"])
	}
}

func TestRegisterToolReplacesByName(t *testing.T) {
	s := NewServer("uta", "v")
	first := func(context.Context, json.RawMessage) ToolResult { return TextResult("first") }
	second := func(context.Context, json.RawMessage) ToolResult { return TextResult("second") }
	if err := s.RegisterTool(Tool{Name: "x", Description: "first"}, first); err != nil {
		t.Fatalf("register first: %v", err)
	}
	if err := s.RegisterTool(Tool{Name: "x", Description: "second"}, second); err != nil {
		t.Fatalf("register second: %v", err)
	}
	if s.ToolCount() != 1 {
		t.Fatalf("tool list should not grow on replace, got %d", s.ToolCount())
	}
	if s.tools[0].Description != "second" {
		t.Fatalf("replace did not update tool metadata: %q", s.tools[0].Description)
	}
	res := s.handlers["x"](context.Background(), nil)
	if res.Content[0].Text != "second" {
		t.Fatalf("replace did not swap handler: %q", res.Content[0].Text)
	}
}

func TestRegisterToolConcurrent(t *testing.T) {
	// The mutex must keep concurrent registrations safe and produce a stable
	// final count. Go's race detector will fail this if the mutex is dropped.
	s := NewServer("uta", "v")
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			name := "tool"
			if n%2 == 1 {
				name = "other"
			}
			_ = s.RegisterTool(Tool{Name: name}, func(context.Context, json.RawMessage) ToolResult { return TextResult("") })
		}(i)
	}
	wg.Wait()
	if c := s.ToolCount(); c != 2 {
		t.Fatalf("want 2 distinct tools, got %d", c)
	}
}

func TestHandleInitializeMarksInitializedAndAdvertisesVersion(t *testing.T) {
	s := NewServer("uta", "1.2.3")
	req := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"c","version":"v"}}}`
	resp := runOne(t, s, req)
	if !s.initialized {
		t.Fatal("server should be flagged as initialized")
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var r initializeResult
	if err := json.Unmarshal(resp.Result, &r); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if r.ProtocolVersion != ProtocolVersion {
		t.Fatalf("advertised protocol = %q, want %q", r.ProtocolVersion, ProtocolVersion)
	}
	if ProtocolVersion != "2025-11-25" {
		t.Fatalf("ProtocolVersion = %q, want 2025-11-25", ProtocolVersion)
	}
	if r.ServerInfo.Name != "uta" || r.ServerInfo.Version != "1.2.3" {
		t.Fatalf("serverInfo = %+v", r.ServerInfo)
	}
	if r.Capabilities["tools"] == nil || r.Capabilities["resources"] == nil || r.Capabilities["prompts"] == nil {
		t.Fatalf("capabilities should advertise tools, resources, prompts: %+v", r.Capabilities)
	}
}

func TestHandleInitializeVersionNegotiation(t *testing.T) {
	cases := []struct {
		requested string
		want      string
	}{
		{"2025-11-25", ProtocolVersion},
		{"2025-06-18", ProtocolVersion202506},
		{"2025-03-26", ProtocolVersion202503},
		{"2024-11-05", ProtocolVersionLegacy},
		{"2099-01-01", ProtocolVersion},
		{"", ProtocolVersion},
	}
	for _, tc := range cases {
		t.Run("req_"+tc.requested, func(t *testing.T) {
			s := NewServer("uta", "1.2.3")
			req := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + tc.requested + `","capabilities":{},"clientInfo":{"name":"c","version":"v"}}}`
			resp := runOne(t, s, req)
			if resp.Error != nil {
				t.Fatalf("unexpected error: %+v", resp.Error)
			}
			var r initializeResult
			if err := json.Unmarshal(resp.Result, &r); err != nil {
				t.Fatalf("decode result: %v", err)
			}
			if r.ProtocolVersion != tc.want {
				t.Fatalf("requested %q negotiated %q, want %q", tc.requested, r.ProtocolVersion, tc.want)
			}
		})
	}
}

func TestHandleInitializeNegotiatesLegacyClient(t *testing.T) {
	s := NewServer("uta", "1.2.3")
	req := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"legacy","version":"0.1"}}}`
	resp := runOne(t, s, req)
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var r initializeResult
	if err := json.Unmarshal(resp.Result, &r); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if r.ProtocolVersion != ProtocolVersionLegacy {
		t.Fatalf("legacy client negotiated protocol = %q, want %q", r.ProtocolVersion, ProtocolVersionLegacy)
	}
}

func TestHandlePingReturnsEmptyResult(t *testing.T) {
	s := NewServer("uta", "v")
	resp := runOne(t, s, `{"jsonrpc":"2.0","id":42,"method":"ping"}`)
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if string(resp.Result) != "{}" {
		t.Fatalf("ping result = %s, want {}", resp.Result)
	}
	if string(resp.ID) != "42" {
		t.Fatalf("id roundtrip failed: %s", resp.ID)
	}
}

func TestHandleShutdownReturnsEmptyResult(t *testing.T) {
	s := NewServer("uta", "v")
	resp := runOne(t, s, `{"jsonrpc":"2.0","id":"abc","method":"shutdown"}`)
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if string(resp.Result) != "{}" {
		t.Fatalf("shutdown result = %s", resp.Result)
	}
}

func TestHandleToolsList(t *testing.T) {
	s := NewServer("uta", "v")
	_ = s.RegisterTool(Tool{Name: "alpha", Description: "first"}, func(context.Context, json.RawMessage) ToolResult { return TextResult("a") })
	_ = s.RegisterTool(Tool{Name: "beta", Description: "second"}, func(context.Context, json.RawMessage) ToolResult { return TextResult("b") })
	resp := runOne(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var body struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Tools) != 2 || body.Tools[0].Name != "alpha" || body.Tools[1].Name != "beta" {
		t.Fatalf("tools = %+v", body.Tools)
	}
}

func TestHandleToolsCallRoundtrip(t *testing.T) {
	s := NewServer("uta", "v")
	_ = s.RegisterTool(Tool{Name: "echo"}, func(_ context.Context, args json.RawMessage) ToolResult {
		return TextResult(string(args))
	})
	resp := runOne(t, s, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"echo","arguments":{"x":1}}}`)
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var tr ToolResult
	if err := json.Unmarshal(resp.Result, &tr); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if tr.IsError {
		t.Fatal("did not expect tool error")
	}
	if got := tr.Content[0].Text; got != `{"x":1}` {
		t.Fatalf("args passthrough = %q", got)
	}
}

func TestHandleToolsCallDefaultsEmptyArgsToObject(t *testing.T) {
	s := NewServer("uta", "v")
	var got string
	_ = s.RegisterTool(Tool{Name: "echo"}, func(_ context.Context, args json.RawMessage) ToolResult {
		got = string(args)
		return TextResult("")
	})
	_ = runOne(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo"}}`)
	if got != "{}" {
		t.Fatalf("expected empty args to default to {}, got %q", got)
	}
}

func TestHandleToolsCallUnknownToolReturnsMethodNotFound(t *testing.T) {
	s := NewServer("uta", "v")
	resp := runOne(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nope"}}`)
	if resp.Error == nil {
		t.Fatal("expected error for unknown tool")
	}
	if resp.Error.Code != CodeMethodNotFound {
		t.Fatalf("code = %d, want %d", resp.Error.Code, CodeMethodNotFound)
	}
}

func TestHandleToolsCallInvalidParamsJSON(t *testing.T) {
	s := NewServer("uta", "v")
	// params is a string, not an object — decode of toolCallParams will fail.
	resp := runOne(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":"oops"}`)
	if resp.Error == nil {
		t.Fatal("expected JSON-RPC error for bad params")
	}
	if resp.Error.Code != CodeInvalidParams {
		t.Fatalf("code = %d, want %d", resp.Error.Code, CodeInvalidParams)
	}
}

func TestHandleToolsCallRecoversFromPanic(t *testing.T) {
	s := NewServer("uta", "v")
	_ = s.RegisterTool(Tool{Name: "boom"}, func(context.Context, json.RawMessage) ToolResult {
		panic("kaboom")
	})
	resp := runOne(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"boom"}}`)
	if resp.Error == nil {
		t.Fatal("expected JSON-RPC error from panicking handler")
	}
	if resp.Error.Code != CodeInternalError {
		t.Fatalf("code = %d, want %d", resp.Error.Code, CodeInternalError)
	}
	if !strings.Contains(resp.Error.Message, "kaboom") {
		t.Fatalf("panic value not surfaced: %q", resp.Error.Message)
	}
}

func TestHandleUnknownMethod(t *testing.T) {
	s := NewServer("uta", "v")
	resp := runOne(t, s, `{"jsonrpc":"2.0","id":1,"method":"does/not/exist"}`)
	if resp.Error == nil || resp.Error.Code != CodeMethodNotFound {
		t.Fatalf("want method-not-found, got %+v", resp.Error)
	}
}

func TestHandleNotificationProducesNoResponse(t *testing.T) {
	s := NewServer("uta", "v")
	var out bytes.Buffer
	// `notifications/initialized` is the canonical no-reply notification, and
	// an id-less message of any unknown method also gets silently dropped.
	req := `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
		`{"jsonrpc":"2.0","method":"completely/unknown"}` + "\n"
	if err := s.Serve(context.Background(), strings.NewReader(req), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("notifications must produce no output, got: %s", out.String())
	}
}

func TestServeMalformedJSONReturnsParseError(t *testing.T) {
	s := NewServer("uta", "v")
	var out bytes.Buffer
	if err := s.Serve(context.Background(), strings.NewReader("not-json\n"), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	msgs := decodeAll(t, &out)
	if len(msgs) != 1 {
		t.Fatalf("want 1 response, got %d", len(msgs))
	}
	if msgs[0].Error == nil || msgs[0].Error.Code != CodeParseError {
		t.Fatalf("want parse-error, got %+v", msgs[0].Error)
	}
	if string(msgs[0].ID) != "null" {
		t.Fatalf("parse-error id should be null, got %s", msgs[0].ID)
	}
}

func TestServeSkipsBlankLines(t *testing.T) {
	s := NewServer("uta", "v")
	var out bytes.Buffer
	input := "\n   \n" + `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n\n"
	if err := s.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	msgs := decodeAll(t, &out)
	if len(msgs) != 1 {
		t.Fatalf("blank lines should be skipped — got %d responses: %s", len(msgs), out.String())
	}
}

func TestServeMultipleRequestsInOrder(t *testing.T) {
	s := NewServer("uta", "v")
	_ = s.RegisterTool(Tool{Name: "echo"}, func(_ context.Context, a json.RawMessage) ToolResult { return TextResult(string(a)) })
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"k":"v"}}}`,
		"",
	}, "\n")
	var out bytes.Buffer
	if err := s.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	msgs := decodeAll(t, &out)
	if len(msgs) != 3 {
		t.Fatalf("want 3 responses, got %d", len(msgs))
	}
	for i, m := range msgs {
		want := []string{"1", "2", "3"}[i]
		if string(m.ID) != want {
			t.Fatalf("response[%d] id=%s, want %s", i, m.ID, want)
		}
	}
}

func TestServeContextCancelStopsLoop(t *testing.T) {
	s := NewServer("uta", "v")
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already done before Serve starts reading
	input := strings.Repeat(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n", 100)
	var out bytes.Buffer
	err := s.Serve(ctx, strings.NewReader(input), &out)
	if err == nil {
		return
	}
	if err != context.Canceled {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestNotificationsCancelledInterruptsToolCall(t *testing.T) {
	// A long-running handler that respects ctx.Done() should be interrupted
	// as soon as a notifications/cancelled with the matching requestId arrives.
	s := NewServer("uta", "v")
	started := make(chan struct{})
	_ = s.RegisterTool(Tool{Name: "slow"}, func(ctx context.Context, _ json.RawMessage) ToolResult {
		close(started)
		<-ctx.Done()
		return ErrorResult("cancelled: " + ctx.Err().Error())
	})

	pr, pw := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), pr, &out) }()

	if _, err := pw.Write([]byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"slow"}}` + "\n")); err != nil {
		t.Fatalf("write call: %v", err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("tool handler never started — read loop is blocked")
	}
	if _, err := pw.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7,"reason":"test"}}` + "\n")); err != nil {
		t.Fatalf("write cancel: %v", err)
	}
	_ = pw.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}

	msgs := decodeAll(t, &out)
	if len(msgs) != 1 {
		t.Fatalf("want exactly 1 response, got %d: %s", len(msgs), out.String())
	}
	if msgs[0].Error != nil {
		t.Fatalf("unexpected JSON-RPC error: %+v", msgs[0].Error)
	}
	var tr ToolResult
	if err := json.Unmarshal(msgs[0].Result, &tr); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if !tr.IsError {
		t.Fatalf("expected isError=true on cancelled tool, got %+v", tr)
	}
	if !strings.Contains(tr.Content[0].Text, "context canceled") {
		t.Fatalf("cancellation reason not surfaced: %q", tr.Content[0].Text)
	}
}

func TestNotificationsCancelledUnknownIdIsNoop(t *testing.T) {
	// Cancellation for a request id the server never saw must be silently
	// ignored — and must not block or error the subsequent ping.
	s := NewServer("uta", "v")
	input := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":999}}` + "\n" +
		`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"
	var out bytes.Buffer
	if err := s.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	msgs := decodeAll(t, &out)
	if len(msgs) != 1 || string(msgs[0].ID) != "1" {
		t.Fatalf("expected single ping response, got %s", out.String())
	}
}

func TestCancelledStringRequestIdMatchesNumberId(t *testing.T) {
	// MCP clients may quote the requestId; the server still has to match it
	// against the originating numeric id. idKey normalizes both forms.
	s := NewServer("uta", "v")
	started := make(chan struct{})
	_ = s.RegisterTool(Tool{Name: "slow"}, func(ctx context.Context, _ json.RawMessage) ToolResult {
		close(started)
		<-ctx.Done()
		return ErrorResult("cancelled")
	})

	pr, pw := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), pr, &out) }()

	if _, err := pw.Write([]byte(`{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"slow"}}` + "\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	<-started
	if _, err := pw.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"42"}}` + "\n")); err != nil {
		t.Fatalf("write cancel: %v", err)
	}
	_ = pw.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return — string-id cancellation didn't match")
	}
}

type failingWriter struct {
	mu  sync.Mutex
	n   int
	err error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.n++
	return 0, w.err
}

func (w *failingWriter) calls() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.n
}

func TestServeWriteErrorTerminatesLoop(t *testing.T) {
	// If enc.Encode fails (broken pipe, etc.), the loop must surface the
	// error and stop — otherwise the server keeps draining requests whose
	// responses go nowhere.
	s := NewServer("uta", "v")
	input := strings.Repeat(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n", 100)
	boom := errors.New("pipe broken")
	w := &failingWriter{err: boom}
	err := s.Serve(context.Background(), strings.NewReader(input), w)
	if err == nil {
		t.Fatal("expected non-nil error when writer fails")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("expected pipe error to be surfaced, got %v", err)
	}
	// Once the first write fails, the server must not keep attempting writes
	// for the remaining 99 ping requests.
	if got := w.calls(); got > 1 {
		t.Fatalf("expected writer to be called at most once after failure, got %d", got)
	}
}

func TestTextResultAndErrorResult(t *testing.T) {
	tr := TextResult("hello")
	if tr.IsError || len(tr.Content) != 1 || tr.Content[0].Type != "text" || tr.Content[0].Text != "hello" {
		t.Fatalf("TextResult shape wrong: %+v", tr)
	}
	er := ErrorResult("boom")
	if !er.IsError || er.Content[0].Text != "boom" {
		t.Fatalf("ErrorResult shape wrong: %+v", er)
	}
	ae := ArgError("bad %s", "thing")
	if !ae.IsError || !strings.Contains(ae.Content[0].Text, "invalid arguments: bad thing") {
		t.Fatalf("ArgError text = %q", ae.Content[0].Text)
	}
}

func TestResourcesAndTemplatesRoundtrip(t *testing.T) {
	c, cleanup := pipedServer(t, func(s *Server) {
		_ = s.RegisterResource(Resource{
			URI:      "uta://sessions",
			Name:     "sessions",
			MIMEType: "application/json",
		}, func(_ context.Context, uri string) ([]ResourceContents, error) {
			return []ResourceContents{{URI: uri, MIMEType: "application/json", Text: `[{"id":"s1"}]`}}, nil
		})
		_ = s.RegisterResourceTemplate(ResourceTemplate{
			URITemplate: "uta://sessions/{id}/trajectory",
			Name:        "trajectory",
			MIMEType:    "application/json",
		}, func(_ context.Context, uri string, params map[string]string) ([]ResourceContents, error) {
			if params["id"] == "missing" {
				return nil, ErrResourceNotFound
			}
			return []ResourceContents{{URI: uri, MIMEType: "application/json", Text: `{"sid":"` + params["id"] + `"}`}}, nil
		})
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	resources, err := c.ListResources(ctx)
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	if len(resources) != 1 || resources[0].URI != "uta://sessions" {
		t.Fatalf("resources = %+v", resources)
	}

	templates, err := c.ListResourceTemplates(ctx)
	if err != nil {
		t.Fatalf("ListResourceTemplates: %v", err)
	}
	if len(templates) != 1 || templates[0].URITemplate != "uta://sessions/{id}/trajectory" {
		t.Fatalf("templates = %+v", templates)
	}

	contents, err := c.ReadResource(ctx, "uta://sessions")
	if err != nil {
		t.Fatalf("ReadResource static: %v", err)
	}
	if len(contents) != 1 || contents[0].Text != `[{"id":"s1"}]` {
		t.Fatalf("contents = %+v", contents)
	}

	tplContents, err := c.ReadResource(ctx, "uta://sessions/abc-123/trajectory")
	if err != nil {
		t.Fatalf("ReadResource template: %v", err)
	}
	if len(tplContents) != 1 || tplContents[0].Text != `{"sid":"abc-123"}` {
		t.Fatalf("tplContents = %+v", tplContents)
	}

	if _, err := c.ReadResource(ctx, "uta://sessions/missing/trajectory"); err == nil {
		t.Fatal("expected error for missing resource")
	}
}

func TestPromptsRoundtrip(t *testing.T) {
	c, cleanup := pipedServer(t, func(s *Server) {
		_ = s.RegisterPrompt(Prompt{
			Name:        "mode:audit",
			Description: "Run audit mode",
			Arguments:   []PromptArgument{{Name: "goal", Required: true}},
		}, func(_ context.Context, args map[string]string) (PromptResult, error) {
			return PromptResult{
				Description: "audit prompt",
				Messages: []PromptMessage{{
					Role:    "user",
					Content: Content{Type: "text", Text: "audit: " + args["goal"]},
				}},
			}, nil
		})
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	prompts, err := c.ListPrompts(ctx)
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	if len(prompts) != 1 || prompts[0].Name != "mode:audit" {
		t.Fatalf("prompts = %+v", prompts)
	}

	res, err := c.GetPrompt(ctx, "mode:audit", map[string]string{"goal": "auth"})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	if len(res.Messages) != 1 || res.Messages[0].Content.Text != "audit: auth" {
		t.Fatalf("prompt result = %+v", res)
	}
}

func TestElicitationCreateRoundtrip(t *testing.T) {
	var srvRef *Server
	c, cleanup := pipedServer(t, func(s *Server) {
		srvRef = s
		_ = s.RegisterTool(Tool{Name: "deploy"}, func(ctx context.Context, _ json.RawMessage) ToolResult {
			if !srvRef.CanElicit(ctx) {
				return ErrorResult("elicitation unavailable")
			}
			el, err := srvRef.Elicit(ctx, ElicitRequest{
				Message:         "Deploy to production?",
				RequestedSchema: json.RawMessage(`{"type":"object","properties":{"option":{"type":"string","enum":["canary","abort"]}},"required":["option"]}`),
			})
			if err != nil {
				return ErrorResult(err.Error())
			}
			if el.Action != ElicitAccept {
				return ErrorResult("declined")
			}
			opt, _ := el.Content["option"].(string)
			return TextResult("chosen:" + opt)
		})
	})
	defer cleanup()

	c.ElicitationHandler = func(_ context.Context, req ElicitRequest) (ElicitResult, error) {
		if req.Message != "Deploy to production?" {
			return ElicitResult{Action: ElicitDecline}, nil
		}
		return ElicitResult{
			Action:  ElicitAccept,
			Content: map[string]any{"option": "canary"},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	res, err := c.CallTool(ctx, "deploy", nil)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError || res.Content[0].Text != "chosen:canary" {
		t.Fatalf("unexpected tool result: %+v", res)
	}
}

func TestElicitationCapabilitiesParsing(t *testing.T) {
	cases := []struct {
		name     string
		capsJSON string
		wantForm bool
		wantURL  bool
	}{
		{"missing", `{}`, false, false},
		{"null", `{"elicitation":null}`, false, false},
		{"empty_object_form_compat", `{"elicitation":{}}`, true, false},
		{"explicit_form", `{"elicitation":{"form":{}}}`, true, false},
		{"explicit_url", `{"elicitation":{"url":{}}}`, false, true},
		{"both", `{"elicitation":{"form":{},"url":{}}}`, true, true},
		{"null_form_with_url", `{"elicitation":{"form":null,"url":{}}}`, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var caps map[string]any
			if err := json.Unmarshal([]byte(tc.capsJSON), &caps); err != nil {
				t.Fatalf("unmarshal caps: %v", err)
			}
			gotForm, gotURL := parseElicitationCapabilities(caps)
			if gotForm != tc.wantForm || gotURL != tc.wantURL {
				t.Fatalf("caps %s: got (form=%v, url=%v), want (%v, %v)",
					tc.capsJSON, gotForm, gotURL, tc.wantForm, tc.wantURL)
			}
		})
	}
}

func TestElicitationURLModeRoundtripAndGuards(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	_ = s.RegisterTool(Tool{Name: "oauth_step"}, func(ctx context.Context, args json.RawMessage) ToolResult {
		var p struct {
			URL string `json:"url"`
			ID  string `json:"id"`
		}
		_ = json.Unmarshal(args, &p)
		if s.CanElicit(ctx) {
			return ErrorResult("expected CanElicit=false for url-only client")
		}
		if !s.CanElicitURL(ctx) {
			return ErrorResult("expected CanElicitURL=true")
		}
		el, err := s.ElicitURL(ctx, "Authorize in browser", p.URL, p.ID)
		if err != nil {
			return ErrorResult(err.Error())
		}
		return TextResult(string(el.Action))
	})

	// Scheme & empty input guards fail immediately even without a URL-capable session.
	badCases := []struct {
		name   string
		rawURL string
		id     string
	}{
		{"empty_url", "", "id-1"},
		{"blank_id", "https://example.com/auth", "   "},
		{"javascript_scheme", "javascript:alert(1)", "id-2"},
		{"file_scheme", "file:///etc/passwd", "id-3"},
		{"data_scheme", "data:text/html,hi", "id-4"},
		{"https_no_host", "https://", "id-5"},
		{"http_no_host", "http:///path", "id-6"},
	}
	for _, bc := range badCases {
		t.Run("reject_"+bc.name, func(t *testing.T) {
			if _, err := s.ElicitURL(context.Background(), "msg", bc.rawURL, bc.id); err == nil {
				t.Fatalf("expected error for url=%q id=%q", bc.rawURL, bc.id)
			}
		})
	}

	// End-to-end piped roundtrip with a URL-only client (capabilities.elicitation.url).
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- s.Serve(context.Background(), c2sR, s2cW)
		_ = s2cW.Close()
	}()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
		<-done
	}()

	dec := json.NewDecoder(s2cR)
	send := func(line string) {
		t.Helper()
		if _, err := io.WriteString(c2sW, line+"\n"); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	// 1. Initialize advertising only url-mode elicitation.
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"elicitation":{"url":{}}},"clientInfo":{"name":"url-client","version":"1.0"}}}`)
	var initResp Message
	if err := dec.Decode(&initResp); err != nil {
		t.Fatalf("decode init: %v", err)
	}
	if initResp.Error != nil {
		t.Fatalf("init error: %+v", initResp.Error)
	}

	// 2. Call oauth_step with https URL.
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"oauth_step","arguments":{"url":"https://example.com/oauth?state=abc","id":"elicit-42"}}}`)
	var srvReq Message
	if err := dec.Decode(&srvReq); err != nil {
		t.Fatalf("decode elicit req: %v", err)
	}
	if srvReq.Method != "elicitation/create" {
		t.Fatalf("expected elicitation/create, got %q", srvReq.Method)
	}
	var gotReq map[string]any
	if err := json.Unmarshal(srvReq.Params, &gotReq); err != nil {
		t.Fatalf("decode elicit params: %v", err)
	}
	if gotReq["mode"] != ElicitModeURL || gotReq["url"] != "https://example.com/oauth?state=abc" || gotReq["elicitationId"] != "elicit-42" {
		t.Fatalf("unexpected url-mode elicit params: %+v", gotReq)
	}
	if _, hasSchema := gotReq["requestedSchema"]; hasSchema {
		t.Fatalf("url-mode elicit request must omit requestedSchema: %+v", gotReq)
	}

	reply, _ := json.Marshal(Message{
		JSONRPC: "2.0",
		ID:      srvReq.ID,
		Result:  json.RawMessage(`{"action":"accept"}`),
	})
	send(string(reply))

	var toolResp Message
	if err := dec.Decode(&toolResp); err != nil {
		t.Fatalf("decode tool resp: %v", err)
	}
	var tr ToolResult
	if err := json.Unmarshal(toolResp.Result, &tr); err != nil {
		t.Fatalf("decode ToolResult: %v", err)
	}
	if tr.IsError || len(tr.Content) == 0 || tr.Content[0].Text != "accept" {
		t.Fatalf("unexpected tool result: %+v", tr)
	}
}

func TestElicitationFormModeRejectsURLElicit(t *testing.T) {
	var srvRef *Server
	c, cleanup := pipedServer(t, func(s *Server) {
		srvRef = s
		_ = s.RegisterTool(Tool{Name: "check"}, func(ctx context.Context, _ json.RawMessage) ToolResult {
			if !srvRef.CanElicit(ctx) {
				return ErrorResult("expected CanElicit=true for empty {} elicitation cap")
			}
			if srvRef.CanElicitURL(ctx) {
				return ErrorResult("expected CanElicitURL=false for empty {} elicitation cap")
			}
			if _, err := srvRef.ElicitURL(ctx, "auth", "http://127.0.0.1:9999/cb", "id-1"); err == nil {
				return ErrorResult("expected ElicitURL to fail for form-only client")
			}
			return TextResult("ok")
		})
	})
	defer cleanup()

	c.ElicitationHandler = func(_ context.Context, _ ElicitRequest) (ElicitResult, error) {
		return ElicitResult{Action: ElicitAccept}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	res, err := c.CallTool(ctx, "check", nil)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError || res.Content[0].Text != "ok" {
		t.Fatalf("unexpected tool result: %+v", res)
	}
}

func TestServeHTTP_StreamableHTTPProtocol(t *testing.T) {
	s := NewServer("uta", "0.14.0")
	_ = s.RegisterTool(Tool{Name: "echo"}, func(_ context.Context, args json.RawMessage) ToolResult {
		return TextResult(string(args))
	})
	ts := httptest.NewServer(s)
	defer ts.Close()

	// 1. GET metadata
	resGet, err := http.Get(ts.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resGet.Body.Close()
	if resGet.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d", resGet.StatusCode)
	}

	// 2. Notification returns 202 Accepted
	resNotif, err := http.Post(ts.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if err != nil {
		t.Fatalf("POST notif: %v", err)
	}
	_ = resNotif.Body.Close()
	if resNotif.StatusCode != http.StatusAccepted {
		t.Fatalf("notif status = %d, want 202", resNotif.StatusCode)
	}

	// 3. Tool call returns 200 OK JSON-RPC response
	resCall, err := http.Post(ts.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"echo","arguments":{"hi":"mcp"}}}`))
	if err != nil {
		t.Fatalf("POST call: %v", err)
	}
	defer resCall.Body.Close()
	if resCall.StatusCode != http.StatusOK {
		t.Fatalf("call status = %d, want 200", resCall.StatusCode)
	}
	var msg Message
	if err := json.NewDecoder(resCall.Body).Decode(&msg); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if msg.Error != nil || !strings.Contains(string(msg.Result), "mcp") {
		t.Fatalf("unexpected response: %+v %s", msg, string(msg.Result))
	}

	// 4. Batch request returns 200 OK JSON array
	resBatch, err := http.Post(ts.URL, "application/json", strings.NewReader(`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"}]`))
	if err != nil {
		t.Fatalf("POST batch: %v", err)
	}
	defer resBatch.Body.Close()
	if resBatch.StatusCode != http.StatusOK {
		t.Fatalf("batch status = %d, want 200", resBatch.StatusCode)
	}
	var batchOut []Message
	if err := json.NewDecoder(resBatch.Body).Decode(&batchOut); err != nil || len(batchOut) != 1 || string(batchOut[0].ID) != "1" {
		t.Fatalf("batch response = %+v, err=%v", batchOut, err)
	}

	// 5. Cross-origin CSRF blocked
	reqCSRF, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	reqCSRF.Header.Set("Origin", "https://evil.example.com")
	resCSRF, err := http.DefaultClient.Do(reqCSRF)
	if err != nil {
		t.Fatalf("POST csrf: %v", err)
	}
	_ = resCSRF.Body.Close()
	if resCSRF.StatusCode != http.StatusForbidden {
		t.Fatalf("csrf status = %d, want 403", resCSRF.StatusCode)
	}

	// 6. Evil Host DNS-rebinding blocked
	reqHost, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	reqHost.Host = "evil.example.com"
	resHost, err := http.DefaultClient.Do(reqHost)
	if err != nil {
		t.Fatalf("POST evil host: %v", err)
	}
	_ = resHost.Body.Close()
	if resHost.StatusCode != http.StatusForbidden {
		t.Fatalf("evil host status = %d, want 403", resHost.StatusCode)
	}
}
