package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseFallbackWorkers(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"", nil},
		{"   , , ", nil},
		{"claude,openrouter,nebius", []string{"claude", "openrouter", "nebius"}},
		{" claude , openrouter , claude , nebius ", []string{"claude", "openrouter", "nebius"}},
	}
	for _, tc := range cases {
		got := ParseFallbackWorkers(tc.raw)
		if !equalSlices(got, tc.want) {
			t.Errorf("ParseFallbackWorkers(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	t.Setenv(EnvFallbackWorkers, "claude,nebius")
	if got := ParseFallbackWorkersFromEnv(nil); !equalSlices(got, []string{"claude", "nebius"}) {
		t.Errorf("process env = %v", got)
	}
	if got := ParseFallbackWorkersFromEnv([]string{EnvFallbackWorkers + "=openrouter,nebius"}); !equalSlices(got, []string{"openrouter", "nebius"}) {
		t.Errorf("override env = %v", got)
	}
}

func TestFallbackConfig_ValidateAndDefaults(t *testing.T) {
	var zero FallbackConfig
	if zero.Cooldown() != 60*time.Second {
		t.Errorf("default Cooldown = %v, want 60s", zero.Cooldown())
	}
	if zero.MaxCooldown() != 0 {
		t.Errorf("default MaxCooldown = %v, want 0", zero.MaxCooldown())
	}
	if zero.HasChains() {
		t.Error("zero HasChains = true, want false")
	}
	if err := zero.Validate(); err != nil {
		t.Fatalf("zero Validate: %v", err)
	}

	okCfg := FallbackConfig{
		Chains:             map[string][]string{"claude": {"claude", "openrouter", "nebius"}},
		CooldownSeconds:    45,
		MaxCooldownSeconds: 300,
	}
	if err := okCfg.Validate(); err != nil {
		t.Fatalf("ok Validate: %v", err)
	}
	if okCfg.Cooldown() != 45*time.Second || okCfg.MaxCooldown() != 300*time.Second || !okCfg.HasChains() {
		t.Errorf("ok accessors wrong: cd=%v max=%v has=%v", okCfg.Cooldown(), okCfg.MaxCooldown(), okCfg.HasChains())
	}

	bad := []struct {
		name string
		cfg  FallbackConfig
		want string
	}{
		{"negative cooldown", FallbackConfig{CooldownSeconds: -1}, "cooldown_seconds"},
		{"negative max cooldown", FallbackConfig{MaxCooldownSeconds: -5}, "max_cooldown_seconds"},
		{"empty key", FallbackConfig{Chains: map[string][]string{" ": {"claude"}}}, "provider key"},
		{"empty member", FallbackConfig{Chains: map[string][]string{"claude": {"claude", ""}}}, "provider name"},
	}
	for _, tc := range bad {
		if err := tc.cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.want)
		}
	}
}

func TestEffectiveFallbackConfig(t *testing.T) {
	t.Setenv(EnvFallbackWorkers, "openrouter,nebius")
	t.Setenv(EnvFallbackCooldownSeconds, "90")

	base := FallbackConfig{
		Chains:          map[string][]string{"claude": {"claude", "openrouter"}},
		CooldownSeconds: 30,
	}
	merged, defaultChain := EffectiveFallbackConfig(base, nil)
	if merged.CooldownSeconds != 90 {
		t.Errorf("CooldownSeconds = %d, want 90 from env", merged.CooldownSeconds)
	}
	if !equalSlices(defaultChain, []string{"openrouter", "nebius"}) {
		t.Errorf("defaultChain = %v", defaultChain)
	}
	if !equalSlices(merged.Chains["claude"], []string{"claude", "openrouter"}) {
		t.Errorf("chains lost: %v", merged.Chains)
	}
	// Mutating merged must not mutate base.
	merged.Chains["claude"][0] = "changed"
	if base.Chains["claude"][0] != "claude" {
		t.Error("EffectiveFallbackConfig aliased base slice")
	}
}

func TestZDRAndRedactPIIEnv(t *testing.T) {
	t.Setenv(EnvZDR, "")
	t.Setenv(EnvRedactPII, "")

	if ZDREnabled(false, nil) || !ZDREnabled(true, nil) {
		t.Error("ZDREnabled should respect cfgVal when env unset")
	}
	if RedactPIIEnabled(false, nil) || !RedactPIIEnabled(true, nil) {
		t.Error("RedactPIIEnabled should respect cfgVal when env unset")
	}

	t.Setenv(EnvZDR, "1")
	t.Setenv(EnvRedactPII, "true")
	if !ZDREnabled(false, nil) {
		t.Error("UTA_ZDR=1 should enable ZDR")
	}
	if !RedactPIIEnabled(false, nil) {
		t.Error("UTA_REDACT_PII=true should enable PII redaction")
	}
	// Per-call env overrides process env.
	if ZDREnabled(true, []string{"UTA_ZDR=0"}) {
		t.Error("UTA_ZDR=0 override should disable ZDR")
	}
	if RedactPIIEnabled(true, []string{"UTA_REDACT_PII=false"}) {
		t.Error("UTA_REDACT_PII=false override should disable PII redaction")
	}
}

func TestLoadRuntimeConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := `
fallback:
  chains:
    claude: [claude, openrouter, nebius]
  cooldown_seconds: 45
  max_cooldown_seconds: 300
zdr: true
redact_pii: true
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRuntimeConfig(path)
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}
	if !cfg.ZDR || !cfg.RedactPII || cfg.Fallback.CooldownSeconds != 45 || cfg.Fallback.MaxCooldownSeconds != 300 {
		t.Fatalf("loaded = %+v", cfg)
	}
	if !equalSlices(cfg.Fallback.Chains["claude"], []string{"claude", "openrouter", "nebius"}) {
		t.Fatalf("chains = %v", cfg.Fallback.Chains)
	}

	// Empty file returns zero config.
	emptyPath := filepath.Join(dir, "empty.yaml")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	emptyCfg, err := LoadRuntimeConfig(emptyPath)
	if err != nil || emptyCfg.ZDR || emptyCfg.RedactPII || emptyCfg.Fallback.HasChains() {
		t.Fatalf("empty config = %+v err=%v", emptyCfg, err)
	}

	// Unknown field fails KnownFields check.
	badPath := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badPath, []byte("unknown_flag: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRuntimeConfig(badPath); err == nil {
		t.Fatal("expected parse error for unknown field")
	}

	// ResolveRuntimeConfig applies env overrides cleanly.
	t.Setenv(EnvZDR, "0")
	t.Setenv(EnvRedactPII, "0")
	resolved := ResolveRuntimeConfig(cfg, []string{"UTA_ZDR=1"})
	if !resolved.ZDR || resolved.RedactPII {
		t.Fatalf("ResolveRuntimeConfig = %+v, want ZDR=true RedactPII=false", resolved)
	}
}
