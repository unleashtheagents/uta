package builtin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
)

func clearPresetEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"OPENROUTER_API_KEY",
		"GROQ_API_KEY",
		"OLLAMA_HOST",
		"UTA_OLLAMA_MODEL",
		"OLLAMA_MODEL",
		"OLLAMA_BASE_URL",
		"OLLAMA_API_KEY",
		"UTA_DETECT_LOCAL",
		"LMSTUDIO_HOST",
		"UTA_LMSTUDIO_MODEL",
		"LMSTUDIO_MODEL",
		"LMSTUDIO_BASE_URL",
		"LMSTUDIO_API_KEY",
	} {
		t.Setenv(k, "")
	}
}

func withDefaultOllamaHost(t *testing.T, host string) {
	t.Helper()
	orig := defaultOllamaHost
	defaultOllamaHost = host
	t.Cleanup(func() { defaultOllamaHost = orig })
}

func findProviderByName(list []*OpenAICompatible, name string) *OpenAICompatible {
	for _, p := range list {
		if p.Name() == name {
			return p
		}
	}
	return nil
}

func TestAutoEnvProviders_DefaultDoesNotProbeLocalPort(t *testing.T) {
	clearPresetEnv(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"models":[{"name":"qwen2.5-coder:14b"}]}`))
	}))
	defer srv.Close()
	withDefaultOllamaHost(t, srv.URL)

	got := AutoEnvProviders()
	if len(got) != 0 {
		t.Fatalf("expected 0 providers when env vars and UTA_DETECT_LOCAL are unset, got %d", len(got))
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 local probe requests when UTA_DETECT_LOCAL is unset, got %d", hits.Load())
	}
}

func TestAutoEnvProviders_CloudPresets(t *testing.T) {
	clearPresetEnv(t)
	t.Setenv("OPENAI_API_KEY", "sk-openai")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant")
	t.Setenv("OPENROUTER_API_KEY", "sk-or")
	t.Setenv("GROQ_API_KEY", "gsk-groq")

	got := AutoEnvProviders()
	if len(got) != 4 {
		t.Fatalf("expected 4 cloud providers, got %d", len(got))
	}
	for _, want := range []struct {
		name    string
		baseURL string
		model   string
	}{
		{"openai", "https://api.openai.com/v1", "gpt-4.1"},
		{"anthropic", "https://api.anthropic.com/v1", "claude-sonnet-4-5"},
		{"openrouter", "https://openrouter.ai/api/v1", "anthropic/claude-sonnet-4.5"},
		{"groq", "https://api.groq.com/openai/v1", "llama-3.3-70b-versatile"},
	} {
		p := findProviderByName(got, want.name)
		if p == nil {
			t.Fatalf("missing cloud provider %q", want.name)
		}
		_, baseURL, model := p.resolveConfig(nil)
		if baseURL != want.baseURL || model != want.model {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", want.name, baseURL, model, want.baseURL, want.model)
		}
	}
}

func TestAutoEnvProviders_OllamaExplicitModelAndHostNormalization(t *testing.T) {
	t.Run("UTA_OLLAMA_MODEL_defaults_to_127_0_0_1_11434_v1", func(t *testing.T) {
		clearPresetEnv(t)
		t.Setenv("UTA_OLLAMA_MODEL", "qwen2.5-coder:14b")

		p := findProviderByName(AutoEnvProviders(), "ollama")
		if p == nil {
			t.Fatal("expected ollama provider to be registered")
		}
		apiKey, baseURL, model := p.resolveConfig(nil)
		if apiKey != "" {
			t.Errorf("expected empty apiKey, got %q", apiKey)
		}
		if baseURL != "http://127.0.0.1:11434/v1" {
			t.Errorf("baseURL = %q, want http://127.0.0.1:11434/v1", baseURL)
		}
		if model != "qwen2.5-coder:14b" {
			t.Errorf("model = %q, want qwen2.5-coder:14b", model)
		}
		if !p.prof().keyOptional {
			t.Error("expected ollama KeyOptional=true")
		}
		if usd, ok := p.prof().estimateUSD(nil, model, 50_000, 10_000); !ok || usd != 0 {
			t.Errorf("expected $0.00 local pricing, got (%v, %v)", usd, ok)
		}
	})

	for _, tc := range []struct {
		rawHost string
		wantURL string
	}{
		{"127.0.0.1:11434", "http://127.0.0.1:11434/v1"},
		{"0.0.0.0:11434", "http://127.0.0.1:11434/v1"},
		{"localhost", "http://localhost:11434/v1"},
		{"http://gpu-box.lan:11434/", "http://gpu-box.lan:11434/v1"},
		{"http://gpu-box.lan:11434/v1", "http://gpu-box.lan:11434/v1"},
		{"https://ollama.example.com/proxy/v1/", "https://ollama.example.com/proxy/v1"},
	} {
		t.Run("OLLAMA_HOST_"+tc.rawHost, func(t *testing.T) {
			clearPresetEnv(t)
			t.Setenv("OLLAMA_HOST", tc.rawHost)
			t.Setenv("UTA_DETECT_LOCAL", "0")

			p := findProviderByName(AutoEnvProviders(), "ollama")
			if p == nil {
				t.Fatalf("OLLAMA_HOST=%q did not register ollama", tc.rawHost)
			}
			_, baseURL, model := p.resolveConfig(nil)
			if baseURL != tc.wantURL {
				t.Errorf("OLLAMA_HOST=%q -> baseURL=%q, want %q", tc.rawHost, baseURL, tc.wantURL)
			}
			if model != defaultOllamaModel {
				t.Errorf("fallback model = %q, want %q", model, defaultOllamaModel)
			}
		})
	}
}

func TestAutoEnvProviders_OllamaDetectLocalAutoDiscovery(t *testing.T) {
	clearPresetEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"name":"deepseek-r1:32b","modified_at":"2026-10-01T00:00:00Z"},{"name":"qwen2.5-coder:7b"}]}`))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-r1:32b"}]}`))
		case "/v1/chat/completions":
			if gotAuth := r.Header.Get("Authorization"); gotAuth != "" {
				t.Errorf("unexpected Authorization header on keyless local call: %q", gotAuth)
			}
			var req nebiusChatRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Model != "deepseek-r1:32b" {
				t.Errorf("chat request model = %q, want deepseek-r1:32b", req.Model)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-local","model":"deepseek-r1:32b","choices":[{"index":0,"message":{"role":"assistant","content":"local ollama ready"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":4}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	withDefaultOllamaHost(t, srv.URL)
	t.Setenv("UTA_DETECT_LOCAL", "1")

	p := findProviderByName(AutoEnvProviders(), "ollama")
	if p == nil {
		t.Fatal("expected UTA_DETECT_LOCAL=1 to auto-discover running Ollama server")
	}
	_, baseURL, model := p.resolveConfig(nil)
	if baseURL != srv.URL+"/v1" {
		t.Fatalf("baseURL = %q, want %q", baseURL, srv.URL+"/v1")
	}
	if model != "deepseek-r1:32b" {
		t.Fatalf("auto-discovered model = %q, want first installed model deepseek-r1:32b", model)
	}

	det := p.Detect(context.Background())
	if !det.Available || det.Version != "deepseek-r1:32b" {
		t.Fatalf("Detect() = %+v, want Available=true Version=deepseek-r1:32b", det)
	}

	res, err := p.RunHeadless(context.Background(), "ping", provider.RunOptions{Env: []string{"UTA_OLLAMA_AGENTIC=0"}}, nil)
	if err != nil {
		t.Fatalf("RunHeadless error: %v", err)
	}
	if strings.TrimSpace(res.FinalText) != "local ollama ready" {
		t.Fatalf("FinalText = %q, want 'local ollama ready'", res.FinalText)
	}
}

func TestAutoEnvProviders_OllamaDetectLocalEmptyAndTimeout(t *testing.T) {
	t.Run("empty_models_list_skips_registration", func(t *testing.T) {
		clearPresetEnv(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[]}`))
		}))
		defer srv.Close()

		withDefaultOllamaHost(t, srv.URL)
		t.Setenv("UTA_DETECT_LOCAL", "1")

		if p := findProviderByName(AutoEnvProviders(), "ollama"); p != nil {
			t.Fatalf("expected nil ollama when /api/tags reports 0 installed models, got %+v", p)
		}
	})

	t.Run("slow_port_times_out_within_120ms_budget", func(t *testing.T) {
		clearPresetEnv(t)
		done := make(chan struct{})
		defer close(done)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(400 * time.Millisecond):
			case <-r.Context().Done():
			case <-done:
			}
		}))
		defer srv.Close()

		withDefaultOllamaHost(t, srv.URL)
		t.Setenv("UTA_DETECT_LOCAL", "1")

		start := time.Now()
		p := findProviderByName(AutoEnvProviders(), "ollama")
		elapsed := time.Since(start)
		if p != nil {
			t.Fatalf("expected nil ollama on timed-out /api/tags probe, got %+v", p)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("probe took %v; expected fast ~120ms timeout", elapsed)
		}
	})
}

func TestAutoEnvProviders_LMStudio(t *testing.T) {
	t.Run("UTA_LMSTUDIO_MODEL_defaults_to_127_0_0_1_1234_v1", func(t *testing.T) {
		clearPresetEnv(t)
		t.Setenv("UTA_LMSTUDIO_MODEL", "qwen2.5-coder-32b-instruct")

		p := findProviderByName(AutoEnvProviders(), "lmstudio")
		if p == nil {
			t.Fatal("expected lmstudio provider to be registered")
		}
		apiKey, baseURL, model := p.resolveConfig(nil)
		if apiKey != "" {
			t.Errorf("expected empty apiKey, got %q", apiKey)
		}
		if baseURL != "http://127.0.0.1:1234/v1" {
			t.Errorf("baseURL = %q, want http://127.0.0.1:1234/v1", baseURL)
		}
		if model != "qwen2.5-coder-32b-instruct" {
			t.Errorf("model = %q, want qwen2.5-coder-32b-instruct", model)
		}
		if !p.prof().keyOptional {
			t.Error("expected lmstudio KeyOptional=true")
		}
	})

	t.Run("LMSTUDIO_HOST_normalizes_and_uses_default_model", func(t *testing.T) {
		clearPresetEnv(t)
		t.Setenv("LMSTUDIO_HOST", "0.0.0.0:1234")

		p := findProviderByName(AutoEnvProviders(), "lmstudio")
		if p == nil {
			t.Fatal("expected lmstudio provider to be registered")
		}
		_, baseURL, model := p.resolveConfig(nil)
		if baseURL != "http://127.0.0.1:1234/v1" {
			t.Errorf("baseURL = %q, want http://127.0.0.1:1234/v1", baseURL)
		}
		if model != defaultLMStudioModel {
			t.Errorf("model = %q, want %q", model, defaultLMStudioModel)
		}
	})
}
