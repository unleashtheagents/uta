package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/sentinel"
	"github.com/unleashtheagents/uta/internal/steer"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/version"
	"github.com/unleashtheagents/uta/internal/web"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func newServeCmd() *cobra.Command {
	var (
		mcpMode        bool
		mcpHTTPMode    bool
		acpMode        bool
		webMode        bool
		webOpen        bool
		webDemo        bool
		webPair        bool
		webPairTTL     time.Duration
		webPairURL     string
		port           int
		acpWorker      string
		acpDirect      bool
		acpPreApprove  []string
		printConfig    string
		printACPConfig string
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "expose uta as a server (MCP stdio/HTTP, ACP editor stdio, or Web Dashboard)",
		Long: `uta serve --mcp speaks JSON-RPC 2.0 over stdin/stdout per the Model
Context Protocol 2025-11-25 spec (with 2025-06-18 / 2025-03-26 / 2024-11-05
backward compatibility), advertising tools, resources, prompts, and HITL
elicitation.

uta serve --mcp-http launches a Streamable HTTP MCP server at
http://127.0.0.1:8081/mcp (or custom --port), enforcing localhost Host/Origin
checks and optional UTA_MCP_TOKEN Bearer authentication.

uta serve --acp speaks the Agent Client Protocol (JSON-RPC 2.0 over stdio)
for native IDE integration in Zed, JetBrains, and Neovim.

uta serve --web launches an interactive local web dashboard at
http://127.0.0.1:8080 (or custom --port) with live SSE streaming, ledger
verification badges, subtask waterfall inspection, live Director steering,
session forking, A2A JSON-RPC, and co-hosted /mcp.

For client setup snippets, run:
  uta serve --print-mcp-config <claude-code|cursor|zed|generic>
  uta serve --print-acp-config <zed|jetbrains|neovim>`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if printConfig != "" && printACPConfig != "" {
				return errors.New("pass only one of --print-mcp-config or --print-acp-config")
			}
			if printConfig != "" {
				return runPrintMCPConfig(cmd, printConfig)
			}
			if printACPConfig != "" {
				return runPrintACPConfig(cmd, printACPConfig)
			}

			modes := 0
			for _, on := range []bool{mcpMode, mcpHTTPMode, acpMode, webMode} {
				if on {
					modes++
				}
			}
			if modes > 1 {
				return errors.New("pass only one of --mcp, --mcp-http, --acp, or --web")
			}
			if modes == 0 {
				return errors.New("pass --mcp, --mcp-http, --acp, or --web to serve, or --print-mcp-config / --print-acp-config for a config snippet")
			}
			if webDemo && !webMode {
				return errors.New("--demo requires --web")
			}
			if webOpen && !webMode {
				return errors.New("--open requires --web")
			}
			if webPair && !webMode {
				return errors.New("--pair requires --web")
			}
			if cmd.Flags().Changed("pair-ttl") && !webMode {
				return errors.New("--pair-ttl requires --web")
			}
			if strings.TrimSpace(webPairURL) != "" && !webMode {
				return errors.New("--pair-url requires --web")
			}
			if webPairTTL <= 0 {
				return errors.New("--pair-ttl must be > 0")
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			if webMode && webDemo {
				demoApp, demoDir, cleanup, err := openDemoTempApp(principal.SurfaceWeb)
				if err != nil {
					return err
				}
				defer cleanup()
				if _, err := seedDemoData(demoApp.Store, demoApp.StateDir); err != nil {
					return fmt.Errorf("seed demo data: %w", err)
				}
				if err := seedDemoLimits(demoApp.GlobalHome); err != nil {
					return fmt.Errorf("seed demo budgets: %w", err)
				}
				return runWebServerWithOptions(ctx, demoApp, port, cmd.ErrOrStderr(), webServerOptions{
					OpenBrowser: webOpen,
					Demo:        true,
					DemoDir:     demoDir,
					Pair:        webPair,
					PairTTL:     webPairTTL,
					PairURL:     webPairURL,
				})
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			switch {
			case webMode:
				app.Store.SetSurface(principal.SurfaceWeb)
				return runWebServerWithOptions(ctx, app, port, cmd.ErrOrStderr(), webServerOptions{
					OpenBrowser: webOpen,
					Pair:        webPair,
					PairTTL:     webPairTTL,
					PairURL:     webPairURL,
				})

			case acpMode:
				return runACPServer(ctx, cmd, app, acpWorker, acpDirect, acpPreApprove)

			case mcpHTTPMode:
				app.Store.SetSurface(principal.SurfaceMCP)
				httpPort := port
				if !cmd.Flags().Changed("port") {
					httpPort = 8081
				}
				server := newConfiguredMCPServer(app)
				return runMCPHTTPServer(ctx, app, server, httpPort, cmd.ErrOrStderr())

			default:
				app.Store.SetSurface(principal.SurfaceMCP)
				server := newConfiguredMCPServer(app)
				fmt.Fprintf(cmd.ErrOrStderr(), "uta MCP server ready · proto=%s · tools=%d · resources=%d · project=%s\n",
					mcp.ProtocolVersion, server.ToolCount(), server.ResourceCount()+server.ResourceTemplateCount(), mcpProjectLabel(app))
				return server.Serve(ctx, cmd.InOrStdin(), cmd.OutOrStdout())
			}
		},
	}
	cmd.Flags().BoolVar(&mcpMode, "mcp", false, "speak MCP (JSON-RPC 2.0) on stdin/stdout")
	cmd.Flags().BoolVar(&mcpHTTPMode, "mcp-http", false, "serve MCP 2025-11-25 Streamable HTTP on 127.0.0.1:<port> (default 8081)")
	cmd.Flags().BoolVar(&acpMode, "acp", false, "speak Agent Client Protocol (JSON-RPC 2.0) on stdin/stdout")
	cmd.Flags().BoolVar(&webMode, "web", false, "launch the interactive web dashboard HTTP server")
	cmd.Flags().BoolVar(&webOpen, "open", false, "open the web dashboard URL in your default browser (with --web)")
	cmd.Flags().BoolVar(&webDemo, "demo", false, "seed an isolated offline demo DB (with --web, zero keys, ~/.uta untouched)")
	cmd.Flags().BoolVar(&webPair, "pair", false, "enable mobile PWA QR pairing with a short-lived single-use code (with --web)")
	cmd.Flags().DurationVar(&webPairTTL, "pair-ttl", web.DefaultPairCodeTTL, "lifetime of the single-use QR pairing code (with --web --pair)")
	cmd.Flags().StringVar(&webPairURL, "pair-url", "", "optional LAN or Tailscale base URL override for the QR pairing link (with --web --pair)")
	cmd.Flags().IntVar(&port, "port", 8080, "HTTP server port (--web defaults to 8080, --mcp-http defaults to 8081)")
	cmd.Flags().StringVar(&acpWorker, "worker", "", "default worker provider for --acp mode")
	cmd.Flags().BoolVar(&acpDirect, "direct", false, "start --acp sessions in direct single-worker mode (/direct toggles)")
	cmd.Flags().StringSliceVar(&acpPreApprove, "pre-approve", nil, "tools pre-approved without prompting in --acp mode")
	cmd.Flags().StringVar(&printConfig, "print-mcp-config", "", "print an MCP client config snippet (claude-code|cursor|zed|generic) and exit")
	cmd.Flags().StringVar(&printACPConfig, "print-acp-config", "", "print an ACP editor config snippet (zed|jetbrains|neovim) and exit")
	return cmd
}

func newConfiguredMCPServer(app *App) *mcp.Server {
	server := mcp.NewServer("uta", version.Version)
	registerMCPTools(server, app)
	registerMCPResources(server, app)
	registerMCPPrompts(server, app)
	return server
}

type webServerOptions struct {
	OpenBrowser bool
	Demo        bool
	DemoDir     string
	Pair        bool
	PairTTL     time.Duration
	PairURL     string
}

// openBrowserFunc launches rawURL in the user's default browser. Tests swap
// this variable to assert invocation without spawning a real browser.
var openBrowserFunc = openBrowserOS

func openBrowserOS(rawURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "linux":
		cmd = exec.Command("xdg-open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		return fmt.Errorf("unsupported platform %q", runtime.GOOS)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func runWebServerWithOptions(ctx context.Context, app *App, port int, errOut io.Writer, opts webServerOptions) error {
	if errOut == nil {
		errOut = io.Discard
	}
	token := strings.TrimSpace(os.Getenv("UTA_WEB_TOKEN"))
	mcpToken := strings.TrimSpace(os.Getenv("UTA_MCP_TOKEN"))
	authLabel := "none (localhost only)"
	if token != "" {
		authLabel = "bearer (UTA_WEB_TOKEN set)"
	} else if mcpToken != "" {
		authLabel = "none on /api/*; bearer on /mcp (UTA_MCP_TOKEN fallback)"
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	addr := ln.Addr().String()
	urlStr := "http://" + addr

	deps, cleanupDeps := buildWebDepsWithCleanup(ctx, app, errOut, token)
	defer cleanupDeps()
	deps.MCPToken = mcpToken

	var pairInvite *web.PairInvite
	if opts.Pair {
		pm := web.NewPairManager()
		if token == "" {
			pm.SetRequireAuth(true)
			authLabel = "paired bearer token required (--pair; UTA_WEB_TOKEN unset)"
		} else {
			authLabel = "bearer (UTA_WEB_TOKEN + --pair mobile tokens)"
		}
		deps.PairManager = pm

		pairBaseURL := strings.TrimSpace(opts.PairURL)
		if pairBaseURL == "" {
			pairBaseURL = urlStr
		}
		pairTTL := opts.PairTTL
		if pairTTL <= 0 {
			pairTTL = web.DefaultPairCodeTTL
		}
		inv := pm.CreatePairCode(pairBaseURL, pairTTL)
		pairInvite = &inv
	}

	handler := web.NewHandler(deps)
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      0, // SSE streams and long-running synchronous MCP/A2A/worktree RPCs manage their own lifetimes via context
		IdleTimeout:       120 * time.Second,
	}

	modeTag := "live"
	if opts.Demo {
		modeTag = "demo (offline · temp DB · ~/.uta untouched)"
	}
	fmt.Fprintf(errOut, "uta control plane  %s\n", urlStr)
	fmt.Fprintf(errOut, "  mode:     %s\n", modeTag)
	fmt.Fprintf(errOut, "  project:  %s   version: %s\n", mcpProjectLabel(app), version.Version)
	fmt.Fprintf(errOut, "  auth:     %s\n", authLabel)
	if token == "" && !opts.Pair && mcpToken != "" {
		fmt.Fprintf(errOut, "  warning:  UTA_MCP_TOKEN is set without UTA_WEB_TOKEN — co-hosted /mcp requires UTA_MCP_TOKEN, while /api/* remains unauthenticated on localhost; set UTA_WEB_TOKEN to protect all web endpoints\n")
	}
	if opts.OpenBrowser {
		if berr := openBrowserFunc(urlStr); berr != nil {
			fmt.Fprintf(errOut, "  browser:  could not open automatically (%v) — open the URL above\n", berr)
		} else {
			fmt.Fprintf(errOut, "  browser:  opened %s\n", urlStr)
		}
	}
	if pairInvite != nil {
		fmt.Fprintf(errOut, "\nmobile PWA pairing (single-use · expires %s):\n", pairInvite.ExpiresAt.UTC().Format(time.RFC3339))
		fmt.Fprintf(errOut, "  pair url: %s\n", pairInvite.URL)
		fmt.Fprintf(errOut, "  code:     %s\n", pairInvite.Code)
		if pairInvite.QR != "" {
			fmt.Fprintf(errOut, "\n%s\n", pairInvite.QR)
		} else {
			fmt.Fprintf(errOut, "  qr:       (omitted: pairing URL exceeds QR capacity; open pair url directly)\n")
		}
	}
	fmt.Fprintf(errOut, "  stop:     press Ctrl-C\n")

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	err = server.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// pickWorker resolves the worker provider for MCP/server requests. When
// requested is non-empty, it must appear in avail. Otherwise it prefers
// defWorker (if available), falling back to defaultWorker(avail).
func pickWorker(requested string, avail []string, defWorker string) (string, error) {
	if len(avail) == 0 {
		return "", errors.New("no provider on PATH")
	}
	if req := strings.TrimSpace(requested); req != "" {
		if !containsString(avail, req) {
			return "", fmt.Errorf("provider %q is not available (detected: %s)", req, strings.Join(avail, ", "))
		}
		return req, nil
	}
	if def := strings.TrimSpace(defWorker); def != "" && containsString(avail, def) {
		return def, nil
	}
	return defaultWorker(avail), nil
}

func runMCPHTTPServer(ctx context.Context, app *App, s *mcp.Server, port int, errOut io.Writer) error {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	token := strings.TrimSpace(os.Getenv("UTA_MCP_TOKEN"))
	authLabel := "none"
	if token != "" {
		authLabel = "bearer"
	}

	httpSrv := &http.Server{
		Addr:        addr,
		Handler:     s.HTTPHandler(mcp.HTTPServerOptions{Token: token, Path: "/mcp"}),
		ReadTimeout: 15 * time.Second,
	}

	fmt.Fprintf(errOut, "uta MCP HTTP server listening at http://%s/mcp · proto=%s · tools=%d · auth=%s · project=%s\n",
		addr, mcp.ProtocolVersion, s.ToolCount(), authLabel, mcpProjectLabel(app))

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	err := httpSrv.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// runPrintMCPConfig writes a ready-to-paste MCP client configuration to
// stdout.
func runPrintMCPConfig(cmd *cobra.Command, client string) error {
	snippet, ok := mcpConfigSnippet(client)
	if !ok {
		return fmt.Errorf("unknown MCP client %q (want one of: claude-code, cursor, zed, generic)", client)
	}
	fmt.Fprintln(cmd.OutOrStdout(), snippet)
	return nil
}

// mcpConfigSnippet returns the JSON body matching examples/mcp/<client>.mcp.json.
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

// mcpHITLApproverFor returns the MCP elicitation HITL bridge when the
// connected client supports elicitation, falling back to an async file-backed
// gate when app.StateDir is configured.
func mcpHITLApproverFor(ctx context.Context, s *mcp.Server, app *App) hitl.Approver {
	if s.CanElicit(ctx) {
		return &mcpHITLApprover{server: s}
	}
	if app.StateDir != "" {
		return &hitl.Gate{StateDir: app.StateDir, ForceAsync: true}
	}
	return nil
}

// mcpHITLApprover bridges uta's hitl.Approver interface to MCP 2025-11-25
// elicitation/create when the connected MCP client advertises elicitation
// support.
type mcpHITLApprover struct {
	server *mcp.Server
}

func (a *mcpHITLApprover) Request(ctx context.Context, r hitl.Request) (hitl.Decision, error) {
	actionID := uuid.NewString()
	msg := strings.TrimSpace(r.PromptText)
	if msg == "" {
		msg = fmt.Sprintf("Approve %s (%s)?", firstNonEmptyStr(r.Action, "hitl"), firstNonEmptyStr(r.Severity, "medium"))
	}

	var schema any
	if len(r.Options) > 0 {
		schema = map[string]any{
			"type": "object",
			"properties": map[string]any{
				"option": map[string]any{
					"type":        "string",
					"enum":        r.Options,
					"description": "Choose one of the allowed options",
				},
			},
			"required": []string{"option"},
		}
	} else {
		schema = map[string]any{
			"type": "object",
			"properties": map[string]any{
				"approved": map[string]any{
					"type":        "boolean",
					"description": "Approve this action",
				},
				"reason": map[string]any{
					"type":        "string",
					"description": "Optional reason when declining",
				},
			},
			"required": []string{"approved"},
		}
	}
	schemaRaw, err := json.Marshal(schema)
	if err != nil {
		return hitl.Decision{Approver: "mcp-elicitation", ActionID: actionID}, err
	}

	el, err := a.server.Elicit(ctx, mcp.ElicitRequest{
		Message:         msg,
		RequestedSchema: schemaRaw,
	})
	if err != nil {
		return hitl.Decision{Approver: "mcp-elicitation", ActionID: actionID, Reason: err.Error()}, err
	}
	if el.Action != mcp.ElicitAccept {
		reason := "declined via MCP elicitation"
		if el.Action == mcp.ElicitCancel {
			reason = "cancelled via MCP elicitation"
		}
		if el.Content != nil {
			if s, ok := el.Content["reason"].(string); ok && strings.TrimSpace(s) != "" {
				reason = strings.TrimSpace(s)
			}
		}
		return hitl.Decision{Approved: false, Approver: "mcp-elicitation", ActionID: actionID, Reason: reason}, nil
	}

	if len(r.Options) > 0 {
		var opt string
		if el.Content != nil {
			opt, _ = el.Content["option"].(string)
		}
		return hitl.Decision{
			Approved: true,
			Approver: "mcp-elicitation",
			ActionID: actionID,
			Option:   strings.TrimSpace(opt),
		}, nil
	}

	approved := true
	if el.Content != nil {
		if v, ok := el.Content["approved"].(bool); ok {
			approved = v
		}
	}
	if !approved {
		reason := "declined via MCP elicitation"
		if el.Content != nil {
			if s, ok := el.Content["reason"].(string); ok && strings.TrimSpace(s) != "" {
				reason = strings.TrimSpace(s)
			}
		}
		return hitl.Decision{Approved: false, Approver: "mcp-elicitation", ActionID: actionID, Reason: reason}, nil
	}
	return hitl.Decision{Approved: true, Approver: "mcp-elicitation", ActionID: actionID}, nil
}

// ----- resource registration -----

func registerMCPResources(s *mcp.Server, app *App) {
	_ = s.RegisterResource(mcp.Resource{
		URI:         "uta://sessions",
		Name:        "sessions",
		Title:       "Orchestration Sessions",
		Description: "Recent uta orchestration sessions (redacted).",
		MIMEType:    "application/json",
	}, func(_ context.Context, uri string) ([]mcp.ResourceContents, error) {
		sessions, err := app.Store.ListSessions(50, 0, "")
		if err != nil {
			return nil, err
		}
		if sessions == nil {
			sessions = []store.Session{}
		}
		return []mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     redactedJSONDump(sessions),
		}}, nil
	})

	_ = s.RegisterResource(mcp.Resource{
		URI:         "uta://memory/facts",
		Name:        "memory_facts",
		Title:       "Institutional Memory Facts",
		Description: "Active institutional memory facts recorded in SQLite (redacted).",
		MIMEType:    "application/json",
	}, func(_ context.Context, uri string) ([]mcp.ResourceContents, error) {
		facts, err := queryMCPMemoryFacts(app)
		if err != nil {
			return nil, err
		}
		return []mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     redactedJSONDump(facts),
		}}, nil
	})

	_ = s.RegisterResourceTemplate(mcp.ResourceTemplate{
		URITemplate: "uta://sessions/{id}/trajectory",
		Name:        "session_trajectory",
		Title:       "Session Trajectory Events",
		Description: "Full recorded trajectory event timeline for one session (redacted).",
		MIMEType:    "application/json",
	}, func(_ context.Context, uri string, params map[string]string) ([]mcp.ResourceContents, error) {
		sid, err := app.Store.ResolveSessionID(params["id"])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", mcp.ErrResourceNotFound, err)
		}
		events, err := app.Store.ListEvents(sid, 0, 0)
		if err != nil {
			return nil, err
		}
		if events == nil {
			events = []store.EventRow{}
		}
		return []mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     redactedJSONDump(events),
		}}, nil
	})

	_ = s.RegisterResourceTemplate(mcp.ResourceTemplate{
		URITemplate: "uta://whiteboard/{key}",
		Name:        "whiteboard_entry",
		Title:       "Inter-Agent Whiteboard Entry",
		Description: "Latest value for one key on the inter-agent whiteboard (redacted).",
		MIMEType:    "application/json",
	}, func(_ context.Context, uri string, params map[string]string) ([]mcp.ResourceContents, error) {
		wb := whiteboard.New(app.Store.DB)
		entry, found, err := wb.Get(params["key"])
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("%w: whiteboard key %q", mcp.ErrResourceNotFound, params["key"])
		}
		payload := map[string]any{
			"id":             entry.ID,
			"key":            entry.Key,
			"value_json":     entry.ValueJSON,
			"author_mode":    entry.AuthorMode,
			"author_session": entry.AuthorSession,
			"ts":             entry.Ts.UTC().Format(time.RFC3339Nano),
		}
		return []mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     redactedJSONDump(payload),
		}}, nil
	})

	_ = s.RegisterResourceTemplate(mcp.ResourceTemplate{
		URITemplate: "uta://context/{name}",
		Name:        "project_context",
		Title:       "Project Shared Context Blob",
		Description: "Named file stored under .uta/context/ (redacted).",
		MIMEType:    "text/plain",
	}, func(_ context.Context, uri string, params map[string]string) ([]mcp.ResourceContents, error) {
		safeName, err := sanitizeCtxName(params["name"])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", mcp.ErrResourceNotFound, err)
		}
		ctxDir := resolveServeContextDir(app)
		if ctxDir == "" {
			return nil, fmt.Errorf("%w: project context directory not configured", mcp.ErrResourceNotFound)
		}
		data, err := os.ReadFile(filepath.Join(ctxDir, safeName))
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("%w: context %q", mcp.ErrResourceNotFound, safeName)
			}
			return nil, err
		}
		clean, _ := redact.String(string(data))
		return []mcp.ResourceContents{{
			URI:      uri,
			MIMEType: contextMIMEType(safeName),
			Text:     clean,
		}}, nil
	})
}

func resolveServeContextDir(app *App) string {
	if app.ContextDir != "" {
		return app.ContextDir
	}
	if app.ProjectRoot != "" {
		return filepath.Join(app.ProjectRoot, ".uta", "context")
	}
	if app.StateDir != "" {
		return filepath.Join(app.StateDir, "context")
	}
	return ""
}

func contextMIMEType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".json":
		return "application/json"
	case ".md", ".markdown":
		return "text/markdown"
	case ".yaml", ".yml":
		return "application/yaml"
	default:
		return "text/plain"
	}
}

func queryMCPMemoryFacts(app *App) ([]map[string]any, error) {
	if app == nil || app.Store == nil || app.Store.DB == nil {
		return []map[string]any{}, nil
	}
	// Prefer active bi-temporal facts when migration 0011 is present; fall
	// back cleanly to the base schema if valid_until does not exist yet.
	rows, err := app.Store.DB.Query(
		`SELECT id, COALESCE(source_mode, ''), COALESCE(source_session_id, ''), kind, body, created_at, COALESCE(tags, '')
		   FROM institutional_facts
		  WHERE valid_until IS NULL
		  ORDER BY created_at DESC
		  LIMIT 200`,
	)
	if err != nil {
		rows, err = app.Store.DB.Query(
			`SELECT id, COALESCE(source_mode, ''), COALESCE(source_session_id, ''), kind, body, created_at, COALESCE(tags, '')
			   FROM institutional_facts
			  ORDER BY created_at DESC
			  LIMIT 200`,
		)
		if err != nil {
			return nil, err
		}
	}
	defer rows.Close()

	out := []map[string]any{}
	for rows.Next() {
		var (
			id        int64
			mode      string
			sessionID string
			kind      string
			body      string
			createdNs int64
			tagsRaw   string
		)
		if err := rows.Scan(&id, &mode, &sessionID, &kind, &body, &createdNs, &tagsRaw); err != nil {
			return nil, err
		}
		tags := []string{}
		if trimmed := strings.TrimSpace(tagsRaw); trimmed != "" {
			tags = strings.Fields(trimmed)
		}
		out = append(out, map[string]any{
			"id":                id,
			"source_mode":       mode,
			"source_session_id": sessionID,
			"kind":              kind,
			"body":              body,
			"created_at":        time.Unix(0, createdNs).UTC().Format(time.RFC3339),
			"tags":              tags,
		})
	}
	return out, rows.Err()
}

// ----- prompt registration -----

type discoveredSteer struct {
	name    string
	relPath string
	source  string
	prog    *steer.Program
}

func discoverSteerPrograms(app *App) []discoveredSteer {
	root := app.ProjectRoot
	if root == "" {
		root, _ = os.Getwd()
	}
	if root == "" {
		return nil
	}
	var found []discoveredSteer
	seenPath := map[string]bool{}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > 3 {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			name := e.Name()
			full := filepath.Join(dir, name)
			if e.IsDir() {
				switch name {
				case ".git", "node_modules", "vendor", "blobs", "workspaces", "hitl":
					continue
				}
				walk(full, depth+1)
				continue
			}
			if !strings.HasSuffix(name, ".steer") {
				continue
			}
			if seenPath[full] {
				continue
			}
			seenPath[full] = true
			data, rerr := os.ReadFile(full)
			if rerr != nil {
				continue
			}
			src := string(data)
			prog, pd := steer.Parse(name, src)
			missionName := strings.TrimSuffix(name, ".steer")
			if pd == nil && prog != nil && prog.Mission != nil && prog.Mission.Name != "" {
				missionName = prog.Mission.Name
			}
			rel, relErr := filepath.Rel(root, full)
			if relErr != nil {
				rel = name
			}
			found = append(found, discoveredSteer{
				name:    missionName,
				relPath: filepath.ToSlash(rel),
				source:  src,
				prog:    prog,
			})
		}
	}
	walk(root, 0)
	sort.Slice(found, func(i, j int) bool {
		if found[i].name != found[j].name {
			return found[i].name < found[j].name
		}
		return found[i].relPath < found[j].relPath
	})
	return found
}

func registerMCPPrompts(s *mcp.Server, app *App) {
	s.SetPromptProvider(
		func(_ context.Context) ([]mcp.Prompt, error) {
			var out []mcp.Prompt
			profiles, _ := profile.LoadAll(app.GlobalHome, app.ProjectRoot)
			for _, p := range profiles {
				desc := firstLine(p.Description)
				if desc == "" {
					desc = fmt.Sprintf("Execute a goal under MissionProfile %q", p.Name)
				}
				out = append(out, mcp.Prompt{
					Name:        "mode:" + p.Name,
					Title:       "Mode: " + p.Name,
					Description: desc,
					Arguments: []mcp.PromptArgument{{
						Name:        "goal",
						Description: "Goal to execute under this MissionProfile",
						Required:    true,
					}},
				})
			}
			for _, st := range discoverSteerPrograms(app) {
				desc := fmt.Sprintf("Steer mission from %s", st.relPath)
				if st.prog != nil && st.prog.Mission != nil {
					desc = fmt.Sprintf("Steer mission %q (%s, budget %s)",
						st.name, st.relPath, formatBudget(st.prog.Mission.Budget))
				}
				out = append(out, mcp.Prompt{
					Name:        "steer:" + st.name,
					Title:       "Steer Mission: " + st.name,
					Description: desc,
					Arguments: []mcp.PromptArgument{{
						Name:        "worker",
						Description: "Optional default worker provider",
						Required:    false,
					}},
				})
			}
			return out, nil
		},
		func(_ context.Context, name string, args map[string]string) (mcp.PromptResult, bool, error) {
			if strings.HasPrefix(name, "mode:") {
				modeName := strings.TrimPrefix(name, "mode:")
				return renderModePrompt(app, modeName, args)
			}
			if strings.HasPrefix(name, "steer:") {
				steerName := strings.TrimPrefix(name, "steer:")
				return renderSteerPrompt(app, steerName, args)
			}
			// Allow bare lookup when unambiguous: check steer programs first, then modes.
			if res, ok, err := renderSteerPrompt(app, name, args); ok || err != nil {
				return res, ok, err
			}
			return renderModePrompt(app, name, args)
		},
	)
}

func renderModePrompt(app *App, modeName string, args map[string]string) (mcp.PromptResult, bool, error) {
	profiles, _ := profile.LoadAll(app.GlobalHome, app.ProjectRoot)
	p, err := profile.Find(profiles, modeName)
	if err != nil {
		return mcp.PromptResult{}, false, nil
	}
	goal := strings.TrimSpace(args["goal"])
	if goal == "" {
		goal = "(specify a goal)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Run the following goal using uta MissionProfile %q:\n\nGoal: %s\n", p.Name, goal)
	if strings.TrimSpace(p.Description) != "" {
		fmt.Fprintf(&b, "\nProfile description:\n%s\n", strings.TrimSpace(p.Description))
	}
	if len(p.AllowedTools) > 0 {
		fmt.Fprintf(&b, "\nAllowed tools: %s\n", strings.Join(p.AllowedTools, ", "))
	}
	if len(p.DeniedTools) > 0 {
		fmt.Fprintf(&b, "\nDenied tools: %s\n", strings.Join(p.DeniedTools, ", "))
	}
	if app.ProjectRoot != "" {
		if vibe, verr := profile.ReadVibe(app.ProjectRoot, p.Name); verr == nil && strings.TrimSpace(vibe) != "" {
			fmt.Fprintf(&b, "\nCurrent vibe:\n%s\n", strings.TrimSpace(vibe))
		}
	}
	fmt.Fprintf(&b, "\nInvoke tool `uta_run` with `goal` and `mode: %q`.", p.Name)
	cleanText, _ := redact.String(b.String())
	return mcp.PromptResult{
		Description: firstNonEmptyStr(firstLine(p.Description), "MissionProfile "+p.Name),
		Messages: []mcp.PromptMessage{{
			Role:    "user",
			Content: mcp.Content{Type: "text", Text: cleanText},
		}},
	}, true, nil
}

func renderSteerPrompt(app *App, steerName string, args map[string]string) (mcp.PromptResult, bool, error) {
	trimmed := strings.TrimSuffix(strings.TrimSpace(steerName), ".steer")
	for _, st := range discoverSteerPrograms(app) {
		if st.name == trimmed || strings.TrimSuffix(filepath.Base(st.relPath), ".steer") == trimmed {
			cleanSrc, _ := redact.String(st.source)
			workerHint := ""
			if w := strings.TrimSpace(args["worker"]); w != "" {
				workerHint = fmt.Sprintf(" with worker=%q", w)
			}
			msg := fmt.Sprintf(
				"Validate and execute steer mission %q (%s)%s via `uta_mission_check` / `uta_mission_run`:\n\n```steer\n%s\n```",
				st.name, st.relPath, workerHint, strings.TrimRight(cleanSrc, "\n"),
			)
			return mcp.PromptResult{
				Description: fmt.Sprintf("Steer mission %s (%s)", st.name, st.relPath),
				Messages: []mcp.PromptMessage{{
					Role:    "user",
					Content: mcp.Content{Type: "text", Text: msg},
				}},
			}, true, nil
		}
	}
	return mcp.PromptResult{}, false, nil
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
		return mcp.TextResult(redactedJSONDump(out))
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
		return mcp.TextResult(redactedJSONDump(ideas))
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
		return mcp.TextResult(redactedJSONDump(idea))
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
		return mcp.TextResult(redactedJSONDump(idea))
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
		sid, rerr := app.Store.ResolveSessionID(p.SessionID)
		if rerr != nil {
			return mcp.ErrorResult(rerr.Error())
		}
		events, err := app.Store.ListEvents(sid, p.Limit, p.Offset)
		if err != nil {
			return mcp.ErrorResult("events: " + err.Error())
		}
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
		auditPath, perr := confineAuditPath(app, p.Path)
		if perr != nil {
			return mcp.ArgError("%v", perr)
		}
		selected, err := resolveCritics(app, p.Critics)
		if err != nil {
			return mcp.ErrorResult(err.Error())
		}
		dets := app.Registry.DetectAll(ctx)
		avail := availableProviders(app.Registry.Names(), dets)
		worker, werr := pickWorker(p.Worker, avail, defaultWorker(avail))
		if werr != nil {
			if strings.TrimSpace(p.Worker) != "" && len(avail) > 0 {
				return mcp.ArgError("%v", werr)
			}
			return mcp.ErrorResult(werr.Error())
		}
		t, _ := time.ParseDuration(p.Timeout)
		if t == 0 {
			t = 10 * time.Minute
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		bus := trajectory.NewBus()
		defer bus.Shutdown()
		recorder := trajectory.NewRecorder(app.Store)
		hitlApprover := mcpHITLApproverFor(runCtx, s, app)
		sup := engine.New(engine.Deps{
			Store: app.Store, Blobs: app.Blobs, Recorder: recorder,
			Bus: bus, Registry: app.Registry, Usage: app.Usage,
			Memory:     memory.NewFromEnv(app.Store.DB),
			Whiteboard: whiteboard.New(app.Store.DB),
		})
		req := engine.ReflectorRequest{
			Goal:          "MCP-triggered audit of " + auditPath,
			InputSummary:  "the codebase rooted at " + auditPath,
			Critics:       selected,
			MaxIterations: 1,
			DefaultWorker: worker,
			CriticTimeout: t,
			RunTimeout:    t + 5*time.Minute,
			Workdir:       auditPath,
			Env:           app.ProjectSubtaskEnv(),
			ContextDir:    app.ContextDir,
			HITL:          hitlApprover,
			Surface:       principal.SurfaceMCP,
		}
		preamble, perr := applyOrchestrationPreamble(runCtx, orchestrationPreambleConfig{
			App:           app,
			Bus:           bus,
			Recorder:      recorder,
			Cancel:        cancel,
			Workdir:       req.Workdir,
			ModePreloaded: true,
			Surface:       principal.SurfaceMCP,
			HITL:          hitlApprover,
			Stdin:         strings.NewReader(""),
			ErrOut:        os.Stderr,
		}, forAuditRequest(&req))
		if perr != nil {
			cleanErr, _ := redact.String("orchestration setup failed: " + perr.Error())
			return mcp.ErrorResult(cleanErr)
		}
		defer preamble.Close()
		result, err := sup.RunReflector(runCtx, req)
		runRetrospectiveCheck(runCtx, retrospectiveConfig{
			App:            app,
			Recorder:       recorder,
			Bus:            bus,
			Mode:           preamble.Mode,
			WorkerName:     worker,
			Workdir:        req.Workdir,
			Env:            req.Env,
			Timeout:        t,
			PriorSessionID: result.SessionID,
			ErrOut:         os.Stderr,
		})
		if err != nil {
			cleanErr, _ := redact.String("audit: " + err.Error())
			return mcp.ErrorResult(cleanErr)
		}
		out := map[string]any{
			"session_id":      result.SessionID,
			"status":          result.Status,
			"stopped_because": result.StoppedBecause,
			"findings":        result.FinalFindings,
		}
		return mcp.TextResult(redactedJSONDump(out))
	})

	mustRegister(mcp.Tool{
		Name:        "uta_run",
		Description: "Run an ad-hoc goal through the supervisor (fan-out strategy by default). One round trip, one final answer.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"goal":{"type":"string","minLength":1},
				"worker":{"type":"string"},
				"mode":{"type":"string","description":"optional MissionProfile name"},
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
			Mode        string `json:"mode"`
			MaxSubtasks int    `json:"max_subtasks"`
			Timeout     string `json:"timeout"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		if strings.TrimSpace(p.Goal) == "" {
			return mcp.ArgError("goal is required")
		}
		var modeProf *profile.MissionProfile
		if strings.TrimSpace(p.Mode) != "" {
			resolved, merr := resolveModeByName(app, p.Mode)
			if merr != nil {
				return mcp.ArgError("%v", merr)
			}
			modeProf = resolved
		}
		dets := app.Registry.DetectAll(ctx)
		avail := availableProviders(app.Registry.Names(), dets)
		worker, werr := pickWorker(p.Worker, avail, defaultWorker(avail))
		if werr != nil {
			if strings.TrimSpace(p.Worker) != "" && len(avail) > 0 {
				return mcp.ArgError("%v", werr)
			}
			return mcp.ErrorResult(werr.Error())
		}
		timeout, _ := time.ParseDuration(p.Timeout)
		if timeout == 0 {
			timeout = 10 * time.Minute
		}
		if p.MaxSubtasks == 0 {
			p.MaxSubtasks = 4
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		hitlApprover := mcpHITLApproverFor(runCtx, s, app)
		bus := trajectory.NewBus()
		defer bus.Shutdown()
		recorder := trajectory.NewRecorder(app.Store)
		sup := engine.New(engine.Deps{
			Store: app.Store, Blobs: app.Blobs, Recorder: recorder,
			Bus: bus, Registry: app.Registry, Usage: app.Usage,
			Memory:     memory.NewFromEnv(app.Store.DB),
			Whiteboard: whiteboard.New(app.Store.DB),
		})
		runReq := engine.RunRequest{
			Goal:           p.Goal,
			WorkerName:     worker,
			MaxParallel:    p.MaxSubtasks,
			MaxSubtasks:    p.MaxSubtasks,
			SubtaskTimeout: timeout,
			RunTimeout:     timeout + 5*time.Minute,
			Workdir:        app.ProjectRoot,
			Env:            app.ProjectSubtaskEnv(),
			HITL:           hitlApprover,
			Surface:        principal.SurfaceMCP,
		}
		preamble, perr := applyOrchestrationPreamble(runCtx, orchestrationPreambleConfig{
			App:           app,
			Bus:           bus,
			Recorder:      recorder,
			Cancel:        cancel,
			Workdir:       runReq.Workdir,
			Mode:          modeProf,
			ModePreloaded: true,
			Surface:       principal.SurfaceMCP,
			HITL:          hitlApprover,
			Stdin:         strings.NewReader(""),
			ErrOut:        os.Stderr,
		}, forRunRequest(&runReq))
		if perr != nil {
			return mcp.ErrorResult("orchestration setup failed: " + perr.Error())
		}
		defer preamble.Close()
		res, err := sup.Run(runCtx, runReq)
		runRetrospectiveCheck(runCtx, retrospectiveConfig{
			App:            app,
			Recorder:       recorder,
			Bus:            bus,
			Mode:           preamble.Mode,
			WorkerName:     runReq.WorkerName,
			Workdir:        runReq.Workdir,
			Env:            runReq.Env,
			Timeout:        runReq.SubtaskTimeout,
			PriorSessionID: res.SessionID,
			ErrOut:         os.Stderr,
		})
		if err != nil {
			cleanErr, _ := redact.String("run: " + err.Error())
			return mcp.ErrorResult(cleanErr)
		}
		return mcp.TextResult(redactedJSONDump(map[string]any{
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
		return mcp.TextResult(redactedJSONDump(out))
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
			return mcp.ErrorResult("program did not compile: " + redactedJSONDump(diags))
		}
		policy, pds := resolveMissionPolicy(app, prog, p.Source, io.Discard)
		if len(pds) > 0 {
			msgs := make([]string, len(pds))
			for i, d := range pds {
				msgs[i] = d.Error()
			}
			cleanErr, _ := redact.String("program did not compile: " + strings.Join(msgs, "; "))
			return mcp.ErrorResult(cleanErr)
		}
		dets := app.Registry.DetectAll(ctx)
		avail := availableProviders(app.Registry.Names(), dets)
		worker, werr := pickWorker(p.Worker, avail, defaultWorker(avail))
		if werr != nil {
			if strings.TrimSpace(p.Worker) != "" && len(avail) > 0 {
				return mcp.ArgError("%v", werr)
			}
			return mcp.ErrorResult(werr.Error())
		}
		if p.ResumeSession != "" {
			resolved, err := app.Store.ResolveSessionID(p.ResumeSession)
			if err != nil {
				return mcp.ArgError("resume_session: %v", err)
			}
			p.ResumeSession = resolved
		}
		var missionHITL hitl.Approver
		if s.CanElicit(ctx) {
			missionHITL = &mcpHITLApprover{server: s}
		}
		workdir := app.ProjectRoot
		if strings.TrimSpace(workdir) == "" {
			workdir, _ = os.Getwd()
		}
		toolGate, terr := newToolGate(app, workdir, nil, strings.NewReader(""), os.Stderr)
		if terr != nil {
			cleanErr, _ := redact.String("permissions: " + terr.Error())
			return mcp.ErrorResult(cleanErr)
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		bus := trajectory.NewBus()
		recorder := trajectory.NewRecorder(app.Store)
		sent := sentinel.NewSentinel(sentinel.Config{
			PublishOnBus: bus,
			Recorder:     recorder,
			Cancel:       cancel,
		})
		sentDone := make(chan struct{})
		go func() {
			defer close(sentDone)
			sent.Watch(runCtx, bus)
		}()
		sup := engine.New(engine.Deps{
			Store: app.Store, Blobs: app.Blobs,
			Recorder: recorder,
			Bus:      bus, Registry: app.Registry, Usage: app.Usage,
			Memory:     memory.NewFromEnv(app.Store.DB),
			Whiteboard: whiteboard.New(app.Store.DB),
		})
		res, err := sup.RunMission(runCtx, engine.MissionRequest{
			Program:         prog,
			SourceFile:      "mcp-inline.steer",
			DefaultWorker:   worker,
			Available:       avail,
			Workdir:         workdir,
			Env:             app.ProjectSubtaskEnv(),
			Policy:          policy,
			ResumeSessionID: p.ResumeSession,
			HITL:            missionHITL,
			HITLStateDir:    app.StateDir,
			ToolGate:        toolGate,
			Surface:         principal.SurfaceMCP,
		})
		bus.Shutdown()
		cancel()
		<-sentDone
		if err != nil {
			if errors.Is(err, engine.ErrMissionSuspended) {
				return mcp.TextResult(redactedJSONDump(map[string]any{
					"session_id": res.SessionID,
					"status":     res.Status,
					"next": fmt.Sprintf("awaiting human signature — run `uta hitl approve %s` (or --deny), then call uta_mission_run again with resume_session=%q",
						res.SessionID, res.SessionID),
				}))
			}
			cleanErr, _ := redact.String(fmt.Sprintf("mission %s (session %s): %v", res.Status, res.SessionID, err))
			return mcp.ErrorResult(cleanErr)
		}
		return mcp.TextResult(redactedJSONDump(map[string]any{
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
		return mcp.TextResult(redactedJSONDump(idea))
	})

	for _, spec := range engine.WhiteboardToolSpecs() {
		spec := spec
		mustRegister(mcp.Tool{
			Name:        spec.Name,
			Description: spec.Description,
			InputSchema: spec.InputSchema,
		}, func(ctx context.Context, args json.RawMessage) mcp.ToolResult {
			wb := whiteboard.New(app.Store.DB)
			out, err := engine.DispatchWhiteboardTool(wb, spec.Name, args)
			if err != nil {
				cleanErr, _ := redact.String(err.Error())
				return mcp.ErrorResult(cleanErr)
			}
			cleanOut, _ := redact.String(out)
			return mcp.TextResult(cleanOut)
		})
	}
}

func isSubpath(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// confineAuditPath resolves requested against app.ProjectRoot (falling back to
// cwd when outside a project) and rejects any lexical or symlink escape outside
// that canonical root.
func confineAuditPath(app *App, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return "", errors.New("path is required")
	}
	root := ""
	if app != nil {
		root = strings.TrimSpace(app.ProjectRoot)
	}
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		root = cwd
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve project root: %w", err)
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return "", fmt.Errorf("resolve project root symlinks: %w", err)
	}

	candidate := requested
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(rootAbs, candidate)
	}
	candAbs, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve audit path: %w", err)
	}
	candReal, err := filepath.EvalSymlinks(candAbs)
	if err != nil {
		if !isSubpath(rootAbs, candAbs) && !isSubpath(rootReal, candAbs) {
			return "", fmt.Errorf("path %q escapes project root", requested)
		}
		return "", fmt.Errorf("invalid audit path %q: %w", requested, err)
	}
	if !isSubpath(rootReal, candReal) {
		return "", fmt.Errorf("path %q escapes project root", requested)
	}
	return candReal, nil
}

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
