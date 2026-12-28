package engine

import (
	"context"
	"errors"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

type fallbackRouterCtxKey struct{}

// WithFallbackRouter attaches a shared FallbackRouter to ctx so every
// concurrent provider call in a run observes the same circuit-breaker state.
func WithFallbackRouter(ctx context.Context, r *provider.FallbackRouter) context.Context {
	return context.WithValue(ctx, fallbackRouterCtxKey{}, r)
}

// FallbackRouterFromContext returns the FallbackRouter attached to ctx, or
// nil when fallback routing is disabled for the run.
func FallbackRouterFromContext(ctx context.Context) *provider.FallbackRouter {
	if ctx == nil {
		return nil
	}
	if r, ok := ctx.Value(fallbackRouterCtxKey{}).(*provider.FallbackRouter); ok {
		return r
	}
	return nil
}

// NewFallbackRouter constructs a *provider.FallbackRouter from a YAML
// config.FallbackConfig merged with environment overrides
// (UTA_FALLBACK_WORKERS, UTA_FALLBACK_COOLDOWN_SECONDS). Returns nil when no
// fallback chains or fallback worker env list are configured so callers can
// skip routing with a simple nil check.
func NewFallbackRouter(registry *provider.Registry, cfg config.FallbackConfig, env []string) *provider.FallbackRouter {
	merged, defaultChain := config.EffectiveFallbackConfig(cfg, env)
	if !merged.HasChains() && len(defaultChain) == 0 {
		return nil
	}
	return provider.NewFallbackRouter(provider.FallbackRouterConfig{
		Registry:     registry,
		Chains:       merged.Chains,
		DefaultChain: defaultChain,
		Cooldown:     merged.Cooldown(),
		MaxCooldown:  merged.MaxCooldown(),
	})
}

// CallWithFallback executes callFn for primary, failing over along router's
// ordered provider chain when an attempt fails with a failover-eligible
// infrastructure error (ErrAuth, ErrQuota, ErrTransport, 429/5xx).
//
// When router is nil or has no fallback candidates beyond primary, callFn is
// invoked directly with primary, keeping zero-overhead behavior when fallback
// is unconfigured.
//
// Returns the provider.RunResult, the name of the provider that served (or
// last failed) the call, and any terminal error.
func CallWithFallback(
	ctx context.Context,
	router *provider.FallbackRouter,
	primary provider.AgentProvider,
	callFn func(ctx context.Context, prov provider.AgentProvider) (provider.RunResult, error),
	onFailover provider.FailoverFunc,
) (provider.RunResult, string, error) {
	if callFn == nil {
		return provider.RunResult{}, "", errors.New("CallWithFallback: callFn is nil")
	}
	primaryName := ""
	if primary != nil {
		primaryName = primary.Name()
	}
	if router == nil || !router.HasFallback(primaryName) {
		if primary == nil {
			return provider.RunResult{}, "", errors.New("CallWithFallback: primary provider is nil")
		}
		res, err := callFn(ctx, primary)
		return res, primaryName, err
	}
	return router.ExecuteWithCallback(ctx, primaryName, primary, callFn, onFailover)
}

// CallWithFallback routes a single Supervisor provider call through router
// (falling back to FallbackRouterFromContext(ctx) when router is nil) and
// emits trajectory.ProviderFailover events on failover transitions or when
// primary is bypassed due to an active circuit-breaker cooldown.
//
// Wave 2 wiring note: Supervisor.callProvider can invoke this helper directly
// around its single-provider execution body (skipping failover when resuming
// a provider-specific session ID, since sessions are not portable across
// backends).
func (s *Supervisor) CallWithFallback(
	ctx context.Context,
	router *provider.FallbackRouter,
	sessionID, subtaskID string,
	primary provider.AgentProvider,
	callFn func(ctx context.Context, prov provider.AgentProvider) (provider.RunResult, error),
) (provider.RunResult, string, error) {
	if router == nil {
		router = FallbackRouterFromContext(ctx)
	}
	primaryName := ""
	if primary != nil {
		primaryName = primary.Name()
	}
	emittedLive := false
	onFailover := func(from, to string, err error) {
		emittedLive = true
		if s != nil && s.deps.Recorder != nil && sessionID != "" {
			reason := ""
			if err != nil {
				reason = err.Error()
			}
			s.emit(sessionID, subtaskID, trajectory.ProviderFailover, map[string]any{
				"from":   from,
				"to":     to,
				"reason": reason,
			})
		}
	}

	res, used, err := CallWithFallback(ctx, router, primary, callFn, onFailover)
	if !emittedLive && primaryName != "" && used != "" && used != primaryName && s != nil && s.deps.Recorder != nil && sessionID != "" {
		payload := map[string]any{
			"from":         primaryName,
			"to":           used,
			"reason":       "circuit open (cooldown active)",
			"circuit_open": true,
		}
		if router != nil {
			if snap := router.State(primaryName); snap.LastError != "" {
				payload["last_error"] = snap.LastError
			}
		}
		s.emit(sessionID, subtaskID, trajectory.ProviderFailover, payload)
	}
	return res, used, err
}
