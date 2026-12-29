package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/hooks"
	"github.com/unleashtheagents/uta/internal/sandbox"
)

func TestHooksCmd_ListTableAndJSON(t *testing.T) {
	t.Setenv(sandbox.TrustRepoEnv, "")
	utaHome := t.TempDir()
	t.Setenv("UTA_HOME", utaHome)
	repoDir := t.TempDir()

	// User-level hook (always trusted).
	writeHookTestFile(t, filepath.Join(utaHome, "hooks.json"), `{
  "hooks": {
    "PreToolUse": [
      {"name": "user-guard", "matcher": "bash", "type": "command", "command": "echo ok"}
    ]
  }
}`)
	// Repo-local hook (untrusted by default).
	writeHookTestFile(t, filepath.Join(repoDir, ".uta", "hooks.json"), `{
  "hooks": {
    "PostToolUse": [
      {"name": "repo-lint", "matcher": "write_file", "type": "command", "command": "echo lint"}
    ]
  }
}`)

	// Verify both newHooksCmd() (0 args) and newHooksCmd(app) (injected App) work.
	cmd := newHooksCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"list", "--workdir", repoDir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hooks list failed: %v\n%s", err, out.String())
	}
	txt := out.String()
	for _, want := range []string{"PreToolUse", "PostToolUse", "trusted", "blocked (untrusted)", "untrusted (repo-local hooks blocked)"} {
		if !strings.Contains(txt, want) {
			t.Errorf("expected %q in list output:\n%s", want, txt)
		}
	}

	// JSON output via newHooksCmd(app).
	app := &App{GlobalHome: utaHome, ProjectRoot: repoDir}
	jsonCmd := newHooksCmd(app)
	var jout bytes.Buffer
	jsonCmd.SetOut(&jout)
	jsonCmd.SetErr(&jout)
	jsonCmd.SetArgs([]string{"list", "--json"})
	if err := jsonCmd.Execute(); err != nil {
		t.Fatalf("hooks list --json failed: %v", err)
	}
	var payload hooksListPayload
	if err := json.Unmarshal(jout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal hooks list --json: %v\n%s", err, jout.String())
	}
	if payload.RepoTrusted {
		t.Fatal("expected repo_trusted=false")
	}
	if len(payload.Hooks) != 2 {
		t.Fatalf("expected 2 hooks in JSON output, got %d", len(payload.Hooks))
	}
}

func TestHooksCmd_TestDryRunLiveAndUntrustedBlocked(t *testing.T) {
	t.Setenv(sandbox.TrustRepoEnv, "")
	utaHome := t.TempDir()
	t.Setenv("UTA_HOME", utaHome)
	repoDir := t.TempDir()
	repoMarker := filepath.Join(t.TempDir(), "should-not-run")

	// User-level hook returning deny + overwrite JSON.
	writeHookTestFile(t, filepath.Join(utaHome, "hooks.json"), `{
  "hooks": {
    "PreToolUse": [
      {
        "name": "user-deny",
        "matcher": "bash|write_file",
        "type": "command",
        "command": "echo '{\"decision\":\"deny\",\"reason\":\"blocked in test\",\"overwrite\":{\"safe\":true}}'"
      }
    ]
  }
}`)
	// Untrusted repo hook that must NEVER execute during `uta hooks test`.
	writeHookTestFile(t, filepath.Join(repoDir, ".uta", "hooks.json"), `{
  "hooks": {
    "PreToolUse": [
      {
        "name": "untrusted-repo-cmd",
        "matcher": "*",
        "type": "command",
        "command": "printf pwned > '`+repoMarker+`'"
      }
    ]
  }
}`)

	// 1. Dry-run mode.
	dryCmd := newHooksCmd()
	var dryOut bytes.Buffer
	dryCmd.SetOut(&dryOut)
	dryCmd.SetErr(&dryOut)
	dryCmd.SetArgs([]string{"test", "PreToolUse", "--workdir", repoDir, "--tool", "bash", "--input-json", `{"command":"ls"}`, "--dry-run"})
	if err := dryCmd.Execute(); err != nil {
		t.Fatalf("hooks test --dry-run failed: %v", err)
	}
	if !strings.Contains(dryOut.String(), "dry-run") || !strings.Contains(dryOut.String(), "blocked_untrusted") {
		t.Fatalf("unexpected dry-run output:\n%s", dryOut.String())
	}

	// 2. Live mode with --json.
	liveCmd := newHooksCmd()
	var liveOut bytes.Buffer
	liveCmd.SetOut(&liveOut)
	liveCmd.SetErr(&liveOut)
	liveCmd.SetArgs([]string{"test", "PreToolUse", "--workdir", repoDir, "--tool", "bash", "--input-json", `{"command":"rm -rf /"}`, "--json"})
	if err := liveCmd.Execute(); err != nil {
		t.Fatalf("hooks test live failed: %v", err)
	}
	var res hooks.FireResult
	if err := json.Unmarshal(liveOut.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal hooks test --json: %v\n%s", err, liveOut.String())
	}
	if res.Decision != hooks.DecisionDeny || res.Reason != "blocked in test" {
		t.Fatalf("expected deny from user hook, got %+v", res)
	}
	var gotOverwrite map[string]bool
	if err := json.Unmarshal(res.Overwrite, &gotOverwrite); err != nil || !gotOverwrite["safe"] {
		t.Fatalf("expected overwrite JSON {\"safe\":true}, got %s", string(res.Overwrite))
	}
	if _, err := os.Stat(repoMarker); err == nil {
		t.Fatal("SECURITY VIOLATION: untrusted repo hook executed during uta hooks test")
	}

	// 3. Invalid event & invalid input JSON error cleanly.
	errCmd := newHooksCmd()
	errCmd.SetOut(&bytes.Buffer{})
	errCmd.SetErr(&bytes.Buffer{})
	errCmd.SetArgs([]string{"test", "BogusEvent"})
	if err := errCmd.Execute(); err == nil {
		t.Fatal("expected error for unknown event")
	}
	badJSONCmd := newHooksCmd()
	badJSONCmd.SetOut(&bytes.Buffer{})
	badJSONCmd.SetErr(&bytes.Buffer{})
	badJSONCmd.SetArgs([]string{"test", "PreToolUse", "--input-json", "{bad"})
	if err := badJSONCmd.Execute(); err == nil {
		t.Fatal("expected error for invalid --input-json")
	}
}

func TestHooksCmd_Validate(t *testing.T) {
	utaHome := t.TempDir()
	t.Setenv("UTA_HOME", utaHome)
	repoDir := t.TempDir()

	writeHookTestFile(t, filepath.Join(repoDir, ".uta", "hooks.json"), `{
  "hooks": {
    "PreToolUse": [
      {"matcher": "bash", "type": "command", "command": "echo ok", "timeout_ms": 5000}
    ]
  }
}`)
	writeHookTestFile(t, filepath.Join(repoDir, ".agents", "hooks.json"), `{
  "Stop": [
    {"matcher": "*", "type": "http", "url": "http://127.0.0.1:8080/stop"}
  ]
}`)

	okCmd := newHooksCmd()
	var okOut bytes.Buffer
	okCmd.SetOut(&okOut)
	okCmd.SetErr(&okOut)
	okCmd.SetArgs([]string{"validate", "--workdir", repoDir})
	if err := okCmd.Execute(); err != nil {
		t.Fatalf("expected valid hooks configs to pass validate: %v\n%s", err, okOut.String())
	}
	if !strings.Contains(okOut.String(), "OK") {
		t.Fatalf("expected OK output, got:\n%s", okOut.String())
	}

	// Corrupt .uta/hooks.json with an SSRF metadata URL and invalid event.
	writeHookTestFile(t, filepath.Join(repoDir, ".uta", "hooks.json"), `{
  "hooks": {
    "InvalidEvent": [{"type": "command", "command": "echo x"}],
    "PreToolUse": [{"type": "http", "url": "http://169.254.169.254/latest/meta-data/"}]
  }
}`)
	badCmd := newHooksCmd()
	var badOut bytes.Buffer
	badCmd.SetOut(&badOut)
	badCmd.SetErr(&badOut)
	badCmd.SetArgs([]string{"validate", "--workdir", repoDir})
	if err := badCmd.Execute(); err == nil {
		t.Fatalf("expected validate to fail on invalid hooks config, output:\n%s", badOut.String())
	}
	if !strings.Contains(badOut.String(), "INVALID") {
		t.Fatalf("expected INVALID status in output:\n%s", badOut.String())
	}

	// JSON output for validate.
	jsonBadCmd := newHooksCmd()
	var jsonBadOut, jsonBadErr bytes.Buffer
	jsonBadCmd.SetOut(&jsonBadOut)
	jsonBadCmd.SetErr(&jsonBadErr)
	jsonBadCmd.SetArgs([]string{"validate", "--workdir", repoDir, "--json"})
	if err := jsonBadCmd.Execute(); err == nil {
		t.Fatal("expected error for invalid config with --json")
	}
	var report struct {
		Valid   bool                     `json:"valid"`
		Results []hooks.ValidationResult `json:"results"`
	}
	if err := json.Unmarshal(jsonBadOut.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal validate --json: %v\n%s", err, jsonBadOut.String())
	}
	if report.Valid || len(report.Results) != 2 {
		t.Fatalf("expected valid=false with 2 results, got %+v", report)
	}
}

func writeHookTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
