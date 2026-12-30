package builtin

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/engine/capability"
	"github.com/unleashtheagents/uta/internal/privacy"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/skills"
)

const (
	// DefaultNebiusBaseURL is the OpenAI-compatible Nebius Token Factory endpoint.
	DefaultNebiusBaseURL = "https://api.tokenfactory.nebius.com/v1"
	// DefaultNebiusModel is the default NVIDIA Nemotron model on Nebius Token Factory.
	DefaultNebiusModel = "nvidia/nemotron-3-super-120b-a12b"

	// Canonical NVIDIA Nemotron model identifiers on Nebius Token Factory.
	NebiusModelUltra     = "nvidia/Nemotron-3-Ultra-550b-a55b"
	NebiusModelSuper     = "nvidia/nemotron-3-super-120b-a12b"
	NebiusModelNano      = "nvidia/NVIDIA-Nemotron-3-Nano-30B-A3B"
	NebiusModelLightning = "nvidia/Nemotron-3_5-Lightning"
	NebiusModelSuperVL   = "nvidia/Nemotron-3.5-Super-VL"
)

// NebiusModelSpec describes an NVIDIA Nemotron model hosted on Nebius Token Factory.
type NebiusModelSpec struct {
	ID             string `json:"id"`
	Alias          string `json:"alias"`
	Architecture   string `json:"architecture"`
	Params         string `json:"params"`
	ContextWindow  string `json:"context_window"`
	SWEVerified    string `json:"swe_verified"`
	ThroughputTokS int    `json:"throughput_tok_s"`
	Role           string `json:"role"`
	Description    string `json:"description"`
}

// NebiusModelCatalog returns the first-class NVIDIA Nemotron models supported by
// the Nebius Token Factory coordinator.
func NebiusModelCatalog() []NebiusModelSpec {
	return []NebiusModelSpec{
		{
			ID:             NebiusModelUltra,
			Alias:          "ultra",
			Architecture:   "Hybrid Mamba-2 + Transformer Sparse MoE",
			Params:         "550B total / 55B active",
			ContextWindow:  "1M tokens",
			SWEVerified:    "81.4%",
			ThroughputTokS: 88,
			Role:           "Planner & Synthesizer (10% tier)",
			Description:    "Frontier open-weights reasoning for DAG decomposition, adversarial synthesis, and architectural review.",
		},
		{
			ID:             NebiusModelSuper,
			Alias:          "super",
			Architecture:   "Hybrid Mamba-2 + Transformer Sparse MoE",
			Params:         "120B total / 12B active",
			ContextWindow:  "1M tokens",
			SWEVerified:    "72.8%",
			ThroughputTokS: 148,
			Role:           "Parallel Worker Swarm (90% tier)",
			Description:    "High-throughput workhorse for parallel coding subtasks, test generation, and repo-wide refactoring.",
		},
		{
			ID:             NebiusModelNano,
			Alias:          "nano",
			Architecture:   "Hybrid Mamba-2 + Transformer Sparse MoE",
			Params:         "30B total / 3B active",
			ContextWindow:  "1M tokens",
			SWEVerified:    "61.2%",
			ThroughputTokS: 295,
			Role:           "Fast Subtask & Summarizer Tier",
			Description:    "Cost-efficient 30B/3B MoE for rapid context summarization, commit synthesis, and lightweight coding loops.",
		},
		{
			ID:             NebiusModelLightning,
			Alias:          "lightning",
			Architecture:   "Latent Mamba-Attention Low-Latency",
			Params:         "30B total / 3.5B active",
			ContextWindow:  "256K tokens",
			SWEVerified:    "-",
			ThroughputTokS: 420,
			Role:           "Sentinel Guardrail & Fast Router",
			Description:    "In-loop tool-call sentinel: OWASP ASI01-ASI10 PASS/FAIL verdicts in ~300 ms measured on Nebius Token Factory (reasoning off), prompt-injection screening, real-time budget gating.",
		},
		{
			ID:             NebiusModelSuperVL,
			Alias:          "vl",
			Architecture:   "Multimodal Vision-Language MoE",
			Params:         "120B total / 12B active + ViT",
			ContextWindow:  "512K tokens",
			SWEVerified:    "70.4%",
			ThroughputTokS: 115,
			Role:           "Multimodal UI & Diagram Analyst",
			Description:    "Visual architecture diagram auditing, UI screenshot regression checks, and multimodal agentic workflows.",
		},
	}
}

// ResolveNebiusModel maps short tier aliases (ultra, super, lightning, vl) to
// their full Nebius Token Factory model identifiers, leaving custom or canonical
// identifiers untouched.
func ResolveNebiusModel(spec string) string {
	s := strings.TrimSpace(spec)
	switch strings.ToLower(s) {
	case "":
		return DefaultNebiusModel
	case "ultra", "nemotron-ultra", "nemotron-3-ultra", "550b":
		return NebiusModelUltra
	case "super", "nemotron-super", "nemotron-3-super", "120b":
		return NebiusModelSuper
	case "nano", "nemotron-nano", "nemotron-3-nano", "30b", "nvidia/nemotron-3-nano-30b-a3b":
		return NebiusModelNano
	case "lightning", "nemotron-lightning", "sentinel", "fast":
		return NebiusModelLightning
	case "vl", "vision", "super-vl", "nemotron-vl":
		return NebiusModelSuperVL
	default:
		return s
	}
}

// NebiusRouteDecision describes how the Nebius × NVIDIA Nemotron coordinator
// assigns models across planning, worker fan-out, and sentinel verification.
type NebiusRouteDecision struct {
	Goal          string `json:"goal"`
	Tier          string `json:"tier"`
	PlannerModel  string `json:"planner_model"`
	WorkerModel   string `json:"worker_model"`
	SentinelModel string `json:"sentinel_model"`
	Split         string `json:"split"`
	Reason        string `json:"reason"`
}

// RouteNebiusGoal classifies a goal into the optimal NVIDIA Nemotron model tier
// on Nebius Token Factory.
func RouteNebiusGoal(goal string) NebiusRouteDecision {
	low := strings.ToLower(strings.TrimSpace(goal))
	dec := NebiusRouteDecision{
		Goal:          goal,
		Tier:          "90/10-hybrid",
		PlannerModel:  NebiusModelUltra,
		WorkerModel:   NebiusModelSuper,
		SentinelModel: NebiusModelLightning,
		Split:         "90% Nemotron-3-Super (workers) / 10% Nemotron-3-Ultra (planner & synthesis)",
		Reason:        "Standard multi-agent fan-out: Nemotron-3-Ultra decomposes and synthesizes while parallel Nemotron-3-Super workers execute subtasks at 148 tok/s.",
	}
	switch {
	case strings.Contains(low, "screenshot") || strings.Contains(low, "diagram") || strings.Contains(low, "image") || strings.Contains(low, "vision") || strings.Contains(low, "ui "):
		dec.Tier = "multimodal-vl"
		dec.WorkerModel = NebiusModelSuperVL
		dec.Split = "90% Nemotron-3.5-Super-VL (vision workers) / 10% Nemotron-3-Ultra (planner)"
		dec.Reason = "Visual/UI context detected: routing worker subtasks to NVIDIA Nemotron-3.5-Super-VL with Ultra planning."
	case strings.Contains(low, "sentinel") || strings.Contains(low, "owasp") || strings.Contains(low, "guardrail") || strings.Contains(low, "classify"):
		dec.Tier = "sentinel-fast"
		dec.PlannerModel = NebiusModelSuper
		dec.WorkerModel = NebiusModelLightning
		dec.Split = "Nemotron-3.5-Lightning guardrail & policy verification (~300 ms verdicts)"
		dec.Reason = "Security/guardrail classification detected: routing to low-latency Nemotron-3.5-Lightning."
	case strings.Contains(low, "architecture") || strings.Contains(low, "formal") || strings.Contains(low, "proof") || strings.Contains(low, "consensus") || strings.Contains(low, "debate"):
		dec.Tier = "ultra-deep"
		dec.WorkerModel = NebiusModelUltra
		dec.Split = "100% Nemotron-3-Ultra-550b-a55b deep reasoning"
		dec.Reason = "High-complexity architectural/reasoning task detected: escalating workers to Nemotron-3-Ultra (550B/55B MoE)."
	}
	return dec
}

// OpenAICompatible is uta's own agent loop over an OpenAI-compatible
// chat-completions endpoint: it sends the conversation, runs the tool calls
// the model asks for (file tools, commands, web research, MCP servers)
// behind the permissions gate, and feeds the results back until the model
// answers.
//
// The zero value is the built-in Nebius Token Factory provider for NVIDIA
// Nemotron models (e.g., nvidia/Nemotron-3-Ultra-550b-a55b,
// nvidia/nemotron-3-super-120b-a12b, nvidia/Nemotron-3_5-Lightning,
// nvidia/Nemotron-3.5-Super-VL); the Nebius alias names that preset.
// NewOpenAICompatible builds the same loop for any other endpoint.
//
// Configuration via environment variables (process env or RunOptions.Env),
// shown for the Nebius preset; another provider reads the same names under
// its own prefix (OLLAMA_MODEL, UTA_OLLAMA_INJECT_RULES, ...):
//   - NEBIUS_API_KEY:       Bearer token for Nebius Token Factory (required)
//   - NEBIUS_MODEL:         Model identifier or alias (default: nvidia/nemotron-3-super-120b-a12b)
//   - NEBIUS_BASE_URL:      API base URL (default: https://api.tokenfactory.nebius.com/v1)
//   - NEBIUS_SYSTEM_PROMPT: Optional system prompt prepended to new sessions
//   - UTA_NEBIUS_INJECT_RULES: Set to "1" to auto-inject AGENTS.md / CLAUDE.md / GEMINI.md + skills
type OpenAICompatible struct {
	Client     *http.Client
	BaseURL    string
	Model      string
	APIKey     string
	SessionDir string // optional directory for persistent cross-process chat transcripts

	// profile describes the endpoint; nil selects the Nebius preset.
	profile *chatProfile

	mu       sync.Mutex
	sessions map[string][]nebiusChatMessage

	// MCP servers launched for this process (see nebius_mcp.go).
	mcpMu        sync.Mutex
	mcp          map[string]*mcpConn
	mcpAnnounced map[string]bool
}

type anthropicCacheControl struct {
	Type string `json:"type"`
}

type nebiusContentPart struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type openRouterProviderPrefs struct {
	ZDR bool `json:"zdr,omitempty"`
}

type nebiusChatMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content"`
	ToolCalls  []nebiusToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	// ReasoningContent / Reasoning carry Nemotron's thinking on responses.
	// They are read from the wire and cleared before a message is replayed
	// into the next request's history.
	ReasoningContent string `json:"reasoning_content,omitempty"`
	Reasoning        string `json:"reasoning,omitempty"`

	// cacheControl is wire-only (Anthropic ephemeral prompt caching on system
	// messages) and never persisted into session transcripts.
	cacheControl *anthropicCacheControl
}

// MarshalJSON preserves the standard string "content" wire shape unless
// Anthropic prompt-cache control is enabled for this message, in which case
// "content" is serialized as a content-part array carrying cache_control.
func (m nebiusChatMessage) MarshalJSON() ([]byte, error) {
	if m.cacheControl == nil || m.Content == "" {
		type plain nebiusChatMessage
		return json.Marshal(plain(m))
	}
	wire := struct {
		Role             string              `json:"role"`
		Content          []nebiusContentPart `json:"content"`
		ToolCalls        []nebiusToolCall    `json:"tool_calls,omitempty"`
		ToolCallID       string              `json:"tool_call_id,omitempty"`
		ReasoningContent string              `json:"reasoning_content,omitempty"`
		Reasoning        string              `json:"reasoning,omitempty"`
	}{
		Role: m.Role,
		Content: []nebiusContentPart{{
			Type:         "text",
			Text:         m.Content,
			CacheControl: m.cacheControl,
		}},
		ToolCalls:        m.ToolCalls,
		ToolCallID:       m.ToolCallID,
		ReasoningContent: m.ReasoningContent,
		Reasoning:        m.Reasoning,
	}
	return json.Marshal(wire)
}

// UnmarshalJSON accepts either a string "content" or an array of content parts.
func (m *nebiusChatMessage) UnmarshalJSON(data []byte) error {
	var raw struct {
		Role             string           `json:"role"`
		Content          json.RawMessage  `json:"content"`
		ToolCalls        []nebiusToolCall `json:"tool_calls,omitempty"`
		ToolCallID       string           `json:"tool_call_id,omitempty"`
		ReasoningContent string           `json:"reasoning_content,omitempty"`
		Reasoning        string           `json:"reasoning,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Role = raw.Role
	m.ToolCalls = raw.ToolCalls
	m.ToolCallID = raw.ToolCallID
	m.ReasoningContent = raw.ReasoningContent
	m.Reasoning = raw.Reasoning
	m.Content = ""
	m.cacheControl = nil

	trimmed := bytes.TrimSpace(raw.Content)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '"' {
		return json.Unmarshal(trimmed, &m.Content)
	}
	if trimmed[0] == '[' {
		var parts []nebiusContentPart
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return err
		}
		var b strings.Builder
		for _, part := range parts {
			if part.Text != "" {
				b.WriteString(part.Text)
			}
			if part.CacheControl != nil && m.cacheControl == nil {
				cc := *part.CacheControl
				m.cacheControl = &cc
			}
		}
		m.Content = b.String()
		return nil
	}
	return nil
}

// thinking returns whichever reasoning field the server populated.
func (m nebiusChatMessage) thinking() string {
	if m.ReasoningContent != "" {
		return m.ReasoningContent
	}
	return m.Reasoning
}

// forHistory strips response-only and wire-only fields so the message can be
// sent back cleanly in conversation history.
func (m nebiusChatMessage) forHistory() nebiusChatMessage {
	m.ReasoningContent = ""
	m.Reasoning = ""
	m.cacheControl = nil
	return m
}

// nebiusReasoningEffortForModel is the per-tier default for the
// reasoning_effort request field: Ultra plans and judges with deep thinking,
// Super and Super-VL work with moderate thinking, Nano stays light and
// Lightning answers without a thinking phase so its verdicts are not
// swamped by chain-of-thought. UTA_NEBIUS_REASONING_EFFORT overrides for
// every tier; "default" leaves the field unset so the server default applies.
func nebiusReasoningEffortForModel(model string) string {
	switch model {
	case NebiusModelUltra:
		return "high"
	case NebiusModelSuper, NebiusModelSuperVL:
		return "medium"
	case NebiusModelNano, NebiusModelLightning:
		// Measured live: Nano with reasoning on spent its entire 8192-token
		// output budget thinking and returned empty content. The small tiers
		// do transformation work (compaction, verdicts); they answer directly.
		return "none"
	}
	return ""
}

// resolveReasoningEffort picks the reasoning_effort for a call of the Nebius
// preset. The compact role always answers without a thinking phase:
// compaction is a rewrite, and a thinking budget there only competes with
// the digest for output tokens.
func resolveReasoningEffort(env []string, model string, role provider.Role) string {
	return nebiusProfile.reasoningEffort(env, model, role)
}

// stripThinkTags removes a leaked <think>...</think> block that some chat
// templates place at the head of content when reasoning is on.
func stripThinkTags(text string) string {
	lower := strings.ToLower(text)
	start := strings.Index(lower, "<think>")
	if start < 0 {
		return text
	}
	end := strings.Index(lower, "</think>")
	if end < start {
		return text
	}
	return strings.TrimSpace(text[:start] + text[end+len("</think>"):])
}

type nebiusChatRequest struct {
	Model           string              `json:"model"`
	Messages        []nebiusChatMessage `json:"messages"`
	Tools           []nebiusToolSpec    `json:"tools,omitempty"`
	Stream          bool                `json:"stream,omitempty"`
	Temperature     *float64            `json:"temperature,omitempty"`
	MaxTokens       int                 `json:"max_tokens,omitempty"`
	ReasoningEffort string              `json:"reasoning_effort,omitempty"`
	ServiceTier     string              `json:"service_tier,omitempty"`
	StreamOptions   *nebiusStreamOpts   `json:"stream_options,omitempty"`
	// MaxCompletionTokens carries the output cap for endpoints that take it
	// under this name; set through chatProfile.capOutput, never together
	// with MaxTokens.
	MaxCompletionTokens int `json:"max_completion_tokens,omitempty"`
	// Provider carries OpenRouter routing preferences (such as ZDR).
	Provider *openRouterProviderPrefs `json:"provider,omitempty"`
}

type nebiusStreamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}

// nebiusMaxRetries is the default number of additional attempts the provider
// makes on 429 / 5xx / transport errors before giving up. The shared Nebius
// Token Factory endpoint is sized for tests, so brief 429s are normal.
const nebiusMaxRetries = 3

// nebiusRetryDelay returns how long to wait before retry attempt n (0-based),
// honouring a Retry-After header when the server sent one.
func nebiusRetryDelay(attempt int, retryAfter string) time.Duration {
	if ra := strings.TrimSpace(retryAfter); ra != "" {
		if secs, err := time.ParseDuration(ra + "s"); err == nil && secs > 0 && secs <= 60*time.Second {
			return secs
		}
	}
	d := time.Duration(500*(1<<attempt)) * time.Millisecond
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	return d
}

type nebiusChatUsage struct {
	PromptTokens            int64 `json:"prompt_tokens"`
	CompletionTokens        int64 `json:"completion_tokens"`
	InputTokens             int64 `json:"input_tokens,omitempty"`
	OutputTokens            int64 `json:"output_tokens,omitempty"`
	TotalTokens             int64 `json:"total_tokens"`
	CompletionTokensDetails struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	PromptTokensDetails struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
	} `json:"prompt_tokens_details"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens,omitempty"`
}

func (u nebiusChatUsage) promptTokens() int64 {
	if u.PromptTokens > 0 {
		return u.PromptTokens
	}
	if u.InputTokens > 0 || u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0 {
		return u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	}
	return 0
}

func (u nebiusChatUsage) completionTokens() int64 {
	if u.CompletionTokens > 0 {
		return u.CompletionTokens
	}
	return u.OutputTokens
}

func (u nebiusChatUsage) cacheReadTokens() int64 {
	if u.PromptTokensDetails.CachedTokens > 0 {
		return u.PromptTokensDetails.CachedTokens
	}
	return u.CacheReadInputTokens
}

func (u nebiusChatUsage) cacheWriteTokens() int64 {
	if u.PromptTokensDetails.CacheWriteTokens > 0 {
		return u.PromptTokensDetails.CacheWriteTokens
	}
	return u.CacheCreationInputTokens
}

type nebiusChatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int               `json:"index"`
		Message      nebiusChatMessage `json:"message"`
		Delta        nebiusChatMessage `json:"delta"`
		FinishReason string            `json:"finish_reason"`
	} `json:"choices"`
	Usage nebiusChatUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error,omitempty"`
}

func (n *Nebius) Name() string { return n.prof().name }

// NebiusModelForRole returns the Nemotron tier the coordinator assigns to an
// orchestration role when no explicit model was configured: Ultra plans,
// synthesizes and judges (the 10% tier); Super does worker fan-out (the 90%
// tier); Nano compacts; Lightning runs sentinel checks.
func NebiusModelForRole(role provider.Role) string {
	switch role {
	case provider.RolePlanner, provider.RoleSynthesis, provider.RoleJudge:
		return NebiusModelUltra
	case provider.RoleCompact:
		return NebiusModelNano
	case provider.RoleSentinel:
		return NebiusModelLightning
	default:
		return NebiusModelSuper
	}
}

// resolveConfig resolves credentials, endpoint and model. An explicitly
// configured model (the Model field, <PREFIX>_MODEL in the process env or in
// opts.Env; NEBIUS_MODEL for the preset) always wins. Otherwise the model
// follows the call's role (for the preset: NebiusModelForRole) unless
// UTA_<PREFIX>_ROUTING=0 pins the profile's default model. routing reports
// which path chose the model: "explicit", "role" or "default".
func (n *Nebius) resolveConfig(env []string) (apiKey, baseURL, model string) {
	apiKey, baseURL, model, _ = n.resolveConfigForRole(env, "")
	return apiKey, baseURL, model
}

func (n *Nebius) resolveConfigForRole(env []string, role provider.Role) (apiKey, baseURL, model, routing string) {
	p := n.prof()
	baseURLVar, modelVar := p.envPrefix+"_BASE_URL", p.envPrefix+"_MODEL"
	apiKey = n.APIKey
	if apiKey == "" {
		apiKey = os.Getenv(p.keyEnv)
	}
	baseURL = n.BaseURL
	if baseURL == "" {
		baseURL = os.Getenv(baseURLVar)
	}
	model = n.Model
	if model == "" {
		model = os.Getenv(modelVar)
	}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || v == "" {
			continue
		}
		switch k {
		case p.keyEnv:
			apiKey = v
		case baseURLVar:
			baseURL = v
		case modelVar:
			model = v
		}
	}
	if baseURL == "" {
		baseURL = p.baseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	routing = "explicit"
	if strings.TrimSpace(model) == "" {
		if role != "" && !isOff(p.setting(env, OptRouting)) {
			if m := p.roleModel(role); m != "" {
				model, routing = m, "role"
			}
		}
		if strings.TrimSpace(model) == "" {
			model, routing = p.model, "default"
		}
	}
	model = p.alias(model)
	return strings.TrimSpace(apiKey), baseURL, model, routing
}

func resolveEnvKey(env []string, key string) string {
	val := os.Getenv(key)
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && k == key && v != "" {
			val = v
		}
	}
	return strings.TrimSpace(val)
}

func (n *Nebius) Detect(ctx context.Context) provider.Detection {
	p := n.prof()
	apiKey, baseURL, model := n.resolveConfig(nil)
	d := provider.Detection{BinaryPath: baseURL, Version: model}
	switch {
	case apiKey == "" && n.profile == nil:
		d.Notes = "NEBIUS_API_KEY not set (Nebius Token Factory · NVIDIA Nemotron)"
		return d
	case apiKey == "" && !p.keyOptional:
		d.Notes = fmt.Sprintf("%s not set (uta auth set %s)", p.keyEnv, p.name)
		return d
	case apiKey == "":
		// No key to vouch for the endpoint: see whether a server answers.
		if err := n.reachable(ctx, baseURL); err != nil {
			d.Notes = fmt.Sprintf("no server answers at %s", baseURL)
			d.Err = fmt.Errorf("probe %s: %w", baseURL, err)
			return d
		}
	}
	d.Available = true
	d.Capabilities = []provider.Capability{
		provider.CapResume,
		provider.CapStreamJSON,
		provider.CapToolPreApprove,
		provider.CapMCP,
	}
	d.Notes = fmt.Sprintf("%s · %s", p.label, model)
	if p.notes != "" {
		d.Notes = p.notes + " · " + model
	}
	return d
}

func (n *Nebius) RunHeadless(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	return n.runTurn(ctx, "", prompt, opts, events)
}

func (n *Nebius) ResumeHeadless(ctx context.Context, sessionID, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return provider.RunResult{}, fmt.Errorf("%s resume: empty session id: %w", n.Name(), provider.ErrUnsupported)
	}
	return n.runTurn(ctx, sessionID, prompt, opts, events)
}

func (n *Nebius) runTurn(ctx context.Context, sessionID, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	role := opts.Role
	if role == "" {
		role = provider.RoleWorker
	}
	p := n.prof()
	name := p.name
	apiKey, baseURL, model, routing := n.resolveConfigForRole(opts.Env, role)
	if apiKey == "" && !p.keyOptional {
		return provider.RunResult{ExitCode: 1}, p.errNoKey()
	}
	if cleaned, override := p.promptModelOverride(prompt, model); override != model {
		prompt, model, routing = cleaned, override, "prompt"
	} else {
		prompt = cleaned
	}

	if sessionID == "" {
		sessionID = name + "-" + uuid.NewString()
	}
	reasoningEffort := p.reasoningEffort(opts.Env, model, role)

	// Expand @file mentions inside opts.Workdir (inspired by Google Antigravity & Claude Code).
	effectivePrompt := prompt
	if opts.Workdir != "" {
		effectivePrompt, _ = skills.ExpandFileMentions(prompt, opts.Workdir)
	}

	history := n.loadSessionHistory(sessionID)

	if len(history) == 0 {
		sysPrompt := p.setting(opts.Env, OptSystemPrompt)
		injectSetting := strings.ToLower(strings.TrimSpace(p.setting(opts.Env, OptInjectRules)))
		explicitOff := injectSetting == "0" || injectSetting == "false" || injectSetting == "off" || injectSetting == "no"
		if (opts.Workdir != "" && !explicitOff) || isOn(injectSetting) {
			cat := skills.Discover(opts.Workdir, "")
			if prog := cat.BuildProgressiveContext(4096); prog != "" {
				if sysPrompt != "" {
					sysPrompt += "\n\n" + prog
				} else {
					sysPrompt = prog
				}
			}
		}
		if sysPrompt != "" {
			history = append(history, nebiusChatMessage{
				Role:    "system",
				Content: sysPrompt,
			})
		}
	}

	client := n.Client
	if client == nil {
		client = http.DefaultClient
	}
	endpoint := baseURL + "/chat/completions"

	var totalTokensIn, totalTokensOut int64
	if len(history) > 0 {
		var cIn, cOut int64
		history, cIn, cOut = n.compactHistory(ctx, client, apiKey, baseURL, history, opts, events)
		totalTokensIn += cIn
		totalTokensOut += cOut
	}

	history = append(history, nebiusChatMessage{
		Role:    "user",
		Content: effectivePrompt,
	})

	capGate := capability.NewGate(opts.AllowedTools, opts.DeniedTools)
	tools := p.toolsFor(opts)
	if len(tools) > 0 {
		tools = append(tools, n.nebiusMCPToolSpecs(opts, events)...)
	}
	if !capGate.Empty() && len(tools) > 0 {
		filtered := make([]nebiusToolSpec, 0, len(tools))
		for _, t := range tools {
			if capGate.AllowsToolName(t.Function.Name) {
				filtered = append(filtered, t)
			}
		}
		tools = filtered
	}
	// Streaming: on by default whenever there is a listener, so assistant
	// text reaches the terminal as it is generated; tool-call deltas are
	// assembled from the stream. The stream setting (NEBIUS_STREAM for the
	// preset) forces one-shot JSON when off and SSE even without a listener
	// when on.
	streamEnv := p.setting(opts.Env, OptStream)
	useStream := isOn(streamEnv) || (!isOff(streamEnv) && events != nil)
	serviceTier := p.setting(opts.Env, OptServiceTier)
	maxRetries := p.maxRetries(opts.Env)

	if events != nil {
		sidPayload, _ := json.Marshal(map[string]string{
			"session_id": sessionID,
			"model":      model,
			"provider":   name,
			"role":       string(role),
			"routing":    routing,
			"reasoning":  reasoningEffort,
		})
		events <- provider.Event{
			Kind:      provider.EventSessionID,
			Timestamp: time.Now(),
			Payload:   sidPayload,
		}
	}

	var finalText string
	var lastRawBytes []byte

	var maxTokens int
	if v, ok := p.intSetting(opts.Env, OptMaxTokens); ok {
		maxTokens = int(v)
	}
	var temperature *float64
	if v := p.setting(opts.Env, OptTemperature); v != "" {
		var t float64
		if _, err := fmt.Sscanf(v, "%g", &t); err == nil {
			temperature = &t
		}
	}
	var totalReasoningTokens, totalCachedTokens, totalCacheWriteTokens int64
	reasoningRetried := false
	shield := n.activePrivacyShield(opts)

	maxRounds := p.toolRounds(opts.Env)
	closingTurn := false
	for round := 0; round <= maxRounds; round++ {
		roundTools := tools
		if round == maxRounds {
			// Tool budget spent: one last turn without tools so the model
			// reports instead of leaving the user with an empty answer.
			closingTurn = true
			roundTools = nil
			history = append(history, nebiusChatMessage{Role: "user", Content: "You have used all tool calls available for this turn. Summarize what you did, what the current state is, and what remains, in a few sentences."})
		}
		chatReq := nebiusChatRequest{
			Model:           model,
			Messages:        history,
			Tools:           roundTools,
			Stream:          useStream,
			Temperature:     temperature,
			ReasoningEffort: reasoningEffort,
			ServiceTier:     serviceTier,
		}
		p.capOutput(&chatReq, maxTokens)
		if useStream {
			chatReq.StreamOptions = &nebiusStreamOpts{IncludeUsage: true}
		}
		p.applyRequestOptions(&chatReq, opts.Env, baseURL, model)
		if shield != nil {
			maskedMsgs, merr := maskOutboundMessages(ctx, shield, chatReq.Messages)
			if merr != nil {
				return provider.RunResult{ExitCode: 1}, fmt.Errorf("%s privacy shield mask: %w", name, merr)
			}
			chatReq.Messages = maskedMsgs
		}
		reqBody, err := json.Marshal(chatReq)
		if err != nil {
			return provider.RunResult{ExitCode: 1}, fmt.Errorf("%s marshal request: %w", name, err)
		}

		var (
			resp          *http.Response
			rawBytes      []byte
			streamed      bool
			sseText       string
			sseIn         int64
			sseOut        int64
			sseCacheRead  int64
			sseCacheWrite int64
			sseThink      string
			sseCalls      []nebiusToolCall
		)
		for attempt := 0; ; attempt++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
			if err != nil {
				return provider.RunResult{ExitCode: 1}, fmt.Errorf("%s build request: %w: %v", name, provider.ErrTransport, err)
			}
			req.Header.Set("Content-Type", "application/json")
			if useStream {
				req.Header.Set("Accept", "text/event-stream")
			} else {
				req.Header.Set("Accept", "application/json")
			}
			p.authorize(req, apiKey)

			resp, err = client.Do(req)
			if err != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return provider.RunResult{ExitCode: 1}, fmt.Errorf("%s timed out: %w", name, provider.ErrTimeout)
				}
				if errors.Is(ctx.Err(), context.Canceled) {
					return provider.RunResult{ExitCode: 1}, ctx.Err()
				}
				if attempt < maxRetries {
					if !nebiusSleep(ctx, nebiusRetryDelay(attempt, ""), events, name, model, attempt+1, "transport: "+err.Error()) {
						return provider.RunResult{ExitCode: 1}, ctx.Err()
					}
					continue
				}
				return provider.RunResult{ExitCode: 1}, fmt.Errorf("%s request failed: %w: %v", name, provider.ErrTransport, err)
			}

			retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
			if retryable && attempt < maxRetries {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				reason := fmt.Sprintf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
				if !nebiusSleep(ctx, nebiusRetryDelay(attempt, resp.Header.Get("Retry-After")), events, name, model, attempt+1, reason) {
					return provider.RunResult{ExitCode: 1}, ctx.Err()
				}
				continue
			}

			isSSE := resp.StatusCode >= 200 && resp.StatusCode < 300 &&
				strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
			if isSSE {
				// Incremental: deltas reach the listener as they arrive.
				var sseReason int64
				var textRestorer, thinkRestorer *privacy.StreamRestorer
				if shield != nil {
					textRestorer = shield.NewStreamRestorer()
					thinkRestorer = shield.NewStreamRestorer()
				}
				sseText, sseThink, sseIn, sseOut, sseCacheRead, sseCacheWrite, rawBytes, sseReason, sseCalls = parseNebiusSSEStream(resp.Body, model, events, textRestorer, thinkRestorer)
				totalReasoningTokens += sseReason
				_ = resp.Body.Close()
				streamed = true
				break
			}
			var readErr error
			rawBytes, readErr = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return provider.RunResult{ExitCode: 1}, fmt.Errorf("%s timed out reading response: %w", name, provider.ErrTimeout)
				}
				return provider.RunResult{RawOutput: rawBytes, ExitCode: 1}, fmt.Errorf("%s read response: %w: %v", name, provider.ErrTransport, readErr)
			}
			break
		}
		lastRawBytes = rawBytes

		var assistantMsg nebiusChatMessage
		var roundReasoning int64
		if streamed {
			totalTokensIn += sseIn
			totalTokensOut += sseOut
			totalCachedTokens += sseCacheRead
			totalCacheWriteTokens += sseCacheWrite
			assistantMsg = nebiusChatMessage{Role: "assistant", Content: sseText, ToolCalls: sseCalls, ReasoningContent: sseThink}
		} else {
			var parsed nebiusChatResponse
			_ = json.Unmarshal(rawBytes, &parsed)

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				errMsg := strings.TrimSpace(string(rawBytes))
				if parsed.Error != nil && parsed.Error.Message != "" {
					errMsg = parsed.Error.Message
				}
				res := provider.RunResult{
					SessionID: sessionID,
					RawOutput: rawBytes,
					ExitCode:  resp.StatusCode,
				}
				switch {
				case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
					return res, fmt.Errorf("%s (%d): %w: %s", name, resp.StatusCode, provider.ErrAuth, errMsg)
				case resp.StatusCode == http.StatusTooManyRequests:
					return res, fmt.Errorf("%s (429): %w: %s", name, provider.ErrQuota, errMsg)
				case resp.StatusCode >= 500:
					return res, fmt.Errorf("%s (%d): %w: %s", name, resp.StatusCode, provider.ErrTransport, errMsg)
				default:
					return res, fmt.Errorf("%s (%d): %w: %s", name, resp.StatusCode, provider.ErrWorkerFailed, errMsg)
				}
			}

			totalTokensIn += parsed.Usage.promptTokens()
			totalTokensOut += parsed.Usage.completionTokens()
			roundReasoning = parsed.Usage.CompletionTokensDetails.ReasoningTokens
			totalReasoningTokens += roundReasoning
			totalCachedTokens += parsed.Usage.cacheReadTokens()
			totalCacheWriteTokens += parsed.Usage.cacheWriteTokens()
			if len(parsed.Choices) > 0 {
				assistantMsg = parsed.Choices[0].Message
			}
		}
		if assistantMsg.Role == "" {
			assistantMsg.Role = "assistant"
		}
		if shield != nil {
			if !streamed {
				if assistantMsg.Content != "" {
					assistantMsg.Content, _ = shield.Deanonymize(assistantMsg.Content)
				}
				if assistantMsg.ReasoningContent != "" {
					assistantMsg.ReasoningContent, _ = shield.Deanonymize(assistantMsg.ReasoningContent)
				}
				if assistantMsg.Reasoning != "" {
					assistantMsg.Reasoning, _ = shield.Deanonymize(assistantMsg.Reasoning)
				}
			}
			for i := range assistantMsg.ToolCalls {
				if assistantMsg.ToolCalls[i].Function.Arguments != "" {
					restoredArgs, _, rerr := shield.DeanonymizeJSON(assistantMsg.ToolCalls[i].Function.Arguments)
					if rerr == nil {
						assistantMsg.ToolCalls[i].Function.Arguments = restoredArgs
					}
					if drifted := shield.DetectDrift(assistantMsg.ToolCalls[i].Function.Arguments); len(drifted) > 0 {
						emitPrivacyDriftWarning(events, name, model, "tool_arguments", drifted)
					}
				}
			}
			if drifted := shield.DetectDrift(assistantMsg.Content); len(drifted) > 0 {
				emitPrivacyDriftWarning(events, name, model, "assistant_text", drifted)
			}
			if th := assistantMsg.thinking(); th != "" {
				if drifted := shield.DetectDrift(th); len(drifted) > 0 {
					emitPrivacyDriftWarning(events, name, model, "reasoning", drifted)
				}
			}
		}
		assistantMsg.Content = stripThinkTags(assistantMsg.Content)
		if len(assistantMsg.ToolCalls) == 0 && len(roundTools) > 0 && p.textToolCalls(opts.Env) {
			// The model wrote its tool calls as the text of the answer.
			if calls := recoverTextToolCalls(assistantMsg.Content, roundTools); len(calls) > 0 {
				assistantMsg.ToolCalls, assistantMsg.Content = calls, ""
				if events != nil {
					text := fmt.Sprintf("[%s] the model wrote %d tool call(s) as text; running them", name, len(calls))
					pl, _ := json.Marshal(map[string]any{"type": "text_tool_calls", "model": model, "count": len(calls), "text": text})
					events <- provider.Event{Kind: provider.EventStdoutChunk, Timestamp: time.Now(), Payload: pl}
				}
			}
		}
		if strings.TrimSpace(assistantMsg.Content) == "" && len(assistantMsg.ToolCalls) == 0 && p.offEffort != "" && reasoningEffort != p.offEffort && !reasoningRetried {
			// The whole output budget went to thinking. Redo this turn once
			// with reasoning off rather than hand back an empty answer. Only
			// on endpoints that are known to have an "off" value.
			reasoningRetried = true
			reasoningEffort = p.offEffort
			if events != nil {
				reason := "empty content with reasoning on; retrying with reasoning_effort=" + p.offEffort
				pl, _ := json.Marshal(map[string]any{"type": "retry", "model": model, "attempt": 1,
					"reason": reason,
					"text":   "[" + name + " retry] " + reason})
				events <- provider.Event{Kind: provider.EventStdoutChunk, Timestamp: time.Now(), Payload: pl}
			}
			round--
			continue
		}
		if think := strings.TrimSpace(assistantMsg.thinking()); think != "" && events != nil {
			thinkPayload, _ := json.Marshal(map[string]any{
				"type":             "reasoning",
				"model":            model,
				"text":             think,
				"reasoning_tokens": roundReasoning,
			})
			events <- provider.Event{
				Kind:      provider.EventStdoutChunk,
				Timestamp: time.Now(),
				Payload:   thinkPayload,
			}
		}
		history = append(history, assistantMsg.forHistory())

		if txt := strings.TrimSpace(assistantMsg.Content); txt != "" {
			finalText = txt
			// Streamed text already reached the listener delta by delta.
			if events != nil && !streamed {
				txtPayload, _ := json.Marshal(map[string]string{
					"type":  "assistant_text",
					"model": model,
					"text":  txt,
				})
				events <- provider.Event{
					Kind:      provider.EventAssistantText,
					Timestamp: time.Now(),
					Payload:   txtPayload,
				}
			}
		}

		if len(assistantMsg.ToolCalls) == 0 || closingTurn {
			break
		}

		for _, tc := range assistantMsg.ToolCalls {
			if events != nil {
				tcPayload, _ := json.Marshal(map[string]any{
					"id":        tc.ID,
					"tool_name": tc.Function.Name,
					"arguments": tc.Function.Arguments,
					"model":     model,
				})
				events <- provider.Event{
					Kind:      provider.EventToolCall,
					Timestamp: time.Now(),
					Payload:   tcPayload,
				}
			}

			var toolOutput string
			var isErr bool
			var outcome nebiusToolOutcome
			var verdict sentinelVerdict
			gateReq := provider.ToolRequest{
				Tool:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
				Summary:   nebiusToolSummary(tc),
				Workdir:   opts.Workdir,
			}
			gated := false
			if !capGate.Empty() {
				rawArgs := json.RawMessage(strings.TrimSpace(tc.Function.Arguments))
				if len(rawArgs) == 0 || !json.Valid(rawArgs) {
					rawArgs = json.RawMessage("{}")
				}
				if dec, matched := capGate.Inspect(tc.Function.Name, rawArgs); dec == capability.Deny {
					gated = true
					reason := "tool call not permitted by profile allowed_tools"
					if matched != "" {
						reason = "matches denied_tools rule " + matched
					}
					toolOutput = fmt.Sprintf("denied by uta capability gate: %s", reason)
					isErr = true
					if events != nil {
						pl, _ := json.Marshal(map[string]any{
							"tool":      tc.Function.Name,
							"arguments": tc.Function.Arguments,
							"summary":   gateReq.Summary,
							"reason":    reason,
							"pattern":   matched,
							"source":    "capability_gate",
						})
						events <- provider.Event{Kind: provider.EventToolDenied, Timestamp: time.Now(), Payload: pl}
					}
				}
			}
			if !gated && opts.ToolGate != nil {
				decision, gerr := opts.ToolGate.Check(ctx, gateReq)
				if gerr != nil {
					return provider.RunResult{}, fmt.Errorf("%s tool gate: %w", name, gerr)
				}
				if !decision.Allow {
					gated = true
					toolOutput = fmt.Sprintf("denied by uta permissions (%s): %s", decision.Source, decision.Reason)
					isErr = true
					if events != nil {
						pl, _ := json.Marshal(map[string]any{
							"tool":      tc.Function.Name,
							"arguments": tc.Function.Arguments,
							"summary":   gateReq.Summary,
							"reason":    decision.Reason,
							"source":    decision.Source,
						})
						events <- provider.Event{Kind: provider.EventToolDenied, Timestamp: time.Now(), Payload: pl}
					}
				}
			}
			if !gated {
				sentinelTC := tc
				sentinelOpts := opts
				if shield != nil && sentinelGuardedTools[tc.Function.Name] && p.sentinelEnabled(opts.Env) {
					if sentinelTC.Function.Arguments != "" {
						maskedArgs, merr := maskToolArgumentsJSON(ctx, shield, sentinelTC.Function.Arguments)
						if merr != nil {
							return provider.RunResult{ExitCode: 1}, fmt.Errorf("%s privacy shield sentinel mask: %w", name, merr)
						}
						sentinelTC.Function.Arguments = maskedArgs
					}
					if sentinelOpts.Workdir != "" {
						maskedWorkdir, _, merr := shield.Anonymize(ctx, sentinelOpts.Workdir)
						if merr != nil {
							return provider.RunResult{ExitCode: 1}, fmt.Errorf("%s privacy shield sentinel mask: %w", name, merr)
						}
						sentinelOpts.Workdir = maskedWorkdir
					}
				}
				verdict = n.sentinelCheck(ctx, client, apiKey, baseURL, sentinelTC, sentinelOpts)
				if verdict.Blocked && !p.sentinelStrict(opts.Env) &&
					(tc.Function.Name == "write_file" || tc.Function.Name == "edit_file") {
					// File tools are path-confined and every write is
					// checkpointed (revertible with uta undo), so a FAIL
					// here warns instead of blocking; run_command stays
					// hard. The strict setting (UTA_NEBIUS_SENTINEL_STRICT=1
					// for the preset) restores blocking.
					verdict.Blocked = false
					verdict.Status = "warn"
					if events != nil {
						warnPayload, _ := json.Marshal(map[string]any{
							"rule":       p.sentinelRule + "_tool_warn",
							"severity":   "warning",
							"message":    fmt.Sprintf("%s flagged %s (not blocked: write is checkpointed; uta undo reverts it)", verdict.Model, tc.Function.Name),
							"tool":       tc.Function.Name,
							"arguments":  tc.Function.Arguments,
							"model":      verdict.Model,
							"latency_ms": verdict.LatencyMS,
						})
						events <- provider.Event{Kind: provider.EventSentinelAlert, Timestamp: time.Now(), Payload: warnPayload}
					}
				}
			}
			if gated {
				// nothing to execute
			} else if verdict.Blocked {
				toolOutput = fmt.Sprintf("blocked by %s (%s, %d ms): %s", p.sentinelName, verdict.Model, verdict.LatencyMS, verdict.Reason)
				isErr = true
				if events != nil {
					alertPayload, _ := json.Marshal(map[string]any{
						"rule":       p.sentinelRule + "_tool_block",
						"severity":   "high",
						"message":    fmt.Sprintf("%s blocked %s: %s", verdict.Model, tc.Function.Name, verdict.Reason),
						"tool":       tc.Function.Name,
						"arguments":  tc.Function.Arguments,
						"model":      verdict.Model,
						"latency_ms": verdict.LatencyMS,
					})
					events <- provider.Event{
						Kind:      provider.EventSentinelAlert,
						Timestamp: time.Now(),
						Payload:   alertPayload,
					}
				}
			} else {
				if strings.HasPrefix(tc.Function.Name, nebiusMCPPrefix) {
					outcome = n.callMCPTool(ctx, tc, opts)
				} else {
					outcome = executeNebiusTool(withToolActor(ctx, model), tc, opts)
				}
				toolOutput, isErr = outcome.Output, outcome.IsErr
				if outcome.InjectionRule != "" && events != nil {
					injPayload, _ := json.Marshal(map[string]any{
						"rule":     "owasp_asi01_" + outcome.InjectionRule,
						"severity": "warning",
						"message":  fmt.Sprintf("OWASP ASI01 prompt injection pattern (%s) detected in untrusted %s output; content nonce-fenced", outcome.InjectionRule, tc.Function.Name),
						"tool":     tc.Function.Name,
						"summary":  gateReq.Summary,
						"model":    model,
					})
					events <- provider.Event{
						Kind:      provider.EventSentinelAlert,
						Timestamp: time.Now(),
						Payload:   injPayload,
					}
				}
				if opts.ToolGate != nil {
					if extra := opts.ToolGate.After(ctx, gateReq, toolOutput, isErr); strings.TrimSpace(extra) != "" {
						toolOutput += "\n\n" + extra
					}
				}
			}

			if events != nil {
				trMap := map[string]any{
					"tool_call_id": tc.ID,
					"tool_name":    tc.Function.Name,
					"summary":      gateReq.Summary,
					"output":       toolOutput,
					"is_error":     isErr,
				}
				if outcome.Diff != "" {
					trMap["diff"] = outcome.Diff
					trMap["path"] = outcome.Path
				}
				if outcome.Sandbox != "" {
					trMap["sandbox"] = outcome.Sandbox
				}
				if outcome.InjectionRule != "" {
					trMap["injection_detected"] = true
					trMap["injection_rule"] = outcome.InjectionRule
				}
				if verdict.Checked {
					trMap["sentinel"] = verdict.Status
					trMap["sentinel_model"] = verdict.Model
					trMap["sentinel_ms"] = verdict.LatencyMS
				}
				trPayload, _ := json.Marshal(trMap)
				events <- provider.Event{
					Kind:      provider.EventToolResult,
					Timestamp: time.Now(),
					Payload:   trPayload,
				}
			}

			history = append(history, nebiusChatMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    toolOutput,
			})
		}
	}

	n.saveSessionHistory(sessionID, history)

	if totalTokensIn <= 0 {
		totalTokensIn = estimateTokens(effectivePrompt)
	}
	if totalTokensOut <= 0 {
		totalTokensOut = estimateTokens(finalText)
	}
	usage := provider.Usage{
		TokensIn:         totalTokensIn,
		TokensOut:        totalTokensOut,
		CacheReadTokens:  totalCachedTokens,
		CacheWriteTokens: totalCacheWriteTokens,
	}
	usd, _ := p.estimateUSDWithUsage(opts.Env, model, usage)

	if events != nil {
		statMap := map[string]any{
			"type":             "usage",
			"provider":         name,
			"model":            model,
			"role":             string(role),
			"tokens_in":        totalTokensIn,
			"tokens_out":       totalTokensOut,
			"reasoning_tokens": totalReasoningTokens,
			"cached_tokens":    totalCachedTokens,
			"usd":              usd,
			"text":             fmt.Sprintf("[%s usage] model=%s role=%s in=%d out=%d reasoning=%d cached=%d usd=%.6f", name, model, role, totalTokensIn, totalTokensOut, totalReasoningTokens, totalCachedTokens, usd),
		}
		if totalCacheWriteTokens > 0 {
			statMap["cache_write_tokens"] = totalCacheWriteTokens
		}
		statPayload, _ := json.Marshal(statMap)
		events <- provider.Event{
			Kind:      provider.EventStdoutChunk,
			Timestamp: time.Now(),
			Payload:   statPayload,
		}
	}

	return provider.RunResult{
		SessionID:        sessionID,
		FinalText:        finalText,
		RawOutput:        lastRawBytes,
		ExitCode:         0,
		TokensIn:         totalTokensIn,
		TokensOut:        totalTokensOut,
		CacheReadTokens:  totalCachedTokens,
		CacheWriteTokens: totalCacheWriteTokens,
		ApproxUSDCents:   p.estimateUSDCentsWithUsage(opts.Env, model, usage),
		ExactUSD:         usd,
	}, nil
}

func (n *OpenAICompatible) sessionCachePath(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	dir := strings.TrimSpace(n.SessionDir)
	if dir == "" {
		if h := strings.TrimSpace(os.Getenv("UTA_HOME")); h != "" {
			dir = filepath.Join(h, "chat_sessions")
		}
	}
	if dir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sessionID))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".json")
}

func (n *OpenAICompatible) loadSessionHistory(sessionID string) []nebiusChatMessage {
	n.mu.Lock()
	if n.sessions == nil {
		n.sessions = make(map[string][]nebiusChatMessage)
	}
	mem := append([]nebiusChatMessage(nil), n.sessions[sessionID]...)
	n.mu.Unlock()
	if len(mem) > 0 {
		return mem
	}
	p := n.sessionCachePath(sessionID)
	if p == "" {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var disk []nebiusChatMessage
	if err := json.Unmarshal(raw, &disk); err != nil {
		return nil
	}
	n.mu.Lock()
	n.sessions[sessionID] = append([]nebiusChatMessage(nil), disk...)
	n.mu.Unlock()
	return disk
}

func (n *OpenAICompatible) saveSessionHistory(sessionID string, history []nebiusChatMessage) {
	clean := make([]nebiusChatMessage, len(history))
	for i, m := range history {
		clean[i] = m.forHistory()
	}
	n.mu.Lock()
	if n.sessions == nil {
		n.sessions = make(map[string][]nebiusChatMessage)
	}
	n.sessions[sessionID] = clean
	n.mu.Unlock()

	p := n.sessionCachePath(sessionID)
	if p == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	data, err := json.Marshal(clean)
	if err != nil {
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		_ = os.Rename(tmp, p)
	}
}

// parseNebiusSSEStream reads an OpenAI-style event stream incrementally,
// forwarding each content delta to the listener as an assistant_text event
// the moment it arrives. Reasoning deltas are collected separately and
// returned as thinking; usage arrives on the final chunk when the request
// asked for stream_options.include_usage. raw holds every byte read so the
// caller can persist the exchange. Optional restorers (textRestorer, and
// optionally thinkRestorer) restore split privacy placeholders incrementally
// before deltas are emitted or accumulated.
func parseNebiusSSEStream(r io.Reader, model string, events chan<- provider.Event, restorers ...*privacy.StreamRestorer) (finalText, thinking string, tokensIn, tokensOut, cacheReadTokens, cacheWriteTokens int64, raw []byte, reasoningTokens int64, calls []nebiusToolCall) {
	var textRestorer, thinkRestorer *privacy.StreamRestorer
	if len(restorers) > 0 {
		textRestorer = restorers[0]
	}
	if len(restorers) > 1 {
		thinkRestorer = restorers[1]
	}
	var buf, think, rawBuf, pending strings.Builder
	// Tool-call deltas arrive keyed by index: the first carries id, type and
	// the function name, later ones append argument fragments.
	callByIndex := map[int]*nebiusToolCall{}
	var callOrder []int
	nextIndex := 0
	// Token deltas are coalesced into readable flushes (a line, ~80 chars,
	// or 60ms of silence) so a progress renderer that prints one line per
	// event stays legible while the text still appears as it is generated.
	lastFlush := time.Now()
	flush := func() {
		if pending.Len() == 0 || events == nil {
			return
		}
		txtPayload, _ := json.Marshal(map[string]string{
			"type":  "assistant_text",
			"model": model,
			"text":  pending.String(),
		})
		events <- provider.Event{Kind: provider.EventAssistantText, Timestamp: time.Now(), Payload: txtPayload}
		pending.Reset()
		lastFlush = time.Now()
	}
	flushRestorers := func() {
		if textRestorer != nil {
			if tail := textRestorer.Flush(); tail != "" {
				buf.WriteString(tail)
				pending.WriteString(tail)
			}
		}
		if thinkRestorer != nil {
			if tail := thinkRestorer.Flush(); tail != "" {
				think.WriteString(tail)
			}
		}
	}
	defer flush()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		rawLine := scanner.Text()
		rawBuf.WriteString(rawLine)
		rawBuf.WriteByte('\n')
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			flushRestorers()
			flush()
			continue
		}
		var chunk nebiusChatResponse
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if in := chunk.Usage.promptTokens(); in > 0 {
			tokensIn = in
		}
		if out := chunk.Usage.completionTokens(); out > 0 {
			tokensOut = out
		}
		if cr := chunk.Usage.cacheReadTokens(); cr > 0 {
			cacheReadTokens = cr
		}
		if cw := chunk.Usage.cacheWriteTokens(); cw > 0 {
			cacheWriteTokens = cw
		}
		if chunk.Usage.CompletionTokensDetails.ReasoningTokens > 0 {
			reasoningTokens = chunk.Usage.CompletionTokensDetails.ReasoningTokens
		}
		for _, c := range chunk.Choices {
			for _, tc := range c.Delta.ToolCalls {
				idx := nextIndex
				if tc.Index != nil {
					idx = *tc.Index
				} else if tc.ID == "" && len(callOrder) > 0 {
					idx = callOrder[len(callOrder)-1] // fragment without index: continue the last call
				}
				cur, ok := callByIndex[idx]
				if !ok {
					cur = &nebiusToolCall{}
					callByIndex[idx] = cur
					callOrder = append(callOrder, idx)
					nextIndex = idx + 1
				}
				if tc.ID != "" {
					cur.ID = tc.ID
				}
				if tc.Type != "" {
					cur.Type = tc.Type
				}
				if tc.Function.Name != "" {
					cur.Function.Name = tc.Function.Name
				}
				cur.Function.Arguments += tc.Function.Arguments
			}
			t := c.Delta.thinking()
			if t == "" {
				t = c.Message.thinking()
			}
			if t != "" {
				if thinkRestorer != nil {
					t = thinkRestorer.Push(t)
				}
				if t != "" {
					think.WriteString(t)
				}
			}
			delta := c.Delta.Content
			if delta == "" {
				delta = c.Message.Content
			}
			if delta != "" {
				if textRestorer != nil {
					delta = textRestorer.Push(delta)
				}
				if delta != "" {
					buf.WriteString(delta)
					pending.WriteString(delta)
					switch {
					case strings.Contains(delta, "\n") || pending.Len() >= 80:
						flush()
					case time.Since(lastFlush) >= 60*time.Millisecond:
						// Time-based flush: stop at the last space so a word is
						// never split across two lines of the progress view.
						if cut := strings.LastIndexByte(pending.String(), ' '); cut > 0 {
							rest := pending.String()[cut+1:]
							head := pending.String()[:cut+1]
							pending.Reset()
							pending.WriteString(head)
							flush()
							pending.WriteString(rest)
						}
					}
				}
			}
		}
	}
	flushRestorers()
	flush()
	for _, idx := range callOrder {
		c := *callByIndex[idx]
		if c.Type == "" {
			c.Type = "function"
		}
		if c.ID == "" {
			c.ID = fmt.Sprintf("call_%d", idx)
		}
		calls = append(calls, c)
	}
	return stripThinkTags(strings.TrimSpace(buf.String())), think.String(), tokensIn, tokensOut, cacheReadTokens, cacheWriteTokens, []byte(rawBuf.String()), reasoningTokens, calls
}

// nebiusSleep waits for the retry delay, reporting the retry on the event
// channel. It returns false when the context ended first.
func nebiusSleep(ctx context.Context, d time.Duration, events chan<- provider.Event, name, model string, attempt int, reason string) bool {
	if events != nil {
		pl, _ := json.Marshal(map[string]any{
			"type":           "retry",
			"model":          model,
			"attempt":        attempt,
			"retry_delay_ms": d.Milliseconds(),
			"reason":         reason,
			"text":           fmt.Sprintf("[%s retry %d in %s] %s", name, attempt, d.Round(time.Millisecond), reason),
		})
		events <- provider.Event{Kind: provider.EventStdoutChunk, Timestamp: time.Now(), Payload: pl}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
