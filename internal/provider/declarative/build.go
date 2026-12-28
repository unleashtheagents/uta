package declarative

import (
	"fmt"
	"strconv"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/provider/builtin"
)

// Build turns a parsed descriptor into a runnable provider: the CLI wrapper
// in this package for `kind: cli`, uta's own agent loop over the described
// endpoint for `kind: openai`, or the bidirectional ACP stdio client for
// `kind: acp`.
func Build(desc *config.ProviderDescriptor) (provider.AgentProvider, error) {
	if desc.IsOpenAI() {
		return builtin.NewOpenAICompatible(OpenAIConfig(desc))
	}
	if desc.IsACP() {
		return NewACP(desc)
	}
	return New(desc)
}

// OpenAIConfig maps a `kind: openai` descriptor onto the agent loop's
// configuration. Options the descriptor leaves out stay unset, so the
// loop's own defaults apply.
func OpenAIConfig(desc *config.ProviderDescriptor) builtin.OpenAIConfig {
	cfg := builtin.OpenAIConfig{
		Name:                  desc.Name,
		BaseURL:               desc.API.BaseURL,
		APIKeyEnv:             desc.API.KeyEnv,
		KeyOptional:           desc.API.KeyOptional,
		Headers:               desc.API.Headers,
		Model:                 desc.Model,
		Aliases:               desc.Aliases,
		Notes:                 desc.Notes,
		CompletionTokensParam: desc.Options.MaxTokensParam == "max_completion_tokens",
		Options:               map[string]string{},
	}
	if len(desc.Roles) > 0 {
		cfg.RoleModels = make(map[provider.Role]string, len(desc.Roles))
		for role, model := range desc.Roles {
			cfg.RoleModels[provider.Role(role)] = model
		}
	}
	if len(desc.Pricing) > 0 {
		cfg.Prices = make(map[string]builtin.ModelPrice, len(desc.Pricing))
		for model, price := range desc.Pricing {
			cfg.Prices[model] = builtin.ModelPrice{
				InputUSDPerMtok:      price.InputUSDPerMtok,
				OutputUSDPerMtok:     price.OutputUSDPerMtok,
				CacheReadUSDPerMtok:  price.CacheReadUSDPerMtok,
				CacheWriteUSDPerMtok: price.CacheWriteUSDPerMtok,
			}
		}
	}

	o := desc.Options
	setBool := func(key string, v *bool) {
		if v == nil {
			return
		}
		cfg.Options[key] = "0"
		if *v {
			cfg.Options[key] = "1"
		}
	}
	setInt := func(key string, v *int) {
		if v != nil {
			cfg.Options[key] = strconv.Itoa(*v)
		}
	}
	setString := func(key, v string) {
		if v != "" {
			cfg.Options[key] = v
		}
	}
	setBool(builtin.OptStream, o.Stream)
	setBool(builtin.OptInjectRules, o.InjectRules)
	setBool(builtin.OptMCP, o.MCP)
	setBool(builtin.OptSentinel, o.Sentinel)
	setBool(builtin.OptSentinelStrict, o.SentinelStrict)
	setBool(builtin.OptTextToolCalls, o.TextToolCalls)
	setBool(builtin.OptZDR, o.ZDR)
	setBool(builtin.OptPromptCache, o.PromptCache)
	if o.ZDR != nil {
		cfg.ZDR = *o.ZDR
	}
	if o.PromptCache != nil {
		cfg.PromptCache = *o.PromptCache
	}
	setInt(builtin.OptMaxTokens, o.MaxTokens)
	setInt(builtin.OptMaxToolRounds, o.MaxToolRounds)
	setInt(builtin.OptMaxRetries, o.MaxRetries)
	setInt(builtin.OptCompactHistoryTokens, o.CompactHistoryTokens)
	setString(builtin.OptReasoningEffort, o.ReasoningEffort)
	setString(builtin.OptServiceTier, o.ServiceTier)
	setString(builtin.OptSystemPrompt, o.SystemPrompt)
	if o.Temperature != nil {
		cfg.Options[builtin.OptTemperature] = fmt.Sprintf("%g", *o.Temperature)
	}
	return cfg
}
