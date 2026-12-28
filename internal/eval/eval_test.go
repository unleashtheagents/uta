package eval

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/sandbox"
)

func writeSuite(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "evals.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write suite: %v", err)
	}
	return path
}

const validSuite = `
version: 1
name: smoke
workers: [claude, gemini]
defaults:
  timeout: 5m
cases:
  - name: summarize
    goal: summarize this repo
    assert:
      contains: ["repo"]
      min_chars: 20
  - name: pinned-worker
    goal: count to three
    workers: [gemini]
    assert:
      contains: ["three"]
`

func TestLoadSuite_Valid(t *testing.T) {
	s, err := LoadSuite(writeSuite(t, validSuite))
	if err != nil {
		t.Fatalf("LoadSuite: %v", err)
	}
	if s.Name != "smoke" || len(s.Cases) != 2 {
		t.Errorf("suite = %+v", s)
	}
	if s.Cases[0].Assert.MinChars != 20 {
		t.Errorf("min_chars = %d", s.Cases[0].Assert.MinChars)
	}
}

func TestLoadSuite_Invalid(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"no-cases", "version: 1\nname: x\ncases: []\n", "no cases"},
		{"missing-goal", "cases:\n  - name: a\n    assert: {min_chars: 1}\n", "goal is required"},
		{"missing-name", "cases:\n  - goal: g\n    assert: {min_chars: 1}\n", "name is required"},
		{"no-assertions", "cases:\n  - name: a\n    goal: g\n", "at least one assertion"},
		{"duplicate-names", "cases:\n  - {name: a, goal: g, assert: {min_chars: 1}}\n  - {name: a, goal: h, assert: {min_chars: 1}}\n", "duplicate"},
		{"unknown-field", "cases:\n  - name: a\n    goal: g\n    asserts: {min_chars: 1}\n", "field asserts not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadSuite(writeSuite(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestRunSuite_MatrixAndGrading(t *testing.T) {
	s, err := LoadSuite(writeSuite(t, validSuite))
	if err != nil {
		t.Fatalf("LoadSuite: %v", err)
	}
	var ran []string
	run := func(_ context.Context, c Case, worker string) RunOutcome {
		ran = append(ran, c.Name+"/"+worker)
		switch c.Name {
		case "summarize":
			return RunOutcome{
				SessionID: "sess-" + worker, Status: "completed",
				FinalAnswer: "This repo orchestrates agents across providers.",
			}
		default:
			return RunOutcome{Status: "completed", FinalAnswer: "one two three"}
		}
	}
	rep := RunSuite(context.Background(), s, "", run, nil)

	// summarize × (claude, gemini) + pinned-worker × (gemini) = 3 cells.
	if len(rep.Cells) != 3 {
		t.Fatalf("cells = %d (%v), want 3", len(rep.Cells), ran)
	}
	if rep.Failed != 0 || rep.Passed != 3 {
		t.Errorf("passed=%d failed=%d, want 3/0: %+v", rep.Passed, rep.Failed, rep.Cells)
	}
	wantRan := []string{"summarize/claude", "summarize/gemini", "pinned-worker/gemini"}
	for i, w := range wantRan {
		if ran[i] != w {
			t.Errorf("ran[%d] = %s, want %s", i, ran[i], w)
		}
	}
}

func TestGrade_FailureModes(t *testing.T) {
	base := Case{
		Name: "c", Goal: "g",
		Assert: Assertions{
			Contains:    []string{"needle"},
			NotContains: []string{"forbidden"},
			MinChars:    10,
			MaxUSDCents: 50,
			MaxTokens:   1000,
		},
	}

	t.Run("all-pass", func(t *testing.T) {
		checks := grade(base, RunOutcome{
			Status: "completed", FinalAnswer: "here is the needle in plain sight",
			TokensIn: 400, TokensOut: 100, USDCents: 12,
		})
		for _, c := range checks {
			if !c.Passed {
				t.Errorf("check %s failed: %s", c.Name, c.Detail)
			}
		}
	})

	t.Run("missing-contains", func(t *testing.T) {
		checks := grade(base, RunOutcome{Status: "completed", FinalAnswer: "nothing relevant here at all"})
		if !hasFailedCheck(checks, "contains:needle") {
			t.Errorf("expected contains failure: %+v", checks)
		}
	})

	t.Run("forbidden-present", func(t *testing.T) {
		checks := grade(base, RunOutcome{Status: "completed", FinalAnswer: "the needle and the FORBIDDEN word"})
		if !hasFailedCheck(checks, "not_contains:forbidden") {
			t.Errorf("expected not_contains failure (case-insensitive): %+v", checks)
		}
	})

	t.Run("over-budget", func(t *testing.T) {
		checks := grade(base, RunOutcome{
			Status: "completed", FinalAnswer: "the needle is here today",
			USDCents: 51, TokensIn: 900, TokensOut: 200,
		})
		if !hasFailedCheck(checks, "max_usd_cents") || !hasFailedCheck(checks, "max_tokens") {
			t.Errorf("expected budget failures: %+v", checks)
		}
	})

	t.Run("run-error-short-circuits", func(t *testing.T) {
		checks := grade(base, RunOutcome{Err: errors.New("provider exploded")})
		if len(checks) != 1 || checks[0].Passed {
			t.Errorf("errored run must yield exactly one failed check: %+v", checks)
		}
	})

	t.Run("wrong-status", func(t *testing.T) {
		checks := grade(base, RunOutcome{Status: "partial", FinalAnswer: "the needle is here today"})
		if !hasFailedCheck(checks, "status") {
			t.Errorf("expected status failure: %+v", checks)
		}
	})
}

func TestGrade_GateCommand(t *testing.T) {
	c := Case{
		Name: "g", Goal: "g",
		Assert: Assertions{Gate: `grep -q "magic" || exit 1`},
	}
	checks := grade(c, RunOutcome{Status: "completed", FinalAnswer: "the magic word"})
	if !allPassed(checks) {
		t.Errorf("gate should pass on stdin match: %+v", checks)
	}
	checks = grade(c, RunOutcome{Status: "completed", FinalAnswer: "nothing here"})
	if !hasFailedCheck(checks, "gate") {
		t.Errorf("gate should fail without match: %+v", checks)
	}
}

func hasFailedCheck(checks []CheckResult, name string) bool {
	for _, c := range checks {
		if c.Name == name && !c.Passed {
			return true
		}
	}
	return false
}

func allPassed(checks []CheckResult) bool {
	for _, c := range checks {
		if !c.Passed {
			return false
		}
	}
	return true
}

func TestRunGate_ScrubsSecretEnvAndKeepsAnswer(t *testing.T) {
	prev := sandbox.Current()
	sandbox.SetCurrent(nil)
	t.Cleanup(func() { sandbox.SetCurrent(prev) })

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-top-secret-1234567890")
	t.Setenv("OPENAI_API_KEY", "sk-openai-top-secret-1234567890")
	t.Setenv("GITHUB_TOKEN", "ghp_secret_token_1234567890")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret-value")
	t.Setenv("UTA_WEB_TOKEN", "web-secret-token")
	t.Setenv("SAFE_EVAL_MARKER", "visible-safe-val")

	c := Case{
		Name:    "secret-check",
		Goal:    "verify gate env scrubbing",
		Workdir: t.TempDir(),
		Assert: Assertions{
			Gate: `
set -eu
test -z "${ANTHROPIC_API_KEY:-}" || { echo "leaked ANTHROPIC_API_KEY"; exit 1; }
test -z "${OPENAI_API_KEY:-}" || { echo "leaked OPENAI_API_KEY"; exit 1; }
test -z "${GITHUB_TOKEN:-}" || { echo "leaked GITHUB_TOKEN"; exit 1; }
test -z "${AWS_SECRET_ACCESS_KEY:-}" || { echo "leaked AWS_SECRET_ACCESS_KEY"; exit 1; }
test -z "${UTA_WEB_TOKEN:-}" || { echo "leaked UTA_WEB_TOKEN"; exit 1; }
test "${UTA_EVAL_ANSWER:-}" = "expected eval answer" || { echo "bad UTA_EVAL_ANSWER=${UTA_EVAL_ANSWER:-}"; exit 1; }
test "${SAFE_EVAL_MARKER:-}" = "visible-safe-val" || { echo "missing SAFE_EVAL_MARKER"; exit 1; }
stdin_val="$(cat)"
test "$stdin_val" = "expected eval answer" || { echo "bad stdin=$stdin_val"; exit 1; }
`,
		},
	}

	checks := grade(c, RunOutcome{Status: "completed", FinalAnswer: "expected eval answer"})
	if !allPassed(checks) {
		t.Fatalf("expected scrubbed gate to pass, got %+v", checks)
	}
}

func TestRunGate_RoutesThroughCurrentSandbox(t *testing.T) {
	prev := sandbox.Current()
	t.Cleanup(func() { sandbox.SetCurrent(prev) })

	work := t.TempDir()
	home := t.TempDir()
	sb := sandbox.New(sandbox.Options{
		Mode:     sandbox.ModeAuto,
		UTAHome:  home,
		StateDir: filepath.Join(work, ".uta"),
	})
	t.Cleanup(sb.Close)
	sandbox.SetCurrent(sb)

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-sandbox-secret-9999")
	t.Setenv("OPENAI_API_KEY", "sk-openai-sandbox-secret-9999")

	c := Case{
		Name:    "sandboxed-gate",
		Goal:    "run gate under sandbox.Current()",
		Workdir: work,
		Assert: Assertions{
			Gate: `
test -z "${ANTHROPIC_API_KEY:-}" && test -z "${OPENAI_API_KEY:-}" && test "${UTA_EVAL_ANSWER:-}" = "sandbox-ok"
`,
		},
	}
	checks := grade(c, RunOutcome{Status: "completed", FinalAnswer: "sandbox-ok"})
	if !allPassed(checks) {
		t.Fatalf("expected sandboxed gate to pass, got %+v", checks)
	}

	// Verify fail-closed when sandbox rules are unreadable (Checks() returns true
	// and sb.Shell() fails rather than bypassing the sandbox).
	badWork := t.TempDir()
	if err := os.MkdirAll(filepath.Join(badWork, ".uta"), 0o755); err != nil {
		t.Fatalf("mkdir .uta: %v", err)
	}
	if err := os.WriteFile(filepath.Join(badWork, ".uta", "sandbox.yaml"), []byte("mode: [invalid\n"), 0o644); err != nil {
		t.Fatalf("write bad sandbox.yaml: %v", err)
	}
	badCase := Case{
		Name:    "sandbox-fail-closed",
		Goal:    "fail closed on invalid sandbox rules",
		Workdir: badWork,
		Assert:  Assertions{Gate: "true"},
	}
	badChecks := grade(badCase, RunOutcome{Status: "completed", FinalAnswer: "ok"})
	if !hasFailedCheck(badChecks, "gate") {
		t.Fatalf("expected broken sandbox rules to fail gate closed, got %+v", badChecks)
	}
}

func TestLoadSuite_JudgeAndRunsValidation(t *testing.T) {
	validYAML := `
version: 1
name: judge-suite
runs: 3
cases:
  - name: judged-only
    goal: explain OTLP
    runs: 2
    assert:
      judge:
        rubric: "Clearly explains OTLP/JSON span structure"
        min_score: 0.8
        provider: claude
        model: claude-sonnet-4-5
`
	s, err := LoadSuite(writeSuite(t, validYAML))
	if err != nil {
		t.Fatalf("LoadSuite valid judge/runs: %v", err)
	}
	if s.Runs != 3 || s.Cases[0].Runs != 2 {
		t.Fatalf("runs mismatch: suite=%d case=%d", s.Runs, s.Cases[0].Runs)
	}
	if s.Cases[0].Assert.Judge == nil || s.Cases[0].Assert.Judge.EffectiveMinScore() != 0.8 {
		t.Fatalf("judge assertion = %+v", s.Cases[0].Assert.Judge)
	}

	badCases := []struct {
		name string
		body string
		want string
	}{
		{"empty-rubric", "cases:\n  - name: a\n    goal: g\n    assert:\n      judge: {min_score: 0.8}\n", "judge.rubric is required"},
		{"score-over-one", "cases:\n  - name: a\n    goal: g\n    assert:\n      judge: {rubric: r, min_score: 1.5}\n", "min_score"},
		{"score-negative", "cases:\n  - name: a\n    goal: g\n    assert:\n      judge: {rubric: r, min_score: -0.1}\n", "min_score"},
		{"negative-suite-runs", "runs: -1\ncases:\n  - name: a\n    goal: g\n    assert: {min_chars: 1}\n", "runs must be >= 0"},
		{"negative-case-runs", "cases:\n  - name: a\n    goal: g\n    runs: -2\n    assert: {min_chars: 1}\n", "runs must be >= 0"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadSuite(writeSuite(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestGrade_LLMJudge_FakeJudgeFunc(t *testing.T) {
	c := Case{
		Name: "quality",
		Goal: "summarize the architecture",
		Assert: Assertions{
			Judge: &JudgeAssertion{
				Rubric: "Must cover supervisor, bus, and store",
			},
		},
	}

	t.Run("passes-above-default-threshold", func(t *testing.T) {
		judge := func(_ context.Context, _ Case, _ RunOutcome, _ JudgeAssertion) (JudgeVerdict, error) {
			return JudgeVerdict{Score: 0.85, Passed: true, Rationale: "Covers all three components accurately."}, nil
		}
		checks := gradeWithJudge(context.Background(), c, RunOutcome{Status: "completed", FinalAnswer: "Supervisor, bus, store."}, judge)
		if !allPassed(checks) {
			t.Fatalf("expected judge pass, got %+v", checks)
		}
		jch := checks[len(checks)-1]
		if jch.Name != "judge" || jch.Score == nil || *jch.Score != 0.85 {
			t.Fatalf("unexpected judge check: %+v", jch)
		}
		if !strings.Contains(jch.Rationale, "three components") {
			t.Errorf("missing rationale: %+v", jch)
		}
	})

	t.Run("fails-below-min-score-even-if-judge-passed-true", func(t *testing.T) {
		judge := func(_ context.Context, _ Case, _ RunOutcome, _ JudgeAssertion) (JudgeVerdict, error) {
			return JudgeVerdict{Score: 0.65, Passed: true, Rationale: "Missing store details"}, nil
		}
		checks := gradeWithJudge(context.Background(), c, RunOutcome{Status: "completed", FinalAnswer: "Supervisor and bus"}, judge)
		if !hasFailedCheck(checks, "judge") {
			t.Fatalf("expected judge failure below default 0.7 threshold: %+v", checks)
		}
	})

	t.Run("fails-when-judge-passed-false", func(t *testing.T) {
		judge := func(_ context.Context, _ Case, _ RunOutcome, _ JudgeAssertion) (JudgeVerdict, error) {
			return JudgeVerdict{Score: 0.75, Passed: false, Rationale: "Critical inaccuracy"}, nil
		}
		checks := gradeWithJudge(context.Background(), c, RunOutcome{Status: "completed", FinalAnswer: "answer"}, judge)
		if !hasFailedCheck(checks, "judge") {
			t.Fatalf("expected judge failure when verdict.Passed=false: %+v", checks)
		}
	})

	t.Run("fails-closed-without-judge", func(t *testing.T) {
		checks := gradeWithJudge(context.Background(), c, RunOutcome{Status: "completed", FinalAnswer: "answer"}, nil)
		if !hasFailedCheck(checks, "judge") {
			t.Fatalf("expected missing judge to fail closed: %+v", checks)
		}
	})

	t.Run("fails-on-judge-error", func(t *testing.T) {
		judge := func(_ context.Context, _ Case, _ RunOutcome, _ JudgeAssertion) (JudgeVerdict, error) {
			return JudgeVerdict{}, errors.New("rate limited")
		}
		checks := gradeWithJudge(context.Background(), c, RunOutcome{Status: "completed", FinalAnswer: "answer"}, judge)
		if !hasFailedCheck(checks, "judge") {
			t.Fatalf("expected judge error to fail check: %+v", checks)
		}
	})
}

type fakeJudgeProvider struct {
	name      string
	response  string
	err       error
	lastOpts  provider.RunOptions
	lastInput string
}

func (f *fakeJudgeProvider) Name() string                       { return f.name }
func (f *fakeJudgeProvider) Detect(context.Context) provider.Detection { return provider.Detection{Available: true} }
func (f *fakeJudgeProvider) ModelEnvVar() string                { return "FAKE_MODEL" }
func (f *fakeJudgeProvider) ResolveModel(spec string) string    { return "resolved/" + spec }
func (f *fakeJudgeProvider) RunHeadless(_ context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	f.lastInput = prompt
	f.lastOpts = opts
	if events != nil {
		events <- provider.Event{Kind: provider.EventAssistantText, Timestamp: time.Now(), Payload: json.RawMessage(`{"text":"judging"}`)}
	}
	if f.err != nil {
		return provider.RunResult{}, f.err
	}
	return provider.RunResult{FinalText: f.response}, nil
}

type mapResolver map[string]provider.AgentProvider

func (m mapResolver) Get(name string) (provider.AgentProvider, bool) {
	p, ok := m[name]
	return p, ok
}

func TestNewProviderJudge_UsesRoleJudgeAndStrictJSON(t *testing.T) {
	fp := &fakeJudgeProvider{
		name:     "judge-prov",
		response: "```json\n{\"score\": 0.92, \"passed\": true, \"rationale\": \"thorough and accurate\"}\n```",
	}
	judge := NewProviderJudge(mapResolver{"judge-prov": fp}, "fallback", "/tmp/work", []string{"BASE=1"})
	verdict, err := judge(context.Background(),
		Case{Name: "c1", Goal: "write tests"},
		RunOutcome{Worker: "worker-a", FinalAnswer: "tests added"},
		JudgeAssertion{Rubric: "checks edge cases", MinScore: 0.8, Provider: "judge-prov", Model: "ultra"},
	)
	if err != nil {
		t.Fatalf("NewProviderJudge: %v", err)
	}
	if verdict.Score != 0.92 || !verdict.Passed || verdict.Rationale != "thorough and accurate" {
		t.Fatalf("unexpected verdict: %+v", verdict)
	}
	if fp.lastOpts.Role != provider.RoleJudge {
		t.Errorf("Role = %q, want %q", fp.lastOpts.Role, provider.RoleJudge)
	}
	if !strings.Contains(fp.lastInput, "checks edge cases") || !strings.Contains(fp.lastInput, "tests added") {
		t.Errorf("judge prompt missing rubric or answer: %s", fp.lastInput)
	}
	foundModelEnv := false
	for _, kv := range fp.lastOpts.Env {
		if kv == "FAKE_MODEL=resolved/ultra" {
			foundModelEnv = true
		}
	}
	if !foundModelEnv {
		t.Errorf("expected ModelSelector env FAKE_MODEL=resolved/ultra, got %v", fp.lastOpts.Env)
	}

	// Malformed JSON / missing required fields fail strictly.
	for _, bad := range []string{
		"not json at all",
		`{"passed": true, "rationale": "no score"}`,
		`{"score": 0.9, "rationale": "no passed"}`,
		`{"score": 1.2, "passed": true, "rationale": "out of range"}`,
	} {
		if _, err := ParseJudgeVerdict(bad); err == nil {
			t.Errorf("expected ParseJudgeVerdict(%q) to fail", bad)
		}
	}
}

func TestPassAtKAndPassPowKMath(t *testing.T) {
	approx := func(got, want float64) bool { return math.Abs(got-want) < 1e-9 }

	if got := PassAtK(5, 1, 2); !approx(got, 0.4) {
		t.Errorf("PassAtK(5,1,2) = %v, want 0.4", got)
	}
	if got := PassAtK(5, 2, 2); !approx(got, 0.7) {
		t.Errorf("PassAtK(5,2,2) = %v, want 0.7", got)
	}
	if got := PassAtK(3, 1, 3); !approx(got, 1.0) {
		t.Errorf("PassAtK(3,1,3) = %v, want 1.0", got)
	}
	if got := PassAtK(3, 0, 3); !approx(got, 0.0) {
		t.Errorf("PassAtK(3,0,3) = %v, want 0.0", got)
	}
	if got := PassPowK(3, 3, 3); !approx(got, 1.0) {
		t.Errorf("PassPowK(3,3,3) = %v, want 1.0", got)
	}
	if got := PassPowK(3, 2, 3); !approx(got, 0.0) {
		t.Errorf("PassPowK(3,2,3) = %v, want 0.0", got)
	}
	if got := PassPowK(5, 4, 2); !approx(got, 0.6) {
		t.Errorf("PassPowK(5,4,2) = %v, want 0.6", got)
	}
}

func TestRunSuiteWithOptions_MultiTrialMetrics(t *testing.T) {
	suite := &Suite{
		Name: "reliability",
		Runs: 3,
		Cases: []Case{
			{
				Name:   "flaky-case",
				Goal:   "be consistent",
				Assert: Assertions{Contains: []string{"ok"}},
			},
			{
				Name:   "solid-case",
				Goal:   "always pass",
				Assert: Assertions{Contains: []string{"ok"}},
			},
		},
	}

	flakyAttempt := 0
	run := func(_ context.Context, c Case, _ string) RunOutcome {
		time.Sleep(2 * time.Millisecond)
		if c.Name == "flaky-case" {
			flakyAttempt++
			if flakyAttempt == 2 {
				return RunOutcome{SessionID: "flaky-2", Status: "completed", FinalAnswer: "bad", TokensIn: 100, TokensOut: 50, USDCents: 2}
			}
			return RunOutcome{SessionID: "flaky-ok", Status: "completed", FinalAnswer: "ok", TokensIn: 100, TokensOut: 50, USDCents: 2}
		}
		return RunOutcome{SessionID: "solid-ok", Status: "completed", FinalAnswer: "ok", TokensIn: 200, TokensOut: 100, USDCents: 3}
	}

	rep := RunSuiteWithOptions(context.Background(), suite, "claude", run, nil, RunOptions{})
	if rep.Trials != 3 {
		t.Fatalf("rep.Trials = %d, want 3", rep.Trials)
	}
	if rep.Passed != 1 || rep.Failed != 1 {
		t.Fatalf("passed=%d failed=%d, want 1/1", rep.Passed, rep.Failed)
	}
	// flaky: 2/3, solid: 3/3 => total 5/6
	if math.Abs(rep.PassRate-(5.0/6.0)) > 1e-6 {
		t.Errorf("PassRate = %v, want %v", rep.PassRate, 5.0/6.0)
	}
	// Both cells had at least 1 pass => avg PassAtK = 1.0
	if math.Abs(rep.PassAtK-1.0) > 1e-6 {
		t.Errorf("PassAtK = %v, want 1.0", rep.PassAtK)
	}
	// Only solid had all 3 pass => avg PassPowK = 0.5
	if math.Abs(rep.PassPowK-0.5) > 1e-6 {
		t.Errorf("PassPowK = %v, want 0.5", rep.PassPowK)
	}
	// Cost: flaky 3*2c = 6c, solid 3*3c = 9c => 15c
	if rep.TotalCostCents != 15 {
		t.Errorf("TotalCostCents = %d, want 15", rep.TotalCostCents)
	}
	if rep.P95LatencyMs <= 0 {
		t.Errorf("expected P95LatencyMs > 0, got %v", rep.P95LatencyMs)
	}
	flaky := rep.Cells[0]
	if flaky.Trials != 3 || flaky.TrialsPassed != 2 || len(flaky.TrialResults) != 3 {
		t.Errorf("flaky cell = %+v", flaky)
	}
	if flaky.PassAtK != 1.0 || flaky.PassPowK != 0.0 {
		t.Errorf("flaky pass@3=%v pass^3=%v, want 1.0 / 0.0", flaky.PassAtK, flaky.PassPowK)
	}

	// CLI --trials override takes precedence over YAML runs: 3.
	calls := 0
	repOverride := RunSuiteWithOptions(context.Background(), suite, "claude", func(_ context.Context, _ Case, _ string) RunOutcome {
		calls++
		return RunOutcome{Status: "completed", FinalAnswer: "ok"}
	}, nil, RunOptions{Trials: 1})
	if calls != 2 || repOverride.Trials != 1 || repOverride.Cells[0].TrialResults != nil {
		t.Errorf("Trials=1 override failed: calls=%d trials=%d", calls, repOverride.Trials)
	}
}
