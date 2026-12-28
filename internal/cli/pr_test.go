package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
)

func TestSlugifyGoal(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"add rate limiting middleware", "add-rate-limiting-middleware"},
		{"FIX error handling! (critical)", "fix-error-handling-critical"},
		{"   spaces   and---dashes   ", "spaces-and-dashes"},
		{"a very long goal title that exceeds forty characters and should be truncated cleanly", "a-very-long-goal-title-that-exceeds-fort"},
	}

	for _, tt := range tests {
		got := slugifyGoal(tt.input)
		if got != tt.want {
			t.Errorf("slugifyGoal(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestBuildPRBody(t *testing.T) {
	res := engine.RunResult{
		SessionID: "sess-12345",
		Subtasks: []store.Subtask{
			{ID: "s1", Title: "Scaffold middleware", Worker: "claude", Status: "completed"},
			{ID: "s2", Title: "Add unit tests", Worker: "claude", Status: "completed"},
		},
	}

	body := buildPRBody("Add rate limiting", res, "go test ./...")

	if !strings.Contains(body, "Add rate limiting") {
		t.Errorf("PR body missing objective: %s", body)
	}
	if !strings.Contains(body, "Scaffold middleware") || !strings.Contains(body, "Add unit tests") {
		t.Errorf("PR body missing subtask list: %s", body)
	}
	if !strings.Contains(body, "Passed verification gate: `go test ./...`") {
		t.Errorf("PR body missing verification info: %s", body)
	}
	if !strings.Contains(body, "`sess-12345`") {
		t.Errorf("PR body missing session id: %s", body)
	}
}

func TestPRCmd_SubcommandsAndFlagValidation(t *testing.T) {
	cmd := newPRCmd()
	found := map[string]bool{}
	for _, sub := range cmd.Commands() {
		found[sub.Name()] = true
	}
	for _, want := range []string{"watch", "sync", "stack"} {
		if !found[want] {
			t.Errorf("missing uta pr subcommand %q (have %v)", want, found)
		}
	}

	// Bare uta pr without -g still returns the original validation error.
	var buf bytes.Buffer
	cmdNoGoal := newPRCmd()
	cmdNoGoal.SetOut(&buf)
	cmdNoGoal.SetErr(&buf)
	cmdNoGoal.SetArgs(nil)
	if err := cmdNoGoal.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "--goal/-g is required") {
		t.Errorf("expected --goal/-g error, got %v", err)
	}

	// uta pr --stack without -f requires a workflow file.
	cmdStackNoFile := newPRCmd()
	cmdStackNoFile.SetOut(&buf)
	cmdStackNoFile.SetErr(&buf)
	cmdStackNoFile.SetArgs([]string{"--stack", "-g", "something"})
	if err := cmdStackNoFile.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "--stack requires a workflow file") {
		t.Errorf("expected --stack -f error, got %v", err)
	}
}

func TestBuildPRWatchArgs(t *testing.T) {
	cmd := newPRCmd()
	if err := cmd.Flags().Set("timeout", "12m"); err != nil {
		t.Fatalf("set timeout: %v", err)
	}
	if err := cmd.Flags().Set("subtask-timeout", "3m"); err != nil {
		t.Fatalf("set subtask-timeout: %v", err)
	}

	got := buildPRWatchArgs(
		cmd,
		"/repo",
		"claude",
		"go test ./...",
		3,
		true,
		[]string{"Read", "Bash(go test *)"},
		12*time.Minute,
		3*time.Minute,
	)
	want := []string{
		"--workdir", "/repo",
		"--worker", "claude",
		"--verify", "go test ./...",
		"--verify-retries", "3",
		"--no-verify-guard",
		"--pre-approve", "Read",
		"--pre-approve", "Bash(go test *)",
		"--timeout", "12m0s",
		"--subtask-timeout", "3m0s",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildPRWatchArgs() = %v, want %v", got, want)
	}

	// Verify the generated args parse cleanly against newPRWatchCmd.
	watchCmd := newPRWatchCmd()
	if err := watchCmd.ParseFlags(got); err != nil {
		t.Fatalf("newPRWatchCmd().ParseFlags(%v): %v", got, err)
	}
}

func TestPRConfigureRunRequest_PostProfileToolGateOrdering(t *testing.T) {
	app, work := newGateTestApp(t)
	profilesDir := filepath.Join(app.GlobalHome, "profiles")
	if err := os.MkdirAll(profilesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Profile allows write_file and explicitly denies run_command.
	modeYAML := strings.Join([]string{
		"name: restricted-pr",
		"description: deny shell execution, allow file edits",
		"allowed_tools:",
		"  - write_file",
		"  - run_command",
		"denied_tools:",
		"  - run_command",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(profilesDir, "restricted-pr.yaml"), []byte(modeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := &cobra.Command{Use: "pr"}
	cmd.Flags().String("mode", "", "mode")
	if err := cmd.Flags().Set("mode", "restricted-pr"); err != nil {
		t.Fatal(err)
	}

	var errBuf bytes.Buffer
	runReq := engine.RunRequest{
		Workdir:         work,
		PreApproveTools: []string{"write_file", "run_command", "edit_file"},
	}

	preamble, err := applyOrchestrationPreamble(context.Background(), orchestrationPreambleConfig{
		Cmd:     cmd,
		App:     app,
		Workdir: work,
		Surface: principal.SurfaceCLI,
		Stdin:   strings.NewReader(""),
		ErrOut:  &errBuf,
	}, forRunRequest(&runReq))
	if err != nil {
		t.Fatalf("applyOrchestrationPreamble: %v", err)
	}
	defer preamble.Close()
	mode := preamble.Mode

	if mode == nil || mode.Name != "restricted-pr" {
		t.Fatalf("mode = %+v, want restricted-pr", mode)
	}
	if runReq.Surface != principal.SurfaceCLI {
		t.Fatalf("Surface = %q, want %q", runReq.Surface, principal.SurfaceCLI)
	}
	// ApplyProfile must have intersected AllowedTools (dropping edit_file) and
	// subtracted DeniedTools (dropping run_command) BEFORE ToolGate was built.
	if !reflect.DeepEqual(runReq.PreApproveTools, []string{"write_file"}) {
		t.Fatalf("PreApproveTools = %v, want [write_file]", runReq.PreApproveTools)
	}
	if runReq.ToolGate == nil {
		t.Fatal("expected ToolGate to be constructed")
	}

	ctx := context.Background()
	// Mode-denied tool passed on --pre-approve MUST NOT be pre-approved in ToolGate.
	dDenied, err := runReq.ToolGate.Check(ctx, req("run_command", `{"command":"echo hi"}`, "echo hi"))
	if err != nil {
		t.Fatalf("ToolGate.Check(run_command): %v", err)
	}
	if dDenied.Allow || dDenied.Source != "profile" {
		t.Fatalf("mode-denied run_command must be blocked by profile capability rule, got %+v", dDenied)
	}

	// Non-allowed tool dropped by AllowedTools intersection MUST NOT be pre-approved.
	dNotAllowed, err := runReq.ToolGate.Check(ctx, req("edit_file", `{"path":"a.go"}`, "a.go"))
	if err != nil {
		t.Fatalf("ToolGate.Check(edit_file): %v", err)
	}
	if dNotAllowed.Allow || dNotAllowed.Source != "profile" {
		t.Fatalf("non-allowed edit_file must be blocked by profile capability rule, got %+v", dNotAllowed)
	}

	// Allowed tool that survived ApplyProfile IS pre-approved in ToolGate.
	dAllowed, err := runReq.ToolGate.Check(ctx, provider.ToolRequest{
		SessionID: "sess-1", SubtaskID: "sub-1",
		Tool: "write_file", Arguments: `{"path":"a.go","content":"x"}`, Summary: "a.go",
		Isolated: true,
	})
	if err != nil {
		t.Fatalf("ToolGate.Check(write_file): %v", err)
	}
	if !dAllowed.Allow || dAllowed.Source != "pre-approve" {
		t.Fatalf("allowed write_file should be pre-approved, got %+v", dAllowed)
	}
}
