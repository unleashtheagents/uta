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

	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/store"
)

// setupHITLHome isolates HOME and UTA_HOME so newApp() opens an empty
// global store, and returns the state directory the hitl command will
// write approval/denial markers under.
func setupHITLHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	utaHome := filepath.Join(home, ".uta")
	if err := os.MkdirAll(utaHome, 0o755); err != nil {
		t.Fatalf("mkdir uta home: %v", err)
	}
	t.Setenv("UTA_HOME", utaHome)

	// Chdir to a non-project directory so newApp() doesn't auto-detect a
	// stray parent project and redirect StateDir.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	prev, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
	return utaHome
}

// runHITL builds a fresh hitl command tree and executes it with args.
func runHITL(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := newHITLCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	err := cmd.ExecuteContext(context.Background())
	return out.String(), errBuf.String(), err
}

// seedPending writes both <action>.pending.json and the pending.json pointer
// the gate would have written, so the CLI can resolve the action id without
// --action.
func seedPending(t *testing.T, sessionDir, actionID, sessionID string) {
	t.Helper()
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	body, err := json.MarshalIndent(hitl.Pending{
		ActionID:    actionID,
		SessionID:   sessionID,
		Action:      "tool_call",
		RequestedAt: "2026-05-18T00:00:00Z",
	}, "", "  ")
	if err != nil {
		t.Fatalf("marshal pending: %v", err)
	}
	if err := os.WriteFile(hitl.PendingPath(sessionDir, actionID), body, 0o644); err != nil {
		t.Fatalf("write per-action pending: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "pending.json"), body, 0o644); err != nil {
		t.Fatalf("write pending pointer: %v", err)
	}
}

func TestHITLApprove_WritesApprovalMarkerWithExplicitAction(t *testing.T) {
	stateDir := setupHITLHome(t)
	sessionID := "sess-approve-explicit"
	actionID := "act-1111"
	sessionDir := hitl.SessionDir(stateDir, sessionID)
	seedPending(t, sessionDir, actionID, sessionID)

	out, _, err := runHITL(t, "approve", sessionID, "--action", actionID)
	if err != nil {
		t.Fatalf("hitl approve: %v", err)
	}
	if !strings.Contains(out, "approved "+sessionID+"/"+actionID) {
		t.Errorf("stdout missing approval line: %q", out)
	}
	if _, err := os.Stat(hitl.ApprovedPath(sessionDir, actionID)); err != nil {
		t.Errorf("approved marker not written: %v", err)
	}
	if _, err := os.Stat(hitl.DeniedPath(sessionDir, actionID)); !os.IsNotExist(err) {
		t.Errorf("denied marker should not exist after approve: %v", err)
	}
}

func TestHITLApprove_DefaultsToFirstPending(t *testing.T) {
	stateDir := setupHITLHome(t)
	sessionID := "sess-default-action"
	actionID := "act-default-2222"
	sessionDir := hitl.SessionDir(stateDir, sessionID)
	seedPending(t, sessionDir, actionID, sessionID)

	// No --action flag — should resolve from pending.json pointer.
	out, _, err := runHITL(t, "approve", sessionID)
	if err != nil {
		t.Fatalf("hitl approve (default action): %v", err)
	}
	if !strings.Contains(out, actionID) {
		t.Errorf("stdout should mention resolved action id %q: %q", actionID, out)
	}
	if _, err := os.Stat(hitl.ApprovedPath(sessionDir, actionID)); err != nil {
		t.Errorf("approved marker not written: %v", err)
	}
}

func TestHITLApprove_DenyWritesDeniedMarkerWithReason(t *testing.T) {
	stateDir := setupHITLHome(t)
	sessionID := "sess-deny-reason"
	actionID := "act-deny-3333"
	sessionDir := hitl.SessionDir(stateDir, sessionID)
	seedPending(t, sessionDir, actionID, sessionID)

	reason := "policy violation"
	out, _, err := runHITL(t, "approve", sessionID, "--action", actionID, "--deny", "--reason", reason)
	if err != nil {
		t.Fatalf("hitl approve --deny: %v", err)
	}
	if !strings.Contains(out, "denied "+sessionID+"/"+actionID) || !strings.Contains(out, reason) {
		t.Errorf("stdout missing denial line with reason: %q", out)
	}
	got, err := os.ReadFile(hitl.DeniedPath(sessionDir, actionID))
	if err != nil {
		t.Fatalf("read denied marker: %v", err)
	}
	if string(got) != reason {
		t.Errorf("denied marker body = %q; want %q", string(got), reason)
	}
	if _, err := os.Stat(hitl.ApprovedPath(sessionDir, actionID)); !os.IsNotExist(err) {
		t.Errorf("approved marker should not exist after deny: %v", err)
	}
}

func TestHITLApprove_DenyWithoutReasonUsesDefault(t *testing.T) {
	stateDir := setupHITLHome(t)
	sessionID := "sess-deny-default"
	actionID := "act-deny-4444"
	sessionDir := hitl.SessionDir(stateDir, sessionID)
	seedPending(t, sessionDir, actionID, sessionID)

	_, _, err := runHITL(t, "approve", sessionID, "--action", actionID, "--deny")
	if err != nil {
		t.Fatalf("hitl approve --deny: %v", err)
	}
	got, err := os.ReadFile(hitl.DeniedPath(sessionDir, actionID))
	if err != nil {
		t.Fatalf("read denied marker: %v", err)
	}
	if !strings.Contains(string(got), "denied via") {
		t.Errorf("default denial reason missing; got %q", string(got))
	}
}

func TestHITLApprove_NoPendingRequestErrors(t *testing.T) {
	setupHITLHome(t)
	// No pending file seeded — defaulting must surface a clear error.
	_, _, err := runHITL(t, "approve", "sess-empty")
	if err == nil {
		t.Fatal("expected error when no pending request exists")
	}
	if !strings.Contains(err.Error(), "no pending HITL request") {
		t.Errorf("error should mention no pending request: %v", err)
	}
}

func TestHITLApprove_RequiresSessionArg(t *testing.T) {
	setupHITLHome(t)
	_, _, err := runHITL(t, "approve")
	if err == nil {
		t.Fatal("expected error when session arg is omitted")
	}
}

func TestHITLApprove_ReasonWithoutDenyIsRejected(t *testing.T) {
	stateDir := setupHITLHome(t)
	sessionID := "sess-reason-no-deny"
	actionID := "act-no-deny"
	sessionDir := hitl.SessionDir(stateDir, sessionID)
	seedPending(t, sessionDir, actionID, sessionID)

	_, _, err := runHITL(t, "approve", sessionID, "--action", actionID, "--reason", "looks fine")
	if err == nil {
		t.Fatal("expected error when --reason supplied without --deny")
	}
	if !strings.Contains(err.Error(), "--deny") {
		t.Errorf("error should mention --deny requirement: %v", err)
	}
	// Neither marker should have been written.
	if _, err := os.Stat(hitl.ApprovedPath(sessionDir, actionID)); !os.IsNotExist(err) {
		t.Errorf("approved marker should not exist when validation rejected the call: %v", err)
	}
	if _, err := os.Stat(hitl.DeniedPath(sessionDir, actionID)); !os.IsNotExist(err) {
		t.Errorf("denied marker should not exist when validation rejected the call: %v", err)
	}
}

func TestHITLList_EmptyStateDirReportsNothing(t *testing.T) {
	setupHITLHome(t)
	out, _, err := runHITL(t, "list")
	if err != nil {
		t.Fatalf("hitl list: %v", err)
	}
	if !strings.Contains(out, "no pending HITL requests") {
		t.Errorf("expected friendly empty-state line, got: %q", out)
	}
}

func TestHITLList_ShowsPendingAcrossSessions(t *testing.T) {
	stateDir := setupHITLHome(t)
	for _, s := range []struct{ sess, act string }{
		{"sess-A", "act-A"},
		{"sess-B", "act-B"},
	} {
		seedPending(t, hitl.SessionDir(stateDir, s.sess), s.act, s.sess)
	}

	out, _, err := runHITL(t, "list")
	if err != nil {
		t.Fatalf("hitl list: %v", err)
	}
	for _, want := range []string{"sess-A", "act-A", "sess-B", "act-B", "SESSION", "ACTION_ID"} {
		if !strings.Contains(out, want) {
			t.Errorf("hitl list output missing %q: %s", want, out)
		}
	}
}

func TestHITLList_JSONOutputIsArray(t *testing.T) {
	stateDir := setupHITLHome(t)
	seedPending(t, hitl.SessionDir(stateDir, "sess-json"), "act-json", "sess-json")

	out, _, err := runHITL(t, "list", "--json")
	if err != nil {
		t.Fatalf("hitl list --json: %v", err)
	}
	var decoded []hitl.Pending
	if jerr := json.Unmarshal([]byte(out), &decoded); jerr != nil {
		t.Fatalf("decode JSON list: %v (out=%q)", jerr, out)
	}
	if len(decoded) != 1 || decoded[0].SessionID != "sess-json" || decoded[0].ActionID != "act-json" {
		t.Errorf("unexpected list payload: %+v", decoded)
	}
}

func TestHITLList_JSONOnEmptyIsEmptyArray(t *testing.T) {
	setupHITLHome(t)
	out, _, err := runHITL(t, "list", "--json")
	if err != nil {
		t.Fatalf("hitl list --json (empty): %v", err)
	}
	// Must serialize as `[]`, not `null`, so consumers can iterate
	// without nil-checking the array.
	if strings.TrimSpace(out) != "[]" {
		t.Errorf("expected `[]` on empty state, got %q", out)
	}
}

// `uta sessions` and the suspension notice show short ids; approving with
// one has to find the same request as the full id.
func TestHITLApprove_ShortSessionID(t *testing.T) {
	utaHome := setupHITLHome(t)
	const full = "be2c201d-15d8-4eb3-a2df-cc7db6beb6fb"
	app, err := newApp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Store.CreateSession(store.Session{ID: full, Goal: "g", Worker: "w", Status: "awaiting_signature", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	app.Close()

	dir := hitl.SessionDir(utaHome, full)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(hitl.Pending{ActionID: "g1-gate", SessionID: full, Action: "gate_choose",
		Prompt: "Ship or hold?", Options: []string{"ship", "hold"}})
	for _, name := range []string{"pending.json", "g1-gate.pending.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// A choice needs an option; the error names them.
	if _, _, err := runHITL(t, "approve", "be2c201d"); err == nil || !strings.Contains(err.Error(), "requires --option (allowed: ship, hold)") {
		t.Fatalf("err = %v", err)
	}
	out, _, err := runHITL(t, "approve", "be2c201d", "--option", "hold")
	if err != nil {
		t.Fatalf("approve with a short id: %v", err)
	}
	if !strings.Contains(out, full+"/g1-gate") {
		t.Errorf("output = %q, want the full session id", out)
	}
	marker, err := os.ReadFile(hitl.ApprovedPath(dir, "g1-gate"))
	if err != nil || strings.TrimSpace(string(marker)) != "hold" {
		t.Fatalf("approval marker = %q, %v", marker, err)
	}
}

func TestHITLNotify_DryRunRedactsAndSignsFromEnv(t *testing.T) {
	stateDir := setupHITLHome(t)
	sessionID := "sess-notify-dry"
	actionID := "act-notify-dry"
	sessionDir := hitl.SessionDir(stateDir, sessionID)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const fakeSecret = "ghp_999999999999999999999999999999999999"
	const signingSecret = "cli-signing-secret-at-least-16-bytes"
	t.Setenv(hitlWebhookSecretEnv, signingSecret)

	body, _ := json.Marshal(hitl.Pending{
		ActionID:    actionID,
		SessionID:   sessionID,
		Action:      "tool_call",
		Severity:    "high",
		Prompt:      "Approve command using " + fakeSecret + "?",
		Detail:      json.RawMessage(`{"token":"` + fakeSecret + `"}`),
		RequestedAt: "2026-12-23T10:00:00Z",
	})
	for _, path := range []string{hitl.PendingPath(sessionDir, actionID), filepath.Join(sessionDir, "pending.json")} {
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	out, _, err := runHITL(t, "notify",
		"--url", "https://hooks.example.com/uta",
		"--format", "webhook",
		"--callback-base", "https://uta.example.com/api/hitl/callback",
		"--dry-run",
	)
	if err != nil {
		t.Fatalf("hitl notify --dry-run: %v", err)
	}
	if strings.Contains(out, fakeSecret) || strings.Contains(out, signingSecret) {
		t.Fatalf("dry-run output leaked secret: %s", out)
	}
	if !strings.Contains(out, "[REDACTED:") {
		t.Errorf("expected redacted marker in dry-run output: %s", out)
	}
	if !strings.Contains(out, hitl.SignatureHeader) {
		t.Errorf("expected %s header in dry-run output: %s", hitl.SignatureHeader, out)
	}

	var preview struct {
		Format  string            `json:"format"`
		Headers map[string]string `json:"headers"`
		Body    struct {
			Callbacks *hitl.WebhookCallbacks `json:"callbacks"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(out), &preview); err != nil {
		t.Fatalf("unmarshal dry-run preview: %v\n%s", err, out)
	}
	if preview.Format != "webhook" {
		t.Errorf("format = %q, want webhook", preview.Format)
	}
	if preview.Body.Callbacks == nil || preview.Body.Callbacks.ApproveURL == "" {
		t.Fatalf("expected signed approve_url in preview: %+v", preview.Body.Callbacks)
	}
}

func TestHITLNotify_RejectsInsecureURLAndFlagSecret(t *testing.T) {
	setupHITLHome(t)
	if _, _, err := runHITL(t, "notify", "--url", "http://example.com/hook", "--dry-run"); err == nil {
		t.Fatal("expected error for plain http://example.com URL")
	}
	if _, _, err := runHITL(t, "notify", "--url", "https://example.com/hook", "--secret", "nope"); err == nil {
		t.Fatal("expected --secret flag to be rejected")
	}
}

func TestHITLVerifyCallback_AppliesValidToken(t *testing.T) {
	stateDir := setupHITLHome(t)
	sessionID := "sess-cb"
	actionID := "act-cb"
	sessionDir := hitl.SessionDir(stateDir, sessionID)
	seedPending(t, sessionDir, actionID, sessionID)

	const signingSecret = "verify-callback-secret-32-bytes!"
	t.Setenv(hitlWebhookSecretEnv, signingSecret)

	tok, err := hitl.SignAction(signingSecret, hitl.SignedAction{
		SessionID: sessionID,
		ActionID:  actionID,
		Decision:  "approve",
		ExpiresAt: time.Now().UTC().Add(5 * time.Minute).Unix(),
		Nonce:     "nonce-cli-1",
	})
	if err != nil {
		t.Fatalf("SignAction: %v", err)
	}

	out, _, err := runHITL(t, "verify-callback", "--token", tok, "--apply")
	if err != nil {
		t.Fatalf("verify-callback --apply: %v", err)
	}
	if !strings.Contains(out, "applied approve "+sessionID+"/"+actionID) {
		t.Errorf("unexpected stdout: %q", out)
	}
	if _, err := os.Stat(hitl.ApprovedPath(sessionDir, actionID)); err != nil {
		t.Errorf("approved marker not written: %v", err)
	}
}
