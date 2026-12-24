package provider

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// detectTimeout bounds a single provider's Detect() call so one misbehaving
// agent binary (e.g., a hanging `--version`) can't stall DetectAll, while
// leaving headroom for Node-based CLIs cold-starting on first run.
const detectTimeout = 10 * time.Second

// detectConcurrency caps how many Detect() calls run in parallel. Each Detect
// typically spawns a subprocess, so unbounded fan-out across many declarative
// providers could hit OS process limits.
const detectConcurrency = 8

// Registry holds all known providers — built-ins registered at startup plus any
// declarative YAML providers loaded from ~/.uta/providers/.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]AgentProvider
}

func NewRegistry() *Registry {
	return &Registry{providers: map[string]AgentProvider{}}
}

// Register adds a provider. Later registrations with the same name overwrite
// only if force is true — built-ins win by default so a stray YAML can't
// shadow them silently.
func (r *Registry) Register(p AgentProvider, force bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.providers[p.Name()]; exists && !force {
		return fmt.Errorf("provider %q already registered", p.Name())
	}
	r.providers[p.Name()] = p
	return nil
}

func (r *Registry) Get(name string) (AgentProvider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	return p, ok
}

// Names returns all registered provider names sorted alphabetically.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.providers))
	for n := range r.providers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// GetAvailable runs DetectAll and returns the providers whose Detect()
// reported Available=true, sorted by name. Callers that already hold a
// Detection map should filter it directly — this helper exists for sites
// that only need the available subset and would otherwise duplicate the
// DetectAll-plus-filter boilerplate.
func (r *Registry) GetAvailable(ctx context.Context) []AgentProvider {
	detections := r.DetectAll(ctx)
	available := make([]string, 0, len(detections))
	for name, d := range detections {
		if d.Available {
			available = append(available, name)
		}
	}
	sort.Strings(available)
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]AgentProvider, 0, len(available))
	for _, n := range available {
		if p, ok := r.providers[n]; ok {
			out = append(out, p)
		}
	}
	return out
}

// DetectAll runs Detect() on every registered provider, in parallel. Results
// come back keyed by provider name. If a provider's Detect() returns without
// setting Detection.Err but the per-detection context deadline expired,
// DetectAll annotates the result with a wrapped timeout error so callers like
// `uta doctor` can show actionable feedback instead of silently swallowing it.
func (r *Registry) DetectAll(ctx context.Context) map[string]Detection {
	r.mu.RLock()
	providers := make([]AgentProvider, 0, len(r.providers))
	for _, p := range r.providers {
		providers = append(providers, p)
	}
	r.mu.RUnlock()

	out := make(map[string]Detection, len(providers))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, detectConcurrency)
	for _, p := range providers {
		wg.Add(1)
		go func(p AgentProvider) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			dctx, cancel := context.WithTimeout(ctx, detectTimeout)
			defer cancel()
			d := p.Detect(dctx)
			if d.Err == nil && dctx.Err() != nil && !d.Available {
				d.Err = fmt.Errorf("detect %s: %w", p.Name(), dctx.Err())
				if d.Notes == "" {
					d.Notes = fmt.Sprintf("detection timed out after %s", detectTimeout)
				}
			}
			mu.Lock()
			out[p.Name()] = d
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	return out
}
