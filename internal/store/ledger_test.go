package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/ledger"
)

// verifyStored runs the ledger check over what is in the database.
func verifyStored(t *testing.T, s *Store, id string) ledger.Report {
	t.Helper()
	led, err := s.LedgerSession(id)
	if err != nil {
		t.Fatalf("LedgerSession: %v", err)
	}
	rows, err := s.LedgerEvents(id)
	if err != nil {
		t.Fatalf("LedgerEvents: %v", err)
	}
	events := make([]ledger.Event, 0, len(rows))
	for _, r := range rows {
		events = append(events, ledger.Event{
			EventData: ledger.EventData{SessionID: r.SessionID, SubtaskID: r.SubtaskID, Pos: r.Pos, Seq: r.Seq,
				TsNano: r.Ts.UnixNano(), Kind: r.Kind, Payload: r.Payload},
			PrevHash: r.PrevHash, Hash: r.Hash,
		})
	}
	return ledger.Verify(ledger.Session{Seal: led.Seal(), Head: led.Head, Count: led.Count}, events, ledger.Options{})
}

func ledgerSession(t *testing.T, s *Store, id string, events int) {
	t.Helper()
	if err := s.CreateSession(Session{ID: id, Goal: "g", Worker: "w", Status: "running", CreatedAt: time.Unix(1_700_000_000, 42)}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 1; i <= events; i++ {
		payload := json.RawMessage(fmt.Sprintf(`{"n":%d,"text":"<step %d> & more"}`, i, i))
		if err := s.InsertEvent(id, "", int64(i), time.Unix(1_700_000_000, int64(i)), "subtask_stdout", payload); err != nil {
			t.Fatalf("InsertEvent %d: %v", i, err)
		}
	}
}

func problemCodes(r ledger.Report) string {
	var c []string
	for _, p := range r.Problems {
		c = append(c, fmt.Sprintf("%s@%d", p.Code, p.Pos))
	}
	return strings.Join(c, ",")
}

func TestLedger_EventsAreChainedOnWrite(t *testing.T) {
	s := newTestStore(t)
	s.SetPrincipal(func() Principal { return Principal{ID: "dev@example.com", Source: "git", Surface: "cli"} })
	ledgerSession(t, s, "s1", 5)

	led, err := s.LedgerSession("s1")
	if err != nil {
		t.Fatal(err)
	}
	if led.PrincipalID != "dev@example.com" || led.PrincipalSource != "git" || led.Surface != "cli" {
		t.Errorf("principal not sealed into the session: %+v", led)
	}
	if led.Count != 5 || len(led.Head) != 64 || led.Base != 0 || led.Origin != "" {
		t.Errorf("chain state = %+v", led)
	}
	rows, _ := s.LedgerEvents("s1")
	if len(rows) != 5 {
		t.Fatalf("events = %d", len(rows))
	}
	if rows[0].PrevHash != ledger.Genesis(led.Seal()) {
		t.Error("the first event is not chained to the session's seal")
	}
	for i, r := range rows {
		if r.Pos != int64(i+1) || len(r.Hash) != 64 {
			t.Errorf("event %d: pos=%d hash=%q", i, r.Pos, r.Hash)
		}
		if i > 0 && r.PrevHash != rows[i-1].Hash {
			t.Errorf("event %d does not point at event %d", i+1, i)
		}
	}
	if rows[4].Hash != led.Head {
		t.Error("the session's head is not the last event's hash")
	}
	if rep := verifyStored(t, s, "s1"); rep.Status != ledger.StatusVerified || rep.Chained != 5 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestLedger_NewSessionStartsAtItsSeal(t *testing.T) {
	s := newTestStore(t)
	ledgerSession(t, s, "empty", 0)
	led, _ := s.LedgerSession("empty")
	if led.Head != ledger.Genesis(led.Seal()) || led.Count != 0 {
		t.Fatalf("chain state = %+v", led)
	}
	if rep := verifyStored(t, s, "empty"); rep.Status != ledger.StatusVerified {
		t.Fatalf("report = %+v", rep)
	}
}

func TestLedger_TamperingInTheDatabaseIsLocated(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want string
	}{
		{"payload edited", `UPDATE trajectory_events SET payload_json = '{"n":3,"text":"edited"}' WHERE session_id = 's' AND seq = 3`, "content@3"},
		{"kind edited", `UPDATE trajectory_events SET kind = 'hitl_approved' WHERE session_id = 's' AND seq = 2`, "content@2"},
		{"event deleted", `DELETE FROM trajectory_events WHERE session_id = 's' AND seq = 4`, "missing@5"},
		{"last event deleted", `DELETE FROM trajectory_events WHERE session_id = 's' AND seq = 6`, "head@0"},
		{"all events deleted", `DELETE FROM trajectory_events WHERE session_id = 's'`, "head@0"},
		{"principal rewritten", `UPDATE sessions SET principal_id = 'someone.else@example.com' WHERE id = 's'`, "seal@1"},
		{"unhashed event slipped in", `INSERT INTO trajectory_events (session_id, seq, ts, kind, payload_json) VALUES ('s', 7, 1, 'hitl_approved', '{}')`, "unhashed@0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			s.SetPrincipal(func() Principal { return Principal{ID: "dev@example.com", Source: "git", Surface: "cli"} })
			ledgerSession(t, s, "s", 6)
			if _, err := s.DB.Exec(tc.sql); err != nil {
				t.Fatalf("tamper: %v", err)
			}
			rep := verifyStored(t, s, "s")
			if rep.Status != ledger.StatusBroken || problemCodes(rep) != tc.want {
				t.Fatalf("problems = %q, want %q\n%+v", problemCodes(rep), tc.want, rep)
			}
		})
	}
}

// Whitespace and escaping are not content: a payload that was re-encoded
// (as an export file does) still matches its hash.
func TestLedger_ReencodedPayloadStillMatches(t *testing.T) {
	s := newTestStore(t)
	ledgerSession(t, s, "s", 2)
	if _, err := s.DB.Exec(`UPDATE trajectory_events SET payload_json = '{ "text" : "<step 1> & more", "n" : 1 }' WHERE session_id = 's' AND seq = 1`); err != nil {
		t.Fatal(err)
	}
	if rep := verifyStored(t, s, "s"); rep.Status != ledger.StatusVerified {
		t.Fatalf("report = %+v", rep)
	}
}

func TestLedger_ConcurrentWritersFormOneChain(t *testing.T) {
	s := newTestStore(t)
	ledgerSession(t, s, "busy", 0)
	const writers, each = 12, 20
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				seq := int64(w*each + i + 1)
				if err := s.InsertEvent("busy", fmt.Sprintf("t%d", w), seq, time.Unix(1_700_000_001, seq), "subtask_stdout", json.RawMessage(`{"w":1}`)); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("InsertEvent: %v", err)
	}
	rep := verifyStored(t, s, "busy")
	if rep.Status != ledger.StatusVerified || rep.Chained != writers*each {
		t.Fatalf("report = %+v", rep)
	}
}

// A second process opening the same database must extend the same chain.
func TestLedger_TwoHandlesExtendOneChain(t *testing.T) {
	s := newTestStore(t)
	ledgerSession(t, s, "shared", 3)
	other, err := Open(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for i := 4; i <= 6; i++ {
		target := s
		if i%2 == 0 {
			target = other
		}
		if err := target.InsertEvent("shared", "", int64(i), time.Unix(1_700_000_002, int64(i)), "k", nil); err != nil {
			t.Fatalf("InsertEvent %d: %v", i, err)
		}
	}
	rep := verifyStored(t, s, "shared")
	if rep.Status != ledger.StatusVerified || rep.Chained != 6 {
		t.Fatalf("report = %+v", rep)
	}
}

// A session recorded by an older uta has no chain. It stays "unchained"
// until it is continued; from then on new events are chained and the seal
// remembers how many came before.
func TestLedger_SessionFromBeforeTheLedger(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.DB.Exec(`INSERT INTO sessions (id, goal, worker, status, created_at) VALUES ('old', 'g', 'w', 'done', 1700000000000000000)`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if _, err := s.DB.Exec(`INSERT INTO trajectory_events (session_id, seq, ts, kind, payload_json) VALUES ('old', ?, ?, 'k', '{}')`, i, i); err != nil {
			t.Fatal(err)
		}
	}
	rep := verifyStored(t, s, "old")
	if rep.Status != ledger.StatusUnchained || rep.Unchained != 3 {
		t.Fatalf("report before continuing = %+v", rep)
	}

	for i := 4; i <= 5; i++ {
		if err := s.InsertEvent("old", "", int64(i), time.Unix(1_700_000_100, int64(i)), "k", nil); err != nil {
			t.Fatalf("InsertEvent: %v", err)
		}
	}
	led, _ := s.LedgerSession("old")
	if led.Base != 3 || led.Count != 2 {
		t.Fatalf("chain state = %+v", led)
	}
	rep = verifyStored(t, s, "old")
	if rep.Status != ledger.StatusVerified || rep.Unchained != 3 || rep.Chained != 2 {
		t.Fatalf("report after continuing = %+v", rep)
	}

	// The unchained part is counted in the seal, so it cannot shrink.
	if _, err := s.DB.Exec(`DELETE FROM trajectory_events WHERE session_id = 'old' AND seq = 2`); err != nil {
		t.Fatal(err)
	}
	if rep := verifyStored(t, s, "old"); rep.Status != ledger.StatusBroken || problemCodes(rep) != "unhashed@0" {
		t.Fatalf("report = %+v", rep)
	}
}

func TestLedger_EventForAMissingSessionIsRefused(t *testing.T) {
	s := newTestStore(t)
	err := s.InsertEvent("nope", "", 1, time.Now(), "k", nil)
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("err = %v", err)
	}
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM trajectory_events`).Scan(&n)
	if n != 0 {
		t.Errorf("an event row was written for a session that does not exist")
	}
}

func TestLedger_PrincipalIsResolvedOnceAndOnlyWhenNeeded(t *testing.T) {
	s := newTestStore(t)
	calls := 0
	s.SetPrincipal(func() Principal {
		calls++
		return Principal{ID: "svc-deploy", Source: "env", Surface: "ci"}
	})
	if _, err := s.ListSessions(0, 0, ""); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("the principal was resolved without a session being created")
	}
	ledgerSession(t, s, "a", 1)
	ledgerSession(t, s, "b", 1)
	if calls != 1 {
		t.Fatalf("resolver calls = %d, want 1", calls)
	}
	s.SetSurface("mcp")
	ledgerSession(t, s, "c", 0)
	a, _ := s.LedgerSession("a")
	c, _ := s.LedgerSession("c")
	if a.Surface != "ci" || c.Surface != "mcp" || c.PrincipalID != "svc-deploy" {
		t.Errorf("a = %+v, c = %+v", a, c)
	}
}

func TestLedger_NoPrincipalConfigured(t *testing.T) {
	s := newTestStore(t)
	ledgerSession(t, s, "anon", 2)
	led, _ := s.LedgerSession("anon")
	if led.PrincipalID != "" || led.PrincipalSource != "" {
		t.Errorf("principal = %+v", led)
	}
	if rep := verifyStored(t, s, "anon"); rep.Status != ledger.StatusVerified {
		t.Fatalf("report = %+v", rep)
	}
}

func TestLedger_SessionSurfaceOverridesStoreDefault(t *testing.T) {
	s := newTestStore(t)
	s.SetPrincipal(func() Principal { return Principal{ID: "dev@example.com", Source: "git", Surface: "cli"} })

	// Per-session Surface overrides the resolver surface without mutating store state.
	if err := s.CreateSession(Session{
		ID:        "override-resolver",
		Goal:      "g",
		Worker:    "w",
		Status:    "running",
		CreatedAt: time.Unix(1_700_000_000, 1),
		Surface:   "mcp",
	}); err != nil {
		t.Fatalf("CreateSession(override-resolver): %v", err)
	}
	ledgerSession(t, s, "fallback-resolver", 1)

	// Per-session Surface also overrides SetSurface, while empty falls back to SetSurface.
	s.SetSurface("web")
	if err := s.CreateSession(Session{
		ID:        "override-default",
		Goal:      "g",
		Worker:    "w",
		Status:    "running",
		CreatedAt: time.Unix(1_700_000_000, 2),
		Surface:   "acp",
	}); err != nil {
		t.Fatalf("CreateSession(override-default): %v", err)
	}
	ledgerSession(t, s, "fallback-default", 1)

	want := map[string]string{
		"override-resolver": "mcp",
		"fallback-resolver": "cli",
		"override-default":  "acp",
		"fallback-default":  "web",
	}
	for id, wantSurface := range want {
		led, err := s.LedgerSession(id)
		if err != nil {
			t.Fatalf("LedgerSession(%s): %v", id, err)
		}
		if led.Surface != wantSurface {
			t.Errorf("session %s surface = %q, want %q", id, led.Surface, wantSurface)
		}
		if led.PrincipalID != "dev@example.com" || led.PrincipalSource != "git" {
			t.Errorf("session %s principal = %+v, want dev@example.com/git", id, led)
		}
		if rep := verifyStored(t, s, id); rep.Status != ledger.StatusVerified {
			t.Errorf("session %s verify = %+v", id, rep)
		}
	}

	t.Run("concurrent two-surface CreateSession", func(t *testing.T) {
		const perSurface = 25
		surfaces := []string{"web", "acp"}
		var wg sync.WaitGroup
		errs := make(chan error, len(surfaces)*perSurface)
		for _, surf := range surfaces {
			for i := 0; i < perSurface; i++ {
				wg.Add(1)
				go func(surface string, n int) {
					defer wg.Done()
					id := fmt.Sprintf("conc-%s-%d", surface, n)
					if err := s.CreateSession(Session{
						ID:        id,
						Goal:      "g",
						Worker:    "w",
						Status:    "running",
						CreatedAt: time.Unix(1_700_000_100, int64(n)),
						Surface:   surface,
					}); err != nil {
						errs <- fmt.Errorf("CreateSession(%s): %w", id, err)
					}
				}(surf, i)
			}
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		for _, surf := range surfaces {
			for i := 0; i < perSurface; i++ {
				id := fmt.Sprintf("conc-%s-%d", surf, i)
				led, err := s.LedgerSession(id)
				if err != nil {
					t.Fatalf("LedgerSession(%s): %v", id, err)
				}
				if led.Surface != surf {
					t.Errorf("session %s surface = %q, want %q", id, led.Surface, surf)
				}
				if rep := verifyStored(t, s, id); rep.Status != ledger.StatusVerified {
					t.Errorf("session %s verify = %+v", id, rep)
				}
			}
		}
	})
}

// BenchmarkInsertEvent measures the cost of recording one event, which is on
// the path of every streamed line of worker output.
func BenchmarkInsertEvent(b *testing.B) {
	s, err := Open(b.TempDir() + "/bench.db")
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateSession(Session{ID: "bench", Goal: "g", Worker: "w", Status: "running", CreatedAt: time.Unix(1_700_000_000, 0)}); err != nil {
		b.Fatal(err)
	}
	payload := json.RawMessage(`{"line":"=== RUN   TestSomething/with_a_reasonably_long_name","stream":"stdout","n":12345}`)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.InsertEvent("bench", "t1", int64(i+1), time.Unix(1_700_000_000, int64(i)), "subtask_stdout", payload); err != nil {
			b.Fatal(err)
		}
	}
}
