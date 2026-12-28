package trajectory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

// defaultPersistRetryDelays bounds retry backoff on transient SQLITE_BUSY /
// database-locked errors before an event is dropped.
var defaultPersistRetryDelays = []time.Duration{
	5 * time.Millisecond,
	15 * time.Millisecond,
	40 * time.Millisecond,
}

// Recorder is the canonical durable subscriber on the Bus. It owns one
// monotonic `seq` counter per session and writes every event to SQLite.
//
// Layering note: Recorder lives in the trajectory package and imports store
// because that direction is allowed (trajectory is application-level wiring).
// Producers (the supervisor) only import the bus/event types.
type Recorder struct {
	store *store.Store

	mu      sync.Mutex
	seqs    map[string]*int64 // session_id → next seq (atomic-incremented)
	dropped uint64            // count of events we failed to persist
	lastErr atomic.Pointer[error]

	// Optional overrides for deterministic unit tests; zero values use the
	// production store, defaultPersistRetryDelays, time.Sleep, and os.Stderr.
	insertFn    func(sessionID, subtaskID string, seq int64, ts time.Time, kind string, payload json.RawMessage) error
	retryDelays []time.Duration
	sleepFn     func(time.Duration)
	errOut      io.Writer
}

func NewRecorder(s *store.Store) *Recorder {
	return &Recorder{store: s, seqs: map[string]*int64{}}
}

// Run subscribes to bus and drains events into SQLite until ctx is done or
// the bus closes its channel. Designed to be called as `go recorder.Run(...)`.
func (r *Recorder) Run(ctx context.Context, bus *Bus) {
	ch := bus.Subscribe(256)
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			r.persist(ev)
		}
	}
}

// PersistSync inserts one event immediately (bypassing the bus). Used by the
// supervisor for ordering-critical events like run_completed where we want
// the row visible before the call returns.
func (r *Recorder) PersistSync(ev Event) { r.persist(ev) }

// AllocSeq returns the next monotonic seq for a session, allocating the
// counter on first use.
func (r *Recorder) AllocSeq(sessionID string) int64 {
	r.mu.Lock()
	ctr, ok := r.seqs[sessionID]
	if !ok {
		var zero int64
		ctr = &zero
		r.seqs[sessionID] = ctr
	}
	r.mu.Unlock()
	return atomic.AddInt64(ctr, 1)
}

// Dropped reports the number of events whose insert failed (DB errors). Used
// by `uta doctor` and tests; never resets.
func (r *Recorder) Dropped() uint64 { return atomic.LoadUint64(&r.dropped) }

// LastError returns the most recent error encountered while persisting an
// event, or nil if no error has occurred. Useful for surfacing SQL failures
// (locked DB, corruption, schema drift) that would otherwise be hidden behind
// the Dropped() counter.
func (r *Recorder) LastError() error {
	if p := r.lastErr.Load(); p != nil {
		return *p
	}
	return nil
}

func (r *Recorder) persist(ev Event) {
	if ev.SessionID == "" {
		atomic.AddUint64(&r.dropped, 1)
		return
	}
	if ev.Seq == 0 {
		ev.Seq = r.AllocSeq(ev.SessionID)
	}
	payload := ev.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}

	insert := r.insertFn
	if insert == nil {
		if r.store == nil {
			err := fmt.Errorf("trajectory recorder: store is nil")
			atomic.AddUint64(&r.dropped, 1)
			r.lastErr.Store(&err)
			r.logDrop(ev, 1, err)
			return
		}
		insert = r.store.InsertEvent
	}
	delays := r.retryDelays
	if delays == nil {
		delays = defaultPersistRetryDelays
	}
	sleep := r.sleepFn
	if sleep == nil {
		sleep = time.Sleep
	}

	var err error
	attempts := 0
	for attempt := 0; ; attempt++ {
		attempts = attempt + 1
		err = insert(ev.SessionID, ev.SubtaskID, ev.Seq, ev.Ts, string(ev.Kind), payload)
		if err == nil {
			return
		}
		if !isTransientSQLiteBusy(err) || attempt >= len(delays) {
			break
		}
		sleep(delays[attempt])
	}

	atomic.AddUint64(&r.dropped, 1)
	r.lastErr.Store(&err)
	r.logDrop(ev, attempts, err)
}

func (r *Recorder) logDrop(ev Event, attempts int, err error) {
	w := r.errOut
	if w == nil {
		w = os.Stderr
	}
	_, _ = fmt.Fprintf(w,
		"[uta] warn: trajectory recorder dropped event (session=%s seq=%d kind=%s attempts=%d): %v\n",
		ev.SessionID, ev.Seq, ev.Kind, attempts, err,
	)
}

// isTransientSQLiteBusy reports whether err looks like a transient SQLite lock
// or busy condition worth retrying with short backoff.
func isTransientSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_locked")
}
