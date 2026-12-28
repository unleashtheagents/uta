package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Provider descriptor kinds.
const (
	// ProviderKindCLI wraps an agent CLI: uta starts the binary and reads
	// its output. It is the kind of a descriptor that names none.
	ProviderKindCLI = "cli"
	// ProviderKindOpenAI is an OpenAI-compatible chat-completions endpoint
	// that uta drives with its own agent loop and tools.
	ProviderKindOpenAI = "openai"
	// ProviderKindACP wraps an Agent Client Protocol (ACP) JSON-RPC 2.0 stdio
	// agent binary driven by uta's bidirectional ACP client.
	ProviderKindACP = "acp"
)

// ProviderDescriptor is the on-disk shape of a YAML file under
// ~/.uta/providers/. It lets users add a provider without recompiling uta:
// an agent CLI (kind: cli, the default), an OpenAI-compatible model
// endpoint (kind: openai), or an ACP stdio agent (kind: acp).
type ProviderDescriptor struct {
	Name  string `yaml:"name"`
	Kind  string `yaml:"kind"`
	Notes string `yaml:"notes"`

	// kind: cli and kind: acp
	Binary       string                       `yaml:"binary"`
	Args         []string                     `yaml:"args,omitempty"` // kind: acp subprocess args (e.g. ["acp"] or ["--experimental-acp"])
	Env          map[string]string            `yaml:"env,omitempty"`  // kind: acp optional environment variables
	Mode         string                       `yaml:"mode,omitempty"` // kind: acp optional default ACP mode id
	Detect       ProviderDescriptorDetect     `yaml:"detect"`
	Invocation   ProviderDescriptorInvocation `yaml:"invocation"`
	Output       ProviderDescriptorOutput     `yaml:"output"`
	Capabilities []string                     `yaml:"capabilities"`

	// kind: openai
	API     ProviderDescriptorAPI              `yaml:"api"`
	Model   string                             `yaml:"model"`   // default model
	Roles   map[string]string                  `yaml:"roles"`   // model per orchestration role
	Aliases map[string]string                  `yaml:"aliases"` // short name -> model id
	Pricing map[string]ProviderDescriptorPrice `yaml:"pricing"` // by model id; "*" prices the rest
	Options ProviderDescriptorOptions          `yaml:"options"`

	// Force=true lets a user override a built-in with the same name.
	Force bool `yaml:"force"`

	// Source path is populated by the loader for diagnostics.
	Source string `yaml:"-"`
}

type ProviderDescriptorDetect struct {
	Args         []string `yaml:"args"`          // args passed to the binary for version probe; default ["--version"]
	VersionRegex string   `yaml:"version_regex"` // first capture group is the version; default '(\d+\.\d+(?:\.\d+)?)'
}

type ProviderDescriptorInvocation struct {
	Argv       []string `yaml:"argv"`        // template strings with {{prompt}}, {{output_format}}, {{workdir}}
	Stdin      string   `yaml:"stdin"`       // optional; if non-empty, prompt is fed via stdin (template)
	ResumeArgv []string `yaml:"resume_argv"` // optional; presence implies the provider supports resume
	// MCPConfigArgv is appended to the final argv only when the engine has
	// materialized an MCP config file for this run (opts.MCPConfigPath
	// non-empty). Use the {{mcp_config}} template var to interpolate the
	// path — e.g. ["--mcp-config", "{{mcp_config}}"]. Empty means the
	// provider has no per-invocation MCP flag, so the bridge's config path
	// is dropped on the floor for this provider (which is the right call
	// when the underlying CLI ingests MCP servers from its own user
	// config rather than from a CLI flag).
	MCPConfigArgv []string          `yaml:"mcp_config_argv"`
	Env           map[string]string `yaml:"env"`
}

type ProviderDescriptorOutput struct {
	// Format is "stream-json" or "text". stream-json: each stdout line is a
	// JSON object; uta extracts SessionIDField and FinalTextField when found.
	// text: stdout is captured verbatim as the final answer.
	Format         string            `yaml:"format"`
	SessionIDField string            `yaml:"session_id_field"`
	FinalTextField string            `yaml:"final_text_field"`
	TextField      string            `yaml:"text_field"` // field within message blocks that holds assistant text; default "text"
	EventDispatch  map[string]string `yaml:"event_dispatch"`
}

// ProviderDescriptorAPI locates an OpenAI-compatible endpoint.
type ProviderDescriptorAPI struct {
	// BaseURL is the API root that /chat/completions is appended to, e.g.
	// http://localhost:11434/v1. The <NAME>_BASE_URL variable overrides it.
	BaseURL string `yaml:"base_url"`
	// KeyEnv names the environment variable that holds the API key; default
	// <NAME>_API_KEY. The key itself never goes into a descriptor.
	KeyEnv string `yaml:"key_env"`
	// KeyOptional marks an endpoint that works without a key, such as a
	// model server on localhost.
	KeyOptional bool `yaml:"key_optional"`
	// Headers are sent with every request. A value may reference
	// environment variables as ${VAR}, for services that take their key in
	// a header of their own.
	Headers map[string]string `yaml:"headers"`
}

// ProviderDescriptorPrice is a model's list price in U.S. dollars per one
// million tokens. With prices set, runs report cost and --budget-usd holds.
// CacheReadUSDPerMtok and CacheWriteUSDPerMtok are optional; when zero, cache
// reads default to 10% of InputUSDPerMtok (90% off) and cache writes default
// to 125% of InputUSDPerMtok (1.25x).
type ProviderDescriptorPrice struct {
	InputUSDPerMtok      float64 `yaml:"input_usd_per_mtok"`
	OutputUSDPerMtok     float64 `yaml:"output_usd_per_mtok"`
	CacheReadUSDPerMtok  float64 `yaml:"cache_read_usd_per_mtok,omitempty"`
	CacheWriteUSDPerMtok float64 `yaml:"cache_write_usd_per_mtok,omitempty"`
}

// ProviderDescriptorOptions are per-provider defaults of the agent loop.
// Every one can be overridden for a single run with UTA_<NAME>_<OPTION>.
type ProviderDescriptorOptions struct {
	Stream               *bool    `yaml:"stream"`                 // false: one JSON response per turn instead of SSE
	MaxTokens            *int     `yaml:"max_tokens"`             // output cap per completion
	MaxTokensParam       string   `yaml:"max_tokens_param"`       // max_tokens (default) | max_completion_tokens
	Temperature          *float64 `yaml:"temperature"`            //
	MaxToolRounds        *int     `yaml:"max_tool_rounds"`        // tool-calling rounds per turn (default 12)
	MaxRetries           *int     `yaml:"max_retries"`            // on 429 / 5xx / transport errors (default 3)
	CompactHistoryTokens *int     `yaml:"compact_history_tokens"` // compaction threshold (default 40000); 0 = never
	ReasoningEffort      string   `yaml:"reasoning_effort"`       // sent as reasoning_effort on planning and work calls
	ServiceTier          string   `yaml:"service_tier"`           //
	SystemPrompt         string   `yaml:"system_prompt"`          // prepended to every new conversation
	InjectRules          *bool    `yaml:"inject_rules"`           // add AGENTS.md / CLAUDE.md / skills to the system prompt
	MCP                  *bool    `yaml:"mcp"`                    // false: ignore MCP servers
	Sentinel             *bool    `yaml:"sentinel"`               // screen write/run tool calls with the sentinel role's model
	SentinelStrict       *bool    `yaml:"sentinel_strict"`        // a FAIL blocks file writes too, not only commands
	TextToolCalls        *bool    `yaml:"text_tool_calls"`        // false: never run tool calls a model wrote as plain text
	ZDR                  *bool    `yaml:"zdr,omitempty"`          // true: include OpenRouter provider.zdr=true
	PromptCache          *bool    `yaml:"prompt_cache,omitempty"` // true: enable Anthropic ephemeral system prompt caching
}

// ProviderRoles are the orchestration roles a `roles:` map may assign a
// model to.
var ProviderRoles = []string{"planner", "worker", "synthesis", "judge", "compact", "sentinel"}

// LoadProvidersDir scans dir for *.yaml descriptors and returns the parsed list.
// Files that fail to parse are skipped but the error is collected so callers
// can surface it (uta doctor / uta providers --refresh).
func LoadProvidersDir(dir string) ([]*ProviderDescriptor, []error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []error{err}
	}
	var out []*ProviderDescriptor
	var errs []error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		full := filepath.Join(dir, name)
		d, err := LoadProviderDescriptor(full)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", full, err))
			continue
		}
		out = append(out, d)
	}
	return out, errs
}

func LoadProviderDescriptor(path string) (*ProviderDescriptor, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var d ProviderDescriptor
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	d.Source = path
	if err := d.Validate(); err != nil {
		return nil, err
	}
	d.applyDefaults()
	return &d, nil
}

// IsOpenAI reports whether the descriptor describes an OpenAI-compatible
// endpoint rather than an agent CLI.
func (d *ProviderDescriptor) IsOpenAI() bool {
	return strings.EqualFold(strings.TrimSpace(d.Kind), ProviderKindOpenAI)
}

// IsACP reports whether the descriptor describes an ACP JSON-RPC 2.0 stdio
// agent subprocess (`kind: acp`).
func (d *ProviderDescriptor) IsACP() bool {
	return strings.EqualFold(strings.TrimSpace(d.Kind), ProviderKindACP)
}

// ACPArgs returns the subprocess argument template for a `kind: acp`
// descriptor, honoring top-level `args:` first and falling back to
// `invocation.argv` when provided.
func (d *ProviderDescriptor) ACPArgs() []string {
	if len(d.Args) > 0 {
		return d.Args
	}
	return d.Invocation.Argv
}

// ACPEnv merges optional `invocation.env` and top-level `env` for a `kind: acp`
// descriptor (top-level `env` wins on key collision).
func (d *ProviderDescriptor) ACPEnv() map[string]string {
	if len(d.Env) == 0 && len(d.Invocation.Env) == 0 {
		return nil
	}
	out := make(map[string]string, len(d.Invocation.Env)+len(d.Env))
	for k, v := range d.Invocation.Env {
		out[k] = v
	}
	for k, v := range d.Env {
		out[k] = v
	}
	return out
}

func (d *ProviderDescriptor) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return errors.New("name is required")
	}
	switch strings.ToLower(strings.TrimSpace(d.Kind)) {
	case "", ProviderKindCLI:
		return d.validateCLI()
	case ProviderKindOpenAI:
		return d.validateOpenAI()
	case ProviderKindACP:
		return d.validateACP()
	}
	return fmt.Errorf("kind must be %q, %q or %q (got %q)", ProviderKindCLI, ProviderKindOpenAI, ProviderKindACP, d.Kind)
}

func (d *ProviderDescriptor) validateACP() error {
	if d.hasOpenAIFields() {
		return fmt.Errorf("api, model, roles, aliases, pricing and options are only valid with 'kind: %s'", ProviderKindOpenAI)
	}
	if strings.TrimSpace(d.Binary) == "" {
		return errors.New("binary is required")
	}
	if d.Detect.VersionRegex != "" {
		if _, err := regexp.Compile(d.Detect.VersionRegex); err != nil {
			return fmt.Errorf("detect.version_regex invalid: %w", err)
		}
	}
	return nil
}

func (d *ProviderDescriptor) validateCLI() error {
	if d.hasOpenAIFields() {
		if strings.TrimSpace(d.Binary) == "" {
			return fmt.Errorf("api, model, roles, aliases, pricing and options describe a model endpoint: add 'kind: %s'", ProviderKindOpenAI)
		}
		return fmt.Errorf("api, model, roles, aliases, pricing and options are only valid with 'kind: %s'", ProviderKindOpenAI)
	}
	if strings.TrimSpace(d.Binary) == "" {
		return errors.New("binary is required")
	}
	if len(d.Invocation.Argv) == 0 {
		return errors.New("invocation.argv is required")
	}
	switch d.Output.Format {
	case "", "stream-json", "text":
	default:
		return fmt.Errorf("output.format must be 'stream-json' or 'text' (got %q)", d.Output.Format)
	}
	if d.Detect.VersionRegex != "" {
		if _, err := regexp.Compile(d.Detect.VersionRegex); err != nil {
			return fmt.Errorf("detect.version_regex invalid: %w", err)
		}
	}
	return nil
}

func (d *ProviderDescriptor) hasOpenAIFields() bool {
	return d.API.BaseURL != "" || d.API.KeyEnv != "" || d.API.KeyOptional || len(d.API.Headers) > 0 ||
		d.Model != "" || len(d.Roles) > 0 || len(d.Aliases) > 0 || len(d.Pricing) > 0 ||
		d.Options != (ProviderDescriptorOptions{})
}

func (d *ProviderDescriptor) hasCLIFields() bool {
	return d.Binary != "" || len(d.Args) > 0 || len(d.Env) > 0 || d.Mode != "" ||
		len(d.Detect.Args) > 0 || d.Detect.VersionRegex != "" ||
		len(d.Invocation.Argv) > 0 || d.Invocation.Stdin != "" || len(d.Invocation.ResumeArgv) > 0 ||
		len(d.Invocation.MCPConfigArgv) > 0 || len(d.Invocation.Env) > 0 ||
		d.Output.Format != "" || d.Output.SessionIDField != "" || d.Output.FinalTextField != "" ||
		d.Output.TextField != "" || len(d.Output.EventDispatch) > 0 || len(d.Capabilities) > 0
}

var (
	openAIProviderNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	envVarNameRE         = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func (d *ProviderDescriptor) validateOpenAI() error {
	if d.hasCLIFields() {
		return fmt.Errorf("binary, detect, invocation, output and capabilities belong to 'kind: %s'; a 'kind: %s' provider is an HTTP endpoint", ProviderKindCLI, ProviderKindOpenAI)
	}
	if !openAIProviderNameRE.MatchString(d.Name) {
		return fmt.Errorf("name %q: use lower-case letters, digits, '-' or '_', starting with a letter (it becomes the prefix of the provider's environment variables)", d.Name)
	}
	base := strings.TrimSpace(d.API.BaseURL)
	if base == "" {
		return errors.New("api.base_url is required, e.g. http://localhost:11434/v1")
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return fmt.Errorf("api.base_url must start with http:// or https:// (got %q)", d.API.BaseURL)
	}
	if k := strings.TrimSpace(d.API.KeyEnv); k != "" && !envVarNameRE.MatchString(k) {
		return fmt.Errorf("api.key_env must be the name of an environment variable, not the key itself (got %q)", maskIfSecret(k))
	}
	for role, model := range d.Roles {
		known := false
		for _, r := range ProviderRoles {
			known = known || r == role
		}
		if !known {
			return fmt.Errorf("roles: unknown role %q (known: %s)", role, strings.Join(ProviderRoles, ", "))
		}
		if strings.TrimSpace(model) == "" {
			return fmt.Errorf("roles.%s names no model", role)
		}
	}
	if strings.TrimSpace(d.Model) == "" && strings.TrimSpace(d.Roles["worker"]) == "" {
		return errors.New("model is required: the model id this endpoint should run by default")
	}
	for alias, model := range d.Aliases {
		if strings.TrimSpace(alias) == "" || strings.TrimSpace(model) == "" {
			return errors.New("aliases: every entry needs a short name and a model id")
		}
	}
	for model, price := range d.Pricing {
		if strings.TrimSpace(model) == "" {
			return errors.New("pricing: empty model id (use \"*\" to price every other model)")
		}
		if price.InputUSDPerMtok < 0 || price.OutputUSDPerMtok < 0 || price.CacheReadUSDPerMtok < 0 || price.CacheWriteUSDPerMtok < 0 {
			return fmt.Errorf("pricing.%s: prices cannot be negative", model)
		}
	}
	o := d.Options
	switch o.MaxTokensParam {
	case "", "max_tokens", "max_completion_tokens":
	default:
		return fmt.Errorf("options.max_tokens_param must be 'max_tokens' or 'max_completion_tokens' (got %q)", o.MaxTokensParam)
	}
	for name, v := range map[string]*int{
		"max_tokens": o.MaxTokens, "max_retries": o.MaxRetries, "compact_history_tokens": o.CompactHistoryTokens,
	} {
		if v != nil && *v < 0 {
			return fmt.Errorf("options.%s cannot be negative", name)
		}
	}
	if o.MaxToolRounds != nil && *o.MaxToolRounds < 1 {
		return errors.New("options.max_tool_rounds must be at least 1")
	}
	if o.Temperature != nil && *o.Temperature < 0 {
		return errors.New("options.temperature cannot be negative")
	}
	return nil
}

// maskIfSecret keeps a value that looks like a pasted key out of an error
// message.
func maskIfSecret(v string) string {
	if len(v) > 12 {
		return v[:4] + "..."
	}
	return v
}

func (d *ProviderDescriptor) applyDefaults() {
	if d.IsOpenAI() {
		d.Kind = ProviderKindOpenAI
		return
	}
	if d.IsACP() {
		d.Kind = ProviderKindACP
		if d.Detect.VersionRegex == "" {
			d.Detect.VersionRegex = `(\d+\.\d+(?:\.\d+)?)`
		}
		return
	}
	d.Kind = ProviderKindCLI
	if len(d.Detect.Args) == 0 {
		d.Detect.Args = []string{"--version"}
	}
	if d.Detect.VersionRegex == "" {
		d.Detect.VersionRegex = `(\d+\.\d+(?:\.\d+)?)`
	}
	if d.Output.Format == "" {
		d.Output.Format = "text"
	}
	if d.Output.TextField == "" {
		d.Output.TextField = "text"
	}
}
