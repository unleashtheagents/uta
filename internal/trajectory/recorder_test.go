package trajectory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

func TestRecorder_LastError_NilByDefault(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	r := NewRecorder(s)
	if got := r.LastError(); got != nil {
		t.Fatalf("LastError() = %v, want nil", got)
	}
}

func TestRecorder_LastError_CapturedOnInsertFailure(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	// Close the DB so any subsequent InsertEvent fails.
	s.Close()

	var logBuf bytes.Buffer
	r := NewRecorder(s)
	r.errOut = &logBuf
	r.PersistSync(Event{
		SessionID: "sess-x",
		Ts:        time.Unix(1_700_000_000, 0).UTC(),
		Kind:      Kind("test"),
	})

	if got := r.Dropped(); got != 1 {
		t.Fatalf("Dropped() = %d, want 1", got)
	}
	if got := r.LastError(); got == nil {
		t.Fatalf("LastError() = nil, want non-nil after InsertEvent failure")
	}
	if !strings.Contains(logBuf.String(), "dropped event") {
		t.Errorf("expected loud drop log, got %q", logBuf.String())
	}
}

func TestRecorder_Persist_RetriesTransientSQLiteBusyAndSucceeds(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "retry-ok.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	if err := s.CreateSession(store.Session{
		ID: "sess-busy-ok", Goal: "g", Worker: "w", Status: "running", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	var attempts int
	var slept []time.Duration
	var logBuf bytes.Buffer

	r := NewRecorder(s)
	r.errOut = &logBuf
	r.sleepFn = func(d time.Duration) { slept = append(slept, d) }
	r.insertFn = func(sessionID, subtaskID string, seq int64, ts time.Time, kind string, payload json.RawMessage) error {
		attempts++
		if attempts <= 2 {
			return errors.New("database is locked (SQLITE_BUSY)")
		}
		return s.InsertEvent(sessionID, subtaskID, seq, ts, kind, payload)
	}

	r.PersistSync(Event{
		SessionID: "sess-busy-ok",
		Ts:        time.Unix(1_700_000_000, 0).UTC(),
		Kind:      GoalReceived,
		Payload:   json.RawMessage(`{"ok":true}`),
	})

	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	if len(slept) != 2 || slept[0] != 5*time.Millisecond || slept[1] != 15*time.Millisecond {
		t.Fatalf("backoff delays = %v, want [5ms 15ms]", slept)
	}
	if got := r.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0", got)
	}
	if got := r.LastError(); got != nil {
		t.Fatalf("LastError() = %v, want nil", got)
	}
	if logBuf.Len() != 0 {
		t.Errorf("unexpected drop log on recovered retry: %q", logBuf.String())
	}

	evs, err := s.ListEvents("sess-busy-ok", 0, 0)
	if err != nil || len(evs) != 1 || evs[0].Seq != 1 {
		t.Fatalf("persisted events = %+v, err=%v", evs, err)
	}
}

func TestRecorder_Persist_ExhaustedBusyRetriesDropsAndLogsLoudly(t *testing.T) {
	var attempts int
	var slept []time.Duration
	var logBuf bytes.Buffer

	r := NewRecorder(nil)
	r.errOut = &logBuf
	r.sleepFn = func(d time.Duration) { slept = append(slept, d) }
	r.insertFn = func(string, string, int64, time.Time, string, json.RawMessage) error {
		attempts++
		return errors.New("SQLITE_BUSY: database is locked")
	}

	r.PersistSync(Event{
		SessionID: "sess-busy-fail",
		Ts:        time.Unix(1_700_000_000, 0).UTC(),
		Kind:      SubtaskFailed,
	})

	if attempts != 4 {
		t.Fatalf("attempts = %d, want 4 (1 initial + 3 retries)", attempts)
	}
	if len(slept) != 3 || slept[0] != 5*time.Millisecond || slept[1] != 15*time.Millisecond || slept[2] != 40*time.Millisecond {
		t.Fatalf("backoff delays = %v, want [5ms 15ms 40ms]", slept)
	}
	if got := r.Dropped(); got != 1 {
		t.Fatalf("Dropped() = %d, want 1", got)
	}
	if got := r.LastError(); got == nil || !strings.Contains(got.Error(), "SQLITE_BUSY") {
		t.Fatalf("LastError() = %v, want SQLITE_BUSY", got)
	}
	logged := logBuf.String()
	for _, want := range []string{"dropped event", "sess-busy-fail", "attempts=4", "SQLITE_BUSY"} {
		if !strings.Contains(logged, want) {
			t.Errorf("drop log missing %q: %q", want, logged)
		}
	}
}

func TestRecorder_Persist_NonTransientErrorDoesNotRetry(t *testing.T) {
	var attempts int
	var slept int
	var logBuf bytes.Buffer

	r := NewRecorder(nil)
	r.errOut = &logBuf
	r.sleepFn = func(time.Duration) { slept++ }
	r.insertFn = func(string, string, int64, time.Time, string, json.RawMessage) error {
		attempts++
		return errors.New("FOREIGN KEY constraint failed")
	}

	r.PersistSync(Event{
		SessionID: "sess-fk",
		Ts:        time.Unix(1_700_000_000, 0).UTC(),
		Kind:      GoalReceived,
	})

	if attempts != 1 {
		t.Fatalf("non-transient error retried: attempts = %d, want 1", attempts)
	}
	if slept != 0 {
		t.Fatalf("non-transient error slept %d times, want 0", slept)
	}
	if got := r.Dropped(); got != 1 {
		t.Fatalf("Dropped() = %d, want 1", got)
	}
}

func TestRecorder_Run_DrainsBusEvents(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateSession(store.Session{
		ID: "sess-bus", Goal: "g", Worker: "w", Status: "running", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	bus := NewBus()
	r := NewRecorder(s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx, bus)
	}()

	for {
		bus.mu.RLock()
		n := len(bus.subs)
		bus.mu.RUnlock()
		if n > 0 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("timed out waiting for Recorder.Run to subscribe")
		}
		runtime.Gosched()
	}

	bus.Publish(Event{SessionID: "sess-bus", Ts: time.Now(), Kind: GoalReceived})
	bus.Publish(Event{SessionID: "sess-bus", Ts: time.Now(), Kind: RunCompleted})
	bus.Shutdown()
	<-done

	if r.Dropped() != 0 {
		t.Fatalf("Dropped = %d, lastErr = %v", r.Dropped(), r.LastError())
	}
	evs, err := s.ListEvents("sess-bus", 0, 0)
	if err != nil || len(evs) != 2 {
		t.Fatalf("events = %+v, err=%v", evs, err)
	}
}
