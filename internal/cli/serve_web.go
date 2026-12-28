package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/version"
	"github.com/unleashtheagents/uta/internal/web"
)

func buildWebDeps(ctx context.Context, app *App, errOut io.Writer, token string) web.Deps {
	if errOut == nil {
		errOut = io.Discard
	}
	workdir := ""
	if app != nil && strings.TrimSpace(app.ProjectRoot) != "" {
		workdir = app.ProjectRoot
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
		return deps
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
	return deps
}

func newWebServerHandler(ctx context.Context, app *App, errOut io.Writer, token string) (http.Handler, *web.NotifyHub, *web.LedgerCache) {
	srv := web.NewServer(buildWebDeps(ctx, app, errOut, token))
	return srv.Handler(), srv.Hub(), srv.LedgerCache()
}
