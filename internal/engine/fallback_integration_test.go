package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestSupervisorRun_FallbackOnQuotaFailure(t *testing.T) {
	t.Run("supervisor_fallback_router", func(t *testing.T) {
		deps := newTestDeps(t)
		var primaryCalls, backupCalls atomic.Int32

		primary := &fakeProvider{
			name: "primary",
			run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
				primaryCalls.Add(1)
				return provider.RunResult{}, fmt.Errorf("quota exceeded (429): %w", provider.ErrQuota)
			},
		}
		backup := &fakeProvider{
			name: "backup",
			run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
				backupCalls.Add(1)
				if strings.Contains(prompt, "synthesize") || strings.Contains(prompt, "Original goal") {
					return provider.RunResult{FinalText: "synthesized-by-backup", TokensIn: 20, TokensOut: 10}, nil
				}
				return provider.RunResult{FinalText: "subtask-ok-from-backup", TokensIn: 15, TokensOut: 8}, nil
			},
		}
		if err := deps.Registry.Register(primary, false); err != nil {
			t.Fatal(err)
		}
		if err := deps.Registry.Register(backup, false); err != nil {
			t.Fatal(err)
		}

		deps.FallbackRouter = provider.NewFallbackRouter(provider.FallbackRouterConfig{
			Registry: deps.Registry,
			Chains:   map[string][]string{"primary": {"primary", "backup"}},
			Cooldown: 60 * time.Second,
		})
		sup := New(deps)

		res, err := sup.Run(context.Background(), RunRequest{
			Goal:       "verify quota failover",
			WorkerName: "primary",
			PreSetSubtasks: []SubtaskSpec{
				{ID: "s1", Title: "First task", Prompt: "do first task"},
				{ID: "s2", Title: "Second task", Prompt: "do second task", Needs: []string{"s1"}},
			},
			Strategy: "dag",
		})
		if err != nil {
			t.Fatalf("Supervisor.Run failed despite healthy fallback: %v", err)
		}
		if res.Status != "completed" {
			t.Fatalf("status = %q, want completed", res.Status)
		}
		if !strings.Contains(res.FinalAnswer, "backup") {
			t.Fatalf("FinalAnswer = %q, want backup output", res.FinalAnswer)
		}
		// Primary trips its circuit on the first call (s1); s2 and synthesis skip primary while open.
		if primaryCalls.Load() != 1 {
			t.Fatalf("primaryCalls = %d, want 1 (circuit breaker should shield subsequent calls)", primaryCalls.Load())
		}
		if backupCalls.Load() != 3 {
			t.Fatalf("backupCalls = %d, want 3 (s1 + s2 + synthesis)", backupCalls.Load())
		}

		evs, err := deps.Store.ListEvents(res.SessionID, 0, 0)
		if err != nil {
			t.Fatalf("ListEvents: %v", err)
		}
		var failovers []map[string]any
		for _, ev := range evs {
			if trajectory.Kind(ev.Kind) == trajectory.ProviderFailover {
				var pl map[string]any
				if err := json.Unmarshal(ev.Payload, &pl); err != nil {
					t.Fatalf("unmarshal failover event: %v", err)
				}
				failovers = append(failovers, pl)
			}
		}
		if len(failovers) < 2 {
			t.Fatalf("expected >= 2 provider_failover events (live + circuit_open), got %d: %+v", len(failovers), failovers)
		}
		if failovers[0]["from"] != "primary" || failovers[0]["to"] != "backup" {
			t.Errorf("first failover = %+v, want primary->backup", failovers[0])
		}
	})

	t.Run("per_run_fallback_workers_override", func(t *testing.T) {
		deps := newTestDeps(t)
		var primaryCalls, backupCalls atomic.Int32

		primary := &fakeProvider{
			name: "primary",
			run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
				primaryCalls.Add(1)
				return provider.RunResult{}, fmt.Errorf("quota exceeded: %w", provider.ErrQuota)
			},
		}
		backup := &fakeProvider{
			name: "backup",
			run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
				backupCalls.Add(1)
				return provider.RunResult{FinalText: "per-run-backup-ok"}, nil
			},
		}
		_ = deps.Registry.Register(primary, false)
		_ = deps.Registry.Register(backup, false)

		sup := New(deps)
		res, err := sup.Run(context.Background(), RunRequest{
			Goal:            "per-run fallback override",
			WorkerName:      "primary",
			FallbackWorkers: []string{"backup"},
			SkipSynthesis:   true,
			PreSetSubtasks: []SubtaskSpec{
				{ID: "s1", Title: "Direct work", Prompt: "hello"},
			},
		})
		if err != nil {
			t.Fatalf("Supervisor.Run with FallbackWorkers: %v", err)
		}
		if res.Status != "completed" || !strings.Contains(res.FinalAnswer, "per-run-backup-ok") {
			t.Fatalf("unexpected result: status=%q answer=%q", res.Status, res.FinalAnswer)
		}
		if primaryCalls.Load() != 1 || backupCalls.Load() != 1 {
			t.Fatalf("counts primary=%d backup=%d, want 1/1", primaryCalls.Load(), backupCalls.Load())
		}
	})
}

func TestSupervisorRun_FallbackChainAuthAndTransport5xx(t *testing.T) {
	deps := newTestDeps(t)
	var p1Calls, p2Calls, p3Calls atomic.Int32

	p1 := &fakeProvider{
		name: "p1",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			p1Calls.Add(1)
			return provider.RunResult{}, fmt.Errorf("invalid api key: %w", provider.ErrAuth)
		},
	}
	p2 := &fakeProvider{
		name: "p2",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			p2Calls.Add(1)
			return provider.RunResult{}, fmt.Errorf("HTTP 503 service unavailable: %w", provider.ErrTransport)
		},
	}
	p3 := &fakeProvider{
		name: "p3",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			p3Calls.Add(1)
			return provider.RunResult{FinalText: "rescued-by-p3"}, nil
		},
	}
	for _, p := range []provider.AgentProvider{p1, p2, p3} {
		if err := deps.Registry.Register(p, false); err != nil {
			t.Fatal(err)
		}
	}

	sup := New(deps)
	sup.FallbackRouter = provider.NewFallbackRouter(provider.FallbackRouterConfig{
		Registry: deps.Registry,
		Chains:   map[string][]string{"p1": {"p1", "p2", "p3"}},
	})

	res, err := sup.Run(context.Background(), RunRequest{
		Goal:          "multi-hop failover",
		WorkerName:    "p1",
		SkipSynthesis: true,
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "Work", Prompt: "run task"},
		},
	})
	if err != nil {
		t.Fatalf("Supervisor.Run: %v", err)
	}
	if res.Status != "completed" || !strings.Contains(res.FinalAnswer, "rescued-by-p3") {
		t.Fatalf("unexpected result: status=%q answer=%q", res.Status, res.FinalAnswer)
	}
	if p1Calls.Load() != 1 || p2Calls.Load() != 1 || p3Calls.Load() != 1 {
		t.Fatalf("call counts p1=%d p2=%d p3=%d, want 1/1/1", p1Calls.Load(), p2Calls.Load(), p3Calls.Load())
	}
}

func TestSupervisorRun_NoFallbackPreservesSingleProviderTransportRetry(t *testing.T) {
	deps := newTestDeps(t)
	var attempts atomic.Int32

	flaky := &fakeProvider{
		name: "flaky",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			if attempts.Add(1) == 1 {
				return provider.RunResult{}, fmt.Errorf("transient reset: %w", provider.ErrTransport)
			}
			return provider.RunResult{FinalText: "recovered-on-retry"}, nil
		},
	}
	_ = deps.Registry.Register(flaky, false)

	sup := New(deps)
	res, err := sup.Run(context.Background(), RunRequest{
		Goal:                "single provider retry",
		WorkerName:          "flaky",
		SkipSynthesis:       true,
		TransportMaxRetries: 1,
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "Retry task", Prompt: "ping"},
		},
	})
	if err != nil {
		t.Fatalf("Supervisor.Run: %v", err)
	}
	if res.Status != "completed" || !strings.Contains(res.FinalAnswer, "recovered-on-retry") {
		t.Fatalf("unexpected result: status=%q answer=%q", res.Status, res.FinalAnswer)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
}

func TestSupervisorRun_FallbackSkipsNonFailoverWorkerError(t *testing.T) {
	deps := newTestDeps(t)
	var backupCalls atomic.Int32

	primary := &fakeProvider{
		name: "primary",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{}, fmt.Errorf("semantic rejection: %w", provider.ErrWorkerFailed)
		},
	}
	backup := &fakeProvider{
		name: "backup",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			backupCalls.Add(1)
			return provider.RunResult{FinalText: "should-not-run"}, nil
		},
	}
	_ = deps.Registry.Register(primary, false)
	_ = deps.Registry.Register(backup, false)

	sup := New(deps)
	sup.FallbackRouter = provider.NewFallbackRouter(provider.FallbackRouterConfig{
		Registry: deps.Registry,
		Chains:   map[string][]string{"primary": {"primary", "backup"}},
	})

	res, err := sup.Run(context.Background(), RunRequest{
		Goal:          "non-failover error",
		WorkerName:    "primary",
		SkipSynthesis: true,
		FailFast:      true,
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "Fail semantically", Prompt: "fail"},
		},
	})
	if err == nil || res.Status != "failed" {
		t.Fatalf("expected failed run, got status=%q err=%v", res.Status, err)
	}
	if backupCalls.Load() != 0 {
		t.Fatalf("backupCalls = %d, want 0 for non-failover ErrWorkerFailed", backupCalls.Load())
	}
}

func TestSupervisorReflector_UsesFallbackRouter(t *testing.T) {
	deps := newTestDeps(t)
	var primaryCalls, backupCalls atomic.Int32

	primary := &fakeProvider{
		name: "primary",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			primaryCalls.Add(1)
			return provider.RunResult{}, errors.Join(provider.ErrQuota, errors.New("429"))
		},
	}
	backup := &fakeProvider{
		name: "backup",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			backupCalls.Add(1)
			return provider.RunResult{FinalText: `{"findings":[]}`}, nil
		},
	}
	_ = deps.Registry.Register(primary, false)
	_ = deps.Registry.Register(backup, false)

	deps.FallbackRouter = provider.NewFallbackRouter(provider.FallbackRouterConfig{
		Registry: deps.Registry,
		Chains:   map[string][]string{"primary": {"primary", "backup"}},
	})
	sup := New(deps)

	res, err := sup.RunReflector(context.Background(), ReflectorRequest{
		Goal:          "audit with fallback",
		InputSummary:  "review authentication middleware",
		DefaultWorker: "primary",
		MaxIterations: 1,
		StopWhen:      StopAtNoHigh,
		Critics: []CriticSpec{
			{ID: "c1", Title: "Security", Worker: "primary", Prompt: "check security"},
		},
	})
	if err != nil {
		t.Fatalf("RunReflector with fallback: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("reflector status = %q, want completed", res.Status)
	}
	if primaryCalls.Load() != 1 || backupCalls.Load() != 1 {
		t.Fatalf("counts primary=%d backup=%d, want 1/1", primaryCalls.Load(), backupCalls.Load())
	}
}
