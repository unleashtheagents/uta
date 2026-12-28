package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/sandbox"
	"github.com/unleashtheagents/uta/internal/sandbox/sandboxtest"
)

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// A gate executes what the model wrote, so it runs in the sandbox.
func TestGateRunsInTheSandbox(t *testing.T) {
	work, outside := realTempDir(t), realTempDir(t)
	sb := sandbox.New(sandbox.Options{UTAHome: realTempDir(t)})
	sandbox.SetCurrent(sb)
	t.Cleanup(func() {
		sandbox.SetCurrent(nil)
		sb.Close()
	})
	st, err := sb.Status(work, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Confined {
		sandboxtest.Missing(t, st.Reason)
	}
	target := filepath.Join(outside, "written")

	res := runGate(context.Background(), &Gate{Cmd: "echo x > " + target}, work, nil)
	if res.Passed() {
		t.Error("a gate wrote outside the working directory")
	}
	if _, err := os.Stat(target); err == nil {
		t.Error("the file exists")
	}
	if res.Sandbox != st.Backend || !strings.Contains(res.Stderr, "[uta sandbox]") {
		t.Errorf("sandbox=%q stderr=%q", res.Sandbox, res.Stderr)
	}

	// The form without a shell is confined too.
	res = runGate(context.Background(), &Gate{Cmd: "touch", Args: []string{target}}, work, nil)
	if res.Passed() {
		t.Error("a gate given as program and arguments is not confined")
	}

	// An ordinary gate still works, and writes where it may.
	res = runGate(context.Background(), &Gate{Cmd: "echo ok > result.txt && cat result.txt"}, work, nil)
	if !res.Passed() || strings.TrimSpace(res.Stdout) != "ok" {
		t.Errorf("an ordinary gate: exit=%d out=%q err=%q %v", res.ExitCode, res.Stdout, res.Stderr, res.Err)
	}
}

func TestGateOutsideTheSandboxWhenChecksAreOff(t *testing.T) {
	t.Setenv("UTA_TRUST_REPO", "1")
	outside := realTempDir(t)
	for name, rules := range map[string]string{"checks: false": "checks: false\n", "mode: off": "mode: off\n"} {
		work := realTempDir(t)
		os.MkdirAll(filepath.Join(work, ".uta"), 0o755)
		os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte(rules), 0o644)
		sb := sandbox.New(sandbox.Options{UTAHome: realTempDir(t)})
		sandbox.SetCurrent(sb)
		target := filepath.Join(outside, strings.ReplaceAll(name, " ", "-"))
		res := runGate(context.Background(), &Gate{Cmd: "echo x > " + target}, work, nil)
		sandbox.SetCurrent(nil)
		sb.Close()
		if !res.Passed() || res.Sandbox != "" {
			t.Errorf("%s: the gate was confined (exit %d, %q)", name, res.ExitCode, res.Stderr)
		}
	}
}
