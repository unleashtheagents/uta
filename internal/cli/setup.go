package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/unleashtheagents/uta/internal/limits"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/provider/builtin"
)

const defaultSetupOllamaHost = "http://localhost:11434"

// Hooks overridden in unit tests to keep tests fast, offline, and hermetic.
var (
	setupLookPath  = exec.LookPath
	nebiusPingFunc = func(ctx context.Context) ([]string, error) {
		return (&builtin.Nebius{}).FetchModels(ctx)
	}
)

var setupLocalCLIs = []string{"claude", "codex", "gemini", "agy", "ollama"}

// detectInstalledCLIs checks PATH for known local agent / model CLIs.
func detectInstalledCLIs() []string {
	var found []string
	for _, bin := range setupLocalCLIs {
		if _, err := setupLookPath(bin); err == nil {
			found = append(found, bin)
		}
	}
	return found
}

// hasConfiguredAPIProvider reports whether any built-in cloud or local HTTP
// provider env var is already configured in the environment.
func hasConfiguredAPIProvider() bool {
	for _, envVar := range []string{
		"NEBIUS_API_KEY",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"OPENROUTER_API_KEY",
		"GROQ_API_KEY",
		"OLLAMA_HOST",
		"UTA_OLLAMA_MODEL",
		"LMSTUDIO_HOST",
		"UTA_LMSTUDIO_MODEL",
	} {
		if strings.TrimSpace(os.Getenv(envVar)) != "" {
			return true
		}
	}
	return false
}

// defaultWorker picks the worker for a run that did not name one: Nebius
// Token Factory when a key is configured (the Nemotron tiers give the
// coordinator planner, worker, compact and sentinel roles for the price of
// one key), otherwise the first detected agent CLI.
func defaultWorker(available []string) string {
	for _, n := range available {
		if n == "nebius" {
			return n
		}
	}
	if len(available) > 0 {
		return available[0]
	}
	return ""
}

// isInteractive reports whether both stdin and stdout are terminals.
func isInteractive(in io.Reader, out io.Writer) bool {
	fi, ok := in.(*os.File)
	if !ok || !isatty.IsTerminal(fi.Fd()) {
		return false
	}
	fo, ok := out.(*os.File)
	return ok && isatty.IsTerminal(fo.Fd())
}

// shouldOpenShell decides what a bare `uta` does: with a terminal on both
// ends it opens the shell (after first-run setup when nothing is
// configured); piped or scripted invocations get the help page.
func shouldOpenShell(interactive bool, args []string) bool {
	return interactive && len(args) == 0
}

// setupAnswers is what the wizard collected (or what --flags supplied).
type setupAnswers struct {
	Provider      string // provider name for DailyUSD cap (defaults to inferred provider / "nebius")
	OpenAIKey     string
	AnthropicKey  string
	OpenRouterKey string
	GroqKey       string
	OllamaHost    string
	OllamaModel   string
	NebiusKey     string
	TavilyKey     string
	DailyUSD      float64 // 0 keeps the current cap
}

func (a setupAnswers) limitProvider() string {
	if p := strings.ToLower(strings.TrimSpace(a.Provider)); p != "" {
		return p
	}
	switch {
	case a.NebiusKey != "":
		return "nebius"
	case a.OpenAIKey != "":
		return "openai"
	case a.AnthropicKey != "":
		return "anthropic"
	case a.OpenRouterKey != "":
		return "openrouter"
	case a.GroqKey != "":
		return "groq"
	default:
		return "nebius"
	}
}

// applySetup persists the answers: credentials/settings into credentials.env
// (0600), optional daily cap into limits.yaml, and the process env so the
// current command can use them immediately.
func applySetup(home string, a setupAnswers) error {
	credPath := paths.CredentialsFile(home)
	pairs := []struct {
		key string
		val string
	}{
		{"OPENAI_API_KEY", strings.TrimSpace(a.OpenAIKey)},
		{"ANTHROPIC_API_KEY", strings.TrimSpace(a.AnthropicKey)},
		{"OPENROUTER_API_KEY", strings.TrimSpace(a.OpenRouterKey)},
		{"GROQ_API_KEY", strings.TrimSpace(a.GroqKey)},
		{"OLLAMA_HOST", strings.TrimSpace(a.OllamaHost)},
		{"UTA_OLLAMA_MODEL", strings.TrimSpace(a.OllamaModel)},
		{"NEBIUS_API_KEY", strings.TrimSpace(a.NebiusKey)},
		{"TAVILY_API_KEY", strings.TrimSpace(a.TavilyKey)},
	}
	for _, kv := range pairs {
		if kv.val == "" {
			continue
		}
		if err := writeCredential(credPath, kv.key, kv.val, false); err != nil {
			return err
		}
		_ = os.Setenv(kv.key, kv.val)
	}
	if a.DailyUSD > 0 {
		cfg, err := limits.Load(limits.File(home))
		if err != nil {
			return err
		}
		prov := a.limitProvider()
		lim := cfg.Providers[prov]
		lim.DailyUSD = a.DailyUSD
		cfg.Providers[prov] = lim
		if err := limits.Save(limits.File(home), cfg); err != nil {
			return err
		}
	}
	return nil
}

func promptSecretWithReader(in io.Reader, br *bufio.Reader, errw io.Writer, label string) (string, error) {
	fmt.Fprint(errw, label)
	if f, ok := in.(*os.File); ok && isatty.IsTerminal(f.Fd()) {
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(errw)
		return strings.TrimSpace(string(b)), err
	}
	line, err := br.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func promptLine(in *bufio.Reader, errw io.Writer, label string) (string, error) {
	fmt.Fprint(errw, label)
	line, err := in.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

type setupAPIProviderSpec struct {
	Number string
	Name   string
	Label  string
	EnvVar string
}

var setupAPIProviders = []setupAPIProviderSpec{
	{Number: "1", Name: "openai", Label: "OpenAI", EnvVar: "OPENAI_API_KEY"},
	{Number: "2", Name: "anthropic", Label: "Anthropic", EnvVar: "ANTHROPIC_API_KEY"},
	{Number: "3", Name: "openrouter", Label: "OpenRouter", EnvVar: "OPENROUTER_API_KEY"},
	{Number: "4", Name: "groq", Label: "Groq", EnvVar: "GROQ_API_KEY"},
}

func promptDailyCap(br *bufio.Reader, errw io.Writer, home, provider string, defaultUSD float64) (float64, error) {
	cur := limits.ProviderLimit{}
	if cfg, err := limits.Load(limits.File(home)); err == nil {
		cur = cfg.Providers[provider]
	}
	def := defaultUSD
	if cur.DailyUSD > 0 {
		def = cur.DailyUSD
	}
	var label string
	if def > 0 {
		label = fmt.Sprintf("  Daily spend cap for %s in USD [%.2f]: ", provider, def)
	} else {
		label = fmt.Sprintf("  Daily spend cap for %s in USD (optional, Enter to skip): ", provider)
	}
	ans, err := promptLine(br, errw, label)
	if err != nil && err != io.EOF {
		return 0, err
	}
	if ans == "" {
		return def, nil
	}
	return limits.ParseUSD(ans)
}

// runSetupWizard detects installed agent CLIs (claude, codex, gemini, agy,
// ollama) and lets the user choose any supported provider to configure:
// OpenAI, Anthropic, OpenRouter, Groq, Local Ollama, or Nebius Token Factory.
func runSetupWizard(ctx context.Context, in io.Reader, out, errw io.Writer, home string) error {
	installedCLIs := detectInstalledCLIs()

	fmt.Fprintln(out, "uta setup — configure your AI provider (credentials saved to ~/.uta/credentials.env, chmod 600).")
	fmt.Fprintln(out)
	if len(installedCLIs) > 0 {
		fmt.Fprintf(out, "  Detected local CLIs: %s\n", strings.Join(installedCLIs, ", "))
	} else {
		fmt.Fprintln(out, "  Detected local CLIs: none (install claude / codex / gemini / agy / ollama, or configure a provider below)")
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "  Choose a provider to configure:")
	fmt.Fprintln(out, "    [1] OpenAI                (OPENAI_API_KEY)")
	fmt.Fprintln(out, "    [2] Anthropic             (ANTHROPIC_API_KEY)")
	fmt.Fprintln(out, "    [3] OpenRouter            (OPENROUTER_API_KEY)")
	fmt.Fprintln(out, "    [4] Groq                  (GROQ_API_KEY)")
	fmt.Fprintf(out, "    [5] Local Ollama          (%s, no API key required)\n", defaultSetupOllamaHost)
	fmt.Fprintln(out, "    [6] Nebius Token Factory  (NEBIUS_API_KEY + optional TAVILY_API_KEY)")
	fmt.Fprintln(out, "    [Enter] Skip")
	fmt.Fprintln(out)

	br := bufio.NewReader(in)
	choice, err := promptLine(br, errw, "  Select provider [1-6, or Enter to skip]: ")
	if err != nil && err != io.EOF {
		return err
	}
	choice = strings.ToLower(strings.TrimSpace(choice))

	if choice == "" || choice == "0" || choice == "q" || choice == "quit" || choice == "skip" {
		fmt.Fprintln(out)
		if len(installedCLIs) > 0 {
			fmt.Fprintf(out, "  Next: detected CLI(s) (%s) are ready — try `uta \"explain this repo\"` or `uta quickstart`.\n", strings.Join(installedCLIs, ", "))
		} else {
			fmt.Fprintln(out, "  Next: try `uta demo` for a zero-key tour, or run `uta setup` anytime to configure a provider.")
		}
		return nil
	}

	var a setupAnswers
	credPath := paths.CredentialsFile(home)

	switch choice {
	case "1", "openai", "2", "anthropic", "3", "openrouter", "4", "groq":
		var spec setupAPIProviderSpec
		for _, s := range setupAPIProviders {
			if choice == s.Number || choice == s.Name {
				spec = s
				break
			}
		}
		a.Provider = spec.Name
		existing := strings.TrimSpace(os.Getenv(spec.EnvVar))
		label := fmt.Sprintf("  %s API key (%s, input hidden, Enter to skip): ", spec.Label, spec.EnvVar)
		if existing != "" {
			label = fmt.Sprintf("  %s API key [keep %s] (Enter to keep): ", spec.Label, maskSecret(existing))
		}
		key, kerr := promptSecretWithReader(in, br, errw, label)
		if kerr != nil && kerr != io.EOF {
			return kerr
		}
		switch spec.Name {
		case "openai":
			a.OpenAIKey = key
		case "anthropic":
			a.AnthropicKey = key
		case "openrouter":
			a.OpenRouterKey = key
		case "groq":
			a.GroqKey = key
		}
		if key != "" || existing != "" {
			capUSD, cerr := promptDailyCap(br, errw, home, spec.Name, 0)
			if cerr != nil {
				return cerr
			}
			a.DailyUSD = capUSD
		}
		if err := applySetup(home, a); err != nil {
			return err
		}
		fmt.Fprintln(out)
		if key != "" {
			fmt.Fprintf(out, "  stored %s (%s) in %s\n", spec.EnvVar, maskSecret(key), credPath)
		}
		if a.DailyUSD > 0 {
			fmt.Fprintf(out, "  %s spend cap: $%.2f per day (uta limits set %s ... to change)\n", spec.Name, a.DailyUSD, spec.Name)
		}
		fmt.Fprintln(out)
		fmt.Fprintf(out, "  Next: run `uta \"explain this repo\"` or `uta quickstart` (worker: %s).\n", spec.Name)
		return nil

	case "5", "ollama":
		a.Provider = "ollama"
		defHost := strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
		if defHost == "" {
			defHost = defaultSetupOllamaHost
		}
		host, herr := promptLine(br, errw, fmt.Sprintf("  Ollama host URL [%s]: ", defHost))
		if herr != nil && herr != io.EOF {
			return herr
		}
		if host == "" {
			host = defHost
		}
		a.OllamaHost = host

		defModel := strings.TrimSpace(os.Getenv("UTA_OLLAMA_MODEL"))
		modelPrompt := "  Default Ollama model (optional, Enter for auto-detect / llama3.3): "
		if defModel != "" {
			modelPrompt = fmt.Sprintf("  Default Ollama model [%s]: ", defModel)
		}
		model, merr := promptLine(br, errw, modelPrompt)
		if merr != nil && merr != io.EOF {
			return merr
		}
		if model == "" {
			model = defModel
		}
		a.OllamaModel = model

		if err := applySetup(home, a); err != nil {
			return err
		}
		fmt.Fprintln(out)
		fmt.Fprintf(out, "  stored OLLAMA_HOST (%s) in %s\n", a.OllamaHost, credPath)
		if a.OllamaModel != "" {
			fmt.Fprintf(out, "  stored UTA_OLLAMA_MODEL (%s)\n", a.OllamaModel)
		}
		fmt.Fprintln(out)
		fmt.Fprintln(out, "  Next: run `uta providers` to verify Ollama, or `uta \"explain this repo\" --worker ollama`.")
		return nil

	case "6", "nebius":
		a.Provider = "nebius"
		fmt.Fprintln(out)
		fmt.Fprintln(out, "  Nebius Token Factory provides NVIDIA Nemotron tiers behind one key (https://tokenfactory.nebius.com).")
		existing := strings.TrimSpace(os.Getenv("NEBIUS_API_KEY"))
		label := "  Nebius API key (input hidden, Enter to skip): "
		if existing != "" {
			label = fmt.Sprintf("  Nebius API key [keep %s] (Enter to keep): ", maskSecret(existing))
		}
		if a.NebiusKey, err = promptSecretWithReader(in, br, errw, label); err != nil && err != io.EOF {
			return err
		}
		if a.NebiusKey != "" || existing != "" {
			capUSD, cerr := promptDailyCap(br, errw, home, "nebius", 5.0)
			if cerr != nil {
				return cerr
			}
			a.DailyUSD = capUSD
		}
		if a.TavilyKey, err = promptSecretWithReader(in, br, errw, "  Tavily API key for live web grounding (optional, Enter to skip): "); err != nil && err != io.EOF {
			return err
		}
		if err := applySetup(home, a); err != nil {
			return err
		}
		fmt.Fprintln(out)
		if a.NebiusKey != "" {
			fmt.Fprintf(out, "  stored NEBIUS_API_KEY (%s) in %s\n", maskSecret(a.NebiusKey), credPath)
		}
		if a.TavilyKey != "" {
			fmt.Fprintf(out, "  stored TAVILY_API_KEY (%s)\n", maskSecret(a.TavilyKey))
		}
		if a.DailyUSD > 0 {
			fmt.Fprintf(out, "  nebius spend cap: $%.2f per day (uta limits set nebius ... to change)\n", a.DailyUSD)
		}
		if strings.TrimSpace(os.Getenv("NEBIUS_API_KEY")) != "" {
			pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			start := time.Now()
			models, perr := nebiusPingFunc(pingCtx)
			if perr != nil {
				fmt.Fprintf(out, "  ping: FAILED (%v) — check the key with: uta nebius ping\n", perr)
			} else {
				fmt.Fprintf(out, "  ping: Nebius Token Factory OK in %d ms, %d models available\n", time.Since(start).Milliseconds(), len(models))
			}
		}
		fmt.Fprintln(out)
		if strings.TrimSpace(os.Getenv("NEBIUS_API_KEY")) != "" {
			fmt.Fprintln(out, "  Next: type a goal in the shell, or try `uta nebius demo` for a live 60-second tour.")
		} else {
			fmt.Fprintln(out, "  Next: try `uta demo` for a zero-key tour, or run `uta setup` when you have a key.")
		}
		return nil

	default:
		return fmt.Errorf("unknown provider selection %q (expected 1-6 or Enter to skip)", choice)
	}
}

// maybeFirstRunSetup runs the interactive multi-provider wizard only when zero
// providers are currently available (no agent CLI on PATH and no API provider
// configured). When Claude, Codex, Gemini, Agy, Ollama, or any API provider is
// already available, it returns (false, nil) silently without nagging.
func maybeFirstRunSetup(cmd *cobra.Command, app *App, available []string) (bool, error) {
	if len(available) > 0 || hasConfiguredAPIProvider() {
		return false, nil
	}
	if err := runSetupWizard(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), app.GlobalHome); err != nil {
		return true, err
	}
	return true, nil
}

func newSetupCmd() *cobra.Command {
	var (
		nonInteractive bool
		providerName   string
		apiKey         string
		openaiKey      string
		anthropicKey   string
		openrouterKey  string
		groqKey        string
		ollamaHost     string
		ollamaModel    string
		nebiusKey      string
		tavilyKey      string
		daily          string
	)
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "interactive multi-provider setup (OpenAI, Anthropic, OpenRouter, Groq, Ollama, Nebius)",
		Long: `Interactive multi-provider setup wizard. Detects installed local CLIs
(claude, codex, gemini, agy, ollama) and lets you configure any cloud or local
provider: OpenAI, Anthropic, OpenRouter, Groq, Local Ollama, or Nebius Token
Factory (+ optional Tavily).

Credentials are stored in ~/.uta/credentials.env (0600, outside every
repository), with optional daily USD spend caps in ~/.uta/limits.yaml. A bare
'uta' in a terminal runs this automatically only when 0 providers are detected.

Non-interactive examples:
  uta setup --non-interactive
  uta setup --openai-key "$OPENAI_API_KEY" --daily-usd 10
  uta setup --provider anthropic --api-key "$ANTHROPIC_API_KEY"
  uta setup --ollama-host http://localhost:11434 --ollama-model llama3.3
  uta setup --nebius-key "$KEY" --daily-usd 5 [--tavily-key "$TK"]`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			home, err := paths.Home()
			if err != nil {
				return err
			}

			a := setupAnswers{
				Provider:      strings.ToLower(strings.TrimSpace(providerName)),
				OpenAIKey:     strings.TrimSpace(openaiKey),
				AnthropicKey:  strings.TrimSpace(anthropicKey),
				OpenRouterKey: strings.TrimSpace(openrouterKey),
				GroqKey:       strings.TrimSpace(groqKey),
				OllamaHost:    strings.TrimSpace(ollamaHost),
				OllamaModel:   strings.TrimSpace(ollamaModel),
				NebiusKey:     strings.TrimSpace(nebiusKey),
				TavilyKey:     strings.TrimSpace(tavilyKey),
			}
			if key := strings.TrimSpace(apiKey); key != "" {
				switch a.Provider {
				case "openai":
					a.OpenAIKey = key
				case "anthropic":
					a.AnthropicKey = key
				case "openrouter":
					a.OpenRouterKey = key
				case "groq":
					a.GroqKey = key
				case "nebius":
					a.NebiusKey = key
				case "":
					return fmt.Errorf("--api-key requires --provider (openai|anthropic|openrouter|groq|nebius)")
				default:
					return fmt.Errorf("unknown --provider %q (expected openai, anthropic, openrouter, groq, ollama, or nebius)", providerName)
				}
			} else if a.Provider != "" {
				switch a.Provider {
				case "openai", "anthropic", "openrouter", "groq", "nebius":
				case "ollama":
					if a.OllamaHost == "" {
						a.OllamaHost = defaultSetupOllamaHost
					}
				default:
					return fmt.Errorf("unknown --provider %q (expected openai, anthropic, openrouter, groq, ollama, or nebius)", providerName)
				}
			}

			hasFlags := a.OpenAIKey != "" || a.AnthropicKey != "" || a.OpenRouterKey != "" ||
				a.GroqKey != "" || a.OllamaHost != "" || a.OllamaModel != "" ||
				a.NebiusKey != "" || a.TavilyKey != "" || strings.TrimSpace(daily) != ""

			if hasFlags {
				if strings.TrimSpace(daily) != "" {
					if a.DailyUSD, err = limits.ParseUSD(daily); err != nil {
						return err
					}
				}
				if err := applySetup(home, a); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "setup saved (%s, %s)\n", paths.CredentialsFile(home), limits.File(home))
				return nil
			}

			if nonInteractive {
				installedCLIs := detectInstalledCLIs()
				if len(installedCLIs) > 0 {
					fmt.Fprintf(cmd.OutOrStdout(), "detected local CLIs: %s\n", strings.Join(installedCLIs, ", "))
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "detected local CLIs: none")
				}
				fmt.Fprintln(cmd.OutOrStdout(), "pass --openai-key, --anthropic-key, --openrouter-key, --groq-key, --ollama-host, or --nebius-key to configure non-interactively.")
				return nil
			}

			return runSetupWizard(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), home)
		},
	}
	cmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, "skip interactive prompts (apply flags or print detected CLIs and exit)")
	cmd.Flags().StringVar(&providerName, "provider", "", "provider to configure non-interactively (openai|anthropic|openrouter|groq|ollama|nebius)")
	cmd.Flags().StringVar(&apiKey, "api-key", "", "API key for --provider (non-interactive)")
	cmd.Flags().StringVar(&openaiKey, "openai-key", "", "OpenAI API key (non-interactive)")
	cmd.Flags().StringVar(&anthropicKey, "anthropic-key", "", "Anthropic API key (non-interactive)")
	cmd.Flags().StringVar(&openrouterKey, "openrouter-key", "", "OpenRouter API key (non-interactive)")
	cmd.Flags().StringVar(&groqKey, "groq-key", "", "Groq API key (non-interactive)")
	cmd.Flags().StringVar(&ollamaHost, "ollama-host", "", "Local Ollama host URL, e.g. http://localhost:11434 (non-interactive)")
	cmd.Flags().StringVar(&ollamaModel, "ollama-model", "", "Default Ollama model, e.g. llama3.3 (non-interactive)")
	cmd.Flags().StringVar(&nebiusKey, "nebius-key", "", "Nebius Token Factory API key (non-interactive)")
	cmd.Flags().StringVar(&tavilyKey, "tavily-key", "", "Tavily API key (non-interactive)")
	cmd.Flags().StringVar(&daily, "daily-usd", "", "daily USD spend cap for the configured provider (non-interactive)")
	return cmd
}
