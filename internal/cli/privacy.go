package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/privacy"
	"github.com/unleashtheagents/uta/internal/redact"
)

const defaultPrivacyTestSample = "Contact Alice Rivera at alice.rivera@acme.internal (555-234-5678) regarding staging host 10.24.8.15."

// privacyLookupModelFn is overridable in unit tests.
var privacyLookupModelFn = privacy.LookupModel

// newPrivacyCmd builds the `uta privacy` command tree for managing the Local
// Privacy Shield, SHA-256-pinned Hugging Face GGUF models, local Ollama /
// llama-server runtimes, and offline dry-run anonymization checks.
//
// Accepts zero arguments (for root.go registration) or an optional *App
// (for explicit injection in callers and tests).
func newPrivacyCmd(apps ...*App) *cobra.Command {
	var injected *App
	if len(apps) > 0 {
		injected = apps[0]
	}

	resolvePaths := func() (utaHome, repoDir string, err error) {
		if injected != nil {
			home := strings.TrimSpace(injected.GlobalHome)
			if home == "" {
				home = strings.TrimSpace(injected.StateDir)
			}
			if home == "" {
				home, err = paths.Home()
				if err != nil {
					return "", "", err
				}
			}
			return home, injected.WorkspaceRoot(), nil
		}
		home, err := paths.Home()
		if err != nil {
			return "", "", fmt.Errorf("resolve global home: %w", err)
		}
		if os.Getenv("UTA_HOME") == "" {
			cwd, _ := os.Getwd()
			if root, ok := paths.FindProjectRoot(cwd); ok {
				repoDir = root
			} else if gitRoot, ok := findGitRoot(cwd); ok {
				repoDir = gitRoot
			}
		}
		return home, repoDir, nil
	}

	cmd := &cobra.Command{
		Use:          "privacy",
		Short:        "configure the local privacy shield, Hugging Face GGUF models, and dry-run masking",
		SilenceUsage: true,
		Long: `Manage uta's Local Privacy Shield (reversible local anonymizer).

Downloads commit-pinned, SHA-256-verified Apache-2.0 / MIT GGUF models from
Hugging Face Hub into ~/.uta/models/, optionally registers them with local
Ollama or llama-server, inspects active .uta/privacy.yaml configuration, and
runs zero-cloud dry-run anonymize -> restore verification.`,
		Example: `  # Inspect curated Hugging Face models and local verification status
  uta privacy models

  # Download, SHA-256-verify, and configure the default local SLM preset
  uta privacy setup --model osmosis-0.6b --yes

  # Check active .uta/privacy.yaml config and Ollama / llama-server status
  uta privacy status --json

  # Run an offline dry-run anonymize -> restore check (zero cloud calls)
  uta privacy test --text "Email alice@acme.internal from 10.0.1.5" --mode deterministic`,
	}

	cmd.AddCommand(
		newPrivacySetupCmd(resolvePaths),
		newPrivacyModelsCmd(resolvePaths),
		newPrivacyStatusCmd(resolvePaths),
		newPrivacyTestCmd(resolvePaths),
	)
	return cmd
}

type privacyPathResolver func() (utaHome, repoDir string, err error)

// privacySetupOutput is the structured output for `uta privacy setup --json`.
type privacySetupOutput struct {
	ModelID          string   `json:"model_id"`
	ModelName        string   `json:"model_name,omitempty"`
	RepoID           string   `json:"repo_id"`
	Revision         string   `json:"revision"`
	Filename         string   `json:"filename"`
	License          string   `json:"license,omitempty"`
	LocalPath        string   `json:"local_path"`
	SHA256           string   `json:"sha256"`
	SizeBytes        int64    `json:"size_bytes"`
	BytesDownloaded  int64    `json:"bytes_downloaded"`
	FromCache        bool     `json:"from_cache"`
	Resumed          bool     `json:"resumed"`
	Runtime          string   `json:"runtime"`
	Mode             string   `json:"mode"`
	OllamaRegistered bool     `json:"ollama_registered"`
	OllamaModel      string   `json:"ollama_model,omitempty"`
	LlamaServerPath  string   `json:"llama_server_path,omitempty"`
	ConfigPath       string   `json:"config_path"`
	ConfigWritten    bool     `json:"config_written"`
	Warnings         []string `json:"warnings,omitempty"`
}

func newPrivacySetupCmd(resolvePaths privacyPathResolver) *cobra.Command {
	var (
		modelID   string
		runtimeCh string
		yes       bool
		offline   bool
		hfURL     string
		ollamaURL string
		asJSON    bool
	)

	cmd := &cobra.Command{
		Use:          "setup",
		Short:        "download a SHA-256-verified Hugging Face GGUF model and configure ~/.uta/privacy.yaml",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			utaHome, _, err := resolvePaths()
			if err != nil {
				return err
			}

			runtimeChoice := strings.ToLower(strings.TrimSpace(runtimeCh))
			if runtimeChoice == "" {
				runtimeChoice = privacy.RuntimeAuto
			}
			switch runtimeChoice {
			case privacy.RuntimeAuto, privacy.RuntimeOllama, privacy.RuntimeLlamaServer:
			default:
				return fmt.Errorf("invalid --runtime %q: expected auto, ollama, or llama-server", runtimeCh)
			}

			spec, baseURL, err := resolvePrivacySetupSpec(modelID, hfURL)
			if err != nil {
				return err
			}

			cachePath := privacy.ModelCachePath(utaHome, spec)
			cfgPath := filepath.Join(utaHome, "privacy.yaml")
			out := cmd.OutOrStdout()
			infoOut := out
			if asJSON {
				infoOut = cmd.ErrOrStderr()
			}

			if !asJSON {
				sizeLabel := "determined during probe"
				if spec.SizeBytes > 0 {
					sizeLabel = fmt.Sprintf("%s (%d bytes)", privacy.FormatModelSize(spec.SizeBytes), spec.SizeBytes)
				}
				shaLabel := "verified from HF X-Linked-Etag"
				if spec.SHA256 != "" {
					shaLabel = spec.SHA256
				}
				licLabel := spec.License
				if licLabel == "" {
					licLabel = "custom"
				}
				fmt.Fprintf(infoOut, "Local Privacy Shield Model Setup\n")
				fmt.Fprintf(infoOut, "  model:      %s\n", spec.ID)
				fmt.Fprintf(infoOut, "  repo:       %s\n", spec.RepoID)
				fmt.Fprintf(infoOut, "  commit:     %s\n", spec.Revision)
				fmt.Fprintf(infoOut, "  file:       %s\n", spec.Filename)
				fmt.Fprintf(infoOut, "  license:    %s\n", licLabel)
				fmt.Fprintf(infoOut, "  size:       %s\n", sizeLabel)
				fmt.Fprintf(infoOut, "  sha256:     %s\n", shaLabel)
				fmt.Fprintf(infoOut, "  cache path: %s\n", cachePath)
				fmt.Fprintf(infoOut, "  config:     %s\n", cfgPath)
			}

			if !yes {
				if asJSON {
					return errors.New("non-interactive --json setup requires --yes to confirm model download and writing privacy.yaml")
				}
				fmt.Fprintf(infoOut, "\nProceed with SHA-256-verified download and write %s? [y/N]: ", cfgPath)
				reader := bufio.NewReader(cmd.InOrStdin())
				line, rerr := reader.ReadString('\n')
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					return fmt.Errorf("read confirmation: %w", rerr)
				}
				ans := strings.ToLower(strings.TrimSpace(line))
				if ans != "y" && ans != "yes" {
					fmt.Fprintln(infoOut, "cancelled (no files downloaded or modified)")
					return nil
				}
			}

			dl := privacy.NewHFDownloader()
			if baseURL != "" {
				dl.BaseURL = baseURL
			}
			if offline {
				dl.Offline = true
			}

			var lastStage string
			dlRes, err := dl.Download(cmd.Context(), spec, utaHome, func(p privacy.DownloadProgress) {
				if asJSON || p.Stage == "" || p.Stage == lastStage {
					return
				}
				lastStage = p.Stage
				switch p.Stage {
				case "probing":
					fmt.Fprintln(infoOut, "  [1/3] probing Hugging Face Hub commit & LFS SHA-256...")
				case "downloading":
					if p.Resumed {
						fmt.Fprintln(infoOut, "  [2/3] resuming partial download...")
					} else {
						fmt.Fprintln(infoOut, "  [2/3] downloading GGUF weights...")
					}
				case "verifying":
					fmt.Fprintln(infoOut, "  [3/3] verifying streaming SHA-256 checksum...")
				case "cached":
					fmt.Fprintln(infoOut, "  [ok] verified local cache hit (zero bytes downloaded)")
				}
			})
			if err != nil {
				return err
			}

			var (
				ollamaRegistered bool
				ollamaModel      string
				llamaPath        string
				warnings         []string
				effectiveRuntime = runtimeChoice
				effectiveMode    = privacy.ModeHybrid
				endpoint         string
			)

			resolvedOllamaURL := privacy.ResolveOllamaBaseURL(ollamaURL)
			if runtimeChoice == privacy.RuntimeAuto || runtimeChoice == privacy.RuntimeOllama {
				if ok, _ := privacy.ProbeOllama(cmd.Context(), resolvedOllamaURL); ok {
					tag := privacy.OllamaModelTag(spec)
					if ierr := privacy.ImportGGUFToOllama(cmd.Context(), resolvedOllamaURL, tag, dlRes.LocalPath, dlRes.SHA256, spec.DisableThinking); ierr != nil {
						warnings = append(warnings, fmt.Sprintf("ollama import failed: %v", ierr))
					} else {
						ollamaRegistered = true
						ollamaModel = tag
						effectiveRuntime = privacy.RuntimeOllama
						endpoint = resolvedOllamaURL + "/v1"
						_ = privacy.UpdateManifestOllamaModel(utaHome, spec.ID, tag)
					}
				} else if runtimeChoice == privacy.RuntimeOllama {
					warnings = append(warnings, fmt.Sprintf("ollama not reachable at %s; verified GGUF saved locally at %s", resolvedOllamaURL, dlRes.LocalPath))
				}
			}

			if !ollamaRegistered && (runtimeChoice == privacy.RuntimeAuto || runtimeChoice == privacy.RuntimeLlamaServer) {
				if p, found := privacy.FindLlamaServer(utaHome); found {
					llamaPath = p
					effectiveRuntime = privacy.RuntimeLlamaServer
				} else if runtimeChoice == privacy.RuntimeLlamaServer {
					warnings = append(warnings, "llama-server binary not found in ~/.uta/bin or PATH; verified GGUF saved locally")
				}
			}

			if !ollamaRegistered && llamaPath == "" {
				effectiveMode = privacy.ModeDeterministic
				if len(warnings) == 0 {
					warnings = append(warnings, "neither Ollama nor llama-server is currently available; configured deterministic mode until a local runtime is started")
				}
			}

			// Preserve existing custom_terms / categories when updating ~/.uta/privacy.yaml.
			cfg, _, loadErr := privacy.LoadConfig("", utaHome)
			if loadErr != nil {
				cfg = privacy.DefaultConfig()
			}
			cfg.Mode = effectiveMode
			cfg.ModelPreset = spec.ID
			cfg.Runtime = effectiveRuntime
			if endpoint != "" {
				cfg.Endpoint = endpoint
			}
			if err := privacy.SaveConfig(cfgPath, cfg); err != nil {
				return fmt.Errorf("write %s: %w", cfgPath, err)
			}

			result := privacySetupOutput{
				ModelID:          spec.ID,
				ModelName:        spec.Name,
				RepoID:           dlRes.RepoID,
				Revision:         dlRes.Revision,
				Filename:         dlRes.Filename,
				License:          spec.License,
				LocalPath:        dlRes.LocalPath,
				SHA256:           dlRes.SHA256,
				SizeBytes:        dlRes.SizeBytes,
				BytesDownloaded:  dlRes.BytesDownloaded,
				FromCache:        dlRes.FromCache,
				Resumed:          dlRes.Resumed,
				Runtime:          effectiveRuntime,
				Mode:             string(effectiveMode),
				OllamaRegistered: ollamaRegistered,
				OllamaModel:      ollamaModel,
				LlamaServerPath:  llamaPath,
				ConfigPath:       cfgPath,
				ConfigWritten:    true,
				Warnings:         warnings,
			}

			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(result)
			}

			fmt.Fprintf(out, "\nverified:   %s\n", result.LocalPath)
			fmt.Fprintf(out, "sha256:     %s\n", result.SHA256)
			if result.OllamaRegistered {
				fmt.Fprintf(out, "ollama:     registered as %s (%s)\n", result.OllamaModel, resolvedOllamaURL)
			} else if result.LlamaServerPath != "" {
				fmt.Fprintf(out, "runtime:    llama-server (%s)\n", result.LlamaServerPath)
			}
			fmt.Fprintf(out, "config:     wrote %s (mode=%s, runtime=%s, model=%s)\n",
				result.ConfigPath, result.Mode, result.Runtime, result.ModelID)
			for _, w := range result.Warnings {
				fmt.Fprintf(out, "warning:    %s\n", w)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&modelID, "model", privacy.DefaultModel().ID, "curated model preset ID (osmosis-0.6b, qwen3-0.6b, nuextract-tiny, qwen3-1.7b)")
	cmd.Flags().StringVar(&runtimeCh, "runtime", privacy.RuntimeAuto, "local SLM runtime preference: auto|ollama|llama-server")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip confirmation prompt and write ~/.uta/privacy.yaml")
	cmd.Flags().BoolVar(&offline, "offline", false, "block network downloads; succeed only if verified locally (also UTA_OFFLINE=1)")
	cmd.Flags().StringVar(&hfURL, "hf-url", "", "custom Hugging Face Hub base URL or direct .../resolve/<rev>/<file.gguf> URL")
	cmd.Flags().StringVar(&ollamaURL, "ollama-url", "", "override local Ollama base URL (defaults to $OLLAMA_HOST or http://127.0.0.1:11434)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit structured JSON setup report")
	return cmd
}

func resolvePrivacySetupSpec(modelID, hfURL string) (privacy.ModelSpec, string, error) {
	hfURL = strings.TrimSpace(hfURL)
	modelID = strings.TrimSpace(modelID)

	// Support direct Hugging Face resolve URLs (e.g., https://host/org/repo/resolve/<rev>/<file.gguf>).
	if hfURL != "" && strings.Contains(hfURL, "/resolve/") {
		u, err := url.Parse(hfURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return privacy.ModelSpec{}, "", fmt.Errorf("invalid --hf-url %q", hfURL)
		}
		trimmed := strings.Trim(u.Path, "/")
		parts := strings.Split(trimmed, "/")
		resolveIdx := -1
		for i, p := range parts {
			if p == "resolve" {
				resolveIdx = i
				break
			}
		}
		if resolveIdx < 2 || resolveIdx+2 >= len(parts) {
			return privacy.ModelSpec{}, "", fmt.Errorf("invalid --hf-url %q: expected /<org>/<repo>/resolve/<revision>/<filename>", hfURL)
		}
		repoID := strings.Join(parts[:resolveIdx], "/")
		revision := parts[resolveIdx+1]
		filename := strings.Join(parts[resolveIdx+2:], "/")
		id := modelID
		if id == "" || id == privacy.DefaultModel().ID {
			id = strings.ToLower(strings.ReplaceAll(repoID, "/", "--"))
		}
		baseURL := u.Scheme + "://" + u.Host
		return privacy.ModelSpec{
			ID:       id,
			Name:     repoID,
			RepoID:   repoID,
			Revision: revision,
			Filename: filename,
		}, baseURL, nil
	}

	if modelID == "" {
		modelID = privacy.DefaultModel().ID
	}
	spec, ok := privacyLookupModelFn(modelID)
	if !ok {
		curated := privacy.CuratedModels()
		ids := make([]string, 0, len(curated))
		for _, m := range curated {
			ids = append(ids, m.ID)
		}
		return privacy.ModelSpec{}, "", fmt.Errorf("unknown model preset %q (available: %s)", modelID, strings.Join(ids, ", "))
	}
	if !privacy.IsPermissiveLicense(spec.License) {
		return privacy.ModelSpec{}, "", fmt.Errorf("model %q has non-permissive license %q", spec.ID, spec.License)
	}
	return spec, hfURL, nil
}

type privacyModelRow struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	RepoID          string `json:"repo_id"`
	Revision        string `json:"revision"`
	Filename        string `json:"filename"`
	Quant           string `json:"quant"`
	License         string `json:"license"`
	Description     string `json:"description"`
	SizeBytes       int64  `json:"size_bytes"`
	SizeHuman       string `json:"size_human"`
	SHA256          string `json:"sha256"`
	Default         bool   `json:"default"`
	DisableThinking bool   `json:"disable_thinking"`
	Installed       bool   `json:"installed"`
	Verified        bool   `json:"verified"`
	LocalPath       string `json:"local_path,omitempty"`
	VerifyError     string `json:"verify_error,omitempty"`
	OllamaModel     string `json:"ollama_model,omitempty"`
}

func newPrivacyModelsCmd(resolvePaths privacyPathResolver) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:          "models",
		Short:        "list curated Hugging Face privacy models and local SHA-256 verification status",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			utaHome, _, err := resolvePaths()
			if err != nil {
				return err
			}

			curated := privacy.CuratedModels()
			installed, err := privacy.ListInstalledModels(utaHome)
			if err != nil {
				return err
			}
			byID := make(map[string]privacy.InstalledModel, len(installed))
			for _, im := range installed {
				byID[im.ID] = im
			}

			rows := make([]privacyModelRow, 0, len(curated)+len(installed))
			seen := make(map[string]bool, len(curated))
			for _, m := range curated {
				seen[m.ID] = true
				row := privacyModelRow{
					ID:              m.ID,
					Name:            m.Name,
					RepoID:          m.RepoID,
					Revision:        m.Revision,
					Filename:        m.Filename,
					Quant:           m.Quant,
					License:         m.License,
					Description:     m.Description,
					SizeBytes:       m.SizeBytes,
					SizeHuman:       privacy.FormatModelSize(m.SizeBytes),
					SHA256:          m.SHA256,
					Default:         m.Default,
					DisableThinking: m.DisableThinking,
				}
				if im, ok := byID[m.ID]; ok {
					row.Installed = true
					row.Verified = im.Verified
					row.LocalPath = im.Path
					row.VerifyError = im.VerifyError
					row.OllamaModel = im.OllamaModel
				}
				rows = append(rows, row)
			}

			// Include any custom verified models installed outside the curated list.
			for _, im := range installed {
				if seen[im.ID] {
					continue
				}
				rows = append(rows, privacyModelRow{
					ID:          im.ID,
					Name:        im.RepoID,
					RepoID:      im.RepoID,
					Revision:    im.Revision,
					Filename:    im.Filename,
					SizeBytes:   im.SizeBytes,
					SizeHuman:   privacy.FormatModelSize(im.SizeBytes),
					SHA256:      im.SHA256,
					Installed:   true,
					Verified:    im.Verified,
					LocalPath:   im.Path,
					VerifyError: im.VerifyError,
					OllamaModel: im.OllamaModel,
				})
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(rows)
			}

			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tDEFAULT\tLICENSE\tSIZE\tCOMMIT\tSTATUS\tREPO")
			for _, r := range rows {
				defMark := ""
				if r.Default {
					defMark = "*"
				}
				commitShort := r.Revision
				if len(commitShort) > 12 {
					commitShort = commitShort[:12]
				}
				status := "not installed"
				switch {
				case r.Installed && r.Verified:
					status = "installed (sha256 verified)"
				case r.Installed && !r.Verified:
					status = "installed (UNVERIFIED)"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					r.ID,
					defMark,
					dashIfEmpty(r.License),
					r.SizeHuman,
					dashIfEmpty(commitShort),
					status,
					r.RepoID,
				)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(out, "\ncache dir: %s\n", privacy.ModelsDir(utaHome))
			return nil
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "emit model catalog and verification status as JSON")
	return cmd
}

type privacyStatusOutput struct {
	Mode                  string                   `json:"mode"`
	VaultMode             string                   `json:"vault_mode"`
	FailClosed            bool                     `json:"fail_closed"`
	PreserveSecretsOneWay bool                     `json:"preserve_secrets_one_way"`
	ModelPreset           string                   `json:"model_preset"`
	Runtime               string                   `json:"runtime"`
	Endpoint              string                   `json:"endpoint,omitempty"`
	CustomTermsCount      int                      `json:"custom_terms_count"`
	Categories            []string                 `json:"categories,omitempty"`
	ConfigSources         []string                 `json:"config_sources"`
	OllamaURL             string                   `json:"ollama_url"`
	OllamaAvailable       bool                     `json:"ollama_available"`
	OllamaModels          []string                 `json:"ollama_models"`
	LlamaServerFound      bool                     `json:"llama_server_found"`
	LlamaServerPath       string                   `json:"llama_server_path,omitempty"`
	InstalledModels       []privacy.InstalledModel `json:"installed_models"`
	RecommendedMode       string                   `json:"recommended_mode"`
	RecommendedRuntime    string                   `json:"recommended_runtime"`
}

func newPrivacyStatusCmd(resolvePaths privacyPathResolver) *cobra.Command {
	var (
		ollamaURL string
		asJSON    bool
	)

	cmd := &cobra.Command{
		Use:          "status",
		Short:        "show active privacy.yaml configuration, local runtime availability, and installed models",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			utaHome, repoDir, err := resolvePaths()
			if err != nil {
				return err
			}

			cfg, sources, err := privacy.LoadConfig(repoDir, utaHome)
			if err != nil {
				return err
			}
			if sources == nil {
				sources = []string{}
			}

			rt := privacy.DetectRuntimeStatus(cmd.Context(), utaHome, ollamaURL)
			status := privacyStatusOutput{
				Mode:                  string(cfg.Mode),
				VaultMode:             cfg.EffectiveVaultMode(),
				FailClosed:            cfg.IsFailClosed(),
				PreserveSecretsOneWay: cfg.PreserveSecrets(),
				ModelPreset:           cfg.EffectiveModelPreset(),
				Runtime:               cfg.EffectiveRuntime(),
				Endpoint:              cfg.Endpoint,
				CustomTermsCount:      len(cfg.CustomTerms),
				Categories:            cfg.Categories,
				ConfigSources:         sources,
				OllamaURL:             rt.OllamaURL,
				OllamaAvailable:       rt.OllamaAvailable,
				OllamaModels:          rt.OllamaModels,
				LlamaServerFound:      rt.LlamaServerFound,
				LlamaServerPath:       rt.LlamaServerPath,
				InstalledModels:       rt.InstalledModels,
				RecommendedMode:       rt.RecommendedMode,
				RecommendedRuntime:    rt.RecommendedRuntime,
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(status)
			}

			fmt.Fprintf(out, "Privacy Shield Status\n")
			fmt.Fprintf(out, "  mode:               %s (recommended: %s)\n", status.Mode, status.RecommendedMode)
			fmt.Fprintf(out, "  vault mode:         %s\n", status.VaultMode)
			fmt.Fprintf(out, "  fail-closed:        %v\n", status.FailClosed)
			fmt.Fprintf(out, "  secrets one-way:    %v\n", status.PreserveSecretsOneWay)
			fmt.Fprintf(out, "  model preset:       %s\n", status.ModelPreset)
			fmt.Fprintf(out, "  runtime preference: %s (recommended: %s)\n", status.Runtime, status.RecommendedRuntime)
			if status.Endpoint != "" {
				fmt.Fprintf(out, "  endpoint:           %s\n", status.Endpoint)
			}
			fmt.Fprintf(out, "  custom terms:       %d\n", status.CustomTermsCount)
			if len(status.ConfigSources) == 0 {
				fmt.Fprintf(out, "  config sources:     (defaults)\n")
			} else {
				fmt.Fprintf(out, "  config sources:     %s\n", strings.Join(status.ConfigSources, ", "))
			}

			ollamaLabel := "unavailable"
			if status.OllamaAvailable {
				ollamaLabel = fmt.Sprintf("available (%d models)", len(status.OllamaModels))
			}
			fmt.Fprintf(out, "  ollama:             %s [%s]\n", ollamaLabel, status.OllamaURL)

			llamaLabel := "not found"
			if status.LlamaServerFound {
				llamaLabel = status.LlamaServerPath
			}
			fmt.Fprintf(out, "  llama-server:       %s\n", llamaLabel)
			fmt.Fprintf(out, "  installed models:   %d\n", len(status.InstalledModels))
			for _, im := range status.InstalledModels {
				ver := "unverified"
				if im.Verified {
					ver = "verified"
				}
				shortSHA := im.SHA256
				if len(shortSHA) > 12 {
					shortSHA = shortSHA[:12]
				}
				fmt.Fprintf(out, "    - %s (%s, %s, sha256=%s...)\n", im.ID, privacy.FormatModelSize(im.SizeBytes), ver, shortSHA)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&ollamaURL, "ollama-url", "", "override local Ollama base URL (defaults to $OLLAMA_HOST or http://127.0.0.1:11434)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit privacy status as JSON")
	return cmd
}

type privacyTestOutput struct {
	Mode           string         `json:"mode"`
	Masked         string         `json:"masked"`
	Restored       string         `json:"restored"`
	RoundTripOK    bool           `json:"round_trip_ok"`
	SpansApplied   int            `json:"spans_applied"`
	OneWayRedacted int            `json:"one_way_redacted"`
	RestoredCount  int            `json:"restored_count"`
	CategoryCounts map[string]int `json:"category_counts"`
	Warnings       []string       `json:"warnings,omitempty"`
}

func newPrivacyTestCmd(resolvePaths privacyPathResolver) *cobra.Command {
	var (
		text      string
		modeFlag  string
		ollamaURL string
		asJSON    bool
	)

	cmd := &cobra.Command{
		Use:          "test",
		Short:        "run a local dry-run anonymize -> restore check with zero cloud calls",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			utaHome, repoDir, err := resolvePaths()
			if err != nil {
				return err
			}

			cfg, _, err := privacy.LoadConfig(repoDir, utaHome)
			if err != nil {
				return err
			}

			if strings.TrimSpace(modeFlag) != "" {
				parsed, perr := privacy.ParseMode(modeFlag)
				if perr != nil {
					return perr
				}
				if parsed == privacy.ModeOff {
					return errors.New("--mode must be deterministic or hybrid for 'uta privacy test'")
				}
				cfg.Mode = parsed
			} else if !cfg.Mode.Enabled() {
				cfg.Mode = privacy.ModeDeterministic
			}
			// Dry-run tests always stay ephemeral in memory.
			cfg.VaultMode = privacy.VaultModeEphemeral

			input := text
			if input == "" {
				if !isInteractive(cmd.InOrStdin(), cmd.OutOrStdout()) {
					if data, rerr := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64*1024)); rerr == nil && len(strings.TrimSpace(string(data))) > 0 {
						input = strings.TrimRight(string(data), "\r\n")
					}
				}
			}
			if input == "" {
				input = defaultPrivacyTestSample
			}

			var localExtractor privacy.SpanExtractor
			if cfg.Mode == privacy.ModeHybrid {
				ep := strings.TrimSpace(ollamaURL)
				if ep == "" {
					ep = strings.TrimSpace(cfg.Endpoint)
				}
				if ep == "" {
					ep = privacy.ResolveOllamaBaseURL("")
				}
				_, ollamaModels := privacy.ProbeOllama(cmd.Context(), ep)
				modelName := privacy.ResolveOllamaModelName(utaHome, cfg.EffectiveModelPreset(), ollamaModels)
				disableThinking := true
				if spec, ok := privacy.LookupModel(cfg.EffectiveModelPreset()); ok {
					disableThinking = spec.DisableThinking
				}
				localExtractor = privacy.NewLocalSLMExtractor(privacy.LocalSLMOptions{
					Endpoint:        ep,
					Model:           modelName,
					DisableThinking: privacy.BoolPtr(disableThinking),
				})
			}

			shield, err := privacy.NewShield("cli-privacy-test", cfg, localExtractor)
			if err != nil {
				return err
			}
			defer func() { _ = shield.Close() }()

			masked, anonStats, err := shield.Anonymize(cmd.Context(), input)
			if err != nil {
				return err
			}
			restored, restoreStats := shield.Deanonymize(masked)
			summary := shield.AuditSummary()
			counts := summary.CategoryCounts
			if counts == nil {
				counts = map[string]int{}
			}

			baseline := input
			if cfg.PreserveSecrets() {
				baseline, _ = redact.String(input)
			}
			roundTripOK := restored == baseline

			warnings := append([]string(nil), anonStats.Warnings...)
			if drift := shield.DetectDrift(restored); len(drift) > 0 {
				warnings = append(warnings, fmt.Sprintf("detected placeholder drift: %s", strings.Join(drift, ", ")))
			}

			res := privacyTestOutput{
				Mode:           string(cfg.Mode),
				Masked:         masked,
				Restored:       restored,
				RoundTripOK:    roundTripOK,
				SpansApplied:   anonStats.SpansApplied,
				OneWayRedacted: anonStats.OneWayRedacted,
				RestoredCount:  restoreStats.RestoredCount,
				CategoryCounts: counts,
				Warnings:       warnings,
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(res)
			}

			fmt.Fprintf(out, "Local Privacy Shield Dry-Run (%s · zero cloud calls)\n", res.Mode)
			fmt.Fprintf(out, "  masked:   %s\n", res.Masked)
			fmt.Fprintf(out, "  restored: %s\n", res.Restored)
			fmt.Fprintf(out, "  round-trip ok: %v (masked=%d, restored=%d, one_way_redacted=%d)\n",
				res.RoundTripOK, res.SpansApplied, res.RestoredCount, res.OneWayRedacted)
			if len(res.CategoryCounts) > 0 {
				keys := make([]string, 0, len(res.CategoryCounts))
				for k := range res.CategoryCounts {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				parts := make([]string, 0, len(keys))
				for _, k := range keys {
					parts = append(parts, fmt.Sprintf("%s=%d", k, res.CategoryCounts[k]))
				}
				fmt.Fprintf(out, "  vault categories: %s\n", strings.Join(parts, ", "))
			} else {
				fmt.Fprintf(out, "  vault categories: none\n")
			}
			for _, w := range res.Warnings {
				fmt.Fprintf(out, "  warning: %s\n", w)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&text, "text", "", "text payload to anonymize and restore locally (defaults to stdin or synthetic sample)")
	cmd.Flags().StringVar(&modeFlag, "mode", "", "override shield mode for dry-run: deterministic|hybrid")
	cmd.Flags().StringVar(&ollamaURL, "ollama-url", "", "override local Ollama/OpenAI-compatible endpoint for hybrid dry-run")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit structured JSON dry-run report")
	return cmd
}
