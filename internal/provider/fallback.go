package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ErrCircuitOpen is returned when every candidate in a fallback chain is
// currently in an open circuit-breaker cooldown window.
var ErrCircuitOpen = errors.New("provider circuit open")

const (
	// DefaultFallbackCooldown is the base duration a tripped provider stays
	// in the open circuit state before transitioning to half-open retry.
	DefaultFallbackCooldown = 60 * time.Second
	// DefaultFallbackMaxCooldown caps exponential backoff across repeated
	// consecutive failures of the same provider.
	DefaultFallbackMaxCooldown = 10 * time.Minute
	// DefaultChainKey is the map key in FallbackRouterConfig.Chains that
	// applies as a default fallback list for any primary without its own entry.
	DefaultChainKey = "*"
)

// CircuitState represents the circuit-breaker status for one provider.
type CircuitState string

const (
	CircuitClosed   CircuitState = "closed"
	CircuitOpen     CircuitState = "open"
	CircuitHalfOpen CircuitState = "half_open"
)

// CircuitSnapshot is a point-in-time read-only view of one provider's circuit
// breaker state, suitable for observability and diagnostics.
type CircuitSnapshot struct {
	Provider            string        `json:"provider"`
	State               CircuitState  `json:"state"`
	ConsecutiveFailures int           `json:"consecutive_failures"`
	Cooldown            time.Duration `json:"cooldown,omitempty"`
	OpenUntil           time.Time     `json:"open_until,omitempty"`
	LastError           string        `json:"last_error,omitempty"`
	LastFailureAt       time.Time     `json:"last_failure_at,omitempty"`
}

// FailoverFunc is invoked whenever a live provider attempt fails with a
// failover-eligible error and the router advances to the next candidate.
type FailoverFunc func(from, to string, err error)

// FallbackRouterConfig configures a FallbackRouter.
type FallbackRouterConfig struct {
	// Registry resolves provider names in fallback chains to AgentProvider
	// instances.
	Registry *Registry
	// Chains maps a primary provider name to its ordered candidate chain, e.g.
	// {"claude": ["claude", "openrouter", "nebius"]}. If the primary name is
	// omitted from its chain, it is automatically prepended. Use DefaultChainKey
	// ("*") or DefaultChain to supply a chain for primaries without a dedicated
	// entry.
	Chains map[string][]string
	// DefaultChain is an ordered fallback list used when primary has no
	// explicit entry in Chains.
	DefaultChain []string
	// Cooldown is the base circuit-breaker open duration before a half-open
	// retry is allowed. Defaults to DefaultFallbackCooldown (60s).
	Cooldown time.Duration
	// MaxCooldown caps exponential backoff across repeated consecutive
	// failures of the same provider. Defaults to DefaultFallbackMaxCooldown
	// (10m), or Cooldown if Cooldown is larger.
	MaxCooldown time.Duration
	// OnFailover is an optional callback invoked whenever a live attempt fails
	// and the router fails over to the next provider in the chain.
	OnFailover FailoverFunc
	// Now returns the current time; defaults to time.Now. Intended for tests.
	Now func() time.Time
}

var retryableHTTPStatusRE = regexp.MustCompile(`(?i)(?:\b(?:http|status)\s*(?:429|5\d{2})\b|\((?:429|5\d{2})\))`)

// FailoverEligible reports whether err represents an infrastructure failure
// (auth, quota/429, transport/5xx) that another provider in the fallback chain
// could plausibly handle. Semantic worker failures, budget errors, and caller
// cancellations return false so they do not burn secondary providers or trip
// circuit breakers.
func FailoverEligible(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, ErrAuth) || errors.Is(err, ErrQuota) || errors.Is(err, ErrTransport) {
		return true
	}
	var statusErr interface{ HTTPStatusCode() int }
	if errors.As(err, &statusErr) {
		code := statusErr.HTTPStatusCode()
		if code == 429 || (code >= 500 && code <= 599) {
			return true
		}
	}
	if !errors.Is(err, context.DeadlineExceeded) && retryableHTTPStatusRE.MatchString(err.Error()) {
		return true
	}
	return false
}

type circuitEntry struct {
	failures      int
	openUntil     time.Time
	lastCooldown  time.Duration
	lastErr       string
	lastFailureAt time.Time
	probeInFlight bool
}

// FallbackRouter routes provider calls through ordered failover chains with
// thread-safe, per-provider circuit-breaker cooldowns, exponential backoff,
// and half-open probe recovery.
type FallbackRouter struct {
	registry     *Registry
	chains       map[string][]string
	defaultChain []string
	cooldown     time.Duration
	maxCooldown  time.Duration
	onFailover   FailoverFunc
	nowFn        func() time.Time

	mu       sync.Mutex
	circuits map[string]*circuitEntry
}

// NewFallbackRouter constructs a thread-safe FallbackRouter from cfg.
func NewFallbackRouter(cfg FallbackRouterConfig) *FallbackRouter {
	cd := cfg.Cooldown
	if cd <= 0 {
		cd = DefaultFallbackCooldown
	}
	maxCD := cfg.MaxCooldown
	if maxCD <= 0 {
		maxCD = DefaultFallbackMaxCooldown
	}
	if maxCD < cd {
		maxCD = cd
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	chains := make(map[string][]string, len(cfg.Chains))
	var defaultChain []string
	for k, v := range cfg.Chains {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		cleaned := dedupeNames(v)
		if len(cleaned) == 0 {
			continue
		}
		if key == DefaultChainKey {
			defaultChain = cleaned
			continue
		}
		chains[key] = cleaned
	}
	if len(cfg.DefaultChain) > 0 {
		defaultChain = dedupeNames(cfg.DefaultChain)
	}

	return &FallbackRouter{
		registry:     cfg.Registry,
		chains:       chains,
		defaultChain: defaultChain,
		cooldown:     cd,
		maxCooldown:  maxCD,
		onFailover:   cfg.OnFailover,
		nowFn:        nowFn,
		circuits:     make(map[string]*circuitEntry),
	}
}

func dedupeNames(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func (r *FallbackRouter) now() time.Time {
	return r.nowFn()
}

// ChainFor returns the ordered, deduplicated candidate provider list for
// primary. If primary has an explicit entry in Chains, that chain is returned
// (with primary prepended if absent); otherwise DefaultChain (or Chains["*"])
// is appended after primary.
func (r *FallbackRouter) ChainFor(primary string) []string {
	primary = strings.TrimSpace(primary)
	if r == nil {
		if primary == "" {
			return nil
		}
		return []string{primary}
	}
	if primary == "" {
		if len(r.defaultChain) == 0 {
			return nil
		}
		cp := make([]string, len(r.defaultChain))
		copy(cp, r.defaultChain)
		return cp
	}
	if explicit, ok := r.chains[primary]; ok {
		return prependPrimary(primary, explicit)
	}
	if len(r.defaultChain) > 0 {
		return prependPrimary(primary, r.defaultChain)
	}
	return []string{primary}
}

func prependPrimary(primary string, chain []string) []string {
	for _, c := range chain {
		if c == primary {
			// Primary is already present; if it's first keep order verbatim,
			// otherwise move it to the front so the requested primary is tried first.
			if chain[0] == primary {
				cp := make([]string, len(chain))
				copy(cp, chain)
				return cp
			}
			out := make([]string, 0, len(chain))
			out = append(out, primary)
			for _, other := range chain {
				if other != primary {
					out = append(out, other)
				}
			}
			return out
		}
	}
	out := make([]string, 0, len(chain)+1)
	out = append(out, primary)
	out = append(out, chain...)
	return out
}

// HasFallback reports whether primary resolves to more than one candidate in
// this router.
func (r *FallbackRouter) HasFallback(primary string) bool {
	return len(r.ChainFor(primary)) > 1
}

// Execute invokes fn for each eligible provider in primary's fallback chain
// until one succeeds, a non-failover-eligible error occurs, or all candidates
// are exhausted or in cooldown. Returns the RunResult, the provider name that
// served (or last failed) the call, and any terminal error.
func (r *FallbackRouter) Execute(
	ctx context.Context,
	primary string,
	fn func(ctx context.Context, prov AgentProvider) (RunResult, error),
) (RunResult, string, error) {
	return r.ExecuteWithCallback(ctx, primary, nil, fn, nil)
}

// ExecuteWithCallback is like Execute, but accepts an optional pre-resolved
// primaryProv fallback (used if primary is not registered in the router's
// Registry) and an optional per-call onFailover callback invoked in addition
// to the router's configured OnFailover.
func (r *FallbackRouter) ExecuteWithCallback(
	ctx context.Context,
	primary string,
	primaryProv AgentProvider,
	fn func(ctx context.Context, prov AgentProvider) (RunResult, error),
	onFailover FailoverFunc,
) (RunResult, string, error) {
	if primary == "" && primaryProv != nil {
		primary = primaryProv.Name()
	}
	chain := r.ChainFor(primary)
	if len(chain) == 0 {
		return RunResult{}, "", errors.New("fallback router: empty provider chain")
	}

	var (
		lastRes          RunResult
		lastErr          error
		lastFailedName   string
		skippedOpen      int
		earliestOpenName string
		earliestOpenAt   time.Time
	)

	for _, name := range chain {
		prov := r.resolveProvider(name, primaryProv)
		if prov == nil {
			continue
		}

		allowed, isProbe, openUntil := r.tryAcquire(name)
		if !allowed {
			skippedOpen++
			if !openUntil.IsZero() && (earliestOpenAt.IsZero() || openUntil.Before(earliestOpenAt)) {
				earliestOpenAt = openUntil
				earliestOpenName = name
			}
			continue
		}

		if lastFailedName != "" && lastErr != nil {
			r.notifyFailover(lastFailedName, name, lastErr, onFailover)
		}

		res, callErr := r.invokeSafe(ctx, name, isProbe, prov, fn)
		if callErr == nil {
			r.RecordSuccess(name)
			return res, name, nil
		}

		if !FailoverEligible(callErr) {
			r.releaseProbe(name, isProbe)
			return res, name, callErr
		}

		r.RecordFailure(name, callErr)
		lastRes = res
		lastErr = callErr
		lastFailedName = name
	}

	if lastErr != nil {
		return lastRes, lastFailedName, lastErr
	}
	if skippedOpen > 0 {
		now := r.now()
		detail := "cooldown active"
		if earliestOpenName != "" && !earliestOpenAt.IsZero() {
			rem := earliestOpenAt.Sub(now)
			if rem < 0 {
				rem = 0
			}
			detail = fmt.Sprintf("next retry: %s in %s", earliestOpenName, rem.Round(time.Millisecond))
		}
		return RunResult{}, "", fmt.Errorf("fallback chain %v: all providers in cooldown (%s): %w", chain, detail, ErrCircuitOpen)
	}
	return RunResult{}, "", fmt.Errorf("fallback chain %v: no registered providers", chain)
}

func (r *FallbackRouter) resolveProvider(name string, primaryProv AgentProvider) AgentProvider {
	if r != nil && r.registry != nil {
		if p, ok := r.registry.Get(name); ok {
			return p
		}
	}
	if primaryProv != nil && primaryProv.Name() == name {
		return primaryProv
	}
	return nil
}

func (r *FallbackRouter) invokeSafe(
	ctx context.Context,
	name string,
	isProbe bool,
	prov AgentProvider,
	fn func(ctx context.Context, prov AgentProvider) (RunResult, error),
) (res RunResult, err error) {
	completed := false
	defer func() {
		if !completed && isProbe {
			r.releaseProbe(name, true)
		}
	}()
	res, err = fn(ctx, prov)
	completed = true
	return res, err
}

func (r *FallbackRouter) notifyFailover(from, to string, err error, extra FailoverFunc) {
	if r != nil && r.onFailover != nil {
		r.onFailover(from, to, err)
	}
	if extra != nil {
		extra(from, to, err)
	}
}

// RunHeadless routes a headless prompt invocation through primary's fallback
// chain using the router's Registry.
func (r *FallbackRouter) RunHeadless(
	ctx context.Context,
	primary string,
	prompt string,
	opts RunOptions,
	events chan<- Event,
) (RunResult, string, error) {
	return r.Execute(ctx, primary, func(ctx context.Context, prov AgentProvider) (RunResult, error) {
		return prov.RunHeadless(ctx, prompt, opts, events)
	})
}

// AsProvider wraps primary's fallback chain as a standard AgentProvider.
func (r *FallbackRouter) AsProvider(primary string) AgentProvider {
	return &routedProvider{router: r, primary: primary}
}

type routedProvider struct {
	router  *FallbackRouter
	primary string
}

func (p *routedProvider) Name() string { return p.primary }

func (p *routedProvider) Detect(ctx context.Context) Detection {
	for _, name := range p.router.ChainFor(p.primary) {
		if p.router.registry == nil {
			break
		}
		if prov, ok := p.router.registry.Get(name); ok {
			if det := prov.Detect(ctx); det.Available {
				return det
			}
		}
	}
	return Detection{
		Available: false,
		Notes:     fmt.Sprintf("no available provider in fallback chain %v", p.router.ChainFor(p.primary)),
	}
}

func (p *routedProvider) RunHeadless(ctx context.Context, prompt string, opts RunOptions, events chan<- Event) (RunResult, error) {
	res, _, err := p.router.RunHeadless(ctx, p.primary, prompt, opts, events)
	return res, err
}

func (r *FallbackRouter) tryAcquire(name string) (allowed bool, isProbe bool, openUntil time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.circuits[name]
	if !ok || e.failures == 0 {
		return true, false, time.Time{}
	}
	now := r.now()
	if now.Before(e.openUntil) {
		return false, false, e.openUntil
	}
	if e.probeInFlight {
		return false, false, e.openUntil
	}
	e.probeInFlight = true
	return true, true, time.Time{}
}

func (r *FallbackRouter) releaseProbe(name string, isProbe bool) {
	if !isProbe {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.circuits[name]; ok {
		e.probeInFlight = false
	}
}

// RecordSuccess marks providerName healthy, closing its circuit and resetting
// its consecutive failure counter.
func (r *FallbackRouter) RecordSuccess(providerName string) {
	if r == nil || providerName == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.circuits, providerName)
}

// RecordFailure records a failover-eligible failure for providerName, opening
// its circuit with exponential backoff capped at MaxCooldown.
func (r *FallbackRouter) RecordFailure(providerName string, err error) {
	if r == nil || providerName == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.circuits[providerName]
	if !ok {
		e = &circuitEntry{}
		r.circuits[providerName] = e
	}
	now := r.now()
	e.failures++
	cd := r.backoffFor(e.failures)
	e.lastCooldown = cd
	e.openUntil = now.Add(cd)
	e.lastFailureAt = now
	if err != nil {
		e.lastErr = err.Error()
	}
	e.probeInFlight = false
}

func (r *FallbackRouter) backoffFor(failures int) time.Duration {
	if failures <= 1 {
		return r.cooldown
	}
	shift := failures - 1
	if shift > 30 {
		return r.maxCooldown
	}
	d := r.cooldown
	for i := 0; i < shift; i++ {
		if d > r.maxCooldown/2 {
			return r.maxCooldown
		}
		d *= 2
	}
	if d > r.maxCooldown || d <= 0 {
		return r.maxCooldown
	}
	return d
}

// State returns the current circuit-breaker snapshot for providerName.
func (r *FallbackRouter) State(providerName string) CircuitSnapshot {
	if r == nil {
		return CircuitSnapshot{Provider: providerName, State: CircuitClosed}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.circuits[providerName]
	if !ok || e.failures == 0 {
		return CircuitSnapshot{Provider: providerName, State: CircuitClosed}
	}
	return r.snapshotLocked(providerName, e, r.now())
}

// Snapshots returns circuit-breaker snapshots for every provider that has
// recorded circuit state.
func (r *FallbackRouter) Snapshots() map[string]CircuitSnapshot {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := make(map[string]CircuitSnapshot, len(r.circuits))
	for name, e := range r.circuits {
		if e.failures == 0 {
			continue
		}
		out[name] = r.snapshotLocked(name, e, now)
	}
	return out
}

func (r *FallbackRouter) snapshotLocked(name string, e *circuitEntry, now time.Time) CircuitSnapshot {
	state := CircuitOpen
	if !now.Before(e.openUntil) {
		state = CircuitHalfOpen
	}
	return CircuitSnapshot{
		Provider:            name,
		State:               state,
		ConsecutiveFailures: e.failures,
		Cooldown:            e.lastCooldown,
		OpenUntil:           e.openUntil,
		LastError:           e.lastErr,
		LastFailureAt:       e.lastFailureAt,
	}
}

// Reset clears circuit-breaker state for a single provider.
func (r *FallbackRouter) Reset(providerName string) {
	r.RecordSuccess(providerName)
}

// ResetAll clears circuit-breaker state for all providers.
func (r *FallbackRouter) ResetAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.circuits = make(map[string]*circuitEntry)
}
