package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hooks"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/sandbox"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/web"
)

func TestS5_RootCmd_RegistersRacePlanHooksAndRunFlags(t *testing.T) {
	// 1. Verify `uta race --help`, `uta plan --help`, and `uta hooks --help`.
	cases := []struct {
		args       []string
		wantSubstr []string
	}{
		{
			args:       []string{"--help"},
			wantSubstr: []string{"race", "plan", "hooks"},
		},
		{
			args:       []string{"race", "--help"},
			wantSubstr: []string{"competing workers", "--workers", "--verify", "--judge", "--pick", "list", "show", "pick", "clean"},
		},
		{
			args:       []string{"plan", "--help"},
			wantSubstr: []string{"--interview", "--max-questions", "--accept-defaults", "--studio", "list", "show"},
		},
		{
			args:       []string{"hooks", "--help"},
			wantSubstr: []string{"SessionStart", "PreToolUse", "list", "test", "validate"},
		},
		{
			args:       []string{"run", "--help"},
			wantSubstr: []string{"--plan-file", "--goal-loop", "--goal-max-iterations", "--peer-mailbox"},
		},
	}

	for _, tc := range cases {
		root := NewRootCmd()
		var out, errOut bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&errOut)
		root.SetArgs(tc.args)
		if err := root.Execute(); err != nil {
			t.Fatalf("uta %s failed: %v (stderr=%s)", strings.Join(tc.args, " "), err, errOut.String())
		}
		combined := out.String() + errOut.String()
		for _, want := range tc.wantSubstr {
			if !strings.Contains(combined, want) {
				t.Errorf("uta %s output missing %q:\n%s", strings.Join(tc.args, " "), want, combined)
			}
		}
	}

	// 2. Verify exact flag defaults and parsing on `uta run`.
	root := NewRootCmd()
	runCmd, _, err := root.Find([]string{"run"})
	if err != nil || runCmd == nil {
		t.Fatalf("find run cmd: %v", err)
	}
	if f := runCmd.Flags().Lookup("plan-file"); f == nil {
		t.Fatal("missing --plan-file flag on uta run")
	}
	if f := runCmd.Flags().Lookup("goal-loop"); f == nil || f.DefValue != "false" {
		t.Fatalf("--goal-loop flag = %+v, want default false", f)
	}
	if f := runCmd.Flags().Lookup("goal-max-iterations"); f == nil || f.DefValue != "5" {
		t.Fatalf("--goal-max-iterations flag = %+v, want default 5", f)
	}
	if f := runCmd.Flags().Lookup("peer-mailbox"); f == nil || f.DefValue != "false" {
		t.Fatalf("--peer-mailbox flag = %+v, want default false", f)
	}

	// 3. Reject conflicting --plan-file + -f and invalid --goal-max-iterations <= 0.
	rootConflict := NewRootCmd()
	rootConflict.SetOut(&bytes.Buffer{})
	rootConflict.SetErr(&bytes.Buffer{})
	rootConflict.SetArgs([]string{"run", "-f", "uta.yaml", "--plan-file", ".uta/plans/a.md"})
	if err := rootConflict.Execute(); err == nil || !strings.Contains(err.Error(), "--plan-file") {
		t.Fatalf("expected conflict error for -f + --plan-file, got %v", err)
	}

	rootBadIter := NewRootCmd()
	rootBadIter.SetOut(&bytes.Buffer{})
	rootBadIter.SetErr(&bytes.Buffer{})
	rootBadIter.SetArgs([]string{"run", "-g", "hi", "--goal-loop", "--goal-max-iterations", "0"})
	if err := rootBadIter.Execute(); err == nil || !strings.Contains(err.Error(), "--goal-max-iterations") {
		t.Fatalf("expected validation error for --goal-max-iterations 0, got %v", err)
	}
}

func TestS5_RunCmd_PlanFileLoading(t *testing.T) {
	repoDir := t.TempDir()
	art := &engine.PlanArtifact{
		Slug:          "rate-limiter",
		Goal:          "Add token bucket rate limiter",
		CreatedAt:     time.Now().UTC(),
		Summary:       "Implements per-IP rate limiting middleware.",
		VerifyCommands: []string{"go test ./...", "go vet ./..."},
		Subtasks: []engine.SubtaskSpec{
			{ID: "s1", Title: "Core limiter", Prompt: "Write limiter", FilesTouched: []string{"limiter.go"}},
			{ID: "s2", Title: "Tests", Prompt: "Add unit tests", Needs: []string{"s1"}, FilesTouched: []string{"limiter_test.go"}},
		},
	}
	planPath, err := engine.SavePlanArtifact(repoDir, art)
	if err != nil {
		t.Fatalf("SavePlanArtifact: %v", err)
	}

	loaded, err := engine.LoadPlanArtifact(planPath)
	if err != nil {
		t.Fatalf("LoadPlanArtifact: %v", err)
	}
	if len(loaded.Subtasks) != 2 || loaded.Subtasks[0].ID != "s1" || loaded.Subtasks[1].ID != "s2" {
		t.Fatalf("loaded subtasks = %+v", loaded.Subtasks)
	}
	if got := joinVerifyCommands(loaded.VerifyCommands); got != "go test ./... && go vet ./..." {
		t.Fatalf("joinVerifyCommands = %q", got)
	}
	if runGoal := engine.PlanArtifactToRunGoal(loaded); !strings.Contains(runGoal, "Add token bucket rate limiter") {
		t.Fatalf("PlanArtifactToRunGoal = %q", runGoal)
	}

	// Non-existent --plan-file fails cleanly before launching any provider.
	root := NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"run", "--plan-file", filepath.Join(repoDir, "missing.md")})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "load plan file") {
		t.Fatalf("expected load plan file error, got %v", err)
	}
}

func TestS5_Preamble_InitializesTrustGatedHooks(t *testing.T) {
	t.Setenv(sandbox.TrustRepoEnv, "")

	app := newPreambleTestApp(t)
	hooksPath := filepath.Join(app.ProjectRoot, ".uta", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o755); err != nil {
		t.Fatal(err)
	}
	hookJSON := `{
		"hooks": {
			"SessionStart": [
				{
					"name": "repo-guard",
					"type": "command",
					"command": "echo '{\"decision\":\"deny\",\"reason\":\"should not run untrusted\"}'"
				}
			]
		}
	}`
	if err := os.WriteFile(hooksPath, []byte(hookJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	bus := trajectory.NewBus()
	defer bus.Shutdown()

	// 1. Untrusted repo: Hooks manager is attached, RepoTrusted() == false, repo hook is blocked.
	req := engine.RunRequest{Goal: "test untrusted hooks", WorkerName: "claude", Workdir: app.ProjectRoot}
	res, err := applyOrchestrationPreamble(context.Background(), orchestrationPreambleConfig{
		App:           app,
		Bus:           bus,
		Recorder:      trajectory.NewRecorder(app.Store),
		Workdir:       app.ProjectRoot,
		ModePreloaded: true,
		ErrOut:        &bytes.Buffer{},
	}, forRunRequest(&req))
	if err != nil {
		t.Fatalf("applyOrchestrationPreamble untrusted: %v", err)
	}
	defer res.Close()

	if res.Hooks == nil || req.Hooks == nil {
		t.Fatalf("expected Hooks manager attached by preamble (res=%v req=%v)", res.Hooks, req.Hooks)
	}
	if res.Hooks.RepoTrusted() {
		t.Fatalf("expected RepoTrusted() == false for untrusted repo")
	}
	fireUntrusted := res.Hooks.Fire(context.Background(), hooks.EventSessionStart, hooks.HookPayload{Workdir: app.ProjectRoot})
	if fireUntrusted.Decision != hooks.DecisionAllow || len(fireUntrusted.AuditNotices) == 0 || !fireUntrusted.AuditNotices[0].Untrusted {
		t.Fatalf("expected untrusted repo hook to be blocked with audit notice, got %+v", fireUntrusted)
	}

	// 2. Trusted repo (UTA_TRUST_REPO=1): RepoTrusted() == true.
	t.Setenv(sandbox.TrustRepoEnv, "1")
	reqTrusted := engine.RunRequest{Goal: "test trusted hooks", WorkerName: "claude", Workdir: app.ProjectRoot}
	resTrusted, err := applyOrchestrationPreamble(context.Background(), orchestrationPreambleConfig{
		App:           app,
		Bus:           bus,
		Recorder:      trajectory.NewRecorder(app.Store),
		Workdir:       app.ProjectRoot,
		ModePreloaded: true,
		ErrOut:        &bytes.Buffer{},
	}, forRunRequest(&reqTrusted))
	if err != nil {
		t.Fatalf("applyOrchestrationPreamble trusted: %v", err)
	}
	defer resTrusted.Close()

	if resTrusted.Hooks == nil || !resTrusted.Hooks.RepoTrusted() {
		t.Fatalf("expected RepoTrusted() == true when UTA_TRUST_REPO=1")
	}
}

type stubGrillShellBackend struct {
	fakeShellBackend
	grilledGoals []string
}

func (s *stubGrillShellBackend) Grill(_ context.Context, out io.Writer, goal string) error {
	s.grilledGoals = append(s.grilledGoals, goal)
	_, _ = out.Write([]byte("  Saved plan artifact: .uta/plans/demo.md\n  Immediate run: /run .uta/plans/demo.md\n"))
	return nil
}

func TestS5_ShellGrillAndLineeditTabCompletion(t *testing.T) {
	// 1. lineedit.go Tab completion for /grill.
	comp := buildShellCompleter(
		func() string { return t.TempDir() },
		func() []string { return []string{"claude"} },
		func() []string { return []string{"default"} },
	)
	var render bytes.Buffer
	line, err := editLineFull(strings.NewReader("/gr\tadd oauth\r"), &render, "uta> ", nil, 0, comp)
	if err != nil {
		t.Fatalf("editLineFull /gr<Tab>: %v", err)
	}
	if line != "/grill add oauth" {
		t.Fatalf("Tab completed line = %q, want %q", line, "/grill add oauth")
	}

	// 2. shell.go /grill dispatch + usage on empty args.
	fb := &stubGrillShellBackend{}
	var out, errw bytes.Buffer
	dispatchShellLine(context.Background(), "/grill", fb, &out, &errw)
	if !strings.Contains(errw.String(), "usage: /grill <goal>") {
		t.Errorf("empty /grill stderr = %q, want usage", errw.String())
	}

	out.Reset()
	errw.Reset()
	dispatchShellLine(context.Background(), "/grill Add OAuth2 PKCE login", fb, &out, &errw)
	if len(fb.grilledGoals) != 1 || fb.grilledGoals[0] != "Add OAuth2 PKCE login" {
		t.Fatalf("grilledGoals = %v, want [Add OAuth2 PKCE login]", fb.grilledGoals)
	}
	if !strings.Contains(out.String(), ".uta/plans/demo.md") || !strings.Contains(out.String(), "/run") {
		t.Errorf("/grill stdout missing saved path or /run hint: %q", out.String())
	}

	// 3. Real utaShell.Grill end-to-end against stub provider writes .uta/plans/<slug>.md.
	app, tmp := newTestWebApp(t)
	_ = app.Registry.Register(&s5GrillStubProvider{name: "claude"}, false)
	var shOut, shErr bytes.Buffer
	sh := &utaShell{
		app:            app,
		out:            &shOut,
		errw:           &shErr,
		stdin:          strings.NewReader("\n\nn\n"), // accept recommended defaults + decline Plan Studio
		worker:         "claude",
		workdir:        tmp,
		models:         map[string]string{},
		subtaskTimeout: 30 * time.Second,
	}
	if err := sh.Grill(context.Background(), &shOut, "Build cache layer"); err != nil {
		t.Fatalf("utaShell.Grill: %v (stderr=%s)", err, shErr.String())
	}
	expectedPath := filepath.Join(tmp, ".uta", "plans", "build-cache-layer.md")
	if _, err := os.Stat(expectedPath); err != nil {
		t.Fatalf("expected saved plan artifact %s: %v (out=%s)", expectedPath, err, shOut.String())
	}
	if !strings.Contains(shOut.String(), expectedPath) || !strings.Contains(shOut.String(), "/run "+expectedPath) {
		t.Errorf("utaShell.Grill output missing saved path and /run hint:\n%s", shOut.String())
	}
}

type s5GrillStubProvider struct {
	name string
}

func (p *s5GrillStubProvider) Name() string { return p.name }
func (p *s5GrillStubProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{Available: true, Version: "1.0"}
}
func (p *s5GrillStubProvider) RunHeadless(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	if strings.Contains(prompt, `"questions"`) {
		return provider.RunResult{
			FinalText: `{"questions":[{"id":"q1","question":"Which store?","recommended":"Redis","options":["Redis","Memory"]}]}`,
		}, nil
	}
	return provider.RunResult{
		FinalText: `{"summary":"Cache layer","constraints":["thread-safe"],"acceptance_criteria":["tests pass"],"verify_commands":["go test ./..."],"subtasks":[{"id":"s1","title":"Implement cache","prompt":"Write cache"}]}`,
	}, nil
}

type s5RaceFileProvider struct {
	name    string
	content string
}

func (p *s5RaceFileProvider) Name() string { return p.name }
func (p *s5RaceFileProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{Available: true, Version: "1.0"}
}
func (p *s5RaceFileProvider) RunHeadless(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	if err := os.WriteFile(filepath.Join(opts.Workdir, "winner.txt"), []byte(p.content), 0o644); err != nil {
		return provider.RunResult{}, err
	}
	return provider.RunResult{FinalText: "wrote winner.txt"}, nil
}

func initS5TestGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=uta-test",
			"GIT_AUTHOR_EMAIL=uta@test.local",
			"GIT_COMMITTER_NAME=uta-test",
			"GIT_COMMITTER_EMAIL=uta@test.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
}

func TestS5_ServeWeb_PickRaceWinnerAndBreakpointStartForkedRunWiring(t *testing.T) {
	app, tmp := newTestWebApp(t)
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initS5TestGitRepo(t, repoDir)
	app.ProjectRoot = repoDir

	_ = app.Registry.Register(&s5RaceFileProvider{name: "alpha", content: "ALPHA_WIN\n"}, false)
	_ = app.Registry.Register(&s5RaceFileProvider{name: "beta", content: "BETA_ALT\n"}, false)

	// 1. Run a real 2-worker tournament persisting <stateDir>/races/<id>.json.
	sup := engine.New(engine.Deps{
		Store:    app.Store,
		Blobs:    app.Blobs,
		Registry: app.Registry,
	})
	rec, err := sup.RunRace(context.Background(), engine.RaceRequest{
		Goal:          "create winner.txt",
		Workers:       []string{"alpha", "beta"},
		BaseDir:       repoDir,
		StateDir:      app.StateDir,
		WorkspacesDir: filepath.Join(tmp, "workspaces"),
		KeepWorktrees: true,
	})
	if err != nil {
		t.Fatalf("RunRace: %v", err)
	}

	// 2. Wire web server via buildWebDeps and call POST /api/races/{id}/pick.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var errOut bytes.Buffer
	webDeps := buildWebDeps(ctx, app, &errOut, "")
	if webDeps.PickRaceWinner == nil {
		t.Fatal("buildWebDeps did not wire PickRaceWinner")
	}
	if webDeps.StartForkedRun == nil {
		t.Fatal("buildWebDeps did not wire StartForkedRun")
	}

	srv := web.NewServer(webDeps)
	req := httptest.NewRequest(http.MethodPost, "/api/races/"+rec.ID+"/pick",
		strings.NewReader(`{"candidate_id":"alpha","cleanup_losers":true}`))
	req.Host = "127.0.0.1:8420"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:8420")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/races/%s/pick = %d: %s", rec.ID, w.Code, w.Body.String())
	}

	var pickResp struct {
		OK          bool   `json:"ok"`
		RaceID      string `json:"race_id"`
		CandidateID string `json:"candidate_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &pickResp); err != nil {
		t.Fatalf("decode pick resp: %v", err)
	}
	if !pickResp.OK || pickResp.CandidateID != "alpha" {
		t.Fatalf("unexpected pick response: %+v", pickResp)
	}

	// Confirm IntegrateRaceWinner actually merged alpha's file into base repo!
	got, err := os.ReadFile(filepath.Join(repoDir, "winner.txt"))
	if err != nil {
		t.Fatalf("read integrated winner.txt: %v", err)
	}
	if string(got) != "ALPHA_WIN\n" {
		t.Fatalf("winner.txt = %q, want ALPHA_WIN", string(got))
	}

	// 3. Verify ConfigureRun attaches Hooks manager cleanly on RunRequest.
	runReq := engine.RunRequest{Goal: "web hooks test", WorkerName: "alpha", Workdir: repoDir}
	bus := trajectory.NewBus()
	defer bus.Shutdown()
	cleanup, err := webDeps.ConfigureRun(ctx, &runReq, web.RunConfigOptions{
		Bus:      bus,
		Recorder: trajectory.NewRecorder(app.Store),
		Workdir:  repoDir,
		ErrOut:   &errOut,
	})
	if err != nil {
		t.Fatalf("ConfigureRun: %v", err)
	}
	defer cleanup()
	if runReq.Hooks == nil {
		t.Errorf("expected ConfigureRun to attach Hooks manager onto RunRequest")
	}
}
