package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func TestDemoCmd_FastOfflineZeroKeys(t *testing.T) {
	// Isolate HOME / UTA_HOME to an empty temp dir and clear provider API keys.
	emptyHome := t.TempDir()
	t.Setenv("HOME", emptyHome)
	t.Setenv("UTA_HOME", emptyHome)
	t.Setenv("NEBIUS_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("NO_COLOR", "1")

	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd := newDemoCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--fast"})

	start := time.Now()
	if err := cmd.Execute(); err != nil {
		t.Fatalf("uta demo --fast failed: %v (stderr: %s)", err, errOut.String())
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("uta demo --fast took too long: %v", elapsed)
	}

	got := out.String()
	for _, want := range []string{
		"verifyguard",
		"t.Skip",
		"[REDACTED:sk-key]",
		"BLOCKED",
		"verified",
		"broken",
		"all-Ultra",
		"uta serve --web --demo --open",
		"uta doctor",
		"uta run -g",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("demo output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, demoSyntheticSecret()) {
		t.Fatalf("demo output leaked unredacted synthetic secret:\n%s", got)
	}

	// Real/isolated UTA_HOME must remain completely untouched.
	entries, err := os.ReadDir(emptyHome)
	if err != nil {
		t.Fatalf("readdir emptyHome: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("demo polluted UTA_HOME %s: %v", emptyHome, entries)
	}
}

func TestDemoCmd_InstantAndJSONIsolated(t *testing.T) {
	emptyHome := t.TempDir()
	t.Setenv("HOME", emptyHome)
	t.Setenv("UTA_HOME", emptyHome)
	t.Setenv("NO_COLOR", "1")

	cmd := newDemoCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--instant", "--json", "--no-record"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("uta demo --instant --json --no-record: %v", err)
	}

	var payload struct {
		SessionID      string  `json:"session_id"`
		ShortID        string  `json:"short_id"`
		Recorded       bool    `json:"recorded"`
		Isolated       bool    `json:"isolated"`
		Subtasks       int     `json:"subtasks"`
		SentinelMS     int     `json:"sentinel_ms"`
		SavingsPct     float64 `json:"savings_pct"`
		LedgerStatus   string  `json:"ledger_status"`
		TamperedStatus string  `json:"tampered_status"`
	}
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("decode json: %v\nraw: %s", err, out.String())
	}
	if payload.Recorded || !payload.Isolated || payload.SessionID != demoPrimarySessionID || payload.Subtasks != 4 {
		t.Fatalf("unexpected isolated demo payload: %+v", payload)
	}
	if payload.LedgerStatus != string(ledger.StatusVerified) || payload.TamperedStatus != string(ledger.StatusBroken) {
		t.Errorf("unexpected ledger statuses: primary=%q tampered=%q", payload.LedgerStatus, payload.TamperedStatus)
	}
	if strings.Contains(out.String(), demoSyntheticSecret()) {
		t.Fatalf("demo json leaked synthetic secret:\n%s", out.String())
	}

	entries, err := os.ReadDir(emptyHome)
	if err != nil {
		t.Fatalf("readdir emptyHome: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("isolated demo polluted UTA_HOME %s: %v", emptyHome, entries)
	}
}

func TestDemo_RecordsVerifiableHashChainedSession(t *testing.T) {
	setupSessionsHome(t)

	cmd := newDemoCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--instant", "--json", "--record"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("uta demo --instant --json --record: %v", err)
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

func TestDemoSeedData_LedgerHITLMemoryWhiteboardAndRedaction(t *testing.T) {
	app, tmpDir, cleanup, err := openDemoTempApp("web")
	if err != nil {
		t.Fatalf("openDemoTempApp: %v", err)
	}
	summary, err := seedDemoData(app.Store, app.StateDir)
	if err != nil {
		cleanup()
		t.Fatalf("seedDemoData: %v", err)
	}
	if err := seedDemoLimits(app.GlobalHome); err != nil {
		cleanup()
		t.Fatalf("seedDemoLimits: %v", err)
	}

	if summary.PrimaryReport.Status != ledger.StatusVerified {
		t.Errorf("primary ledger status = %q, want %q", summary.PrimaryReport.Status, ledger.StatusVerified)
	}
	if summary.TamperedReport.Status != ledger.StatusBroken {
		t.Errorf("tampered ledger status = %q, want %q", summary.TamperedReport.Status, ledger.StatusBroken)
	}
	if len(summary.TamperedReport.Problems) == 0 || summary.TamperedReport.Problems[0].Code != ledger.ProblemContent {
		t.Errorf("tampered problems = %+v, want content mismatch", summary.TamperedReport.Problems)
	}

	// Pending HITL action exists and is readable.
	pending, err := hitl.ListPending(app.StateDir)
	if err != nil {
		t.Fatalf("hitl.ListPending: %v", err)
	}
	if len(pending) != 1 || pending[0].ActionID != summary.HITLActionID {
		t.Fatalf("pending HITL = %+v, want 1 item with action %q", pending, summary.HITLActionID)
	}

	// Sentinel alert exists in last 24h.
	alerts, err := app.Store.ListSentinelAlertsSince(time.Now().Add(-24*time.Hour), 10)
	if err != nil || len(alerts) == 0 {
		t.Fatalf("expected seeded sentinel alert, got len=%d err=%v", len(alerts), err)
	}

	// Bi-temporal memory has active and historical (superseded) facts.
	mem := memory.New(app.Store.DB)
	active, err := mem.List(memory.ListOptions{IncludeHistorical: false})
	if err != nil || len(active) < 3 {
		t.Fatalf("active memory facts = %d err=%v, want >=3", len(active), err)
	}
	allFacts, err := mem.List(memory.ListOptions{IncludeHistorical: true})
	if err != nil || len(allFacts) <= len(active) {
		t.Fatalf("expected superseded historical fact (all=%d active=%d err=%v)", len(allFacts), len(active), err)
	}

	// Whiteboard entries seeded.
	wb := whiteboard.New(app.Store.DB)
	wbList, err := wb.List(10)
	if err != nil || len(wbList) < 3 {
		t.Fatalf("whiteboard entries = %d err=%v, want >=3", len(wbList), err)
	}

	// Verify embedded web handler redacts synthetic secret and serves cost budgets.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handler, _, _ := newWebServerHandler(ctx, app, &bytes.Buffer{}, "")

	req := httptest.NewRequest(http.MethodGet, "/api/replay?session="+demoPrimarySessionID, nil)
	req.Host = "127.0.0.1:8080"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/replay status = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, demoSyntheticSecret()) {
		t.Fatalf("/api/replay leaked synthetic secret!")
	}
	if !strings.Contains(body, "[REDACTED:sk-key]") {
		t.Fatalf("/api/replay missing redacted marker:\n%s", body)
	}

	costReq := httptest.NewRequest(http.MethodGet, "/api/cost?window=24h", nil)
	costReq.Host = "127.0.0.1:8080"
	costRec := httptest.NewRecorder()
	handler.ServeHTTP(costRec, costReq)
	if costRec.Code != http.StatusOK {
		t.Fatalf("/api/cost status = %d: %s", costRec.Code, costRec.Body.String())
	}
	var costPayload struct {
		Budget struct {
			Providers []map[string]any `json:"providers"`
		} `json:"budget"`
	}
	if err := json.Unmarshal(costRec.Body.Bytes(), &costPayload); err != nil {
		t.Fatalf("decode /api/cost: %v", err)
	}
	if len(costPayload.Budget.Providers) < 3 {
		t.Fatalf("expected >=3 seeded provider budgets, got %d", len(costPayload.Budget.Providers))
	}

	// Cleanup must delete temp dir completely.
	cleanup()
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not remove demo temp dir %s (err=%v)", tmpDir, err)
	}
}
