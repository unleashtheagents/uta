package hitl

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestMatchOption(t *testing.T) {
	options := []string{"ship", "hold", "2"}
	for _, tc := range []struct {
		answer, want string
		ok           bool
	}{
		{"ship", "ship", true},
		{"hold", "hold", true},
		{"1", "ship", true},
		// A name wins over a number: "2" is the third option's own text.
		{"2", "2", true},
		{"3", "2", true},
		{"Ship", "", false},
		{"4", "", false},
		{"y", "", false},
		{"", "", false},
	} {
		got, ok := matchOption(tc.answer, options)
		if got != tc.want || ok != tc.ok {
			t.Errorf("matchOption(%q) = %q, %v; want %q, %v", tc.answer, got, ok, tc.want, tc.ok)
		}
	}
}

func TestStaticApprover_ReturnsTheOptionOnlyForChoices(t *testing.T) {
	a := &StaticApprover{Approve: true, Option: "hold"}
	d, _ := a.Request(context.Background(), Request{Options: []string{"ship", "hold"}})
	if !d.Approved || d.Option != "hold" {
		t.Errorf("choice request: %+v", d)
	}
	d, _ = a.Request(context.Background(), Request{})
	if !d.Approved || d.Option != "" {
		t.Errorf("yes/no request: %+v", d)
	}
}

// The file-drop flow hands the chosen option back, and writes the options
// into the pending request for whoever answers it.
func TestGate_AsyncChoice(t *testing.T) {
	state := t.TempDir()
	g := &Gate{StateDir: state, ForceAsync: true, AsyncPoll: 5 * time.Millisecond, Stderr: nil}
	dir := SessionDir(state, "sess-1")
	done := make(chan Decision, 1)
	go func() {
		d, _ := g.Request(context.Background(), Request{SessionID: "sess-1", Action: "gate_choose",
			PromptText: "Ship or hold?", Options: []string{"ship", "hold"}})
		done <- d
	}()
	var pending *Pending
	deadline := time.Now().Add(5 * time.Second)
	for pending == nil && time.Now().Before(deadline) {
		if p, err := ReadPending(dir); err == nil && p != nil {
			pending = p
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if pending == nil {
		t.Fatal("no pending request was written")
	}
	if len(pending.Options) != 2 || pending.Options[1] != "hold" {
		t.Fatalf("pending options = %v", pending.Options)
	}
	if err := WriteApprovalChoice(dir, pending.ActionID, "hold"); err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-done:
		if !d.Approved || d.Option != "hold" {
			t.Fatalf("decision = %+v", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not return")
	}
	if _, err := os.Stat(ApprovedPath(dir, pending.ActionID)); err == nil {
		t.Error("the approval marker was not consumed")
	}
}
