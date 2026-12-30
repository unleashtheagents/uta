package privacy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/unleashtheagents/uta/internal/paths"
)

// Mode controls how the local privacy shield processes outbound and inbound payloads.
type Mode string

const (
	// ModeOff disables the local privacy shield completely.
	ModeOff Mode = "off"
	// ModeDeterministic runs local deterministic detectors (hard secrets one-way,
	// PII via internal/redact, internal hostnames/RFC1918 IPs, and .uta/privacy.yaml
	// custom terms) without requiring a local SLM.
	ModeDeterministic Mode = "deterministic"
	// ModeHybrid runs Stage 1 deterministic detectors plus Stage 2 local SLM
	// span extraction (Ollama or llama-server).
	ModeHybrid Mode = "hybrid"
)

// Vault storage modes, local SLM runtime options, defaults, and environment overrides.
const (
	VaultModeEphemeral = "ephemeral"
	VaultModePersisted = "persisted"

	RuntimeAuto        = "auto"
	RuntimeOllama      = "ollama"
	RuntimeLlamaServer = "llama-server"

	DefaultModelPreset = "osmosis-0.6b"

	EnvPrivacyShield   = "UTA_PRIVACY_SHIELD"
	EnvPrivacyModel    = "UTA_PRIVACY_MODEL"
	EnvPrivacyEndpoint = "UTA_PRIVACY_ENDPOINT"
)

const (
	coreMaxCategoryLen      = 24
	coreMaxCustomPatternLen = 1024
)

// ParseMode parses a privacy shield mode string ("", "off", "deterministic", "hybrid").
// Empty input parses as ModeOff.
func ParseMode(raw string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ModeOff):
		return ModeOff, nil
	case string(ModeDeterministic):
		return ModeDeterministic, nil
	case string(ModeHybrid):
		return ModeHybrid, nil
	default:
		return "", fmt.Errorf("invalid privacy mode %q: expected off, deterministic, or hybrid", raw)
	}
}

// Valid reports whether m is one of the known privacy modes.
func (m Mode) Valid() bool {
	switch m {
	case ModeOff, ModeDeterministic, ModeHybrid:
		return true
	default:
		return false
	}
}

// Enabled reports whether the privacy shield is active (deterministic or hybrid).
func (m Mode) Enabled() bool {
	return m == ModeDeterministic || m == ModeHybrid
}

// BoolPtr returns a pointer to b. Convenience helper for optional boolean Config fields.
func BoolPtr(b bool) *bool {
	return &b
}

// SanitizeCategory normalizes a placeholder category label to uppercase [A-Z0-9_]
// with no consecutive underscores, no leading/trailing underscores, and bounded
// length so generated placeholders never exceed the streaming holdback limit.
// Empty or punctuation-only inputs default to "CUSTOM".
func SanitizeCategory(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return "CUSTOM"
	}
	var b strings.Builder
	b.Grow(len(s))
	lastUnderscore := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		isValid := (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isValid {
			b.WriteByte(c)
			lastUnderscore = false
			continue
		}
		if !lastUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	out := strings.Trim(b.String(), "_")
	if len(out) > coreMaxCategoryLen {
		out = strings.TrimRight(out[:coreMaxCategoryLen], "_")
	}
	if out == "" {
		return "CUSTOM"
	}
	return out
}

// CustomTerm declares a user-configured literal or regex sensitive term in
// .uta/privacy.yaml.
type CustomTerm struct {
	Value   string `yaml:"value,omitempty" json:"value,omitempty"`
	Pattern string `yaml:"pattern,omitempty" json:"pattern,omitempty"`
	Type    string `yaml:"type,omitempty" json:"type,omitempty"`

	compiledPattern *regexp.Regexp
	compiledLiteral *regexp.Regexp
}

// NormalizedType returns the sanitized uppercase placeholder category for the term.
func (t CustomTerm) NormalizedType() string {
	return SanitizeCategory(t.Type)
}

// Compile validates t and compiles its literal and/or regex matchers safely.
func (t *CustomTerm) Compile() (*regexp.Regexp, error) {
	if t == nil {
		return nil, errors.New("nil custom term")
	}
	if strings.TrimSpace(t.Value) == "" && strings.TrimSpace(t.Pattern) == "" {
		return nil, errors.New("custom term must specify value or pattern")
	}
	t.Type = SanitizeCategory(t.Type)
	if t.Value != "" {
		litRE, err := regexp.Compile("(?i)" + regexp.QuoteMeta(t.Value))
		if err != nil {
			return nil, fmt.Errorf("compile literal custom term %q: %w", t.Value, err)
		}
		t.compiledLiteral = litRE
	}
	if t.Pattern != "" {
		if len(t.Pattern) > coreMaxCustomPatternLen {
			return nil, fmt.Errorf("custom term pattern length %d exceeds maximum %d", len(t.Pattern), coreMaxCustomPatternLen)
		}
		re, err := regexp.Compile(t.Pattern)
		if err != nil {
			return nil, fmt.Errorf("compile custom term pattern %q: %w", t.Pattern, err)
		}
		t.compiledPattern = re
		return re, nil
	}
	return nil, nil
}

// Config configures the local privacy shield loaded from ~/.uta/privacy.yaml,
// <repo>/.uta/privacy.yaml, and environment overrides.
type Config struct {
	Mode                  Mode         `yaml:"mode,omitempty" json:"mode"`
	VaultMode             string       `yaml:"vault_mode,omitempty" json:"vault_mode"`
	PreserveSecretsOneWay *bool        `yaml:"preserve_secrets_one_way,omitempty" json:"preserve_secrets_one_way"`
	ModelPreset           string       `yaml:"model_preset,omitempty" json:"model_preset"`
	Runtime               string       `yaml:"runtime,omitempty" json:"runtime"`
	Endpoint              string       `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	FailClosed            *bool        `yaml:"fail_closed,omitempty" json:"fail_closed"`
	CustomTerms           []CustomTerm `yaml:"custom_terms,omitempty" json:"custom_terms,omitempty"`
	Categories            []string     `yaml:"categories,omitempty" json:"categories,omitempty"`

	// UTAHome is an optional runtime-only home path (used when VaultMode == "persisted")
	// and is never serialized to YAML/JSON.
	UTAHome string `yaml:"-" json:"-"`
}

// DefaultConfig returns a Config populated with safe defaults.
func DefaultConfig() Config {
	return Config{
		Mode:                  ModeOff,
		VaultMode:             VaultModeEphemeral,
		PreserveSecretsOneWay: BoolPtr(true),
		ModelPreset:           DefaultModelPreset,
		Runtime:               RuntimeAuto,
		FailClosed:            BoolPtr(true),
	}
}

// PreserveSecrets reports whether hard secrets should remain one-way scrubbed
// via internal/redact (defaults to true).
func (c Config) PreserveSecrets() bool {
	if c.PreserveSecretsOneWay == nil {
		return true
	}
	return *c.PreserveSecretsOneWay
}

// IsFailClosed reports whether ModeHybrid should fail closed when the local SLM
// extractor is unavailable (defaults to true).
func (c Config) IsFailClosed() bool {
	if c.FailClosed == nil {
		return true
	}
	return *c.FailClosed
}

// EffectiveVaultMode returns the normalized vault mode (default "ephemeral").
func (c Config) EffectiveVaultMode() string {
	v := strings.ToLower(strings.TrimSpace(c.VaultMode))
	if v == "" {
		return VaultModeEphemeral
	}
	return v
}

// EffectiveModelPreset returns the configured model preset or DefaultModelPreset.
func (c Config) EffectiveModelPreset() string {
	m := strings.TrimSpace(c.ModelPreset)
	if m == "" {
		return DefaultModelPreset
	}
	return m
}

// EffectiveRuntime returns the normalized runtime setting (default "auto").
func (c Config) EffectiveRuntime() string {
	r := strings.ToLower(strings.TrimSpace(c.Runtime))
	if r == "" {
		return RuntimeAuto
	}
	return r
}

// AllowsCategory reports whether reversible masking should apply to category.
// When Config.Categories is empty, all categories are allowed.
func (c Config) AllowsCategory(category string) bool {
	if len(c.Categories) == 0 {
		return true
	}
	want := SanitizeCategory(category)
	for _, allowed := range c.Categories {
		if SanitizeCategory(allowed) == want {
			return true
		}
	}
	return false
}

// NormalizeAndValidate fills default values, sanitizes categories, compiles
// custom term patterns, and validates every field in c.
func (c *Config) NormalizeAndValidate() error {
	if c == nil {
		return errors.New("nil privacy config")
	}
	mode, err := ParseMode(string(c.Mode))
	if err != nil {
		return err
	}
	c.Mode = mode

	c.VaultMode = c.EffectiveVaultMode()
	switch c.VaultMode {
	case VaultModeEphemeral, VaultModePersisted:
	default:
		return fmt.Errorf("invalid vault_mode %q: expected ephemeral or persisted", c.VaultMode)
	}

	if c.PreserveSecretsOneWay == nil {
		c.PreserveSecretsOneWay = BoolPtr(true)
	}
	if c.FailClosed == nil {
		c.FailClosed = BoolPtr(true)
	}

	c.ModelPreset = c.EffectiveModelPreset()

	c.Runtime = c.EffectiveRuntime()
	switch c.Runtime {
	case RuntimeAuto, RuntimeOllama, RuntimeLlamaServer:
	default:
		return fmt.Errorf("invalid runtime %q: expected auto, ollama, or llama-server", c.Runtime)
	}

	c.Endpoint = strings.TrimSpace(c.Endpoint)
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("invalid endpoint %q: expected http(s) URL with host", c.Endpoint)
		}
	}

	if len(c.CustomTerms) > 0 {
		terms := make([]CustomTerm, len(c.CustomTerms))
		copy(terms, c.CustomTerms)
		for i := range terms {
			if _, err := terms[i].Compile(); err != nil {
				return fmt.Errorf("custom_terms[%d]: %w", i, err)
			}
		}
		c.CustomTerms = terms
	}

	if len(c.Categories) > 0 {
		seen := make(map[string]bool, len(c.Categories))
		norm := make([]string, 0, len(c.Categories))
		for _, cat := range c.Categories {
			if strings.TrimSpace(cat) == "" {
				continue
			}
			s := SanitizeCategory(cat)
			if !seen[s] {
				seen[s] = true
				norm = append(norm, s)
			}
		}
		c.Categories = norm
	}

	return nil
}

// Validate validates a copy of c without mutating the receiver.
func (c Config) Validate() error {
	cp := c
	return cp.NormalizeAndValidate()
}

// LoadConfig loads and merges privacy configuration from:
//  1. <utaHome>/privacy.yaml (when utaHome is non-empty and the file exists),
//  2. <repoDir>/.uta/privacy.yaml (when repoDir is non-empty and the file exists),
//  3. environment overrides (UTA_PRIVACY_SHIELD, UTA_PRIVACY_MODEL, UTA_PRIVACY_ENDPOINT).
//
// It returns the effective validated Config, the ordered list of sources applied,
// and any parse or validation error. Missing YAML files are ignored.
func LoadConfig(repoDir, utaHome string) (Config, []string, error) {
	cfg := DefaultConfig()
	cfg.UTAHome = strings.TrimSpace(utaHome)

	var sources []string
	var globalPath string

	if strings.TrimSpace(utaHome) != "" {
		globalPath = filepath.Clean(filepath.Join(utaHome, "privacy.yaml"))
		raw, loaded, err := coreReadConfigFile(globalPath)
		if err != nil {
			return Config{}, nil, err
		}
		if loaded {
			coreMergeConfig(&cfg, raw)
			sources = append(sources, globalPath)
		}
	}

	if strings.TrimSpace(repoDir) != "" {
		repoPath := filepath.Clean(filepath.Join(repoDir, paths.ProjectStateName, "privacy.yaml"))
		if repoPath != globalPath {
			raw, loaded, err := coreReadConfigFile(repoPath)
			if err != nil {
				return Config{}, nil, err
			}
			if loaded {
				coreMergeConfig(&cfg, raw)
				sources = append(sources, repoPath)
			}
		}
	}

	if v, ok := os.LookupEnv(EnvPrivacyShield); ok && strings.TrimSpace(v) != "" {
		m, err := ParseMode(v)
		if err != nil {
			return Config{}, nil, fmt.Errorf("%s: %w", EnvPrivacyShield, err)
		}
		cfg.Mode = m
		sources = append(sources, "env:"+EnvPrivacyShield)
	}
	if v, ok := os.LookupEnv(EnvPrivacyModel); ok && strings.TrimSpace(v) != "" {
		cfg.ModelPreset = strings.TrimSpace(v)
		sources = append(sources, "env:"+EnvPrivacyModel)
	}
	if v, ok := os.LookupEnv(EnvPrivacyEndpoint); ok && strings.TrimSpace(v) != "" {
		cfg.Endpoint = strings.TrimSpace(v)
		sources = append(sources, "env:"+EnvPrivacyEndpoint)
	}

	if err := cfg.NormalizeAndValidate(); err != nil {
		return Config{}, nil, err
	}
	return cfg, sources, nil
}

// SaveConfig validates and atomically writes cfg as YAML to path with 0600 permissions.
func SaveConfig(path string, cfg Config) error {
	if err := cfg.NormalizeAndValidate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal privacy config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create privacy config directory: %w", err)
	}
	return paths.WriteFileAtomic(path, data, 0o600)
}

func coreReadConfigFile(path string) (Config, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{}, false, nil
		}
		return Config{}, false, fmt.Errorf("read %s: %w", path, err)
	}
	var raw Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, false, fmt.Errorf("parse %s: %w", path, err)
	}
	return raw, true, nil
}

func coreMergeConfig(dst *Config, overlay Config) {
	if strings.TrimSpace(string(overlay.Mode)) != "" {
		dst.Mode = overlay.Mode
	}
	if strings.TrimSpace(overlay.VaultMode) != "" {
		dst.VaultMode = overlay.VaultMode
	}
	if overlay.PreserveSecretsOneWay != nil {
		dst.PreserveSecretsOneWay = BoolPtr(*overlay.PreserveSecretsOneWay)
	}
	if strings.TrimSpace(overlay.ModelPreset) != "" {
		dst.ModelPreset = overlay.ModelPreset
	}
	if strings.TrimSpace(overlay.Runtime) != "" {
		dst.Runtime = overlay.Runtime
	}
	if strings.TrimSpace(overlay.Endpoint) != "" {
		dst.Endpoint = overlay.Endpoint
	}
	if overlay.FailClosed != nil {
		dst.FailClosed = BoolPtr(*overlay.FailClosed)
	}
	if len(overlay.CustomTerms) > 0 {
		type termKey struct {
			value   string
			pattern string
			typ     string
		}
		seen := make(map[termKey]bool, len(dst.CustomTerms))
		for _, t := range dst.CustomTerms {
			seen[termKey{t.Value, t.Pattern, SanitizeCategory(t.Type)}] = true
		}
		for _, t := range overlay.CustomTerms {
			k := termKey{t.Value, t.Pattern, SanitizeCategory(t.Type)}
			if !seen[k] {
				seen[k] = true
				dst.CustomTerms = append(dst.CustomTerms, t)
			}
		}
	}
	if len(overlay.Categories) > 0 {
		cp := make([]string, len(overlay.Categories))
		copy(cp, overlay.Categories)
		dst.Categories = cp
	}
}
