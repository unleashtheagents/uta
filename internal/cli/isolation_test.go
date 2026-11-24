package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/workspace"
)

// resolveIsolation parses args as a command carrying the isolation flags
// and returns what they resolve to.
func resolveIsolation(t *testing.T, wf *config.WorkflowIsolation, args ...string) engine.Isolation {
	t.Helper()
	var flags isolationFlags
	var got engine.Isolation
	cmd := &cobra.Command{Use: "x", RunE: func(cmd *cobra.Command, _ []string) error {
		got = flags.resolve(cmd, &App{GlobalHome: "/home/u/.uta"}, wf)
		return nil
	}}
	flags.register(cmd)
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute %v: %v", args, err)
	}
	return got
}

func TestIsolationFlags_Resolve(t *testing.T) {
	t.Setenv("UTA_ISOLATION", "")
	base := filepath.Join("/home/u/.uta", "workspaces")

	if got := resolveIsolation(t, nil); got.Mode != "" || got.BaseDir != base {
		t.Errorf("no flags: %+v, want isolation off and workspaces under the global home", got)
	}
	if got := resolveIsolation(t, nil, "--isolate"); got.Mode != engine.IsolationWorktree {
		t.Errorf("--isolate: mode = %q", got.Mode)
	}

	wf := &config.WorkflowIsolation{Mode: "worktree", Setup: []string{"make deps"}, Keep: "never", OnConflict: "fail", Include: []string{"dist"}}
	got := resolveIsolation(t, wf)
	if got.Mode != engine.IsolationWorktree || got.Setup[0] != "make deps" || got.Keep != "never" || got.OnConflict != "fail" || got.Include[0] != "dist" {
		t.Errorf("workflow settings not carried: %+v", got)
	}
	// Flags win over the workflow file.
	got = resolveIsolation(t, wf, "--isolate=false", "--isolate-setup", "npm ci", "--isolate-setup", "npm run gen", "--keep-workspaces", "always")
	if got.Mode != engine.IsolationNone || len(got.Setup) != 2 || got.Setup[1] != "npm run gen" || got.Keep != "always" {
		t.Errorf("flags should override the workflow: %+v", got)
	}
	// A workflow that only supplies details is switched on by the flag.
	got = resolveIsolation(t, &config.WorkflowIsolation{Setup: []string{"make deps"}}, "--isolate")
	if got.Mode != engine.IsolationWorktree || got.Setup[0] != "make deps" {
		t.Errorf("details-only workflow + --isolate: %+v", got)
	}

	// The environment sets the mode only when nothing else does.
	t.Setenv("UTA_ISOLATION", "on")
	if got := resolveIsolation(t, nil); got.Mode != engine.IsolationWorktree {
		t.Errorf("UTA_ISOLATION=on: mode = %q", got.Mode)
	}
	if got := resolveIsolation(t, &config.WorkflowIsolation{Mode: "none"}); got.Mode != engine.IsolationNone {
		t.Errorf("workflow mode should beat UTA_ISOLATION: %q", got.Mode)
	}
	if got := resolveIsolation(t, nil, "--isolate=false"); got.Mode != engine.IsolationNone {
		t.Errorf("flag should beat UTA_ISOLATION: %q", got.Mode)
	}
}

func TestIsolationModeFromEnv(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "worktree": "worktree", " Worktree ": "worktree", "none": "none",
		"1": "worktree", "TRUE": "worktree", "off": "none", "0": "none", "bogus": "bogus",
	} {
		if got := isolationModeFromEnv(in); got != want {
			t.Errorf("isolationModeFromEnv(%q) = %q, want %q", in, got, want)
		}
	}
}

// An isolated tool call changes nothing the user can see yet, so the gate
// must not record an undo point for it — the engine does when it merges.
func TestToolGate_IsolatedCallSkipsCheckpointAndRunsHooksInWorkspace(t *testing.T) {
	app, work := newGateTestApp(t)
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "f.txt"), []byte("main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var errw strings.Builder
	g, err := newToolGate(app, work, []string{"*"}, strings.NewReader(""), &errw)
	if err != nil {
		t.Fatal(err)
	}
	isolated := req("write_file", `{"path":"f.txt"}`, "f.txt")
	isolated.Isolated = true
	isolated.Workdir = wsDir
	if d, _ := g.Check(context.Background(), isolated); !d.Allow {
		t.Fatalf("pre-approved write should be allowed, got %+v", d)
	}
	if cps, _ := app.Store.ListFileCheckpoints("sess-1"); len(cps) != 0 {
		t.Errorf("isolated write recorded %d checkpoint(s), want none", len(cps))
	}
	if got := g.hookEnv(isolated, "", false).Workdir; got != wsDir {
		t.Errorf("hooks for an isolated call should run in the workspace, got %q", got)
	}

	shared := req("write_file", `{"path":"f.txt"}`, "f.txt")
	shared.Workdir = work
	if _, err := g.Check(context.Background(), shared); err != nil {
		t.Fatal(err)
	}
	if cps, _ := app.Store.ListFileCheckpoints("sess-1"); len(cps) != 1 {
		t.Errorf("a write in the shared directory should record one checkpoint, got %d", len(cps))
	}
	if got := g.hookEnv(shared, "", false).Workdir; got != work {
		t.Errorf("hooks for a shared call should run in the working directory, got %q", got)
	}
}

func TestRenderer_WorkspaceEvents(t *testing.T) {
	r, buf := newTestRenderer(t)
	emit := func(k trajectory.Kind, payload any) {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		r.handle(trajectory.Event{Kind: k, Ts: time.Now(), Payload: b})
	}
	emit(trajectory.WorkspaceIntegrated, map[string]any{
		"spec_id": "stats", "files": 3, "merged": []string{"go.mod"}, "left_behind": []string{"dist/"},
	})
	emit(trajectory.WorkspaceIntegrated, map[string]any{"spec_id": "quiet", "files": 0})
	emit(trajectory.WorkspaceConflict, map[string]any{
		"spec_id": "render", "retry": true, "conflicts": []map[string]string{{"path": "go.mod"}},
	})
	emit(trajectory.WorkspaceConflict, map[string]any{
		"spec_id": "cli", "retry": false, "conflicts": []map[string]string{{"path": "main.go"}},
	})
	emit(trajectory.WorkspaceKept, map[string]any{"spec_id": "cli", "dir": "/w/cli"})

	out := buf.String()
	for _, want := range []string{
		"stats: merged 3 file(s)", "1 combined with a parallel change",
		"ignored paths were not merged back: dist/",
		"render: changes collide with a parallel change in go.mod; re-running",
		"cli: changes collide with a parallel change in main.go",
		"workspace kept at /w/cli",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("renderer output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "quiet") {
		t.Errorf("an integration that changed nothing should print nothing:\n%s", out)
	}
}

func runWorkspacesCmd(t *testing.T, args ...string) string {
	t.Helper()
	cmd := newWorkspacesCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("uta workspaces %v: %v\n%s", args, err, out.String())
	}
	return out.String()
}

func TestWorkspacesCmd_ListAndClean(t *testing.T) {
	if err := workspace.CheckGit(context.Background()); err != nil {
		t.Skipf("skipping: %v", err)
	}
	home := setupExportEnv(t)
	if got := runWorkspacesCmd(t); !strings.Contains(got, "no workspaces on disk") {
		t.Fatalf("empty list output: %q", got)
	}

	// A project with one workspace left behind by a run.
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "initial"}} {
		c := exec.Command("git", args...)
		c.Dir = repo
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	base := filepath.Join(home, "workspaces")
	m, err := workspace.Open(context.Background(), workspace.Options{Root: repo, BaseDir: base, RunID: "abcd1234"})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := m.Create(context.Background(), "stats")
	if err != nil {
		t.Fatal(err)
	}
	m.Close()

	// Created by this very process, so its run counts as still going.
	if got := runWorkspacesCmd(t, "list"); !strings.Contains(got, "abcd1234") || !strings.Contains(got, "stats") || !strings.Contains(got, "in use") {
		t.Fatalf("list output: %q", got)
	}
	if got := runWorkspacesCmd(t, "clean"); !strings.Contains(got, "skipped abcd1234/stats") || !strings.Contains(got, "0 workspace(s) removed, 1 skipped") {
		t.Fatalf("clean must skip a workspace in use: %q", got)
	}
	if _, err := os.Stat(ws.Root); err != nil {
		t.Fatalf("workspace in use was removed: %v", err)
	}
	// Another session's id matches nothing.
	if got := runWorkspacesCmd(t, "clean", "--force", "ffff0000"); !strings.Contains(got, "0 workspace(s) removed") {
		t.Fatalf("clean of another session: %q", got)
	}
	if got := runWorkspacesCmd(t, "clean", "--force", "--caches", "abcd1234-full-session-id"); !strings.Contains(got, "removed abcd1234/stats") || !strings.Contains(got, "1 workspace(s) removed") {
		t.Fatalf("forced clean: %q", got)
	}
	if _, err := os.Stat(ws.Root); !os.IsNotExist(err) {
		t.Errorf("workspace directory still exists after clean")
	}
	if got := runWorkspacesCmd(t); !strings.Contains(got, "no workspaces on disk") {
		t.Errorf("list after clean: %q", got)
	}
}

func TestShortAge(t *testing.T) {
	for d, want := range map[time.Duration]string{
		5 * time.Second: "5s", 3 * time.Minute: "3m", 5 * time.Hour: "5h", 72 * time.Hour: "3d",
	} {
		if got := shortAge(d); got != want {
			t.Errorf("shortAge(%v) = %q, want %q", d, got, want)
		}
	}
}
