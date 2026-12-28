package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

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

type scriptEvalProvider struct {
	name          string
	mu            sync.Mutex
	workerAnswer  string
	workerCents   int64
	workerUSD     float64
	judgeResponse string
	judgeCalls    int
	workerCalls   int
}

func (p *scriptEvalProvider) Name() string { return p.name }
func (p *scriptEvalProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{Available: true}
}
func (p *scriptEvalProvider) RunHeadless(_ context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if opts.Role == provider.RoleJudge {
		p.judgeCalls++
		return provider.RunResult{FinalText: p.judgeResponse}, nil
	}
	if opts.Role == provider.RolePlanner {
		return provider.RunResult{
			FinalText: `{"subtasks":[{"id":"s1","title":"answer","prompt":"answer the goal"}]}`,
		}, nil
	}
	p.workerCalls++
	return provider.RunResult{
		SessionID:      "stub-sess",
		FinalText:      p.workerAnswer,
		TokensIn:       120,
		TokensOut:      80,
		ApproxUSDCents: p.workerCents,
		ExactUSD:       p.workerUSD,
	}, nil
}

func execEvalWithApp(t *testing.T, app *App, opts evalCmdOptions) (string, string, error) {
	t.Helper()
	cmd := &cobra.Command{Use: "eval"}
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetContext(context.Background())
	err := runEvalWithApp(cmd, app, opts)
	return out.String(), errBuf.String(), err
}

func TestEvalCLI_TrialsJudgeBaselineAndMarkdown(t *testing.T) {
	app := newPreambleTestApp(t)
	prov := &scriptEvalProvider{
		name:          "evalfake",
		workerAnswer:  "verified architecture response",
		workerCents:   2,
		workerUSD:     0.02,
		judgeResponse: `{"score": 0.90, "passed": true, "rationale": "clear and accurate"}`,
	}
	if err := app.Registry.Register(prov, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	suitePath := filepath.Join(t.TempDir(), "suite.yaml")
	suiteYAML := `
version: 1
name: cli-ci-eval
workers: [evalfake]
cases:
  - name: arch-check
    goal: explain architecture
    assert:
      contains: ["architecture"]
      judge:
        rubric: "Accurate architecture summary"
        min_score: 0.75
`
	if err := os.WriteFile(suitePath, []byte(suiteYAML), 0o644); err != nil {
		t.Fatalf("write suite: %v", err)
	}

	// 1. Run baseline with --trials 2 --format json.
	baseJSON, _, err := execEvalWithApp(t, app, evalCmdOptions{
		suiteFile: suitePath,
		worker:    "evalfake",
		format:    "json",
		trials:    2,
	})
	if err != nil {
		t.Fatalf("baseline eval failed: %v", err)
	}
	var baseReport eval.Report
	if err := json.Unmarshal([]byte(baseJSON), &baseReport); err != nil {
		t.Fatalf("unmarshal baseline report: %v\n%s", err, baseJSON)
	}
	if baseReport.Passed != 1 || baseReport.Failed != 0 || baseReport.Trials != 2 {
		t.Fatalf("unexpected baseline report: %+v", baseReport)
	}
	if baseReport.PassAtK != 1.0 || baseReport.PassPowK != 1.0 {
		t.Errorf("expected pass@2=1 pass^2=1, got %v / %v", baseReport.PassAtK, baseReport.PassPowK)
	}
	if prov.judgeCalls != 2 {
		t.Errorf("judgeCalls = %d, want 2 (one per trial)", prov.judgeCalls)
	}

	baselineFile := filepath.Join(t.TempDir(), "baseline.json")
	if err := os.WriteFile(baselineFile, []byte(baseJSON), 0o644); err != nil {
		t.Fatalf("write baseline.json: %v", err)
	}

	// 2. Regression run (judge rejects) with --baseline and --format markdown -> exit code 5.
	prov.judgeResponse = `{"score": 0.40, "passed": false, "rationale": "missing detail"}`
	mdOut, _, err := execEvalWithApp(t, app, evalCmdOptions{
		suiteFile:    suitePath,
		worker:       "evalfake",
		format:       "markdown",
		baselinePath: baselineFile,
		trials:       2,
	})
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != 5 {
		t.Fatalf("expected exit code 5 on regression, got %v", err)
	}
	for _, want := range []string{
		"## Eval Report: `cli-ci-eval` (FAIL)",
		"### Baseline Diff (REGRESSION)",
		"REGRESSED (PASS -> FAIL)",
	} {
		if !strings.Contains(mdOut, want) {
			t.Errorf("markdown regression output missing %q:\n%s", want, mdOut)
		}
	}

	// 3. Passing run with +100% cost increase exceeds --max-cost-delta 15 -> exit code 5.
	prov.judgeResponse = `{"score": 0.95, "passed": true, "rationale": "great"}`
	prov.workerCents = 4
	prov.workerUSD = 0.04
	mdCostOut, _, err := execEvalWithApp(t, app, evalCmdOptions{
		suiteFile:    suitePath,
		worker:       "evalfake",
		format:       "markdown",
		baselinePath: baselineFile,
		maxCostDelta: 15,
		trials:       2,
	})
	if !errors.As(err, &exitErr) || exitErr.code != 5 {
		t.Fatalf("expected exit code 5 on cost delta failure, got %v", err)
	}
	if !strings.Contains(mdCostOut, "--max-cost-delta 15.0%") {
		t.Errorf("expected cost delta failure detail in markdown:\n%s", mdCostOut)
	}

	// 4. Same run with generous --max-cost-delta 200 and --format json -> exit 0 with diff embedded.
	jsonDiffOut, _, err := execEvalWithApp(t, app, evalCmdOptions{
		suiteFile:    suitePath,
		worker:       "evalfake",
		format:       "json",
		baselinePath: baselineFile,
		maxCostDelta: 200,
		trials:       2,
	})
	if err != nil {
		t.Fatalf("expected pass under generous cost threshold, got %v", err)
	}
	var withDiff struct {
		eval.Report
		Diff *eval.DiffResult `json:"diff"`
	}
	if err := json.Unmarshal([]byte(jsonDiffOut), &withDiff); err != nil {
		t.Fatalf("unmarshal json+diff: %v", err)
	}
	if withDiff.Diff == nil || !withDiff.Diff.Passed || withDiff.Diff.Regressions != 0 {
		t.Fatalf("unexpected embedded diff: %+v", withDiff.Diff)
	}
}

func TestEvalCLI_FlagValidation(t *testing.T) {
	if _, _, err := runEvalCmd(t, "--format", "xml"); err == nil || !strings.Contains(err.Error(), "unknown format") {
		t.Errorf("expected unknown format error, got %v", err)
	}
	if _, _, err := runEvalCmd(t, "--trials", "-1"); err == nil || !strings.Contains(err.Error(), "--trials") {
		t.Errorf("expected negative --trials error, got %v", err)
	}
	if _, _, err := runEvalCmd(t, "--max-cost-delta", "-5"); err == nil || !strings.Contains(err.Error(), "--max-cost-delta") {
		t.Errorf("expected negative --max-cost-delta error, got %v", err)
	}
}
