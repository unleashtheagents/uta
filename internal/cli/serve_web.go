package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/daemon"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/otel"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/version"
	"github.com/unleashtheagents/uta/internal/web"
	"github.com/unleashtheagents/uta/internal/whiteboard"
	"github.com/unleashtheagents/uta/internal/workspace"
)

func buildWebDeps(ctx context.Context, app *App, errOut io.Writer, token string) web.Deps {
	deps, cleanup := buildWebDepsWithCleanup(ctx, app, errOut, token)
	if ctx != nil && ctx.Done() != nil {
		go func() {
			<-ctx.Done()
			cleanup()
		}()
	}
	return deps
}

func buildWebDepsWithCleanup(ctx context.Context, app *App, errOut io.Writer, token string) (web.Deps, func()) {
	if errOut == nil {
		errOut = io.Discard
	}
	workdir := ""
	if app != nil && strings.TrimSpace(app.WorkspaceRoot()) != "" {
		workdir = app.WorkspaceRoot()
	} else {
		workdir, _ = os.Getwd()
	}

	deps := web.Deps{
		Context:       ctx,
		Workdir:       workdir,
		Version:       version.Version,
		ErrOut:        errOut,
		Token:         token,
		DefaultWorker: defaultWorker,
		ACPConfig:     acpConfigSnippet,
	}
	if app == nil {
		return deps, func() {}
	}

	if _, _, oerr := otel.ResolveFromEnv(os.Getenv); oerr != nil {
		fmt.Fprintln(errOut, "warn: otel stream exporter:", oerr)
	}

	deps.Store = app.Store
	deps.Blobs = app.Blobs
	deps.Registry = app.Registry
	deps.Usage = app.Usage
	deps.StateDir = app.StateDir
	deps.ProjectRoot = app.ProjectRoot
	deps.GlobalHome = app.GlobalHome
	deps.ProjectName = app.ProjectName
	deps.SubtaskEnv = app.ProjectSubtaskEnv()
	deps.FallbackRouter = buildFallbackRouter(app, config.FallbackConfig{}, deps.SubtaskEnv, errOut)

	repoDir := workdir
	devMgr := workspace.NewDevServerManager()
	deps.DevServer = &webDevServerAdapter{
		mgr:      devMgr,
		repoDir:  repoDir,
		utaHome:  app.GlobalHome,
		extraEnv: deps.SubtaskEnv,
	}

	daemonAdapter := newWebDaemonAdapter(app.StateDir)
	deps.Daemon = daemonAdapter

	deps.OnWorktreeCleanup = func(cleanCtx context.Context, wtID, wtWorkdir string) {
		if err := devMgr.Stop(wtID); err != nil {
			fmt.Fprintf(errOut, "warn: stop dev server for %s: %v\n", wtID, err)
		}
		if strings.TrimSpace(wtWorkdir) == "" {
			return
		}
		if _, err := workspace.RunTeardown(cleanCtx, wtWorkdir, repoDir, app.GlobalHome, nil, deps.SubtaskEnv); err != nil {
			fmt.Fprintf(errOut, "warn: workspace teardown for %s: %v\n", wtID, err)
		}
	}

	var closeOnce sync.Once
	cleanup := func() {
		closeOnce.Do(func() {
			devMgr.StopAll()
			daemonAdapter.Close()
		})
	}
	deps.MCPServer = func() *mcp.Server {
		return newConfiguredMCPServer(app)
	}
	deps.DashBuilder = func(modeFilter, tagKey string) (any, error) {
		data := collectDashData(app, errOut, 20, 20)
		var buf bytes.Buffer
		if err := emitDashJSON(&buf, data, modeFilter, tagKey); err != nil {
			return nil, err
		}
		if modeFilter != "" {
			return json.RawMessage(buf.Bytes()), nil
		}
		rawPanes := map[string]any{}
		if err := json.Unmarshal(buf.Bytes(), &rawPanes); err != nil {
			return nil, err
		}
		return &web.DashData{
			Stats:          data.Stats,
			Alerts:         data.Alerts,
			CostBuckets24h: data.CostBuckets24h,
			Ideas:          data.Ideas,
			Retros:         data.Retros,
			Panes:          rawPanes,
		}, nil
	}
	deps.ProvidersBuilder = func(reqCtx context.Context) ([]web.ProviderInfo, error) {
		if app.Registry == nil {
			return []web.ProviderInfo{}, nil
		}
		dets := app.Registry.DetectAll(reqCtx)
		rows := make([]web.ProviderInfo, 0, len(dets))
		for _, name := range app.Registry.Names() {
			d := dets[name]
			caps := make([]string, 0, len(d.Capabilities))
			for _, c := range d.Capabilities {
				caps = append(caps, string(c))
			}
			info := web.ProviderInfo{
				Name:         name,
				Available:    d.Available,
				Version:      d.Version,
				BinaryPath:   d.BinaryPath,
				Capabilities: caps,
				Notes:        d.Notes,
			}
			if d.Err != nil {
				info.Error = d.Err.Error()
			}
			rows = append(rows, info)
		}
		return rows, nil
	}
	deps.NebiusStatus = func() any {
		return buildNebiusStatus(app.ProjectRoot, app.GlobalHome)
	}
	deps.ResolveProvider = func(name string) (provider.AgentProvider, bool) {
		if app.Registry == nil {
			return nil, false
		}
		return app.Registry.Get(name)
	}
	deps.ConfigureRun = func(runCtx context.Context, req *engine.RunRequest, opts web.RunConfigOptions) (func(), error) {
		preamble, err := applyOrchestrationPreamble(runCtx, orchestrationPreambleConfig{
			App:           app,
			Bus:           opts.Bus,
			Recorder:      opts.Recorder,
			Cancel:        opts.Cancel,
			Workdir:       opts.Workdir,
			Mode:          opts.Mode,
			ModePreloaded: true,
			HITL:          opts.HITL,
			ErrOut:        opts.ErrOut,
		}, forRunRequest(req))
		if err != nil {
			return nil, err
		}
		return preamble.Close, nil
	}
	deps.StartForkedRun = func(runCtx context.Context, opts web.ForkRunOptions) (engine.RunResult, error) {
		req := opts.RunRequest
		if !opts.StatePatches.IsEmpty() {
			sp := opts.StatePatches.Clone()
			req.StatePatches = &sp
		}
		if opts.BreakpointGate != nil {
			req.BreakpointGate = opts.BreakpointGate
		}
		if req.Hooks == nil {
			req.Hooks = newHooksManager(app, req.Workdir, errOut)
		}
		if opts.Supervisor != nil && opts.Supervisor.Hooks == nil && req.Hooks != nil {
			opts.Supervisor.Hooks = req.Hooks
		}
		return opts.Supervisor.Run(runCtx, req)
	}
	deps.PickRaceWinner = func(pickCtx context.Context, raceID, candidateID string, cleanupLosers bool) (any, error) {
		return engine.IntegrateRaceWinner(pickCtx, app.StateDir, raceID, candidateID, cleanupLosers)
	}
	deps.ResumeSuspended = func(resumeCtx context.Context, run store.SuspendedRun) error {
		bus := trajectory.NewBus()
		defer bus.Shutdown()

		rec := trajectory.NewRecorder(app.Store)
		var memStore *memory.Store
		var wbStore *whiteboard.Store
		if app.Store != nil && app.Store.DB != nil {
			memStore = memory.NewFromEnv(app.Store.DB)
			wbStore = whiteboard.New(app.Store.DB)
		}
		sup := engine.New(engine.Deps{
			Store:          app.Store,
			Blobs:          app.Blobs,
			Recorder:       rec,
			Bus:            bus,
			Registry:       app.Registry,
			Memory:         memStore,
			Whiteboard:     wbStore,
			Usage:          app.Usage,
			FallbackRouter: deps.FallbackRouter,
			Hooks:          newHooksManager(app, workdir, errOut),
		})

		var stateMeta struct {
			Workdir  string `json:"workdir"`
			ModeName string `json:"mode_name"`
		}
		_ = json.Unmarshal([]byte(run.StateJSON), &stateMeta)
		effWorkdir := strings.TrimSpace(stateMeta.Workdir)
		overrideWorkdir := ""
		if effWorkdir == "" {
			effWorkdir = workdir
			overrideWorkdir = workdir
		}

		var modeProf *profile.MissionProfile
		if mn := strings.TrimSpace(stateMeta.ModeName); mn != "" {
			profiles, _ := profile.LoadAll(app.GlobalHome, app.ProjectRoot)
			if found, err := profile.Find(profiles, mn); err == nil {
				modeProf = found
			}
		}

		runCtx, cancelRun := context.WithCancel(resumeCtx)
		defer cancelRun()

		gate := &hitl.Gate{StateDir: app.StateDir, ForceAsync: true, Stderr: io.Discard}
		switch run.Kind {
		case "dag":
			override := engine.RunRequest{
				Workdir:       overrideWorkdir,
				Env:           deps.SubtaskEnv,
				Surface:       principal.SurfaceWeb,
				HITL:          gate,
				HITLStateDir:  app.StateDir,
				SuspendOnHITL: true,
			}
			preamble, err := applyOrchestrationPreamble(runCtx, orchestrationPreambleConfig{
				App:           app,
				Bus:           bus,
				Recorder:      rec,
				Cancel:        cancelRun,
				Workdir:       effWorkdir,
				Mode:          modeProf,
				ModePreloaded: true,
				HITL:          gate,
				Surface:       principal.SurfaceWeb,
				ErrOut:        errOut,
			}, forRunRequest(&override))
			if err != nil {
				return err
			}
			defer preamble.Close()
			if preamble.Hooks != nil {
				sup.Hooks = preamble.Hooks
			}
			_, err = sup.ResumeDAG(runCtx, run.SessionID, &override)
			return err
		case "reflector":
			override := engine.ReflectorRequest{
				Workdir:       overrideWorkdir,
				Env:           deps.SubtaskEnv,
				Surface:       principal.SurfaceWeb,
				HITL:          gate,
				HITLStateDir:  app.StateDir,
				SuspendOnHITL: true,
			}
			preamble, err := applyOrchestrationPreamble(runCtx, orchestrationPreambleConfig{
				App:           app,
				Bus:           bus,
				Recorder:      rec,
				Cancel:        cancelRun,
				Workdir:       effWorkdir,
				Mode:          modeProf,
				ModePreloaded: true,
				HITL:          gate,
				Surface:       principal.SurfaceWeb,
				ErrOut:        errOut,
			}, forAuditRequest(&override))
			if err != nil {
				return err
			}
			defer preamble.Close()
			_, err = sup.ResumeReflector(runCtx, run.SessionID, &override)
			return err
		default:
			return fmt.Errorf("unsupported suspended run kind %q", run.Kind)
		}
	}
	return deps, cleanup
}

type webDevServerAdapter struct {
	mgr      *workspace.DevServerManager
	repoDir  string
	utaHome  string
	extraEnv []string
}

func devServerInfoToView(info *workspace.DevServerInfo) *web.DevServerView {
	if info == nil {
		return nil
	}
	host := "127.0.0.1"
	if info.URL != "" {
		if u, err := url.Parse(info.URL); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		}
	}
	return &web.DevServerView{
		WorktreeID: info.WorktreeID,
		Workdir:    info.Workdir,
		Command:    info.Command,
		Host:       host,
		Port:       info.Port,
		URL:        info.URL,
		Status:     info.Status,
		PID:        info.PID,
		StartedAt:  info.StartedAt,
		Error:      info.Error,
	}
}

func (a *webDevServerAdapter) Start(ctx context.Context, wtID, workdir string) (*web.DevServerView, error) {
	info, err := a.mgr.Start(ctx, workspace.DevServerStartRequest{
		WorktreeID: wtID,
		Workdir:    workdir,
		RepoDir:    a.repoDir,
		UTAHome:    a.utaHome,
		ExtraEnv:   a.extraEnv,
	})
	return devServerInfoToView(info), err
}

func (a *webDevServerAdapter) Stop(wtID string) error {
	return a.mgr.Stop(wtID)
}

func (a *webDevServerAdapter) Info(wtID string) (*web.DevServerView, bool) {
	info, ok := a.mgr.Info(wtID)
	if !ok || info == nil {
		return nil, false
	}
	return devServerInfoToView(info), true
}

func (a *webDevServerAdapter) List() []web.DevServerView {
	rows := a.mgr.List()
	out := make([]web.DevServerView, 0, len(rows))
	for i := range rows {
		out = append(out, *devServerInfoToView(&rows[i]))
	}
	return out
}

func (a *webDevServerAdapter) Logs(wtID string, maxLines int) []string {
	return a.mgr.Logs(wtID, maxLines)
}

type webDaemonAdapter struct {
	stateDir string

	mu     sync.Mutex
	client *daemon.Client
}

func newWebDaemonAdapter(stateDir string) *webDaemonAdapter {
	return &webDaemonAdapter{stateDir: strings.TrimSpace(stateDir)}
}

func (a *webDaemonAdapter) dial() (*daemon.Client, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.client != nil {
		return a.client, nil
	}
	if a.stateDir == "" {
		return nil, daemon.ErrDaemonNotRunning
	}
	c, err := daemon.Dial(a.stateDir)
	if err != nil {
		return nil, err
	}
	c.SetPrincipal("", principal.SurfaceWeb)
	a.client = c
	return c, nil
}

func (a *webDaemonAdapter) resetClient(stale *daemon.Client) {
	a.mu.Lock()
	var toClose *daemon.Client
	if a.client == stale {
		toClose = a.client
		a.client = nil
	}
	a.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

func (a *webDaemonAdapter) Close() {
	a.mu.Lock()
	c := a.client
	a.client = nil
	a.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func shouldRetryDaemonDial(err error) bool {
	return errors.Is(err, daemon.ErrDaemonNotRunning) || errors.Is(err, daemon.ErrUnauthorized)
}

func daemonHostInfoToView(h daemon.HostInfo) web.DaemonHostView {
	var exitCode *int
	if h.ExitCode != nil {
		v := *h.ExitCode
		exitCode = &v
	}
	return web.DaemonHostView{
		ID:         h.ID,
		Name:       h.Name,
		Command:    strings.Join(h.Command, " "),
		Workdir:    h.Workdir,
		SessionID:  h.SessionID,
		WorktreeID: h.WorktreeID,
		PID:        h.PID,
		Status:     string(h.Status),
		StartedAt:  h.StartedAt,
		ExitCode:   exitCode,
	}
}

func (a *webDaemonAdapter) ListHosts(ctx context.Context) ([]web.DaemonHostView, error) {
	c, err := a.dial()
	if err != nil {
		if errors.Is(err, daemon.ErrDaemonNotRunning) {
			return []web.DaemonHostView{}, nil
		}
		return nil, err
	}
	hosts, err := c.ListHosts(ctx)
	if err != nil && shouldRetryDaemonDial(err) {
		a.resetClient(c)
		c, err = a.dial()
		if err != nil {
			if errors.Is(err, daemon.ErrDaemonNotRunning) {
				return []web.DaemonHostView{}, nil
			}
			return nil, err
		}
		hosts, err = c.ListHosts(ctx)
	}
	if err != nil {
		if errors.Is(err, daemon.ErrDaemonNotRunning) {
			a.resetClient(c)
			return []web.DaemonHostView{}, nil
		}
		return nil, err
	}
	out := make([]web.DaemonHostView, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, daemonHostInfoToView(h))
	}
	return out, nil
}

func (a *webDaemonAdapter) Scrollback(ctx context.Context, hostID string) ([]byte, error) {
	c, err := a.dial()
	if err != nil {
		return nil, err
	}
	data, err := c.Scrollback(ctx, hostID)
	if err != nil && shouldRetryDaemonDial(err) {
		a.resetClient(c)
		c, err = a.dial()
		if err != nil {
			return nil, err
		}
		data, err = c.Scrollback(ctx, hostID)
	}
	return data, err
}

func (a *webDaemonAdapter) Stream(ctx context.Context, hostID string) (<-chan []byte, func(), error) {
	c, err := a.dial()
	if err != nil {
		return nil, nil, err
	}
	// Use StreamLive (?skip_scrollback=1) because web/terminal.go fetches and
	// emits initial scrollback separately before consuming live stream chunks.
	ch, cancel, err := c.StreamLive(ctx, hostID)
	if err != nil && shouldRetryDaemonDial(err) {
		a.resetClient(c)
		c, err = a.dial()
		if err != nil {
			return nil, nil, err
		}
		ch, cancel, err = c.StreamLive(ctx, hostID)
	}
	return ch, cancel, err
}

func (a *webDaemonAdapter) SendInput(ctx context.Context, hostID string, data []byte, callerPrincipal string) error {
	c, err := a.dial()
	if err != nil {
		return err
	}
	err = c.SendInput(ctx, hostID, data, callerPrincipal)
	if err != nil && shouldRetryDaemonDial(err) {
		a.resetClient(c)
		c, err = a.dial()
		if err != nil {
			return err
		}
		err = c.SendInput(ctx, hostID, data, callerPrincipal)
	}
	return err
}

func (a *webDaemonAdapter) StopHost(ctx context.Context, hostID string) error {
	c, err := a.dial()
	if err != nil {
		return err
	}
	err = c.StopHost(ctx, hostID)
	if err != nil && shouldRetryDaemonDial(err) {
		a.resetClient(c)
		c, err = a.dial()
		if err != nil {
			return err
		}
		err = c.StopHost(ctx, hostID)
	}
	return err
}

func newWebServerHandler(ctx context.Context, app *App, errOut io.Writer, token string) (http.Handler, *web.NotifyHub, *web.LedgerCache) {
	srv := web.NewServer(buildWebDeps(ctx, app, errOut, token))
	return srv.Handler(), srv.Hub(), srv.LedgerCache()
}
