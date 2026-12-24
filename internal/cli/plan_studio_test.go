package cli

import (
	"bytes"
	"context"
	"errors"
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
