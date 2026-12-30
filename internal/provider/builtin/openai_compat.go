package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/privacy"
	"github.com/unleashtheagents/uta/internal/provider"
)

// Nebius is the built-in preset of OpenAICompatible: its zero value talks to
// Nebius Token Factory and routes the orchestration roles across the NVIDIA
// Nemotron tiers. Every other OpenAI-compatible endpoint is the same type
// with a profile built from a descriptor, see NewOpenAICompatible.
type Nebius = OpenAICompatible

// ModelPrice is the list price of one model in U.S. dollars per one million
// tokens. CacheReadUSDPerMtok and CacheWriteUSDPerMtok are optional; when zero,
// cache reads default to 10% of InputUSDPerMtok (90% discount) and cache writes
// default to 125% of InputUSDPerMtok (1.25x).
type ModelPrice struct {
	InputUSDPerMtok      float64
	OutputUSDPerMtok     float64
	CacheReadUSDPerMtok  float64
	CacheWriteUSDPerMtok float64
}

// AnyModel is the key in OpenAIConfig.Prices that prices every model without
// an entry of its own.
const AnyModel = "*"

// Option keys of OpenAIConfig.Options. Each is also the suffix of the
// environment variable that overrides it for one run: UTA_<NAME>_<KEY>.
const (
	OptStream               = "STREAM"                 // "0" turns streaming off
	OptMaxTokens            = "MAX_TOKENS"             // output token cap per completion
	OptTemperature          = "TEMPERATURE"            //
	OptMaxToolRounds        = "MAX_TOOL_ROUNDS"        // tool-calling rounds per turn
	OptMaxRetries           = "MAX_RETRIES"            // retries on 429 / 5xx / transport errors
	OptCompactHistoryTokens = "COMPACT_HISTORY_TOKENS" // history size that triggers compaction; 0 = never
	OptSentinel             = "SENTINEL"               // "1" screens write/run tool calls with the sentinel model
	OptSentinelStrict       = "SENTINEL_STRICT"        // "1" makes a FAIL block file writes too
	OptSentinelModel        = "SENTINEL_MODEL"         //
	OptReasoningEffort      = "REASONING_EFFORT"       // sent as reasoning_effort on every call
	OptServiceTier          = "SERVICE_TIER"           //
	OptSystemPrompt         = "SYSTEM_PROMPT"          // prepended to new conversations
	OptInjectRules          = "INJECT_RULES"           // "1" adds AGENTS.md / CLAUDE.md / skills to the system prompt
	OptMCP                  = "MCP"                    // "0" ignores MCP servers
	OptAgentic              = "AGENTIC"                // "0" no tools, "1" every tool for every role
	OptRouting              = "ROUTING"                // "0" ignores per-role models
	OptPricing              = "PRICING"                // "off" disables cost accounting
	OptTextToolCalls        = "TEXT_TOOL_CALLS"        // "0": never read tool calls out of an answer's text
	OptPlannerTools         = "PLANNER_TOOLS"          // "1": grant RolePlanner read-only scout tools
	OptBlackboard           = "BLACKBOARD"             // "0": disables whiteboard_write, whiteboard_read and memory_recall tools
	OptZDR                  = "ZDR"                    // "1": request OpenRouter Zero Data Retention (provider.zdr: true)
	OptPromptCache          = "PROMPT_CACHE"           // "1": attach Anthropic ephemeral cache_control on system prompts
)

// OpenAIConfig describes one OpenAI-compatible chat-completions endpoint
// (OpenAI, OpenRouter, Ollama, vLLM, LM Studio, a company gateway, ...) that
// uta drives with its own agent loop: uta sends the conversation, executes
// the tool calls the model asks for (read, search, edit, run, MCP) behind the
// permissions gate, and feeds the results back. Nothing in it is specific to
// one vendor; it is filled from a `kind: openai` descriptor.
type OpenAIConfig struct {
	// Name is the provider name, as used with --worker. Lower-case letters,
	// digits, '-' and '_', starting with a letter.
	Name string
	// Label is the human name shown by `uta providers`; defaults to Name.
	Label string
	// BaseURL is the API root that /chat/completions is appended to, for
	// example http://localhost:11434/v1. <NAME>_BASE_URL overrides it.
	BaseURL string
	// APIKeyEnv names the environment variable that holds the key. Defaults
	// to <NAME>_API_KEY.
	APIKeyEnv string
	// KeyOptional marks an endpoint that works without a key (a local
	// server). A key that is set is still sent.
	KeyOptional bool
	// Headers are added to every request. A value may reference
	// environment variables as ${VAR}.
	Headers map[string]string
	// Model is the model used when no role model applies. <NAME>_MODEL
	// overrides it, and every role model, for one run.
	Model string
	// RoleModels assigns a model per orchestration role (planner, worker,
	// synthesis, judge, compact, sentinel). Roles without an entry use Model.
	RoleModels map[provider.Role]string
	// Aliases maps short names to model ids; they work wherever a model is
	// named (the model variable, a [model:...] prompt directive).
	Aliases map[string]string
	// Prices enables dollar accounting and --budget-usd. Keys are model ids;
	// AnyModel prices the rest.
	Prices map[string]ModelPrice
	// Options are defaults for the Opt* settings.
	Options map[string]string
	// CompletionTokensParam sends the output cap as max_completion_tokens
	// instead of max_tokens, which some model families require.
	CompletionTokensParam bool
	// ZDR enables OpenRouter Zero Data Retention routing ("provider": {"zdr": true})
	// on OpenRouter chat completion payloads. Can also be enabled via UTA_ZDR=1.
	ZDR bool
	// PromptCache enables opt-in Anthropic ephemeral prompt caching
	// (cache_control: {"type": "ephemeral"}) on system prompts for
	// Anthropic-compatible requests. Can also be enabled via UTA_PROMPT_CACHE=1.
	PromptCache bool
	// Notes is shown by `uta providers`.
	Notes string
}

// chatProfile is everything the agent loop needs to know about the endpoint
// it talks to. The loop itself has no vendor knowledge: names, variables,
// model routing, prices and defaults all come from here.
type chatProfile struct {
	name        string
	label       string
	envPrefix   string // NEBIUS, OLLAMA: <prefix>_MODEL, UTA_<prefix>_<option>
	baseURL     string
	keyEnv      string
	keyOptional bool
	headers     map[string]string

	// model is the fallback when neither an explicit model nor a role model
	// applies. roleModel returns "" for a role without a model of its own;
	// alias expands a short name.
	model     string
	roleModel func(provider.Role) string
	alias     func(string) string

	// effort is the default reasoning_effort for a call; offEffort is the
	// value that switches thinking off on this endpoint ("" when it has no
	// such value, in which case the loop never sends one on its own).
	effort    func(model string, role provider.Role) string
	offEffort string

	// price returns list prices in U.S. cents per one million tokens.
	price func(model string) (inCents, outCents float64, ok bool)
	// cachePrice optionally returns explicit cache-read and cache-write list
	// prices in U.S. cents per one million tokens. Zero entries fall back to
	// DefaultCacheReadMultiplier (0.10x) and DefaultCacheWriteMultiplier (1.25x).
	cachePrice func(model string) (readCents, writeCents float64, ok bool)

	// defaults are the profile's values for the Opt* settings; plainEnv
	// lists settings that are also read from <prefix>_<KEY>.
	defaults map[string]string
	plainEnv map[string]bool

	// textToolCallsOn: an answer that consists of nothing but tool calls
	// written as text is run as those calls (see text_tool_calls.go).
	textToolCallsOn bool

	sentinelOn        bool   // screen tool calls unless switched off
	sentinelName      string // "Nemotron sentinel"
	sentinelRule      string // prefix of the sentinel_alert rule ids
	sentinelMaxTokens int

	completionTokensParam bool
	zdr                   bool
	promptCache           bool
	notes                 string
}

// nebiusProfile is the profile of the zero-value provider.
var nebiusProfile = &chatProfile{
	name:      "nebius",
	label:     "Nebius Token Factory",
	envPrefix: "NEBIUS",
	baseURL:   DefaultNebiusBaseURL,
	keyEnv:    "NEBIUS_API_KEY",
	model:     DefaultNebiusModel,
	roleModel: NebiusModelForRole,
	alias:     ResolveNebiusModel,
	effort: func(model string, role provider.Role) string {
		if role == provider.RoleCompact || role == provider.RoleSentinel {
			return "none"
		}
		return nebiusReasoningEffortForModel(model)
	},
	offEffort: "none",
	price: func(model string) (float64, float64, bool) {
		lp, ok := NebiusListPriceFor(model)
		return float64(lp.InputCentsPerMtok), float64(lp.OutputCentsPerMtok), ok
	},
	plainEnv:          map[string]bool{OptStream: true, OptServiceTier: true, OptSystemPrompt: true},
	sentinelOn:        true,
	sentinelName:      "Nemotron sentinel",
	sentinelRule:      "nemotron_sentinel",
	sentinelMaxTokens: 8,
}

var providerNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// EnvPrefix is the upper-case prefix of a provider's environment variables:
// "my-gateway" reads MY_GATEWAY_MODEL and UTA_MY_GATEWAY_<OPTION>.
func EnvPrefix(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(name)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// NewOpenAICompatible builds a provider for the endpoint cfg describes.
func NewOpenAICompatible(cfg OpenAIConfig) (*OpenAICompatible, error) {
	name := strings.TrimSpace(cfg.Name)
	if !providerNameRE.MatchString(name) {
		return nil, fmt.Errorf("provider name %q: use lower-case letters, digits, '-' or '_', starting with a letter", cfg.Name)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		return nil, errors.New("base URL is required")
	}
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		return nil, fmt.Errorf("base URL %q must start with http:// or https://", cfg.BaseURL)
	}
	prefix := EnvPrefix(name)
	p := &chatProfile{
		name:                  name,
		label:                 strings.TrimSpace(cfg.Label),
		envPrefix:             prefix,
		baseURL:               baseURL,
		keyEnv:                strings.TrimSpace(cfg.APIKeyEnv),
		keyOptional:           cfg.KeyOptional,
		model:                 strings.TrimSpace(cfg.Model),
		defaults:              map[string]string{},
		textToolCallsOn:       true,
		sentinelName:          "sentinel",
		sentinelRule:          "sentinel",
		sentinelMaxTokens:     64,
		completionTokensParam: cfg.CompletionTokensParam,
		zdr:                   cfg.ZDR,
		promptCache:           cfg.PromptCache,
		notes:                 strings.TrimSpace(cfg.Notes),
	}
	if p.label == "" {
		p.label = name
	}
	if p.keyEnv == "" {
		p.keyEnv = prefix + "_API_KEY"
	}
	if len(cfg.Headers) > 0 {
		p.headers = make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			if k = strings.TrimSpace(k); k != "" {
				p.headers[k] = v
			}
		}
	}

	roles := map[provider.Role]string{}
	for role, model := range cfg.RoleModels {
		if model = strings.TrimSpace(model); model != "" {
			roles[role] = model
		}
	}
	p.roleModel = func(role provider.Role) string { return roles[role] }
	if p.model == "" {
		// A descriptor that names only role models still needs a model for
		// roles it left out; the worker's is the natural one.
		p.model = roles[provider.RoleWorker]
	}
	if p.model == "" {
		return nil, errors.New("a default model is required")
	}

	aliases := make(map[string]string, len(cfg.Aliases))
	for short, model := range cfg.Aliases {
		short, model = strings.ToLower(strings.TrimSpace(short)), strings.TrimSpace(model)
		if short != "" && model != "" {
			aliases[short] = model
		}
	}
	p.alias = func(spec string) string {
		spec = strings.TrimSpace(spec)
		if model, ok := aliases[strings.ToLower(spec)]; ok {
			return model
		}
		return spec
	}

	for key, value := range cfg.Options {
		if value = strings.TrimSpace(value); value != "" {
			p.defaults[strings.ToUpper(strings.TrimSpace(key))] = value
		}
	}
	// The effort a descriptor names is for the calls that reason: planning,
	// work, synthesis, judging. Compaction and sentinel verdicts are short
	// rewrites with a small output cap, so they are sent without one. The
	// UTA_<NAME>_REASONING_EFFORT variable still overrides every call.
	effort := strings.ToLower(p.defaults[OptReasoningEffort])
	delete(p.defaults, OptReasoningEffort)
	p.effort = func(_ string, role provider.Role) string {
		if role == provider.RoleCompact || role == provider.RoleSentinel {
			return ""
		}
		return effort
	}
	p.sentinelOn = isOn(p.defaults[OptSentinel])
	if isOn(p.defaults[OptZDR]) {
		p.zdr = true
	}
	if isOn(p.defaults[OptPromptCache]) {
		p.promptCache = true
	}

	if len(cfg.Prices) > 0 {
		prices := make(map[string]ModelPrice, len(cfg.Prices))
		for model, price := range cfg.Prices {
			if price.InputUSDPerMtok < 0 || price.OutputUSDPerMtok < 0 || price.CacheReadUSDPerMtok < 0 || price.CacheWriteUSDPerMtok < 0 {
				return nil, fmt.Errorf("price for %q is negative", model)
			}
			prices[strings.ToLower(strings.TrimSpace(model))] = price
		}
		p.price = func(model string) (float64, float64, bool) {
			price, ok := prices[strings.ToLower(strings.TrimSpace(model))]
			if !ok {
				price, ok = prices[AnyModel]
			}
			return price.InputUSDPerMtok * 100, price.OutputUSDPerMtok * 100, ok
		}
		p.cachePrice = func(model string) (float64, float64, bool) {
			price, ok := prices[strings.ToLower(strings.TrimSpace(model))]
			if !ok {
				price, ok = prices[AnyModel]
			}
			return price.CacheReadUSDPerMtok * 100, price.CacheWriteUSDPerMtok * 100, ok
		}
	}
	return &OpenAICompatible{profile: p}, nil
}

// prof returns the profile in effect: the Nebius preset for a zero value.
func (n *OpenAICompatible) prof() *chatProfile {
	if n != nil && n.profile != nil {
		return n.profile
	}
	return nebiusProfile
}

// APIKeyEnvVar names the environment variable this provider reads its key
// from. `uta auth set <provider>` stores the key under it.
func (n *OpenAICompatible) APIKeyEnvVar() string { return n.prof().keyEnv }

// ModelEnvVar names the environment variable that selects the model for one
// run or one workflow (see docs/model-selection.md).
func (n *OpenAICompatible) ModelEnvVar() string { return n.prof().envPrefix + "_MODEL" }

// ResolveModel expands a model alias of this provider; other names are
// returned unchanged.
func (n *OpenAICompatible) ResolveModel(spec string) string { return n.prof().alias(spec) }

func isOn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

func isOff(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

// setting resolves one option: UTA_<PREFIX>_<KEY> from the call's
// environment or the process environment, then the profile's default.
func (p *chatProfile) setting(env []string, key string) string {
	if v := resolveEnvKey(env, "UTA_"+p.envPrefix+"_"+key); v != "" {
		return v
	}
	if p.plainEnv[key] {
		if v := resolveEnvKey(env, p.envPrefix+"_"+key); v != "" {
			return v
		}
	}
	return strings.TrimSpace(p.defaults[key])
}

// intSetting reads a non-negative integer option; ok is false when it is
// unset or malformed.
func (p *chatProfile) intSetting(env []string, key string) (int64, bool) {
	v := p.setting(env, key)
	if v == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// authorize puts the credentials and the profile's extra headers on a
// request. An endpoint with an optional key gets no Authorization header
// when none is configured. Header values may name environment variables as
// ${VAR}, so a service that takes its key in a header of its own still
// keeps the key out of the descriptor; a header whose variables are all
// unset is left off.
func (p *chatProfile) authorize(req *http.Request, apiKey string) {
	for k, v := range p.headers {
		if v = strings.TrimSpace(os.ExpandEnv(v)); v != "" {
			req.Header.Set(k, v)
		}
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
}

// errNoKey is the error for a call that needs a key and has none.
func (p *chatProfile) errNoKey() error {
	return fmt.Errorf("%s: %w: %s is not set", p.name, provider.ErrAuth, p.keyEnv)
}

// textToolCalls reports whether tool calls a model wrote as text are run.
// On for providers built from a descriptor, whose models and runtimes vary;
// off for the Nebius preset, whose models return structured calls.
func (p *chatProfile) textToolCalls(env []string) bool {
	switch v := p.setting(env, OptTextToolCalls); {
	case isOff(v):
		return false
	case isOn(v):
		return true
	}
	return p.textToolCallsOn
}

// capOutput sets the output token cap under the parameter name this
// endpoint expects.
func (p *chatProfile) capOutput(req *nebiusChatRequest, maxTokens int) {
	if maxTokens <= 0 {
		return
	}
	if p.completionTokensParam {
		req.MaxCompletionTokens = maxTokens
		return
	}
	req.MaxTokens = maxTokens
}

// reasoningEffort picks the reasoning_effort for a call: the override
// variable for every call ("default" leaves the field unset), otherwise the
// profile's choice for the model and role.
func (p *chatProfile) reasoningEffort(env []string, model string, role provider.Role) string {
	if v := strings.ToLower(resolveEnvKey(env, "UTA_"+p.envPrefix+"_"+OptReasoningEffort)); v != "" {
		if v == "default" {
			return ""
		}
		return v
	}
	if p.effort == nil {
		return ""
	}
	return p.effort(model, role)
}

func (p *chatProfile) maxRetries(env []string) int {
	if n, ok := p.intSetting(env, OptMaxRetries); ok {
		return int(n)
	}
	return nebiusMaxRetries
}

func (p *chatProfile) toolRounds(env []string) int {
	if n, ok := p.intSetting(env, OptMaxToolRounds); ok && n > 0 {
		return int(n)
	}
	return maxNebiusToolRounds
}

func isOpenRouterEndpoint(name, baseURL string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "openrouter") ||
		strings.Contains(strings.ToLower(strings.TrimSpace(baseURL)), "openrouter.ai")
}

func isAnthropicCompatibleRequest(name, baseURL, model string) bool {
	lowName := strings.ToLower(strings.TrimSpace(name))
	lowURL := strings.ToLower(strings.TrimSpace(baseURL))
	lowModel := strings.ToLower(strings.TrimSpace(model))
	return lowName == "anthropic" ||
		strings.Contains(lowURL, "anthropic.com") ||
		strings.Contains(lowModel, "claude") ||
		strings.HasPrefix(lowModel, "anthropic/")
}

// zdrEnabled reports whether OpenRouter Zero Data Retention routing
// ("provider": {"zdr": true}) should be attached to requests to baseURL.
func (p *chatProfile) zdrEnabled(env []string, baseURL string) bool {
	if !isOpenRouterEndpoint(p.name, baseURL) {
		return false
	}
	if v := resolveEnvKey(env, "UTA_"+p.envPrefix+"_"+OptZDR); v != "" {
		return isOn(v)
	}
	if v := resolveEnvKey(env, "UTA_ZDR"); v != "" {
		return isOn(v)
	}
	if v := strings.TrimSpace(p.defaults[OptZDR]); v != "" {
		return isOn(v)
	}
	return p.zdr
}

// promptCacheEnabled reports whether Anthropic ephemeral prompt caching
// (cache_control: {"type": "ephemeral"}) should be attached to system prompts
// on Anthropic-compatible requests.
func (p *chatProfile) promptCacheEnabled(env []string, baseURL, model string) bool {
	if !isAnthropicCompatibleRequest(p.name, baseURL, model) {
		return false
	}
	if v := resolveEnvKey(env, "UTA_"+p.envPrefix+"_"+OptPromptCache); v != "" {
		return isOn(v)
	}
	if v := resolveEnvKey(env, "UTA_PROMPT_CACHE"); v != "" {
		return isOn(v)
	}
	if v := strings.TrimSpace(p.defaults[OptPromptCache]); v != "" {
		return isOn(v)
	}
	return p.promptCache
}

// applyRequestOptions attaches OpenRouter ZDR and opt-in Anthropic prompt
// caching markers to chatReq without mutating the caller's message slice.
func (p *chatProfile) applyRequestOptions(chatReq *nebiusChatRequest, env []string, baseURL, model string) {
	if chatReq == nil {
		return
	}
	if p.zdrEnabled(env, baseURL) {
		chatReq.Provider = &openRouterProviderPrefs{ZDR: true}
	}
	if p.promptCacheEnabled(env, baseURL, model) && len(chatReq.Messages) > 0 {
		hasSystem := false
		for _, m := range chatReq.Messages {
			if m.Role == "system" && strings.TrimSpace(m.Content) != "" {
				hasSystem = true
				break
			}
		}
		if hasSystem {
			cloned := make([]nebiusChatMessage, len(chatReq.Messages))
			copy(cloned, chatReq.Messages)
			for i := range cloned {
				if cloned[i].Role == "system" && strings.TrimSpace(cloned[i].Content) != "" {
					cloned[i].cacheControl = &anthropicCacheControl{Type: "ephemeral"}
				}
			}
			chatReq.Messages = cloned
		}
	}
}

// promptModelOverride inspects a prompt for an inline `[model:<spec>]` or
// `[<provider>:<spec>]` directive, strips it from the prompt text and
// resolves the model for this turn.
func (p *chatProfile) promptModelOverride(prompt, defaultModel string) (string, string) {
	for _, prefix := range []string{"[model:", "[" + p.name + ":"} {
		idx := strings.Index(strings.ToLower(prompt), prefix)
		if idx < 0 {
			continue
		}
		rest := prompt[idx+len(prefix):]
		end := strings.IndexByte(rest, ']')
		if end <= 0 {
			continue
		}
		spec := strings.TrimSpace(rest[:end])
		if spec == "" {
			continue
		}
		cleaned := strings.TrimSpace(prompt[:idx] + " " + rest[end+1:])
		return cleaned, p.alias(spec)
	}
	return prompt, defaultModel
}

// sentinelModel is the model that gives tool-call verdicts: the override,
// the sentinel role's model, or the model the call itself would use.
func (n *OpenAICompatible) sentinelModel(env []string) string {
	p := n.prof()
	if v := p.setting(env, OptSentinelModel); v != "" {
		return p.alias(v)
	}
	if m := p.roleModel(provider.RoleSentinel); m != "" {
		return p.alias(m)
	}
	_, _, model, _ := n.resolveConfigForRole(env, "")
	return model
}

// probeTimeout bounds the reachability check of a keyless endpoint.
const probeTimeout = 2 * time.Second

// reachable reports whether a keyless endpoint answers at all, so a local
// server that is not running shows as missing instead of failing the first
// subtask. Any HTTP answer counts: the server is there.
func (n *OpenAICompatible) reachable(ctx context.Context, baseURL string) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/models", nil)
	if err != nil {
		return err
	}
	n.prof().authorize(req, "")
	client := n.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

// isLocalPrivacyBypassProvider reports whether providerName is a local-only
// inference backend whose traffic never leaves the machine and therefore skips
// wire-boundary privacy masking.
func isLocalPrivacyBypassProvider(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "ollama", "lmstudio":
		return true
	}
	return false
}

// activePrivacyShield returns opts.PrivacyShield when privacy shielding is
// enabled and this provider is not a local-only backend (ollama/lmstudio).
func (n *OpenAICompatible) activePrivacyShield(opts provider.RunOptions) *privacy.Shield {
	if opts.PrivacyShield == nil {
		return nil
	}
	if !opts.PrivacyShield.Config().Mode.Enabled() {
		return nil
	}
	if isLocalPrivacyBypassProvider(n.Name()) {
		return nil
	}
	return opts.PrivacyShield
}

// maskOutboundMessages deep-clones msgs and anonymizes every outbound text and
// tool-call argument string right before JSON wire serialization, keeping the
// caller's local conversation history 100% unmasked. Any anonymization error
// fails closed.
func maskOutboundMessages(ctx context.Context, shield *privacy.Shield, msgs []nebiusChatMessage) ([]nebiusChatMessage, error) {
	if shield == nil || len(msgs) == 0 {
		return msgs, nil
	}
	cloned := make([]nebiusChatMessage, len(msgs))
	copy(cloned, msgs)
	for i := range cloned {
		if cloned[i].Content != "" {
			masked, _, err := shield.Anonymize(ctx, cloned[i].Content)
			if err != nil {
				return nil, err
			}
			cloned[i].Content = masked
		}
		if len(cloned[i].ToolCalls) > 0 {
			tcs := make([]nebiusToolCall, len(cloned[i].ToolCalls))
			copy(tcs, cloned[i].ToolCalls)
			for j := range tcs {
				if tcs[j].Function.Arguments != "" {
					maskedArgs, err := maskToolArgumentsJSON(ctx, shield, tcs[j].Function.Arguments)
					if err != nil {
						return nil, err
					}
					tcs[j].Function.Arguments = maskedArgs
				}
			}
			cloned[i].ToolCalls = tcs
		}
	}
	return cloned, nil
}

// maskToolArgumentsJSON masks string values inside a JSON-encoded tool argument
// payload without corrupting JSON escaping or structure. Non-JSON strings fall
// back to plain shield.Anonymize.
func maskToolArgumentsJSON(ctx context.Context, shield *privacy.Shield, raw string) (string, error) {
	if shield == nil || strings.TrimSpace(raw) == "" {
		return raw, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		masked, _, aerr := shield.Anonymize(ctx, raw)
		return masked, aerr
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		masked, _, aerr := shield.Anonymize(ctx, raw)
		return masked, aerr
	}
	maskedVal, err := maskJSONValue(ctx, shield, parsed)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(maskedVal); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func maskJSONValue(ctx context.Context, shield *privacy.Shield, v any) (any, error) {
	switch x := v.(type) {
	case string:
		masked, _, err := shield.Anonymize(ctx, x)
		return masked, err
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			m, err := maskJSONValue(ctx, shield, elem)
			if err != nil {
				return nil, err
			}
			out[i] = m
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, elem := range x {
			mk, _, err := shield.Anonymize(ctx, k)
			if err != nil {
				return nil, err
			}
			mv, err := maskJSONValue(ctx, shield, elem)
			if err != nil {
				return nil, err
			}
			out[mk] = mv
		}
		return out, nil
	default:
		return v, nil
	}
}

func emitPrivacyDriftWarning(events chan<- provider.Event, providerName, model, field string, drifted []string) {
	if events == nil || len(drifted) == 0 {
		return
	}
	pl, _ := json.Marshal(map[string]any{
		"type":     "privacy_drift_warning",
		"provider": providerName,
		"model":    model,
		"field":    field,
		"tokens":   drifted,
		"text":     fmt.Sprintf("[%s privacy] warning: possible placeholder drift in %s (%s)", providerName, field, strings.Join(drifted, ", ")),
	})
	events <- provider.Event{
		Kind:      provider.EventStdoutChunk,
		Timestamp: time.Now(),
		Payload:   pl,
	}
}
