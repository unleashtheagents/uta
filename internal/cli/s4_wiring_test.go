package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestRunCmd_HasFallbackFlag(t *testing.T) {
	root := NewRootCmd()
	runCmd, _, err := root.Find([]string{"run"})
	if err != nil || runCmd == nil {
		t.Fatalf("find run cmd: %v", err)
	}
	flag := runCmd.Flags().Lookup("fallback")
	if flag == nil {
		t.Fatal("expected --fallback flag on uta run")
	}
	if err := runCmd.Flags().Set("fallback", "openrouter,nebius"); err != nil {
		t.Fatalf("set --fallback: %v", err)
	}
	got, err := runCmd.Flags().GetStringSlice("fallback")
	if err != nil {
		t.Fatalf("GetStringSlice(fallback): %v", err)
	}
	if len(got) != 2 || got[0] != "openrouter" || got[1] != "nebius" {
		t.Fatalf("--fallback parsed = %v, want [openrouter nebius]", got)
	}
}

func TestPreamble_RuntimeConfigZDRPIIAndFallbackRouter(t *testing.T) {
	t.Setenv(config.EnvFallbackWorkers, "")
	t.Setenv(config.EnvFallbackCooldownSeconds, "")
	t.Setenv(config.EnvZDR, "")
	t.Setenv(config.EnvRedactPII, "")
	t.Setenv("UTA_OTEL_PRESET", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	app := newPreambleTestApp(t)
	_ = app.Registry.Register(&preambleStubProvider{name: "claude"}, false)
	_ = app.Registry.Register(&preambleStubProvider{name: "openrouter"}, false)
	_ = app.Registry.Register(&preambleStubProvider{name: "nebius"}, false)

	// Write ~/.uta/config.yaml enabling ZDR, PII redaction, and fallback chain.
	cfgYAML := `
fallback:
  chains:
    claude: [claude, openrouter, nebius]
  cooldown_seconds: 30
zdr: true
redact_pii: true
`
	if err := os.WriteFile(filepath.Join(app.GlobalHome, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	bus := trajectory.NewBus()
	defer bus.Shutdown()

	req := engine.RunRequest{
		Goal:       "test runtime config",
		WorkerName: "claude",
		Workdir:    app.ProjectRoot,
	}
	var errOut bytes.Buffer
	res, err := applyOrchestrationPreamble(context.Background(), orchestrationPreambleConfig{
		App:           app,
		Bus:           bus,
		Recorder:      trajectory.NewRecorder(app.Store),
		Workdir:       app.ProjectRoot,
		ModePreloaded: true,
		ErrOut:        &errOut,
	}, forRunRequest(&req))
	if err != nil {
		t.Fatalf("applyOrchestrationPreamble: %v", err)
	}
	defer res.Close()

	if !res.RuntimeConfig.ZDR || !res.RuntimeConfig.RedactPII {
		t.Fatalf("RuntimeConfig = %+v, want ZDR=true RedactPII=true", res.RuntimeConfig)
	}
	if res.FallbackRouter == nil {
		t.Fatal("expected non-nil FallbackRouter from config.yaml")
	}
	if chain := res.FallbackRouter.ChainFor("claude"); len(chain) != 3 || chain[0] != "claude" || chain[1] != "openrouter" || chain[2] != "nebius" {
		t.Fatalf("ChainFor(claude) = %v", chain)
	}
	if !hasEnvKey(req.Env, config.EnvZDR) || !hasEnvKey(req.Env, config.EnvRedactPII) {
		t.Fatalf("expected UTA_ZDR and UTA_REDACT_PII propagated onto req.Env, got %v", req.Env)
	}
	if res.OTelExporter != nil {
		t.Fatal("expected nil OTelExporter when OTel env vars are unset")
	}

	// Env override UTA_ZDR=0 / UTA_REDACT_PII=0 must cleanly disable config.yaml true values.
	t.Setenv(config.EnvZDR, "0")
	t.Setenv(config.EnvRedactPII, "0")
	t.Setenv(config.EnvFallbackWorkers, "nebius")
	rtOverridden := loadResolvedRuntimeConfig(app, config.FallbackConfig{}, false, nil, &errOut)
	if rtOverridden.ZDR || rtOverridden.RedactPII {
		t.Fatalf("expected env 0 overrides to disable ZDR/RedactPII, got %+v", rtOverridden)
	}
	envRouter := engine.NewFallbackRouter(app.Registry, rtOverridden.Fallback, nil)
	if envRouter == nil {
		t.Fatal("expected non-nil router from UTA_FALLBACK_WORKERS")
	}
	if chain := envRouter.ChainFor("other"); len(chain) != 2 || chain[0] != "other" || chain[1] != "nebius" {
		t.Fatalf("ChainFor(other) = %v, want [other nebius]", chain)
	}
}

func TestPreamble_OTelStreamExporterLifecycle(t *testing.T) {
	t.Run("misconfigured_preset_warns_without_crashing", func(t *testing.T) {
		t.Setenv("UTA_OTEL_PRESET", "does-not-exist-preset")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

		app := newPreambleTestApp(t)
		bus := trajectory.NewBus()
		defer bus.Shutdown()

		var errOut bytes.Buffer
		req := engine.RunRequest{Goal: "offline ok", Workdir: app.ProjectRoot}
		res, err := applyOrchestrationPreamble(context.Background(), orchestrationPreambleConfig{
			App:           app,
			Bus:           bus,
			Recorder:      trajectory.NewRecorder(app.Store),
			Workdir:       app.ProjectRoot,
			ModePreloaded: true,
			ErrOut:        &errOut,
		}, forRunRequest(&req))
		if err != nil {
			t.Fatalf("misconfigured preset must warn rather than fail preamble: %v", err)
		}
		defer res.Close()
		if res.OTelExporter != nil {
			t.Fatal("expected nil OTelExporter on misconfigured preset")
		}
		if !strings.Contains(errOut.String(), "warn: otel stream exporter:") {
			t.Fatalf("expected stderr warning for misconfigured preset, got %q", errOut.String())
		}
	})

	t.Run("live_otlp_endpoint_flushes_on_close_before_bus_shutdown", func(t *testing.T) {
		var received atomic.Int32
		var lastBody atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			lastBody.Store(string(b))
			received.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		t.Setenv("UTA_OTEL_PRESET", "")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", srv.URL+"/v1/traces")

		app := newPreambleTestApp(t)
		bus := trajectory.NewBus()
		defer bus.Shutdown()

		var errOut bytes.Buffer
		req := engine.RunRequest{Goal: "otel live test", Workdir: app.ProjectRoot}
		res, err := applyOrchestrationPreamble(context.Background(), orchestrationPreambleConfig{
			App:           app,
			Bus:           bus,
			Recorder:      trajectory.NewRecorder(app.Store),
			Workdir:       app.ProjectRoot,
			ModePreloaded: true,
			ErrOut:        &errOut,
		}, forRunRequest(&req))
		if err != nil {
			t.Fatalf("applyOrchestrationPreamble: %v", err)
		}
		if res.OTelExporter == nil {
			t.Fatalf("expected live OTelExporter when OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is set (stderr=%q)", errOut.String())
		}

		now := time.Now().UTC()
		bus.Publish(trajectory.Event{
			SessionID: "sess-otel-wire-1",
			Seq:       1,
			Ts:        now,
			Kind:      trajectory.GoalReceived,
			Payload:   json.RawMessage(`{"goal":"otel live test","worker":"claude"}`),
		})
		bus.Publish(trajectory.Event{
			SessionID: "sess-otel-wire-1",
			Seq:       2,
			Ts:        now.Add(10 * time.Millisecond),
			Kind:      trajectory.RunCompleted,
			Payload:   json.RawMessage(`{"status":"completed"}`),
		})

		// Close preamble (and flush OTel exporter) BEFORE bus.Shutdown().
		res.Close()
		bus.Shutdown()

		if received.Load() == 0 {
			t.Fatalf("expected OTLP collector to receive flushed spans on preamble.Close(), got 0 requests")
		}
		bodyStr, _ := lastBody.Load().(string)
		if !strings.Contains(bodyStr, "resourceSpans") {
			t.Fatalf("unexpected OTLP payload: %s", bodyStr)
		}
	})
}

type webSuspendStubProvider struct {
	name string
}

func (p *webSuspendStubProvider) Name() string { return p.name }

func (p *webSuspendStubProvider) Detect(_ context.Context) provider.Detection {
	return provider.Detection{Available: true, Version: "stub-1.0"}
}

func (p *webSuspendStubProvider) RunHeadless(ctx context.Context, _ string, _ provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if events != nil {
		events <- provider.Event{
			Kind:    provider.EventToolCall,
			Payload: json.RawMessage(`{"name":"Bash","input":{"command":"deploy prod"}}`),
		}
	}
	select {
	case <-ctx.Done():
		return provider.RunResult{}, ctx.Err()
	case <-time.After(40 * time.Millisecond):
	}
	return provider.RunResult{FinalText: "cli-web-resumed-ok"}, nil
}

func TestServeWeb_WiresFallbackRouterAndResumeSuspended(t *testing.T) {
	t.Setenv(config.EnvFallbackWorkers, "backup")
	t.Setenv("UTA_OTEL_PRESET", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	app, tmp := newTestWebApp(t)
	_ = app.Registry.Register(&webSuspendStubProvider{name: "stub"}, false)
	_ = app.Registry.Register(&preambleStubProvider{name: "backup"}, false)

	var errOut bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	deps := buildWebDeps(ctx, app, &errOut, "")
	if deps.FallbackRouter == nil {
		t.Fatal("expected buildWebDeps to wire FallbackRouter from UTA_FALLBACK_WORKERS")
	}
	if deps.ResumeSuspended == nil {
		t.Fatal("expected buildWebDeps to wire ResumeSuspended hook")
	}

	// Create a real suspended DAG run, then approve it via /api/hitl/action on the CLI-wired web handler.
	bus := trajectory.NewBus()
	defer bus.Shutdown()
	sup := engine.New(engine.Deps{
		Store:    app.Store,
		Blobs:    app.Blobs,
		Recorder: trajectory.NewRecorder(app.Store),
		Bus:      bus,
		Registry: app.Registry,
	})
	res1, err1 := sup.Run(ctx, engine.RunRequest{
		Goal:          "cli web resume test",
		WorkerName:    "stub",
		Workdir:       tmp,
		SkipSynthesis: true,
		SuspendOnHITL: true,
		HITLStateDir:  app.StateDir,
		HITLTriggers:  []string{"Bash(deploy*)"},
		PreSetSubtasks: []engine.SubtaskSpec{
			{ID: "s1", Title: "Deploy", Prompt: "deploy prod"},
		},
	})
	var susp *engine.ErrRunSuspended
	if !errors.As(err1, &susp) {
		t.Fatalf("expected *engine.ErrRunSuspended, got res=%+v err=%v", res1, err1)
	}

	handler, _, _ := newWebServerHandler(ctx, app, &errOut, "")
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/hitl/action",
		strings.NewReader(`{"session_id":"`+susp.SessionID+`","action_id":"`+susp.ActionID+`","decision":"approve"}`))
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/hitl/action = %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["ok"] != true || resp["resumed"] != true {
		t.Fatalf("expected ok=true resumed=true, got %+v", resp)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sessions, err := app.Store.ListSessions(10, 0, "")
		if err == nil {
			for _, s := range sessions {
				if s.ID != susp.SessionID && s.Status == "completed" && strings.Contains(s.MetaJSON, susp.SessionID) {
					return
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("CLI-wired ResumeSuspended did not complete resumed session for %s within 5s (stderr=%q)", susp.SessionID, errOut.String())
}
