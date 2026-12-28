package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/eval"
	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
)

func TestEvalRunCell_WiresGovernancePreamble(t *testing.T) {
	app := newPreambleTestApp(t)
	prov := &shellInspectProvider{name: "evalstub"}
	if err := app.Registry.Register(prov, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	profDir := filepath.Join(app.ProjectRoot, ".uta", "profiles")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatalf("mkdir profiles: %v", err)
	}
	modeYAML := "name: evalstrict\nallowed_tools:\n  - read_file\ndenied_tools:\n  - Bash(rm -rf *)\n"
	if err := os.WriteFile(filepath.Join(profDir, "evalstrict.yaml"), []byte(modeYAML), 0o644); err != nil {
		t.Fatalf("write profile: %v", err)
	}

	runner := makeEvalRunner(app)
	out := runner(context.Background(), eval.Case{
		Name:    "c1",
		Goal:    "inspect code",
		Workdir: app.ProjectRoot,
		Mode:    "evalstrict",
		Timeout: 10 * time.Second,
	}, "evalstub")
	if out.Err != nil {
		t.Fatalf("eval runner err: %v", out.Err)
	}
	if out.SessionID == "" {
		t.Fatal("expected recorded SessionID")
	}
	led, err := app.Store.LedgerSession(out.SessionID)
	if err != nil {
		t.Fatalf("LedgerSession: %v", err)
	}
	if led.Surface != principal.SurfaceCLI {
		t.Errorf("eval session Surface = %q, want %q", led.Surface, principal.SurfaceCLI)
	}
	if prov.lastRunOpts.ToolGate == nil {
		t.Fatal("expected ToolGate to be wired on eval cell")
	}
	if d, _ := prov.lastRunOpts.ToolGate.Check(context.Background(), provider.ToolRequest{
		Tool: "write_file", Arguments: `{"path":"a.go"}`, Isolated: true,
	}); d.Allow || d.Source != "profile" {
		t.Errorf("expected eval ToolGate to enforce AllowedTools, got %+v", d)
	}
	if !containsString(prov.lastRunOpts.Env, "UTA_PROJECT_ROOT="+app.ProjectRoot) {
		t.Errorf("eval cell missing ProjectSubtaskEnv: %v", prov.lastRunOpts.Env)
	}

	// Optimize candidate eval runner shares runEvalCell and surfaces invalid permissions.yaml.
	if err := os.WriteFile(policy.ProjectFile(app.ProjectRoot), []byte("allow: [broken\n"), 0o644); err != nil {
		t.Fatalf("write invalid permissions.yaml: %v", err)
	}
	optRunner := makeOptimizeProfileEvalRunner(app, app.ProjectRoot)
	badOut := optRunner(context.Background(), &profile.MissionProfile{Name: "cand"}, eval.Case{
		Name: "c2", Goal: "check",
	}, "evalstub")
	if badOut.Err == nil || !strings.Contains(badOut.Err.Error(), "permissions:") {
		t.Fatalf("expected permissions error from optimize eval runner, got %+v", badOut)
	}
}
