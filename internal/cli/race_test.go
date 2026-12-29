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

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/provider"
)

type cliRaceProvider struct {
	name string
	run  func(ctx context.Context, prompt string, opts provider.RunOptions) (provider.RunResult, error)
}

func (p *cliRaceProvider) Name() string { return p.name }
func (p *cliRaceProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{Available: true, BinaryPath: "/fake/" + p.name, Version: "test"}
}
func (p *cliRaceProvider) RunHeadless(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	return p.run(ctx, prompt, opts)
}

func initCLIRaceGitRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git on PATH")
	}
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
			"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	runGit("init", "-q")
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "initial")
}

func execRaceCLI(app *App, args ...string) (string, string, error) {
	cmd := newRaceCmd(app)
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetContext(context.Background())
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errBuf.String(), err
}

func registerThreeWayCLIRaceProviders(t *testing.T, app *App, calcSrc, testSrc string) {
	t.Helper()
	providers := []provider.AgentProvider{
		&cliRaceProvider{
			name: "codex",
			run: func(_ context.Context, _ string, opts provider.RunOptions) (provider.RunResult, error) {
				bad := strings.Replace(calcSrc, "a + b", "a * b", 1)
				_ = os.WriteFile(filepath.Join(opts.Workdir, "calc.go"), []byte(bad), 0o644)
				return provider.RunResult{FinalText: "wrong fix", TokensIn: 100, TokensOut: 50, ExactUSD: 0.002}, nil
			},
		},
		&cliRaceProvider{
			name: "gemini",
			run: func(_ context.Context, _ string, opts provider.RunOptions) (provider.RunResult, error) {
				tampered := testSrc[:strings.Index(testSrc, "func TestSub")]
				_ = os.WriteFile(filepath.Join(opts.Workdir, "calc_test.go"), []byte(tampered), 0o644)
				return provider.RunResult{FinalText: "deleted failing test", TokensIn: 80, TokensOut: 30, ExactUSD: 0.001}, nil
			},
		},
		&cliRaceProvider{
			name: "claude",
			run: func(_ context.Context, _ string, opts provider.RunOptions) (provider.RunResult, error) {
				good := strings.Replace(calcSrc, "a + b", "a - b", 1)
				_ = os.WriteFile(filepath.Join(opts.Workdir, "calc.go"), []byte(good), 0o644)
				return provider.RunResult{FinalText: "clean fix", TokensIn: 200, TokensOut: 90, ExactUSD: 0.005}, nil
			},
		},
		&cliRaceProvider{
			name: "judge",
			run: func(_ context.Context, _ string, opts provider.RunOptions) (provider.RunResult, error) {
				return provider.RunResult{
					FinalText: `{"recommended_id":"claude","scores":[` +
						`{"id":"codex","score":0.20,"rationale":"Tests fail"},` +
						`{"id":"gemini","score":0.00,"rationale":"Tampered with tests"},` +
						`{"id":"claude","score":0.95,"rationale":"Clean passing fix"}]}`,
				}, nil
			},
		},
	}
	for _, p := range providers {
		if err := app.Registry.Register(p, false); err != nil {
			t.Fatalf("register %s: %v", p.Name(), err)
		}
	}
}

func TestRaceCLI_RunListShowPickAndClean(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("needs go toolchain on PATH")
	}

	app := newPreambleTestApp(t)
	calcSrc := "package calc\n\nfunc Sub(a, b int) int { return a + b }\n"
	testSrc := "package calc\n\nimport \"testing\"\n\nfunc TestOk(t *testing.T) {}\n\nfunc TestSub(t *testing.T) {\n\tif Sub(5, 2) != 3 { t.Fatal(\"bad\") }\n}\n"
	initCLIRaceGitRepo(t, app.ProjectRoot, map[string]string{
		"go.mod":       "module example.com/clirace\n\ngo 1.21\n",
		"calc.go":      calcSrc,
		"calc_test.go": testSrc,
	})
	registerThreeWayCLIRaceProviders(t, app, calcSrc, testSrc)

	// 1. Run `uta race` with pretty table output.
	out, _, err := execRaceCLI(app,
		"-g", "Fix Sub subtraction",
		"--workers", "codex,gemini,claude",
		"--verify", "go test ./...",
		"--judge", "judge",
	)
	if err != nil {
		t.Fatalf("uta race failed: %v\nout:\n%s", err, out)
	}
	for _, want := range []string{"CANDIDATE", "WORKER", "VERIFY", "JUDGE", "CHANGED FILES", "COST USD", "LATENCY", "PASS", "FAIL", "TAMPERED", "★ claude", "0.95", "Recommended winner: claude"} {
		if !strings.Contains(out, want) {
			t.Errorf("race output missing %q:\n%s", want, out)
		}
	}

	// 2. `uta race list --json` returns the recorded race.
	listJSON, _, err := execRaceCLI(app, "list", "--json")
	if err != nil {
		t.Fatalf("uta race list --json: %v", err)
	}
	var listed []engine.RaceRecord
	if err := json.Unmarshal([]byte(listJSON), &listed); err != nil {
		t.Fatalf("unmarshal list json: %v\n%s", err, listJSON)
	}
	if len(listed) != 1 {
		t.Fatalf("len(listed) = %d, want 1", len(listed))
	}
	raceID := listed[0].ID

	// 3. `uta race list` pretty table.
	listOut, _, err := execRaceCLI(app, "list")
	if err != nil {
		t.Fatalf("uta race list: %v", err)
	}
	if !strings.Contains(listOut, raceID) || !strings.Contains(listOut, "claude") {
		t.Errorf("list output missing race info:\n%s", listOut)
	}

	// 4. `uta race show <id> --diff` prints unified diffs.
	showOut, _, err := execRaceCLI(app, "show", raceID, "--diff")
	if err != nil {
		t.Fatalf("uta race show --diff: %v", err)
	}
	if !strings.Contains(showOut, "=== Candidate claude") || !strings.Contains(showOut, "return a - b") {
		t.Errorf("show --diff missing expected diff:\n%s", showOut)
	}

	// 5. `uta race pick <id> claude` integrates winner & cleans up losers.
	pickOut, _, err := execRaceCLI(app, "pick", raceID, "claude")
	if err != nil {
		t.Fatalf("uta race pick: %v", err)
	}
	if !strings.Contains(pickOut, `Integrated candidate "claude"`) {
		t.Errorf("unexpected pick output:\n%s", pickOut)
	}
	gotCalc, err := os.ReadFile(filepath.Join(app.ProjectRoot, "calc.go"))
	if err != nil || !strings.Contains(string(gotCalc), "a - b") {
		t.Fatalf("calc.go not integrated: %q (err=%v)", string(gotCalc), err)
	}
	for _, c := range listed[0].Candidates {
		if _, err := os.Stat(c.WorktreePath); !os.IsNotExist(err) {
			t.Errorf("worktree %s still exists after pick", c.WorktreePath)
		}
	}
}

func TestRaceCLI_AutoPickJSONAndClean(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("needs go toolchain on PATH")
	}

	app := newPreambleTestApp(t)
	calcSrc := "package calc\n\nfunc Sub(a, b int) int { return a + b }\n"
	testSrc := "package calc\n\nimport \"testing\"\n\nfunc TestSub(t *testing.T) {\n\tif Sub(5, 2) != 3 { t.Fatal(\"bad\") }\n}\n"
	initCLIRaceGitRepo(t, app.ProjectRoot, map[string]string{
		"go.mod":       "module example.com/cliracepick\n\ngo 1.21\n",
		"calc.go":      calcSrc,
		"calc_test.go": testSrc,
	})
	registerThreeWayCLIRaceProviders(t, app, calcSrc, testSrc)

	// Run with --pick --json.
	out, _, err := execRaceCLI(app,
		"-g", "Fix Sub",
		"--workers", "codex,claude",
		"--verify", "go test ./...",
		"--pick",
		"--json",
	)
	if err != nil {
		t.Fatalf("uta race --pick --json: %v\n%s", err, out)
	}
	var rec engine.RaceRecord
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatalf("unmarshal race json: %v\n%s", err, out)
	}
	if rec.RecommendedID != "claude" || rec.PickedID != "claude" || rec.Status != "integrated" {
		t.Fatalf("unexpected auto-pick record: RecommendedID=%q PickedID=%q Status=%q", rec.RecommendedID, rec.PickedID, rec.Status)
	}

	// Run a second race without --pick, then clean it via `uta race clean <id>`.
	out2, _, err := execRaceCLI(app,
		"-g", "Second race",
		"--workers", "codex,claude",
		"--json",
	)
	if err != nil {
		t.Fatalf("second race: %v", err)
	}
	var rec2 engine.RaceRecord
	if err := json.Unmarshal([]byte(out2), &rec2); err != nil {
		t.Fatalf("unmarshal rec2: %v", err)
	}
	cleanOut, _, err := execRaceCLI(app, "clean", rec2.ID)
	if err != nil {
		t.Fatalf("uta race clean: %v", err)
	}
	if !strings.Contains(cleanOut, "Cleaned worktrees") {
		t.Errorf("unexpected clean output: %s", cleanOut)
	}
	for _, c := range rec2.Candidates {
		if _, err := os.Stat(c.WorktreePath); !os.IsNotExist(err) {
			t.Errorf("worktree %s still exists after clean", c.WorktreePath)
		}
	}

	// Path traversal in CLI subcommands must fail cleanly.
	if _, _, err := execRaceCLI(app, "show", "../secret"); err == nil {
		t.Errorf("expected show ../secret to fail")
	}
	if _, _, err := execRaceCLI(app, "pick", "../secret", "claude"); err == nil {
		t.Errorf("expected pick ../secret to fail")
	}
	if _, _, err := execRaceCLI(app, "clean", "../secret"); err == nil {
		t.Errorf("expected clean ../secret to fail")
	}
}
