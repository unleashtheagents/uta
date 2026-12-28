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

func TestDemo_NoANSIOnNonTTYAndExactSubtaskCostSum(t *testing.T) {
	setupSessionsHome(t)

	cmd := newDemoCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--instant"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("uta demo --instant: %v", err)
	}
	if strings.Contains(out.String(), "\x1b[") {
		t.Errorf("non-TTY demo output must not contain ANSI escape codes:\n%q", out.String())
	}
	if !strings.Contains(out.String(), "$0.0058") {
		t.Errorf("expected $0.0058 in demo output:\n%s", out.String())
	}

	app, err := newApp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	sessions, err := app.Store.ListSessions(5, 0, "")
	if err != nil || len(sessions) == 0 {
		t.Fatalf("ListSessions: len=%d err=%v", len(sessions), err)
	}
	if !strings.Contains(sessions[0].MetaJSON, `"demo":true`) {
		t.Errorf("expected demo session MetaJSON to tag demo:true, got %q", sessions[0].MetaJSON)
	}
	subs, err := app.Store.SubtaskListBySession(sessions[0].ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	for _, st := range subs {
		var m struct {
			ExactUSD float64 `json:"exact_usd"`
		}
		_ = json.Unmarshal([]byte(st.MetaJSON), &m)
		sum += m.ExactUSD
	}
	if sum < 0.00579 || sum > 0.00581 {
		t.Errorf("seeded demo subtask exact_usd sum = %.6f, want 0.005800", sum)
	}
}
