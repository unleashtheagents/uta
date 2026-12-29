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

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/provider"
)

type fakeGrillProvider struct {
	name string
	run  func(ctx context.Context, prompt string, opts provider.RunOptions) (provider.RunResult, error)
}

func (f *fakeGrillProvider) Name() string { return f.name }

func (f *fakeGrillProvider) Detect(ctx context.Context) provider.Detection {
	return provider.Detection{Available: true, BinaryPath: "/fake/" + f.name, Version: "test"}
}

func (f *fakeGrillProvider) RunHeadless(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if f.run == nil {
		return provider.RunResult{FinalText: "{}"}, nil
	}
	return f.run(ctx, prompt, opts)
}

func newFakeGrillApp(t *testing.T, repoDir string, provs ...provider.AgentProvider) *App {
	t.Helper()
	reg := provider.NewRegistry()
	for _, p := range provs {
		if err := reg.Register(p, false); err != nil {
			t.Fatalf("register %s: %v", p.Name(), err)
		}
	}
	return &App{
		ProjectRoot: repoDir,
		Registry:    reg,
	}
}

func newStandardGrillProvider(name string) *fakeGrillProvider {
	return &fakeGrillProvider{
		name: name,
		run: func(ctx context.Context, prompt string, opts provider.RunOptions) (provider.RunResult, error) {
			if strings.Contains(prompt, "pre-flight requirements interviewer") {
				return provider.RunResult{
					FinalText: `{
  "questions": [
    {
      "id": "q1",
      "question": "Which storage backend should hold rate-limit counters?",
      "rationale": "Determines external dependencies and deployment topology.",
      "recommended": "In-memory token bucket",
      "options": ["In-memory token bucket", "Redis cluster", "SQLite table"]
    },
    {
      "id": "q2",
      "question": "How should exceeded limits respond to callers?",
      "rationale": "Affects client retry behavior.",
      "recommended": "HTTP 429 with Retry-After header",
      "options": ["HTTP 429 with Retry-After header", "Queue requests up to 5s"]
    },
    {
      "id": "q3",
      "question": "Should admin endpoints bypass rate limits?",
      "rationale": "Prevents operator lockout during incidents.",
      "recommended": "Bypass via allowlist middleware",
      "options": ["Bypass via allowlist middleware", "Apply uniform limits"]
    }
  ]
}`,
				}, nil
			}
			return provider.RunResult{
				FinalText: `{
  "slug": "add-rate-limiter",
  "summary": "Add HTTP rate limiting middleware with unit tests.",
  "constraints": ["Zero new runtime dependencies"],
  "acceptance_criteria": ["Exceeding burst returns 429 with Retry-After"],
  "verify_commands": ["go test ./..."],
  "subtasks": [
    {
      "id": "s1",
      "title": "Implement rate limiter middleware",
      "prompt": "Create internal/http/ratelimit.go honoring the interview choices.",
      "files_touched": ["internal/http/ratelimit.go"],
      "gate": {"cmd": "go test ./internal/http/...", "retry_producer": true, "max_retries": 2}
    },
    {
      "id": "s2",
      "title": "Add rate limiter tests",
      "prompt": "Add table tests covering burst, refill, and bypass behavior.",
      "needs": ["s1"],
      "files_touched": ["internal/http/ratelimit_test.go"]
    }
  ]
}`,
			}, nil
		},
	}
}

func TestGrill_CollectAnswers_InteractiveChoices(t *testing.T) {
	questions := []engine.GrillQuestion{
		{
			ID:          "q1",
			Question:    "Which storage backend?",
			Rationale:   "Affects deployment.",
			Recommended: "In-memory",
			Options:     []string{"In-memory", "Redis", "SQLite"},
		},
		{
			ID:          "q2",
			Question:    "Response on limit?",
			Recommended: "HTTP 429",
			Options:     []string{"HTTP 429", "Queue"},
		},
		{
			ID:          "q3",
			Question:    "Admin bypass policy?",
			Recommended: "Allowlist",
			Options:     []string{"Allowlist", "No bypass"},
		},
	}

	// Q1: Enter -> default; Q2: "2" -> numeric choice; Q3: custom text.
	in := strings.NewReader("\n2\nBypass only for localhost CIDR\n")
	var out bytes.Buffer
	answers, err := CollectGrillAnswers(context.Background(), in, &out, questions, false)
	if err != nil {
		t.Fatalf("CollectGrillAnswers: %v", err)
	}
	if len(answers) != 3 {
		t.Fatalf("got %d answers, want 3", len(answers))
	}
	if answers[0].Answer != "In-memory" || !answers[0].UsedDefault {
		t.Errorf("a0 = %+v, want In-memory with UsedDefault=true", answers[0])
	}
	if answers[1].Answer != "Queue" || answers[1].UsedDefault {
		t.Errorf("a1 = %+v, want Queue with UsedDefault=false", answers[1])
	}
	if answers[2].Answer != "Bypass only for localhost CIDR" || answers[2].UsedDefault {
		t.Errorf("a2 = %+v, want custom text with UsedDefault=false", answers[2])
	}

	rendered := out.String()
	for _, want := range []string{
		"[1/3] Which storage backend?",
		"why: Affects deployment.",
		"[1] In-memory (Recommended)",
		"[2] Redis",
		"[3] SQLite",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("interactive prompt missing %q:\n%s", want, rendered)
		}
	}
}

func TestGrill_CollectAnswers_AcceptDefaultsNonInteractive(t *testing.T) {
	questions := []engine.GrillQuestion{
		{ID: "q1", Question: "Q1?", Recommended: "Rec1", Options: []string{"Rec1", "Alt1"}},
		{ID: "q2", Question: "Q2?", Recommended: "Rec2", Options: []string{"Rec2", "Alt2"}},
	}

	var out bytes.Buffer
	// Pass nil reader to prove acceptDefaults never reads stdin.
	answers, err := CollectGrillAnswers(context.Background(), nil, &out, questions, true)
	if err != nil {
		t.Fatalf("CollectGrillAnswers(acceptDefaults=true): %v", err)
	}
	if len(answers) != 2 {
		t.Fatalf("got %d answers, want 2", len(answers))
	}
	for i, a := range answers {
		if !a.UsedDefault {
			t.Errorf("answer[%d] expected UsedDefault=true: %+v", i, a)
		}
	}
	if answers[0].Answer != "Rec1" || answers[1].Answer != "Rec2" {
		t.Errorf("unexpected default answers: %+v", answers)
	}
}

func TestPlanCmd_Interview_AcceptDefaultsJSON(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/test\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	app := newFakeGrillApp(t, repoDir, newStandardGrillProvider("claude"))
	cmd := newPlanCmd(app)
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{
		"-g", "Add HTTP rate limiter",
		"--interview",
		"--worker", "claude",
		"--max-questions", "3",
		"--accept-defaults",
		"--json",
		"--workdir", repoDir,
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("uta plan --interview --accept-defaults --json: %v\nstderr:\n%s", err, stderr.String())
	}

	var resp grillPlanJSONResult
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal json output: %v\nraw:\n%s", err, stdout.String())
	}
	wantPath := filepath.Join(repoDir, ".uta", "plans", "add-rate-limiter.md")
	if resp.Path != wantPath {
		t.Errorf("path = %q, want %q", resp.Path, wantPath)
	}
	if resp.Artifact == nil || len(resp.Artifact.Questions) != 3 || len(resp.Artifact.Subtasks) != 2 {
		t.Fatalf("unexpected artifact in json: %+v", resp.Artifact)
	}
	for _, q := range resp.Artifact.Questions {
		if !q.UsedDefault {
			t.Errorf("expected UsedDefault=true under --accept-defaults: %+v", q)
		}
	}

	// Verify saved file round-trips cleanly.
	loaded, err := engine.LoadPlanArtifact(resp.Path)
	if err != nil {
		t.Fatalf("LoadPlanArtifact: %v", err)
	}
	if loaded.Slug != "add-rate-limiter" || len(loaded.Subtasks) != 2 || len(loaded.Questions) != 3 {
		t.Errorf("round-tripped artifact mismatch: %+v", loaded)
	}
}

func TestPlanCmd_Interview_InteractiveWithStudioAndCustomOut(t *testing.T) {
	repoDir := t.TempDir()
	customOut := filepath.Join(repoDir, ".uta", "plans", "custom-rate-limit.md")

	app := newFakeGrillApp(t, repoDir,
		newStandardGrillProvider("claude"),
		&fakeGrillProvider{name: "codex"},
	)

	// Answers: Q1 Enter (default), Q2 "2" (Queue), Q3 custom text,
	// then inside Plan Studio: reassign s1=codex, append s3, press y to save.
	script := strings.Join([]string{
		"",
		"2",
		"Skip limits for healthz and metrics",
		"w s1=codex",
		"a Update docs :: Document rate limit flags in README.md",
		"y",
	}, "\n") + "\n"

	cmd := newPlanCmd(app)
	var stdout, stderr bytes.Buffer
	cmd.SetIn(strings.NewReader(script))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{
		"-g", "Add HTTP rate limiter",
		"--interview",
		"--studio",
		"--out", customOut,
		"--workdir", repoDir,
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("uta plan --interview --studio --out: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	loaded, err := engine.LoadPlanArtifact(customOut)
	if err != nil {
		t.Fatalf("LoadPlanArtifact(%s): %v", customOut, err)
	}
	if len(loaded.Questions) != 3 {
		t.Fatalf("got %d saved questions, want 3", len(loaded.Questions))
	}
	if loaded.Questions[0].Answer != "In-memory token bucket" || !loaded.Questions[0].UsedDefault {
		t.Errorf("q1 mismatch: %+v", loaded.Questions[0])
	}
	if loaded.Questions[1].Answer != "Queue requests up to 5s" || loaded.Questions[1].UsedDefault {
		t.Errorf("q2 mismatch: %+v", loaded.Questions[1])
	}
	if loaded.Questions[2].Answer != "Skip limits for healthz and metrics" {
		t.Errorf("q3 mismatch: %+v", loaded.Questions[2])
	}
	if len(loaded.Subtasks) != 3 {
		t.Fatalf("expected 3 subtasks after Plan Studio append, got %d", len(loaded.Subtasks))
	}
	if loaded.Subtasks[0].Worker != "codex" {
		t.Errorf("expected s1 reassigned to codex in Plan Studio, got %q", loaded.Subtasks[0].Worker)
	}
	if loaded.Subtasks[2].Title != "Update docs" || loaded.Subtasks[2].Prompt != "Document rate limit flags in README.md" {
		t.Errorf("unexpected appended subtask s3: %+v", loaded.Subtasks[2])
	}
	if !strings.Contains(stdout.String(), "uta run --plan-file "+customOut) {
		t.Errorf("expected next-step run hint in output:\n%s", stdout.String())
	}
}

func TestPlanCmd_ListShowAndTraversalRejection(t *testing.T) {
	repoDir := t.TempDir()
	_, err := engine.SavePlanArtifact(repoDir, &engine.PlanArtifact{
		Slug:      "auth-hardening",
		Goal:      "Harden JWT verification",
		CreatedAt: time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC),
		Subtasks: []engine.SubtaskSpec{
			{ID: "s1", Title: "Audit verifier", Prompt: "Check alg=none rejection"},
			{ID: "s2", Title: "Add tests", Prompt: "Add negative JWT tests", Needs: []string{"s1"}},
		},
	})
	if err != nil {
		t.Fatalf("SavePlanArtifact: %v", err)
	}

	app := newFakeGrillApp(t, repoDir)

	// 1. `uta plan list`
	listCmd := newPlanCmd(app)
	var listOut bytes.Buffer
	listCmd.SetOut(&listOut)
	listCmd.SetArgs([]string{"list", "--workdir", repoDir})
	if err := listCmd.Execute(); err != nil {
		t.Fatalf("plan list: %v", err)
	}
	for _, want := range []string{"SLUG", "SUBTASKS", "CREATED", "GOAL", "auth-hardening", "2", "2026-12-29T18:00:00Z", "Harden JWT verification"} {
		if !strings.Contains(listOut.String(), want) {
			t.Errorf("plan list output missing %q:\n%s", want, listOut.String())
		}
	}

	// 2. `uta plan show <slug>`
	showCmd := newPlanCmd(app)
	var showOut bytes.Buffer
	showCmd.SetOut(&showOut)
	showCmd.SetArgs([]string{"show", "auth-hardening", "--workdir", repoDir})
	if err := showCmd.Execute(); err != nil {
		t.Fatalf("plan show: %v", err)
	}
	if !strings.Contains(showOut.String(), "Harden JWT verification") || !strings.Contains(showOut.String(), "Check alg=none rejection") {
		t.Errorf("plan show output missing plan details:\n%s", showOut.String())
	}

	// 3. `uta plan show ../secret` must reject traversal.
	badShow := newPlanCmd(app)
	badShow.SetOut(&bytes.Buffer{})
	badShow.SetErr(&bytes.Buffer{})
	badShow.SetArgs([]string{"show", "../secret", "--workdir", repoDir})
	if err := badShow.Execute(); !errors.Is(err, engine.ErrInvalidPlanSlug) {
		t.Fatalf("expected ErrInvalidPlanSlug for traversal show, got %v", err)
	}

	// 4. `--max-questions` range validation.
	for _, badMax := range []string{"0", "8"} {
		c := newPlanCmd(app)
		c.SetOut(&bytes.Buffer{})
		c.SetErr(&bytes.Buffer{})
		c.SetArgs([]string{"-g", "test", "--interview", "--max-questions", badMax})
		if err := c.Execute(); err == nil || !strings.Contains(err.Error(), "--max-questions") {
			t.Errorf("--max-questions %s expected range error, got %v", badMax, err)
		}
	}
}

func TestGrill_RunShellGrill_EndToEnd(t *testing.T) {
	repoDir := t.TempDir()
	app := newFakeGrillApp(t, repoDir, newStandardGrillProvider("claude"))

	// Q1 default, Q2 option 1, Q3 custom text, then "n" to skip Plan Studio.
	in := strings.NewReader("\n1\nAllow internal metrics\nn\n")
	var out bytes.Buffer

	art, savedPath, err := RunShellGrill(context.Background(), app, in, &out, "Add rate limiter")
	if err != nil {
		t.Fatalf("RunShellGrill: %v\nout:\n%s", err, out.String())
	}
	if art == nil || art.Slug != "add-rate-limiter" {
		t.Fatalf("unexpected artifact: %+v", art)
	}
	wantPath := filepath.Join(repoDir, ".uta", "plans", "add-rate-limiter.md")
	if savedPath != wantPath {
		t.Errorf("savedPath = %q, want %q", savedPath, wantPath)
	}
	if _, err := os.Stat(savedPath); err != nil {
		t.Fatalf("saved file does not exist: %v", err)
	}
	if !strings.Contains(out.String(), "uta run --plan-file "+savedPath) {
		t.Errorf("RunShellGrill output missing execute hint:\n%s", out.String())
	}
}
