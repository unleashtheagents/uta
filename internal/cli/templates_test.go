package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/steer"
	"github.com/unleashtheagents/uta/internal/templates"
)

func setupIsolatedCLIEnv(t *testing.T) (home, workdir string) {
	t.Helper()
	home = t.TempDir()
	utaHome := filepath.Join(home, ".uta")
	emptyBin := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("UTA_HOME", utaHome)
	t.Setenv("PATH", emptyBin)
	for _, k := range []string{
		"NEBIUS_API_KEY",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"OPENROUTER_API_KEY",
		"GROQ_API_KEY",
		"GEMINI_API_KEY",
		"OLLAMA_HOST",
		"UTA_OLLAMA_MODEL",
		"LMSTUDIO_HOST",
		"UTA_LMSTUDIO_MODEL",
		"UTA_DETECT_LOCAL",
	} {
		t.Setenv(k, "")
	}
	workdir = chdirTo(t, t.TempDir())
	return utaHome, workdir
}

func TestTemplatesCmd_ListDefaultAndAliasesAndJSON(t *testing.T) {
	setupIsolatedCLIEnv(t)

	// Bare `uta templates` defaults to listing all 6 recipes.
	out, _, err := execRootCmd(t, "", "templates")
	if err != nil {
		t.Fatalf("uta templates: %v", err)
	}
	for _, name := range templates.Names() {
		if !strings.Contains(out, name) {
			t.Errorf("uta templates output missing recipe %q:\n%s", name, out)
		}
	}

	// Alias `recipes` + `list --json`.
	jsonOut, _, err := execRootCmd(t, "", "recipes", "list", "--json")
	if err != nil {
		t.Fatalf("uta recipes list --json: %v", err)
	}
	var got []templates.Recipe
	if err := json.Unmarshal([]byte(jsonOut), &got); err != nil {
		t.Fatalf("unmarshal recipes JSON: %v\n%s", err, jsonOut)
	}
	if len(got) != 6 {
		t.Fatalf("got %d recipes, want 6", len(got))
	}

	// Alias `template` works too.
	aliasOut, _, err := execRootCmd(t, "", "template", "list")
	if err != nil {
		t.Fatalf("uta template list: %v", err)
	}
	if !strings.Contains(aliasOut, "council-adr") {
		t.Errorf("uta template list missing council-adr:\n%s", aliasOut)
	}
}

func TestTemplatesCmd_ShowSubstitutesDetectedWorkerAndVerifyGate(t *testing.T) {
	utaHome, workdir := setupIsolatedCLIEnv(t)
	if err := os.WriteFile(filepath.Join(workdir, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	installFakeCLIProvider(t, utaHome, "mockagent", "#!/bin/sh\necho ok\n")

	out, _, err := execRootCmd(t, "", "templates", "show", "bug-hunt")
	if err != nil {
		t.Fatalf("uta templates show bug-hunt: %v", err)
	}
	for _, want := range []string{
		"bug-hunt",
		`worker: "mockagent"`,
		`cmd: "go test ./..."`,
		"1-line run:",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("templates show missing %q:\n%s", want, out)
		}
	}

	if _, _, err := execRootCmd(t, "", "templates", "show", "no-such-recipe"); err == nil {
		t.Errorf("expected error for unknown recipe, got nil")
	}
}

func TestTemplatesCmd_ApplyMaterializesValidYAMLAndSteerAndRespectsOverwrite(t *testing.T) {
	_, workdir := setupIsolatedCLIEnv(t)
	if err := os.WriteFile(filepath.Join(workdir, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	// 1. Default apply writes uta.yaml with explicit --worker.
	out, _, err := execRootCmd(t, "", "templates", "apply", "pr-review", "--worker", "agy")
	if err != nil {
		t.Fatalf("templates apply pr-review: %v", err)
	}
	dest := filepath.Join(workdir, "uta.yaml")
	if !strings.Contains(out, "uta run -f uta.yaml") {
		t.Errorf("apply output missing run command:\n%s", out)
	}
	wf, err := config.LoadWorkflow(dest)
	if err != nil {
		t.Fatalf("LoadWorkflow(%s): %v", dest, err)
	}
	if wf.Defaults.Worker != "agy" {
		t.Errorf("Defaults.Worker = %q, want agy", wf.Defaults.Worker)
	}

	// 2. Second apply without --overwrite must refuse to clobber uta.yaml.
	if _, _, err := execRootCmd(t, "", "templates", "apply", "bug-hunt"); err == nil {
		t.Fatalf("expected overwrite error when uta.yaml exists without --overwrite")
	}

	// 3. Passing --overwrite replaces uta.yaml cleanly.
	if _, _, err := execRootCmd(t, "", "templates", "apply", "refactor-safe", "-o", "uta.yaml", "--worker", "codex", "--overwrite"); err != nil {
		t.Fatalf("templates apply --overwrite: %v", err)
	}
	wf2, err := config.LoadWorkflow(dest)
	if err != nil {
		t.Fatalf("LoadWorkflow after overwrite: %v", err)
	}
	if wf2.Defaults.Worker != "codex" {
		t.Errorf("Defaults.Worker after overwrite = %q, want codex", wf2.Defaults.Worker)
	}

	// 4. Applying to a .steer path auto-selects steer format and passes steer.Parse + steer.Check.
	steerDest := filepath.Join(workdir, "council-adr.steer")
	steerOut, _, err := execRootCmd(t, "", "templates", "apply", "council-adr", "-o", steerDest, "--worker", "claude")
	if err != nil {
		t.Fatalf("templates apply .steer: %v", err)
	}
	if !strings.Contains(steerOut, "mission run") {
		t.Errorf("steer apply output missing mission run hint:\n%s", steerOut)
	}
	rawSteer, err := os.ReadFile(steerDest)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", steerDest, err)
	}
	prog, pd := steer.Parse("council-adr.steer", string(rawSteer))
	if pd != nil {
		t.Fatalf("steer.Parse: %s", pd.Render())
	}
	if diags := steer.Check(prog, string(rawSteer)); steer.HasErrors(diags) {
		t.Fatalf("steer.Check errors: %v", diags)
	}
}
