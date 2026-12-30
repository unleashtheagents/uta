// Package daemon implements a crash-proof local control daemon and detached,
// ring-buffered process session hosts for uta. Child processes run in their own
// detached session/process group so they survive CLI disconnects, while
// multiple CLI (`uta attach`) and Web UI VT clients can stream scrollback and
// live output simultaneously with audited, secret-redacted keystroke input.
package daemon

import (
	"io"
	"sync"
)

const (
	// DefaultRingBufferSize is the default bounded scrollback capacity per
	// session host (256 KiB).
	DefaultRingBufferSize = 256 * 1024

	defaultSubscriberBuffer = 128
)

type ringSubscriber struct {
	ch      chan []byte
	dropped uint64
}

// RingBuffer is a thread-safe, bounded circular byte buffer with lock-free
// non-blocking fan-out pub/sub. Writes overwrite the oldest retained bytes once
// capacity is reached and broadcast immutable byte chunks to every active
// subscriber without blocking on slow consumers.
type RingBuffer struct {
	mu           sync.Mutex
	buf          []byte
	cap          int
	start        int // index of oldest retained byte in buf
	size         int // number of retained bytes currently stored (0..cap)
	totalWritten uint64
	droppedTotal uint64
	closed       bool
	nextSubID    uint64
	subs         map[uint64]*ringSubscriber
}

// NewRingBuffer allocates a RingBuffer bounded to capacity bytes. If capacity
// is <= 0, DefaultRingBufferSize (256 KiB) is used.
func NewRingBuffer(capacity int) *RingBuffer {
	if capacity <= 0 {
		capacity = DefaultRingBufferSize
	}
	return &RingBuffer{
		buf:  make([]byte, capacity),
		cap:  capacity,
		subs: make(map[uint64]*ringSubscriber),
	}
}

// Write appends p to the ring buffer (evicting oldest bytes if needed) and
// fans out an immutable copy of p to all active subscribers without blocking.
func (r *RingBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return 0, io.ErrClosedPipe
	}

	r.appendLocked(p)
	r.totalWritten += uint64(len(p))

	if len(r.subs) > 0 {
		// Copy once and share the read-only slice across all subscribers.
		chunk := make([]byte, len(p))
		copy(chunk, p)
		for _, sub := range r.subs {
			select {
			case sub.ch <- chunk:
			default:
				// Slow consumer: drop the oldest queued chunk to keep fresh
				// terminal output flowing without ever stalling writers.
				select {
				case <-sub.ch:
				default:
				}
				select {
				case sub.ch <- chunk:
				default:
				}
				sub.dropped++
				r.droppedTotal++
			}
		}
	}

	return len(p), nil
}

func (r *RingBuffer) appendLocked(p []byte) {
	n := len(p)
	if n >= r.cap {
		// Input covers or exceeds the entire buffer: keep exact trailing cap bytes.
		copy(r.buf, p[n-r.cap:])
		r.start = 0
		r.size = r.cap
		return
	}

	writePos := (r.start + r.size) % r.cap
	first := r.cap - writePos
	if first >= n {
		copy(r.buf[writePos:], p)
	} else {
		copy(r.buf[writePos:], p[:first])
		copy(r.buf[0:], p[first:])
	}

	if r.size+n <= r.cap {
		r.size += n
	} else {
		overflow := r.size + n - r.cap
		r.start = (r.start + overflow) % r.cap
		r.size = r.cap
	}
}

// Snapshot returns a freshly allocated copy of the exact ordered scrollback
// bytes currently retained in the ring buffer (oldest byte first).
func (r *RingBuffer) Snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked()
}

func (r *RingBuffer) snapshotLocked() []byte {
	if r.size == 0 {
		return nil
	}
	out := make([]byte, r.size)
	first := r.cap - r.start
	if first >= r.size {
		copy(out, r.buf[r.start:r.start+r.size])
	} else {
		copy(out, r.buf[r.start:])
		copy(out[first:], r.buf[:r.size-first])
	}
	return out
}

// Subscribe atomically captures the current scrollback Snapshot and registers
// a live subscriber channel so callers observe zero gaps and zero duplicate
// bytes between snapshot and live chunks. Calling unsub is idempotent and
// closes the subscriber channel. If the ring buffer is already closed, the
// returned channel is immediately closed after returning the final snapshot.
func (r *RingBuffer) Subscribe() (snapshot []byte, ch <-chan []byte, unsub func()) {
	return r.SubscribeWithBuffer(defaultSubscriberBuffer)
}

// SubscribeWithBuffer behaves like Subscribe with a custom channel buffer
// depth (minimum 1).
func (r *RingBuffer) SubscribeWithBuffer(bufSize int) (snapshot []byte, ch <-chan []byte, unsub func()) {
	if bufSize <= 0 {
		bufSize = defaultSubscriberBuffer
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	snapshot = r.snapshotLocked()
	subCh := make(chan []byte, bufSize)
	if r.closed {
		close(subCh)
		return snapshot, subCh, func() {}
	}

	r.nextSubID++
	id := r.nextSubID
	r.subs[id] = &ringSubscriber{ch: subCh}

	var once sync.Once
	unsub = func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if sub, ok := r.subs[id]; ok {
				delete(r.subs, id)
				close(sub.ch)
			}
		})
	}
	return snapshot, subCh, unsub
}

// Close marks the ring buffer complete and closes every active subscriber
// channel cleanly so attached clients observe EOF. Retained scrollback remains
// readable via Snapshot and Subscribe.
func (r *RingBuffer) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	for id, sub := range r.subs {
		delete(r.subs, id)
		close(sub.ch)
	}
}

// Cap returns the configured ring buffer capacity in bytes.
func (r *RingBuffer) Cap() int {
	return r.cap
}

// Len returns the number of scrollback bytes currently stored.
func (r *RingBuffer) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.size
}

// TotalWritten returns the total number of bytes written over the buffer's lifetime.
func (r *RingBuffer) TotalWritten() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.totalWritten
}

// SubscriberCount returns the number of active subscribers.
func (r *RingBuffer) SubscriberCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.subs)
}

// DroppedTotal returns the cumulative count of dropped chunks across slow subscribers.
func (r *RingBuffer) DroppedTotal() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.droppedTotal
}

// Closed reports whether Close has been called.
func (r *RingBuffer) Closed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}
