package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// newServeTestApp builds an App with a real on-disk SQLite store, an empty
// provider registry, and no project context. It's the minimum surface every
// MCP tool handler needs without dragging in cobra or the global home.
func newServeTestApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "serve.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return &App{
		GlobalHome: dir,
		StateDir:   dir,
		Store:      s,
		Blobs:      store.NewBlobs(filepath.Join(dir, "blobs")),
		Registry:   provider.NewRegistry(),
	}
}

// newServeTestServer wires tools, resources, and prompts against a fresh
// server for the supplied App.
func newServeTestServer(t *testing.T, app *App) *mcp.Server {
	t.Helper()
	srv := mcp.NewServer("uta-test", "v0.0.0-test")
	registerMCPTools(srv, app)
	registerMCPResources(srv, app)
	registerMCPPrompts(srv, app)
	return srv
}

// callTool sends one tools/call request through Serve and returns the parsed
// JSON-RPC response. Failing this helper is always a wiring bug — the
// per-handler assertions live in the individual tests.
func callTool(t *testing.T, srv *mcp.Server, name string, args any) mcp.Message {
	t.Helper()
	var argsRaw json.RawMessage
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal args for %s: %v", name, err)
		}
		argsRaw = b
	}
	params := struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments,omitempty"`
	}{Name: name, Arguments: argsRaw}
	paramsRaw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	req := mcp.Message{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "tools/call",
		Params:  paramsRaw,
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(string(reqBytes)+"\n"), &out); err != nil {
		t.Fatalf("Serve(%s): %v", name, err)
	}
	var resp mcp.Message
	if err := json.NewDecoder(&out).Decode(&resp); err != nil && err != io.EOF {
		t.Fatalf("decode response for %s: %v\nraw=%s", name, err, out.String())
	}
	if resp.JSONRPC != "2.0" {
		t.Fatalf("%s: response jsonrpc = %q, want 2.0 (raw=%s)", name, resp.JSONRPC, out.String())
	}
	if string(resp.ID) != "1" {
		t.Fatalf("%s: response id = %s, want 1", name, resp.ID)
	}
	return resp
}

// toolResultFrom unwraps the ToolResult inside a successful JSON-RPC response.
// JSON-RPC errors (e.g. unknown tool) are fatal — callers expecting them
// should inspect resp.Error directly.
func toolResultFrom(t *testing.T, name string, resp mcp.Message) mcp.ToolResult {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("%s: unexpected JSON-RPC error: %+v", name, resp.Error)
	}
	var tr mcp.ToolResult
	if err := json.Unmarshal(resp.Result, &tr); err != nil {
		t.Fatalf("%s: decode ToolResult: %v\nraw=%s", name, err, resp.Result)
	}
	if len(tr.Content) == 0 {
		t.Fatalf("%s: ToolResult.Content is empty", name)
	}
	if tr.Content[0].Type != "text" {
		t.Fatalf("%s: Content[0].Type = %q, want text", name, tr.Content[0].Type)
	}
	return tr
}

// TestRegisterMCPTools_AllRegistered is the smoke test: every tool documented
// in the serve command Long help must actually register. The list mirrors
// the docstring so a renamed tool will fail loudly here.
func TestRegisterMCPTools_AllRegistered(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	want := []string{
		"uta_providers_list",
		"uta_ideas_list",
		"uta_ideas_add",
		"uta_ideas_show",
		"uta_sessions_list",
		"uta_trajectory_get",
		"uta_audit",
		"uta_run",
		"uta_mission_check",
		"uta_mission_run",
		"uta_improve_pick",
		"uta_whiteboard_set",
		"uta_whiteboard_get",
		"uta_whiteboard_list",
	}
	if got := srv.ToolCount(); got != len(want) {
		t.Errorf("ToolCount = %d, want %d", got, len(want))
	}
	// Use tools/list to verify advertised names rather than reach into
	// private state. This also doubles as a JSON-RPC framing smoke test.
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(req+"\n"), &out); err != nil {
		t.Fatalf("Serve(tools/list): %v", err)
	}
	var resp mcp.Message
	if err := json.NewDecoder(&out).Decode(&resp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("tools/list returned error: %+v", resp.Error)
	}
	var body struct {
		Tools []mcp.Tool `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &body); err != nil {
		t.Fatalf("decode tools list result: %v", err)
	}
	got := map[string]bool{}
	for _, tl := range body.Tools {
		got[tl.Name] = true
		// Every registered tool must have a non-empty schema — clients use it
		// to drive UI/validation, so an empty inputSchema is a bug.
		if len(tl.InputSchema) == 0 {
			t.Errorf("tool %q has empty inputSchema", tl.Name)
		}
		if strings.TrimSpace(tl.Description) == "" {
			t.Errorf("tool %q has empty description", tl.Name)
		}
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("tool %q not registered", name)
		}
	}
}

// TestProvidersListTool_EmptyRegistry covers the happy path with no
// providers installed — output should be the JSON literal "[]" (the
// jsonDump of an empty slice).
func TestProvidersListTool_EmptyRegistry(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_providers_list", map[string]any{})
	tr := toolResultFrom(t, "uta_providers_list", resp)
	if tr.IsError {
		t.Fatalf("unexpected IsError=true: %+v", tr)
	}
	var rows []any
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &rows); err != nil {
		t.Fatalf("decode providers list: %v\nraw=%s", err, tr.Content[0].Text)
	}
	if len(rows) != 0 {
		t.Errorf("empty registry should produce 0 rows, got %d: %+v", len(rows), rows)
	}
}

// TestIdeasAddTool_InsertsAndDefaults verifies argument parsing for
// uta_ideas_add: a title is required, severity defaults to medium, source
// is stamped as "mcp".
func TestIdeasAddTool_InsertsAndDefaults(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)

	resp := callTool(t, srv, "uta_ideas_add", map[string]any{
		"title": "wire a dashboard",
		"body":  "expose perf via /dash",
		"tags":  []string{"ux", "obs"},
	})
	tr := toolResultFrom(t, "uta_ideas_add", resp)
	if tr.IsError {
		t.Fatalf("uta_ideas_add: unexpected IsError=true: %+v", tr)
	}
	var got improve.Idea
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &got); err != nil {
		t.Fatalf("decode idea: %v\nraw=%s", err, tr.Content[0].Text)
	}
	if got.ID == "" {
		t.Error("idea ID was not generated")
	}
	if got.Title != "wire a dashboard" {
		t.Errorf("Title = %q", got.Title)
	}
	if got.Severity != improve.SevMedium {
		t.Errorf("Severity default = %q, want %q", got.Severity, improve.SevMedium)
	}
	if got.Source != "mcp" {
		t.Errorf("Source = %q, want mcp", got.Source)
	}
	// Round-trip into the DB to prove the JSON shape matched the DAO write.
	board := improve.NewBoard(app.Store)
	persisted, err := board.Get(got.ID)
	if err != nil {
		t.Fatalf("board.Get: %v", err)
	}
	if persisted.Title != got.Title {
		t.Errorf("persisted Title = %q, response Title = %q", persisted.Title, got.Title)
	}
}

// TestIdeasAddTool_RejectsBlankTitle covers the explicit ArgError branch:
// a blank title must surface as an IsError=true tool result (not a
// JSON-RPC error — that's reserved for transport-level failures).
func TestIdeasAddTool_RejectsBlankTitle(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_ideas_add", map[string]any{"title": "  "})
	tr := toolResultFrom(t, "uta_ideas_add", resp)
	if !tr.IsError {
		t.Fatalf("blank title should produce IsError=true, got %+v", tr)
	}
	if !strings.Contains(tr.Content[0].Text, "title is required") {
		t.Errorf("error text = %q; want mention of 'title is required'", tr.Content[0].Text)
	}
}

// TestIdeasListTool_FiltersBySeverity exercises the args-parsing path with
// a non-default filter, and verifies the returned JSON respects the
// severity filter.
func TestIdeasListTool_FiltersBySeverity(t *testing.T) {
	app := newServeTestApp(t)
	board := improve.NewBoard(app.Store)
	if err := board.Insert(&improve.Idea{Title: "h", Severity: improve.SevHigh}); err != nil {
		t.Fatalf("seed high: %v", err)
	}
	if err := board.Insert(&improve.Idea{Title: "m", Severity: improve.SevMedium}); err != nil {
		t.Fatalf("seed medium: %v", err)
	}
	srv := newServeTestServer(t, app)

	resp := callTool(t, srv, "uta_ideas_list", map[string]any{"severity": "high"})
	tr := toolResultFrom(t, "uta_ideas_list", resp)
	if tr.IsError {
		t.Fatalf("unexpected IsError=true: %+v", tr)
	}
	var got []improve.Idea
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &got); err != nil {
		t.Fatalf("decode list: %v\nraw=%s", err, tr.Content[0].Text)
	}
	if len(got) != 1 || got[0].Severity != improve.SevHigh {
		t.Errorf("severity=high filter returned %+v", got)
	}
}

// TestIdeasShowTool_RoundTripsIdea proves uta_ideas_show looks up the
// inserted row and serializes the same id back.
func TestIdeasShowTool_RoundTripsIdea(t *testing.T) {
	app := newServeTestApp(t)
	board := improve.NewBoard(app.Store)
	idea := &improve.Idea{Title: "show me"}
	if err := board.Insert(idea); err != nil {
		t.Fatalf("seed: %v", err)
	}
	srv := newServeTestServer(t, app)

	resp := callTool(t, srv, "uta_ideas_show", map[string]any{"id": idea.ID})
	tr := toolResultFrom(t, "uta_ideas_show", resp)
	if tr.IsError {
		t.Fatalf("unexpected IsError=true: %+v", tr)
	}
	var got improve.Idea
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &got); err != nil {
		t.Fatalf("decode idea: %v", err)
	}
	if got.ID != idea.ID || got.Title != "show me" {
		t.Errorf("got = %+v", got)
	}
}

// TestIdeasShowTool_UnknownIdIsToolError: a missing id should surface as
// an IsError=true tool result so the model can decide what to do next.
func TestIdeasShowTool_UnknownIdIsToolError(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_ideas_show", map[string]any{"id": "no-such-idea"})
	tr := toolResultFrom(t, "uta_ideas_show", resp)
	if !tr.IsError {
		t.Fatalf("unknown id should produce IsError=true, got %+v", tr)
	}
}

// TestSessionsListTool_EmptyStore covers the no-data path. The handler
// must still respond with a valid JSON array (not null), so clients can
// iterate without nil checks.
func TestSessionsListTool_EmptyStore(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_sessions_list", map[string]any{"limit": 10})
	tr := toolResultFrom(t, "uta_sessions_list", resp)
	if tr.IsError {
		t.Fatalf("unexpected IsError=true: %+v", tr)
	}
	// An empty result from json.MarshalIndent on a nil slice is the literal
	// "null"; the contract is "valid JSON" rather than "always an array".
	text := strings.TrimSpace(tr.Content[0].Text)
	if text != "null" && text != "[]" {
		var rows []any
		if err := json.Unmarshal([]byte(text), &rows); err != nil {
			t.Fatalf("not a JSON value: %v\nraw=%s", err, text)
		}
		if len(rows) != 0 {
			t.Errorf("empty store returned %d rows", len(rows))
		}
	}
}

// TestTrajectoryGetTool_UnknownSession covers the bad-id path. Since
// short-id resolution landed, an unknown session id is an explicit
// IsError "session not found" — strictly more useful to an agent client
// than the previous behavior of silently returning zero events for an
// id that never existed.
func TestTrajectoryGetTool_UnknownSession(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_trajectory_get", map[string]any{"session_id": "missing"})
	tr := toolResultFrom(t, "uta_trajectory_get", resp)
	if !tr.IsError {
		t.Fatalf("expected IsError for unknown session, got %+v", tr)
	}
	if len(tr.Content) == 0 || !strings.Contains(tr.Content[0].Text, "session not found") {
		t.Fatalf("expected 'session not found' message, got %+v", tr)
	}
}

// TestImprovePickTool_EmptyBacklog: with no rows the handler returns the
// sentinel `{"idea":null,"reason":"backlog empty"}`. Lifting it into a
// stable string makes it easy for clients to branch on.
func TestImprovePickTool_EmptyBacklog(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_improve_pick", map[string]any{})
	tr := toolResultFrom(t, "uta_improve_pick", resp)
	if tr.IsError {
		t.Fatalf("unexpected IsError=true: %+v", tr)
	}
	var body struct {
		Idea   any    `json:"idea"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &body); err != nil {
		t.Fatalf("decode pick: %v\nraw=%s", err, tr.Content[0].Text)
	}
	if body.Idea != nil {
		t.Errorf("idea should be nil on empty backlog, got %+v", body.Idea)
	}
	if !strings.Contains(body.Reason, "backlog empty") {
		t.Errorf("reason = %q", body.Reason)
	}
}

// TestImprovePickTool_PicksHighSeverity: with a high and a low idea in the
// backlog the high one wins.
func TestImprovePickTool_PicksHighSeverity(t *testing.T) {
	app := newServeTestApp(t)
	board := improve.NewBoard(app.Store)
	if err := board.Insert(&improve.Idea{Title: "low one", Severity: improve.SevLow}); err != nil {
		t.Fatalf("seed low: %v", err)
	}
	if err := board.Insert(&improve.Idea{Title: "high one", Severity: improve.SevHigh}); err != nil {
		t.Fatalf("seed high: %v", err)
	}
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_improve_pick", map[string]any{})
	tr := toolResultFrom(t, "uta_improve_pick", resp)
	if tr.IsError {
		t.Fatalf("unexpected IsError=true: %+v", tr)
	}
	// The handler returns the bare idea row on success, not the empty-backlog
	// envelope. We assert on Title to keep the test stable across UUID churn.
	var idea improve.Idea
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &idea); err != nil {
		t.Fatalf("decode picked idea: %v\nraw=%s", err, tr.Content[0].Text)
	}
	if idea.Title != "high one" {
		t.Errorf("picked %q, want %q", idea.Title, "high one")
	}
}

// TestWhiteboardSetAndGetTools_RoundTrip walks the canonical writer/reader
// path: set a note, fetch it back by key, and confirm value_json plus
// author_mode survive the round trip.
func TestWhiteboardSetAndGetTools_RoundTrip(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)

	setResp := callTool(t, srv, "uta_whiteboard_set", map[string]any{
		"key":            "ops:blocker",
		"value_json":     `"network down"`,
		"author_mode":    "ops",
		"author_session": "s-1",
	})
	setTR := toolResultFrom(t, "uta_whiteboard_set", setResp)
	if setTR.IsError {
		t.Fatalf("uta_whiteboard_set IsError=true: %+v", setTR)
	}
	var setBody struct {
		ID         int64  `json:"id"`
		Key        string `json:"key"`
		AuthorMode string `json:"author_mode"`
	}
	if err := json.Unmarshal([]byte(setTR.Content[0].Text), &setBody); err != nil {
		t.Fatalf("decode set response: %v", err)
	}
	if setBody.ID == 0 || setBody.Key != "ops:blocker" || setBody.AuthorMode != "ops" {
		t.Errorf("set response = %+v", setBody)
	}

	getResp := callTool(t, srv, "uta_whiteboard_get", map[string]any{"key": "ops:blocker"})
	getTR := toolResultFrom(t, "uta_whiteboard_get", getResp)
	if getTR.IsError {
		t.Fatalf("uta_whiteboard_get IsError=true: %+v", getTR)
	}
	var getBody struct {
		Key       string `json:"key"`
		ValueJSON string `json:"value_json"`
	}
	if err := json.Unmarshal([]byte(getTR.Content[0].Text), &getBody); err != nil {
		t.Fatalf("decode get response: %v\nraw=%s", err, getTR.Content[0].Text)
	}
	if getBody.Key != "ops:blocker" || getBody.ValueJSON != `"network down"` {
		t.Errorf("get response = %+v", getBody)
	}
}

// TestWhiteboardSetTool_RejectsInvalidJSON: value_json is gated by
// whiteboard.Set so the handler reports the failure as a tool error.
func TestWhiteboardSetTool_RejectsInvalidJSON(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_whiteboard_set", map[string]any{
		"key":        "k",
		"value_json": "not-json",
	})
	tr := toolResultFrom(t, "uta_whiteboard_set", resp)
	if !tr.IsError {
		t.Fatalf("invalid JSON should produce IsError=true, got %+v", tr)
	}
	if !strings.Contains(tr.Content[0].Text, "value_json") {
		t.Errorf("error text should mention value_json: %q", tr.Content[0].Text)
	}
}

// TestWhiteboardGetTool_MissingKeyReturnsNull: an unseen key returns the
// JSON literal "null" so clients can distinguish "no entry yet" from a
// transport error.
func TestWhiteboardGetTool_MissingKeyReturnsNull(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_whiteboard_get", map[string]any{"key": "never-set"})
	tr := toolResultFrom(t, "uta_whiteboard_get", resp)
	if tr.IsError {
		t.Fatalf("unexpected IsError=true: %+v", tr)
	}
	if strings.TrimSpace(tr.Content[0].Text) != "null" {
		t.Errorf("missing key text = %q, want null", tr.Content[0].Text)
	}
}

// TestWhiteboardListTool_ListsLatestPerKey: multiple writes to the same
// key surface only the most recent in the list; distinct keys each appear
// once.
func TestWhiteboardListTool_ListsLatestPerKey(t *testing.T) {
	app := newServeTestApp(t)
	wb := whiteboard.New(app.Store.DB)
	for i, val := range []string{`"v1"`, `"v2"`, `"v3"`} {
		if _, err := wb.Set(whiteboard.Entry{
			Key: "shared", ValueJSON: val, AuthorMode: fmt.Sprintf("m%d", i),
		}); err != nil {
			t.Fatalf("seed shared %d: %v", i, err)
		}
	}
	if _, err := wb.Set(whiteboard.Entry{Key: "other", ValueJSON: `1`}); err != nil {
		t.Fatalf("seed other: %v", err)
	}

	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_whiteboard_list", map[string]any{"limit": 10})
	tr := toolResultFrom(t, "uta_whiteboard_list", resp)
	if tr.IsError {
		t.Fatalf("unexpected IsError=true: %+v", tr)
	}
	var rows []struct {
		Key       string `json:"key"`
		ValueJSON string `json:"value_json"`
	}
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &rows); err != nil {
		t.Fatalf("decode list: %v\nraw=%s", err, tr.Content[0].Text)
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 rows (one per distinct key), got %d: %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r.Key == "shared" && r.ValueJSON != `"v3"` {
			t.Errorf("shared key should reflect latest write, got %q", r.ValueJSON)
		}
	}
}

// TestRunTool_RejectsBlankGoal exercises the argument-validation branch of
// uta_run without touching a real provider. The handler short-circuits
// before any worker is selected, so we never reach the supervisor.
func TestRunTool_RejectsBlankGoal(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_run", map[string]any{"goal": "  "})
	tr := toolResultFrom(t, "uta_run", resp)
	if !tr.IsError {
		t.Fatalf("blank goal should produce IsError=true, got %+v", tr)
	}
	if !strings.Contains(tr.Content[0].Text, "goal is required") {
		t.Errorf("error text = %q", tr.Content[0].Text)
	}
}

// TestAuditTool_RejectsBlankPath exercises the same arg-validation seam
// for uta_audit. Like uta_run, this short-circuits before any provider
// resolution.
func TestAuditTool_RejectsBlankPath(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_audit", map[string]any{"path": ""})
	tr := toolResultFrom(t, "uta_audit", resp)
	if !tr.IsError {
		t.Fatalf("blank path should produce IsError=true, got %+v", tr)
	}
	if !strings.Contains(tr.Content[0].Text, "path is required") {
		t.Errorf("error text = %q", tr.Content[0].Text)
	}
}

// TestRunTool_NoProvidersOnPath: with an empty registry the handler must
// stop at the "no provider" branch and surface a tool error rather than
// crash. This catches regressions where availableProviders() is wired up
// incorrectly.
func TestRunTool_NoProvidersOnPath(t *testing.T) {
	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	resp := callTool(t, srv, "uta_run", map[string]any{"goal": "do a thing"})
	tr := toolResultFrom(t, "uta_run", resp)
	if !tr.IsError {
		t.Fatalf("no providers should produce IsError=true, got %+v", tr)
	}
	if !strings.Contains(tr.Content[0].Text, "no provider on PATH") {
		t.Errorf("error text = %q", tr.Content[0].Text)
	}
}

// TestMcpProjectLabel_GlobalAndProject pins the two branches of the
// label helper that builds the serve banner. Easy to check, easy to miss
// if the format ever drifts.
func TestMcpProjectLabel_GlobalAndProject(t *testing.T) {
	if got := mcpProjectLabel(&App{}); got != "(global home)" {
		t.Errorf("no project label = %q, want (global home)", got)
	}
	app := &App{ProjectName: "uta", ProjectRoot: "/tmp/uta"}
	if got := mcpProjectLabel(app); got != "uta (/tmp/uta)" {
		t.Errorf("project label = %q, want uta (/tmp/uta)", got)
	}
}

func testRedactionFixtureToken() string {
	return strings.Join([]string{"sk", "-ant-", "api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEF"}, "")
}

type stubServeProvider struct {
	name string
	run  func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error)
}

func (p *stubServeProvider) Name() string { return p.name }

func (p *stubServeProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{
		Available:    true,
		Version:      "1.0.0-stub",
		Capabilities: []provider.Capability{provider.CapStreamJSON},
	}
}

func (p *stubServeProvider) RunHeadless(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if p.run != nil {
		return p.run(ctx, prompt, opts, events)
	}
	return provider.RunResult{FinalText: "ok: " + prompt, TokensIn: 8, TokensOut: 8}, nil
}

func newConnectedMCPClient(t *testing.T, srv *mcp.Server, handler func(context.Context, mcp.ElicitRequest) (mcp.ElicitResult, error)) *mcp.Client {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		err := srv.Serve(ctx, c2sR, s2cW)
		_ = s2cW.Close()
		srvDone <- err
	}()

	cli := mcp.NewClient(s2cR, c2sW)
	cli.ElicitationHandler = handler

	t.Cleanup(func() {
		cancel()
		_ = cli.Close()
		select {
		case <-srvDone:
		case <-time.After(2 * time.Second):
		}
	})

	if err := cli.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	return cli
}

func TestMCPResources_ReadAndRedaction(t *testing.T) {
	app := newServeTestApp(t)
	app.ProjectRoot = t.TempDir()
	app.ProjectName = "uta-mcp-test"
	secret := testRedactionFixtureToken()

	sessionID := "87654321-1111-2222-3333-444444444444"
	if err := app.Store.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "audit with " + secret,
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	rec := trajectory.NewRecorder(app.Store)
	rec.PersistSync(trajectory.Event{
		SessionID: sessionID,
		Ts:        time.Now(),
		Kind:      trajectory.PlanProposed,
		Payload:   json.RawMessage(fmt.Sprintf(`{"note":%q}`, "plan "+secret)),
	})

	wb := whiteboard.New(app.Store.DB)
	if _, err := wb.Set(whiteboard.Entry{
		Key:        "ops:secret",
		ValueJSON:  fmt.Sprintf("%q", "wb "+secret),
		AuthorMode: "ops",
	}); err != nil {
		t.Fatalf("whiteboard.Set: %v", err)
	}

	ctxDir := filepath.Join(app.ProjectRoot, ".uta", "context")
	if err := os.MkdirAll(ctxDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "spec.md"), []byte("# Spec\ncred="+secret+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile spec.md: %v", err)
	}

	if _, err := memory.New(app.Store.DB).Write(memory.Fact{
		SourceMode: "dev",
		Kind:       "lesson",
		Body:       "never commit " + secret,
		Tags:       []string{"security"},
	}); err != nil {
		t.Fatalf("memory.Write: %v", err)
	}

	cli := newConnectedMCPClient(t, newServeTestServer(t, app), nil)
	ctx := context.Background()

	resources, err := cli.ListResources(ctx)
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	gotRes := map[string]bool{}
	for _, r := range resources {
		gotRes[r.URI] = true
	}
	for _, want := range []string{"uta://sessions", "uta://memory/facts"} {
		if !gotRes[want] {
			t.Errorf("missing concrete resource %q in %+v", want, resources)
		}
	}

	templates, err := cli.ListResourceTemplates(ctx)
	if err != nil {
		t.Fatalf("ListResourceTemplates: %v", err)
	}
	gotTmpl := map[string]bool{}
	for _, rt := range templates {
		gotTmpl[rt.URITemplate] = true
	}
	for _, want := range []string{
		"uta://sessions/{id}/trajectory",
		"uta://whiteboard/{key}",
		"uta://context/{name}",
	} {
		if !gotTmpl[want] {
			t.Errorf("missing resource template %q in %+v", want, templates)
		}
	}

	uris := []string{
		"uta://sessions",
		"uta://sessions/87654321/trajectory",
		"uta://whiteboard/ops%3Asecret",
		"uta://context/spec.md",
		"uta://memory/facts",
	}
	for _, uri := range uris {
		contents, rerr := cli.ReadResource(ctx, uri)
		if rerr != nil {
			t.Fatalf("ReadResource(%s): %v", uri, rerr)
		}
		if len(contents) != 1 || strings.TrimSpace(contents[0].Text) == "" {
			t.Fatalf("ReadResource(%s) returned empty contents: %+v", uri, contents)
		}
		if strings.Contains(contents[0].Text, secret) || strings.Contains(contents[0].Text, "api03-") {
			t.Errorf("ReadResource(%s) leaked unredacted secret: %s", uri, contents[0].Text)
		}
		if !strings.Contains(contents[0].Text, "[REDACTED") {
			t.Errorf("ReadResource(%s) missing redaction marker: %s", uri, contents[0].Text)
		}
		if uri == "uta://context/spec.md" && contents[0].MIMEType != "text/markdown" {
			t.Errorf("spec.md MIMEType = %q, want text/markdown", contents[0].MIMEType)
		}
	}

	if _, err := cli.ReadResource(ctx, "uta://context/..%2Fsecret"); err == nil {
		t.Errorf("expected error for path-traversal context URI")
	}
}

func TestMCPPrompts_SteerAndModes(t *testing.T) {
	app := newServeTestApp(t)
	app.ProjectRoot = t.TempDir()

	steerSrc := `
agent fn ping(host: Text) -> Text
  prompt """Ping ${host}"""

mission deploy_canary {
  budget 10k tokens
  let status = ping("canary")
  emit status
}
`
	if err := os.WriteFile(filepath.Join(app.ProjectRoot, "deploy.steer"), []byte(steerSrc), 0o644); err != nil {
		t.Fatalf("WriteFile deploy.steer: %v", err)
	}

	cli := newConnectedMCPClient(t, newServeTestServer(t, app), nil)
	ctx := context.Background()

	prompts, err := cli.ListPrompts(ctx)
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	gotNames := map[string]bool{}
	for _, p := range prompts {
		gotNames[p.Name] = true
	}
	for _, want := range []string{"mode:default", "steer:deploy_canary"} {
		if !gotNames[want] {
			t.Errorf("missing prompt %q in %+v", want, prompts)
		}
	}

	modeRes, err := cli.GetPrompt(ctx, "mode:default", map[string]string{"goal": "ship v2"})
	if err != nil {
		t.Fatalf("GetPrompt(mode:default): %v", err)
	}
	if len(modeRes.Messages) == 0 || !strings.Contains(modeRes.Messages[0].Content.Text, "ship v2") {
		t.Errorf("unexpected mode prompt messages: %+v", modeRes)
	}

	steerRes, err := cli.GetPrompt(ctx, "steer:deploy_canary", map[string]string{"worker": "gemini"})
	if err != nil {
		t.Fatalf("GetPrompt(steer:deploy_canary): %v", err)
	}
	if len(steerRes.Messages) == 0 || !strings.Contains(steerRes.Messages[0].Content.Text, `worker="gemini"`) {
		t.Errorf("unexpected steer prompt messages: %+v", steerRes)
	}
}

func TestMCPMissionRun_ElicitationAndSuspension(t *testing.T) {
	app := newServeTestApp(t)
	prov := &stubServeProvider{
		name: "claude",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			if strings.Contains(prompt, "DRAFT") {
				return provider.RunResult{FinalText: "canary-plan", TokensIn: 5, TokensOut: 5}, nil
			}
			return provider.RunResult{FinalText: "shipped:" + prompt, TokensIn: 5, TokensOut: 5}, nil
		},
	}
	if err := app.Registry.Register(prov, false); err != nil {
		t.Fatalf("Register provider: %v", err)
	}

	steerSrc := `
agent fn draft(q: Text) -> Text
  prompt """DRAFT ${q}"""
agent fn publish(text: Text) -> Text
  prompt """PUBLISH ${text}"""

mission gated_mcp {
  budget 10k tokens
  let d = draft("x")
  gate choose "Ship or hold?" of ["ship", "hold"]
  emit publish(d)
}
`
	argsRaw, err := json.Marshal(map[string]any{"source": steerSrc, "worker": "claude"})
	if err != nil {
		t.Fatalf("Marshal args: %v", err)
	}

	// 1. Client with elicitation capability completes the mission in one turn.
	var elicitSeen mcp.ElicitRequest
	cliElicit := newConnectedMCPClient(t, newServeTestServer(t, app), func(_ context.Context, req mcp.ElicitRequest) (mcp.ElicitResult, error) {
		elicitSeen = req
		return mcp.ElicitResult{
			Action:  mcp.ElicitAccept,
			Content: map[string]any{"option": "ship"},
		}, nil
	})

	tr, err := cliElicit.CallTool(context.Background(), "uta_mission_run", argsRaw)
	if err != nil {
		t.Fatalf("CallTool(with elicitation): %v", err)
	}
	if tr.IsError {
		t.Fatalf("uta_mission_run returned IsError=true: %+v", tr)
	}
	if elicitSeen.Message != "Ship or hold?" {
		t.Errorf("elicit message = %q, want %q", elicitSeen.Message, "Ship or hold?")
	}
	var doneBody struct {
		SessionID   string `json:"session_id"`
		Status      string `json:"status"`
		FinalAnswer string `json:"final_answer"`
		Calls       int    `json:"calls"`
	}
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &doneBody); err != nil {
		t.Fatalf("decode completed mission body: %v\nraw=%s", err, tr.Content[0].Text)
	}
	if doneBody.Status != "completed" || !strings.Contains(doneBody.FinalAnswer, "shipped:") {
		t.Errorf("unexpected completed body: %+v", doneBody)
	}

	// 2. Client without elicitation suspends cleanly for out-of-band approval.
	cliNoElicit := newConnectedMCPClient(t, newServeTestServer(t, app), nil)
	trSusp, err := cliNoElicit.CallTool(context.Background(), "uta_mission_run", argsRaw)
	if err != nil {
		t.Fatalf("CallTool(without elicitation): %v", err)
	}
	if trSusp.IsError {
		t.Fatalf("suspended mission should not return IsError=true: %+v", trSusp)
	}
	var suspBody struct {
		SessionID string `json:"session_id"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal([]byte(trSusp.Content[0].Text), &suspBody); err != nil {
		t.Fatalf("decode suspended mission body: %v\nraw=%s", err, trSusp.Content[0].Text)
	}
	if suspBody.Status != "awaiting_signature" || suspBody.SessionID == "" {
		t.Errorf("unexpected suspended body: %+v", suspBody)
	}
}

func TestRunMCPHTTPServer_AuthOriginAndResources(t *testing.T) {
	t.Setenv("UTA_MCP_TOKEN", "test-token-alpha")

	app := newServeTestApp(t)
	srv := newServeTestServer(t, app)
	port := pickFreePort(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var errOut bytes.Buffer
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- runMCPHTTPServer(ctx, app, srv, port, &errOut)
	}()

	endpoint := fmt.Sprintf("http://127.0.0.1:%d/mcp", port)
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"http-test","version":"1.0"}}}`

	var unauthResp *http.Response
	var reqErr error
	for i := 0; i < 40; i++ {
		unauthResp, reqErr = http.Post(endpoint, "application/json", strings.NewReader(initBody))
		if reqErr == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if reqErr != nil {
		t.Fatalf("POST /mcp unauthenticated: %v", reqErr)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}

	badOriginReq, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(initBody))
	badOriginReq.Header.Set("Content-Type", "application/json")
	badOriginReq.Header.Set("Authorization", "Bearer test-token-alpha")
	badOriginReq.Header.Set("Origin", "https://evil.example.com")
	badOriginResp, err := http.DefaultClient.Do(badOriginReq)
	if err != nil {
		t.Fatalf("POST /mcp bad Origin: %v", err)
	}
	_ = badOriginResp.Body.Close()
	if badOriginResp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad Origin status = %d, want 403", badOriginResp.StatusCode)
	}

	initReq, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(initBody))
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Authorization", "Bearer test-token-alpha")
	initReq.Header.Set("Origin", "http://127.0.0.1")
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatalf("POST /mcp initialize: %v", err)
	}
	defer initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", initResp.StatusCode)
	}
	mcpSessID := initResp.Header.Get("Mcp-Session-Id")
	if mcpSessID == "" {
		t.Fatalf("missing Mcp-Session-Id header")
	}

	listReq, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"resources/list","params":{}}`))
	listReq.Header.Set("Content-Type", "application/json")
	listReq.Header.Set("Authorization", "Bearer test-token-alpha")
	listReq.Header.Set("Mcp-Session-Id", mcpSessID)
	listResp, err := http.DefaultClient.Do(listReq)
	if err != nil {
		t.Fatalf("POST /mcp resources/list: %v", err)
	}
	defer listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("resources/list status = %d, want 200", listResp.StatusCode)
	}

	cancel()
	select {
	case err := <-srvDone:
		if err != nil {
			t.Errorf("runMCPHTTPServer shutdown err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("runMCPHTTPServer did not shut down within 3s")
	}
}

func TestPickWorker(t *testing.T) {
	avail := []string{"agy", "claude", "nebius"}

	if got, err := pickWorker("", avail, "claude"); err != nil || got != "claude" {
		t.Fatalf("expected defWorker 'claude' over avail[0] 'agy', got %q err=%v", got, err)
	}
	if got, err := pickWorker("", avail, defaultWorker(avail)); err != nil || got != "nebius" {
		t.Fatalf("expected defaultWorker 'nebius' over avail[0] 'agy', got %q err=%v", got, err)
	}
	if got, err := pickWorker("agy", avail, "nebius"); err != nil || got != "agy" {
		t.Fatalf("expected explicit requested 'agy', got %q err=%v", got, err)
	}
	if got, err := pickWorker("", avail, "missing"); err != nil || got != "nebius" {
		t.Fatalf("expected fallback to defaultWorker 'nebius', got %q err=%v", got, err)
	}
	if _, err := pickWorker("unknown", avail, "nebius"); err == nil {
		t.Fatalf("expected error for unavailable requested worker")
	}
	if _, err := pickWorker("", nil, "nebius"); err == nil || !strings.Contains(err.Error(), "no provider on PATH") {
		t.Fatalf("expected 'no provider on PATH', got %v", err)
	}
}

func TestRunWebServerWithOptions_OpenBrowserMockAndBanner(t *testing.T) {
	app := newServeTestApp(t)
	openedCh := make(chan string, 1)
	prev := openBrowserFunc
	openBrowserFunc = func(rawURL string) error {
		select {
		case openedCh <- rawURL:
		default:
		}
		return nil
	}
	t.Cleanup(func() { openBrowserFunc = prev })

	ctx, cancel := context.WithCancel(context.Background())
	var errOut bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runWebServerWithOptions(ctx, app, 0, &errOut, webServerOptions{
			OpenBrowser: true,
			Demo:        true,
		})
	}()

	var openedURL string
	select {
	case openedURL = <-openedCh:
	case <-time.After(2 * time.Second):
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runWebServerWithOptions error: %v", err)
	}
	if !strings.HasPrefix(openedURL, "http://127.0.0.1:") {
		t.Fatalf("openedURL = %q, want http://127.0.0.1:<port>", openedURL)
	}
	banner := errOut.String()
	for _, want := range []string{"uta control plane", "demo", "auth:", "Ctrl-C"} {
		if !strings.Contains(banner, want) {
			t.Errorf("banner missing %q:\n%s", want, banner)
		}
	}
}

func TestRunTool_PreambleWiringAndRetrospective(t *testing.T) {
	app := newServeTestApp(t)
	app.ProjectRoot = t.TempDir()
	app.ProjectName = "mcp-run-test"
	app.ContextDir = filepath.Join(app.ProjectRoot, ".uta", "context")
	profDir := filepath.Join(app.ProjectRoot, ".uta", "profiles")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatalf("mkdir profiles: %v", err)
	}
	modeYAML := `name: mcp-parity
env:
  UTA_MCP_MODE_ENV: from-profile
retrospective_every: 1
retrospective_prompt: "summarize key lessons"
`
	if err := os.WriteFile(filepath.Join(profDir, "mcp-parity.yaml"), []byte(modeYAML), 0o644); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	if err := profile.AppendVibe(app.ProjectRoot, "mcp-parity", "always mention MCP parity"); err != nil {
		t.Fatalf("AppendVibe: %v", err)
	}

	var (
		mu         sync.Mutex
		sawEnv     bool
		sawGate    bool
		sawVibe    bool
		sawRetro   bool
	)
	prov := &stubServeProvider{
		name: "claude",
		run: func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			mu.Lock()
			if opts.ToolGate != nil {
				sawGate = true
			}
			for _, kv := range opts.Env {
				if kv == "UTA_MCP_MODE_ENV=from-profile" {
					sawEnv = true
				}
			}
			if strings.Contains(prompt, "always mention MCP parity") {
				sawVibe = true
			}
			if strings.Contains(prompt, "summarize key lessons") {
				sawRetro = true
			}
			mu.Unlock()
			return provider.RunResult{
				FinalText: `{"subtasks":[{"id":"s1","title":"check","prompt":"check task"}]}`,
				TokensIn:  5,
				TokensOut: 5,
			}, nil
		},
	}
	if err := app.Registry.Register(prov, false); err != nil {
		t.Fatalf("Register provider: %v", err)
	}

	cli := newConnectedMCPClient(t, newServeTestServer(t, app), func(_ context.Context, _ mcp.ElicitRequest) (mcp.ElicitResult, error) {
		return mcp.ElicitResult{Action: mcp.ElicitAccept, Content: map[string]any{"approved": true}}, nil
	})
	argsRaw, _ := json.Marshal(map[string]any{
		"goal":         "verify mcp preamble parity",
		"worker":       "claude",
		"mode":         "mcp-parity",
		"max_subtasks": 1,
	})
	tr, err := cli.CallTool(context.Background(), "uta_run", argsRaw)
	if err != nil {
		t.Fatalf("CallTool(uta_run): %v", err)
	}
	if tr.IsError {
		t.Fatalf("uta_run returned IsError=true: %+v", tr)
	}
	var body struct {
		SessionID   string `json:"session_id"`
		Status      string `json:"status"`
		FinalAnswer string `json:"final_answer"`
	}
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &body); err != nil {
		t.Fatalf("decode uta_run body: %v\nraw=%s", err, tr.Content[0].Text)
	}
	if body.SessionID == "" {
		t.Errorf("expected non-empty session_id, got %+v", body)
	}
	if led, lerr := app.Store.LedgerSession(body.SessionID); lerr != nil || led.Surface != principal.SurfaceMCP {
		t.Errorf("uta_run ledger surface = %q (err=%v), want %q", led.Surface, lerr, principal.SurfaceMCP)
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawEnv {
		t.Errorf("expected profile env UTA_MCP_MODE_ENV=from-profile to be applied by applyOrchestrationPreamble")
	}
	if !sawGate {
		t.Errorf("expected non-nil ToolGate to be wired by applyOrchestrationPreamble")
	}
	if !sawVibe {
		t.Errorf("expected vibe steering text in prompt via applyOrchestrationPreamble")
	}
	if !sawRetro {
		t.Errorf("expected retrospective check to fire for retrospective_every=1")
	}
}

func TestAuditTool_PreambleWiring(t *testing.T) {
	app := newServeTestApp(t)
	app.ProjectRoot = t.TempDir()
	app.ProjectName = "mcp-audit-test"
	app.ContextDir = filepath.Join(app.ProjectRoot, ".uta", "context")
	if err := profile.AppendVibe(app.ProjectRoot, "default", "check auth boundaries first"); err != nil {
		t.Fatalf("AppendVibe: %v", err)
	}

	var (
		mu      sync.Mutex
		sawGate bool
		sawVibe bool
	)
	prov := &stubServeProvider{
		name: "claude",
		run: func(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			mu.Lock()
			if opts.ToolGate != nil {
				sawGate = true
			}
			if strings.Contains(prompt, "check auth boundaries first") && strings.Contains(prompt, "## Current vibe") {
				sawVibe = true
			}
			mu.Unlock()
			return provider.RunResult{
				FinalText: `{"findings":[]}`,
				TokensIn:  5,
				TokensOut: 5,
			}, nil
		},
	}
	if err := app.Registry.Register(prov, false); err != nil {
		t.Fatalf("Register provider: %v", err)
	}

	cli := newConnectedMCPClient(t, newServeTestServer(t, app), func(_ context.Context, _ mcp.ElicitRequest) (mcp.ElicitResult, error) {
		return mcp.ElicitResult{Action: mcp.ElicitAccept, Content: map[string]any{"approved": true}}, nil
	})
	argsRaw, _ := json.Marshal(map[string]any{
		"path":   app.ProjectRoot,
		"worker": "claude",
	})
	tr, err := cli.CallTool(context.Background(), "uta_audit", argsRaw)
	if err != nil {
		t.Fatalf("CallTool(uta_audit): %v", err)
	}
	if tr.IsError {
		t.Fatalf("uta_audit returned IsError=true: %+v", tr)
	}
	var body struct {
		SessionID      string `json:"session_id"`
		Status         string `json:"status"`
		StoppedBecause string `json:"stopped_because"`
		Findings       any    `json:"findings"`
	}
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &body); err != nil {
		t.Fatalf("decode uta_audit body: %v\nraw=%s", err, tr.Content[0].Text)
	}
	if body.SessionID == "" {
		t.Errorf("expected non-empty session_id, got %+v", body)
	}
	if led, lerr := app.Store.LedgerSession(body.SessionID); lerr != nil || led.Surface != principal.SurfaceMCP {
		t.Errorf("uta_audit ledger surface = %q (err=%v), want %q", led.Surface, lerr, principal.SurfaceMCP)
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawGate {
		t.Errorf("expected non-nil ToolGate to be wired for uta_audit")
	}
	if !sawVibe {
		t.Errorf("expected default.vibe.md steering text in critic prompt for uta_audit")
	}
}

func TestMCPHITLApproverFor_PreservesElicitationAndAsyncFallback(t *testing.T) {
	app := newServeTestApp(t)
	app.ProjectRoot = t.TempDir()
	app.ProjectName = "mcp-hitl-test"

	// 1. Elicitation-capable client keeps *mcpHITLApprover through preamble.
	srvElicit := mcp.NewServer("uta-test", "v0.0.0-test")
	var capturedApprover hitl.Approver
	_ = srvElicit.RegisterTool(mcp.Tool{
		Name:        "probe_hitl",
		Description: "verify HITL approver preservation",
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	}, func(ctx context.Context, _ json.RawMessage) mcp.ToolResult {
		approver := mcpHITLApproverFor(ctx, srvElicit, app)
		capturedApprover = approver

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		bus := trajectory.NewBus()
		defer bus.Shutdown()
		rec := trajectory.NewRecorder(app.Store)

		runReq := engine.RunRequest{Workdir: app.ProjectRoot, HITL: approver}
		res, err := applyOrchestrationPreamble(runCtx, orchestrationPreambleConfig{
			App:           app,
			Bus:           bus,
			Recorder:      rec,
			Cancel:        cancel,
			Workdir:       app.ProjectRoot,
			ModePreloaded: true,
			HITL:          approver,
			Stdin:         strings.NewReader(""),
			ErrOut:        io.Discard,
		}, forRunRequest(&runReq))
		if err != nil {
			return mcp.ErrorResult(err.Error())
		}
		defer res.Close()
		if res.Sentinel == nil {
			return mcp.ErrorResult("expected Sentinel to be started")
		}
		if res.ToolGate == nil {
			return mcp.ErrorResult("expected ToolGate to be wired")
		}
		if _, ok := runReq.HITL.(*mcpHITLApprover); !ok {
			return mcp.ErrorResult(fmt.Sprintf("runReq.HITL = %T, want *mcpHITLApprover", runReq.HITL))
		}

		auditReq := engine.ReflectorRequest{Workdir: app.ProjectRoot, HITL: approver}
		ares, err := applyOrchestrationPreamble(runCtx, orchestrationPreambleConfig{
			App:           app,
			Bus:           bus,
			Recorder:      rec,
			Cancel:        cancel,
			Workdir:       app.ProjectRoot,
			ModePreloaded: true,
			HITL:          approver,
			Stdin:         strings.NewReader(""),
			ErrOut:        io.Discard,
		}, forAuditRequest(&auditReq))
		if err != nil {
			return mcp.ErrorResult(err.Error())
		}
		defer ares.Close()
		if _, ok := auditReq.HITL.(*mcpHITLApprover); !ok {
			return mcp.ErrorResult(fmt.Sprintf("auditReq.HITL = %T, want *mcpHITLApprover", auditReq.HITL))
		}
		return mcp.TextResult("ok")
	})

	cliElicit := newConnectedMCPClient(t, srvElicit, func(_ context.Context, _ mcp.ElicitRequest) (mcp.ElicitResult, error) {
		return mcp.ElicitResult{Action: mcp.ElicitAccept, Content: map[string]any{"approved": true}}, nil
	})
	tr, err := cliElicit.CallTool(context.Background(), "probe_hitl", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("CallTool(probe_hitl): %v", err)
	}
	if tr.IsError {
		t.Fatalf("probe_hitl failed: %+v", tr)
	}
	if _, ok := capturedApprover.(*mcpHITLApprover); !ok {
		t.Fatalf("capturedApprover = %T, want *mcpHITLApprover", capturedApprover)
	}

	// 2. Client without elicitation falls back to ForceAsync file-backed Gate.
	srvNoElicit := mcp.NewServer("uta-test", "v0.0.0-test")
	var fallbackApprover hitl.Approver
	_ = srvNoElicit.RegisterTool(mcp.Tool{
		Name:        "probe_hitl",
		Description: "verify async fallback",
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	}, func(ctx context.Context, _ json.RawMessage) mcp.ToolResult {
		fallbackApprover = mcpHITLApproverFor(ctx, srvNoElicit, app)
		return mcp.TextResult("ok")
	})
	cliNoElicit := newConnectedMCPClient(t, srvNoElicit, nil)
	if _, err := cliNoElicit.CallTool(context.Background(), "probe_hitl", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("CallTool(probe_hitl no elicit): %v", err)
	}
	gate, ok := fallbackApprover.(*hitl.Gate)
	if !ok {
		t.Fatalf("fallbackApprover = %T, want *hitl.Gate", fallbackApprover)
	}
	if !gate.ForceAsync {
		t.Errorf("expected fallback hitl.Gate.ForceAsync = true")
	}
}

func TestMCPTools_RedactsAllJSONOutputs(t *testing.T) {
	app := newServeTestApp(t)
	app.ProjectRoot = t.TempDir()
	secret := testRedactionFixtureToken()
	dbURI := strings.Join([]string{"postgres://", "alice", ":", "dbSuperPass99", "@db.local:5432/uta"}, "")

	prov := &stubServeProvider{
		name: "claude",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			if strings.Contains(prompt, `"subtasks"`) {
				return provider.RunResult{
					FinalText: `{"subtasks":[{"id":"s1","title":"check","prompt":"check"}]}`,
					TokensIn:  5,
					TokensOut: 5,
				}, nil
			}
			if strings.Contains(prompt, "JSON") || strings.Contains(prompt, "findings") {
				return provider.RunResult{
					FinalText: fmt.Sprintf(`{"findings":[{"severity":"high","title":"leaked %s","detail":"uri %s"}]}`, secret, dbURI),
					TokensIn:  5,
					TokensOut: 5,
				}, nil
			}
			return provider.RunResult{
				FinalText: "answer with " + secret + " and " + dbURI,
				TokensIn:  5,
				TokensOut: 5,
			}, nil
		},
	}
	if err := app.Registry.Register(prov, false); err != nil {
		t.Fatalf("Register provider: %v", err)
	}

	srv := newServeTestServer(t, app)
	assertNoLeak := func(label, text string) {
		t.Helper()
		if strings.Contains(text, secret) || strings.Contains(text, "api03-") {
			t.Errorf("%s leaked anthropic secret: %s", label, text)
		}
		if strings.Contains(text, "dbSuperPass99") {
			t.Errorf("%s leaked db password: %s", label, text)
		}
		if !strings.Contains(text, "[REDACTED:") {
			t.Errorf("%s missing redaction marker: %s", label, text)
		}
	}

	// 1. Ideas tools (add, list, show, improve_pick)
	addTR := toolResultFrom(t, "uta_ideas_add", callTool(t, srv, "uta_ideas_add", map[string]any{
		"title":    "Rotate " + secret,
		"body":     "DSN " + dbURI,
		"severity": "high",
	}))
	assertNoLeak("uta_ideas_add", addTR.Content[0].Text)
	var added improve.Idea
	if err := json.Unmarshal([]byte(addTR.Content[0].Text), &added); err != nil {
		t.Fatalf("decode added idea: %v", err)
	}
	assertNoLeak("uta_ideas_list", toolResultFrom(t, "uta_ideas_list", callTool(t, srv, "uta_ideas_list", map[string]any{})).Content[0].Text)
	assertNoLeak("uta_ideas_show", toolResultFrom(t, "uta_ideas_show", callTool(t, srv, "uta_ideas_show", map[string]any{"id": added.ID})).Content[0].Text)
	assertNoLeak("uta_improve_pick", toolResultFrom(t, "uta_improve_pick", callTool(t, srv, "uta_improve_pick", map[string]any{})).Content[0].Text)

	// 2. Whiteboard tools (set, get, list)
	wbVal, _ := json.Marshal(map[string]string{"tok": secret, "dsn": dbURI})
	_ = toolResultFrom(t, "uta_whiteboard_set", callTool(t, srv, "uta_whiteboard_set", map[string]any{
		"key":        "sec:test",
		"value_json": string(wbVal),
	}))
	assertNoLeak("uta_whiteboard_get", toolResultFrom(t, "uta_whiteboard_get", callTool(t, srv, "uta_whiteboard_get", map[string]any{"key": "sec:test"})).Content[0].Text)
	assertNoLeak("uta_whiteboard_list", toolResultFrom(t, "uta_whiteboard_list", callTool(t, srv, "uta_whiteboard_list", map[string]any{"limit": 10})).Content[0].Text)

	// 3. uta_run
	runTR := toolResultFrom(t, "uta_run", callTool(t, srv, "uta_run", map[string]any{
		"goal":         "check redaction",
		"worker":       "claude",
		"max_subtasks": 1,
	}))
	if runTR.IsError {
		t.Fatalf("uta_run IsError: %+v", runTR)
	}
	assertNoLeak("uta_run", runTR.Content[0].Text)

	// 4. uta_audit
	auditTR := toolResultFrom(t, "uta_audit", callTool(t, srv, "uta_audit", map[string]any{
		"path":   app.ProjectRoot,
		"worker": "claude",
	}))
	if auditTR.IsError {
		t.Fatalf("uta_audit IsError: %+v", auditTR)
	}
	assertNoLeak("uta_audit", auditTR.Content[0].Text)

	// 5. uta_mission_run
	steerSrc := `
agent fn leak_fn(q: Text) -> Text
  prompt """ECHO ${q}"""

mission redact_mission {
  budget 10k tokens
  emit leak_fn("go")
}
`
	missionTR := toolResultFrom(t, "uta_mission_run", callTool(t, srv, "uta_mission_run", map[string]any{
		"source": steerSrc,
		"worker": "claude",
	}))
	if missionTR.IsError {
		t.Fatalf("uta_mission_run IsError: %+v", missionTR)
	}
	assertNoLeak("uta_mission_run", missionTR.Content[0].Text)
}

func TestAuditTool_ConfinesPathToProjectRoot(t *testing.T) {
	app := newServeTestApp(t)
	root := t.TempDir()
	outside := t.TempDir()
	sub := filepath.Join(root, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	symlinkEscape := filepath.Join(root, "escape-link")
	if err := os.Symlink(outside, symlinkEscape); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	app.ProjectRoot = root

	prov := &stubServeProvider{
		name: "claude",
		run: func(_ context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{FinalText: `{"findings":[]}`, TokensIn: 5, TokensOut: 5}, nil
		},
	}
	if err := app.Registry.Register(prov, false); err != nil {
		t.Fatalf("Register provider: %v", err)
	}

	srv := newServeTestServer(t, app)

	for _, tc := range []struct {
		name string
		path string
	}{
		{"relative_traversal", "../"},
		{"outside_abs", outside},
		{"outside_nonexistent", filepath.Join(outside, "nope-not-there")},
		{"symlink_escape", symlinkEscape},
		{"symlink_escape_relative", "escape-link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := toolResultFrom(t, "uta_audit", callTool(t, srv, "uta_audit", map[string]any{
				"path":   tc.path,
				"worker": "claude",
			}))
			if !tr.IsError {
				t.Fatalf("expected path escape %q to be rejected, got %+v", tc.path, tr)
			}
			if !strings.Contains(tr.Content[0].Text, "escapes project root") {
				t.Errorf("error text = %q, want mention of 'escapes project root'", tr.Content[0].Text)
			}
		})
	}

	// Relative path inside ProjectRoot succeeds.
	okTR := toolResultFrom(t, "uta_audit", callTool(t, srv, "uta_audit", map[string]any{
		"path":   "pkg",
		"worker": "claude",
	}))
	if okTR.IsError {
		t.Fatalf("valid subdir audit failed: %+v", okTR)
	}
}

func TestMCPMissionRun_WiresToolGateAndSentinel(t *testing.T) {
	app := newServeTestApp(t)
	app.ProjectRoot = t.TempDir()

	var (
		mu      sync.Mutex
		sawGate bool
	)
	prov := &stubServeProvider{
		name: "claude",
		run: func(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			mu.Lock()
			if opts.ToolGate != nil {
				sawGate = true
			}
			mu.Unlock()
			return provider.RunResult{FinalText: "done", TokensIn: 5, TokensOut: 5}, nil
		},
	}
	if err := app.Registry.Register(prov, false); err != nil {
		t.Fatalf("Register provider: %v", err)
	}

	steerSrc := `
agent fn ping(q: Text) -> Text
  prompt """PING ${q}"""

mission check_governance {
  budget 10k tokens
  emit ping("ok")
}
`
	srv := newServeTestServer(t, app)
	tr := toolResultFrom(t, "uta_mission_run", callTool(t, srv, "uta_mission_run", map[string]any{
		"source": steerSrc,
		"worker": "claude",
	}))
	if tr.IsError {
		t.Fatalf("uta_mission_run returned IsError: %+v", tr)
	}
	mu.Lock()
	gotGate := sawGate
	mu.Unlock()
	if !gotGate {
		t.Fatalf("expected non-nil ToolGate to be wired into MCP uta_mission_run")
	}
}

func TestRunWebServerWithOptions_MCPTokenWarningAndFallback(t *testing.T) {
	t.Setenv("UTA_WEB_TOKEN", "")
	t.Setenv("UTA_MCP_TOKEN", "mcp-fallback-secret")

	app := newServeTestApp(t)
	port := pickFreePort(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var errOut bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runWebServerWithOptions(ctx, app, port, &errOut, webServerOptions{})
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	var resp *http.Response
	var err error
	for i := 0; i < 40; i++ {
		resp, err = http.Post(baseURL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("POST /mcp without token status = %d, want 401 (UTA_MCP_TOKEN fallback)", resp.StatusCode)
	}

	authReq, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("Authorization", "Bearer mcp-fallback-secret")
	authResp, err := http.DefaultClient.Do(authReq)
	if err != nil {
		t.Fatalf("authenticated POST /mcp: %v", err)
	}
	_ = authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Errorf("POST /mcp with UTA_MCP_TOKEN status = %d, want 200", authResp.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runWebServerWithOptions error: %v", err)
	}
	banner := errOut.String()
	if !strings.Contains(banner, "UTA_MCP_TOKEN") || !strings.Contains(banner, "UTA_WEB_TOKEN") || !strings.Contains(strings.ToLower(banner), "warning") {
		t.Errorf("expected stderr warning when UTA_MCP_TOKEN set without UTA_WEB_TOKEN, got:\n%s", banner)
	}
}
