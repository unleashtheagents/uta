package export

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/store"
)

// A key-shaped value, assembled at runtime so the source holds no literal
// that push protection would flag (see internal/redact/redact_test.go).
func fakeKey() string { return strings.Join([]string{"AKIA", "IOSFODNN7EXAMPLE"}, "") }

// chainedSession records a session of four events; the third carries a
// secret-shaped value that a redacted export scrubs.
func chainedSession(t *testing.T, s *store.Store, id string) {
	t.Helper()
	s.SetPrincipal(func() store.Principal {
		return store.Principal{ID: "dev@example.com", Source: "git", Surface: "cli"}
	})
	created := time.Unix(1_700_000_000, 123).UTC()
	if err := s.CreateSession(store.Session{ID: id, Goal: "g", Worker: "w", Status: "done", CreatedAt: created}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	payloads := []string{
		`{"hello":"world"}`,
		`{"html":"<b>bold & more</b>","n":1.50}`,
		fmt.Sprintf(`{"line":"export AWS_ACCESS_KEY_ID=%s"}`, fakeKey()),
		`{"status":"ok"}`,
	}
	for i, p := range payloads {
		if err := s.InsertEvent(id, "", int64(i+1), created.Add(time.Duration(i+1)*time.Millisecond), "subtask_stdout", json.RawMessage(p)); err != nil {
			t.Fatalf("InsertEvent: %v", err)
		}
	}
}

// throughFile writes an export the way the CLI does and reads it back.
func throughFile(t *testing.T, exp *Export) *Export {
	t.Helper()
	data, err := json.MarshalIndent(exp, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back Export
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return &back
}

func TestLedger_UnredactedExportVerifiesInFull(t *testing.T) {
	s := newTestStore(t)
	chainedSession(t, s, "s1")
	exp, err := Run(s, t.TempDir(), Options{SessionID: "s1", NoRedact: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if exp.Sessions[0].Ledger == nil || exp.Sessions[0].Ledger.Count != 4 || exp.Sessions[0].Ledger.PrincipalID != "dev@example.com" {
		t.Fatalf("session ledger = %+v", exp.Sessions[0].Ledger)
	}
	// The file's JSON encoder re-indents and HTML-escapes the payloads; the
	// hashes must survive that.
	reports := VerifyLedger(throughFile(t, exp))
	if len(reports) != 1 || reports[0].Status != ledger.StatusVerified || reports[0].Chained != 4 || reports[0].Unchecked != 0 {
		t.Fatalf("reports = %+v", reports)
	}
}

func TestLedger_RedactedExportKeepsTheChainAndSaysWhatItCannotCheck(t *testing.T) {
	s := newTestStore(t)
	chainedSession(t, s, "s1")
	exp, err := Run(s, t.TempDir(), Options{SessionID: "s1"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	data, _ := json.Marshal(exp)
	if strings.Contains(string(data), fakeKey()) {
		t.Fatal("the secret survived a redacted export")
	}
	var marked []int64
	for _, ev := range exp.Events {
		if ev.Redacted {
			marked = append(marked, ev.Seq)
		}
	}
	if len(marked) != 1 || marked[0] != 3 {
		t.Fatalf("redacted events = %v, want [3]", marked)
	}
	rep := VerifyLedger(throughFile(t, exp))[0]
	if rep.Status != ledger.StatusVerified || rep.Unchecked != 1 || rep.Chained != 4 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestLedger_EditedExportFileIsCaught(t *testing.T) {
	s := newTestStore(t)
	chainedSession(t, s, "s1")
	fresh := func() *Export {
		exp, err := Run(s, t.TempDir(), Options{SessionID: "s1"})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		return throughFile(t, exp)
	}

	exp := fresh()
	exp.Events[0].Payload = json.RawMessage(`{"hello":"mars"}`)
	if rep := VerifyLedger(exp)[0]; rep.Status != ledger.StatusBroken || rep.Problems[0].Code != ledger.ProblemContent {
		t.Fatalf("edited payload: %+v", rep)
	}

	exp = fresh()
	exp.Events = append(exp.Events[:1:1], exp.Events[2:]...)
	if rep := VerifyLedger(exp)[0]; rep.Status != ledger.StatusBroken || rep.Problems[0].Code != ledger.ProblemMissing {
		t.Fatalf("removed event: %+v", rep)
	}

	exp = fresh()
	exp.Sessions[0].Ledger.PrincipalID = "someone.else@example.com"
	if rep := VerifyLedger(exp)[0]; rep.Status != ledger.StatusBroken || rep.Problems[0].Code != ledger.ProblemSeal {
		t.Fatalf("rewritten principal: %+v", rep)
	}
}

func TestLedger_ImportRestoresTheChainAsRecorded(t *testing.T) {
	src := newTestStore(t)
	chainedSession(t, src, "s1")
	want, _ := src.LedgerEvents("s1")
	wantSess, _ := src.LedgerSession("s1")

	for _, tc := range []struct {
		name     string
		noRedact bool
		origin   string
	}{
		{"unredacted", true, "import"},
		{"redacted", false, "import-redacted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp, err := Run(src, t.TempDir(), Options{SessionID: "s1", NoRedact: tc.noRedact})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			dst := newTestStore(t)
			// The importing machine has another principal; the session must
			// keep the one it was recorded with.
			dst.SetPrincipal(func() store.Principal {
				return store.Principal{ID: "importer@example.com", Source: "git", Surface: "cli"}
			})
			if _, err := Restore(dst, t.TempDir(), throughFile(t, exp), ImportOptions{SkipHashCheck: true}); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			led, err := dst.LedgerSession("s1")
			if err != nil {
				t.Fatal(err)
			}
			if led.Origin != tc.origin || led.Head != wantSess.Head || led.Count != 4 || led.PrincipalID != "dev@example.com" {
				t.Fatalf("restored chain state = %+v", led)
			}
			got, _ := dst.LedgerEvents("s1")
			if len(got) != len(want) {
				t.Fatalf("events = %d, want %d", len(got), len(want))
			}
			for i := range got {
				if got[i].Hash != want[i].Hash || got[i].PrevHash != want[i].PrevHash || got[i].Pos != want[i].Pos {
					t.Errorf("event %d: chain fields were not restored as recorded", i+1)
				}
			}
		})
	}
}

// An export written by a uta without the ledger has no chain fields. It
// imports as an unchained session.
func TestLedger_ImportOfAnExportWithoutChain(t *testing.T) {
	src := newTestStore(t)
	chainedSession(t, src, "s1")
	exp, err := Run(src, t.TempDir(), Options{SessionID: "s1", NoRedact: true})
	if err != nil {
		t.Fatal(err)
	}
	exp.Sessions[0].Ledger = nil
	for i := range exp.Events {
		exp.Events[i].Pos, exp.Events[i].PrevHash, exp.Events[i].Hash = 0, "", ""
	}
	if rep := VerifyLedger(exp)[0]; rep.Status != ledger.StatusUnchained {
		t.Fatalf("file report = %+v", rep)
	}
	dst := newTestStore(t)
	if _, err := Restore(dst, t.TempDir(), exp, ImportOptions{SkipHashCheck: true}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	led, _ := dst.LedgerSession("s1")
	if led.Head != "" || led.Count != 0 || led.Origin != "" {
		t.Fatalf("chain state = %+v", led)
	}
}

// The per-event "redacted" mark excuses a content difference. It only counts
// in a file whose header says the export was redacted, so the mark cannot be
// added to an unredacted file to cover an edit.
func TestLedger_RedactedMarkNeedsARedactedExport(t *testing.T) {
	s := newTestStore(t)
	chainedSession(t, s, "s1")
	exp, err := Run(s, t.TempDir(), Options{SessionID: "s1", NoRedact: true})
	if err != nil {
		t.Fatal(err)
	}
	exp = throughFile(t, exp)
	exp.Events[0].Payload = json.RawMessage(`{"hello":"mars"}`)
	exp.Events[0].Redacted = true
	if rep := VerifyLedger(exp)[0]; rep.Status != ledger.StatusBroken {
		t.Fatalf("an edit hidden behind a redaction mark went unnoticed: %+v", rep)
	}
}
