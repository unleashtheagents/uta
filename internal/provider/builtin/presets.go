package builtin

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
)

const (
	defaultOllamaModel     = "llama3.3"
	defaultLMStudioHost    = "http://127.0.0.1:1234"
	defaultLMStudioModel   = "local-model"
	ollamaTagsProbeTimeout = 120 * time.Millisecond
)

// defaultOllamaHost is the local Ollama root URL used when OLLAMA_HOST is not
// set. Kept as a package variable so unit tests can point UTA_DETECT_LOCAL=1
// auto-discovery at an httptest.Server without touching port 11434.
var defaultOllamaHost = "http://127.0.0.1:11434"

// AutoEnvProviders returns zero-config OpenAI-compatible HTTP providers for
// major cloud APIs whose credentials are present in the user's environment
// (OPENAI_API_KEY, ANTHROPIC_API_KEY, OPENROUTER_API_KEY, GROQ_API_KEY) as
// well as local inference servers (Ollama via OLLAMA_HOST / UTA_OLLAMA_MODEL
// or opt-in UTA_DETECT_LOCAL=1 /api/tags discovery; LM Studio via
// LMSTUDIO_HOST / UTA_LMSTUDIO_MODEL).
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
				PromptCache: isOn(os.Getenv("UTA_PROMPT_CACHE")),
				Notes:       "Anthropic Messages compat API (zero-config auto-detected)",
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
				ZDR:         isOn(os.Getenv("UTA_ZDR")),
				PromptCache: isOn(os.Getenv("UTA_PROMPT_CACHE")),
				Notes:       "OpenRouter (zero-config auto-detected)",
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

	if p := autoOllamaProvider(); p != nil {
		out = append(out, p)
	}
	if p := autoLMStudioProvider(); p != nil {
		out = append(out, p)
	}
	return out
}

func autoOllamaProvider() *OpenAICompatible {
	rawHost := strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	explicitModel := strings.TrimSpace(os.Getenv("UTA_OLLAMA_MODEL"))
	detectLocal := isOn(os.Getenv("UTA_DETECT_LOCAL"))
	detectOff := isOff(os.Getenv("UTA_DETECT_LOCAL"))

	if rawHost == "" && explicitModel == "" && !detectLocal {
		return nil
	}

	root := normalizeLocalHostRoot(rawHost, defaultOllamaHost, "11434")
	model := explicitModel
	if model == "" {
		model = strings.TrimSpace(os.Getenv("OLLAMA_MODEL"))
	}
	if model == "" && (detectLocal || (rawHost != "" && !detectOff)) {
		model = probeOllamaFirstModel(context.Background(), root)
	}
	if model == "" {
		if rawHost == "" && explicitModel == "" {
			// Opt-in local detection found no running Ollama with installed models.
			return nil
		}
		model = defaultOllamaModel
	}

	p, err := NewOpenAICompatible(OpenAIConfig{
		Name:        "ollama",
		Label:       "Ollama",
		BaseURL:     root + "/v1",
		KeyOptional: true,
		Model:       model,
		Prices: map[string]ModelPrice{
			AnyModel: {InputUSDPerMtok: 0, OutputUSDPerMtok: 0},
		},
		Notes: "Ollama local models (zero-config auto-detected)",
	})
	if err != nil {
		return nil
	}
	return p
}

func autoLMStudioProvider() *OpenAICompatible {
	rawHost := strings.TrimSpace(os.Getenv("LMSTUDIO_HOST"))
	explicitModel := strings.TrimSpace(os.Getenv("UTA_LMSTUDIO_MODEL"))
	if rawHost == "" && explicitModel == "" {
		return nil
	}

	root := normalizeLocalHostRoot(rawHost, defaultLMStudioHost, "1234")
	model := explicitModel
	if model == "" {
		model = strings.TrimSpace(os.Getenv("LMSTUDIO_MODEL"))
	}
	if model == "" {
		model = defaultLMStudioModel
	}

	p, err := NewOpenAICompatible(OpenAIConfig{
		Name:        "lmstudio",
		Label:       "LM Studio",
		BaseURL:     root + "/v1",
		KeyOptional: true,
		Model:       model,
		Prices: map[string]ModelPrice{
			AnyModel: {InputUSDPerMtok: 0, OutputUSDPerMtok: 0},
		},
		Notes: "LM Studio local models (zero-config auto-detected)",
	})
	if err != nil {
		return nil
	}
	return p
}

// normalizeLocalHostRoot normalizes a host/URL env value (such as OLLAMA_HOST
// or LMSTUDIO_HOST) into a clean scheme://host[:port][/prefix] root without a
// trailing "/v1" or "/", so callers can address both "<root>/v1" and native
// endpoints like "<root>/api/tags".
func normalizeLocalHostRoot(raw, fallbackRoot, defaultPort string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(fallbackRoot), "/"), "/v1")
	}
	lower := strings.ToLower(s)
	hadScheme := strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
	if !hadScheme {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(fallbackRoot), "/"), "/v1")
	}
	host := u.Hostname()
	port := u.Port()
	if host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	if port == "" && !hadScheme && defaultPort != "" {
		port = defaultPort
	}
	if port != "" {
		u.Host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		u.Host = "[" + host + "]"
	} else {
		u.Host = host
	}
	path := strings.TrimRight(u.Path, "/")
	path = strings.TrimSuffix(path, "/v1")
	u.Path = path
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

// probeOllamaFirstModel queries GET <rootURL>/api/tags with a strict 120ms
// timeout and returns the name of the first installed Ollama model, or "" if
// unreachable, slow, or empty.
func probeOllamaFirstModel(ctx context.Context, rootURL string) string {
	pctx, cancel := context.WithTimeout(ctx, ollamaTagsProbeTimeout)
	defer cancel()

	target := strings.TrimRight(rootURL, "/") + "/api/tags"
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, target, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: ollamaTagsProbeTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ""
	}
	var payload struct {
		Models []struct {
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	for _, m := range payload.Models {
		if name := strings.TrimSpace(m.Name); name != "" {
			return name
		}
		if name := strings.TrimSpace(m.Model); name != "" {
			return name
		}
	}
	return ""
}
