package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/provider/builtin"
	"github.com/unleashtheagents/uta/internal/provider/declarative"
)

// endpointPreset is a starting point for `uta providers add`: where a
// well-known OpenAI-compatible service listens and whether it wants a key.
// A preset only fills in a descriptor file; everything it sets can be given
// as a flag instead or edited in the file afterwards.
type endpointPreset struct {
	Name        string
	Notes       string
	BaseURL     string
	KeyOptional bool
	// CompletionTokensParam: the service takes the output cap as
	// max_completion_tokens.
	CompletionTokensParam bool
}

var endpointPresets = []endpointPreset{
	{Name: "anthropic", Notes: "Anthropic API", BaseURL: "https://api.anthropic.com/v1"},
	{Name: "groq", Notes: "Groq", BaseURL: "https://api.groq.com/openai/v1"},
	{Name: "lmstudio", Notes: "LM Studio (local models)", BaseURL: "http://localhost:1234/v1", KeyOptional: true},
	{Name: "nvidia", Notes: "NVIDIA API catalog (NIM)", BaseURL: "https://integrate.api.nvidia.com/v1"},
	{Name: "ollama", Notes: "Ollama (local models)", BaseURL: "http://localhost:11434/v1", KeyOptional: true},
	{Name: "openai", Notes: "OpenAI", BaseURL: "https://api.openai.com/v1", CompletionTokensParam: true},
	{Name: "openrouter", Notes: "OpenRouter", BaseURL: "https://openrouter.ai/api/v1"},
	{Name: "vllm", Notes: "vLLM server (self-hosted models)", BaseURL: "http://localhost:8000/v1", KeyOptional: true},
}

func findEndpointPreset(name string) (endpointPreset, bool) {
	for _, p := range endpointPresets {
		if p.Name == strings.ToLower(strings.TrimSpace(name)) {
			return p, true
		}
	}
	return endpointPreset{}, false
}

func endpointPresetNames() []string {
	out := make([]string, 0, len(endpointPresets))
	for _, p := range endpointPresets {
		out = append(out, p.Name)
	}
	sort.Strings(out)
	return out
}

// modelLister is what `uta providers models` and the model hint of
// `uta providers add` need from a provider.
type modelLister interface {
	FetchModels(ctx context.Context) ([]string, error)
}

func newProvidersAddCmd() *cobra.Command {
	var (
		baseURL, model, keyEnv, preset, plannerModel string
		noKey, force                                 bool
	)
	cmd := &cobra.Command{
		Use:   "add <name>",
		Short: "connect an OpenAI-compatible model endpoint as a provider",
		Long: `Writes a provider descriptor to ~/.uta/providers/<name>.yaml. uta then
drives the endpoint with its own agent loop: the model gets uta's file,
search, command and MCP tools, every tool call passes the permissions gate,
file changes can be undone with 'uta undo', and --isolate works.

Any service that speaks the OpenAI chat-completions API will do: a hosted
API, a gateway, or a model server on your own machine. Name a preset to
fill in the address:

  ` + strings.Join(endpointPresetNames(), ", ") + `

  uta providers add ollama --model llama3.3
  uta providers add openrouter --model <model id>
  uta providers add work-gateway --base-url https://llm.example.com/v1 --model <model id>
  uta providers add local-big --preset ollama --model deepseek-r1:70b

The API key never goes into the file. uta reads it from <NAME>_API_KEY
(--key-env picks another variable); store it with 'uta auth set <name>'.
Leave --model out to see which models the endpoint offers.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()
			out := cmd.OutOrStdout()

			name := strings.ToLower(strings.TrimSpace(args[0]))
			desc := &config.ProviderDescriptor{Name: name, Kind: config.ProviderKindOpenAI, Model: strings.TrimSpace(model)}
			desc.API.BaseURL = strings.TrimSpace(baseURL)
			desc.API.KeyEnv = strings.TrimSpace(keyEnv)
			desc.API.KeyOptional = noKey

			presetName := strings.TrimSpace(preset)
			if presetName == "" && desc.API.BaseURL == "" {
				presetName = name
			}
			if presetName != "" {
				p, ok := findEndpointPreset(presetName)
				switch {
				case ok:
					desc.Notes = p.Notes
					if desc.API.BaseURL == "" {
						desc.API.BaseURL = p.BaseURL
					}
					desc.API.KeyOptional = desc.API.KeyOptional || p.KeyOptional
					if p.CompletionTokensParam {
						desc.Options.MaxTokensParam = "max_completion_tokens"
					}
				case preset != "":
					return fmt.Errorf("unknown preset %q (known: %s)", preset, strings.Join(endpointPresetNames(), ", "))
				default:
					return fmt.Errorf("%q is not a preset (%s): give the endpoint with --base-url, e.g. --base-url http://localhost:8000/v1",
						name, strings.Join(endpointPresetNames(), ", "))
				}
			}
			if pm := strings.TrimSpace(plannerModel); pm != "" {
				desc.Roles = map[string]string{"planner": pm, "synthesis": pm, "judge": pm}
			}

			provsDir, err := paths.ProvidersDir(app.GlobalHome)
			if err != nil {
				return err
			}
			path := filepath.Join(provsDir, name+".yaml")
			_, statErr := os.Stat(path)
			exists := statErr == nil
			if exists && !force {
				return fmt.Errorf("%s already exists; edit it, or pass --force to replace it", path)
			}
			if _, taken := app.Registry.Get(name); taken && !exists && !app.AutoEnvProviders[name] {
				return fmt.Errorf("a provider named %q already exists (see 'uta providers'); pick another name", name)
			}

			if desc.Model == "" {
				return missingModelError(cmd.Context(), desc)
			}
			if err := desc.Validate(); err != nil {
				return err
			}
			if err := paths.WriteFileAtomic(path, []byte(renderOpenAIDescriptor(desc)), 0o644); err != nil {
				return err
			}
			// Read the file back the way startup will, so a descriptor that
			// does not load never stays on disk.
			loaded, err := config.LoadProviderDescriptor(path)
			if err == nil {
				_, err = declarative.Build(loaded)
			}
			if err != nil {
				_ = os.Remove(path)
				return fmt.Errorf("the generated descriptor did not load, nothing was written: %w", err)
			}

			prov, _ := builtin.NewOpenAICompatible(declarative.OpenAIConfig(loaded))
			fmt.Fprintf(out, "wrote %s\n", path)
			fmt.Fprintf(out, "  endpoint  %s\n", loaded.API.BaseURL)
			fmt.Fprintf(out, "  model     %s  (one run: %s=<model>)\n", loaded.Model, prov.ModelEnvVar())
			keyVar := prov.APIKeyEnvVar()
			switch {
			case strings.TrimSpace(os.Getenv(keyVar)) != "":
				fmt.Fprintf(out, "  key       %s is set\n", keyVar)
			case loaded.API.KeyOptional:
				fmt.Fprintf(out, "  key       none needed (%s is sent when set)\n", keyVar)
			default:
				fmt.Fprintf(out, "  key       %s is not set — store it with: uta auth set %s\n", keyVar, name)
			}
			d := prov.Detect(cmd.Context())
			if d.Available {
				fmt.Fprintf(out, "\nready: uta run -g \"<goal>\" --worker %s\n", name)
			} else {
				fmt.Fprintf(out, "\nnot ready yet: %s\n", d.Notes)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&baseURL, "base-url", "", "API root that /chat/completions is appended to, e.g. http://localhost:8000/v1")
	cmd.Flags().StringVar(&model, "model", "", "model id the provider runs by default")
	cmd.Flags().StringVar(&plannerModel, "planner-model", "", "a stronger model for planning, synthesis and judging (default: --model)")
	cmd.Flags().StringVar(&keyEnv, "key-env", "", "environment variable that holds the API key (default <NAME>_API_KEY)")
	cmd.Flags().BoolVar(&noKey, "no-key", false, "the endpoint needs no API key")
	cmd.Flags().StringVar(&preset, "preset", "", "take the address from this preset when <name> is not one itself")
	cmd.Flags().BoolVar(&force, "force", false, "replace an existing descriptor of the same name")
	return cmd
}

// missingModelError explains that --model is required and, when the
// endpoint answers, lists what it offers.
func missingModelError(ctx context.Context, desc *config.ProviderDescriptor) error {
	probe := *desc
	probe.Model = "-"
	msg := "--model is required: the model id this provider should run"
	if probe.Validate() != nil {
		return errors.New(msg)
	}
	prov, err := builtin.NewOpenAICompatible(declarative.OpenAIConfig(&probe))
	if err != nil {
		return errors.New(msg)
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ids, err := prov.FetchModels(ctx)
	if err != nil || len(ids) == 0 {
		return errors.New(msg)
	}
	sort.Strings(ids)
	const show = 30
	list := ids
	more := ""
	if len(list) > show {
		list = list[:show]
		more = fmt.Sprintf("\n  ... and %d more", len(ids)-show)
	}
	return fmt.Errorf("%s\n%s offers:\n  %s%s", msg, desc.API.BaseURL, strings.Join(list, "\n  "), more)
}

// yamlScalar renders one string as a YAML scalar, quoted when it has to be.
func yamlScalar(s string) string {
	b, err := yaml.Marshal(s)
	if err != nil {
		return fmt.Sprintf("%q", s)
	}
	return strings.TrimSpace(string(b))
}

// renderOpenAIDescriptor writes the descriptor as commented YAML: the
// values that were chosen, and the optional sections as examples to
// uncomment.
func renderOpenAIDescriptor(d *config.ProviderDescriptor) string {
	prefix := builtin.EnvPrefix(d.Name)
	keyVar := d.API.KeyEnv
	if keyVar == "" {
		keyVar = prefix + "_API_KEY"
	}
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	w("# An OpenAI-compatible model endpoint, driven by uta's own agent loop and tools.")
	w("# Written by `uta providers add`; edit freely. Reference: docs/openai-providers.md")
	w("name: %s", yamlScalar(d.Name))
	w("kind: %s", config.ProviderKindOpenAI)
	if d.Notes != "" {
		w("notes: %s", yamlScalar(d.Notes))
	}
	w("")
	w("api:")
	w("  base_url: %s", yamlScalar(d.API.BaseURL))
	if d.API.KeyEnv != "" {
		w("  key_env: %s", yamlScalar(d.API.KeyEnv))
	}
	if d.API.KeyOptional {
		w("  key_optional: true   # works without a key; %s is sent when it is set", keyVar)
	} else {
		w("  # The key is read from %s. Store it with: uta auth set %s", keyVar, d.Name)
	}
	w("  # headers:")
	w("  #   X-Title: uta")
	w("")
	w("# The model this provider runs by default. One run: %s_MODEL=<model>", prefix)
	w("model: %s", yamlScalar(d.Model))
	w("")
	if len(d.Roles) > 0 {
		w("# A different model per orchestration role. Roles left out use `model`.")
		w("roles:")
		for _, role := range config.ProviderRoles {
			if m := d.Roles[role]; m != "" {
				w("  %s: %s", role, yamlScalar(m))
			}
		}
		w("  # compact: <model>     # summarises long conversations; a small, fast model")
		w("  # sentinel: <model>    # gives the verdicts when options.sentinel is on")
	} else {
		w("# A different model per orchestration role. Roles left out use `model`.")
		w("# roles:")
		w("#   planner: <model>      # splits the goal into subtasks")
		w("#   synthesis: <model>    # merges the subtask results")
		w("#   judge: <model>")
		w("#   compact: <model>      # summarises long conversations; a small, fast model")
		w("#   sentinel: <model>     # gives the verdicts when options.sentinel is on")
	}
	w("")
	w("# Short names that work wherever a model is named.")
	w("# aliases:")
	w("#   big: <model>")
	w("")
	w("# List prices in U.S. dollars per one million tokens. With prices, runs")
	w("# report what they cost and --budget-usd is enforced.")
	w("# pricing:")
	w("#   \"<model>\": {input_usd_per_mtok: 0.50, output_usd_per_mtok: 1.50}")
	w("#   \"*\":       {input_usd_per_mtok: 0.50, output_usd_per_mtok: 1.50}   # every other model")
	w("")
	w("# Defaults of the agent loop. One run: UTA_%s_<OPTION>=<value>", prefix)
	if d.Options.MaxTokensParam != "" {
		w("options:")
		w("  max_tokens_param: %s", d.Options.MaxTokensParam)
	} else {
		w("# options:")
		w("#   max_tokens_param: max_completion_tokens   # for services that reject max_tokens")
	}
	for _, line := range []string{
		"max_tool_rounds: 12            # tool-calling rounds per turn",
		"max_tokens: 4096               # output cap per completion",
		"temperature: 0.2",
		"reasoning_effort: medium       # only for models that accept it",
		"compact_history_tokens: 40000  # summarise the conversation beyond this size; 0 = never",
		"inject_rules: true             # put AGENTS.md / CLAUDE.md / skills into the system prompt",
		"sentinel: true                 # ask roles.sentinel for PASS/FAIL before a write or a command",
		"stream: false                  # one JSON response per turn instead of a stream",
		"text_tool_calls: false         # do not run tool calls a model wrote as plain text",
	} {
		if d.Options.MaxTokensParam != "" {
			w("  # %s", line)
		} else {
			w("#   %s", line)
		}
	}
	return b.String()
}

func newProvidersRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "remove <name>",
		Aliases: []string{"rm"},
		Short:   "delete a provider descriptor from ~/.uta/providers",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			home, err := paths.Home()
			if err != nil {
				return err
			}
			provsDir, err := paths.ProvidersDir(home)
			if err != nil {
				return err
			}
			name := strings.TrimSpace(args[0])
			descs, _ := config.LoadProvidersDir(provsDir)
			for _, d := range descs {
				if !strings.EqualFold(d.Name, name) {
					continue
				}
				if err := os.Remove(d.Source); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "removed %s\n", d.Source)
				return nil
			}
			// A descriptor that no longer parses is not in the list above;
			// its file name is the only handle left.
			for _, ext := range []string{".yaml", ".yml"} {
				p := filepath.Join(provsDir, name+ext)
				if _, err := os.Stat(p); err == nil {
					if err := os.Remove(p); err != nil {
						return err
					}
					fmt.Fprintf(cmd.OutOrStdout(), "removed %s\n", p)
					return nil
				}
			}
			return fmt.Errorf("no descriptor for %q in %s (built-in providers cannot be removed; UTA_DISABLED_PROVIDERS hides them)", name, provsDir)
		},
	}
}

func newProvidersModelsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "models <name>",
		Short: "list the models a provider's endpoint offers",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()
			name := strings.TrimSpace(args[0])
			p, ok := app.Registry.Get(name)
			if !ok {
				return fmt.Errorf("unknown provider %q (see 'uta providers')", name)
			}
			lister, ok := p.(modelLister)
			if !ok {
				return fmt.Errorf("%s is an agent CLI; ask the CLI itself which models it supports (docs/model-selection.md)", name)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
			defer cancel()
			ids, err := lister.FetchModels(ctx)
			if err != nil {
				return err
			}
			sort.Strings(ids)
			return printModelList(cmd.OutOrStdout(), p, ids)
		},
	}
}

func printModelList(out io.Writer, p provider.AgentProvider, ids []string) error {
	if len(ids) == 0 {
		fmt.Fprintln(out, "the endpoint reports no models")
		return nil
	}
	for _, id := range ids {
		fmt.Fprintln(out, id)
	}
	if sel, ok := p.(provider.ModelSelector); ok {
		fmt.Fprintf(out, "\nuse one for a run: %s=<model> uta run ... --worker %s\n", sel.ModelEnvVar(), p.Name())
	}
	return nil
}
