package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
)

func createSampleGoRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":                "module example.com/sample\n\ngo 1.24\n",
		"AGENTS.md":             "# Rules\nAlways keep public APIs backwards compatible.\n",
		"internal/auth/auth.go": "package auth\n\nfunc Verify(tok string) bool { return tok != \"\" }\n",
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	return dir
}

func snapshotDirTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			snap[filepath.ToSlash(rel)+"/"] = "<dir>"
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		snap[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotDirTree: %v", err)
	}
	return snap
}

func TestGrill_GenerateQuestions_ReadOnlyAndStructured(t *testing.T) {
	repoDir := createSampleGoRepo(t)
	beforeSnap := snapshotDirTree(t, repoDir)

	var seenPrompt string
	var seenOpts provider.RunOptions
	planner := &fakeProvider{
		name: "claude",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			seenPrompt = prompt
			seenOpts = opts
			// Verify the read-only ToolGate allows read tools and rejects write/shell tools.
			if opts.ToolGate == nil {
				t.Errorf("expected read-only ToolGate on grill planner call")
			} else {
				decWrite, err := opts.ToolGate.Check(ctx, provider.ToolRequest{Tool: "write_file", Summary: "main.go"})
				if err != nil || decWrite.Allow {
					t.Errorf("ToolGate should deny write_file: dec=%+v err=%v", decWrite, err)
				}
				decShell, err := opts.ToolGate.Check(ctx, provider.ToolRequest{Tool: "run_command", Summary: "rm -rf /"})
				if err != nil || decShell.Allow {
					t.Errorf("ToolGate should deny run_command: dec=%+v err=%v", decShell, err)
				}
				decRead, err := opts.ToolGate.Check(ctx, provider.ToolRequest{Tool: "read_file", Summary: "go.mod"})
				if err != nil || !decRead.Allow {
					t.Errorf("ToolGate should allow read_file: dec=%+v err=%v", decRead, err)
				}
			}
			// Return JSON where recommended is NOT first in options so normalization is tested.
			return provider.RunResult{
				FinalText: "```json\n" + `{
  "questions": [
    {
      "id": "q1",
      "question": "Which OAuth2 providers should internal/auth support first?",
      "rationale": "Avoids implementing unused provider adapters.",
      "recommended": "GitHub + Google",
      "options": ["GitHub only", "GitHub + Google", "Generic OIDC only"]
    },
    {
      "id": "q2",
      "question": "How should PKCE state tokens be persisted?",
      "rationale": "Determines whether new storage dependencies are needed.",
      "recommended": "Signed HTTP-only cookie",
      "options": ["In-memory map", "Redis"]
    }
  ]
}` + "\n```",
			}, nil
		},
	}

	reg := provider.NewRegistry()
	if err := reg.Register(planner, false); err != nil {
		t.Fatalf("register: %v", err)
	}
	// Construct a minimal Supervisor (no Store/Recorder) to verify grill calls
	// don't require an active orchestration session.
	sup := New(Deps{Registry: reg})

	qs, err := sup.GenerateGrillQuestions(context.Background(), GrillRequest{
		Goal:                "Add OAuth2 PKCE login to internal/auth",
		RepoDir:             repoDir,
		PlannerWorker:       "claude",
		MaxQuestions:        4,
		ContextBudgetTokens: 2000,
	})
	if err != nil {
		t.Fatalf("GenerateGrillQuestions: %v", err)
	}

	if seenOpts.Role != provider.RolePlanner {
		t.Errorf("opts.Role = %q, want %q", seenOpts.Role, provider.RolePlanner)
	}
	if len(seenOpts.DeniedTools) == 0 {
		t.Errorf("expected non-empty DeniedTools for read-only grill call")
	}
	for _, want := range []string{"go.mod", "internal/auth/", "go test ./...", "AGENTS.md", "Add OAuth2 PKCE login"} {
		if !strings.Contains(seenPrompt, want) {
			t.Errorf("planner prompt missing %q:\n%s", want, seenPrompt)
		}
	}

	if len(qs) != 2 {
		t.Fatalf("got %d questions, want 2", len(qs))
	}
	if qs[0].Recommended != "GitHub + Google" || qs[0].Options[0] != "GitHub + Google" || len(qs[0].Options) != 3 {
		t.Errorf("q1 options not normalized with recommended first: %+v", qs[0])
	}
	if qs[1].Recommended != "Signed HTTP-only cookie" || qs[1].Options[0] != "Signed HTTP-only cookie" || len(qs[1].Options) != 3 {
		t.Errorf("q2 missing recommended should be prepended as Options[0]: %+v", qs[1])
	}

	// Strictly zero mutations to RepoDir!
	afterSnap := snapshotDirTree(t, repoDir)
	if !reflect.DeepEqual(beforeSnap, afterSnap) {
		t.Fatalf("GenerateGrillQuestions mutated RepoDir!\nbefore=%v\nafter=%v", beforeSnap, afterSnap)
	}
}

func TestGrill_GenerateQuestions_MaxQuestionsClampingAndFallback(t *testing.T) {
	repoDir := createSampleGoRepo(t)

	// 1. Unparseable planner output falls back cleanly to repo-grounded questions.
	badPlanner := &fakeProvider{
		name: "flaky",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{FinalText: "I think you should just code it directly without JSON."}, nil
		},
	}
	reg := provider.NewRegistry()
	_ = reg.Register(badPlanner, false)
	sup := New(Deps{Registry: reg})

	qs, err := sup.GenerateGrillQuestions(context.Background(), GrillRequest{
		Goal:          "Refactor auth middleware",
		RepoDir:       repoDir,
		PlannerWorker: "flaky",
		MaxQuestions:  3,
	})
	if err != nil {
		t.Fatalf("GenerateGrillQuestions fallback error: %v", err)
	}
	if len(qs) != 3 {
		t.Fatalf("fallback got %d questions, want 3", len(qs))
	}
	for i, q := range qs {
		if q.Recommended == "" || len(q.Options) < 2 || q.Options[0] != q.Recommended {
			t.Errorf("fallback q[%d] invalid recommended/options: %+v", i, q)
		}
	}
	// Verify repo-grounding in fallback (detected `go test ./...`).
	if !strings.Contains(qs[2].Question, "go test ./...") {
		t.Errorf("expected fallback verification question to reference detected verify command, got: %q", qs[2].Question)
	}

	// 2. Clamping: MaxQuestions > 7 clamps to 7; MaxQuestions = 0 defaults to 4.
	if got := normalizeGrillMaxQuestions(0); got != 4 {
		t.Errorf("normalizeGrillMaxQuestions(0) = %d, want 4", got)
	}
	if got := normalizeGrillMaxQuestions(99); got != 7 {
		t.Errorf("normalizeGrillMaxQuestions(99) = %d, want 7", got)
	}

	// 3. ParseGrillQuestions respects maxQuestions cap.
	raw := `{"questions":[
		{"id":"q1","question":"Q1?","recommended":"A","options":["A","B"]},
		{"id":"q2","question":"Q2?","recommended":"C","options":["C","D"]},
		{"id":"q3","question":"Q3?","recommended":"E","options":["E","F"]}
	]}`
	parsed, err := ParseGrillQuestions(raw, 2)
	if err != nil {
		t.Fatalf("ParseGrillQuestions: %v", err)
	}
	if len(parsed) != 2 {
		t.Fatalf("expected cap at 2, got %d", len(parsed))
	}
}

func TestGrill_GenerateQuestions_ValidationAndProviderError(t *testing.T) {
	reg := provider.NewRegistry()
	errBoom := errors.New("upstream unavailable")
	_ = reg.Register(&fakeProvider{
		name: "boom",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{}, errBoom
		},
	}, false)
	sup := New(Deps{Registry: reg})

	if _, err := sup.GenerateGrillQuestions(context.Background(), GrillRequest{PlannerWorker: "boom"}); err == nil {
		t.Errorf("expected error for empty goal")
	}
	if _, err := sup.GenerateGrillQuestions(context.Background(), GrillRequest{Goal: "x"}); err == nil {
		t.Errorf("expected error for missing planner worker")
	}
	if _, err := sup.GenerateGrillQuestions(context.Background(), GrillRequest{Goal: "x", PlannerWorker: "ghost"}); err == nil {
		t.Errorf("expected error for unregistered planner worker")
	}
	if _, err := sup.GenerateGrillQuestions(context.Background(), GrillRequest{Goal: "x", PlannerWorker: "boom"}); !errors.Is(err, errBoom) {
		t.Errorf("expected wrapped provider error, got %v", err)
	}
}

func TestGrill_SynthesizePlanArtifact_StructuredAndFallback(t *testing.T) {
	repoDir := createSampleGoRepo(t)
	beforeSnap := snapshotDirTree(t, repoDir)

	reg := provider.NewRegistry()
	_ = reg.Register(&fakeProvider{name: "codex"}, false)
	_ = reg.Register(&fakeProvider{
		name: "claude",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			if !strings.Contains(prompt, "Signed HTTP-only cookie") {
				t.Errorf("synthesis prompt missing user clarification answer:\n%s", prompt)
			}
			// Include prose with braces before the JSON to exercise extraction.
			return provider.RunResult{
				FinalText: "Here is the plan for `func() { return }`:\n" + `{
  "slug": "Add OAuth2 PKCE!",
  "summary": "Implement OAuth2 PKCE verification and tests in internal/auth.",
  "constraints": ["No new external dependencies", "Keep Verify() signature stable"],
  "acceptance_criteria": ["PKCE S256 verifier rejects tampered codes", "go test -race ./... passes"],
  "verify_commands": ["go vet ./...", "go test -race ./..."],
  "subtasks": [
    {
      "id": "s1",
      "title": "Implement PKCE verifier",
      "prompt": "Add internal/auth/pkce.go implementing S256 challenge/verifier and signed cookies.",
      "worker": "claude",
      "needs": [],
      "files_touched": ["internal/auth/pkce.go"],
      "gate": {"cmd": "go test ./internal/auth/...", "retry_producer": true, "max_retries": 2}
    },
    {
      "id": "s2",
      "title": "Write table tests",
      "prompt": "Add comprehensive tests in internal/auth/pkce_test.go.",
      "worker": "codex",
      "needs": ["s1", "nonexistent"],
      "files_touched": ["internal/auth/pkce_test.go"]
    }
  ]
}`,
			}, nil
		},
	}, false)

	sup := New(Deps{Registry: reg})
	answers := []GrillAnswer{
		{QuestionID: "q1", Question: "State storage?", Answer: "Signed HTTP-only cookie", UsedDefault: true},
	}

	art, err := sup.SynthesizePlanArtifact(context.Background(), GrillRequest{
		Goal:          "Add OAuth2 PKCE login",
		RepoDir:       repoDir,
		PlannerWorker: "claude",
	}, answers)
	if err != nil {
		t.Fatalf("SynthesizePlanArtifact: %v", err)
	}
	if art.Slug != "add-oauth2-pkce" {
		t.Errorf("slug = %q, want add-oauth2-pkce", art.Slug)
	}
	if len(art.Subtasks) != 2 {
		t.Fatalf("subtasks = %d, want 2", len(art.Subtasks))
	}
	if !reflect.DeepEqual(art.Subtasks[1].Needs, []string{"s1"}) {
		t.Errorf("expected dangling need pruned, got %v", art.Subtasks[1].Needs)
	}
	if art.Subtasks[1].Worker != "codex" {
		t.Errorf("s2 worker = %q, want codex", art.Subtasks[1].Worker)
	}
	if len(art.Questions) != 1 || art.Questions[0].Answer != "Signed HTTP-only cookie" {
		t.Errorf("questions not preserved: %+v", art.Questions)
	}

	// SynthesizePlanArtifact must also leave RepoDir completely untouched.
	afterSnap := snapshotDirTree(t, repoDir)
	if !reflect.DeepEqual(beforeSnap, afterSnap) {
		t.Fatalf("SynthesizePlanArtifact mutated RepoDir!")
	}

	// Fallback path when planner emits unparseable text.
	_ = reg.Register(&fakeProvider{
		name: "rawtext",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{FinalText: "Not valid JSON at all"}, nil
		},
	}, false)
	fb, err := sup.SynthesizePlanArtifact(context.Background(), GrillRequest{
		Goal:          "Add health endpoint",
		RepoDir:       repoDir,
		PlannerWorker: "rawtext",
	}, answers)
	if err != nil {
		t.Fatalf("fallback SynthesizePlanArtifact: %v", err)
	}
	if fb.Slug != "add-health-endpoint" || len(fb.Subtasks) != 1 {
		t.Fatalf("unexpected fallback artifact: %+v", fb)
	}
	if len(fb.VerifyCommands) != 1 || fb.VerifyCommands[0] != "go test ./..." {
		t.Errorf("expected detected verify command in fallback, got %v", fb.VerifyCommands)
	}
}

func TestGrill_MarkdownRoundTrip_ComplexArtifact(t *testing.T) {
	created := time.Date(2026, 12, 29, 20, 45, 0, 0, time.UTC)
	orig := &PlanArtifact{
		Slug:          "oauth2-pkce-login",
		Goal:          "Add OAuth2 login: PKCE S256 & \"cookie\" state",
		CreatedAt:     created,
		RepoDir:       "/workspace/uta",
		PlannerWorker: "claude",
		Summary:       "Implements S256 PKCE verifier and signed HTTP-only cookie store in internal/auth.",
		Questions: []GrillAnswer{
			{
				QuestionID:  "q1",
				Question:    "Which providers should be enabled initially?",
				Answer:      "GitHub and Google",
				UsedDefault: true,
			},
			{
				QuestionID:  "q2",
				Question:    "Any rollout notes?",
				Answer:      "Line 1: feature flag off by default\nLine 2: enable in staging first",
				UsedDefault: false,
			},
		},
		Constraints: []string{
			"Zero new external runtime dependencies",
			"Preserve existing Verify(tok string) API",
		},
		AcceptanceCriteria: []string{
			"PKCE S256 challenge fails on mismatched verifier",
			"All tests pass under `go test -race ./...`",
		},
		Subtasks: []SubtaskSpec{
			{
				ID:     "s1",
				Title:  "Implement PKCE verifier and state cookie",
				Worker: "claude",
				FilesTouched: []string{
					"internal/auth/pkce.go",
					"internal/auth/cookie.go",
				},
				Gate: &Gate{
					Cmd:           "go test ./internal/auth/...",
					Args:          []string{"test", "./internal/auth/..."},
					Timeout:       45 * time.Second,
					RetryProducer: true,
					MaxRetries:    3,
				},
				Timeout:   5 * time.Minute,
				Isolation: "worktree",
				Prompt: strings.Join([]string{
					"Implement S256 PKCE challenge generation.",
					"",
					"## Verification",
					"Include a snippet matching:",
					"```go",
					"func VerifyPKCE(verifier, challenge string) bool",
					"```",
				}, "\n"),
			},
			{
				ID:           "s2",
				Title:        "Add unit and race tests",
				Worker:       "codex",
				Needs:        []string{"s1"},
				FilesTouched: []string{"internal/auth/pkce_test.go"},
				Prompt:       "Cover valid challenge, tampered verifier, and expired state cookie.",
			},
		},
		VerifyCommands: []string{
			"go vet ./...",
			"go test -race ./internal/auth/...",
		},
	}

	md := RenderPlanArtifactMarkdown(orig)
	for _, heading := range []string{
		"---",
		"## Goal",
		"## Clarifications",
		"## Constraints",
		"## Acceptance Criteria",
		"## Subtasks",
		"## Verification",
	} {
		if !strings.Contains(md, heading) {
			t.Errorf("rendered Markdown missing heading %q:\n%s", heading, md)
		}
	}

	parsed, err := ParsePlanArtifactMarkdown(md)
	if err != nil {
		t.Fatalf("ParsePlanArtifactMarkdown: %v\nMarkdown:\n%s", err, md)
	}

	if parsed.Slug != orig.Slug {
		t.Errorf("Slug = %q, want %q", parsed.Slug, orig.Slug)
	}
	if parsed.Goal != orig.Goal {
		t.Errorf("Goal = %q, want %q", parsed.Goal, orig.Goal)
	}
	if !parsed.CreatedAt.Equal(orig.CreatedAt) {
		t.Errorf("CreatedAt = %v, want %v", parsed.CreatedAt, orig.CreatedAt)
	}
	if parsed.RepoDir != orig.RepoDir || parsed.PlannerWorker != orig.PlannerWorker || parsed.Summary != orig.Summary {
		t.Errorf("metadata mismatch:\ngot  %+v\nwant %+v", parsed, orig)
	}
	if !reflect.DeepEqual(parsed.Questions, orig.Questions) {
		t.Errorf("Questions mismatch:\ngot  %#v\nwant %#v", parsed.Questions, orig.Questions)
	}
	if !reflect.DeepEqual(parsed.Constraints, orig.Constraints) {
		t.Errorf("Constraints mismatch:\ngot  %#v\nwant %#v", parsed.Constraints, orig.Constraints)
	}
	if !reflect.DeepEqual(parsed.AcceptanceCriteria, orig.AcceptanceCriteria) {
		t.Errorf("AcceptanceCriteria mismatch:\ngot  %#v\nwant %#v", parsed.AcceptanceCriteria, orig.AcceptanceCriteria)
	}
	if !reflect.DeepEqual(parsed.VerifyCommands, orig.VerifyCommands) {
		t.Errorf("VerifyCommands mismatch:\ngot  %#v\nwant %#v", parsed.VerifyCommands, orig.VerifyCommands)
	}
	if !reflect.DeepEqual(parsed.Subtasks, orig.Subtasks) {
		t.Errorf("Subtasks mismatch:\ngot  %#v\nwant %#v", parsed.Subtasks, orig.Subtasks)
	}

	// Verify PlanArtifactToRunGoal incorporates all sections cleanly.
	runGoal := PlanArtifactToRunGoal(parsed)
	for _, want := range []string{
		orig.Goal,
		orig.Summary,
		"GitHub and Google",
		"Zero new external runtime dependencies",
		"PKCE S256 challenge fails",
		"go test -race ./internal/auth/...",
	} {
		if !strings.Contains(runGoal, want) {
			t.Errorf("PlanArtifactToRunGoal missing %q:\n%s", want, runGoal)
		}
	}
}

func TestGrill_SaveLoadListPlanArtifacts(t *testing.T) {
	repoDir := t.TempDir()
	older := &PlanArtifact{
		Slug:      "older-plan",
		Goal:      "First task",
		CreatedAt: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
		Subtasks:  []SubtaskSpec{{ID: "s1", Title: "Do first", Prompt: "Implement first"}},
	}
	newer := &PlanArtifact{
		Goal:      "Add Caching Layer!",
		CreatedAt: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
		Subtasks: []SubtaskSpec{
			{ID: "s1", Title: "Design cache", Prompt: "Add cache interface"},
			{ID: "s2", Title: "Add tests", Prompt: "Test cache", Needs: []string{"s1"}},
		},
	}

	p1, err := SavePlanArtifact(repoDir, older)
	if err != nil {
		t.Fatalf("SavePlanArtifact(older): %v", err)
	}
	p2, err := SavePlanArtifact(repoDir, newer)
	if err != nil {
		t.Fatalf("SavePlanArtifact(newer): %v", err)
	}

	wantP2 := filepath.Join(repoDir, ".uta", "plans", "add-caching-layer.md")
	if p2 != wantP2 {
		t.Errorf("saved path = %q, want %q", p2, wantP2)
	}
	if _, err := os.Stat(p1); err != nil {
		t.Fatalf("older plan missing on disk: %v", err)
	}

	loaded, loadedPath, err := LoadPlanArtifactBySlug(repoDir, "add-caching-layer")
	if err != nil {
		t.Fatalf("LoadPlanArtifactBySlug: %v", err)
	}
	if loadedPath != p2 || len(loaded.Subtasks) != 2 || loaded.Goal != "Add Caching Layer!" {
		t.Fatalf("unexpected loaded artifact: path=%q art=%+v", loadedPath, loaded)
	}
	// Also accepts bare "<slug>.md" without separators.
	if _, _, err := LoadPlanArtifactBySlug(repoDir, "add-caching-layer.md"); err != nil {
		t.Fatalf("LoadPlanArtifactBySlug(.md suffix): %v", err)
	}

	list, err := ListPlanArtifacts(repoDir)
	if err != nil {
		t.Fatalf("ListPlanArtifacts: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 listed plans, got %d", len(list))
	}
	if list[0].Slug != "add-caching-layer" || list[0].SubtaskCount != 2 {
		t.Errorf("expected newest plan first with 2 subtasks, got %+v", list[0])
	}
	if list[1].Slug != "older-plan" || list[1].SubtaskCount != 1 {
		t.Errorf("expected older plan second with 1 subtask, got %+v", list[1])
	}
}

func TestGrill_SlugTraversalRejection(t *testing.T) {
	repoDir := t.TempDir()
	malicious := []string{
		"../escape",
		"../../etc/passwd",
		"foo/../bar",
		"foo/bar",
		`foo\bar`,
		`..\evil`,
		"..",
		".",
		".hidden",
		"/abs/path",
		"slug\x00evil",
		"C:drive",
	}

	for _, bad := range malicious {
		if _, err := SanitizePlanSlug(bad); !errors.Is(err, ErrInvalidPlanSlug) {
			t.Errorf("SanitizePlanSlug(%q) err = %v, want ErrInvalidPlanSlug", bad, err)
		}
		if _, _, err := ResolvePlanArtifactPath(repoDir, bad); !errors.Is(err, ErrInvalidPlanSlug) {
			t.Errorf("ResolvePlanArtifactPath(%q) err = %v, want ErrInvalidPlanSlug", bad, err)
		}
		art := &PlanArtifact{
			Slug:     bad,
			Goal:     "malicious test",
			Subtasks: []SubtaskSpec{{ID: "s1", Title: "t", Prompt: "p"}},
		}
		if path, err := SavePlanArtifact(repoDir, art); !errors.Is(err, ErrInvalidPlanSlug) {
			t.Errorf("SavePlanArtifact(%q) path=%q err=%v, want ErrInvalidPlanSlug", bad, path, err)
		}
		if _, _, err := LoadPlanArtifactBySlug(repoDir, bad); !errors.Is(err, ErrInvalidPlanSlug) {
			t.Errorf("LoadPlanArtifactBySlug(%q) err=%v, want ErrInvalidPlanSlug", bad, err)
		}
	}

	// Ensure no `.uta/plans` or escaped files were created during rejected attempts.
	if entries, err := os.ReadDir(repoDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected repoDir to remain empty after traversal rejections, entries=%v err=%v", entries, err)
	}
}
