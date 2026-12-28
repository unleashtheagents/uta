package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/optimize"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
)

func setupOptimizeProjectEnv(t *testing.T) (projectDir, utaHome string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("UTA_HOME", "")
	t.Setenv("UTA_SANDBOX", "off")
	t.Setenv("UTA_DISABLED_PROVIDERS", "agy,claude,codex,gemini,nebius")

	projectDir = chdirTo(t, t.TempDir())
	if err := config.SaveProject(projectDir, &config.Project{Name: "opt-test"}); err != nil {
		t.Fatalf("SaveProject: %v", err)
	}
	return projectDir, filepath.Join(home, ".uta")
}

func seedOptimizeTrajectories(t *testing.T) {
	t.Helper()
	app, err := newApp(context.Background())
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer app.Close()

	now := time.Now().UTC()
	if err := app.Store.CreateSession(store.Session{
		ID:        "sess-opt-ok",
		Goal:      "add healthcheck handler",
		Worker:    "fake",
		Status:    "completed",
		CreatedAt: now.Add(-2 * time.Minute),
		ModeName:  "dev",
	}); err != nil {
		t.Fatalf("CreateSession ok: %v", err)
	}
	if err := app.Store.CreateSubtask(store.Subtask{
		ID:        "sub-opt-ok",
		SessionID: "sess-opt-ok",
		Ord:       1,
		SpecID:    "s1",
		Title:     "write handler",
		Worker:    "fake",
		Status:    "completed",
		MetaJSON:  `{"tokens_in":400,"tokens_out":200,"usd_cents":10}`,
	}); err != nil {
		t.Fatalf("CreateSubtask ok: %v", err)
	}

	if err := app.Store.CreateSession(store.Session{
		ID:        "sess-opt-fail",
		Goal:      "update auth middleware",
		Worker:    "fake",
		Status:    "failed",
		CreatedAt: now.Add(-1 * time.Minute),
		ModeName:  "dev",
	}); err != nil {
		t.Fatalf("CreateSession fail: %v", err)
	}
	if err := app.Store.CreateSubtask(store.Subtask{
		ID:        "sub-opt-fail",
		SessionID: "sess-opt-fail",
		Ord:       1,
		SpecID:    "s1",
		Title:     "refactor auth",
		Worker:    "fake",
		Status:    "failed",
		Error:     "gate failed",
		MetaJSON:  `{"tokens_in":1200,"tokens_out":800,"usd_cents":30}`,
	}); err != nil {
		t.Fatalf("CreateSubtask fail: %v", err)
	}
	if err := app.Store.InsertEvent("sess-opt-fail", "sub-opt-fail", 1, now, "gate_failed",
		json.RawMessage(`{"cmd":"go test ./...","exit":1,"stderr_tail":"FAIL auth_test.go:19"}`)); err != nil {
		t.Fatalf("InsertEvent gate_failed: %v", err)
	}
	if err := app.Store.InsertEvent("sess-opt-fail", "sub-opt-fail", 2, now, "sentinel_alert",
		json.RawMessage(`{"rule":"repeated_tool_loop","severity":"warn","message":"same tool call 8x"}`)); err != nil {
		t.Fatalf("InsertEvent sentinel_alert: %v", err)
	}
}

func installFakeCLIProvider(t *testing.T, utaHome, name, scriptBody string) {
	t.Helper()
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, name+"-bin.sh")
	if err := os.WriteFile(binPath, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write fake provider script: %v", err)
	}
	provsDir := filepath.Join(utaHome, "providers")
	if err := os.MkdirAll(provsDir, 0o755); err != nil {
		t.Fatalf("mkdir providers: %v", err)
	}
	desc := "name: " + name + "\n" +
		"kind: cli\n" +
		"binary: " + binPath + "\n" +
		"invocation:\n" +
		"  argv: [\"--prompt\", \"{{prompt}}\"]\n" +
		"output:\n" +
		"  format: text\n"
	if err := os.WriteFile(filepath.Join(provsDir, name+".yaml"), []byte(desc), 0o644); err != nil {
		t.Fatalf("write provider yaml: %v", err)
	}
}

func execRootCmd(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	root := NewRootCmd()
	var out, errBuf bytes.Buffer
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&out)
	root.SetErr(&errBuf)
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return out.String(), errBuf.String(), err
}

func TestOptimizeCmd_CLITruthCheckAndFlags(t *testing.T) {
	root := NewRootCmd()
	cases := []string{
		`uta optimize`,
		`uta optimize --mode dev --dry-run`,
		`uta optimize --mode dev -f evals.yaml --worker claude --limit 20 --apply`,
		`uta optimize --mode dev --json`,
	}
	for _, line := range cases {
		invs := extractREADMEUTAInvocations("```bash\n" + line + "\n```\n")
		if len(invs) != 1 {
			t.Fatalf("expected 1 invocation for %q, got %d", line, len(invs))
		}
		if err := validateUTAInvocation(root, invs[0].tokens); err != nil {
			t.Errorf("validateUTAInvocation(%q) failed: %v", line, err)
		}
	}
}

func TestOptimizeCmd_DryRunJSONAndApplyBackup(t *testing.T) {
	projectDir, _ := setupOptimizeProjectEnv(t)
	seedOptimizeTrajectories(t)

	profilePath := filepath.Join(projectDir, ".uta", "profiles", "dev.yaml")

	// 1. --dry-run + --apply together must be rejected.
	if _, _, err := execRootCmd(t, "", "optimize", "--mode", "dev", "--dry-run", "--apply"); err == nil {
		t.Fatal("expected error when combining --dry-run and --apply")
	}

	// 2. --dry-run previews diff and Pareto table without writing to disk.
	out, _, err := execRootCmd(t, "", "optimize", "--mode", "dev", "--dry-run")
	if err != nil {
		t.Fatalf("optimize --dry-run failed: %v", err)
	}
	for _, want := range []string{
		"[uta optimize · dry-run] mode=dev",
		"Pareto Frontier Evaluation",
		"UTA_DIRECTOR_HINTS",
		"go test ./...",
		"Preview only",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dry-run output missing %q:\n%s", want, out)
		}
	}
	if _, statErr := os.Stat(profilePath); !os.IsNotExist(statErr) {
		t.Fatalf("--dry-run must not write %s", profilePath)
	}

	// 3. --json emits valid JSON without writing to disk when --apply is omitted.
	jsonOut, _, err := execRootCmd(t, "", "optimize", "--mode", "dev", "--limit", "10", "--json")
	if err != nil {
		t.Fatalf("optimize --json failed: %v", err)
	}
	var parsed optimize.Result
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("unmarshal optimize JSON: %v\nraw:\n%s", err, jsonOut)
	}
	if parsed.Applied {
		t.Errorf("Applied = true without --apply")
	}
	if parsed.Baseline.SessionsScanned != 2 || len(parsed.Signals) < 2 {
		t.Errorf("unexpected baseline/signals in JSON: baseline=%+v signals=%d", parsed.Baseline, len(parsed.Signals))
	}

	// 4. First --apply writes valid .uta/profiles/dev.yaml (no .bak yet).
	applyOut1, _, err := execRootCmd(t, "", "optimize", "--mode", "dev", "--apply")
	if err != nil {
		t.Fatalf("first optimize --apply failed: %v", err)
	}
	if !strings.Contains(applyOut1, "Applied profile patch") {
		t.Errorf("missing applied confirmation:\n%s", applyOut1)
	}
	firstBytes, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatalf("read written profile: %v", err)
	}
	loaded, err := profile.Load(profilePath)
	if err != nil {
		t.Fatalf("profile.Load on applied profile failed: %v", err)
	}
	if loaded.Name != "dev" || !strings.Contains(loaded.Env["UTA_DIRECTOR_HINTS"], "go test ./...") {
		t.Errorf("unexpected loaded profile: %+v", loaded)
	}
	if _, statErr := os.Stat(profilePath + ".bak"); !os.IsNotExist(statErr) {
		t.Errorf("did not expect .bak on initial profile creation")
	}

	// 5. Modify dev.yaml and run --apply again: must back up previous file to dev.yaml.bak!
	customInitial := "name: dev\ndescription: custom baseline before second apply\nenv:\n  CUSTOM_FLAG: \"true\"\n"
	if err := os.WriteFile(profilePath, []byte(customInitial), 0o644); err != nil {
		t.Fatalf("seed existing profile: %v", err)
	}
	_, _, err = execRootCmd(t, "", "optimize", "--mode", "dev", "--apply")
	if err != nil {
		t.Fatalf("second optimize --apply failed: %v", err)
	}
	bakBytes, err := os.ReadFile(profilePath + ".bak")
	if err != nil {
		t.Fatalf("expected backup file %s.bak: %v", profilePath, err)
	}
	if string(bakBytes) != customInitial {
		t.Errorf(".bak contents = %q, want %q", string(bakBytes), customInitial)
	}
	_ = firstBytes
}

func TestOptimizeCmd_LiveWorkerReflectionAndEvalSuite(t *testing.T) {
	projectDir, utaHome := setupOptimizeProjectEnv(t)
	seedOptimizeTrajectories(t)

	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "1.0.0"
  exit 0
fi
echo "Always run go test ./... locally and avoid duplicate tool calls. Eval marker: PASS_OK"
`
	installFakeCLIProvider(t, utaHome, "fakeopt", script)

	suitePath := filepath.Join(projectDir, "evals.yaml")
	suiteYAML := `version: 1
name: optimize-smoke
workers: [fakeopt]
cases:
  - name: check-pass-marker
    goal: "verify smoke goal"
    assert:
      contains: ["PASS_OK"]
`
	if err := os.WriteFile(suitePath, []byte(suiteYAML), 0o644); err != nil {
		t.Fatalf("write evals.yaml: %v", err)
	}

	jsonOut, _, err := execRootCmd(t, "", "optimize", "--mode", "dev", "-f", suitePath, "--worker", "fakeopt", "--json")
	if err != nil {
		t.Fatalf("optimize with live worker + suite failed: %v", err)
	}
	var res optimize.Result
	if err := json.Unmarshal([]byte(jsonOut), &res); err != nil {
		t.Fatalf("unmarshal JSON: %v", err)
	}
	if res.ReflectionSource != "llm" {
		t.Errorf("ReflectionSource = %q, want llm", res.ReflectionSource)
	}
	if len(res.Candidates) < 2 {
		t.Fatalf("expected >= 2 evaluated candidates, got %d", len(res.Candidates))
	}
	for _, c := range res.Candidates {
		if !c.Measured || c.PassRate != 1.0 {
			t.Errorf("expected measured PassRate=1.0 for candidate %s, got %+v", c.ID, c)
		}
	}
}

type optimizeUsageHookStub struct {
	beforeErr error
	before    []string
	after     []engine.UsageRecord
}

func (h *optimizeUsageHookStub) BeforeCall(_ context.Context, name string) error {
	h.before = append(h.before, name)
	return h.beforeErr
}

func (h *optimizeUsageHookStub) AfterCall(_ context.Context, rec engine.UsageRecord) {
	h.after = append(h.after, rec)
}

type optimizeReflectProviderStub struct {
	name   string
	called int
	opts   provider.RunOptions
}

func (p *optimizeReflectProviderStub) Name() string { return p.name }
func (p *optimizeReflectProviderStub) Detect(context.Context) provider.Detection {
	return provider.Detection{Available: true}
}
func (p *optimizeReflectProviderStub) RunHeadless(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	p.called++
	p.opts = opts
	return provider.RunResult{
		FinalText:      "reflected advice",
		SessionID:      "opt-sess-1",
		TokensIn:       120,
		TokensOut:      80,
		ApproxUSDCents: 3,
		ExactUSD:       0.025,
	}, nil
}

func TestMakeProviderReflectFunc_EnforcesUsageBeforeAndAfterCall(t *testing.T) {
	// 1. BeforeCall refusal blocks provider execution and preserves ErrQuota.
	provBlocked := &optimizeReflectProviderStub{name: "nebius"}
	hookBlocked := &optimizeUsageHookStub{beforeErr: provider.ErrQuota}
	fnBlocked := makeProviderReflectFunc(provBlocked, t.TempDir(), hookBlocked, nil, nil)
	if _, err := fnBlocked(context.Background(), "reflect"); !errors.Is(err, provider.ErrQuota) {
		t.Fatalf("expected ErrQuota when BeforeCall blocks, got %v", err)
	}
	if provBlocked.called != 0 {
		t.Fatalf("provider must not be invoked when BeforeCall fails, called=%d", provBlocked.called)
	}
	if len(hookBlocked.before) != 1 || hookBlocked.before[0] != "nebius" {
		t.Errorf("BeforeCall args = %v", hookBlocked.before)
	}

	// 2. Allowed call records AfterCall usage and forwards env + role.
	provOK := &optimizeReflectProviderStub{name: "nebius"}
	hookOK := &optimizeUsageHookStub{}
	fnOK := makeProviderReflectFunc(provOK, t.TempDir(), hookOK, nil, []string{"UTA_PROJECT_ROOT=/tmp/p"})
	out, err := fnOK(context.Background(), "reflect")
	if err != nil {
		t.Fatalf("reflect call failed: %v", err)
	}
	if out != "reflected advice" {
		t.Errorf("out = %q", out)
	}
	if provOK.opts.Role != provider.RoleSynthesis {
		t.Errorf("Role = %q, want synthesis", provOK.opts.Role)
	}
	if !containsString(provOK.opts.Env, "UTA_PROJECT_ROOT=/tmp/p") {
		t.Errorf("Env missing project root: %v", provOK.opts.Env)
	}
	if len(hookOK.after) != 1 {
		t.Fatalf("AfterCall count = %d, want 1", len(hookOK.after))
	}
	rec := hookOK.after[0]
	if rec.Provider != "nebius" || rec.TokensIn != 120 || rec.TokensOut != 80 || rec.USDCents != 3 || rec.USD != 0.025 {
		t.Errorf("unexpected UsageRecord: %+v", rec)
	}
}
