package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/limits"
	"github.com/unleashtheagents/uta/internal/paths"
)

func TestDefaultWorkerPrefersNebius(t *testing.T) {
	if got := defaultWorker([]string{"agy", "claude", "nebius"}); got != "nebius" {
		t.Errorf("got %q", got)
	}
	if got := defaultWorker([]string{"agy", "claude"}); got != "agy" {
		t.Errorf("got %q", got)
	}
	if got := defaultWorker(nil); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestShouldOpenShell(t *testing.T) {
	if !shouldOpenShell(true, nil) {
		t.Error("interactive bare uta should open the shell")
	}
	if shouldOpenShell(false, nil) {
		t.Error("piped bare uta should print help")
	}
	if shouldOpenShell(true, []string{"x"}) {
		t.Error("args mean a command, not the shell")
	}
}

func TestApplySetupWritesKeysAndCap(t *testing.T) {
	home := t.TempDir()
	t.Setenv("NEBIUS_API_KEY", "")
	t.Setenv("TAVILY_API_KEY", "")
	if err := applySetup(home, setupAnswers{NebiusKey: "v1.nebius.test1234567890", TavilyKey: "tvly-test", DailyUSD: 7.5}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(paths.CredentialsFile(home))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `NEBIUS_API_KEY="v1.nebius.test1234567890"`) || !strings.Contains(string(data), `TAVILY_API_KEY="tvly-test"`) {
		t.Errorf("credentials:\n%s", data)
	}
	if os.Getenv("NEBIUS_API_KEY") != "v1.nebius.test1234567890" {
		t.Error("key must be live in the current process")
	}
	cfg, err := limits.Load(limits.File(home))
	if err != nil || cfg.Providers["nebius"].DailyUSD != 7.5 {
		t.Errorf("limits = %+v err=%v", cfg, err)
	}
	// Skipping everything leaves files untouched.
	home2 := t.TempDir()
	if err := applySetup(home2, setupAnswers{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.CredentialsFile(home2)); !os.IsNotExist(err) {
		t.Error("empty answers must not create a credentials file")
	}
}

func TestSetupCommandNonInteractive(t *testing.T) {
	home := t.TempDir()
	t.Setenv("UTA_HOME", home)
	t.Setenv("NEBIUS_API_KEY", "")
	cmd := newSetupCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--nebius-key", "v1.nebius.abcdefghijk", "--daily-usd", "$3"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	cfg, _ := limits.Load(limits.File(home))
	if cfg.Providers["nebius"].DailyUSD != 3 {
		t.Errorf("cap = %+v", cfg.Providers["nebius"])
	}
	if !strings.Contains(out.String(), "setup saved") {
		t.Errorf("out = %s", out.String())
	}
}

func clearSetupProviderEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"NEBIUS_API_KEY",
		"TAVILY_API_KEY",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"OPENROUTER_API_KEY",
		"GROQ_API_KEY",
		"OLLAMA_HOST",
		"UTA_OLLAMA_MODEL",
		"LMSTUDIO_HOST",
		"UTA_LMSTUDIO_MODEL",
	} {
		t.Setenv(k, "")
	}
}

func stubSetupLookPath(t *testing.T, present ...string) {
	t.Helper()
	orig := setupLookPath
	t.Cleanup(func() { setupLookPath = orig })
	set := map[string]bool{}
	for _, p := range present {
		set[p] = true
	}
	setupLookPath = func(file string) (string, error) {
		if set[file] {
			return "/usr/local/bin/" + file, nil
		}
		return "", errors.New("not found")
	}
}

func TestSetupWizard_MultiProviderChoicesAndCLIDetection(t *testing.T) {
	stubSetupLookPath(t, "claude", "ollama")

	cases := []struct {
		name       string
		input      string
		wantEnvKey string
		wantEnvVal string
		wantCapPrv string
		wantCapUSD float64
		wantOut    []string
	}{
		{
			name:       "1 OpenAI",
			input:      "1\nsk-openai-test123456\n12.5\n",
			wantEnvKey: "OPENAI_API_KEY",
			wantEnvVal: "sk-openai-test123456",
			wantCapPrv: "openai",
			wantCapUSD: 12.5,
			wantOut:    []string{"Detected local CLIs: claude, ollama", "[1] OpenAI", "stored OPENAI_API_KEY"},
		},
		{
			name:       "2 Anthropic",
			input:      "2\nsk-ant-test123456\n\n",
			wantEnvKey: "ANTHROPIC_API_KEY",
			wantEnvVal: "sk-ant-test123456",
			wantOut:    []string{"[2] Anthropic", "stored ANTHROPIC_API_KEY"},
		},
		{
			name:       "3 OpenRouter",
			input:      "3\nsk-or-test123456\n5\n",
			wantEnvKey: "OPENROUTER_API_KEY",
			wantEnvVal: "sk-or-test123456",
			wantCapPrv: "openrouter",
			wantCapUSD: 5,
			wantOut:    []string{"[3] OpenRouter", "stored OPENROUTER_API_KEY"},
		},
		{
			name:       "4 Groq",
			input:      "4\ngsk-test123456\n\n",
			wantEnvKey: "GROQ_API_KEY",
			wantEnvVal: "gsk-test123456",
			wantOut:    []string{"[4] Groq", "stored GROQ_API_KEY"},
		},
		{
			name:       "5 Local Ollama",
			input:      "5\n\nqwen2.5-coder:14b\n",
			wantEnvKey: "OLLAMA_HOST",
			wantEnvVal: "http://localhost:11434",
			wantOut:    []string{"[5] Local Ollama", "stored OLLAMA_HOST (http://localhost:11434)", "stored UTA_OLLAMA_MODEL (qwen2.5-coder:14b)"},
		},
		{
			name:       "6 Nebius with optional Tavily",
			input:      "6\nv1.nebius.test123456\n8\ntvly-test123456\n",
			wantEnvKey: "NEBIUS_API_KEY",
			wantEnvVal: "v1.nebius.test123456",
			wantCapPrv: "nebius",
			wantCapUSD: 8,
			wantOut:    []string{"[6] Nebius Token Factory", "stored NEBIUS_API_KEY", "stored TAVILY_API_KEY", "Nebius Token Factory OK"},
		},
	}

	origPing := nebiusPingFunc
	t.Cleanup(func() { nebiusPingFunc = origPing })
	nebiusPingFunc = func(context.Context) ([]string, error) {
		return []string{"nemotron-super", "nemotron-ultra"}, nil
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearSetupProviderEnv(t)
			home := t.TempDir()
			var out, errBuf bytes.Buffer
			if err := runSetupWizard(context.Background(), strings.NewReader(tc.input), &out, &errBuf, home); err != nil {
				t.Fatalf("runSetupWizard: %v", err)
			}
			if got := os.Getenv(tc.wantEnvKey); got != tc.wantEnvVal {
				t.Errorf("%s = %q, want %q", tc.wantEnvKey, got, tc.wantEnvVal)
			}
			credBytes, err := os.ReadFile(paths.CredentialsFile(home))
			if err != nil {
				t.Fatalf("read credentials.env: %v", err)
			}
			if !strings.Contains(string(credBytes), tc.wantEnvKey+"=") {
				t.Errorf("credentials.env missing %s:\n%s", tc.wantEnvKey, credBytes)
			}
			if tc.wantCapPrv != "" {
				cfg, lerr := limits.Load(limits.File(home))
				if lerr != nil || cfg.Providers[tc.wantCapPrv].DailyUSD != tc.wantCapUSD {
					t.Errorf("limits[%s] = %+v (err=%v), want %.2f", tc.wantCapPrv, cfg.Providers[tc.wantCapPrv], lerr, tc.wantCapUSD)
				}
			}
			for _, sub := range tc.wantOut {
				if !strings.Contains(out.String(), sub) {
					t.Errorf("wizard output missing %q:\n%s", sub, out.String())
				}
			}
		})
	}
}

func TestSetupCommand_NonInteractiveMultiProviderAndFlagless(t *testing.T) {
	stubSetupLookPath(t, "codex", "gemini")
	clearSetupProviderEnv(t)

	// 1. --non-interactive with no keys prints detected CLIs and exits 0 without reading stdin.
	home := t.TempDir()
	t.Setenv("UTA_HOME", home)
	cmd := newSetupCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--non-interactive"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("uta setup --non-interactive: %v", err)
	}
	if !strings.Contains(out.String(), "detected local CLIs: codex, gemini") {
		t.Errorf("unexpected --non-interactive output:\n%s", out.String())
	}

	// 2. --provider + --api-key + --daily-usd stores OpenAI key and cap.
	cmd2 := newSetupCmd()
	var out2 bytes.Buffer
	cmd2.SetOut(&out2)
	cmd2.SetArgs([]string{"--non-interactive", "--provider", "openai", "--api-key", "sk-openai-flag-test", "--daily-usd", "9"})
	if err := cmd2.Execute(); err != nil {
		t.Fatalf("uta setup --provider openai: %v", err)
	}
	if got := os.Getenv("OPENAI_API_KEY"); got != "sk-openai-flag-test" {
		t.Errorf("OPENAI_API_KEY = %q, want sk-openai-flag-test", got)
	}
	cfg, _ := limits.Load(limits.File(home))
	if cfg.Providers["openai"].DailyUSD != 9 {
		t.Errorf("openai cap = %+v, want 9", cfg.Providers["openai"])
	}

	// 3. --ollama-host + --ollama-model stores local Ollama configuration.
	cmd3 := newSetupCmd()
	var out3 bytes.Buffer
	cmd3.SetOut(&out3)
	cmd3.SetArgs([]string{"--non-interactive", "--ollama-host", "http://localhost:11434", "--ollama-model", "llama3.3"})
	if err := cmd3.Execute(); err != nil {
		t.Fatalf("uta setup --ollama-host: %v", err)
	}
	if got := os.Getenv("OLLAMA_HOST"); got != "http://localhost:11434" {
		t.Errorf("OLLAMA_HOST = %q, want http://localhost:11434", got)
	}
	if got := os.Getenv("UTA_OLLAMA_MODEL"); got != "llama3.3" {
		t.Errorf("UTA_OLLAMA_MODEL = %q, want llama3.3", got)
	}
}

func TestMaybeFirstRunSetup_NoNebiusPromoWhenCLIAvailable(t *testing.T) {
	clearSetupProviderEnv(t)
	home := t.TempDir()

	cmd := &cobra.Command{Use: "uta"}
	var out, errBuf bytes.Buffer
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetContext(context.Background())

	app := &App{GlobalHome: home}
	ran, err := maybeFirstRunSetup(cmd, app, []string{"claude", "codex"})
	if err != nil {
		t.Fatalf("maybeFirstRunSetup: %v", err)
	}
	if ran {
		t.Errorf("expected ran=false when claude/codex are already available")
	}
	if out.Len() != 0 || errBuf.Len() != 0 {
		t.Errorf("expected zero nag output when providers already installed, got stdout=%q stderr=%q", out.String(), errBuf.String())
	}
}
