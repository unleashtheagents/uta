package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestDemo_RecordsVerifiableHashChainedSession(t *testing.T) {
	setupSessionsHome(t)

	cmd := newDemoCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--instant", "--json"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("uta demo --instant --json: %v", err)
	}

	var payload struct {
		SessionID  string  `json:"session_id"`
		ShortID    string  `json:"short_id"`
		Recorded   bool    `json:"recorded"`
		Subtasks   int     `json:"subtasks"`
		SentinelMS int     `json:"sentinel_ms"`
		SavingsPct float64 `json:"savings_pct"`
	}
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("decode json: %v\nraw: %s", err, out.String())
	}
	if !payload.Recorded || payload.SessionID == "" || payload.Subtasks != 3 {
		t.Fatalf("unexpected demo payload: %+v", payload)
	}

	// Verify the SHA-256 ledger chain of the demo session passes `uta ledger verify`.
	lcmd := newLedgerCmd()
	var lout bytes.Buffer
	lcmd.SetOut(&lout)
	lcmd.SetErr(&lout)
	lcmd.SetArgs([]string{"verify", payload.ShortID})
	if err := lcmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ledger verify demo session: %v\nout: %s", err, lout.String())
	}
	if !strings.Contains(lout.String(), "verified") {
		t.Errorf("expected ledger verified output, got:\n%s", lout.String())
	}
}
