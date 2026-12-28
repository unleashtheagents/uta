package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type httpStatusError struct {
	code int
	msg  string
}

func (e httpStatusError) Error() string       { return e.msg }
func (e httpStatusError) HTTPStatusCode() int { return e.code }

type scriptedProvider struct {
	name      string
	available bool
	calls     atomic.Int32
	fn        func(ctx context.Context, prompt string, opts RunOptions, events chan<- Event) (RunResult, error)
}

func (p *scriptedProvider) Name() string { return p.name }

func (p *scriptedProvider) Detect(ctx context.Context) Detection {
	return Detection{Available: p.available, BinaryPath: "/fake/" + p.name}
}

func (p *scriptedProvider) RunHeadless(ctx context.Context, prompt string, opts RunOptions, events chan<- Event) (RunResult, error) {
	p.calls.Add(1)
	if p.fn == nil {
		return RunResult{FinalText: "from-" + p.name}, nil
	}
	return p.fn(ctx, prompt, opts, events)
}

func TestFailoverEligible(t *testing.T) {
	eligible := []error{
		fmt.Errorf("claude: %w: bad key", ErrAuth),
		fmt.Errorf("nebius: %w: rate limit", ErrQuota),
		fmt.Errorf("openrouter: %w: eof", ErrTransport),
		httpStatusError{code: 429, msg: "rate limited"},
		httpStatusError{code: 503, msg: "unavailable"},
		errors.New("gateway http 502 bad gateway"),
		errors.New("upstream status 429 too many requests"),
		errors.New("openrouter (500): internal error"),
	}
	for _, err := range eligible {
		if !FailoverEligible(err) {
			t.Errorf("FailoverEligible(%v) = false, want true", err)
		}
	}

	ineligible := []error{
		nil,
		context.Canceled,
		fmt.Errorf("cancelled: %w", context.Canceled),
		fmt.Errorf("bad prompt: %w", ErrWorkerFailed),
		errors.New("schema mismatch"),
		errors.New("budget exceeded"),
		errors.New("parse failure at line 502"),
		httpStatusError{code: 400, msg: "bad request"},
	}
	for _, err := range ineligible {
		if FailoverEligible(err) {
			t.Errorf("FailoverEligible(%v) = true, want false", err)
		}
	}
}

func TestFallbackRouter_OrderedFailoverAndCallback(t *testing.T) {
	reg := NewRegistry()
	pClaude := &scriptedProvider{
		name: "claude", available: true,
		fn: func(context.Context, string, RunOptions, chan<- Event) (RunResult, error) {
			return RunResult{}, fmt.Errorf("claude 429: %w", ErrQuota)
		},
	}
	pOR := &scriptedProvider{
		name: "openrouter", available: true,
		fn: func(context.Context, string, RunOptions, chan<- Event) (RunResult, error) {
			return RunResult{}, fmt.Errorf("openrouter 503: %w", ErrTransport)
		},
	}
	pNeb := &scriptedProvider{name: "nebius", available: true}
	for _, p := range []AgentProvider{pClaude, pOR, pNeb} {
		mustRegister(t, reg, p)
	}

	type hop struct {
		from, to string
		err      error
	}
	var hops []hop
	router := NewFallbackRouter(FallbackRouterConfig{
		Registry: reg,
		Chains:   map[string][]string{"claude": {"claude", "openrouter", "nebius"}},
		OnFailover: func(from, to string, err error) {
			hops = append(hops, hop{from: from, to: to, err: err})
		},
	})

	res, used, err := router.RunHeadless(context.Background(), "claude", "hello", RunOptions{}, nil)
	if err != nil {
		t.Fatalf("RunHeadless: %v", err)
	}
	if used != "nebius" || res.FinalText != "from-nebius" {
		t.Fatalf("got used=%q text=%q, want nebius / from-nebius", used, res.FinalText)
	}
	if len(hops) != 2 {
		t.Fatalf("failover hops = %+v, want 2", hops)
	}
	if hops[0].from != "claude" || hops[0].to != "openrouter" || !errors.Is(hops[0].err, ErrQuota) {
		t.Errorf("hop[0] = %+v", hops[0])
	}
	if hops[1].from != "openrouter" || hops[1].to != "nebius" || !errors.Is(hops[1].err, ErrTransport) {
		t.Errorf("hop[1] = %+v", hops[1])
	}
	if router.State("claude").State != CircuitOpen || router.State("openrouter").State != CircuitOpen {
		t.Errorf("failed providers should be open: claude=%+v or=%+v", router.State("claude"), router.State("openrouter"))
	}
	if router.State("nebius").State != CircuitClosed {
		t.Errorf("healthy provider should be closed: %+v", router.State("nebius"))
	}
}

func TestFallbackRouter_CircuitBreakerCooldownBackoffAndHalfOpen(t *testing.T) {
	reg := NewRegistry()
	var claudeShouldFail atomic.Bool
	claudeShouldFail.Store(true)

	pClaude := &scriptedProvider{
		name: "claude", available: true,
		fn: func(context.Context, string, RunOptions, chan<- Event) (RunResult, error) {
			if claudeShouldFail.Load() {
				return RunResult{}, fmt.Errorf("claude down: %w", ErrQuota)
			}
			return RunResult{FinalText: "claude-recovered"}, nil
		},
	}
	pOR := &scriptedProvider{name: "openrouter", available: true}
	mustRegister(t, reg, pClaude)
	mustRegister(t, reg, pOR)

	clock := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	advance := func(d time.Duration) {
		mu.Lock()
		clock = clock.Add(d)
		mu.Unlock()
	}

	router := NewFallbackRouter(FallbackRouterConfig{
		Registry:    reg,
		Chains:      map[string][]string{"claude": {"claude", "openrouter"}},
		Cooldown:    60 * time.Second,
		MaxCooldown: 200 * time.Second,
		Now:         now,
	})

	// Call 1 (t=0): claude fails -> opens 60s -> fails over to openrouter.
	_, used, err := router.RunHeadless(context.Background(), "claude", "p1", RunOptions{}, nil)
	if err != nil || used != "openrouter" {
		t.Fatalf("call 1: used=%q err=%v", used, err)
	}
	if pClaude.calls.Load() != 1 || pOR.calls.Load() != 1 {
		t.Fatalf("call 1 counts: claude=%d or=%d", pClaude.calls.Load(), pOR.calls.Load())
	}
	if snap := router.State("claude"); snap.State != CircuitOpen || snap.Cooldown != 60*time.Second || snap.ConsecutiveFailures != 1 {
		t.Fatalf("after call 1: snap=%+v", snap)
	}

	// Call 2 (t=30s): claude still open -> skipped without invoking claude!
	advance(30 * time.Second)
	_, used, err = router.RunHeadless(context.Background(), "claude", "p2", RunOptions{}, nil)
	if err != nil || used != "openrouter" {
		t.Fatalf("call 2: used=%q err=%v", used, err)
	}
	if pClaude.calls.Load() != 1 || pOR.calls.Load() != 2 {
		t.Fatalf("call 2 should skip open claude: claude=%d or=%d", pClaude.calls.Load(), pOR.calls.Load())
	}

	// Call 3 (t=60s): cooldown expired -> half-open probe hits claude, fails -> 120s backoff!
	advance(30 * time.Second)
	if snap := router.State("claude"); snap.State != CircuitHalfOpen {
		t.Fatalf("at t=60s: state=%q, want half_open", snap.State)
	}
	_, used, err = router.RunHeadless(context.Background(), "claude", "p3", RunOptions{}, nil)
	if err != nil || used != "openrouter" {
		t.Fatalf("call 3: used=%q err=%v", used, err)
	}
	if pClaude.calls.Load() != 2 {
		t.Fatalf("call 3 should have probed claude: calls=%d", pClaude.calls.Load())
	}
	if snap := router.State("claude"); snap.State != CircuitOpen || snap.Cooldown != 120*time.Second || snap.ConsecutiveFailures != 2 {
		t.Fatalf("after failed probe: snap=%+v", snap)
	}

	// Call 4 (t=150s, 90s into 120s cooldown): still open -> skipped!
	advance(90 * time.Second)
	_, used, err = router.RunHeadless(context.Background(), "claude", "p4", RunOptions{}, nil)
	if err != nil || used != "openrouter" || pClaude.calls.Load() != 2 {
		t.Fatalf("call 4: used=%q err=%v claudeCalls=%d", used, err, pClaude.calls.Load())
	}

	// Call 5 (t=180s, 120s elapsed): half-open probe fails again -> capped at 200s!
	advance(30 * time.Second)
	_, used, err = router.RunHeadless(context.Background(), "claude", "p5", RunOptions{}, nil)
	if err != nil || used != "openrouter" || pClaude.calls.Load() != 3 {
		t.Fatalf("call 5: used=%q err=%v claudeCalls=%d", used, err, pClaude.calls.Load())
	}
	if snap := router.State("claude"); snap.Cooldown != 200*time.Second || snap.ConsecutiveFailures != 3 {
		t.Fatalf("backoff cap not applied: snap=%+v", snap)
	}

	// Call 6 (t=380s, 200s elapsed): claude recovers -> half-open probe succeeds -> closed!
	advance(200 * time.Second)
	claudeShouldFail.Store(false)
	res, used, err := router.RunHeadless(context.Background(), "claude", "p6", RunOptions{}, nil)
	if err != nil || used != "claude" || res.FinalText != "claude-recovered" {
		t.Fatalf("call 6 recovery: used=%q text=%q err=%v", used, res.FinalText, err)
	}
	if snap := router.State("claude"); snap.State != CircuitClosed || snap.ConsecutiveFailures != 0 {
		t.Fatalf("after recovery: snap=%+v", snap)
	}
}

func TestFallbackRouter_AllProvidersOpenReturnsErrCircuitOpen(t *testing.T) {
	reg := NewRegistry()
	pA := &scriptedProvider{
		name: "a", available: true,
		fn: func(context.Context, string, RunOptions, chan<- Event) (RunResult, error) {
			return RunResult{}, fmt.Errorf("a 429: %w", ErrQuota)
		},
	}
	pB := &scriptedProvider{
		name: "b", available: true,
		fn: func(context.Context, string, RunOptions, chan<- Event) (RunResult, error) {
			return RunResult{}, fmt.Errorf("b 503: %w", ErrTransport)
		},
	}
	mustRegister(t, reg, pA)
	mustRegister(t, reg, pB)

	clock := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	router := NewFallbackRouter(FallbackRouterConfig{
		Registry: reg,
		Chains:   map[string][]string{"a": {"a", "b"}},
		Cooldown: 60 * time.Second,
		Now:      func() time.Time { return clock },
	})

	_, _, err := router.RunHeadless(context.Background(), "a", "hi", RunOptions{}, nil)
	if !errors.Is(err, ErrTransport) {
		t.Fatalf("first call expected last error ErrTransport, got %v", err)
	}
	if pA.calls.Load() != 1 || pB.calls.Load() != 1 {
		t.Fatalf("first call counts: a=%d b=%d", pA.calls.Load(), pB.calls.Load())
	}

	// Second call during cooldown fails fast with ErrCircuitOpen without hitting either backend.
	clock = clock.Add(10 * time.Second)
	_, _, err = router.RunHeadless(context.Background(), "a", "hi", RunOptions{}, nil)
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("second call expected ErrCircuitOpen, got %v", err)
	}
	if pA.calls.Load() != 1 || pB.calls.Load() != 1 {
		t.Fatalf("second call must not hit open providers: a=%d b=%d", pA.calls.Load(), pB.calls.Load())
	}

	// Reset restores closed state.
	router.ResetAll()
	if len(router.Snapshots()) != 0 {
		t.Fatalf("Snapshots after ResetAll = %v, want empty", router.Snapshots())
	}
}

func TestFallbackRouter_NonFailoverErrorDoesNotFailoverOrTrip(t *testing.T) {
	reg := NewRegistry()
	pA := &scriptedProvider{
		name: "a", available: true,
		fn: func(context.Context, string, RunOptions, chan<- Event) (RunResult, error) {
			return RunResult{}, fmt.Errorf("syntax error: %w", ErrWorkerFailed)
		},
	}
	pB := &scriptedProvider{name: "b", available: true}
	mustRegister(t, reg, pA)
	mustRegister(t, reg, pB)

	var failoverCalled bool
	router := NewFallbackRouter(FallbackRouterConfig{
		Registry:   reg,
		Chains:     map[string][]string{"a": {"a", "b"}},
		OnFailover: func(string, string, error) { failoverCalled = true },
	})

	_, used, err := router.RunHeadless(context.Background(), "a", "hi", RunOptions{}, nil)
	if !errors.Is(err, ErrWorkerFailed) || used != "a" {
		t.Fatalf("got used=%q err=%v", used, err)
	}
	if failoverCalled || pB.calls.Load() != 0 {
		t.Fatalf("non-failover error triggered failover: called=%v bCalls=%d", failoverCalled, pB.calls.Load())
	}
	if router.State("a").State != CircuitClosed {
		t.Fatalf("non-failover error tripped circuit: %+v", router.State("a"))
	}
}

func TestFallbackRouter_ConcurrentSingleHalfOpenProbe(t *testing.T) {
	reg := NewRegistry()
	probeEntered := make(chan struct{})
	releaseProbe := make(chan struct{})

	pA := &scriptedProvider{
		name: "a", available: true,
		fn: func(context.Context, string, RunOptions, chan<- Event) (RunResult, error) {
			select {
			case <-probeEntered:
			default:
				close(probeEntered)
			}
			<-releaseProbe
			return RunResult{FinalText: "probe-ok"}, nil
		},
	}
	pB := &scriptedProvider{name: "b", available: true}
	mustRegister(t, reg, pA)
	mustRegister(t, reg, pB)

	clock := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}

	router := NewFallbackRouter(FallbackRouterConfig{
		Registry: reg,
		Chains:   map[string][]string{"a": {"a", "b"}},
		Cooldown: 30 * time.Second,
		Now:      now,
	})
	router.RecordFailure("a", ErrQuota)

	// Advance past cooldown so "a" is half-open.
	mu.Lock()
	clock = clock.Add(31 * time.Second)
	mu.Unlock()

	var wg sync.WaitGroup
	// Launch goroutine 1 to acquire the single half-open probe on "a".
	wg.Add(1)
	var probeUsed string
	go func() {
		defer wg.Done()
		_, u, err := router.RunHeadless(context.Background(), "a", "probe", RunOptions{}, nil)
		if err != nil {
			t.Errorf("probe call err: %v", err)
		}
		probeUsed = u
	}()
	<-probeEntered

	// While probe is in flight, 5 concurrent callers must skip "a" and use "b".
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, u, err := router.RunHeadless(context.Background(), "a", "concurrent", RunOptions{}, nil)
			if err != nil {
				t.Errorf("concurrent call err: %v", err)
			}
			if u != "b" {
				t.Errorf("concurrent caller used %q while probe in flight, want b", u)
			}
		}()
	}

	// Give peers time to run against "b" while probe holds "a".
	deadline := time.Now().Add(2 * time.Second)
	for pB.calls.Load() < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(releaseProbe)
	wg.Wait()

	if probeUsed != "a" || pA.calls.Load() != 1 || pB.calls.Load() != 5 {
		t.Fatalf("probeUsed=%q aCalls=%d bCalls=%d", probeUsed, pA.calls.Load(), pB.calls.Load())
	}
	if router.State("a").State != CircuitClosed {
		t.Fatalf("after probe succeeded, state=%+v, want closed", router.State("a"))
	}
}

func TestFallbackRouter_ChainForAndAsProvider(t *testing.T) {
	reg := NewRegistry()
	mustRegister(t, reg, &scriptedProvider{name: "claude", available: false})
	mustRegister(t, reg, &scriptedProvider{name: "openrouter", available: true})

	router := NewFallbackRouter(FallbackRouterConfig{
		Registry:     reg,
		Chains:       map[string][]string{"claude": {"openrouter", "nebius"}},
		DefaultChain: []string{"openrouter", "nebius"},
	})

	if got := router.ChainFor("claude"); len(got) != 3 || got[0] != "claude" || got[1] != "openrouter" || got[2] != "nebius" {
		t.Fatalf("ChainFor(claude) = %v", got)
	}
	if got := router.ChainFor("gemini"); len(got) != 3 || got[0] != "gemini" || got[1] != "openrouter" || got[2] != "nebius" {
		t.Fatalf("ChainFor(gemini) = %v", got)
	}
	if got := router.ChainFor("openrouter"); len(got) != 2 || got[0] != "openrouter" || got[1] != "nebius" {
		t.Fatalf("ChainFor(openrouter) = %v", got)
	}

	asProv := router.AsProvider("claude")
	if det := asProv.Detect(context.Background()); !det.Available || det.BinaryPath != "/fake/openrouter" {
		t.Fatalf("AsProvider.Detect = %+v", det)
	}
}

func TestFallbackRouter_SkipsOpenMiddleProviderOnFailover(t *testing.T) {
	reg := NewRegistry()
	pA := &scriptedProvider{
		name: "a", available: true,
		fn: func(context.Context, string, RunOptions, chan<- Event) (RunResult, error) {
			return RunResult{}, fmt.Errorf("a failed: %w", ErrAuth)
		},
	}
	pB := &scriptedProvider{name: "b", available: true}
	pC := &scriptedProvider{name: "c", available: true}
	for _, p := range []AgentProvider{pA, pB, pC} {
		mustRegister(t, reg, p)
	}

	var from, to string
	clock := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	router := NewFallbackRouter(FallbackRouterConfig{
		Registry: reg,
		Chains:   map[string][]string{"a": {"a", "b", "c"}},
		Cooldown: 60 * time.Second,
		Now:      func() time.Time { return clock },
		OnFailover: func(f, tName string, _ error) {
			from, to = f, tName
		},
	})
	// Pre-open "b".
	router.RecordFailure("b", ErrQuota)

	res, used, err := router.RunHeadless(context.Background(), "a", "hi", RunOptions{}, nil)
	if err != nil || used != "c" || res.FinalText != "from-c" {
		t.Fatalf("got used=%q res=%+v err=%v", used, res, err)
	}
	if pB.calls.Load() != 0 {
		t.Fatalf("open middle provider b should not be called, got %d", pB.calls.Load())
	}
	if from != "a" || to != "c" {
		t.Fatalf("OnFailover = (%q -> %q), want (a -> c)", from, to)
	}
}

func TestUsageJSONOmitEmpty(t *testing.T) {
	plain := Usage{TokensIn: 100, TokensOut: 50}
	b, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if s != `{"tokens_in":100,"tokens_out":50}` {
		t.Fatalf("zero cache fields must be omitted: %s", s)
	}

	cached := RunResult{TokensIn: 1000, TokensOut: 200, CacheReadTokens: 800, CacheWriteTokens: 100}.Usage()
	b2, err := json.Marshal(cached)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Usage
	if err := json.Unmarshal(b2, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded != cached {
		t.Fatalf("round-trip Usage = %+v, want %+v", decoded, cached)
	}
}
