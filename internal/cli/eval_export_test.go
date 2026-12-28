package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/eval"
	"github.com/unleashtheagents/uta/internal/store"
)

func runEvalCmd(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := newEvalCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	err := cmd.ExecuteContext(context.Background())
	return out.String(), errBuf.String(), err
}

func seedEvalExportSession(t *testing.T, sess store.Session, subtasks []store.Subtask, events []store.EventRow) {
	t.Helper()
	app, err := newApp(context.Background())
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer app.Close()

	if err := app.Store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for _, st := range subtasks {
		if err := app.Store.CreateSubtask(st); err != nil {
			t.Fatalf("CreateSubtask: %v", err)
		}
		if err := app.Store.UpdateSubtask(st); err != nil {
			t.Fatalf("UpdateSubtask: %v", err)
		}
	}
	for i, ev := range events {
		if err := app.Store.InsertEvent(sess.ID, ev.SubtaskID, int64(i+1), ev.Ts, ev.Kind, ev.Payload); err != nil {
			t.Fatalf("InsertEvent: %v", err)
		}
	}
}

func TestEvalExport_PrefixYAMLToStdoutAndAtomicFile(t *testing.T) {
	setupExportEnv(t)
	secret := strings.Join([]string{"sk-ant-api03-", "abcdefghijklmnopqrstuvwx987654"}, "")
	sess := store.Session{
		ID:        "abcd1234-0000-0000-0000-000000000001",
		Goal:      "fix login bug using " + secret,
		Worker:    "claude",
		Status:    "failed",
		ModeName:  "dev",
		CreatedAt: time.Unix(1_700_000_000, 0).UTC(),
	}
	subtasks := []store.Subtask{
		{
			ID: "st-1", SessionID: sess.ID, Ord: 1, Title: "inspect auth",
			Worker: "claude", Status: "failed", Error: "nil pointer dereference",
			MetaJSON: `{"tokens_in":400,"tokens_out":100,"usd_cents":4}`,
		},
	}
	events := []store.EventRow{
		{SubtaskID: "st-1", Ts: time.Unix(1_700_000_001, 0).UTC(), Kind: "subtask_tool_call", Payload: json.RawMessage(`{"name":"read_file"}`)},
		{Ts: time.Unix(1_700_000_002, 0).UTC(), Kind: "run_failed", Payload: json.RawMessage(`{"error":"auth test failed"}`)},
	}
	seedEvalExportSession(t, sess, subtasks, events)

	// Export by 8-char prefix to stdout as YAML.
	stdout, stderr, err := runEvalCmd(t, "export", "abcd1234", "--name", "login-regression", "--budget-multiplier", "2.0")
	if err != nil {
		t.Fatalf("eval export stdout: %v (stderr=%s)", err, stderr)
	}
	if strings.Contains(stdout, secret) {
		t.Errorf("YAML output leaked secret: %s", stdout)
	}
	if !strings.Contains(stderr, "redaction: 1 replacement(s)") {
		t.Errorf("expected redaction summary on stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, "max_tokens: 1000") || !strings.Contains(stdout, "max_usd_cents: 8") {
		t.Errorf("expected scaled ceilings (1000 / 8) in YAML:\n%s", stdout)
	}
	if !strings.Contains(stdout, "auth test failed") || !strings.Contains(stdout, "nil pointer dereference") {
		t.Errorf("expected failure errors captured in YAML:\n%s", stdout)
	}

	// Write atomically to --out and verify LoadSuite round-trip + no .tmp residue.
	outDir := t.TempDir()
	outFile := filepath.Join(outDir, "regression.yaml")
	_, stderr, err = runEvalCmd(t, "export", "latest", "--out", outFile, "--name", "login-regression")
	if err != nil {
		t.Fatalf("eval export --out: %v", err)
	}
	if !strings.Contains(stderr, "wrote "+outFile) {
		t.Errorf("stderr missing wrote confirmation: %q", stderr)
	}
	loaded, err := eval.LoadSuite(outFile)
	if err != nil {
		t.Fatalf("eval.LoadSuite(%s): %v", outFile, err)
	}
	if loaded.Name != "login-regression" || loaded.Cases[0].Mode != "dev" || loaded.Cases[0].Assert.MaxTokens != 750 {
		t.Errorf("loaded suite unexpected: %+v", loaded)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestEvalExport_JSONAndNoRedact(t *testing.T) {
	setupExportEnv(t)
	secret := strings.Join([]string{"sk-ant-api03-", "abcdefghijklmnopqrstuvwx112233"}, "")
	sess := store.Session{
		ID:        "facefeed-0000-0000-0000-000000000002",
		Goal:      "verify token " + secret,
		Worker:    "gemini",
		Status:    "completed",
		CreatedAt: time.Unix(1_700_000_000, 0).UTC(),
	}
	seedEvalExportSession(t, sess, nil, nil)

	stdout, stderr, err := runEvalCmd(t, "export", "facefeed", "--format", "json", "--no-redact")
	if err != nil {
		t.Fatalf("eval export json: %v", err)
	}
	if !strings.Contains(stderr, "warn: --no-redact set") {
		t.Errorf("expected --no-redact warning on stderr, got %q", stderr)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, stdout)
	}
	if !strings.Contains(stdout, secret) {
		t.Errorf("--no-redact should preserve secret in JSON output: %s", stdout)
	}
}

func TestEvalExport_MultiSessionAndDefaultLatest(t *testing.T) {
	setupExportEnv(t)
	s1 := store.Session{
		ID:        "1111aaaa-0000-0000-0000-000000000001",
		Goal:      "harden retry policy",
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: time.Unix(1_700_000_000, 0).UTC(),
	}
	s2 := store.Session{
		ID:        "2222bbbb-0000-0000-0000-000000000002",
		Goal:      "verify webhook signatures",
		Worker:    "gemini",
		Status:    "completed",
		CreatedAt: time.Unix(1_700_000_100, 0).UTC(),
	}
	seedEvalExportSession(t, s1, nil, nil)
	seedEvalExportSession(t, s2, nil, nil)

	// Zero positional args defaults to latest.
	stdout, _, err := runEvalCmd(t, "export")
	if err != nil {
		t.Fatalf("eval export (default latest): %v", err)
	}
	if !strings.Contains(stdout, "verify webhook signatures") {
		t.Errorf("default export did not pick latest session:\n%s", stdout)
	}

	// Multiple session IDs + shorthand -o flag produce a multi-case suite.
	outFile := filepath.Join(t.TempDir(), "multi.yaml")
	_, stderr, err := runEvalCmd(t, "export", "1111aaaa", "2222bbbb", "-o", outFile, "--name", "combined-suite")
	if err != nil {
		t.Fatalf("eval export multi: %v (stderr=%s)", err, stderr)
	}
	loaded, err := eval.LoadSuite(outFile)
	if err != nil {
		t.Fatalf("LoadSuite(multi): %v", err)
	}
	if loaded.Name != "combined-suite" || len(loaded.Cases) != 2 {
		t.Fatalf("unexpected combined suite: %+v", loaded)
	}
}

func TestEvalExport_ProducesLoadableRedactedSuite(t *testing.T) {
	app := newServeTestApp(t)
	sid := seedDemoTrajectory(app)

	sess, err := app.Store.GetSession(sid)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	subtasks, err := app.Store.SubtaskListBySession(sid, 0, 0)
	if err != nil {
		t.Fatalf("SubtaskListBySession: %v", err)
	}
	events, err := app.Store.ListEvents(sid, 0, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}

	suite, err := eval.ExportSessionSuite(sess, subtasks, events, eval.ExportOptions{Name: "demo-suite"})
	if err != nil {
		t.Fatalf("eval.ExportSessionSuite: %v", err)
	}
	raw, err := eval.MarshalSuiteYAML(suite)
	if err != nil {
		t.Fatalf("eval.MarshalSuiteYAML: %v", err)
	}
	outPath := filepath.Join(t.TempDir(), "exported.yaml")
	if err := os.WriteFile(outPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, err := eval.LoadSuite(outPath)
	if err != nil {
		t.Fatalf("eval.LoadSuite rejected exported YAML: %v\nYAML:\n%s", err, string(raw))
	}
	if len(loaded.Cases) != 1 || !strings.Contains(loaded.Cases[0].Assert.Gate, "go test") {
		t.Fatalf("unexpected exported case: %+v", loaded.Cases)
	}
}

func TestEvalExport_Errors(t *testing.T) {
	setupExportEnv(t)
	if _, _, err := runEvalCmd(t, "export", "missing-id"); err == nil || !strings.Contains(err.Error(), "session not found") {
		t.Errorf("expected session not found error, got %v", err)
	}
	if _, _, err := runEvalCmd(t, "export", "abc", "--format", "xml"); err == nil || !strings.Contains(err.Error(), "unknown format") {
		t.Errorf("expected unknown format error, got %v", err)
	}
}
