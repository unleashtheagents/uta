package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/engine"
)

func TestPlanStudio_EditWorkerGateDropAndApprove(t *testing.T) {
	initial := engine.Plan{
		Subtasks: []engine.SubtaskSpec{
			{ID: "s1", Title: "Audit auth", FilesTouched: []string{"internal/auth.go"}},
			{ID: "s2", Title: "Write tests", Needs: []string{"s1"}},
			{ID: "s3", Title: "Optional cleanup", Needs: []string{"s2"}},
		},
	}
	// Reassign s1 -> codex, attach gate on s2, drop s3, then press Enter.
	script := strings.Join([]string{
		"w s1=codex",
		"g s2=go test ./...",
		"x s3",
		"",
	}, "\n") + "\n"

	var errw bytes.Buffer
	got, err := runPlanStudio(context.Background(), strings.NewReader(script), &errw, "claude", []string{"claude", "codex"}, initial)
	if err != nil {
		t.Fatalf("runPlanStudio: %v", err)
	}
	if len(got.Subtasks) != 2 {
		t.Fatalf("expected 2 subtasks after dropping s3, got %d", len(got.Subtasks))
	}
	if got.Subtasks[0].Worker != "codex" {
		t.Errorf("s1 worker = %q, want codex", got.Subtasks[0].Worker)
	}
	if got.Subtasks[1].Gate == nil || got.Subtasks[1].Gate.Cmd != "go test ./..." {
		t.Errorf("s2 gate = %+v, want go test ./...", got.Subtasks[1].Gate)
	}
	if !strings.Contains(errw.String(), "Director Plan Studio") {
		t.Errorf("expected studio header in output:\n%s", errw.String())
	}
}

func TestPlanStudio_CancelAbortsCleanly(t *testing.T) {
	initial := engine.Plan{
		Subtasks: []engine.SubtaskSpec{{ID: "s1", Title: "Run task"}},
	}
	var errw bytes.Buffer
	_, err := runPlanStudio(context.Background(), strings.NewReader("n\n"), &errw, "claude", []string{"claude"}, initial)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestPlanStudio_InlineEditAndAppendSubtask(t *testing.T) {
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")

	initial := engine.Plan{
		Subtasks: []engine.SubtaskSpec{
			{ID: "s1", Title: "Audit auth", Prompt: "Old prompt"},
			{ID: "s2", Title: "Write tests", Prompt: "Run tests", Needs: []string{"s1"}},
		},
	}

	// Exercise non-TTY `e s1` fallback hint, inline `e s1=<new prompt>`,
	// `a <title>`, and `a <title> :: <prompt>`, then approve.
	script := strings.Join([]string{
		"e s1",
		"e s1=Verify JWT signature and token expiry in internal/auth.go",
		"a Update auth docs",
		"a Run security lint :: Execute gosec across ./internal/...",
		"y",
	}, "\n") + "\n"

	var errw bytes.Buffer
	got, err := runPlanStudio(context.Background(), strings.NewReader(script), &errw, "claude", []string{"claude", "codex"}, initial)
	if err != nil {
		t.Fatalf("runPlanStudio: %v", err)
	}
	if len(got.Subtasks) != 4 {
		t.Fatalf("expected 4 subtasks after 2 appends, got %d", len(got.Subtasks))
	}
	if got.Subtasks[0].Prompt != "Verify JWT signature and token expiry in internal/auth.go" {
		t.Errorf("s1 prompt = %q, want updated inline prompt", got.Subtasks[0].Prompt)
	}
	if got.Subtasks[0].Title != "Audit auth" {
		t.Errorf("s1 title = %q, want original title preserved", got.Subtasks[0].Title)
	}
	if got.Subtasks[2].ID != "s3" || got.Subtasks[2].Title != "Update auth docs" || got.Subtasks[2].Prompt != "Update auth docs" {
		t.Errorf("s3 = %+v, want ID=s3 Title=Prompt='Update auth docs'", got.Subtasks[2])
	}
	if got.Subtasks[3].ID != "s4" || got.Subtasks[3].Title != "Run security lint" || got.Subtasks[3].Prompt != "Execute gosec across ./internal/..." {
		t.Errorf("s4 = %+v, want ID=s4 with split title/prompt", got.Subtasks[3])
	}

	out := errw.String()
	for _, want := range []string{
		"use inline edit: e s1=<new prompt>",
		"prompt: Verify JWT signature and token expiry in internal/auth.go",
		"[s3]",
		"Update auth docs",
		"[s4]",
		"Run security lint",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("studio output missing %q:\n%s", want, out)
		}
	}
}

func TestPlanStudio_EditorRoundTripPreservesMarkdownHeadings(t *testing.T) {
	scriptPath := filepath.Join(t.TempDir(), "fake-editor.sh")
	scriptBody := "#!/bin/sh\ncat > \"$1\" <<'EOF'\nTitle: Harden JWT validation\n---\n# Checklist\n1. Check `exp` and `aud`\n2. Reject `alg: none`\nEOF\n"
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write fake editor: %v", err)
	}

	t.Setenv("VISUAL", scriptPath)
	t.Setenv("EDITOR", "unused-editor")
	if got := resolveStudioEditor(); got != scriptPath {
		t.Fatalf("resolveStudioEditor() = %q, want VISUAL %q", got, scriptPath)
	}

	orig := engine.SubtaskSpec{ID: "s1", Title: "Audit auth", Prompt: "Old prompt"}
	var errw bytes.Buffer
	updated, err := editSubtaskWithEditor(context.Background(), scriptPath, strings.NewReader(""), &errw, orig)
	if err != nil {
		t.Fatalf("editSubtaskWithEditor: %v", err)
	}
	if updated.Title != "Harden JWT validation" {
		t.Errorf("updated.Title = %q, want %q", updated.Title, "Harden JWT validation")
	}
	wantPrompt := "# Checklist\n1. Check `exp` and `aud`\n2. Reject `alg: none`"
	if updated.Prompt != wantPrompt {
		t.Errorf("updated.Prompt = %q, want %q", updated.Prompt, wantPrompt)
	}
}

func TestPlanStudio_WaveGroupingDisplay(t *testing.T) {
	plan := engine.Plan{
		Subtasks: []engine.SubtaskSpec{
			{ID: "s1", Title: "Design schema"},
			{ID: "s2", Title: "Scaffold CLI", Worker: "codex"},
			{ID: "s3", Title: "Implement store", Needs: []string{"s1"}},
			{ID: "s4", Title: "End-to-end integration", Needs: []string{"s2", "s3"}, Gate: &engine.Gate{Cmd: "go test ./..."}},
		},
	}

	var buf bytes.Buffer
	renderPlanStudioTable(&buf, "claude", plan)
	out := buf.String()

	for _, want := range []string{
		"Director Plan Studio (4 subtask(s), 3 wave(s))",
		"Wave 1 (2 parallel)",
		"Wave 2",
		"Wave 3",
		"(needs: s2, s3)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("renderPlanStudioTable missing %q:\n%s", want, out)
		}
	}

	idxW1 := strings.Index(out, "Wave 1")
	idxS1 := strings.Index(out, "[s1]")
	idxS2 := strings.Index(out, "[s2]")
	idxW2 := strings.Index(out, "Wave 2")
	idxS3 := strings.Index(out, "[s3]")
	idxW3 := strings.Index(out, "Wave 3")
	idxS4 := strings.Index(out, "[s4]")
	if !(idxW1 < idxS1 && idxS1 < idxS2 && idxS2 < idxW2 && idxW2 < idxS3 && idxS3 < idxW3 && idxW3 < idxS4) {
		t.Errorf("unexpected wave ordering in table:\n%s", out)
	}

	// Cycle guard: mutual dependency must still terminate cleanly without looping.
	cyclic := engine.Plan{
		Subtasks: []engine.SubtaskSpec{
			{ID: "a", Title: "Alpha", Needs: []string{"b"}},
			{ID: "b", Title: "Beta", Needs: []string{"a"}},
		},
	}
	waves, maxW := computeSubtaskWaves(cyclic.Subtasks)
	if len(waves) != 2 || maxW < 1 {
		t.Errorf("cyclic waves = %v (max=%d), expected 2 bounded wave entries", waves, maxW)
	}
}

func TestPlanStudio_SaveCommandWritesPlanArtifact(t *testing.T) {
	repoDir := t.TempDir()
	initial := engine.Plan{
		Subtasks: []engine.SubtaskSpec{
			{ID: "s1", Title: "Audit auth", Prompt: "Initial prompt", FilesTouched: []string{"internal/auth.go"}},
			{ID: "s2", Title: "Write tests", Prompt: "Add unit tests", Needs: []string{"s1"}},
		},
	}

	script := strings.Join([]string{
		"w s1=codex",
		"e s1=Verify JWT signature and expiry strictly",
		"g s2=go test -race ./...",
		"s studio-edited-auth",
		"y",
	}, "\n") + "\n"

	var errw bytes.Buffer
	got, savedPath, err := RunPlanStudioWithOptions(context.Background(), strings.NewReader(script), &errw, initial, PlanStudioOptions{
		DefaultWorker: "claude",
		Available:     []string{"claude", "codex"},
		RepoDir:       repoDir,
		Goal:          "Harden JWT auth",
	})
	if err != nil {
		t.Fatalf("RunPlanStudioWithOptions: %v", err)
	}
	wantPath := filepath.Join(repoDir, ".uta", "plans", "studio-edited-auth.md")
	if savedPath != wantPath {
		t.Fatalf("savedPath = %q, want %q\noutput:\n%s", savedPath, wantPath, errw.String())
	}
	if len(got.Subtasks) != 2 || got.Subtasks[0].Worker != "codex" {
		t.Fatalf("unexpected edited plan: %+v", got)
	}
	if !strings.Contains(errw.String(), "saved plan artifact -> "+wantPath) {
		t.Errorf("expected save confirmation in studio output:\n%s", errw.String())
	}

	loaded, err := engine.LoadPlanArtifact(savedPath)
	if err != nil {
		t.Fatalf("LoadPlanArtifact(%s): %v", savedPath, err)
	}
	if loaded.Slug != "studio-edited-auth" || loaded.Goal != "Harden JWT auth" {
		t.Errorf("loaded metadata mismatch: %+v", loaded)
	}
	if len(loaded.Subtasks) != 2 {
		t.Fatalf("loaded subtasks = %d, want 2", len(loaded.Subtasks))
	}
	if loaded.Subtasks[0].Worker != "codex" || loaded.Subtasks[0].Prompt != "Verify JWT signature and expiry strictly" {
		t.Errorf("loaded s1 mismatch: %+v", loaded.Subtasks[0])
	}
	if loaded.Subtasks[1].Gate == nil || loaded.Subtasks[1].Gate.Cmd != "go test -race ./..." {
		t.Errorf("loaded s2 gate mismatch: %+v", loaded.Subtasks[1].Gate)
	}
	if len(loaded.VerifyCommands) != 1 || loaded.VerifyCommands[0] != "go test -race ./..." {
		t.Errorf("expected gate command surfaced in VerifyCommands, got %v", loaded.VerifyCommands)
	}
}

func TestPlanStudio_SaveCommandRejectsTraversalAndHelperWorks(t *testing.T) {
	repoDir := t.TempDir()
	initial := engine.Plan{
		Subtasks: []engine.SubtaskSpec{
			{ID: "s1", Title: "Build feature", Prompt: "Implement feature"},
		},
	}

	var errw bytes.Buffer
	_, savedPath, err := RunPlanStudioWithOptions(context.Background(), strings.NewReader("save ../../evil\ny\n"), &errw, initial, PlanStudioOptions{
		DefaultWorker: "claude",
		Available:     []string{"claude"},
		RepoDir:       repoDir,
		Goal:          "Safe goal",
	})
	if err != nil {
		t.Fatalf("RunPlanStudioWithOptions: %v", err)
	}
	if savedPath != "" {
		t.Errorf("expected empty savedPath after rejected traversal, got %q", savedPath)
	}
	if !strings.Contains(errw.String(), "save error:") {
		t.Errorf("expected save error diagnostic in studio output:\n%s", errw.String())
	}

	// Standalone helper SavePlanStudioDAG writes `.uta/plans/<slug>.md`.
	path, art, err := SavePlanStudioDAG(repoDir, "", "Exported Studio Plan", "claude", initial)
	if err != nil {
		t.Fatalf("SavePlanStudioDAG: %v", err)
	}
	wantPath := filepath.Join(repoDir, ".uta", "plans", "exported-studio-plan.md")
	if path != wantPath || art.Slug != "exported-studio-plan" {
		t.Fatalf("SavePlanStudioDAG path=%q slug=%q, want %q", path, art.Slug, wantPath)
	}
}
