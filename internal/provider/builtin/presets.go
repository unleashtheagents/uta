package builtin

import (
	"os"
	"strings"

	"github.com/unleashtheagents/uta/internal/provider"
)

// AutoEnvProviders returns zero-config OpenAI-compatible HTTP providers for
// major cloud APIs whose credentials are present in the user's environment
// (OPENAI_API_KEY, ANTHROPIC_API_KEY, OPENROUTER_API_KEY, GROQ_API_KEY).
// Explicit descriptors in ~/.uta/providers/<name>.yaml always override these.
func AutoEnvProviders() []*OpenAICompatible {
	type spec struct {
		env string
		cfg OpenAIConfig
	}
	specs := []spec{
		{
			env: "OPENAI_API_KEY",
			cfg: OpenAIConfig{
				Name:                  "openai",
				Label:                 "OpenAI API",
				BaseURL:               "https://api.openai.com/v1",
				APIKeyEnv:             "OPENAI_API_KEY",
				Model:                 "gpt-4.1",
				CompletionTokensParam: true,
				RoleModels: map[provider.Role]string{
					provider.RolePlanner:   "gpt-4.1",
					provider.RoleWorker:    "gpt-4.1-mini",
					provider.RoleSynthesis: "gpt-4.1",
					provider.RoleJudge:     "gpt-4.1",
					provider.RoleCompact:   "gpt-4.1-nano",
					provider.RoleSentinel:  "gpt-4.1-nano",
				},
				Prices: map[string]ModelPrice{
					"gpt-4.1":      {InputUSDPerMtok: 2.00, OutputUSDPerMtok: 8.00},
					"gpt-4.1-mini": {InputUSDPerMtok: 0.40, OutputUSDPerMtok: 1.60},
					"gpt-4.1-nano": {InputUSDPerMtok: 0.10, OutputUSDPerMtok: 0.40},
					AnyModel:       {InputUSDPerMtok: 2.00, OutputUSDPerMtok: 8.00},
				},
				Notes: "OpenAI API (zero-config auto-detected)",
			},
		},
		{
			env: "ANTHROPIC_API_KEY",
			cfg: OpenAIConfig{
				Name:      "anthropic",
				Label:     "Anthropic API",
				BaseURL:   "https://api.anthropic.com/v1",
				APIKeyEnv: "ANTHROPIC_API_KEY",
				Headers:   map[string]string{"anthropic-version": "2023-06-01"},
				Model:     "claude-sonnet-4-5",
				RoleModels: map[provider.Role]string{
					provider.RolePlanner:   "claude-sonnet-4-5",
					provider.RoleWorker:    "claude-sonnet-4-5",
					provider.RoleSynthesis: "claude-sonnet-4-5",
					provider.RoleJudge:     "claude-sonnet-4-5",
					provider.RoleCompact:   "claude-haiku-4-5",
					provider.RoleSentinel:  "claude-haiku-4-5",
				},
				Prices: map[string]ModelPrice{
					"claude-sonnet-4-5": {InputUSDPerMtok: 3.00, OutputUSDPerMtok: 15.00},
					"claude-haiku-4-5":  {InputUSDPerMtok: 1.00, OutputUSDPerMtok: 5.00},
					AnyModel:            {InputUSDPerMtok: 3.00, OutputUSDPerMtok: 15.00},
				},
				Notes: "Anthropic Messages compat API (zero-config auto-detected)",
			},
		},
		{
			env: "OPENROUTER_API_KEY",
			cfg: OpenAIConfig{
				Name:      "openrouter",
				Label:     "OpenRouter",
				BaseURL:   "https://openrouter.ai/api/v1",
				APIKeyEnv: "OPENROUTER_API_KEY",
				Model:     "anthropic/claude-sonnet-4.5",
				Prices: map[string]ModelPrice{
					AnyModel: {InputUSDPerMtok: 1.50, OutputUSDPerMtok: 6.00},
				},
				Notes: "OpenRouter (zero-config auto-detected)",
			},
		},
		{
			env: "GROQ_API_KEY",
			cfg: OpenAIConfig{
				Name:      "groq",
				Label:     "Groq",
				BaseURL:   "https://api.groq.com/openai/v1",
				APIKeyEnv: "GROQ_API_KEY",
				Model:     "llama-3.3-70b-versatile",
				Prices: map[string]ModelPrice{
					AnyModel: {InputUSDPerMtok: 0.59, OutputUSDPerMtok: 0.79},
				},
				Notes: "Groq Cloud (zero-config auto-detected)",
			},
		},
	}

	var out []*OpenAICompatible
	for _, s := range specs {
		if strings.TrimSpace(os.Getenv(s.env)) == "" {
			continue
		}
		if p, err := NewOpenAICompatible(s.cfg); err == nil {
			out = append(out, p)
		}
	}
	return out
}
