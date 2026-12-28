package declarative

import (
	"testing"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/provider/builtin"
)

func ptr[T any](v T) *T { return &v }

func TestBuild_DispatchesOnKind(t *testing.T) {
	cli := &config.ProviderDescriptor{
		Name: "wrapped", Binary: "echo",
		Detect:     config.ProviderDescriptorDetect{VersionRegex: `(\d+)`},
		Invocation: config.ProviderDescriptorInvocation{Argv: []string{"{{prompt}}"}},
		Output:     config.ProviderDescriptorOutput{Format: "text"},
	}
	p, err := Build(cli)
	if err != nil {
		t.Fatalf("Build(cli): %v", err)
	}
	if _, ok := p.(*Provider); !ok {
		t.Errorf("a cli descriptor built %T, want the CLI wrapper", p)
	}

	endpoint := &config.ProviderDescriptor{Name: "lab", Kind: config.ProviderKindOpenAI, Model: "m"}
	endpoint.API.BaseURL = "http://localhost:8000/v1"
	p, err = Build(endpoint)
	if err != nil {
		t.Fatalf("Build(openai): %v", err)
	}
	if _, ok := p.(*builtin.OpenAICompatible); !ok {
		t.Errorf("an openai descriptor built %T, want the agent loop", p)
	}
	if p.Name() != "lab" {
		t.Errorf("Name = %q", p.Name())
	}
	// The loop reports which variables it reads, so the CLI can offer
	// model selection and key storage without knowing the provider.
	if sel, ok := p.(provider.ModelSelector); !ok || sel.ModelEnvVar() != "LAB_MODEL" {
		t.Errorf("ModelSelector = %v", ok)
	}
	if kh, ok := p.(provider.KeyHolder); !ok || kh.APIKeyEnvVar() != "LAB_API_KEY" {
		t.Errorf("KeyHolder = %v", ok)
	}
	if _, ok := p.(provider.Resumable); !ok {
		t.Errorf("the agent loop must be resumable")
	}

	// A descriptor the loop cannot run is an error, not a broken provider.
	broken := &config.ProviderDescriptor{Name: "lab", Kind: config.ProviderKindOpenAI}
	if _, err := Build(broken); err == nil {
		t.Error("Build accepted an endpoint without a base URL")
	}

	acpDesc := &config.ProviderDescriptor{
		Name:   "ext-acp",
		Kind:   config.ProviderKindACP,
		Binary: "echo",
		Args:   []string{"acp"},
	}
	p, err = Build(acpDesc)
	if err != nil {
		t.Fatalf("Build(acp): %v", err)
	}
	if _, ok := p.(*ACPProvider); !ok {
		t.Errorf("an acp descriptor built %T, want *ACPProvider", p)
	}
	if _, ok := p.(provider.Resumable); !ok {
		t.Errorf("an acp provider must implement provider.Resumable")
	}
}

func TestOpenAIConfig_MapsEveryOption(t *testing.T) {
	d := &config.ProviderDescriptor{
		Name: "lab", Kind: config.ProviderKindOpenAI, Model: "m", Notes: "lab cluster",
		Roles:   map[string]string{"planner": "big", "sentinel": "guard"},
		Aliases: map[string]string{"b": "big"},
		Pricing: map[string]config.ProviderDescriptorPrice{"big": {InputUSDPerMtok: 2, OutputUSDPerMtok: 6}},
	}
	d.API = config.ProviderDescriptorAPI{BaseURL: "http://x/v1", KeyEnv: "LAB_TOKEN", KeyOptional: true, Headers: map[string]string{"X-A": "b"}}
	d.Options = config.ProviderDescriptorOptions{
		Stream: ptr(false), MaxTokens: ptr(512), MaxTokensParam: "max_completion_tokens",
		Temperature: ptr(0.0), MaxToolRounds: ptr(30), MaxRetries: ptr(0), CompactHistoryTokens: ptr(0),
		ReasoningEffort: "high", ServiceTier: "flex", SystemPrompt: "be brief",
		InjectRules: ptr(true), MCP: ptr(false), Sentinel: ptr(true), SentinelStrict: ptr(true),
		TextToolCalls: ptr(false),
	}
	cfg := OpenAIConfig(d)

	if cfg.Name != "lab" || cfg.BaseURL != "http://x/v1" || cfg.APIKeyEnv != "LAB_TOKEN" || !cfg.KeyOptional ||
		cfg.Headers["X-A"] != "b" || cfg.Model != "m" || cfg.Notes != "lab cluster" || !cfg.CompletionTokensParam {
		t.Errorf("endpoint fields = %+v", cfg)
	}
	if cfg.RoleModels[provider.RolePlanner] != "big" || cfg.RoleModels[provider.RoleSentinel] != "guard" {
		t.Errorf("RoleModels = %v", cfg.RoleModels)
	}
	if cfg.Aliases["b"] != "big" || cfg.Prices["big"].OutputUSDPerMtok != 6 {
		t.Errorf("aliases/prices = %v / %v", cfg.Aliases, cfg.Prices)
	}
	want := map[string]string{
		builtin.OptStream: "0", builtin.OptMaxTokens: "512", builtin.OptTemperature: "0",
		builtin.OptMaxToolRounds: "30", builtin.OptMaxRetries: "0", builtin.OptCompactHistoryTokens: "0",
		builtin.OptReasoningEffort: "high", builtin.OptServiceTier: "flex", builtin.OptSystemPrompt: "be brief",
		builtin.OptInjectRules: "1", builtin.OptMCP: "0", builtin.OptSentinel: "1", builtin.OptSentinelStrict: "1",
		builtin.OptTextToolCalls: "0",
	}
	for k, v := range want {
		if cfg.Options[k] != v {
			t.Errorf("Options[%s] = %q, want %q", k, cfg.Options[k], v)
		}
	}
	if len(cfg.Options) != len(want) {
		t.Errorf("Options has %d entries, want %d: %v", len(cfg.Options), len(want), cfg.Options)
	}

	// Options the descriptor leaves out stay unset so the loop's defaults apply.
	bare := &config.ProviderDescriptor{Name: "lab", Kind: config.ProviderKindOpenAI, Model: "m"}
	bare.API.BaseURL = "http://x/v1"
	if got := OpenAIConfig(bare).Options; len(got) != 0 {
		t.Errorf("a bare descriptor produced options %v", got)
	}
}

func TestOpenAIConfig_MapsZDRPromptCacheAndCachePricing(t *testing.T) {
	d := &config.ProviderDescriptor{
		Name: "openrouter", Kind: config.ProviderKindOpenAI, Model: "anthropic/claude-sonnet-4.5",
		Pricing: map[string]config.ProviderDescriptorPrice{
			"anthropic/claude-sonnet-4.5": {
				InputUSDPerMtok:      3.0,
				OutputUSDPerMtok:     15.0,
				CacheReadUSDPerMtok:  0.30,
				CacheWriteUSDPerMtok: 3.75,
			},
		},
	}
	d.API.BaseURL = "https://openrouter.ai/api/v1"
	d.Options.ZDR = ptr(true)
	d.Options.PromptCache = ptr(true)

	cfg := OpenAIConfig(d)
	if !cfg.ZDR || !cfg.PromptCache {
		t.Fatalf("ZDR=%v PromptCache=%v, want true/true", cfg.ZDR, cfg.PromptCache)
	}
	if cfg.Options[builtin.OptZDR] != "1" || cfg.Options[builtin.OptPromptCache] != "1" {
		t.Fatalf("Options = %v", cfg.Options)
	}
	p := cfg.Prices["anthropic/claude-sonnet-4.5"]
	if p.CacheReadUSDPerMtok != 0.30 || p.CacheWriteUSDPerMtok != 3.75 {
		t.Fatalf("cache prices = %+v", p)
	}
}
