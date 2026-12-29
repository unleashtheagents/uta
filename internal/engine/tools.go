package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/hooks"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// ToolSpec configures one external analysis tool that runs alongside the
// critics during a Reflector iteration. The tool's stdout is parsed by an
// adapter into Findings that join the same FindingsReport.
type ToolSpec struct {
	// ID is the stable identifier of this tool's findings (used as the
	// `critic` field on the resulting Finding entries).
	ID string

	// Cmd is the executable name OR a shell command (when ShellMode is true).
	// For built-in adapters with no explicit Cmd, the registry resolves
	// the default invocation.
	Cmd string

	// Args are passed to Cmd (when ShellMode is false).
	Args []string

	// ShellMode runs Cmd through `sh -c` instead of exec.Command. Useful
	// for piping (e.g. "slither . | tee log.json").
	ShellMode bool

	// Adapter selects the stdout parser. "" = "raw" (no parsing).
	// Built-ins: "slither", "mythril", "forge-test", "aderyn", "raw".
	Adapter string

	// Workdir overrides the default workdir.
	Workdir string

	// Timeout overrides the default per-tool timeout.
	Timeout time.Duration

	// ContinueOnFailure controls whether a non-zero exit from the tool is
	// treated as the tool reporting findings (true, like slither/mythril
	// which exit nonzero when issues are present) or as the tool itself
	// failing (false).
	ContinueOnFailure bool

	// Env supplies per-tool environment variables, layered on top of the
	// parent process environment. Entries here override matching keys from
	// os.Environ(). Use this to pass API keys or scanner config to a single
	// tool without leaking them into every other tool or critic.
	Env map[string]string
}

// ToolResult is what runTool returns.
type ToolResult struct {
	ID       string
	ExitCode int
	Stdout   string
	Stderr   string
	Findings []Finding
	Duration time.Duration
	Err      error // wraps spawn/parse errors. Set to nil if the tool ran AND parsed AND ContinueOnFailure==true OR exit==0.
}

// BuiltinAdapter resolves an adapter by name into a parser function that
// takes raw stdout (and the tool ID for finding attribution) and returns
// findings.
type BuiltinAdapter func(toolID string, stdout, stderr string) ([]Finding, error)

var builtinAdapters = map[string]BuiltinAdapter{
	"raw":        parseRaw,
	"findings":   parseFindingsAdapter,
	"slither":    parseSlither,
	"mythril":    parseMythril,
	"forge-test": parseForgeTest,
	"aderyn":     parseAderyn,
}

// ResolveToolSpec fills defaults for known IDs. If a user passes `--tool slither`
// with no other config, this resolves to the canonical invocation + slither
// adapter. Returns a copy.
func ResolveToolSpec(in ToolSpec) ToolSpec {
	out := in
	if out.ID == "" && out.Cmd != "" {
		// derive an ID from the binary name
		fields := strings.Fields(out.Cmd)
		if len(fields) > 0 {
			out.ID = fields[0]
		}
	}
	switch strings.ToLower(out.ID) {
	case "slither":
		if out.Cmd == "" {
			out.Cmd = "slither"
			out.Args = append([]string{".", "--json", "-"}, out.Args...)
		}
		if out.Adapter == "" {
			out.Adapter = "slither"
		}
		out.ContinueOnFailure = true // slither exits 255 when it finds issues
	case "mythril":
		if out.Cmd == "" {
			out.Cmd = "myth"
			out.Args = append([]string{"analyze", "-o", "json"}, out.Args...)
		}
		if out.Adapter == "" {
			out.Adapter = "mythril"
		}
		out.ContinueOnFailure = true
	case "forge-test", "forge":
		if out.Cmd == "" {
			out.Cmd = "forge"
			out.Args = append([]string{"test", "--json"}, out.Args...)
		}
		if out.Adapter == "" {
			out.Adapter = "forge-test"
		}
		// forge test exits non-zero when tests fail — those are our findings.
		out.ContinueOnFailure = true
	case "aderyn":
		if out.Cmd == "" {
			out.Cmd = "aderyn"
			// `aderyn . --output -` writes the JSON report to stdout instead
			// of the default ./report.json on disk.
			out.Args = append([]string{".", "--output", "-"}, out.Args...)
		}
		if out.Adapter == "" {
			out.Adapter = "aderyn"
		}
		// aderyn exits 0 even when it finds issues; non-zero means the
		// binary itself failed, so we keep ContinueOnFailure false.
	}
	if out.Adapter == "" {
		out.Adapter = "raw"
	}
	if out.Timeout == 0 {
		out.Timeout = 10 * time.Minute
	}
	return out
}

// runTool executes the tool and parses its stdout via the configured
// adapter. Errors are categorized: spawn errors return Err set;
// non-zero exit with ContinueOnFailure=true is NOT an error (tool reported
// findings); parse errors return Err set with the raw output preserved.
func runTool(parent context.Context, spec ToolSpec) ToolResult {
	res := ToolResult{ID: spec.ID}
	if spec.Cmd == "" {
		res.Err = fmt.Errorf("tool %q: cmd is empty", spec.ID)
		return res
	}

	ctx := parent
	var cancel context.CancelFunc
	if spec.Timeout > 0 {
		ctx, cancel = context.WithTimeout(parent, spec.Timeout)
		defer cancel()
	}

	start := time.Now()
	var cmd *exec.Cmd
	if spec.ShellMode {
		shellCmd := spec.Cmd
		if len(spec.Args) > 0 {
			shellCmd = shellCmd + " " + strings.Join(spec.Args, " ")
		}
		cmd = exec.CommandContext(ctx, "sh", "-c", shellCmd)
	} else {
		cmd = exec.CommandContext(ctx, spec.Cmd, spec.Args...)
	}
	if spec.Workdir != "" {
		cmd.Dir = spec.Workdir
	}
	if len(spec.Env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), spec.Env)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := runCommand(cmd)
	res.Stdout = stdout.String()
	res.Stderr = stderr.String()
	res.Duration = time.Since(start)

	if runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			res.ExitCode = ee.ExitCode()
			if !spec.ContinueOnFailure {
				res.Err = fmt.Errorf("tool %q exit %d", spec.ID, res.ExitCode)
				return res
			}
			// fall through to parse — the tool emitted findings via non-zero
		} else {
			// spawn failure: binary not on PATH, etc.
			res.Err = fmt.Errorf("tool %q: %w", spec.ID, runErr)
			return res
		}
	}

	adapter, ok := builtinAdapters[spec.Adapter]
	if !ok {
		adapter = builtinAdapters["raw"]
	}
	findings, perr := adapter(spec.ID, res.Stdout, res.Stderr)
	if perr != nil {
		res.Err = fmt.Errorf("tool %q parse: %w", spec.ID, perr)
		return res
	}
	res.Findings = findings
	return res
}

// RunToolWithHooks runs an external ToolSpec through the universal lifecycle
// hooks manager when mgr != nil, firing EventPreToolUse (honoring deny and
// input overwrite), EventPostToolUse (honoring overwriteResult), and
// EventPostToolUseFailure on error. When mgr == nil, delegates directly to runTool.
func RunToolWithHooks(ctx context.Context, mgr *hooks.Manager, sessionID, subtaskID string, spec ToolSpec) ToolResult {
	if mgr == nil {
		return runTool(ctx, spec)
	}
	inBytes, _ := json.Marshal(map[string]any{
		"cmd":        spec.Cmd,
		"args":       spec.Args,
		"workdir":    spec.Workdir,
		"shell_mode": spec.ShellMode,
	})
	pre := mgr.Fire(ctx, hooks.EventPreToolUse, hooks.HookPayload{
		Event:     hooks.EventPreToolUse,
		SessionID: sessionID,
		SubtaskID: subtaskID,
		Workdir:   spec.Workdir,
		Tool:      spec.ID,
		Input:     json.RawMessage(inBytes),
	})
	if pre.Decision == hooks.DecisionDeny {
		reason := strings.TrimSpace(pre.Reason)
		if reason == "" {
			reason = "denied by PreToolUse hook"
		}
		return ToolResult{
			ID:  spec.ID,
			Err: fmt.Errorf("tool %q denied by hook: %s", spec.ID, reason),
		}
	}
	if len(pre.Overwrite) > 0 {
		var ov struct {
			Cmd       *string           `json:"cmd"`
			Args      []string          `json:"args"`
			Workdir   *string           `json:"workdir"`
			ShellMode *bool             `json:"shell_mode"`
			Env       map[string]string `json:"env"`
		}
		if err := json.Unmarshal(pre.Overwrite, &ov); err == nil {
			if ov.Cmd != nil && strings.TrimSpace(*ov.Cmd) != "" {
				spec.Cmd = *ov.Cmd
			}
			if ov.Args != nil {
				spec.Args = append([]string(nil), ov.Args...)
			}
			if ov.Workdir != nil {
				spec.Workdir = *ov.Workdir
			}
			if ov.ShellMode != nil {
				spec.ShellMode = *ov.ShellMode
			}
			if len(ov.Env) > 0 {
				if spec.Env == nil {
					spec.Env = make(map[string]string, len(ov.Env))
				}
				for k, v := range ov.Env {
					spec.Env[k] = v
				}
			}
		}
	}

	res := runTool(ctx, spec)
	if res.Err != nil {
		postFail := mgr.Fire(ctx, hooks.EventPostToolUseFailure, hooks.HookPayload{
			Event:     hooks.EventPostToolUseFailure,
			SessionID: sessionID,
			SubtaskID: subtaskID,
			Workdir:   spec.Workdir,
			Tool:      spec.ID,
			Input:     json.RawMessage(inBytes),
			Result:    res.Stdout,
			Error:     res.Err.Error(),
			IsError:   true,
		})
		if postFail.HasOverwriteResult {
			res.Stderr = postFail.OverwriteResult
		}
		return res
	}
	post := mgr.Fire(ctx, hooks.EventPostToolUse, hooks.HookPayload{
		Event:     hooks.EventPostToolUse,
		SessionID: sessionID,
		SubtaskID: subtaskID,
		Workdir:   spec.Workdir,
		Tool:      spec.ID,
		Input:     json.RawMessage(inBytes),
		Result:    res.Stdout,
		IsError:   false,
	})
	if post.HasOverwriteResult {
		res.Stdout = post.OverwriteResult
	}
	return res
}

// HookedToolGate wraps an optional provider.ToolGate with universal runtime
// lifecycle hooks (EventPreToolUse, EventPostToolUse, EventPostToolUseFailure)
// and stamps session/subtask/isolation metadata onto every request.
type HookedToolGate struct {
	inner     provider.ToolGate
	hooks     *hooks.Manager
	sessionID string
	subtaskID string
	workdir   string
	isolated  bool
}

// WrapToolGateWithHooks wraps inner with session/subtask stamping and universal
// lifecycle hooks. Returns nil when both inner and mgr are nil.
func WrapToolGateWithHooks(inner provider.ToolGate, mgr *hooks.Manager, sessionID, subtaskID, workdir string, isolated bool) provider.ToolGate {
	if inner == nil && mgr == nil {
		return nil
	}
	if mgr == nil {
		return scopeToolGate(inner, sessionID, subtaskID, isolated)
	}
	return &HookedToolGate{
		inner:     inner,
		hooks:     mgr,
		sessionID: sessionID,
		subtaskID: subtaskID,
		workdir:   workdir,
		isolated:  isolated,
	}
}

func (g *HookedToolGate) stamp(req provider.ToolRequest) provider.ToolRequest {
	if req.SessionID == "" {
		req.SessionID = g.sessionID
	}
	if req.SubtaskID == "" {
		req.SubtaskID = g.subtaskID
	}
	if req.Workdir == "" {
		req.Workdir = g.workdir
	}
	if g.isolated {
		req.Isolated = true
	}
	return req
}

func rawHookToolInput(arguments string) json.RawMessage {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return json.RawMessage("{}")
	}
	if json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	b, err := json.Marshal(map[string]string{"raw": trimmed})
	if err != nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(b)
}

// CheckRequest runs EventPreToolUse hooks (honoring deny and overwrite) and
// delegates to the wrapped ToolGate, returning the potentially overwritten
// ToolRequest alongside the ToolDecision.
func (g *HookedToolGate) CheckRequest(ctx context.Context, req provider.ToolRequest) (provider.ToolRequest, provider.ToolDecision, error) {
	req = g.stamp(req)
	if g.hooks != nil {
		res := g.hooks.Fire(ctx, hooks.EventPreToolUse, hooks.HookPayload{
			Event:     hooks.EventPreToolUse,
			SessionID: req.SessionID,
			SubtaskID: req.SubtaskID,
			Workdir:   req.Workdir,
			Tool:      req.Tool,
			Input:     rawHookToolInput(req.Arguments),
		})
		if res.Decision == hooks.DecisionDeny {
			reason := strings.TrimSpace(res.Reason)
			if reason == "" {
				reason = "denied by PreToolUse hook"
			}
			return req, provider.ToolDecision{Allow: false, Reason: reason, Source: "hook"}, nil
		}
		if len(res.Overwrite) > 0 {
			req.Arguments = string(res.Overwrite)
		}
	}
	if g.inner != nil {
		dec, err := g.inner.Check(ctx, req)
		return req, dec, err
	}
	return req, provider.ToolDecision{Allow: true, Reason: "allowed by hooks", Source: "hook"}, nil
}

// Check implements provider.ToolGate.
func (g *HookedToolGate) Check(ctx context.Context, req provider.ToolRequest) (provider.ToolDecision, error) {
	_, dec, err := g.CheckRequest(ctx, req)
	return dec, err
}

// ApplyAfter runs the wrapped ToolGate.After plus EventPostToolUse (when !isErr)
// or EventPostToolUseFailure (when isErr), honoring overwriteResult.
func (g *HookedToolGate) ApplyAfter(ctx context.Context, req provider.ToolRequest, output string, isErr bool) (finalOutput string, overwritten bool, extra string) {
	req = g.stamp(req)
	finalOutput = output
	if g.inner != nil {
		extra = g.inner.After(ctx, req, output, isErr)
	}
	if g.hooks != nil {
		ev := hooks.EventPostToolUse
		errText := ""
		if isErr {
			ev = hooks.EventPostToolUseFailure
			errText = output
		}
		res := g.hooks.Fire(ctx, ev, hooks.HookPayload{
			Event:     ev,
			SessionID: req.SessionID,
			SubtaskID: req.SubtaskID,
			Workdir:   req.Workdir,
			Tool:      req.Tool,
			Input:     rawHookToolInput(req.Arguments),
			Result:    output,
			Error:     errText,
			IsError:   isErr,
		})
		if res.HasOverwriteResult {
			return res.OverwriteResult, true, extra
		}
		if res.Decision == hooks.DecisionDeny && strings.TrimSpace(res.Reason) != "" {
			if strings.TrimSpace(extra) != "" {
				extra += "\n"
			}
			extra += "[hook feedback] " + strings.TrimSpace(res.Reason)
		}
	}
	return finalOutput, false, extra
}

// After implements provider.ToolGate. When a PostToolUse / PostToolUseFailure
// hook supplies overwriteResult, that value is returned so callers observe it.
func (g *HookedToolGate) After(ctx context.Context, req provider.ToolRequest, output string, isErr bool) string {
	finalOut, overwritten, extra := g.ApplyAfter(ctx, req, output, isErr)
	if overwritten {
		return finalOut
	}
	return extra
}

// ---------- adapters ----------

func parseRaw(toolID, stdout, stderr string) ([]Finding, error) {
	// No findings extracted, but record nothing-is-error.
	return nil, nil
}

// parseFindingsAdapter delegates to the same permissive ParseFindings used
// for critic outputs. Used as the default for ad-hoc shell tools that emit
// JSON; failed parses degrade to empty findings rather than erroring (the
// tool may legitimately have nothing to say).
func parseFindingsAdapter(toolID, stdout, _ string) ([]Finding, error) {
	findings, err := ParseFindings(stdout)
	if err != nil {
		return nil, nil
	}
	for i := range findings {
		if findings[i].ID == "" {
			findings[i].ID = fmt.Sprintf("%s-%d", toolID, i)
		}
	}
	return findings, nil
}

// parseMythril decodes mythril's --o json output. Two known schemas exist
// across versions; we handle the common ones permissively.
//
//	{"issues":[{"swc-id":"...","severity":"...","title":"...","description":"...","filename":"...","lineno":N}]}
//	{"messages":[...],"issues":[...]} (newer)
func parseMythril(toolID, stdout, _ string) ([]Finding, error) {
	payload := extractJSONObject(stdout)
	if payload == "" {
		return nil, nil
	}
	var raw struct {
		Issues []struct {
			SWC         string `json:"swc-id"`
			Severity    string `json:"severity"`
			Title       string `json:"title"`
			Description string `json:"description"`
			Filename    string `json:"filename"`
			Lineno      int    `json:"lineno"`
			SourceMap   string `json:"sourceMap"`
		} `json:"issues"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil, fmt.Errorf("mythril json: %w", err)
	}
	out := make([]Finding, 0, len(raw.Issues))
	for i, is := range raw.Issues {
		id := is.SWC
		if id == "" {
			id = fmt.Sprintf("mythril-%d", i)
		}
		out = append(out, Finding{
			ID:       id,
			Severity: NormalizeSeverity(is.Severity),
			Title:    is.Title,
			Body:     strings.TrimSpace(is.Description),
			File:     is.Filename,
			Line:     is.Lineno,
		})
	}
	return out, nil
}

// parseForgeTest decodes `forge test --json` output. Each test contract is a
// top-level key whose value contains `test_results`. We treat each FAILED
// test as a HIGH finding (a failing test is by definition an exploitable
// invariant violation).
func parseForgeTest(toolID, stdout, _ string) ([]Finding, error) {
	stdout = strings.TrimSpace(stdout)
	if stdout == "" {
		return nil, nil
	}
	// forge test --json emits a top-level map: contract_path -> {test_results: {name: {status, reason, ...}}}
	var root map[string]struct {
		TestResults map[string]struct {
			Status string `json:"status"`
			Reason string `json:"reason"`
		} `json:"test_results"`
	}
	if err := json.Unmarshal([]byte(stdout), &root); err != nil {
		return nil, fmt.Errorf("forge-test json: %w", err)
	}
	var out []Finding
	idx := 0
	for contract, tr := range root {
		for name, r := range tr.TestResults {
			if strings.EqualFold(r.Status, "success") {
				continue
			}
			idx++
			body := r.Reason
			if body == "" {
				body = "test failed: status=" + r.Status
			}
			base := filepath.Base(contract)
			out = append(out, Finding{
				ID:       fmt.Sprintf("forge-%d", idx),
				Severity: SevHigh, // a failing invariant test is HIGH
				Title:    fmt.Sprintf("forge: %s::%s failed", base, name),
				Body:     body,
				File:     base,
			})
		}
	}
	return out, nil
}

// KnownBuiltinTools lists adapters baked into the binary, for `uta doctor`.
func KnownBuiltinTools() []string {
	return []string{"slither", "mythril", "forge-test", "aderyn"}
}

// ---------- inter-agent whiteboard tools ----------

// Canonical tool identifiers for the inter-agent whiteboard. Shared across
// MCP servers, native agent loops, and trajectory event observers so policy
// gates and callers agree on exact names and argument schemas.
const (
	WhiteboardToolSet  = "uta_whiteboard_set"
	WhiteboardToolGet  = "uta_whiteboard_get"
	WhiteboardToolList = "uta_whiteboard_list"
)

// WhiteboardToolDef describes one worker-callable inter-agent whiteboard tool
// (name, human description, and JSON Schema for its arguments). Keeping the
// canonical specs in internal/engine makes them reusable from MCP servers,
// OpenAI-compatible agent loops, and library callers without depending on cli.
type WhiteboardToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// WhiteboardEntryView is the JSON-serializable wire representation returned by
// uta_whiteboard_get and uta_whiteboard_list.
type WhiteboardEntryView struct {
	ID            int64  `json:"id"`
	Key           string `json:"key"`
	ValueJSON     string `json:"value_json"`
	AuthorMode    string `json:"author_mode"`
	AuthorSession string `json:"author_session"`
	Ts            string `json:"ts"`
}

// WhiteboardToolSpecs returns the canonical definitions for uta_whiteboard_set,
// uta_whiteboard_get, and uta_whiteboard_list.
func WhiteboardToolSpecs() []WhiteboardToolDef {
	return []WhiteboardToolDef{
		{
			Name:        WhiteboardToolSet,
			Description: "Post a note to the inter-agent whiteboard. The next mode's planner sees the latest note for each key in its prompt context, so this is the channel for leaving handoff hints, blockers, or shared flags. value_json must be valid JSON; key is free-form.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string","minLength":1},"value_json":{"type":"string","minLength":1,"description":"Raw JSON text — object, array, string literal, number, etc."},"author_mode":{"type":"string","description":"Mode name on whose behalf the note is posted (e.g. \"ops\", \"dev\"). Optional."},"author_session":{"type":"string","description":"Optional session id for traceability."}},"required":["key","value_json"],"additionalProperties":false}`),
		},
		{
			Name:        WhiteboardToolGet,
			Description: "Read the latest note for one key on the inter-agent whiteboard. Returns null when no entry exists for the key yet.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string","minLength":1}},"required":["key"],"additionalProperties":false}`),
		},
		{
			Name:        WhiteboardToolList,
			Description: "List the latest note per distinct key on the inter-agent whiteboard, newest-first. Use limit to cap the response.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":500}},"additionalProperties":false}`),
		},
	}
}

// IsWhiteboardTool reports whether name matches one of the inter-agent
// whiteboard tool identifiers (either bare or MCP-namespaced as
// mcp__<server>__uta_whiteboard_*).
func IsWhiteboardTool(name string) bool {
	base := normalizeWhiteboardToolName(name)
	switch base {
	case WhiteboardToolSet, WhiteboardToolGet, WhiteboardToolList:
		return true
	default:
		return false
	}
}

func normalizeWhiteboardToolName(name string) string {
	name = strings.TrimSpace(name)
	if strings.HasPrefix(name, "mcp__") {
		if idx := strings.LastIndex(name, "__"); idx > len("mcp__") {
			return name[idx+2:]
		}
	}
	return name
}

// DispatchWhiteboardTool executes one of the uta_whiteboard_{set,get,list}
// tools against wb using JSON-encoded arguments and returns a formatted JSON
// text payload suitable for tool results across MCP and native agent loops.
func DispatchWhiteboardTool(wb *whiteboard.Store, name string, rawArgs json.RawMessage) (string, error) {
	if wb == nil || wb.DB == nil {
		return "", errors.New("whiteboard: store is not configured")
	}
	switch normalizeWhiteboardToolName(name) {
	case WhiteboardToolSet:
		var args struct {
			Key           string `json:"key"`
			ValueJSON     string `json:"value_json"`
			AuthorMode    string `json:"author_mode"`
			AuthorSession string `json:"author_session"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("whiteboard set args: %w", err)
		}
		id, err := wb.Set(whiteboard.Entry{
			Key:           args.Key,
			ValueJSON:     args.ValueJSON,
			AuthorMode:    args.AuthorMode,
			AuthorSession: args.AuthorSession,
		})
		if err != nil {
			return "", err
		}
		b, err := json.MarshalIndent(map[string]any{
			"id":          id,
			"key":         args.Key,
			"author_mode": args.AuthorMode,
		}, "", "  ")
		if err != nil {
			return "", err
		}
		return string(b), nil

	case WhiteboardToolGet:
		var args struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("whiteboard get args: %w", err)
		}
		entry, found, err := wb.Get(args.Key)
		if err != nil {
			return "", err
		}
		if !found {
			return "null", nil
		}
		b, err := json.MarshalIndent(whiteboardEntryView(entry), "", "  ")
		if err != nil {
			return "", err
		}
		return string(b), nil

	case WhiteboardToolList:
		var args struct {
			Limit int `json:"limit"`
		}
		if len(bytes.TrimSpace(rawArgs)) > 0 {
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return "", fmt.Errorf("whiteboard list args: %w", err)
			}
		}
		entries, err := wb.List(args.Limit)
		if err != nil {
			return "", err
		}
		out := make([]WhiteboardEntryView, 0, len(entries))
		for _, e := range entries {
			out = append(out, whiteboardEntryView(e))
		}
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return "", err
		}
		return string(b), nil

	default:
		return "", fmt.Errorf("unknown whiteboard tool %q", name)
	}
}

func whiteboardEntryView(e whiteboard.Entry) WhiteboardEntryView {
	return WhiteboardEntryView{
		ID:            e.ID,
		Key:           e.Key,
		ValueJSON:     e.ValueJSON,
		AuthorMode:    e.AuthorMode,
		AuthorSession: e.AuthorSession,
		Ts:            e.Ts.UTC().Format(time.RFC3339Nano),
	}
}

// mergeEnv layers overrides on top of a base "K=V" slice. Keys in overrides
// replace matching entries from base; the remaining base entries are kept in
// their original order. Overrides are appended in sorted key order so the
// result is deterministic across runs.
func mergeEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			out = append(out, kv)
			continue
		}
		if _, replace := overrides[kv[:eq]]; replace {
			continue
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}
