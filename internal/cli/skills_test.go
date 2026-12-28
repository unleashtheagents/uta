package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/skills"
	"github.com/unleashtheagents/uta/internal/store"
)

func setupSkillsCLIProject(t *testing.T) (projectRoot, userHome string) {
	t.Helper()
	userHome = t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("UTA_HOME", "")
	t.Setenv("UTA_EMBEDDER", "off")
	t.Setenv("UTA_SANDBOX", "off")
	t.Setenv("UTA_DISABLED_PROVIDERS", "agy,claude,codex,gemini,nebius,openai,anthropic,openrouter,groq,ollama,lmstudio")
	for _, k := range []string{
		"NEBIUS_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY",
		"OPENROUTER_API_KEY", "GROQ_API_KEY", "OLLAMA_HOST",
		"UTA_OLLAMA_MODEL", "LMSTUDIO_HOST", "UTA_LMSTUDIO_MODEL", "UTA_DETECT_LOCAL",
	} {
		t.Setenv(k, "")
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if err := config.SaveProject(root, &config.Project{Name: "skills-cli-test"}); err != nil {
		t.Fatalf("SaveProject: %v", err)
	}

	prev, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
	return root, userHome
}

func runSkillsCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := newSkillsCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	err := cmd.ExecuteContext(context.Background())
	return out.String(), errBuf.String(), err
}

func TestSkillsCrystallizeCLI_FromSessionAndDiscoverRoundTrip(t *testing.T) {
	root, _ := setupSkillsCLIProject(t)
	now := time.Now().UTC()
	syntheticTok := strings.Join([]string{"AKIA", "IOSFODNN7EXAMPLE"}, "")

	st, err := store.Open(paths.DB(paths.ProjectStateDir(root)))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.CreateSession(store.Session{
		ID:        "sess-cryst-0001",
		Goal:      "Add bitemporal fact supersession " + syntheticTok,
		Worker:    "nebius",
		Status:    "completed",
		ModeName:  "dev",
		CreatedAt: now.Add(-10 * time.Minute),
	}); err != nil {
		st.Close()
		t.Fatalf("CreateSession: %v", err)
	}
	_ = st.CreateSubtask(store.Subtask{
		ID:        "sub-cryst-1",
		SessionID: "sess-cryst-0001",
		Ord:       0,
		SpecID:    "s1",
		Title:     "Implement Supersede and Forget",
		Worker:    "nebius",
		Status:    "completed",
	})
	_ = st.UpdateSubtask(store.Subtask{
		ID:         "sub-cryst-1",
		Status:     "completed",
		ResultText: "Added transactional Supersede and RAG delete hook",
	})
	_ = st.InsertEvent("sess-cryst-0001", "sub-cryst-1", 1, now.Add(-9*time.Minute), "subtask_tool_call",
		json.RawMessage(`{"name":"run_command","input":{"command":"go test ./internal/memory/..."}}`))
	_ = st.InsertEvent("sess-cryst-0001", "sub-cryst-1", 2, now.Add(-8*time.Minute), "subtask_tool_call",
		json.RawMessage(`{"name":"run_command","input":{"command":"go test ./internal/skills/..."}}`))
	_ = st.InsertEvent("sess-cryst-0001", "sub-cryst-1", 3, now.Add(-7*time.Minute), "gate_passed",
		json.RawMessage(`{"cmd":"go test ./internal/memory/...","exit":0}`))

	// Also seed a failed session to ensure --from-session rejects failed runs.
	_ = st.CreateSession(store.Session{
		ID:        "sess-failed-0002",
		Goal:      "Unfinished spike",
		Worker:    "nebius",
		Status:    "failed",
		CreatedAt: now.Add(-5 * time.Minute),
	})
	st.Close()

	// Mutually exclusive flags must error.
	if _, _, err := runSkillsCLI(t, "crystallize", "--from-session", "sess-cryst-0001", "--since", "24h"); err == nil {
		t.Fatal("expected error when combining --from-session and --since")
	}
	// Failed session must be rejected.
	if _, _, err := runSkillsCLI(t, "crystallize", "--from-session", "sess-failed-0002"); err == nil {
		t.Fatal("expected error when crystallizing a failed session")
	}

	// Dry-run JSON check.
	dryOut, _, err := runSkillsCLI(t, "crystallize", "--from-session", "sess-cryst", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("crystallize --dry-run: %v", err)
	}
	var dryRep skills.CrystallizeReport
	if err := json.Unmarshal([]byte(dryOut), &dryRep); err != nil {
		t.Fatalf("decode dry-run JSON: %v\nraw=%s", err, dryOut)
	}
	if !dryRep.DryRun || len(dryRep.Skills) != 1 || dryRep.Skills[0].Written {
		t.Fatalf("unexpected dry-run report: %+v", dryRep)
	}
	if len(dryRep.PermissionSuggestions) == 0 || dryRep.PermissionSuggestions[0].Rule != "run_command(go test *)" {
		t.Errorf("expected run_command(go test *) permission suggestion, got %+v", dryRep.PermissionSuggestions)
	}

	// Materialize workspace skill via --since 7d.
	out, _, err := runSkillsCLI(t, "crystallize", "--since", "7d", "--worker", "off")
	if err != nil {
		t.Fatalf("crystallize --since 7d: %v", err)
	}
	if !strings.Contains(out, "[wrote]") || !strings.Contains(out, "run_command(go test *)") {
		t.Errorf("unexpected crystallize output:\n%s", out)
	}

	skillName := dryRep.Skills[0].Name
	listOut, _, err := runSkillsCLI(t, "list")
	if err != nil {
		t.Fatalf("skills list: %v", err)
	}
	if !strings.Contains(listOut, skillName) {
		t.Fatalf("uta skills list did not include %q:\n%s", skillName, listOut)
	}

	showOut, _, err := runSkillsCLI(t, "show", skillName)
	if err != nil {
		t.Fatalf("skills show %s: %v", skillName, err)
	}
	if strings.Contains(showOut, syntheticTok) {
		t.Fatalf("synthetic secret leaked into skills show:\n%s", showOut)
	}
	if !strings.Contains(showOut, "trigger:     on_demand") {
		t.Errorf("skills show missing trigger on_demand:\n%s", showOut)
	}

	// Positional session arg + --name + --dir (cdc4579 compatibility).
	agentsSkillsDir := filepath.Join(root, ".agents", "skills")
	posOut, _, err := runSkillsCLI(t, "crystallize", "sess-cryst-0001", "--name", "custom-playbook", "--dir", agentsSkillsDir, "--json")
	if err != nil {
		t.Fatalf("crystallize positional --name --dir: %v", err)
	}
	var posRep skills.CrystallizeReport
	if err := json.Unmarshal([]byte(posOut), &posRep); err != nil {
		t.Fatalf("decode positional JSON: %v", err)
	}
	if len(posRep.Skills) != 1 || posRep.Skills[0].Name != "custom-playbook" || !strings.HasPrefix(posRep.Skills[0].Path, agentsSkillsDir) {
		t.Fatalf("unexpected positional skill report: %+v", posRep)
	}
	// Passing --overwrite=false must refuse overwriting the existing file.
	if _, _, err := runSkillsCLI(t, "crystallize", "sess-cryst-0001", "--name", "custom-playbook", "--dir", agentsSkillsDir, "--overwrite=false"); err == nil {
		t.Fatal("expected error with --overwrite=false on existing SKILL.md")
	}

	// Materialize global skill (--global) and verify global discovery.
	globalOut, _, err := runSkillsCLI(t, "crystallize", "--from-session", "sess-cryst-0001", "--global", "--json")
	if err != nil {
		t.Fatalf("crystallize --global: %v", err)
	}
	var globalRep skills.CrystallizeReport
	if err := json.Unmarshal([]byte(globalOut), &globalRep); err != nil {
		t.Fatalf("decode global JSON: %v", err)
	}
	if len(globalRep.Skills) != 1 || globalRep.Skills[0].Scope != "global" || !globalRep.Skills[0].Written {
		t.Fatalf("unexpected global skill report: %+v", globalRep)
	}
}
