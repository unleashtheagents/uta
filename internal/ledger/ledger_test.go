package ledger

import (
	"fmt"
	"strings"
	"testing"
)

// chain builds a valid session of n events and returns it with its state.
func chain(n int) (Session, []Event) {
	seal := Seal{
		SessionID:       "sess-1",
		CreatedAtNano:   1700000000000000000,
		PrincipalID:     "dev@example.com",
		PrincipalSource: "git",
		Surface:         "cli",
	}
	prev := Genesis(seal)
	events := make([]Event, 0, n)
	for i := 1; i <= n; i++ {
		d := EventData{
			SessionID: seal.SessionID,
			SubtaskID: fmt.Sprintf("t%d", i%3),
			Pos:       int64(i),
			Seq:       int64(i),
			TsNano:    seal.CreatedAtNano + int64(i)*1000,
			Kind:      "subtask_stdout",
			Payload:   []byte(fmt.Sprintf(`{"line":"step %d","n":%d}`, i, i)),
		}
		h := EventHash(prev, d)
		events = append(events, Event{EventData: d, PrevHash: prev, Hash: h})
		prev = h
	}
	return Session{Seal: seal, Head: prev, Count: int64(n)}, events
}

func codes(r Report) string {
	var c []string
	for _, p := range r.Problems {
		c = append(c, fmt.Sprintf("%s@%d", p.Code, p.Pos))
	}
	return strings.Join(c, ",")
}

func TestVerify_IntactChain(t *testing.T) {
	sess, events := chain(6)
	rep := Verify(sess, events, Options{})
	if rep.Status != StatusVerified || rep.Chained != 6 || rep.Head != sess.Head || len(rep.Problems) != 0 {
		t.Fatalf("report = %+v", rep)
	}
	// The order rows arrive in does not matter; the positions do.
	shuffled := []Event{events[3], events[0], events[5], events[1], events[4], events[2]}
	if rep := Verify(sess, shuffled, Options{}); rep.Status != StatusVerified {
		t.Fatalf("shuffled rows: %+v", rep)
	}
}

func TestVerify_EmptyChainedSession(t *testing.T) {
	sess, _ := chain(0)
	rep := Verify(sess, nil, Options{})
	if rep.Status != StatusVerified || rep.Head != Genesis(sess.Seal) {
		t.Fatalf("report = %+v", rep)
	}
}

func TestVerify_NamesWhatWasDone(t *testing.T) {
	tests := []struct {
		name   string
		tamper func(sess *Session, events []Event) []Event
		want   string
	}{
		{
			name: "payload edited",
			tamper: func(_ *Session, ev []Event) []Event {
				ev[2].Payload = []byte(`{"line":"step 3","n":300}`)
				return ev
			},
			want: "content@3",
		},
		{
			name: "kind edited",
			tamper: func(_ *Session, ev []Event) []Event {
				ev[4].Kind = "subtask_completed"
				return ev
			},
			want: "content@5",
		},
		{
			name: "timestamp edited",
			tamper: func(_ *Session, ev []Event) []Event {
				ev[1].TsNano++
				return ev
			},
			want: "content@2",
		},
		{
			name: "event moved to another subtask",
			tamper: func(_ *Session, ev []Event) []Event {
				ev[1].SubtaskID = "someone-else"
				return ev
			},
			want: "content@2",
		},
		{
			name: "one event removed from the middle",
			tamper: func(_ *Session, ev []Event) []Event {
				return append(ev[:2:2], ev[3:]...)
			},
			want: "missing@4",
		},
		{
			name: "two events removed from the middle",
			tamper: func(_ *Session, ev []Event) []Event {
				return append(ev[:1:1], ev[3:]...)
			},
			want: "missing@4",
		},
		{
			name: "first event removed",
			tamper: func(_ *Session, ev []Event) []Event {
				return ev[1:]
			},
			want: "missing@2",
		},
		{
			name: "last event removed",
			tamper: func(_ *Session, ev []Event) []Event {
				return ev[:len(ev)-1]
			},
			want: "head@0",
		},
		{
			name: "last event removed and the count adjusted",
			tamper: func(sess *Session, ev []Event) []Event {
				sess.Count--
				return ev[:len(ev)-1]
			},
			want: "head@0",
		},
		{
			name: "event replaced by a forged one with a fresh hash",
			tamper: func(_ *Session, ev []Event) []Event {
				ev[2].Payload = []byte(`{"line":"forged"}`)
				ev[2].Hash = EventHash(ev[2].PrevHash, ev[2].EventData)
				return ev
			},
			want: "link@4",
		},
		{
			name: "extra event inserted at an existing position",
			tamper: func(_ *Session, ev []Event) []Event {
				extra := ev[2]
				extra.Payload = []byte(`{"line":"inserted"}`)
				extra.Hash = EventHash(extra.PrevHash, extra.EventData)
				return append(ev, extra)
			},
			want: "duplicate@3",
		},
		{
			name: "event inserted without a hash",
			tamper: func(_ *Session, ev []Event) []Event {
				return append(ev, Event{EventData: EventData{SessionID: "sess-1", Seq: 99, Kind: "hitl_approved", Payload: []byte(`{}`)}})
			},
			want: "unhashed@0",
		},
		{
			name: "principal rewritten",
			tamper: func(sess *Session, ev []Event) []Event {
				sess.Seal.PrincipalID = "someone.else@example.com"
				return ev
			},
			want: "seal@1",
		},
		{
			name: "surface rewritten",
			tamper: func(sess *Session, ev []Event) []Event {
				sess.Seal.Surface = "ci"
				return ev
			},
			want: "seal@1",
		},
		{
			name: "start time rewritten",
			tamper: func(sess *Session, ev []Event) []Event {
				sess.Seal.CreatedAtNano++
				return ev
			},
			want: "seal@1",
		},
		{
			name: "events of another session passed off as this one",
			tamper: func(sess *Session, ev []Event) []Event {
				sess.Seal.SessionID = "sess-2"
				return ev
			},
			want: "seal@1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess, events := chain(6)
			events = tc.tamper(&sess, events)
			rep := Verify(sess, events, Options{})
			if rep.Status != StatusBroken {
				t.Fatalf("tampering went unnoticed: %+v", rep)
			}
			if got := codes(rep); got != tc.want {
				t.Errorf("problems = %s, want %s\n%+v", got, tc.want, rep.Problems)
			}
		})
	}
}

// A chain on the same disk as its data cannot stop someone who rebuilds it
// from the first changed event onward. A head recorded elsewhere does.
func TestVerify_RebuiltChainIsCaughtByAnExpectedHead(t *testing.T) {
	sess, events := chain(5)
	anchored := sess.Head

	events[1].Payload = []byte(`{"line":"rewritten history"}`)
	prev := events[0].Hash
	for i := 1; i < len(events); i++ {
		events[i].PrevHash = prev
		events[i].Hash = EventHash(prev, events[i].EventData)
		prev = events[i].Hash
	}
	sess.Head = prev

	if rep := Verify(sess, events, Options{}); rep.Status != StatusVerified {
		t.Fatalf("a fully rebuilt chain is internally consistent by construction; got %+v", rep)
	}
	rep := Verify(sess, events, Options{ExpectHead: anchored})
	if rep.Status != StatusBroken || codes(rep) != "expect@0" {
		t.Fatalf("report = %+v", rep)
	}
	sess2, events2 := chain(5)
	if rep := Verify(sess2, events2, Options{ExpectHead: anchored}); rep.Status != StatusVerified {
		t.Fatalf("the untouched chain must match its own head: %+v", rep)
	}
}

func TestVerify_SessionFromBeforeTheLedger(t *testing.T) {
	legacy := []Event{
		{EventData: EventData{SessionID: "old", Seq: 1, Kind: "run_started", Payload: []byte(`{}`)}},
		{EventData: EventData{SessionID: "old", Seq: 2, Kind: "run_completed", Payload: []byte(`{}`)}},
	}
	rep := Verify(Session{Seal: Seal{SessionID: "old"}}, legacy, Options{})
	if rep.Status != StatusUnchained || rep.Unchained != 2 || rep.Head != "" || len(rep.Problems) != 0 {
		t.Fatalf("report = %+v", rep)
	}
	rep = Verify(Session{Seal: Seal{SessionID: "old"}}, legacy, Options{ExpectHead: strings.Repeat("a", 64)})
	if rep.Status != StatusBroken {
		t.Fatalf("an expected head on an unchained session must fail: %+v", rep)
	}
}

func TestVerify_SessionContinuedAfterTheLedgerArrived(t *testing.T) {
	seal := Seal{SessionID: "mixed", CreatedAtNano: 5, Base: 2}
	old := []Event{
		{EventData: EventData{SessionID: "mixed", Seq: 1, Kind: "run_started", Payload: []byte(`{}`)}},
		{EventData: EventData{SessionID: "mixed", Seq: 2, Kind: "plan_proposed", Payload: []byte(`{}`)}},
	}
	d := EventData{SessionID: "mixed", Pos: 1, Seq: 3, TsNano: 9, Kind: "run_completed", Payload: []byte(`{"ok":true}`)}
	h := EventHash(Genesis(seal), d)
	events := append(old, Event{EventData: d, PrevHash: Genesis(seal), Hash: h})
	sess := Session{Seal: seal, Head: h, Count: 1}

	rep := Verify(sess, events, Options{})
	if rep.Status != StatusVerified || rep.Unchained != 2 || rep.Chained != 1 {
		t.Fatalf("report = %+v", rep)
	}
	// One of the old, unhashed events disappears: the seal counted two.
	rep = Verify(sess, events[1:], Options{})
	if rep.Status != StatusBroken || codes(rep) != "unhashed@0" {
		t.Fatalf("report = %+v", rep)
	}
	// The base itself is part of the seal, so it cannot be adjusted to match.
	sess.Seal.Base = 1
	rep = Verify(sess, events[1:], Options{})
	if rep.Status != StatusBroken || codes(rep) != "seal@1" {
		t.Fatalf("report = %+v", rep)
	}
}

func TestVerify_RedactedEventsAreUncheckedNotBroken(t *testing.T) {
	sess, events := chain(4)
	events[1].Payload = []byte(`{"line":"[REDACTED]"}`)
	events[1].Redacted = true
	rep := Verify(sess, events, Options{})
	if rep.Status != StatusVerified || rep.Unchecked != 1 {
		t.Fatalf("report = %+v", rep)
	}
	// Without the mark the same difference is a problem ...
	events[1].Redacted = false
	if rep := Verify(sess, events, Options{}); rep.Status != StatusBroken {
		t.Fatalf("report = %+v", rep)
	}
	// ... unless the whole session is known to come from a redacted export.
	rep = Verify(sess, events, Options{ContentUnknown: true})
	if rep.Status != StatusVerified || rep.Unchecked != 1 {
		t.Fatalf("report = %+v", rep)
	}
	// Redaction never excuses a missing event.
	rep = Verify(sess, append(events[:2:2], events[3:]...), Options{ContentUnknown: true})
	if rep.Status != StatusBroken {
		t.Fatalf("report = %+v", rep)
	}
}

func TestCanonicalJSON(t *testing.T) {
	same := [][]string{
		{`{"a":1,"b":[true,null,"x"]}`, "{\n  \"b\": [ true, null, \"x\" ],\n  \"a\": 1\n}"},
		{`{"html":"<b>&</b>"}`, `{"html":"<b>&</b>"}`},
		{`{"s":"é"}`, `{"s":"é"}`},
		{``, `{}`},
		{`   `, `{}`},
	}
	for _, pair := range same {
		a, b := CanonicalJSON([]byte(pair[0])), CanonicalJSON([]byte(pair[1]))
		if string(a) != string(b) {
			t.Errorf("canonical forms differ:\n  %s -> %s\n  %s -> %s", pair[0], a, pair[1], b)
		}
	}
	different := [][]string{
		{`{"n":1}`, `{"n":1.0}`},
		{`{"n":10000000000000000000000}`, `{"n":1e22}`},
		{`{"a":1}`, `{"a":"1"}`},
		{`{"a":[1,2]}`, `{"a":[2,1]}`},
		{`not json`, `"not json"`},
		{`{"a":1} trailing`, `{"a":1}`},
	}
	for _, pair := range different {
		a, b := CanonicalJSON([]byte(pair[0])), CanonicalJSON([]byte(pair[1]))
		if string(a) == string(b) {
			t.Errorf("%s and %s must not share a canonical form (%s)", pair[0], pair[1], a)
		}
	}
	if got := string(CanonicalJSON([]byte(`{"n":10000000000000000000000}`))); got != `{"n":10000000000000000000000}` {
		t.Errorf("a number literal was rewritten: %s", got)
	}
}

func TestHashes_EveryFieldCounts(t *testing.T) {
	base := EventData{SessionID: "s", SubtaskID: "t", Pos: 1, Seq: 1, TsNano: 1, Kind: "k", Payload: []byte(`{"a":1}`)}
	ref := EventHash("prev", base)
	if len(ref) != 64 {
		t.Fatalf("hash = %q", ref)
	}
	vary := []func(e *EventData){
		func(e *EventData) { e.SessionID = "s2" },
		func(e *EventData) { e.SubtaskID = "t2" },
		func(e *EventData) { e.Pos = 2 },
		func(e *EventData) { e.Seq = 2 },
		func(e *EventData) { e.TsNano = 2 },
		func(e *EventData) { e.Kind = "k2" },
		func(e *EventData) { e.Payload = []byte(`{"a":2}`) },
	}
	for i, f := range vary {
		e := base
		f(&e)
		if EventHash("prev", e) == ref {
			t.Errorf("variation %d did not change the hash", i)
		}
	}
	if EventHash("other", base) == ref {
		t.Error("the previous hash is not part of the event hash")
	}
	// Field boundaries: moving a character from one field to the next must
	// not produce the same hash.
	a := EventHash("p", EventData{SessionID: "ab", SubtaskID: "c"})
	b := EventHash("p", EventData{SessionID: "a", SubtaskID: "bc"})
	if a == b {
		t.Error("field boundaries are ambiguous")
	}

	seal := Seal{SessionID: "s", CreatedAtNano: 1, PrincipalID: "p", PrincipalSource: "git", Surface: "cli"}
	g := Genesis(seal)
	for i, f := range []func(s *Seal){
		func(s *Seal) { s.SessionID = "x" },
		func(s *Seal) { s.CreatedAtNano = 2 },
		func(s *Seal) { s.PrincipalID = "q" },
		func(s *Seal) { s.PrincipalSource = "env" },
		func(s *Seal) { s.Surface = "mcp" },
		func(s *Seal) { s.Base = 1 },
	} {
		s := seal
		f(&s)
		if Genesis(s) == g {
			t.Errorf("seal variation %d did not change the genesis hash", i)
		}
	}
	if g == EventHash("", EventData{SessionID: "s"}) {
		t.Error("genesis and event hashes share a domain")
	}
}
