package builtin

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
)

func TestPromptCachePricing_DiscountAndNoInflation(t *testing.T) {
	price := ModelPrice{InputUSDPerMtok: 3.00, OutputUSDPerMtok: 15.00}

	// Zero cache tokens must produce exact uncached cost (never inflated).
	uncached := EstimateUsageUSD(provider.Usage{TokensIn: 1_000_000, TokensOut: 100_000}, price)
	wantUncached := 3.00 + 1.50
	if math.Abs(uncached-wantUncached) > 1e-12 {
		t.Fatalf("uncached = %v, want %v", uncached, wantUncached)
	}

	// 800k cache read out of 1M input -> 200k*$3/M + 800k*$0.30/M = $0.60 + $0.24 = $0.84.
	withRead := EstimateUsageUSD(provider.Usage{TokensIn: 1_000_000, CacheReadTokens: 800_000}, price)
	if math.Abs(withRead-0.84) > 1e-12 {
		t.Fatalf("withRead = %v, want 0.84", withRead)
	}
	if withRead >= 3.00 {
		t.Fatalf("cache read did not apply discount: %v", withRead)
	}

	// 200k fresh + 800k cache write (1.25x = $3.75/M) -> 200k*$3/M + 800k*$3.75/M = $0.60 + $3.00 = $3.60.
	withWrite := EstimateUsageUSD(provider.Usage{TokensIn: 1_000_000, CacheWriteTokens: 800_000}, price)
	if math.Abs(withWrite-3.60) > 1e-12 {
		t.Fatalf("withWrite = %v, want 3.60", withWrite)
	}

	// Mixed: 100k fresh ($0.30) + 700k read ($0.21) + 200k write ($0.75) + 100k out ($1.50) = $2.76.
	mixed := EstimateUsageUSD(provider.Usage{
		TokensIn:         1_000_000,
		TokensOut:        100_000,
		CacheReadTokens:  700_000,
		CacheWriteTokens: 200_000,
	}, price)
	if math.Abs(mixed-2.76) > 1e-12 {
		t.Fatalf("mixed = %v, want 2.76", mixed)
	}

	// Explicit cache prices override default multipliers.
	custom := ModelPrice{
		InputUSDPerMtok:      2.00,
		OutputUSDPerMtok:     8.00,
		CacheReadUSDPerMtok:  0.50,
		CacheWriteUSDPerMtok: 2.20,
	}
	gotCustom := EstimateUsageUSD(provider.Usage{
		TokensIn:         1_000_000,
		CacheReadTokens:  500_000,
		CacheWriteTokens: 500_000,
	}, custom)
	// 500k*$0.50/M + 500k*$2.20/M = $0.25 + $1.10 = $1.35.
	if math.Abs(gotCustom-1.35) > 1e-12 {
		t.Fatalf("custom cache prices = %v, want 1.35", gotCustom)
	}

	// Nebius cache-discounted estimate.
	nebUSD, ok := NebiusEstimateUSDWithUsage(nil, NebiusModelUltra, provider.Usage{
		TokensIn:        1_000_000,
		CacheReadTokens: 900_000,
	})
	// 100k*$1/M + 900k*$0.10/M = $0.10 + $0.09 = $0.19.
	if !ok || math.Abs(nebUSD-0.19) > 1e-12 {
		t.Fatalf("NebiusEstimateUSDWithUsage = %v ok=%v, want 0.19", nebUSD, ok)
	}
}

func TestOpenAICompatible_ParsesCachedTokensJSONAndSSE(t *testing.T) {
	t.Run("json_openai_cached_tokens", func(t *testing.T) {
		clearEnv(t, "UTA_OPENROUTER_PRICING", "UTA_ZDR", "UTA_OPENROUTER_ZDR", "UTA_PROMPT_CACHE", "UTA_OPENROUTER_PROMPT_CACHE")
		ep := newFakeEndpoint(t, func(int, recordedCall) (int, string) {
			return http.StatusOK, `{
				"choices": [{"message": {"role": "assistant", "content": "cached answer"}}],
				"usage": {
					"prompt_tokens": 1000000,
					"completion_tokens": 100000,
					"prompt_tokens_details": {"cached_tokens": 800000}
				}
			}`
		})
		p := mustProvider(t, OpenAIConfig{
			Name: "openrouter", BaseURL: ep.srv.URL + "/v1", Model: "openai/gpt-4.1", KeyOptional: true,
			Prices: map[string]ModelPrice{AnyModel: {InputUSDPerMtok: 2.00, OutputUSDPerMtok: 8.00}},
		})
		res, err := p.RunHeadless(context.Background(), "hi", provider.RunOptions{Env: []string{"UTA_OPENROUTER_STREAM=0"}}, nil)
		if err != nil {
			t.Fatalf("RunHeadless: %v", err)
		}
		if res.TokensIn != 1_000_000 || res.CacheReadTokens != 800_000 || res.CacheWriteTokens != 0 {
			t.Fatalf("usage = %+v", res.Usage())
		}
		// 200k*$2/M + 800k*$0.20/M + 100k*$8/M = $0.40 + $0.16 + $0.80 = $1.36.
		if math.Abs(res.ExactUSD-1.36) > 1e-9 || res.ApproxUSDCents != 136 {
			t.Fatalf("cost = $%.6f (%d cents), want $1.36 (136 cents)", res.ExactUSD, res.ApproxUSDCents)
		}
	})

	t.Run("json_anthropic_cache_read_and_write", func(t *testing.T) {
		clearEnv(t, "UTA_ANTHROPIC_PRICING", "UTA_PROMPT_CACHE", "UTA_ANTHROPIC_PROMPT_CACHE")
		ep := newFakeEndpoint(t, func(int, recordedCall) (int, string) {
			return http.StatusOK, `{
				"choices": [{"message": {"role": "assistant", "content": "ok"}}],
				"usage": {
					"input_tokens": 100000,
					"output_tokens": 100000,
					"cache_read_input_tokens": 700000,
					"cache_creation_input_tokens": 200000
				}
			}`
		})
		p := mustProvider(t, OpenAIConfig{
			Name: "anthropic", BaseURL: ep.srv.URL + "/v1", Model: "claude-sonnet-4-5", KeyOptional: true,
			Prices: map[string]ModelPrice{"claude-sonnet-4-5": {InputUSDPerMtok: 3.00, OutputUSDPerMtok: 15.00}},
		})
		res, err := p.RunHeadless(context.Background(), "hi", provider.RunOptions{Env: []string{"UTA_ANTHROPIC_STREAM=0"}}, nil)
		if err != nil {
			t.Fatalf("RunHeadless: %v", err)
		}
		if res.TokensIn != 1_000_000 || res.TokensOut != 100_000 || res.CacheReadTokens != 700_000 || res.CacheWriteTokens != 200_000 {
			t.Fatalf("usage = %+v", res.Usage())
		}
		if math.Abs(res.ExactUSD-2.76) > 1e-9 {
			t.Fatalf("ExactUSD = %v, want 2.76", res.ExactUSD)
		}
	})

	t.Run("sse_cached_tokens", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"streamed\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000000,\"completion_tokens\":50000,\"prompt_tokens_details\":{\"cached_tokens\":900000}}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		p := mustProvider(t, OpenAIConfig{
			Name: "openrouter", BaseURL: srv.URL + "/v1", Model: "m", KeyOptional: true,
			Prices: map[string]ModelPrice{AnyModel: {InputUSDPerMtok: 1.00, OutputUSDPerMtok: 4.00}},
		})
		events := make(chan provider.Event, 16)
		res, err := p.RunHeadless(context.Background(), "hi", provider.RunOptions{Env: []string{"UTA_OPENROUTER_STREAM=1"}}, events)
		close(events)
		if err != nil {
			t.Fatalf("RunHeadless SSE: %v", err)
		}
		if res.CacheReadTokens != 900_000 {
			t.Fatalf("SSE CacheReadTokens = %d, want 900000", res.CacheReadTokens)
		}
		// 100k*$1/M + 900k*$0.10/M + 50k*$4/M = $0.10 + $0.09 + $0.20 = $0.39.
		if math.Abs(res.ExactUSD-0.39) > 1e-9 {
			t.Fatalf("SSE ExactUSD = %v, want 0.39", res.ExactUSD)
		}
	})
}

func TestClaude_ParsesCacheTokensAndExactUSD(t *testing.T) {
	ch := make(chan provider.Event, 8)
	var acc claudeUsage

	_, _, u1 := parseClaudeLine([]byte(`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":50,"output_tokens":20,"cache_creation_input_tokens":100,"cache_read_input_tokens":400}}}`), ch)
	acc.merge(u1)
	if acc.cacheReadTokens != 400 || acc.cacheWriteTokens != 100 || acc.tokensIn != 550 {
		t.Fatalf("assistant usage = %+v", acc)
	}

	_, _, u2 := parseClaudeLine([]byte(`{"type":"result","session_id":"s1","result":"done","usage":{"input_tokens":80,"output_tokens":30,"cache_creation_input_tokens":150,"cache_read_input_tokens":900},"total_cost_usd":0.0042}`), ch)
	acc.merge(u2)
	if acc.tokensIn != 1130 || acc.tokensOut != 30 || acc.cacheReadTokens != 900 || acc.cacheWriteTokens != 150 {
		t.Fatalf("result usage = %+v", acc)
	}
	if math.Abs(acc.exactUSD-0.0042) > 1e-12 {
		t.Fatalf("exactUSD = %v, want 0.0042", acc.exactUSD)
	}
}

func TestCodex_ParsesCachedInputTokens(t *testing.T) {
	ch := make(chan provider.Event, 4)
	_, _, inTok, outTok, cacheRead := parseCodexLineWithCache([]byte(`{"type":"turn.completed","usage":{"input_tokens":1000,"output_tokens":200,"cached_input_tokens":750}}`), ch)
	if inTok != 1000 || outTok != 200 || cacheRead != 750 {
		t.Fatalf("codex usage = (%d, %d, %d), want (1000, 200, 750)", inTok, outTok, cacheRead)
	}
}

func TestOpenAICompatible_AnthropicPromptCaching(t *testing.T) {
	clearEnv(t, "UTA_PROMPT_CACHE", "UTA_ANTHROPIC_PROMPT_CACHE", "UTA_OPENAI_PROMPT_CACHE", "UTA_OPENROUTER_PROMPT_CACHE")

	t.Run("enabled_on_anthropic_attaches_ephemeral_cache_control", func(t *testing.T) {
		ep := newFakeEndpoint(t, always("cached"))
		p := mustProvider(t, OpenAIConfig{
			Name: "anthropic", BaseURL: ep.srv.URL + "/v1", Model: "claude-sonnet-4-5", KeyOptional: true,
			PromptCache: true,
			Options:     map[string]string{OptSystemPrompt: "You are a concise architect.", OptStream: "0"},
		})
		if _, err := p.RunHeadless(context.Background(), "hello", provider.RunOptions{}, nil); err != nil {
			t.Fatalf("RunHeadless: %v", err)
		}
		calls := ep.chatCalls()
		if len(calls) != 1 {
			t.Fatalf("calls = %d", len(calls))
		}
		msgs, _ := calls[0].Body["messages"].([]any)
		if len(msgs) != 2 {
			t.Fatalf("messages = %v", msgs)
		}
		sysMsg, _ := msgs[0].(map[string]any)
		parts, ok := sysMsg["content"].([]any)
		if !ok || len(parts) != 1 {
			t.Fatalf("system content = %T %v, want 1-element content block array", sysMsg["content"], sysMsg["content"])
		}
		part, _ := parts[0].(map[string]any)
		cc, _ := part["cache_control"].(map[string]any)
		if part["type"] != "text" || part["text"] != "You are a concise architect." || cc["type"] != "ephemeral" {
			t.Fatalf("system content part = %v, want ephemeral cache_control", part)
		}
		// User message stays plain string.
		userMsg, _ := msgs[1].(map[string]any)
		if _, ok := userMsg["content"].(string); !ok {
			t.Fatalf("user content should remain plain string, got %T", userMsg["content"])
		}
	})

	t.Run("disabled_by_default_keeps_plain_string_system_prompt", func(t *testing.T) {
		ep := newFakeEndpoint(t, always("plain"))
		p := mustProvider(t, OpenAIConfig{
			Name: "anthropic", BaseURL: ep.srv.URL + "/v1", Model: "claude-sonnet-4-5", KeyOptional: true,
			Options: map[string]string{OptSystemPrompt: "Plain system.", OptStream: "0"},
		})
		if _, err := p.RunHeadless(context.Background(), "hello", provider.RunOptions{}, nil); err != nil {
			t.Fatalf("RunHeadless: %v", err)
		}
		msgs, _ := ep.chatCalls()[0].Body["messages"].([]any)
		sysMsg, _ := msgs[0].(map[string]any)
		if s, ok := sysMsg["content"].(string); !ok || s != "Plain system." {
			t.Fatalf("system content = %T %v, want plain string", sysMsg["content"], sysMsg["content"])
		}
	})

	t.Run("openrouter_claude_honors_UTA_PROMPT_CACHE_but_openai_ignores_it", func(t *testing.T) {
		t.Setenv("UTA_PROMPT_CACHE", "1")
		epOR := newFakeEndpoint(t, always("ok"))
		orProv := mustProvider(t, OpenAIConfig{
			Name: "openrouter", BaseURL: epOR.srv.URL + "/v1", Model: "anthropic/claude-sonnet-4.5", KeyOptional: true,
			Options: map[string]string{OptSystemPrompt: "System prompt.", OptStream: "0"},
		})
		if _, err := orProv.RunHeadless(context.Background(), "hi", provider.RunOptions{}, nil); err != nil {
			t.Fatalf("openrouter: %v", err)
		}
		orSys, _ := epOR.chatCalls()[0].Body["messages"].([]any)[0].(map[string]any)
		if _, ok := orSys["content"].([]any); !ok {
			t.Fatalf("expected cache_control block on openrouter claude model, got %T", orSys["content"])
		}

		epOAI := newFakeEndpoint(t, always("ok"))
		oaiProv := mustProvider(t, OpenAIConfig{
			Name: "openai", BaseURL: epOAI.srv.URL + "/v1", Model: "gpt-4.1", KeyOptional: true,
			Options: map[string]string{OptSystemPrompt: "System prompt.", OptStream: "0"},
		})
		if _, err := oaiProv.RunHeadless(context.Background(), "hi", provider.RunOptions{}, nil); err != nil {
			t.Fatalf("openai: %v", err)
		}
		oaiSys, _ := epOAI.chatCalls()[0].Body["messages"].([]any)[0].(map[string]any)
		if _, ok := oaiSys["content"].(string); !ok {
			t.Fatalf("openai gpt-4.1 must NOT receive Anthropic cache_control blocks, got %T", oaiSys["content"])
		}
	})
}

func TestOpenRouter_ZDRPayload(t *testing.T) {
	clearEnv(t, "UTA_ZDR", "UTA_OPENROUTER_ZDR", "UTA_OPENAI_ZDR", "OPENROUTER_API_KEY")

	t.Run("config_ZDR_true_sets_provider_zdr", func(t *testing.T) {
		ep := newFakeEndpoint(t, always("ok"))
		p := mustProvider(t, OpenAIConfig{
			Name: "openrouter", BaseURL: ep.srv.URL + "/v1", Model: "anthropic/claude-sonnet-4.5", KeyOptional: true,
			ZDR:     true,
			Options: map[string]string{OptStream: "0"},
		})
		if _, err := p.RunHeadless(context.Background(), "hi", provider.RunOptions{}, nil); err != nil {
			t.Fatalf("RunHeadless: %v", err)
		}
		provField, ok := ep.chatCalls()[0].Body["provider"].(map[string]any)
		if !ok || provField["zdr"] != true {
			t.Fatalf("expected provider.zdr=true, got body=%v", ep.chatCalls()[0].Body)
		}

		// Per-call UTA_ZDR=0 overrides config ZDR=true.
		if _, err := p.RunHeadless(context.Background(), "hi", provider.RunOptions{Env: []string{"UTA_ZDR=0"}}, nil); err != nil {
			t.Fatalf("RunHeadless override: %v", err)
		}
		if _, has := ep.chatCalls()[1].Body["provider"]; has {
			t.Fatalf("UTA_ZDR=0 must omit provider field, got %v", ep.chatCalls()[1].Body["provider"])
		}
	})

	t.Run("env_UTA_ZDR_1_sets_provider_zdr_on_openrouter_only", func(t *testing.T) {
		t.Setenv("UTA_ZDR", "1")
		epOR := newFakeEndpoint(t, always("ok"))
		orProv := mustProvider(t, OpenAIConfig{
			Name: "openrouter", BaseURL: epOR.srv.URL + "/v1", Model: "openai/gpt-4.1", KeyOptional: true,
			Options: map[string]string{OptStream: "0"},
		})
		if _, err := orProv.RunHeadless(context.Background(), "hi", provider.RunOptions{}, nil); err != nil {
			t.Fatalf("openrouter: %v", err)
		}
		provField, ok := epOR.chatCalls()[0].Body["provider"].(map[string]any)
		if !ok || provField["zdr"] != true {
			t.Fatalf("UTA_ZDR=1 expected provider.zdr=true, got %v", epOR.chatCalls()[0].Body)
		}

		// Non-OpenRouter provider must NEVER receive OpenRouter's provider.zdr field.
		epOAI := newFakeEndpoint(t, always("ok"))
		oaiProv := mustProvider(t, OpenAIConfig{
			Name: "openai", BaseURL: epOAI.srv.URL + "/v1", Model: "gpt-4.1", KeyOptional: true,
			ZDR:     true,
			Options: map[string]string{OptStream: "0"},
		})
		if _, err := oaiProv.RunHeadless(context.Background(), "hi", provider.RunOptions{}, nil); err != nil {
			t.Fatalf("openai: %v", err)
		}
		if _, has := epOAI.chatCalls()[0].Body["provider"]; has {
			t.Fatalf("openai must not receive OpenRouter provider field, got %v", epOAI.chatCalls()[0].Body["provider"])
		}
	})

	t.Run("preset_openrouter_respects_UTA_ZDR", func(t *testing.T) {
		clearPresetEnv(t)
		t.Setenv("OPENROUTER_API_KEY", "sk-or-test")
		t.Setenv("UTA_ZDR", "1")
		p := findProviderByName(AutoEnvProviders(), "openrouter")
		if p == nil {
			t.Fatal("expected openrouter preset")
		}
		if !p.prof().zdr {
			t.Fatal("expected openrouter preset zdr=true when UTA_ZDR=1")
		}
	})

	t.Run("message_json_roundtrip", func(t *testing.T) {
		orig := nebiusChatMessage{
			Role:         "system",
			Content:      "cached rules",
			cacheControl: &anthropicCacheControl{Type: "ephemeral"},
		}
		raw, err := json.Marshal(orig)
		if err != nil {
			t.Fatal(err)
		}
		var dec nebiusChatMessage
		if err := json.Unmarshal(raw, &dec); err != nil {
			t.Fatal(err)
		}
		if dec.Role != "system" || dec.Content != "cached rules" || dec.cacheControl == nil || dec.cacheControl.Type != "ephemeral" {
			t.Fatalf("decoded = %+v", dec)
		}
	})

	t.Run("sentinel_call_inherits_openrouter_zdr", func(t *testing.T) {
		clearEnv(t, "UTA_ZDR", "UTA_OPENROUTER_ZDR", "UTA_OPENROUTER_SENTINEL", "UTA_OPENROUTER_MCP")
		dir := t.TempDir()
		ep := newFakeEndpoint(t, func(n int, call recordedCall) (int, string) {
			if call.model() == "guard" {
				return http.StatusOK, textReply("PASS")
			}
			if n == 0 {
				return http.StatusOK, toolReply("write_file", `{"path":"a.txt","content":"hi"}`)
			}
			return http.StatusOK, textReply("done")
		})
		p := mustProvider(t, OpenAIConfig{
			Name: "openrouter", BaseURL: ep.srv.URL + "/v1", Model: "anthropic/claude-sonnet-4.5", KeyOptional: true,
			ZDR:        true,
			RoleModels: map[provider.Role]string{provider.RoleSentinel: "guard"},
			Options:    map[string]string{OptSentinel: "1", OptMCP: "0", OptStream: "0"},
		})
		if _, err := p.RunHeadless(context.Background(), "write a.txt", provider.RunOptions{
			Workdir: dir, PreApproveTools: []string{"*"},
		}, nil); err != nil {
			t.Fatalf("RunHeadless: %v", err)
		}
		calls := ep.chatCalls()
		if len(calls) < 3 {
			t.Fatalf("expected >= 3 calls (tool + sentinel + final), got %d", len(calls))
		}
		for i, c := range calls {
			provField, ok := c.Body["provider"].(map[string]any)
			if !ok || provField["zdr"] != true {
				t.Errorf("call[%d] (model=%s) missing provider.zdr=true: %v", i, c.model(), c.Body)
			}
		}
	})
}
