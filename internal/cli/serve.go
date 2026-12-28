package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/acp"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/sentinel"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/version"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func newServeCmd() *cobra.Command {
	var (
		mcpMode     bool
		mcpHTTPMode bool
		acpMode     bool
		webMode     bool
		openBrowser bool
		seedDemo    bool
		port        int
		printConfig string
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "expose uta as a server (MCP stdio/HTTP, ACP IDE Director, or SSE Web Mission Control)",
		Long: `uta serve --mcp speaks JSON-RPC 2.0 over stdin/stdout per the Model
Context Protocol spec. Pass --mcp-http to expose Streamable HTTP MCP on /mcp.

uta serve --acp speaks the Agent Client Protocol (ACP) over stdin/stdout so
Zed, JetBrains, Neovim, and VS Code can drive uta natively as a multi-agent
AI Director with live DAG plans, tool call updates, and streaming answers.

uta serve --web launches the real-time SSE Web Mission Control dashboard at
http://127.0.0.1:8080 (plus Streamable HTTP MCP at /mcp and an A2A Agent Card
at /.well-known/agent-card.json). Add --open to open your browser or --demo
to seed a zero-key sample trajectory if the ledger is empty.

For client setup, run "uta serve --print-mcp-config <client>" where
<client> is one of: claude-code, cursor, zed, generic.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if printConfig != "" {
				return runPrintMCPConfig(cmd, printConfig)
			}
			if webMode || mcpHTTPMode {
				app, err := newApp(cmd.Context())
				if err != nil {
					return err
				}
				defer app.Close()
				if webMode {
					app.Store.SetSurface(principal.SurfaceWeb)
				} else {
					app.Store.SetSurface(principal.SurfaceMCP)
				}
				if seedDemo {
					if rows, err := app.Store.ListSessions(1, 0, ""); err == nil && len(rows) == 0 {
						sid := seedDemoTrajectory(app)
						fmt.Fprintf(cmd.ErrOrStderr(), "[uta web] seeded zero-key demo trajectory %s\n", shortID(sid))
					}
				}
				ctx, cancel := signalContext(cmd.Context())
				defer cancel()
				return runWebServerWithOptions(ctx, app, webServerOptions{
					Port:        port,
					OpenBrowser: openBrowser,
					MCPOnly:     mcpHTTPMode && !webMode,
				}, cmd.ErrOrStderr())
			}
			if acpMode {
				app, err := newApp(cmd.Context())
				if err != nil {
					return err
				}
				defer app.Close()
				app.Store.SetSurface(principal.SurfaceACP)
				ctx, cancel := signalContext(cmd.Context())
				defer cancel()
				return runACPServer(ctx, app, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
			}
			if !mcpMode {
				return errors.New("pass --mcp, --mcp-http, --acp, or --web to serve (or --print-mcp-config <client>)")
			}
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()
			app.Store.SetSurface(principal.SurfaceMCP)

			ver, _, _ := version.Resolved()
			server := mcp.NewServer("uta", ver)
			registerMCPTools(server, app)

			fmt.Fprintf(cmd.ErrOrStderr(), "uta MCP server ready · proto=%s · tools=%d · project=%s\n",
				mcp.ProtocolVersion, server.ToolCount(), mcpProjectLabel(app))

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()
			return server.Serve(ctx, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&mcpMode, "mcp", false, "speak MCP (JSON-RPC 2.0) on stdin/stdout")
	cmd.Flags().BoolVar(&mcpHTTPMode, "mcp-http", false, "expose Streamable HTTP MCP on http://127.0.0.1:<port>/mcp")
	cmd.Flags().BoolVar(&acpMode, "acp", false, "speak Agent Client Protocol (ACP JSON-RPC 2.0) on stdin/stdout for Zed, JetBrains, Neovim & VS Code")
	cmd.Flags().BoolVar(&webMode, "web", false, "launch the interactive SSE Web Mission Control HTTP server")
	cmd.Flags().BoolVar(&openBrowser, "open", false, "automatically open Web Mission Control in the default browser")
	cmd.Flags().BoolVar(&seedDemo, "demo", false, "seed a zero-key hash-chained demo session if no sessions exist yet")
	cmd.Flags().IntVar(&port, "port", 8080, "HTTP server port for --web or --mcp-http mode")
	cmd.Flags().StringVar(&printConfig, "print-mcp-config", "", "print a client config snippet (claude-code|cursor|zed|generic) and exit")
	return cmd
}

// runPrintMCPConfig writes a ready-to-paste MCP client configuration to
// stdout. The shape is identical to the files under examples/mcp/ so a
// user can `uta serve --print-mcp-config claude-code > .mcp.json` and be
// done. Returns a clear error on unknown clients.
func runPrintMCPConfig(cmd *cobra.Command, client string) error {
	snippet, ok := mcpConfigSnippet(client)
	if !ok {
		return fmt.Errorf("unknown MCP/ACP client %q (want one of: claude-code, cursor, zed, generic)", client)
	}
	fmt.Fprintln(cmd.OutOrStdout(), snippet)
	return nil
}

// mcpConfigSnippet returns the JSON body matching examples/mcp/<client>.mcp.json.
// Kept inline (rather than embedded) so the binary stays self-contained and
// the examples directory is the canonical, human-editable reference.
func mcpConfigSnippet(client string) (string, bool) {
	switch client {
	case "claude-code", "claude":
		return `{
  "mcpServers": {
    "uta": {
      "command": "uta",
      "args": ["serve", "--mcp"]
    }
  }
}`, true
	case "cursor":
		return `{
  "mcpServers": {
    "uta": {
      "command": "uta",
      "args": ["serve", "--mcp"]
    }
  }
}`, true
	case "zed", "acp":
		return `{
  "agent_servers": {
    "uta": {
      "command": "uta",
      "args": ["serve", "--acp"]
    }
  }
}`, true
	case "generic":
		return `{
  "name": "uta",
  "transport": {
    "type": "stdio",
    "command": "uta",
    "args": ["serve", "--mcp"]
  }
}`, true
	}
	return "", false
}

func mcpProjectLabel(app *App) string {
	if app.InProject() {
		return app.ProjectName + " (" + app.ProjectRoot + ")"
	}
	return "(global home)"
}

// ----- tool registration -----

func registerMCPTools(s *mcp.Server, app *App) {
	mustRegister := func(t mcp.Tool, h mcp.Handler) {
		if err := s.RegisterTool(t, h); err != nil {
			fmt.Fprintln(os.Stderr, "warn: register tool", t.Name, err)
		}
	}

	mustRegister(mcp.Tool{
		Name:        "uta_providers_list",
		Description: "List detected agent providers (claude, gemini, declarative YAML descriptors) with their capabilities and versions.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}, func(ctx context.Context, _ json.RawMessage) mcp.ToolResult {
		dets := app.Registry.DetectAll(ctx)
		out := []map[string]any{}
		for _, name := range app.Registry.Names() {
			d := dets[name]
			caps := make([]string, 0, len(d.Capabilities))
			for _, c := range d.Capabilities {
				caps = append(caps, string(c))
			}
			row := map[string]any{
				"name":         name,
				"available":    d.Available,
				"version":      d.Version,
				"binary_path":  d.BinaryPath,
				"capabilities": caps,
				"notes":        d.Notes,
			}
			if d.Err != nil {
				row["error"] = d.Err.Error()
			}
			out = append(out, row)
		}
		return mcp.TextResult(jsonDump(out))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_ideas_list",
		Description: "List ideas on the per-project improvement backlog. Returns severity-sorted entries.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"status":{"type":"string","enum":["proposed","accepted","in_progress","done","failed","rejected"]},
				"severity":{"type":"string","enum":["high","medium","low","info"]},
				"limit":{"type":"integer","minimum":1,"maximum":500}
			},
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Status   string `json:"status"`
			Severity string `json:"severity"`
			Limit    int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		board := improve.NewBoard(app.Store)
		ideas, err := board.List(improve.ListOptions{
			Status: p.Status, Severity: p.Severity, Limit: p.Limit,
		})
		if err != nil {
			return mcp.ErrorResult("list ideas: " + err.Error())
		}
		return mcp.TextResult(jsonDump(ideas))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_ideas_add",
		Description: "Manually add an idea to the project backlog. Title is required; severity defaults to medium.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"title":{"type":"string","minLength":1},
				"body":{"type":"string"},
				"severity":{"type":"string","enum":["high","medium","low","info"]},
				"tags":{"type":"array","items":{"type":"string"}}
			},
			"required":["title"],
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Title    string   `json:"title"`
			Body     string   `json:"body"`
			Severity string   `json:"severity"`
			Tags     []string `json:"tags"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		if strings.TrimSpace(p.Title) == "" {
			return mcp.ArgError("title is required")
		}
		idea := &improve.Idea{
			Title: p.Title, Body: p.Body, Severity: p.Severity,
			Source: "mcp", Tags: p.Tags,
		}
		board := improve.NewBoard(app.Store)
		if err := board.Insert(idea); err != nil {
			return mcp.ErrorResult("insert: " + err.Error())
		}
		return mcp.TextResult(jsonDump(idea))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_ideas_show",
		Description: "Fetch one idea by id.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{"id":{"type":"string"}},
			"required":["id"],
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		board := improve.NewBoard(app.Store)
		idea, err := board.Get(p.ID)
		if err != nil {
			return mcp.ErrorResult("get: " + err.Error())
		}
		return mcp.TextResult(jsonDump(idea))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_sessions_list",
		Description: "List recent orchestration sessions (project-scoped if launched inside a project, else global).",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"limit":{"type":"integer","minimum":1,"maximum":500},
				"offset":{"type":"integer","minimum":0},
				"status":{"type":"string"}
			},
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Limit  int    `json:"limit"`
			Offset int    `json:"offset"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		if p.Limit <= 0 {
			p.Limit = 50
		}
		sessions, err := app.Store.ListSessions(p.Limit, p.Offset, p.Status)
		if err != nil {
			return mcp.ErrorResult("list: " + err.Error())
		}
		// Goals are operator-typed and occasionally contain pasted
		// credentials; scrub like the trajectory path does.
		return mcp.TextResult(redactedJSONDump(sessions))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_trajectory_get",
		Description: "Return every recorded event for one session, in order.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"session_id":{"type":"string"},
				"limit":{"type":"integer","minimum":1,"maximum":10000},
				"offset":{"type":"integer","minimum":0}
			},
			"required":["session_id"],
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			SessionID string `json:"session_id"`
			Limit     int    `json:"limit"`
			Offset    int    `json:"offset"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		// Accept the short ids uta_sessions_list output displays.
		sid, rerr := app.Store.ResolveSessionID(p.SessionID)
		if rerr != nil {
			return mcp.ErrorResult(rerr.Error())
		}
		events, err := app.Store.ListEvents(sid, p.Limit, p.Offset)
		if err != nil {
			return mcp.ErrorResult("events: " + err.Error())
		}
		// Trajectory payloads carry raw provider output — scrub
		// secret-shaped strings before handing them to an MCP client.
		// The client is another agent, possibly forwarding to a remote
		// model; the same posture as `uta exportdb` applies.
		return mcp.TextResult(redactedJSONDump(events))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_audit",
		Description: "Run a Reflector audit on a directory. Audit-only (no auto-fix) for safety from an MCP client. Returns the FindingsReport JSON.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"path":{"type":"string","description":"directory to audit"},
				"critics":{"type":"array","items":{"type":"string"},"description":"persona ids; defaults to trail-of-bits + openzeppelin-style"},
				"worker":{"type":"string","description":"provider running the critics; defaults to first detected"},
				"timeout":{"type":"string","description":"per-critic timeout (Go duration, e.g. 10m)"}
			},
			"required":["path"],
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Path    string   `json:"path"`
			Critics []string `json:"critics"`
			Worker  string   `json:"worker"`
			Timeout string   `json:"timeout"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		if strings.TrimSpace(p.Path) == "" {
			return mcp.ArgError("path is required")
		}
		selected, err := resolveCritics(app, p.Critics)
		if err != nil {
			return mcp.ErrorResult(err.Error())
		}
		worker := p.Worker
		if worker == "" {
			dets := app.Registry.DetectAll(ctx)
			avail := availableProviders(app.Registry.Names(), dets)
			if len(avail) == 0 {
				return mcp.ErrorResult("no provider on PATH")
			}
			worker = defaultWorker(avail)
		}
		t, _ := time.ParseDuration(p.Timeout)
		if t == 0 {
			t = 10 * time.Minute
		}
		bus := trajectory.NewBus()
		recorder := trajectory.NewRecorder(app.Store)
		sup := engine.New(engine.Deps{
			Store: app.Store, Blobs: app.Blobs, Recorder: recorder,
			Bus: bus, Registry: app.Registry, Usage: app.Usage,
			Memory:     memory.NewFromEnv(app.Store.DB),
			Whiteboard: whiteboard.New(app.Store.DB),
		})
		req := engine.ReflectorRequest{
			Goal:          "MCP-triggered audit of " + p.Path,
			InputSummary:  "the codebase rooted at " + p.Path,
			Critics:       selected,
			MaxIterations: 1,
			DefaultWorker: worker,
			CriticTimeout: t,
			RunTimeout:    t + 5*time.Minute,
			Workdir:       p.Path,
			ContextDir:    app.ContextDir,
		}
		result, err := sup.RunReflector(ctx, req)
		bus.Shutdown()
		if err != nil {
			return mcp.ErrorResult("audit: " + err.Error())
		}
		out := map[string]any{
			"session_id":      result.SessionID,
			"status":          result.Status,
			"stopped_because": result.StoppedBecause,
			"findings":        result.FinalFindings,
		}
		return mcp.TextResult(jsonDump(out))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_run",
		Description: "Run an ad-hoc goal through the supervisor (fan-out strategy by default). One round trip, one final answer.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"goal":{"type":"string","minLength":1},
				"worker":{"type":"string"},
				"max_subtasks":{"type":"integer","minimum":1,"maximum":12},
				"timeout":{"type":"string"}
			},
			"required":["goal"],
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Goal        string `json:"goal"`
			Worker      string `json:"worker"`
			MaxSubtasks int    `json:"max_subtasks"`
			Timeout     string `json:"timeout"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		if strings.TrimSpace(p.Goal) == "" {
			return mcp.ArgError("goal is required")
		}
		worker := p.Worker
		if worker == "" {
			dets := app.Registry.DetectAll(ctx)
			avail := availableProviders(app.Registry.Names(), dets)
			if len(avail) == 0 {
				return mcp.ErrorResult("no provider on PATH")
			}
			worker = defaultWorker(avail)
		}
		timeout, _ := time.ParseDuration(p.Timeout)
		if timeout == 0 {
			timeout = 10 * time.Minute
		}
		if p.MaxSubtasks == 0 {
			p.MaxSubtasks = 4
		}
		bus := trajectory.NewBus()
		recorder := trajectory.NewRecorder(app.Store)
		runCtx, runCancel := context.WithCancel(ctx)
		defer runCancel()
		sent := sentinel.NewSentinel(sentinel.Config{
			BudgetWallClock: timeout + 5*time.Minute,
			PublishOnBus:    bus,
			Recorder:        recorder,
			Cancel:          runCancel,
		})
		go sent.Watch(runCtx, bus)
		toolGate, tgErr := newToolGate(app, app.ProjectRoot, nil, strings.NewReader(""), io.Discard)
		if tgErr != nil {
			return mcp.ErrorResult("permissions policy error: " + tgErr.Error())
		}
		sup := engine.New(engine.Deps{
			Store: app.Store, Blobs: app.Blobs, Recorder: recorder,
			Bus: bus, Registry: app.Registry, Usage: app.Usage,
			Memory:     memory.NewFromEnv(app.Store.DB),
			Whiteboard: whiteboard.New(app.Store.DB),
		})
		res, err := sup.Run(runCtx, engine.RunRequest{
			Goal:           p.Goal,
			WorkerName:     worker,
			MaxParallel:    p.MaxSubtasks,
			MaxSubtasks:    p.MaxSubtasks,
			SubtaskTimeout: timeout,
			RunTimeout:     timeout + 5*time.Minute,
			Workdir:        app.ProjectRoot,
			ToolGate:       toolGate,
			HITL:           &hitl.Gate{StateDir: app.StateDir, ForceAsync: true, Stderr: io.Discard},
		})
		bus.Shutdown()
		if err != nil {
			return mcp.ErrorResult("run: " + err.Error())
		}
		return mcp.TextResult(jsonDump(map[string]any{
			"session_id":   res.SessionID,
			"status":       res.Status,
			"final_answer": res.FinalAnswer,
		}))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_mission_check",
		Description: "Parse and static-check a steer program (the agent programming language, docs/steer.md) without running it or spending tokens. Returns diagnostics with line/column positions, or the mission summary when clean.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{"source":{"type":"string","minLength":1,"description":"the full .steer program text"}},
			"required":["source"],
			"additionalProperties":false
		}`),
	}, func(_ context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Source string `json:"source"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		prog, diags, ok := checkInlineSteer(p.Source)
		// `policy P` resolves against the installed MissionProfiles at
		// check time — an unknown name is a diagnostic like any other.
		if ok {
			if _, ds := resolveMissionPolicy(app, prog, p.Source, io.Discard); len(ds) > 0 {
				ok = false
				for _, d := range ds {
					diags = append(diags, map[string]any{"line": d.Pos.Line, "col": d.Pos.Col, "severity": "error", "message": d.Msg})
				}
			}
		}
		out := map[string]any{"ok": ok, "diagnostics": diags}
		if ok {
			out["mission"] = prog.Mission.Name
			out["agent_fns"] = len(prog.Agents)
			out["calls"] = len(prog.Mission.Calls())
			out["budget"] = formatBudget(prog.Mission.Budget)
			if prog.Mission.Policy != nil {
				out["policy"] = prog.Mission.Policy.Name
			}
		}
		return mcp.TextResult(jsonDump(out))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_mission_run",
		Description: "Execute a steer program (the agent programming language). The program's own budget declaration bounds spend — a mission without a token or dollar ceiling refuses to compile. Every agent call is journaled as a subtask of the returned session.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"source":{"type":"string","minLength":1,"description":"the full .steer program text"},
				"worker":{"type":"string","description":"default worker for agent fns without a worker clause"},
				"resume_session":{"type":"string","description":"replay a prior mission run's journal; completed matching calls are not re-paid"}
			},
			"required":["source"],
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Source        string `json:"source"`
			Worker        string `json:"worker"`
			ResumeSession string `json:"resume_session"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		prog, diags, ok := checkInlineSteer(p.Source)
		if !ok {
			return mcp.ErrorResult("program did not compile: " + jsonDump(diags))
		}
		policy, pds := resolveMissionPolicy(app, prog, p.Source, io.Discard)
		if len(pds) > 0 {
			msgs := make([]string, len(pds))
			for i, d := range pds {
				msgs[i] = d.Error()
			}
			return mcp.ErrorResult("program did not compile: " + strings.Join(msgs, "; "))
		}
		dets := app.Registry.DetectAll(ctx)
		avail := availableProviders(app.Registry.Names(), dets)
		if len(avail) == 0 {
			return mcp.ErrorResult("no provider on PATH")
		}
		worker := p.Worker
		if worker == "" {
			worker = defaultWorker(avail)
		} else if !containsString(avail, worker) {
			return mcp.ArgError("provider %q is not available (detected: %s)", worker, strings.Join(avail, ", "))
		}
		if p.ResumeSession != "" {
			resolved, err := app.Store.ResolveSessionID(p.ResumeSession)
			if err != nil {
				return mcp.ArgError("resume_session: %v", err)
			}
			p.ResumeSession = resolved
		}
		bus := trajectory.NewBus()
		recorder := trajectory.NewRecorder(app.Store)
		runCtx, runCancel := context.WithCancel(ctx)
		defer runCancel()
		sent := sentinel.NewSentinel(sentinel.Config{
			PublishOnBus: bus,
			Recorder:     recorder,
			Cancel:       runCancel,
		})
		go sent.Watch(runCtx, bus)
		toolGate, tgErr := newToolGate(app, app.ProjectRoot, nil, strings.NewReader(""), io.Discard)
		if tgErr != nil {
			return mcp.ErrorResult("permissions policy error: " + tgErr.Error())
		}
		sup := engine.New(engine.Deps{
			Store: app.Store, Blobs: app.Blobs,
			Recorder:   recorder,
			Bus:        bus,
			Registry:   app.Registry,
			Usage:      app.Usage,
			Memory:     memory.NewFromEnv(app.Store.DB),
			Whiteboard: whiteboard.New(app.Store.DB),
		})
		res, err := sup.RunMission(runCtx, engine.MissionRequest{
			Program:         prog,
			SourceFile:      "mcp-inline.steer",
			DefaultWorker:   worker,
			Available:       avail,
			Workdir:         app.ProjectRoot,
			Env:             app.ProjectSubtaskEnv(),
			Policy:          policy,
			ResumeSessionID: p.ResumeSession,
			HITLStateDir:    app.StateDir,
			ToolGate:        toolGate,
		})
		bus.Shutdown()
		if err != nil {
			// A gate suspension is a re-enterable state, not a tool failure:
			// hand the client the approve + resume recipe.
			if errors.Is(err, engine.ErrMissionSuspended) {
				return mcp.TextResult(jsonDump(map[string]any{
					"session_id": res.SessionID,
					"status":     res.Status,
					"next": fmt.Sprintf("awaiting human signature — run `uta hitl approve %s` (or --deny), then call uta_mission_run again with resume_session=%q",
						res.SessionID, res.SessionID),
				}))
			}
			return mcp.ErrorResult(fmt.Sprintf("mission %s (session %s): %v", res.Status, res.SessionID, err))
		}
		return mcp.TextResult(jsonDump(map[string]any{
			"session_id":   res.SessionID,
			"status":       res.Status,
			"final_answer": res.FinalAnswer,
			"calls":        len(res.Subtasks),
		}))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_improve_pick",
		Description: "Inspect (do not execute) the next idea the improve loop would pick. Useful for an MCP client that wants to schedule its own execution.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}, func(ctx context.Context, _ json.RawMessage) mcp.ToolResult {
		board := improve.NewBoard(app.Store)
		idea, err := board.NextActionable()
		if err != nil {
			return mcp.TextResult(`{"idea":null,"reason":"backlog empty"}`)
		}
		return mcp.TextResult(jsonDump(idea))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_whiteboard_set",
		Description: "Post a note to the inter-agent whiteboard. The next mode's planner sees the latest note for each key in its prompt context, so this is the channel for leaving handoff hints, blockers, or shared flags. value_json must be valid JSON; key is free-form.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"key":{"type":"string","minLength":1},
				"value_json":{"type":"string","minLength":1,"description":"Raw JSON text — object, array, string literal, number, etc."},
				"author_mode":{"type":"string","description":"Mode name on whose behalf the note is posted (e.g. \"ops\", \"dev\"). Optional."},
				"author_session":{"type":"string","description":"Optional session id for traceability."}
			},
			"required":["key","value_json"],
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Key           string `json:"key"`
			ValueJSON     string `json:"value_json"`
			AuthorMode    string `json:"author_mode"`
			AuthorSession string `json:"author_session"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		wb := whiteboard.New(app.Store.DB)
		id, err := wb.Set(whiteboard.Entry{
			Key:           p.Key,
			ValueJSON:     p.ValueJSON,
			AuthorMode:    p.AuthorMode,
			AuthorSession: p.AuthorSession,
		})
		if err != nil {
			return mcp.ErrorResult("whiteboard set: " + err.Error())
		}
		return mcp.TextResult(jsonDump(map[string]any{
			"id":          id,
			"key":         p.Key,
			"author_mode": p.AuthorMode,
		}))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_whiteboard_get",
		Description: "Read the latest note for one key on the inter-agent whiteboard. Returns null when no entry exists for the key yet.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{"key":{"type":"string","minLength":1}},
			"required":["key"],
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		wb := whiteboard.New(app.Store.DB)
		entry, found, err := wb.Get(p.Key)
		if err != nil {
			return mcp.ErrorResult("whiteboard get: " + err.Error())
		}
		if !found {
			return mcp.TextResult(`null`)
		}
		return mcp.TextResult(jsonDump(map[string]any{
			"id":             entry.ID,
			"key":            entry.Key,
			"value_json":     entry.ValueJSON,
			"author_mode":    entry.AuthorMode,
			"author_session": entry.AuthorSession,
			"ts":             entry.Ts.UTC().Format(time.RFC3339Nano),
		}))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_whiteboard_list",
		Description: "List the latest note per distinct key on the inter-agent whiteboard, newest-first. Use limit to cap the response.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{"limit":{"type":"integer","minimum":1,"maximum":500}},
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Limit int `json:"limit"`
		}
		if len(args) > 0 {
			if err := json.Unmarshal(args, &p); err != nil {
				return mcp.ArgError("%v", err)
			}
		}
		wb := whiteboard.New(app.Store.DB)
		entries, err := wb.List(p.Limit)
		if err != nil {
			return mcp.ErrorResult("whiteboard list: " + err.Error())
		}
		out := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			out = append(out, map[string]any{
				"id":             e.ID,
				"key":            e.Key,
				"value_json":     e.ValueJSON,
				"author_mode":    e.AuthorMode,
				"author_session": e.AuthorSession,
				"ts":             e.Ts.UTC().Format(time.RFC3339Nano),
			})
		}
		return mcp.TextResult(jsonDump(out))
	})
}

// redactedJSONDump marshals v like jsonDump, then scrubs secret-shaped
// strings from the serialized form. Operating on the final JSON (rather
// than walking the struct) means every nested payload — including raw
// provider events — gets the same pass with no per-type plumbing.
func redactedJSONDump(v any) string {
	clean, _ := redact.String(jsonDump(v))
	return clean
}

func jsonDump(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf(`{"_marshal_error":%q}`, err.Error())
	}
	return string(b)
}

func runACPServer(ctx context.Context, app *App, in io.Reader, out, errOut io.Writer) error {
	ver, _, _ := version.Resolved()
	fmt.Fprintf(errOut, "uta ACP server ready · proto=%d · version=%s · project=%s\n",
		acp.ProtocolVersion, ver, mcpProjectLabel(app))

	srv := acp.NewServer("uta", ver, func(turnCtx context.Context, req acp.PromptRunRequest, bus *trajectory.Bus) (acp.PromptRunResult, error) {
		dets := app.Registry.DetectAll(turnCtx)
		avail := availableProviders(app.Registry.Names(), dets)
		if len(avail) == 0 {
			return acp.PromptRunResult{}, errors.New("no agent providers detected — run 'uta setup' or export NEBIUS_API_KEY / ANTHROPIC_API_KEY / OPENAI_API_KEY")
		}
		worker := defaultWorker(avail)
		workdir := strings.TrimSpace(req.Cwd)
		if workdir == "" {
			workdir = app.ProjectRoot
		}
		if workdir == "" {
			workdir, _ = os.Getwd()
		}

		recorder := trajectory.NewRecorder(app.Store)
		runCtx, runCancel := context.WithCancel(turnCtx)
		defer runCancel()
		sent := sentinel.NewSentinel(sentinel.Config{
			BudgetWallClock: 20 * time.Minute,
			PublishOnBus:    bus,
			Recorder:        recorder,
			Cancel:          runCancel,
		})
		go sent.Watch(runCtx, bus)

		toolGate, tgErr := newToolGate(app, workdir, nil, strings.NewReader(""), io.Discard)
		if tgErr != nil {
			return acp.PromptRunResult{}, fmt.Errorf("permissions policy error: %w", tgErr)
		}
		sup := engine.New(engine.Deps{
			Store:      app.Store,
			Blobs:      app.Blobs,
			Recorder:   recorder,
			Bus:        bus,
			Registry:   app.Registry,
			Usage:      app.Usage,
			Memory:     memory.NewFromEnv(app.Store.DB),
			Whiteboard: whiteboard.New(app.Store.DB),
		})

		goal := req.Goal
		if expanded, _ := expandFileRefs(goal, workdir); expanded != "" {
			goal = expanded
		}

		if req.PriorSessionID != "" {
			rreq := engine.ResumeRequest{
				PriorSessionID: req.PriorSessionID,
				Goal:           goal,
				WorkerName:     worker,
				SubtaskTimeout: 10 * time.Minute,
				RunTimeout:     20 * time.Minute,
				Workdir:        workdir,
				Env:            app.ProjectSubtaskEnv(),
				HITL:           &hitl.Gate{StateDir: app.StateDir, ForceAsync: true, Stderr: io.Discard},
				ToolGate:       toolGate,
			}
			if req.Mode != "" {
				if m, merr := resolveModeByName(app, req.Mode); merr == nil {
					engine.ApplyProfileToResume(&rreq, m)
				}
			}
			res, err := sup.Resume(runCtx, rreq)
			return acp.PromptRunResult{
				EngineSessionID: res.SessionID,
				FinalAnswer:     res.FinalAnswer,
			}, err
		}

		rreq := engine.RunRequest{
			Goal:           goal,
			WorkerName:     worker,
			MaxParallel:    4,
			MaxSubtasks:    6,
			SubtaskTimeout: 10 * time.Minute,
			RunTimeout:     20 * time.Minute,
			Workdir:        workdir,
			Env:            app.ProjectSubtaskEnv(),
			HITL:           &hitl.Gate{StateDir: app.StateDir, ForceAsync: true, Stderr: io.Discard},
			ToolGate:       toolGate,
		}
		if shouldAutoDirect(goal) {
			applyDirectMode(&rreq)
		}
		if req.Mode != "" {
			if m, merr := resolveModeByName(app, req.Mode); merr == nil {
				engine.ApplyProfile(&rreq, m)
			}
		}
		res, err := sup.Run(runCtx, rreq)
		return acp.PromptRunResult{
			EngineSessionID: res.SessionID,
			FinalAnswer:     res.FinalAnswer,
		}, err
	})
	return srv.Serve(ctx, in, out)
}
