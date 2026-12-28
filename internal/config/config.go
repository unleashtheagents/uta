package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Environment variables controlling Sprint S4 gateway fallback, OpenRouter
// Zero Data Retention (ZDR), and opt-in PII redaction.
const (
	EnvFallbackWorkers         = "UTA_FALLBACK_WORKERS"
	EnvFallbackCooldownSeconds = "UTA_FALLBACK_COOLDOWN_SECONDS"
	EnvZDR                     = "UTA_ZDR"
	EnvRedactPII               = "UTA_REDACT_PII"
)

// DefaultFallbackCooldownSeconds is the default circuit-breaker cooldown
// duration in seconds before a failed provider is probed again.
const DefaultFallbackCooldownSeconds = 60

// FallbackConfig configures ordered provider failover chains and per-provider
// circuit-breaker cooldowns.
type FallbackConfig struct {
	// Chains maps a primary provider name to its ordered fallback chain, e.g.
	// {"claude": ["claude", "openrouter", "nebius"]}.
	Chains map[string][]string `yaml:"chains,omitempty" json:"chains,omitempty"`
	// CooldownSeconds is the base circuit-breaker cooldown in seconds before a
	// tripped provider enters half-open retry (default 60).
	CooldownSeconds int `yaml:"cooldown_seconds,omitempty" json:"cooldown_seconds,omitempty"`
	// MaxCooldownSeconds caps exponential backoff across repeated consecutive
	// failures of the same provider in seconds (0 uses router default).
	MaxCooldownSeconds int `yaml:"max_cooldown_seconds,omitempty" json:"max_cooldown_seconds,omitempty"`
}

// Cooldown returns the configured base circuit-breaker cooldown, defaulting
// to 60s when CooldownSeconds <= 0.
func (f FallbackConfig) Cooldown() time.Duration {
	if f.CooldownSeconds > 0 {
		return time.Duration(f.CooldownSeconds) * time.Second
	}
	return time.Duration(DefaultFallbackCooldownSeconds) * time.Second
}

// MaxCooldown returns the configured backoff cap, or 0 when unspecified (so
// the router applies its own default cap).
func (f FallbackConfig) MaxCooldown() time.Duration {
	if f.MaxCooldownSeconds > 0 {
		return time.Duration(f.MaxCooldownSeconds) * time.Second
	}
	return 0
}

// HasChains reports whether at least one non-empty fallback chain is declared.
func (f FallbackConfig) HasChains() bool {
	for _, chain := range f.Chains {
		if len(chain) > 0 {
			return true
		}
	}
	return false
}

// Validate checks FallbackConfig for invalid values.
func (f FallbackConfig) Validate() error {
	if f.CooldownSeconds < 0 {
		return errors.New("fallback.cooldown_seconds must be >= 0")
	}
	if f.MaxCooldownSeconds < 0 {
		return errors.New("fallback.max_cooldown_seconds must be >= 0")
	}
	for primary, chain := range f.Chains {
		if strings.TrimSpace(primary) == "" {
			return errors.New("fallback.chains: provider key must be non-empty")
		}
		for i, member := range chain {
			if strings.TrimSpace(member) == "" {
				return fmt.Errorf("fallback.chains.%s[%d]: provider name must be non-empty", primary, i)
			}
		}
	}
	return nil
}

// RuntimeConfig holds optional gateway-level runtime configuration (fallback
// routing, OpenRouter ZDR, and opt-in PII redaction) that can be loaded from
// YAML and overridden via environment variables.
type RuntimeConfig struct {
	Fallback  FallbackConfig `yaml:"fallback,omitempty" json:"fallback,omitempty"`
	ZDR       bool           `yaml:"zdr,omitempty" json:"zdr,omitempty"`
	RedactPII bool           `yaml:"redact_pii,omitempty" json:"redact_pii,omitempty"`
}

// Validate validates the runtime configuration.
func (c *RuntimeConfig) Validate() error {
	if c == nil {
		return nil
	}
	return c.Fallback.Validate()
}

// LoadRuntimeConfig reads and validates a RuntimeConfig YAML file.
func LoadRuntimeConfig(path string) (*RuntimeConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg RuntimeConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

// ParseFallbackWorkers parses a comma-separated provider list (such as the
// value of UTA_FALLBACK_WORKERS="claude,openrouter,nebius") into a trimmed,
// deduplicated ordered slice. Empty tokens are ignored.
func ParseFallbackWorkers(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		name := strings.TrimSpace(p)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ParseFallbackWorkersFromEnv reads UTA_FALLBACK_WORKERS from env (falling
// back to process environment) and parses it via ParseFallbackWorkers.
func ParseFallbackWorkersFromEnv(env []string) []string {
	raw, ok := lookupEnv(env, EnvFallbackWorkers)
	if !ok {
		return nil
	}
	return ParseFallbackWorkers(raw)
}

// EffectiveFallbackConfig merges a YAML FallbackConfig with environment
// overrides (UTA_FALLBACK_WORKERS and UTA_FALLBACK_COOLDOWN_SECONDS). It
// returns the merged FallbackConfig and any default chain parsed from
// UTA_FALLBACK_WORKERS.
func EffectiveFallbackConfig(cfg FallbackConfig, env []string) (FallbackConfig, []string) {
	merged := FallbackConfig{
		CooldownSeconds:    cfg.CooldownSeconds,
		MaxCooldownSeconds: cfg.MaxCooldownSeconds,
	}
	if len(cfg.Chains) > 0 {
		merged.Chains = make(map[string][]string, len(cfg.Chains))
		for k, v := range cfg.Chains {
			cp := make([]string, len(v))
			copy(cp, v)
			merged.Chains[k] = cp
		}
	}
	if raw, ok := lookupEnv(env, EnvFallbackCooldownSeconds); ok && strings.TrimSpace(raw) != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 {
			merged.CooldownSeconds = n
		}
	}
	defaultChain := ParseFallbackWorkersFromEnv(env)
	return merged, defaultChain
}

// ZDRFromEnv reads UTA_ZDR from env (falling back to process environment).
// set is true when UTA_ZDR is explicitly configured to a recognized boolean.
func ZDRFromEnv(env []string) (val bool, set bool) {
	return parseBoolEnv(env, EnvZDR)
}

// ZDREnabled returns the effective OpenRouter Zero Data Retention flag,
// allowing UTA_ZDR to override cfgVal.
func ZDREnabled(cfgVal bool, env []string) bool {
	if v, ok := ZDRFromEnv(env); ok {
		return v
	}
	return cfgVal
}

// RedactPIIFromEnv reads UTA_REDACT_PII from env (falling back to process
// environment). set is true when UTA_REDACT_PII is explicitly configured to a
// recognized boolean.
func RedactPIIFromEnv(env []string) (val bool, set bool) {
	return parseBoolEnv(env, EnvRedactPII)
}

// RedactPIIEnabled returns the effective opt-in PII redaction flag, allowing
// UTA_REDACT_PII to override cfgVal.
func RedactPIIEnabled(cfgVal bool, env []string) bool {
	if v, ok := RedactPIIFromEnv(env); ok {
		return v
	}
	return cfgVal
}

// ResolveRuntimeConfig applies environment overrides (UTA_FALLBACK_WORKERS,
// UTA_FALLBACK_COOLDOWN_SECONDS, UTA_ZDR, UTA_REDACT_PII) on top of base.
func ResolveRuntimeConfig(base *RuntimeConfig, env []string) RuntimeConfig {
	var out RuntimeConfig
	if base != nil {
		out = *base
	}
	out.Fallback, _ = EffectiveFallbackConfig(out.Fallback, env)
	out.ZDR = ZDREnabled(out.ZDR, env)
	out.RedactPII = RedactPIIEnabled(out.RedactPII, env)
	return out
}

func lookupEnv(env []string, key string) (string, bool) {
	var (
		val   string
		found bool
	)
	if v, ok := os.LookupEnv(key); ok {
		val = v
		found = true
	}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && k == key {
			val = v
			found = true
		}
	}
	return val, found
}

func parseBoolEnv(env []string, key string) (bool, bool) {
	raw, ok := lookupEnv(env, key)
	if !ok {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on", "yes":
		return true, true
	case "0", "false", "off", "no":
		return false, true
	default:
		return false, false
	}
}
