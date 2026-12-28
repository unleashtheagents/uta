package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestNewFallbackRouter_FromConfigAndEnv(t *testing.T) {
	t.Setenv(config.EnvFallbackWorkers, "")
	t.Setenv(config.EnvFallbackCooldownSeconds, "")

	reg := provider.NewRegistry()
	if r := NewFallbackRouter(reg, config.FallbackConfig{}, nil); r != nil {
		t.Fatalf("expected nil router when unconfigured, got %+v", r)
	}

	// From YAML config.
	r := NewFallbackRouter(reg, config.FallbackConfig{
		Chains:          map[string][]string{"claude": {"claude", "openrouter", "nebius"}},
		CooldownSeconds: 45,
	}, nil)
	if r == nil {
		t.Fatal("expected non-nil router from YAML chains")
	}
	if got := r.ChainFor("claude"); len(got) != 3 || got[0] != "claude" || got[1] != "openrouter" || got[2] != "nebius" {
		t.Fatalf("ChainFor(claude) = %v", got)
	}

	// From UTA_FALLBACK_WORKERS env.
	rEnv := NewFallbackRouter(reg, config.FallbackConfig{}, []string{
		config.EnvFallbackWorkers + "=openrouter,nebius",
		config.EnvFallbackCooldownSeconds + "=30",
	})
	if rEnv == nil {
		t.Fatal("expected non-nil router from UTA_FALLBACK_WORKERS")
	}
	if got := rEnv.ChainFor("claude"); len(got) != 3 || got[0] != "claude" || got[1] != "openrouter" || got[2] != "nebius" {
		t.Fatalf("ChainFor(claude) from env = %v", got)
	}
}

func TestCallWithFallback_DirectWhenDisabled(t *testing.T) {
	p := &fakeProvider{name: "claude"}
	var called string
	res, used, err := CallWithFallback(context.Background(), nil, p, func(ctx context.Context, prov provider.AgentProvider) (provider.RunResult, error) {
		called = prov.Name()
		return provider.RunResult{FinalText: "direct-ok"}, nil
	}, nil)
	if err != nil || used != "claude" || called != "claude" || res.FinalText != "direct-ok" {
		t.Fatalf("got res=%+v used=%q called=%q err=%v", res, used, called, err)
	}
}

func TestSupervisor_CallWithFallback_FailoverAndTrajectoryEvents(t *testing.T) {
	deps := newTestDeps(t)
	var claudeCalls, orCalls, nebCalls atomic.Int32

	pClaude := &fakeProvider{
		name: "claude",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			claudeCalls.Add(1)
			return provider.RunResult{}, fmt.Errorf("claude 429: %w", provider.ErrQuota)
		},
	}
	pOR := &fakeProvider{
		name: "openrouter",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			orCalls.Add(1)
			return provider.RunResult{}, fmt.Errorf("openrouter 503: %w", provider.ErrTransport)
		},
	}
	pNeb := &fakeProvider{
		name: "nebius",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			nebCalls.Add(1)
			return provider.RunResult{FinalText: "served-by-nebius"}, nil
		},
	}
	for _, p := range []provider.AgentProvider{pClaude, pOR, pNeb} {
		if err := deps.Registry.Register(p, false); err != nil {
			t.Fatal(err)
		}
	}

	sessionID := "sess-fallback-test"
	if err := deps.Store.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "fallback test",
		Worker:    "claude",
		Status:    "running",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	sup := New(deps)
	clock := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	router := provider.NewFallbackRouter(provider.FallbackRouterConfig{
		Registry: deps.Registry,
		Chains:   map[string][]string{"claude": {"claude", "openrouter", "nebius"}},
		Cooldown: 60 * time.Second,
		Now:      func() time.Time { return clock },
	})

	callFn := func(ctx context.Context, prov provider.AgentProvider) (provider.RunResult, error) {
		return prov.RunHeadless(ctx, "do work", provider.RunOptions{}, nil)
	}

	// First call: claude -> openrouter -> nebius (2 live failover events).
	res, used, err := sup.CallWithFallback(context.Background(), router, sessionID, "sub-1", pClaude, callFn)
	if err != nil || used != "nebius" || res.FinalText != "served-by-nebius" {
		t.Fatalf("call 1: used=%q res=%+v err=%v", used, res, err)
	}
	if claudeCalls.Load() != 1 || orCalls.Load() != 1 || nebCalls.Load() != 1 {
		t.Fatalf("call 1 counts: claude=%d or=%d neb=%d", claudeCalls.Load(), orCalls.Load(), nebCalls.Load())
	}

	// Second call 10s later using context-attached router: claude & openrouter
	// are in open cooldown so only nebius runs, emitting a circuit_open failover event.
	clock = clock.Add(10 * time.Second)
	ctx := WithFallbackRouter(context.Background(), router)
	res2, used2, err2 := sup.CallWithFallback(ctx, nil, sessionID, "sub-2", pClaude, callFn)
	if err2 != nil || used2 != "nebius" || res2.FinalText != "served-by-nebius" {
		t.Fatalf("call 2: used=%q res=%+v err=%v", used2, res2, err2)
	}
	if claudeCalls.Load() != 1 || orCalls.Load() != 1 || nebCalls.Load() != 2 {
		t.Fatalf("call 2 should skip open providers: claude=%d or=%d neb=%d", claudeCalls.Load(), orCalls.Load(), nebCalls.Load())
	}

	evs, err := deps.Store.ListEvents(sessionID, 0, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var failovers []map[string]any
	for _, ev := range evs {
		if trajectory.Kind(ev.Kind) == trajectory.ProviderFailover {
			var pl map[string]any
			if err := json.Unmarshal(ev.Payload, &pl); err != nil {
				t.Fatalf("unmarshal failover payload: %v", err)
			}
			failovers = append(failovers, pl)
		}
	}
	if len(failovers) != 3 {
		t.Fatalf("got %d provider_failover events, want 3: %+v", len(failovers), failovers)
	}
	if failovers[0]["from"] != "claude" || failovers[0]["to"] != "openrouter" {
		t.Errorf("failover[0] = %+v", failovers[0])
	}
	if failovers[1]["from"] != "openrouter" || failovers[1]["to"] != "nebius" {
		t.Errorf("failover[1] = %+v", failovers[1])
	}
	if failovers[2]["from"] != "claude" || failovers[2]["to"] != "nebius" || failovers[2]["circuit_open"] != true {
		t.Errorf("failover[2] = %+v", failovers[2])
	}
}

func TestSupervisor_CallWithFallback_NonFailoverError(t *testing.T) {
	deps := newTestDeps(t)
	var bCalls atomic.Int32
	pA := &fakeProvider{
		name: "a",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{}, fmt.Errorf("bad input: %w", provider.ErrWorkerFailed)
		},
	}
	pB := &fakeProvider{
		name: "b",
		run: func(context.Context, string, provider.RunOptions, chan<- provider.Event) (provider.RunResult, error) {
			bCalls.Add(1)
			return provider.RunResult{FinalText: "ok"}, nil
		},
	}
	_ = deps.Registry.Register(pA, false)
	_ = deps.Registry.Register(pB, false)

	router := provider.NewFallbackRouter(provider.FallbackRouterConfig{
		Registry: deps.Registry,
		Chains:   map[string][]string{"a": {"a", "b"}},
	})
	sup := New(deps)
	_, used, err := sup.CallWithFallback(context.Background(), router, "", "", pA, func(ctx context.Context, prov provider.AgentProvider) (provider.RunResult, error) {
		return prov.RunHeadless(ctx, "hi", provider.RunOptions{}, nil)
	})
	if !errors.Is(err, provider.ErrWorkerFailed) || used != "a" || bCalls.Load() != 0 {
		t.Fatalf("unexpected failover on non-failover error: used=%q err=%v bCalls=%d", used, err, bCalls.Load())
	}
}
