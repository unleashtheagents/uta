package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/sentinel"
	"github.com/unleashtheagents/uta/internal/skills"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/version"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

type webServerOptions struct {
	Port        int
	OpenBrowser bool
	MCPOnly     bool
	AuthToken   string
}

// webEventHub multiplexes live trajectory events from web/MCP-launched missions
// out to connected SSE browser clients.
type webEventHub struct {
	mu   sync.Mutex
	subs map[chan string]struct{}
}

func newWebEventHub() *webEventHub {
	return &webEventHub{subs: map[chan string]struct{}{}}
}

func (h *webEventHub) subscribe() (chan string, func()) {
	ch := make(chan string, 128)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *webEventHub) broadcast(ev trajectory.Event) {
	payload := redactedJSONDump(map[string]any{
		"session_id": ev.SessionID,
		"subtask_id": ev.SubtaskID,
		"seq":        ev.Seq,
		"ts":         ev.Ts.UTC().Format(time.RFC3339Nano),
		"kind":       string(ev.Kind),
		"payload":    ev.Payload,
	})
	compact := strings.ReplaceAll(payload, "\n", " ")
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- compact:
		default:
		}
	}
}

func isSafeHITLID(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, "/\\\x00") && !strings.Contains(s, "..")
}

func generateWebAuthToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func isLocalHostHeader(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" {
		return false
	}
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		h = parsedHost
	}
	h = strings.Trim(strings.ToLower(h), "[]")
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func isSameOriginLocalRequest(r *http.Request) bool {
	if !isLocalHostHeader(r.Host) {
		return false
	}
	if sec := r.Header.Get("Sec-Fetch-Site"); sec != "" && sec != "same-origin" && sec != "none" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil {
			return false
		}
		oHost := strings.Trim(strings.ToLower(u.Hostname()), "[]")
		if oHost != "127.0.0.1" && oHost != "localhost" && oHost != "::1" {
			return false
		}
		rPort := ""
		if _, p, err := net.SplitHostPort(strings.TrimSpace(r.Host)); err == nil {
			rPort = p
		}
		if u.Port() != rPort {
			return false
		}
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodDelete {
		if ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))); ct != "" && !strings.HasPrefix(ct, "application/json") {
			return false
		}
	}
	return true
}

func webAuthorized(r *http.Request, token string) bool {
	if token == "" {
		return true
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		got := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1 {
			return true
		}
	}
	if c, err := r.Cookie("uta_token"); err == nil {
		if subtle.ConstantTimeCompare([]byte(c.Value), []byte(token)) == 1 {
			return true
		}
	}
	return false
}

func webSecurityMiddleware(next http.Handler, authToken string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		if !isLocalHostHeader(r.Host) {
			http.Error(w, "invalid host header", http.StatusForbidden)
			return
		}
		// Require bearer token / session cookie for all /api/* routes (except
		// public A2A card discovery). /mcp enforces the same token inside mcpSrv.
		if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/a2a/card" {
			if !webAuthorized(r, authToken) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="uta-web"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func openURLInBrowser(targetURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}
	_ = cmd.Start()
}

func runWebServer(ctx context.Context, app *App, port int, errOut io.Writer) error {
	return runWebServerWithOptions(ctx, app, webServerOptions{Port: port}, errOut)
}

func runWebServerWithOptions(ctx context.Context, app *App, opts webServerOptions, errOut io.Writer) error {
	addr := fmt.Sprintf("127.0.0.1:%d", opts.Port)
	baseURL := "http://" + addr
	mux := http.NewServeMux()
	hub := newWebEventHub()
	ver, _, _ := version.Resolved()

	authToken := strings.TrimSpace(opts.AuthToken)
	if authToken == "" {
		authToken = strings.TrimSpace(os.Getenv("UTA_WEB_TOKEN"))
	}
	if authToken == "" {
		authToken = generateWebAuthToken()
	}

	// Streamable HTTP MCP endpoint (/mcp) available on both --web and --mcp-http.
	mcpSrv := mcp.NewServer("uta", ver)
	mcpSrv.SetAuthToken(authToken)
	registerMCPTools(mcpSrv, app)
	mux.Handle("/mcp", mcpSrv)

	// A2A (Agent-to-Agent) Agent Card discovery endpoint.
	serveAgentCard := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		profiles, _ := profile.LoadAll(app.GlobalHome, app.ProjectRoot)
		skillsList := []map[string]any{
			{
				"id":          "dag-orchestration",
				"name":        "AI Director DAG Orchestration",
				"description": "Decomposes complex engineering goals into isolated git worktree subtasks with verification gates and SHA-256 hash-chained audit trails.",
				"tags":        []string{"multi-agent", "dag", "worktree", "verification"},
			},
		}
		for _, p := range profiles {
			skillsList = append(skillsList, map[string]any{
				"id":          "mode-" + p.Name,
				"name":        "Mission Mode: " + p.Name,
				"description": firstNonEmptyStr(p.Description, "Governed mission profile "+p.Name),
				"tags":        []string{"mode", p.Name},
			})
		}
		card := map[string]any{
			"name":               "uta",
			"description":        "uta — AI Director & Multi-Agent Coordinator",
			"url":                baseURL,
			"version":            ver,
			"protocolVersion":    "0.2.5",
			"defaultInputModes":  []string{"text/plain", "application/json"},
			"defaultOutputModes": []string{"text/plain", "application/json"},
			"capabilities": map[string]any{
				"streaming":              true,
				"pushNotifications":      false,
				"stateTransitionHistory": true,
			},
			"endpoints": map[string]any{
				"mcp_streamable_http": baseURL + "/mcp",
				"sse_events":          baseURL + "/api/events/stream",
				"run":                 baseURL + "/api/run",
				"fork":                baseURL + "/api/sessions/fork",
			},
			"skills": skillsList,
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(card)
	}
	mux.HandleFunc("/.well-known/agent-card.json", serveAgentCard)
	mux.HandleFunc("/api/a2a/card", serveAgentCard)

	if opts.MCPOnly {
		server := &http.Server{
			Addr:              addr,
			Handler:           webSecurityMiddleware(mux, authToken),
			ReadHeaderTimeout: 10 * time.Second,
		}
		fmt.Fprintf(errOut, "[uta mcp-http] Streamable HTTP MCP listening at %s/mcp · auth=Bearer %s · tools=%d · project=%s\n",
			baseURL, authToken, mcpSrv.ToolCount(), mcpProjectLabel(app))
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdownCtx)
		}()
		err := server.ListenAndServe()
		if err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	}

	var (
		provMu       sync.Mutex
		provCachedAt time.Time
		provCached   []map[string]any
	)
	const provCacheTTL = 30 * time.Second

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(w, r)
			return
		}
		if qTok := r.URL.Query().Get("token"); qTok != "" && subtle.ConstantTimeCompare([]byte(qTok), []byte(authToken)) == 1 {
			http.SetCookie(w, &http.Cookie{
				Name:     "uta_token",
				Value:    authToken,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(dashWebHTML(app.ProjectName)))
	})

	mux.HandleFunc("/api/events/stream", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: ready\ndata: {\"status\":\"connected\"}\n\n")
		flusher.Flush()

		ch, unsub := hub.subscribe()
		defer unsub()

		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ctx.Done():
				return
			case msg := <-ch:
				_, _ = fmt.Fprintf(w, "event: trajectory\ndata: %s\n\n", msg)
				flusher.Flush()
			case <-keepalive.C:
				_, _ = io.WriteString(w, ": keepalive\n\n")
				flusher.Flush()
			}
		}
	})

	mux.HandleFunc("/api/dash", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		data := collectDashData(app, errOut, 20, 20)
		modeFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
		tagKey := r.URL.Query().Get("tag_key")
		if modeFilter != "" {
			_ = emitDashJSON(w, data, modeFilter, tagKey)
			return
		}
		panes := make(map[string]any, len(paneRegistry))
		for name, spec := range paneRegistry {
			panes[name] = spec.build(data, tagKey)
		}
		for _, name := range panesToRender(data.Profiles, data.Stats) {
			if _, exists := panes[name]; !exists {
				panes[name] = buildGenericPane(data, tagKey, name)
			}
		}
		totalSessions := 0
		for _, ms := range data.Stats {
			if ms != nil {
				totalSessions += ms.TotalSessions
			}
		}
		pendingHITL, _ := hitl.ListPending(app.StateDir)
		envelope := make(map[string]any, len(panes)+2)
		for k, v := range panes {
			envelope[k] = v
		}
		envelope["panes"] = panes
		envelope["summary"] = map[string]any{
			"sessions_total": totalSessions,
			"ideas_total":    len(data.Ideas),
			"alerts_24h":     len(data.Alerts),
			"hitl_pending":   len(pendingHITL),
		}
		_, _ = io.WriteString(w, redactedJSONDump(envelope))
	})

	mux.HandleFunc("/api/modes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		profiles, _ := profile.LoadAll(app.GlobalHome, app.ProjectRoot)
		out := make([]map[string]any, 0, len(profiles))
		for _, p := range profiles {
			out = append(out, map[string]any{
				"name":                p.Name,
				"description":         p.Description,
				"source":              p.Source,
				"allowed_tools":       p.AllowedTools,
				"denied_tools":        p.DeniedTools,
				"token_budget":        p.Policies.TokenBudget,
				"dollar_budget_cents": p.Policies.DollarBudgetCents,
			})
		}
		_ = json.NewEncoder(w).Encode(out)
	})

	mux.HandleFunc("/api/providers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		provMu.Lock()
		if provCached == nil || time.Since(provCachedAt) >= provCacheTTL {
			dets := app.Registry.DetectAll(r.Context())
			rows := make([]map[string]any, 0, len(dets))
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
				rows = append(rows, row)
			}
			provCached = rows
			provCachedAt = time.Now()
		}
		out := provCached
		provMu.Unlock()
		_ = json.NewEncoder(w).Encode(out)
	})

	mux.HandleFunc("/api/sessions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		sessions, err := app.Store.ListSessions(50, 0, "")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if sessions == nil {
			sessions = []store.Session{}
		}
		_, _ = io.WriteString(w, redactedJSONDump(sessions))
	})

	mux.HandleFunc("/api/sessions/detail", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		sessionParam := strings.TrimSpace(r.URL.Query().Get("session"))
		if sessionParam == "" {
			http.Error(w, "missing session query parameter", http.StatusBadRequest)
			return
		}
		resolvedID, err := app.Store.ResolveSessionID(sessionParam)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		sess, err := app.Store.GetSession(resolvedID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		subs, _ := app.Store.SubtaskListBySession(resolvedID, 0, 0)
		events, _ := app.Store.ListEvents(resolvedID, 300, 0)
		checkpoints, _ := app.Store.ListFileCheckpoints(resolvedID)

		finalAnswer := ""
		if sess.FinalAnswerRef != "" && app.Blobs != nil {
			var buf bytes.Buffer
			if gerr := app.Blobs.Get(sess.FinalAnswerRef, &buf); gerr == nil {
				finalAnswer = buf.String()
			}
		}

		subtaskItems := make([]map[string]any, 0, len(subs))
		for _, st := range subs {
			var meta map[string]any
			if st.MetaJSON != "" {
				_ = json.Unmarshal([]byte(st.MetaJSON), &meta)
			}
			item := map[string]any{
				"id":          st.ID,
				"spec_id":     firstNonEmptyStr(st.SpecID, fmt.Sprintf("s%d", st.Ord+1)),
				"ord":         st.Ord,
				"title":       st.Title,
				"worker":      st.Worker,
				"status":      st.Status,
				"result_text": st.ResultText,
				"error":       st.Error,
				"meta":        meta,
			}
			subtaskItems = append(subtaskItems, item)
		}

		var ledgerInfo map[string]any
		if rep, lerr := verifyStoredSession(app.Store, resolvedID, ""); lerr == nil {
			principalID := ""
			surface := ""
			if led, serr := app.Store.LedgerSession(resolvedID); serr == nil {
				principalID = led.PrincipalID
				surface = led.Surface
			}
			ledgerInfo = map[string]any{
				"status":    string(rep.Status),
				"head":      rep.Head,
				"events":    rep.Events,
				"chained":   rep.Chained,
				"principal": principalID,
				"surface":   surface,
			}
		}

		cpFiles := make([]string, 0, len(checkpoints))
		seenCP := map[string]bool{}
		for _, cp := range checkpoints {
			if !seenCP[cp.Path] {
				seenCP[cp.Path] = true
				cpFiles = append(cpFiles, cp.Path)
			}
		}

		detail := map[string]any{
			"session":       sess,
			"final_answer":  finalAnswer,
			"subtasks":      subtaskItems,
			"events":        events,
			"files_touched": cpFiles,
			"ledger":        ledgerInfo,
		}
		_, _ = io.WriteString(w, redactedJSONDump(detail))
	})

	mux.HandleFunc("/api/sessions/fork", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !isSameOriginLocalRequest(r) {
			http.Error(w, "cross-origin request denied", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
		var body struct {
			SessionID     string `json:"session_id"`
			ThroughSpecID string `json:"through_spec_id"`
			Goal          string `json:"goal"`
			Worker        string `json:"worker"`
			Mode          string `json:"mode"`
			DryRun        bool   `json:"dry_run"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sessionParam := strings.TrimSpace(body.SessionID)
		if sessionParam == "" {
			http.Error(w, "session_id is required", http.StatusBadRequest)
			return
		}
		resolvedID, err := app.Store.ResolveSessionID(sessionParam)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}

		forkPlan, statusCode, ferr := planSessionFork(app.Store, app.Blobs, resolvedID, body.ThroughSpecID, body.Goal)
		if ferr != nil {
			http.Error(w, ferr.Error(), statusCode)
			return
		}

		if body.DryRun {
			worker := strings.TrimSpace(body.Worker)
			if worker == "" || worker == "auto" {
				worker = firstNonEmptyStr(forkPlan.ParentSession.Worker, "auto")
			}
			preview := map[string]any{
				"parent_session_id":  resolvedID,
				"through_spec_id":    forkPlan.ThroughSpecID,
				"preserved_subtasks": forkPlan.PreservedItems,
				"rerun_goal":         forkPlan.EffectiveGoal,
				"worker":             worker,
			}
			_, _ = io.WriteString(w, redactedJSONDump(preview))
			return
		}

		dets := app.Registry.DetectAll(r.Context())
		avail := availableProviders(app.Registry.Names(), dets)
		if len(avail) == 0 {
			http.Error(w, "no agent providers detected — run 'uta setup' or 'uta demo'", http.StatusServiceUnavailable)
			return
		}
		worker := strings.TrimSpace(body.Worker)
		if worker == "" || worker == "auto" {
			if forkPlan.ParentSession.Worker != "" && containsString(avail, forkPlan.ParentSession.Worker) {
				worker = forkPlan.ParentSession.Worker
			} else {
				worker = defaultWorker(avail)
			}
		} else if !containsString(avail, worker) {
			http.Error(w, fmt.Sprintf("provider %q is not available", worker), http.StatusBadRequest)
			return
		}

		var selectedMode *profile.MissionProfile
		if explicitMode := strings.TrimSpace(body.Mode); explicitMode != "" && explicitMode != "none" {
			mp, merr := resolveModeByName(app, explicitMode)
			if merr != nil {
				http.Error(w, merr.Error(), http.StatusBadRequest)
				return
			}
			selectedMode = mp
		} else if inheritedMode := strings.TrimSpace(forkPlan.ParentSession.ModeName); inheritedMode != "" && inheritedMode != "none" {
			if mp, merr := resolveModeByName(app, inheritedMode); merr == nil {
				selectedMode = mp
			}
		}

		go func() {
			runCtx, runCancel := context.WithTimeout(ctx, 20*time.Minute)
			defer runCancel()

			bus := trajectory.NewBus()
			sub := bus.Subscribe(256)
			forwardDone := make(chan struct{})
			go func() {
				defer close(forwardDone)
				for ev := range sub {
					hub.broadcast(ev)
				}
			}()

			recorder := trajectory.NewRecorder(app.Store)
			sent := sentinel.NewSentinel(sentinel.Config{
				BudgetWallClock: 20 * time.Minute,
				PublishOnBus:    bus,
				Recorder:        recorder,
				Cancel:          runCancel,
			})
			go sent.Watch(runCtx, bus)

			workdir := app.EffectiveWorkdir("")
			toolGate, tgErr := newToolGate(app, workdir, nil, strings.NewReader(""), io.Discard)
			if tgErr != nil {
				fmt.Fprintf(errOut, "[uta web] fork run refused due to permissions policy error: %v\n", tgErr)
				return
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

			strategy := ""
			if forkPlan.WasDAG || len(forkPlan.PriorOutcomes) > 0 {
				strategy = "dag"
			}
			req := engine.RunRequest{
				Goal:               forkPlan.EffectiveGoal,
				WorkerName:         worker,
				MaxParallel:        4,
				MaxSubtasks:        6,
				SubtaskTimeout:     10 * time.Minute,
				RunTimeout:         20 * time.Minute,
				Workdir:            workdir,
				Env:                app.ProjectSubtaskEnv(),
				HITL:               &hitl.Gate{StateDir: app.StateDir, ForceAsync: true, Stderr: io.Discard},
				ToolGate:           toolGate,
				Strategy:           strategy,
				PreSetSubtasks:     forkPlan.RerunSpecs,
				PriorOutcomes:      forkPlan.PriorOutcomes,
				ResumedFromSession: resolvedID,
			}
			if len(forkPlan.RerunSpecs) == 0 && len(forkPlan.PreservedIDs) > 0 {
				req.ApprovePlan = forkApprovePlanHook(forkPlan.PreservedIDs)
			}
			if selectedMode != nil {
				engine.ApplyProfile(&req, selectedMode)
			}
			_, _ = sup.Run(runCtx, req)
			bus.Shutdown()
			<-forwardDone
		}()

		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, redactedJSONDump(map[string]any{
			"accepted":           true,
			"parent_session_id":  resolvedID,
			"through_spec_id":    forkPlan.ThroughSpecID,
			"preserved_subtasks": forkPlan.PreservedItems,
			"rerun_goal":         forkPlan.EffectiveGoal,
			"worker":             worker,
		}))
	})

	mux.HandleFunc("/api/run", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !isSameOriginLocalRequest(r) {
			http.Error(w, "cross-origin request denied", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
		var body struct {
			Goal   string `json:"goal"`
			Worker string `json:"worker"`
			Mode   string `json:"mode"`
			Direct bool   `json:"direct"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		goal := strings.TrimSpace(body.Goal)
		if goal == "" {
			http.Error(w, "goal is required", http.StatusBadRequest)
			return
		}

		dets := app.Registry.DetectAll(r.Context())
		avail := availableProviders(app.Registry.Names(), dets)
		if len(avail) == 0 {
			http.Error(w, "no agent providers detected — run 'uta setup' or 'uta demo'", http.StatusServiceUnavailable)
			return
		}
		worker := strings.TrimSpace(body.Worker)
		if worker == "" || worker == "auto" {
			worker = defaultWorker(avail)
		} else if !containsString(avail, worker) {
			http.Error(w, fmt.Sprintf("provider %q is not available", worker), http.StatusBadRequest)
			return
		}

		var selectedMode *profile.MissionProfile
		if m := strings.TrimSpace(body.Mode); m != "" && m != "none" {
			mp, merr := resolveModeByName(app, m)
			if merr != nil {
				http.Error(w, merr.Error(), http.StatusBadRequest)
				return
			}
			selectedMode = mp
		}

		go func() {
			runCtx, runCancel := context.WithTimeout(ctx, 20*time.Minute)
			defer runCancel()

			bus := trajectory.NewBus()
			sub := bus.Subscribe(256)
			forwardDone := make(chan struct{})
			go func() {
				defer close(forwardDone)
				for ev := range sub {
					hub.broadcast(ev)
				}
			}()

			recorder := trajectory.NewRecorder(app.Store)
			sent := sentinel.NewSentinel(sentinel.Config{
				BudgetWallClock: 20 * time.Minute,
				PublishOnBus:    bus,
				Recorder:        recorder,
				Cancel:          runCancel,
			})
			go sent.Watch(runCtx, bus)

			workdir := app.EffectiveWorkdir("")
			toolGate, tgErr := newToolGate(app, workdir, nil, strings.NewReader(""), io.Discard)
			if tgErr != nil {
				fmt.Fprintf(errOut, "[uta web] fork run refused due to permissions policy error: %v\n", tgErr)
				return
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
			req := engine.RunRequest{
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
			if body.Direct {
				applyDirectMode(&req)
			}
			if selectedMode != nil {
				engine.ApplyProfile(&req, selectedMode)
			}
			_, _ = sup.Run(runCtx, req)
			bus.Shutdown()
			<-forwardDone
		}()

		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accepted": true,
			"worker":   worker,
			"goal":     goal,
		})
	})

	mux.HandleFunc("/api/hitl/pending", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		pending, err := hitl.ListPending(app.StateDir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if pending == nil {
			pending = []*hitl.Pending{}
		}
		_ = json.NewEncoder(w).Encode(pending)
	})

	mux.HandleFunc("/api/hitl/action", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !isSameOriginLocalRequest(r) {
			http.Error(w, "cross-origin request denied", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req struct {
			SessionID string `json:"session_id"`
			ActionID  string `json:"action_id"`
			Deny      bool   `json:"deny"`
			Reason    string `json:"reason"`
			Option    string `json:"option"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !isSafeHITLID(req.SessionID) || !isSafeHITLID(req.ActionID) {
			http.Error(w, "invalid session_id or action_id", http.StatusBadRequest)
			return
		}
		sessionDir := hitl.SessionDir(app.StateDir, req.SessionID)
		if _, statErr := os.Stat(hitl.PendingPath(sessionDir, req.ActionID)); statErr != nil {
			http.Error(w, "no matching pending HITL request", http.StatusNotFound)
			return
		}
		if req.Deny {
			reason := req.Reason
			if reason == "" {
				reason = "denied via web portal"
			}
			if err := hitl.WriteDenial(sessionDir, req.ActionID, reason); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		} else {
			if err := hitl.WriteApprovalChoice(sessionDir, req.ActionID, strings.TrimSpace(req.Option)); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})

	mux.HandleFunc("/api/replay", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		sessionID := r.URL.Query().Get("session")
		if sessionID == "" {
			http.Error(w, "missing session query parameter", http.StatusBadRequest)
			return
		}
		resolvedID, err := app.Store.ResolveSessionID(sessionID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		events, err := app.Store.ListEvents(resolvedID, 0, 0)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if events == nil {
			events = []store.EventRow{}
		}
		_, _ = io.WriteString(w, redactedJSONDump(events))
	})

	mux.HandleFunc("/api/nebius", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		rep := buildNebiusStatus(app.ProjectRoot, app.GlobalHome)
		_ = json.NewEncoder(w).Encode(rep)
	})

	mux.HandleFunc("/api/skills", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		cat := skills.Discover(app.ProjectRoot, app.GlobalHome)
		_ = json.NewEncoder(w).Encode(cat)
	})

	// No global WriteTimeout so long-lived /api/events/stream SSE connections stay open.
	server := &http.Server{
		Addr:              addr,
		Handler:           webSecurityMiddleware(mux, authToken),
		ReadHeaderTimeout: 10 * time.Second,
	}

	authURL := baseURL + "/?token=" + authToken
	fmt.Fprintf(errOut, "[uta web] dashboard server listening at %s · mcp=%s/mcp · a2a=%s/.well-known/agent-card.json · version=%s · project=%s\n",
		authURL, baseURL, baseURL, ver, mcpProjectLabel(app))

	if opts.OpenBrowser {
		go func() {
			time.Sleep(150 * time.Millisecond)
			openURLInBrowser(authURL)
		}()
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	err := server.ListenAndServe()
	if err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

type sessionForkMeta struct {
	ResultRef    string       `json:"result_ref"`
	Needs        []string     `json:"needs"`
	FilesTouched []string     `json:"files_touched"`
	Gate         *engine.Gate `json:"gate"`
	Isolation    string       `json:"isolation"`
	TimeoutNS    int64        `json:"timeout_ns"`
}

type sessionForkPlan struct {
	ParentSession  store.Session
	ThroughSpecID  string
	EffectiveGoal  string
	PriorOutcomes  []engine.SubtaskOutcome
	PreservedItems []map[string]any
	PreservedIDs   []string
	RerunSpecs     []engine.SubtaskSpec
	WasDAG         bool
}

func isCompletedSubtaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "ok", "done":
		return true
	default:
		return false
	}
}

func planSessionFork(st *store.Store, blobs *store.Blobs, resolvedID, throughSpecID, goalOverride string) (sessionForkPlan, int, error) {
	var out sessionForkPlan
	sess, err := st.GetSession(resolvedID)
	if err != nil {
		return out, http.StatusNotFound, err
	}
	subs, err := st.SubtaskListBySession(resolvedID, 0, 0)
	if err != nil {
		return out, http.StatusInternalServerError, err
	}

	throughSpecID = strings.TrimSpace(throughSpecID)
	out.ParentSession = sess
	out.ThroughSpecID = throughSpecID

	specIDs := make([]string, len(subs))
	metas := make([]sessionForkMeta, len(subs))
	bySpec := make(map[string]int, len(subs))
	for i, sub := range subs {
		sid := firstNonEmptyStr(sub.SpecID, fmt.Sprintf("s%d", sub.Ord+1))
		specIDs[i] = sid
		bySpec[sid] = i
		if strings.TrimSpace(sub.MetaJSON) != "" {
			_ = json.Unmarshal([]byte(sub.MetaJSON), &metas[i])
		}
		if len(metas[i].Needs) > 0 || metas[i].Gate != nil {
			out.WasDAG = true
		}
	}

	preservedSet := make(map[string]bool, len(subs))
	if throughSpecID != "" {
		targetIdx, ok := bySpec[throughSpecID]
		if !ok {
			for i, sub := range subs {
				if sub.ID == throughSpecID {
					targetIdx = i
					throughSpecID = specIDs[i]
					out.ThroughSpecID = throughSpecID
					ok = true
					break
				}
			}
		}
		if !ok {
			return out, http.StatusBadRequest, fmt.Errorf("subtask %q not found in session %s", throughSpecID, resolvedID)
		}

		// Collect transitive `needs` ancestors of throughSpecID so out-of-ord
		// upstream dependencies are always included in the preserved closure.
		ancestors := map[string]bool{specIDs[targetIdx]: true}
		queue := []string{specIDs[targetIdx]}
		for len(queue) > 0 {
			curr := queue[0]
			queue = queue[1:]
			if idx, exists := bySpec[curr]; exists {
				for _, dep := range metas[idx].Needs {
					if !ancestors[dep] {
						ancestors[dep] = true
						queue = append(queue, dep)
					}
				}
			}
		}

		targetOrd := subs[targetIdx].Ord
		for i, sub := range subs {
			if !isCompletedSubtaskStatus(sub.Status) {
				continue
			}
			if sub.Ord <= targetOrd || ancestors[specIDs[i]] {
				preservedSet[specIDs[i]] = true
			}
		}
	} else {
		for i, sub := range subs {
			if isCompletedSubtaskStatus(sub.Status) {
				preservedSet[specIDs[i]] = true
			}
		}
	}

	// Ensure dependency closure: any node depending on an unpreserved node
	// cannot be preserved and must re-run.
	for changed := true; changed; {
		changed = false
		for i := range subs {
			sid := specIDs[i]
			if !preservedSet[sid] {
				continue
			}
			for _, dep := range metas[i].Needs {
				if _, known := bySpec[dep]; known && !preservedSet[dep] {
					delete(preservedSet, sid)
					changed = true
					break
				}
			}
		}
	}

	out.PriorOutcomes = make([]engine.SubtaskOutcome, 0, len(preservedSet))
	out.PreservedItems = make([]map[string]any, 0, len(preservedSet))
	out.PreservedIDs = make([]string, 0, len(preservedSet))
	for i, sub := range subs {
		sid := specIDs[i]
		if !preservedSet[sid] {
			continue
		}
		resText := sub.ResultText
		if metas[i].ResultRef != "" && blobs != nil {
			var buf bytes.Buffer
			if berr := blobs.Get(metas[i].ResultRef, &buf); berr == nil && buf.Len() > 0 {
				resText = buf.String()
			}
		}
		out.PriorOutcomes = append(out.PriorOutcomes, engine.SubtaskOutcome{
			ID:     sid,
			Title:  sub.Title,
			Worker: sub.Worker,
			Result: resText,
		})
		out.PreservedItems = append(out.PreservedItems, map[string]any{
			"spec_id": sid,
			"title":   sub.Title,
			"worker":  sub.Worker,
			"result":  resText,
		})
		out.PreservedIDs = append(out.PreservedIDs, sid)
	}

	trimmedGoal := strings.TrimSpace(goalOverride)
	out.EffectiveGoal = firstNonEmptyStr(trimmedGoal, sess.Goal)
	goalChanged := trimmedGoal != "" && trimmedGoal != sess.Goal

	// When keeping the original goal and remaining subtasks exist with stored
	// prompt blobs, re-execute those exact remaining DAG nodes directly.
	if !goalChanged && blobs != nil {
		var rerun []engine.SubtaskSpec
		rerunSet := map[string]bool{}
		allPromptsOK := true
		for i, sub := range subs {
			sid := specIDs[i]
			if preservedSet[sid] {
				continue
			}
			if strings.TrimSpace(sub.PromptRef) == "" {
				allPromptsOK = false
				break
			}
			var pbuf bytes.Buffer
			if perr := blobs.Get(sub.PromptRef, &pbuf); perr != nil || strings.TrimSpace(pbuf.String()) == "" {
				allPromptsOK = false
				break
			}
			spec := engine.SubtaskSpec{
				ID:           sid,
				Title:        sub.Title,
				Prompt:       pbuf.String(),
				Worker:       sub.Worker,
				FilesTouched: metas[i].FilesTouched,
				Gate:         metas[i].Gate,
				Isolation:    metas[i].Isolation,
				Needs:        metas[i].Needs,
			}
			if metas[i].TimeoutNS > 0 {
				spec.Timeout = time.Duration(metas[i].TimeoutNS)
			}
			rerunSet[sid] = true
			rerun = append(rerun, spec)
		}
		if allPromptsOK && len(rerun) > 0 {
			for i := range rerun {
				if len(rerun[i].Needs) == 0 {
					continue
				}
				var activeNeeds, priorNeeds []string
				for _, dep := range rerun[i].Needs {
					switch {
					case rerunSet[dep]:
						activeNeeds = append(activeNeeds, dep)
					case preservedSet[dep]:
						priorNeeds = append(priorNeeds, dep)
					}
				}
				rerun[i].Needs = activeNeeds
				rerun[i].PriorNeeds = priorNeeds
			}
			out.RerunSpecs = rerun
		}
	}

	return out, http.StatusOK, nil
}

func forkApprovePlanHook(preservedIDs []string) func(context.Context, engine.Plan) (engine.Plan, error) {
	preservedSet := make(map[string]bool, len(preservedIDs))
	for _, id := range preservedIDs {
		preservedSet[id] = true
	}
	return func(_ context.Context, p engine.Plan) (engine.Plan, error) {
		rename := map[string]string{}
		for i := range p.Subtasks {
			id := p.Subtasks[i].ID
			if preservedSet[id] {
				newID := "fork-" + id
				rename[id] = newID
				p.Subtasks[i].ID = newID
			}
		}
		planSet := make(map[string]bool, len(p.Subtasks))
		for _, s := range p.Subtasks {
			planSet[s.ID] = true
		}
		for i := range p.Subtasks {
			var activeNeeds, priorNeeds []string
			priorNeeds = append(priorNeeds, p.Subtasks[i].PriorNeeds...)
			for _, dep := range p.Subtasks[i].Needs {
				if mapped, ok := rename[dep]; ok && planSet[mapped] {
					activeNeeds = append(activeNeeds, mapped)
				} else if planSet[dep] {
					activeNeeds = append(activeNeeds, dep)
				} else if preservedSet[dep] {
					priorNeeds = append(priorNeeds, dep)
				}
			}
			if len(activeNeeds) == 0 && len(priorNeeds) == 0 {
				priorNeeds = append(priorNeeds, preservedIDs...)
			}
			p.Subtasks[i].Needs = activeNeeds
			p.Subtasks[i].PriorNeeds = priorNeeds
		}
		return p, nil
	}
}

func dashWebHTML(projectName string) string {
	proj := projectName
	if proj == "" {
		proj = "Global Scope"
	}
	ver, _, _ := version.Resolved()
	if ver == "" {
		ver = "0.14.0"
	}
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>uta — AI Director Mission Control</title>
  <style>
    :root {
      --bg: #090c10;
      --panel-bg: #11161d;
      --card-bg: #161c24;
      --border: #232c3b;
      --text: #e6edf3;
      --text-muted: #8b949e;
      --mint: #5cffa8;
      --purple: #7c5cff;
      --blue: #38bdf8;
      --amber: #fbbf24;
      --danger: #f85149;
      --font-sans: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
      --font-mono: "JetBrains Mono", "Fira Code", monospace;
    }
    * { box-sizing: border-box; margin: 0; padding: 0; }
    body {
      font-family: var(--font-sans);
      background: var(--bg);
      color: var(--text);
      line-height: 1.5;
      padding: 24px;
      min-height: 100vh;
    }
    header {
      display: flex;
      justify-content: space-between;
      align-items: center;
      padding-bottom: 18px;
      border-bottom: 1px solid var(--border);
      margin-bottom: 20px;
      flex-wrap: wrap;
      gap: 12px;
    }
    .logo-group { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; }
    .logo { font-weight: 700; font-size: 1.35rem; color: #fff; letter-spacing: -0.02em; display: flex; align-items: center; gap: 10px; }
    .pulse { width: 9px; height: 9px; border-radius: 50%%; background: var(--mint); display: inline-block; box-shadow: 0 0 10px var(--mint); }
    .badge { background: rgba(124, 92, 255, 0.12); border: 1px solid rgba(124, 92, 255, 0.3); padding: 4px 10px; border-radius: 6px; font-size: 0.78rem; font-family: var(--font-mono); color: var(--purple); }
    .badge-scope { background: #1c2333; border: 1px solid var(--border); color: var(--text-muted); }
    .badge-sse { background: rgba(92, 255, 168, 0.1); border: 1px solid rgba(92, 255, 168, 0.3); color: var(--mint); }
    .meta-time { font-family: var(--font-mono); font-size: 0.78rem; color: var(--text-muted); }

    /* Launch Bar */
    .launch-bar {
      display: flex;
      gap: 10px;
      background: var(--panel-bg);
      border: 1px solid var(--border);
      border-radius: 8px;
      padding: 12px 14px;
      margin-bottom: 20px;
      flex-wrap: wrap;
      align-items: center;
    }
    .launch-input {
      flex: 1;
      min-width: 240px;
      background: #0c1017;
      border: 1px solid var(--border);
      color: var(--text);
      padding: 8px 12px;
      border-radius: 6px;
      font-size: 0.88rem;
    }
    .launch-select {
      background: #0c1017;
      border: 1px solid var(--border);
      color: var(--text);
      padding: 8px 10px;
      border-radius: 6px;
      font-size: 0.82rem;
      font-family: var(--font-mono);
    }
    .btn {
      background: rgba(92, 255, 168, 0.14);
      border: 1px solid rgba(92, 255, 168, 0.38);
      color: var(--mint);
      padding: 8px 16px;
      border-radius: 6px;
      font-size: 0.84rem;
      font-weight: 600;
      cursor: pointer;
      font-family: var(--font-mono);
    }
    .btn:hover { background: rgba(92, 255, 168, 0.24); }
    .btn-danger {
      background: rgba(248, 81, 73, 0.14);
      border-color: rgba(248, 81, 73, 0.38);
      color: var(--danger);
    }

    /* HITL Inbox */
    .hitl-banner {
      display: none;
      background: rgba(251, 191, 36, 0.08);
      border: 1px solid rgba(251, 191, 36, 0.4);
      border-radius: 8px;
      padding: 16px;
      margin-bottom: 20px;
    }
    .hitl-banner.visible { display: block; }
    .hitl-item {
      display: flex;
      justify-content: space-between;
      align-items: center;
      gap: 14px;
      padding: 10px 0;
      border-bottom: 1px solid rgba(251, 191, 36, 0.18);
      flex-wrap: wrap;
    }
    .hitl-item:last-child { border-bottom: none; }

    /* Nav Tabs */
    .tabs { display: flex; gap: 8px; margin-bottom: 20px; border-bottom: 1px solid var(--border); padding-bottom: 12px; overflow-x: auto; }
    .tab-btn { background: transparent; border: 1px solid transparent; color: var(--text-muted); padding: 7px 14px; border-radius: 6px; font-size: 0.85rem; font-weight: 500; cursor: pointer; transition: all 0.15s ease; white-space: nowrap; }
    .tab-btn:hover { color: var(--text); background: rgba(255,255,255,0.03); }
    .tab-btn.active { color: var(--mint); background: rgba(92, 255, 168, 0.08); border-color: rgba(92, 255, 168, 0.25); }

    /* Key Stats Grid */
    .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 14px; margin-bottom: 20px; }
    .card { background: var(--card-bg); border: 1px solid var(--border); border-radius: 8px; padding: 16px; position: relative; overflow: hidden; }
    .card::before { content: ""; position: absolute; top: 0; left: 0; right: 0; height: 2px; background: linear-gradient(90deg, var(--purple), var(--mint)); opacity: 0.6; }
    .card h3 { font-size: 0.75rem; text-transform: uppercase; letter-spacing: 0.08em; color: var(--text-muted); margin-bottom: 6px; font-family: var(--font-mono); }
    .card .value { font-size: 1.85rem; font-weight: 700; color: #fff; font-family: var(--font-mono); }
    .card .subtext { font-size: 0.75rem; color: var(--text-muted); margin-top: 4px; }

    /* Tables & Panels */
    .section-panel { background: var(--panel-bg); border: 1px solid var(--border); border-radius: 8px; padding: 20px; margin-bottom: 24px; }
    .section-head { display: flex; justify-content: space-between; align-items: center; margin-bottom: 16px; flex-wrap: wrap; gap: 10px; }
    .section-title { font-size: 1rem; font-weight: 600; color: #fff; display: flex; align-items: center; gap: 8px; }
    .section-title span { color: var(--mint); font-family: var(--font-mono); font-size: 0.85rem; }

    table { width: 100%%; border-collapse: collapse; font-size: 0.88rem; }
    th, td { text-align: left; padding: 11px 14px; border-bottom: 1px solid var(--border); }
    th { color: var(--text-muted); font-weight: 600; font-size: 0.75rem; font-family: var(--font-mono); text-transform: uppercase; letter-spacing: 0.05em; background: rgba(0,0,0,0.2); }
    tr.clickable-row { cursor: pointer; }
    tr.clickable-row:hover td { background: rgba(92, 255, 168, 0.04); }
    code { font-family: var(--font-mono); font-size: 0.82rem; color: var(--blue); background: rgba(56, 189, 248, 0.08); padding: 2px 6px; border-radius: 4px; }

    .status { display: inline-block; padding: 2px 8px; border-radius: 6px; font-size: 0.72rem; font-weight: 600; font-family: var(--font-mono); text-transform: uppercase; }
    .status-completed, .status-ok, .status-verified { background: rgba(92, 255, 168, 0.12); color: var(--mint); border: 1px solid rgba(92, 255, 168, 0.3); }
    .status-running { background: rgba(56, 189, 248, 0.12); color: var(--blue); border: 1px solid rgba(56, 189, 248, 0.3); }
    .status-failed, .status-broken { background: rgba(248, 81, 73, 0.12); color: var(--danger); border: 1px solid rgba(248, 81, 73, 0.3); }
    .status-partial, .status-unchained { background: rgba(251, 191, 36, 0.12); color: var(--amber); border: 1px solid rgba(251, 191, 36, 0.3); }

    /* DAG Inspector Drawer */
    .inspector { display: none; background: #0d1218; border: 1px solid rgba(92, 255, 168, 0.28); border-radius: 8px; padding: 20px; margin-bottom: 24px; }
    .inspector.visible { display: block; }
    .dag-lanes { display: grid; grid-template-columns: repeat(auto-fit, minmax(260px, 1fr)); gap: 12px; margin: 14px 0; }
    .dag-node { background: var(--card-bg); border: 1px solid var(--border); border-radius: 8px; padding: 14px; }
    .dag-node-head { display: flex; justify-content: space-between; align-items: center; margin-bottom: 8px; gap: 8px; }
    .answer-box { background: #080b0f; border: 1px solid var(--border); border-radius: 6px; padding: 14px; font-family: var(--font-mono); font-size: 0.82rem; white-space: pre-wrap; max-height: 300px; overflow-y: auto; margin-top: 12px; color: var(--text); }

    /* Provider Grid */
    .providers-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(260px, 1fr)); gap: 14px; }
    .prov-card { background: var(--card-bg); border: 1px solid var(--border); border-radius: 8px; padding: 16px; }
    .prov-head { display: flex; justify-content: space-between; align-items: center; margin-bottom: 10px; }
    .prov-name { font-weight: 700; font-size: 1rem; color: #fff; font-family: var(--font-mono); }
    .prov-ver { font-size: 0.78rem; font-family: var(--font-mono); color: var(--text-muted); }
    .prov-caps { display: flex; flex-wrap: wrap; gap: 4px; margin-top: 10px; }
    .cap-pill { font-size: 0.7rem; font-family: var(--font-mono); background: rgba(124, 92, 255, 0.1); color: var(--purple); border: 1px solid rgba(124, 92, 255, 0.25); padding: 2px 6px; border-radius: 4px; }

    /* Features / Modes Cards */
    .modes-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(240px, 1fr)); gap: 14px; }
    .mode-card { background: var(--card-bg); border: 1px solid var(--border); border-radius: 8px; padding: 16px; }
    .mode-tag { font-family: var(--font-mono); font-size: 0.7rem; color: var(--mint); letter-spacing: 0.08em; text-transform: uppercase; margin-bottom: 6px; }
    .mode-h { font-size: 0.95rem; font-weight: 600; color: #fff; margin-bottom: 8px; }
    .mode-desc { font-size: 0.8rem; color: var(--text-muted); line-height: 1.45; }

    /* Command Cheat Sheet */
    .cmd-list { display: grid; grid-template-columns: repeat(auto-fit, minmax(320px, 1fr)); gap: 12px; }
    .cmd-item { background: #0c1017; border: 1px solid var(--border); border-radius: 6px; padding: 12px; }
    .cmd-title { font-size: 0.82rem; font-weight: 600; color: var(--mint); margin-bottom: 4px; font-family: var(--font-mono); }
    .cmd-desc { font-size: 0.78rem; color: var(--text-muted); margin-bottom: 8px; }
    .cmd-code { font-family: var(--font-mono); font-size: 0.8rem; color: var(--text); background: rgba(0,0,0,0.4); padding: 6px 10px; border-radius: 4px; display: block; overflow-x: auto; border: 1px solid rgba(255,255,255,0.05); }

    .tab-content { display: none; }
    .tab-content.active { display: block; }
  </style>
</head>
<body>
  <header>
    <div class="logo-group">
      <div class="logo">
        <span class="pulse"></span> uta dashboard
      </div>
      <span class="badge">%s</span>
      <span class="badge badge-scope">v%s · AI Director</span>
      <span class="badge badge-sse" id="sse-badge">SSE Connecting...</span>
    </div>
    <div class="meta-time" id="last-updated">Updating...</div>
  </header>

  <div class="launch-bar">
    <input id="launch-goal" class="launch-input" type="text" placeholder="Unleash a new AI Director mission (DAG decomposition + worktree isolation)..." />
    <select id="launch-worker" class="launch-select">
      <option value="auto">worker: auto</option>
    </select>
    <select id="launch-mode" class="launch-select">
      <option value="default">mode: default</option>
      <option value="dev">mode: dev</option>
      <option value="audit">mode: audit</option>
      <option value="research">mode: research</option>
      <option value="ops">mode: ops</option>
    </select>
    <button class="btn" onclick="launchMission()">Unleash Mission</button>
  </div>

  <div id="hitl-banner" class="hitl-banner">
    <div class="section-title" style="color: var(--amber); margin-bottom: 8px;">⚠ Human-in-the-Loop Signatures Awaiting Approval</div>
    <div id="hitl-list"></div>
  </div>

  <div class="grid">
    <div class="card">
      <h3>Recorded Sessions</h3>
      <div class="value" id="stat-sessions">0</div>
      <div class="subtext" id="stat-sessions-sub">Hash-chained SQLite ledger</div>
    </div>
    <div class="card">
      <h3>Detected Providers</h3>
      <div class="value" id="stat-providers">0</div>
      <div class="subtext" id="stat-providers-sub">Scanning local CLIs &amp; API keys</div>
    </div>
    <div class="card">
      <h3>Sentinel Alerts (24h)</h3>
      <div class="value" id="stat-alerts">0</div>
      <div class="subtext" id="stat-alerts-sub">Pre-execution policy &amp; anomaly monitor</div>
    </div>
    <div class="card">
      <h3>Ideas Backlog</h3>
      <div class="value" id="stat-ideas">0</div>
      <div class="subtext" id="stat-ideas-sub">Autonomous improvement queue</div>
    </div>
  </div>

  <div id="session-inspector" class="inspector">
    <div class="section-head">
      <div class="section-title" id="insp-title">Session DAG Waterfall</div>
      <button class="tab-btn" onclick="closeInspector()">Close ✕</button>
    </div>
    <div id="insp-meta" style="font-size: 0.82rem; color: var(--text-muted); margin-bottom: 10px;"></div>
    <div id="insp-dag" class="dag-lanes"></div>
    <div id="insp-answer"></div>
  </div>

  <div class="tabs">
    <button class="tab-btn active" onclick="switchTab('sessions')">Sessions &amp; DAG Trajectories</button>
    <button class="tab-btn" onclick="switchTab('providers')">Agent Providers</button>
    <button class="tab-btn" onclick="switchTab('modes')">Mission Modes</button>
    <button class="tab-btn" onclick="switchTab('commands')">CLI &amp; Protocol Endpoints</button>
  </div>

  <!-- Tab 1: Sessions -->
  <div id="tab-sessions" class="tab-content active">
    <div class="section-panel">
      <div class="section-head">
        <div class="section-title"><span>/</span> Recent Orchestration Sessions <small style="color:var(--text-muted);font-weight:400;">(click any row to inspect DAG &amp; ledger seal)</small></div>
      </div>
      <table>
        <thead>
          <tr>
            <th>Session ID</th>
            <th>Goal</th>
            <th>Worker</th>
            <th>Status</th>
            <th>Mode</th>
          </tr>
        </thead>
        <tbody id="sessions-table">
          <tr><td colspan="5" style="text-align: center; color: var(--text-muted);">Loading sessions...</td></tr>
        </tbody>
      </table>
    </div>
  </div>

  <!-- Tab 2: Providers -->
  <div id="tab-providers" class="tab-content">
    <div class="section-panel">
      <div class="section-head">
        <div class="section-title"><span>/</span> Detected Agent Providers (CLI &amp; API)</div>
      </div>
      <div class="providers-grid" id="providers-grid">
        <div style="color: var(--text-muted);">Scanning installed providers...</div>
      </div>
    </div>
  </div>

  <!-- Tab 3: Modes -->
  <div id="tab-modes" class="tab-content">
    <div class="section-panel">
      <div class="section-head">
        <div class="section-title"><span>/</span> Active Mission Profiles (Embedded + Workspace Overrides)</div>
      </div>
      <div class="modes-grid" id="modes-grid">
        <div style="color: var(--text-muted);">Loading mission profiles...</div>
      </div>
    </div>
  </div>

  <!-- Tab 4: Commands -->
  <div id="tab-commands" class="tab-content">
    <div class="section-panel">
      <div class="section-head">
        <div class="section-title"><span>/</span> CLI Workflows &amp; Interop Protocols (MCP · ACP · A2A)</div>
      </div>
      <div class="cmd-list">
        <div class="cmd-item">
          <div class="cmd-title">uta demo</div>
          <div class="cmd-desc">Zero-API-key 15-second AI Director tour recording a verifiable hash-chained session.</div>
          <span class="cmd-code">uta demo</span>
        </div>
        <div class="cmd-item">
          <div class="cmd-title">uta run --plan --auto-isolate</div>
          <div class="cmd-desc">Interactive Director Plan Studio + automatic git worktree isolation on parallel edits.</div>
          <span class="cmd-code">uta run -g "add rate limiting" --plan --auto-isolate</span>
        </div>
        <div class="cmd-item">
          <div class="cmd-title">uta serve --acp</div>
          <div class="cmd-desc">Native Agent Client Protocol server for Zed, JetBrains, Neovim, and VS Code.</div>
          <span class="cmd-code">uta serve --print-mcp-config zed</span>
        </div>
        <div class="cmd-item">
          <div class="cmd-title">Streamable HTTP MCP &amp; A2A Card</div>
          <div class="cmd-desc">Live HTTP JSON-RPC MCP endpoint at /mcp and A2A discovery card at /.well-known/agent-card.json.</div>
          <span class="cmd-code">curl -s http://127.0.0.1:8080/.well-known/agent-card.json</span>
        </div>
        <div class="cmd-item">
          <div class="cmd-title">uta shell</div>
          <div class="cmd-desc">Persistent interactive REPL with Tab completion, bracketed paste, /studio, and @agent routing.</div>
          <span class="cmd-code">uta shell</span>
        </div>
        <div class="cmd-item">
          <div class="cmd-title">uta ledger verify</div>
          <div class="cmd-desc">Cryptographic SHA-256 hash-chain tamper verification across recorded trajectories.</div>
          <span class="cmd-code">uta ledger verify --all</span>
        </div>
      </div>
    </div>
  </div>

  <script>
    let activeSessionId = null;

    function esc(s) {
      return String(s == null ? '' : s)
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;')
        .replace(/"/g, '&quot;')
        .replace(/'/g, '&#39;');
    }

    function switchTab(tabId) {
      document.querySelectorAll('.tab-btn').forEach(btn => btn.classList.remove('active'));
      document.querySelectorAll('.tab-content').forEach(c => c.classList.remove('active'));
      const targetBtn = Array.from(document.querySelectorAll('.tab-btn')).find(b => (b.getAttribute('onclick') || '').includes("'" + tabId + "'"));
      if (targetBtn) targetBtn.classList.add('active');
      const content = document.getElementById('tab-' + tabId);
      if (content) content.classList.add('active');
    }

    async function launchMission() {
      const input = document.getElementById('launch-goal');
      const goal = (input.value || '').trim();
      if (!goal) return;
      const worker = document.getElementById('launch-worker').value;
      const mode = document.getElementById('launch-mode').value;
      input.value = '';
      try {
        const res = await fetch('/api/run', {
          method: 'POST',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify({goal, worker, mode})
        });
        if (!res.ok) {
          alert('Launch failed: ' + await res.text());
          return;
        }
        setTimeout(fetchDash, 250);
      } catch (e) {
        alert('Launch error: ' + e);
      }
    }

    async function resolveHITL(sessionId, actionId, deny, optionVal) {
      let reason = '';
      if (deny) {
        reason = prompt('Reason for denial (optional):', 'denied via Mission Control') || 'denied via Mission Control';
      }
      await fetch('/api/hitl/action', {
        method: 'POST',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify({session_id: sessionId, action_id: actionId, deny: !!deny, reason: reason, option: optionVal || ''})
      });
      fetchHITL();
    }

    async function fetchHITL() {
      try {
        const res = await fetch('/api/hitl/pending');
        const list = await res.json();
        const banner = document.getElementById('hitl-banner');
        const box = document.getElementById('hitl-list');
        if (!list || list.length === 0) {
          banner.classList.remove('visible');
          box.innerHTML = '';
          return;
        }
        banner.classList.add('visible');
        box.innerHTML = list.map(p => {
          const sid = esc(p.session_id || '');
          const aid = esc(p.action_id || '');
          let actions = '';
          if (p.options && p.options.length > 0) {
            actions = p.options.map(opt =>
              '<button class="btn" data-action="hitl" data-session-id="' + sid + '" data-action-id="' + aid + '" data-deny="false" data-choice="' + esc(opt) + '">' + esc(opt) + '</button>'
            ).join(' ');
          } else {
            actions = '<button class="btn" data-action="hitl" data-session-id="' + sid + '" data-action-id="' + aid + '" data-deny="false" data-choice="">Approve</button>';
          }
          actions += ' <button class="btn btn-danger" data-action="hitl" data-session-id="' + sid + '" data-action-id="' + aid + '" data-deny="true" data-choice="">Deny</button>';
          return '<div class="hitl-item">' +
            '<div><code>' + sid.substring(0, 8) + '</code> · <strong>' + esc(p.action || 'gate') + '</strong> (' + esc(p.severity || 'medium') + ')<br/>' +
            '<span style="font-size:0.84rem;color:var(--text);">' + esc(p.prompt || '') + '</span></div>' +
            '<div>' + actions + '</div>' +
          '</div>';
        }).join('');
      } catch (e) {}
    }

    function closeInspector() {
      activeSessionId = null;
      document.getElementById('session-inspector').classList.remove('visible');
    }

    async function forkFromNode(sessionId, specId) {
      const revised = prompt('Optional revised goal / instruction after [' + specId + '] (leave empty to keep original goal):', '');
      if (revised === null) return;
      const workerEl = document.getElementById('launch-worker');
      const worker = (workerEl && workerEl.value) ? workerEl.value : 'auto';
      try {
        const res = await fetch('/api/sessions/fork', {
          method: 'POST',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify({
            session_id: sessionId,
            through_spec_id: specId,
            goal: revised.trim(),
            worker: worker,
            dry_run: false
          })
        });
        if (!res.ok) {
          alert('Fork failed: ' + await res.text());
          return;
        }
        setTimeout(fetchDash, 250);
      } catch (e) {
        alert('Fork error: ' + e);
      }
    }

    async function inspectSession(id) {
      activeSessionId = id;
      try {
        const res = await fetch('/api/sessions/detail?session=' + encodeURIComponent(id));
        if (!res.ok) return;
        const d = await res.json();
        const el = document.getElementById('session-inspector');
        el.classList.add('visible');
        const s = d.session || {};
        const led = d.ledger || {};
        const ledStatus = (led.status || 'unchained').toLowerCase();
        const headShort = led.head ? led.head.substring(0, 12) : 'n/a';
        document.getElementById('insp-title').innerHTML =
          '<span>/</span> Session <code>' + esc((s.id || '').substring(0, 8)) + '</code> · ' + esc(s.goal || '');
        document.getElementById('insp-meta').innerHTML =
          'Ledger Seal: <span class="status status-' + esc(ledStatus) + '">' + esc(ledStatus) + '</span> ' +
          '<code>head=' + esc(headShort) + '</code> · events=' + esc(d.events ? d.events.length : 0) +
          (led.principal ? ' · principal=' + esc(led.principal) : '') +
          (d.files_touched && d.files_touched.length ? ' · files=' + esc(d.files_touched.join(', ')) : '');

        const subs = d.subtasks || [];
        document.getElementById('insp-dag').innerHTML = subs.map(st => {
          const m = st.meta || {};
          const needs = (m.needs && m.needs.length) ? ' ← needs: ' + esc(m.needs.join(', ')) : '';
          const gate = m.gate_cmd ? '<div style="font-size:0.75rem;color:var(--mint);margin-top:6px;">gate: <code>' + esc(m.gate_cmd) + '</code></div>' : '';
          const tok = ((m.tokens_in || 0) + (m.tokens_out || 0));
          const usd = m.exact_usd || m.usd || (m.usd_cents ? m.usd_cents / 100 : 0);
          const costLine = (tok || usd) ? '<div style="font-size:0.74rem;color:var(--text-muted);margin-top:6px;">' + tok + ' tok' + (usd ? ' · ~$' + Number(usd).toFixed(4) : '') + '</div>' : '';
          const stLower = String(st.status || '').toLowerCase();
          const isDone = stLower === 'completed' || stLower === 'ok' || stLower === 'done';
          const forkBtn = isDone
            ? '<div style="margin-top:10px;"><button class="btn" style="padding:4px 10px;font-size:0.74rem;" data-action="fork" data-session-id="' + esc(s.id || id) + '" data-spec-id="' + esc(st.spec_id) + '">⑂ Fork from here</button></div>'
            : '';
          return '<div class="dag-node">' +
            '<div class="dag-node-head"><code>[' + esc(st.spec_id) + '] @' + esc(st.worker || s.worker || '-') + '</code>' +
            '<span class="status status-' + esc(st.status || 'unknown') + '">' + esc(st.status || 'unknown') + '</span></div>' +
            '<div style="font-weight:600;font-size:0.88rem;">' + esc(st.title || st.spec_id) + '<span style="color:var(--text-muted);font-weight:400;">' + needs + '</span></div>' +
            gate + costLine +
            (st.result_text ? '<div style="font-size:0.78rem;color:var(--text-muted);margin-top:8px;">' + esc(st.result_text.substring(0, 220)) + '</div>' : '') +
            forkBtn +
          '</div>';
        }).join('') || '<div style="color:var(--text-muted);">No subtasks recorded yet.</div>';

        document.getElementById('insp-answer').innerHTML = d.final_answer
          ? '<div style="font-size:0.8rem;color:var(--mint);font-family:var(--font-mono);margin-top:6px;">Synthesized Final Output</div><div class="answer-box">' + esc(d.final_answer) + '</div>'
          : '';
      } catch (e) {}
    }

    async function fetchModes() {
      try {
        const res = await fetch('/api/modes');
        const modes = await res.json();
        if (!Array.isArray(modes) || modes.length === 0) return;
        document.getElementById('modes-grid').innerHTML = modes.map((m, idx) => {
          const allow = (m.allowed_tools && m.allowed_tools.length) ? 'allow: ' + m.allowed_tools.join(', ') : 'allow: policy default';
          const deny = (m.denied_tools && m.denied_tools.length) ? ' · deny: ' + m.denied_tools.join(', ') : '';
          return '<div class="mode-card">' +
            '<div class="mode-tag">Mode 0' + (idx + 1) + ' · ' + esc((m.name || '').toUpperCase()) + '</div>' +
            '<div class="mode-h">' + esc(m.name) + '</div>' +
            '<div class="mode-desc">' + esc(m.description || '') + '</div>' +
            '<div style="margin-top:10px;font-size:0.74rem;font-family:var(--font-mono);color:var(--purple);">' + esc(allow + deny) + '</div>' +
          '</div>';
        }).join('');
      } catch (e) {}
    }

    async function fetchDash() {
      try {
        const [res, sRes, pRes] = await Promise.all([
          fetch('/api/dash'),
          fetch('/api/sessions'),
          fetch('/api/providers')
        ]);
        const data = await res.json();
        const sessions = await sRes.json();
        const providers = await pRes.json();

        let alertCount = (data.summary && data.summary.alerts_24h) || 0;
        let ideaCount = (data.summary && data.summary.ideas_total) || 0;
        let sessionCount = (data.summary && data.summary.sessions_total) || (sessions ? sessions.length : 0);

        document.getElementById('stat-sessions').innerText = sessionCount;
        document.getElementById('stat-ideas').innerText = ideaCount;
        document.getElementById('stat-alerts').innerText = alertCount;
        document.getElementById('stat-alerts-sub').innerText = alertCount === 0 ? 'Zero policy violations' : alertCount + ' alert(s) recorded';

        let sessionsHtml = '';
        if (sessions && sessions.length > 0) {
          const running = sessions.filter(s => s.status === 'running').length;
          document.getElementById('stat-sessions-sub').innerText = running > 0 ? (running + ' active · SHA-256 hash-chained') : 'SHA-256 hash-chained in SQLite';
          sessionsHtml = sessions.map(s => {
            const st = esc(s.status || 'unknown').replace(/[^a-z0-9_-]/gi, '');
            const sid = s.id ? esc(s.id.substring(0, 8)) : '-';
            return '<tr class="clickable-row" data-action="inspect" data-session-id="' + esc(s.id || '') + '">' +
              '<td><code>' + sid + '</code></td>' +
              '<td>' + esc(s.goal || '-') + '</td>' +
              '<td><code>' + esc(s.worker || '-') + '</code></td>' +
              '<td><span class="status status-' + st + '">' + esc(s.status || 'unknown') + '</span></td>' +
              '<td><code>' + esc(s.mode_name || 'default') + '</code></td>' +
            '</tr>';
          }).join('');
        } else {
          sessionsHtml = '<tr><td colspan="5" style="text-align: center; color: var(--text-muted);">No sessions recorded yet. Unleash a mission above or run <code>uta demo</code>.</td></tr>';
        }
        document.getElementById('sessions-table').innerHTML = sessionsHtml;

        let provCount = 0;
        let availNames = [];
        let provHtml = '';
        if (providers && Array.isArray(providers)) {
          const avail = providers.filter(p => p.available);
          provCount = avail.length;
          availNames = avail.map(p => p.name);
          const sel = document.getElementById('launch-worker');
          if (sel && sel.options.length <= 1 && availNames.length > 0) {
            availNames.forEach(n => {
              const opt = document.createElement('option');
              opt.value = n;
              opt.text = 'worker: ' + n;
              sel.appendChild(opt);
            });
          }
          provHtml = providers.map(p => {
            const isAvail = !!p.available;
            const caps = (p.capabilities || []).map(c => '<span class="cap-pill">' + esc(c) + '</span>').join(' ');
            return '<div class="prov-card">' +
              '<div class="prov-head">' +
                '<div class="prov-name">' + esc(p.name) + '</div>' +
                '<span class="status ' + (isAvail ? 'status-completed' : 'status-failed') + '">' + (isAvail ? 'available' : 'missing') + '</span>' +
              '</div>' +
              '<div class="prov-ver">' + esc(p.notes || ('Version: ' + (p.version || 'N/A'))) + '</div>' +
              '<div class="prov-caps">' + (caps || '<span class="cap-pill">standard</span>') + '</div>' +
            '</div>';
          }).join('');
        }
        document.getElementById('stat-providers').innerText = provCount;
        document.getElementById('stat-providers-sub').innerText = availNames.length ? availNames.join(', ') : 'Run uta setup or export API key';
        document.getElementById('providers-grid').innerHTML = provHtml;

        await fetchHITL();
        if (activeSessionId) inspectSession(activeSessionId);
        document.getElementById('last-updated').innerText = 'Updated: ' + new Date().toLocaleTimeString();
      } catch (e) {
        console.error('Fetch error:', e);
      }
    }

    document.addEventListener('click', (ev) => {
      const target = ev.target && ev.target.closest ? ev.target.closest('[data-action]') : null;
      if (!target) return;
      const act = target.dataset.action;
      if (act === 'hitl') {
        resolveHITL(target.dataset.sessionId || '', target.dataset.actionId || '', target.dataset.deny === 'true', target.dataset.choice || '');
      } else if (act === 'fork') {
        forkFromNode(target.dataset.sessionId || '', target.dataset.specId || '');
      } else if (act === 'inspect') {
        inspectSession(target.dataset.sessionId || '');
      }
    });

    let sseRefreshTimer = null;
    function scheduleDashRefresh() {
      if (sseRefreshTimer) return;
      sseRefreshTimer = setTimeout(() => {
        sseRefreshTimer = null;
        fetchDash();
      }, 250);
    }

    function connectSSE() {
      if (typeof EventSource === 'undefined') return;
      const es = new EventSource('/api/events/stream');
      const badge = document.getElementById('sse-badge');
      es.addEventListener('ready', () => { badge.innerText = 'SSE Live'; });
      es.addEventListener('trajectory', () => { scheduleDashRefresh(); });
      es.onerror = () => { badge.innerText = 'SSE Reconnecting...'; };
    }

    fetchModes();
    fetchDash();
    connectSSE();
    setInterval(fetchDash, 5000);
  </script>
</body>
</html>`, html.EscapeString(proj), html.EscapeString(ver))
}
