package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/store"
)

func recordGovernanceSession(t *testing.T, id, secret string) {
	t.Helper()
	app, err := newApp(context.Background())
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer app.Close()

	created := time.Unix(1_700_050_000, 0).UTC()
	if err := app.Store.CreateSession(store.Session{
		ID:        id,
		Goal:      "release audit for " + id + " " + secret,
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: created,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	events := []struct {
		kind    string
		payload string
	}{
		{"goal_received", `{"goal":"deploy"}`},
		{"hitl_requested", `{"prompt":"approve prod deploy"}`},
		{"hitl_approved", `{"by":"tester@example.com"}`},
		{"capability_gate_denied", `{"tool":"raw_socket"}`},
		{"sentinel_alert", `{"rule":"env_probe"}`},
		{"gate_tampered", `{"file":"service_test.go"}`},
		{"budget_warning", `{"tokens_pct":80}`},
		{"gate_passed", `{"cmd":"go test ./..."}`},
		{"judge_completed", `{"passed":true}`},
		{"subtask_stdout", fmt.Sprintf(`{"line":"token=%s"}`, secret)},
	}
	for i, ev := range events {
		seq := int64(i + 1)
		ts := created.Add(time.Duration(seq) * time.Millisecond)
		if err := app.Store.InsertEvent(id, "", seq, ts, ev.kind, json.RawMessage(ev.payload)); err != nil {
			t.Fatalf("InsertEvent(%d): %v", seq, err)
		}
	}
}

func TestLedgerPackAndVerifyPack_SignedZipAndDirRoundTrip(t *testing.T) {
	home := ledgerHome(t)
	secret := strings.Join([]string{"AK", "IA", "IOSFODNN7EXAMPLE"}, "")
	recordGovernanceSession(t, "pack1111", secret)

	if _, _, err := runLedger(t, "keygen"); err != nil {
		t.Fatalf("keygen: %v", err)
	}
	pubPath := filepath.Join(home, ledger.DefaultPublicKeyName)

	tmp := t.TempDir()
	for _, fw := range []string{"eu-ai-act", "nist-ai-600-1", "soc2"} {
		zipName := fw + ".zip"
		zipPath := filepath.Join(tmp, zipName)
		out, code, err := runLedger(t, "pack", "latest", "--framework", fw, "-o", zipPath, "--sign", "--json")
		if err != nil || code != 0 {
			t.Fatalf("pack %s: code=%d err=%v\n%s", fw, code, err, out)
		}
		var summary struct {
			Output   string              `json:"output"`
			Manifest ledger.PackManifest `json:"manifest"`
		}
		if err := json.Unmarshal([]byte(out), &summary); err != nil {
			t.Fatalf("pack json (%s): %v\n%s", fw, err, out)
		}
		if summary.Manifest.Framework != fw || !summary.Manifest.Signed || !summary.Manifest.Redacted {
			t.Fatalf("unexpected manifest (%s): %+v", fw, summary.Manifest)
		}

		wantSigned := "signed (key " + summary.Manifest.KeyID + ")"
		vOut, vCode, vErr := runLedger(t, "verify-pack", zipPath, "--pub-key", pubPath)
		if vErr != nil || vCode != 0 || !strings.Contains(vOut, "verified") || !strings.Contains(vOut, wantSigned) {
			t.Fatalf("verify-pack (%s): code=%d err=%v\n%s", fw, vCode, vErr, vOut)
		}
	}

	// Directory pack: check required files, secret scrubbing, and tamper rejection.
	dirPath := filepath.Join(tmp, "eu-dir")
	if out, code, err := runLedger(t, "pack", "pack1111", "--framework", "eu-ai-act", "-o", dirPath, "--sign"); err != nil || code != 0 {
		t.Fatalf("pack dir: code=%d err=%v\n%s", code, err, out)
	}
	for _, member := range []string{
		ledger.PackFileManifest,
		ledger.PackFileManifestSig,
		ledger.PackFileSigningPub,
		ledger.PackFileControlsMD,
		ledger.PackFileControlsJSON,
		ledger.PackFileVerification,
		ledger.PackFileSessionJSON,
	} {
		data, err := os.ReadFile(filepath.Join(dirPath, member))
		if err != nil {
			t.Fatalf("missing pack member %s: %v", member, err)
		}
		if strings.Contains(string(data), secret) {
			t.Fatalf("pack member %s still contains unredacted secret", member)
		}
	}

	if out, code, err := runLedger(t, "verify-pack", dirPath, "--pub-key", pubPath); err != nil || code != 0 {
		t.Fatalf("verify-pack dir: code=%d err=%v\n%s", code, err, out)
	}

	// Tamper with controls.md inside the directory pack -> verify-pack exits 1.
	if err := os.WriteFile(filepath.Join(dirPath, ledger.PackFileControlsMD), []byte("# tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code, err := runLedger(t, "verify-pack", dirPath, "--pub-key", pubPath)
	if err != nil || code != 1 || !strings.Contains(out, "BROKEN") || !strings.Contains(out, "SHA-256 mismatch") {
		t.Fatalf("tampered dir verify-pack: code=%d err=%v\n%s", code, err, out)
	}

	// Broken session in SQLite cannot be packed.
	tamper(t, home, `DELETE FROM trajectory_events WHERE session_id = 'pack1111' AND seq = 5`)
	if _, _, err := runLedger(t, "pack", "pack1111", "--framework", "soc2", "-o", filepath.Join(tmp, "bad.zip")); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("expected error packing broken session, got %v", err)
	}
}

func TestLedgerPack_Arguments(t *testing.T) {
	ledgerHome(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"pack", "latest"}, "--framework"},
		{[]string{"pack", "latest", "--framework", "invalid", "-o", "out.zip"}, "unsupported framework"},
		{[]string{"pack", "latest", "--framework", "soc2"}, "pass -o"},
	} {
		if _, _, err := runLedger(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q", tc.args, err, tc.want)
		}
	}
}
