package whiteboard

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/store"
)

// Wait timeout bounds for Mailbox.Wait.
const (
	DefaultWaitTimeout = 15 * time.Second
	MaxWaitTimeout     = 30 * time.Second
)

// PeerMessage is one message posted to a session's peer mailbox.
type PeerMessage struct {
	Seq       int64     `json:"seq"`
	SessionID string    `json:"session_id"`
	Sender    string    `json:"sender"`
	Recipient string    `json:"recipient"`
	Kind      string    `json:"kind"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// TaskClaim is one task ownership record in a session's peer mailbox.
type TaskClaim struct {
	SessionID string    `json:"session_id"`
	TaskID    string    `json:"task_id"`
	Owner     string    `json:"owner"`
	Status    string    `json:"status"` // "claimed" | "done" | "released"
	Note      string    `json:"note,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

type mailboxWaiter struct {
	recipient string
	ch        chan struct{}
}

// Mailbox provides mid-turn peer-to-peer messaging, instant pub/sub wait
// wakeups, and atomic task claiming backed by SQLite (*store.Store) with an
// in-memory fallback when store is nil (for unit tests).
type Mailbox struct {
	store *store.Store

	waitMu  sync.Mutex
	waiters map[string]map[*mailboxWaiter]struct{}

	// In-memory fallback state used only when store == nil.
	memMu     sync.RWMutex
	memSeq    int64
	memMsgs   map[string][]PeerMessage
	memClaims map[string]map[string]TaskClaim
}

// NewMailbox constructs a Mailbox backed by st. When st is nil, Mailbox uses
// an in-memory store with identical semantics for tests.
func NewMailbox(st *store.Store) *Mailbox {
	return &Mailbox{
		store:     st,
		waiters:   make(map[string]map[*mailboxWaiter]struct{}),
		memMsgs:   make(map[string][]PeerMessage),
		memClaims: make(map[string]map[string]TaskClaim),
	}
}

// Post appends a message to sessionID's peer mailbox after redacting secrets
// via internal/redact, and immediately wakes any Wait callers subscribed to
// matching messages in the same session.
func (m *Mailbox) Post(ctx context.Context, sessionID, sender, recipient, kind, body string) (PeerMessage, error) {
	if m == nil {
		return PeerMessage{}, errors.New("whiteboard: mailbox is nil")
	}
	if err := ctx.Err(); err != nil {
		return PeerMessage{}, err
	}
	sessionID = strings.TrimSpace(sessionID)
	sender = strings.TrimSpace(sender)
	recipient = strings.TrimSpace(recipient)
	kind = strings.TrimSpace(kind)
	if sessionID == "" {
		return PeerMessage{}, errors.New("whiteboard: session_id is required")
	}
	if sender == "" {
		return PeerMessage{}, errors.New("whiteboard: sender is required")
	}
	if strings.TrimSpace(body) == "" {
		return PeerMessage{}, errors.New("whiteboard: body is required")
	}
	if recipient == "" {
		recipient = "all"
	}
	if kind == "" {
		kind = "note"
	}

	safeBody, _ := redact.String(body)

	var saved PeerMessage
	if m.store != nil {
		row, err := m.store.PostPeerMessage(store.PeerMessage{
			SessionID: sessionID,
			Sender:    sender,
			Recipient: recipient,
			Kind:      kind,
			Body:      safeBody,
			CreatedAt: time.Now().UTC(),
		})
		if err != nil {
			return PeerMessage{}, err
		}
		saved = fromStorePeerMessage(row)
	} else {
		m.memMu.Lock()
		m.memSeq++
		saved = PeerMessage{
			Seq:       m.memSeq,
			SessionID: sessionID,
			Sender:    sender,
			Recipient: recipient,
			Kind:      kind,
			Body:      safeBody,
			CreatedAt: time.Now().UTC(),
		}
		m.memMsgs[sessionID] = append(m.memMsgs[sessionID], saved)
		m.memMu.Unlock()
	}

	m.notify(sessionID, saved.Recipient)
	return saved, nil
}

// Read returns messages for sessionID strictly after sinceSeq, ordered oldest-first.
// When recipient is non-empty, messages addressed to recipient or "all" are
// returned; when recipient is empty, all messages for the session are returned.
func (m *Mailbox) Read(ctx context.Context, sessionID string, sinceSeq int64, recipient string, limit int) ([]PeerMessage, error) {
	if m == nil {
		return nil, errors.New("whiteboard: mailbox is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("whiteboard: session_id is required")
	}
	if sinceSeq < 0 {
		sinceSeq = 0
	}
	recipient = strings.TrimSpace(recipient)

	if m.store != nil {
		rows, err := m.store.ListPeerMessages(sessionID, sinceSeq, recipient, limit)
		if err != nil {
			return nil, err
		}
		out := make([]PeerMessage, len(rows))
		for i, r := range rows {
			out[i] = fromStorePeerMessage(r)
		}
		return out, nil
	}

	m.memMu.RLock()
	defer m.memMu.RUnlock()
	src := m.memMsgs[sessionID]
	var out []PeerMessage
	for _, msg := range src {
		if msg.Seq <= sinceSeq {
			continue
		}
		if !matchesRecipient(msg.Recipient, recipient) {
			continue
		}
		out = append(out, msg)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// Wait returns messages strictly after sinceSeq matching recipient. If none
// exist yet, Wait parks on a per-session pub/sub channel with zero polling and
// wakes immediately when a matching Post arrives, or returns an empty slice
// when timeout elapses. timeout <= 0 defaults to DefaultWaitTimeout; timeouts
// greater than MaxWaitTimeout are capped at MaxWaitTimeout.
func (m *Mailbox) Wait(ctx context.Context, sessionID string, sinceSeq int64, recipient string, timeout time.Duration) ([]PeerMessage, error) {
	if m == nil {
		return nil, errors.New("whiteboard: mailbox is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("whiteboard: session_id is required")
	}
	if sinceSeq < 0 {
		sinceSeq = 0
	}
	recipient = strings.TrimSpace(recipient)
	if timeout <= 0 {
		timeout = DefaultWaitTimeout
	}
	if timeout > MaxWaitTimeout {
		timeout = MaxWaitTimeout
	}

	// Register waiter BEFORE the initial Read so a concurrent Post cannot slip
	// between Read and select (lost-wakeup prevention).
	w := m.subscribe(sessionID, recipient)
	defer m.unsubscribe(sessionID, w)

	msgs, err := m.Read(ctx, sessionID, sinceSeq, recipient, 0)
	if err != nil {
		return nil, err
	}
	if len(msgs) > 0 {
		return msgs, nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return m.Read(ctx, sessionID, sinceSeq, recipient, 0)
		case <-w.ch:
			msgs, err := m.Read(ctx, sessionID, sinceSeq, recipient, 0)
			if err != nil {
				return nil, err
			}
			if len(msgs) > 0 {
				return msgs, nil
			}
		}
	}
}

// Claim atomically claims taskID for owner within sessionID. Returns
// (claim, true, nil) when acquired (including idempotent re-claim by the same
// owner), or (currentClaim, false, nil) when already claimed by another worker
// or already marked done.
func (m *Mailbox) Claim(ctx context.Context, sessionID, taskID, owner, note string) (TaskClaim, bool, error) {
	if m == nil {
		return TaskClaim{}, false, errors.New("whiteboard: mailbox is nil")
	}
	if err := ctx.Err(); err != nil {
		return TaskClaim{}, false, err
	}
	sessionID = strings.TrimSpace(sessionID)
	taskID = strings.TrimSpace(taskID)
	owner = strings.TrimSpace(owner)
	if sessionID == "" {
		return TaskClaim{}, false, errors.New("whiteboard: session_id is required")
	}
	if taskID == "" {
		return TaskClaim{}, false, errors.New("whiteboard: task_id is required")
	}
	if owner == "" {
		return TaskClaim{}, false, errors.New("whiteboard: owner is required")
	}
	safeNote, _ := redact.String(note)

	if m.store != nil {
		row, claimed, err := m.store.ClaimPeerTask(sessionID, taskID, owner, safeNote)
		if err != nil {
			return TaskClaim{}, false, err
		}
		return fromStoreTaskClaim(row), claimed, nil
	}

	m.memMu.Lock()
	defer m.memMu.Unlock()
	sessClaims := m.memClaims[sessionID]
	if sessClaims == nil {
		sessClaims = make(map[string]TaskClaim)
		m.memClaims[sessionID] = sessClaims
	}
	if existing, ok := sessClaims[taskID]; ok {
		if existing.Status == "done" || (existing.Status == "claimed" && existing.Owner != owner) {
			return existing, false, nil
		}
	}
	c := TaskClaim{
		SessionID: sessionID,
		TaskID:    taskID,
		Owner:     owner,
		Status:    "claimed",
		Note:      safeNote,
		UpdatedAt: time.Now().UTC(),
	}
	sessClaims[taskID] = c
	return c, true, nil
}

// Release transitions an owned task claim to status ("done" or "released";
// empty defaults to "released", and "release" is normalized to "released").
// Fails if the task does not exist or is owned by a different worker.
func (m *Mailbox) Release(ctx context.Context, sessionID, taskID, owner, status, note string) error {
	if m == nil {
		return errors.New("whiteboard: mailbox is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sessionID = strings.TrimSpace(sessionID)
	taskID = strings.TrimSpace(taskID)
	owner = strings.TrimSpace(owner)
	if sessionID == "" {
		return errors.New("whiteboard: session_id is required")
	}
	if taskID == "" {
		return errors.New("whiteboard: task_id is required")
	}
	if owner == "" {
		return errors.New("whiteboard: owner is required")
	}
	normStatus, err := normalizeReleaseStatus(status)
	if err != nil {
		return err
	}
	safeNote, _ := redact.String(note)

	if m.store != nil {
		_, err := m.store.UpdatePeerTaskClaim(sessionID, taskID, owner, normStatus, safeNote)
		return err
	}

	m.memMu.Lock()
	defer m.memMu.Unlock()
	sessClaims := m.memClaims[sessionID]
	existing, ok := sessClaims[taskID]
	if !ok {
		return fmt.Errorf("%w: session=%s task=%s", store.ErrPeerTaskNotFound, sessionID, taskID)
	}
	if existing.Owner != owner {
		return fmt.Errorf("%w: task %q is owned by %q (status=%s), not %q", store.ErrPeerTaskNotOwner, taskID, existing.Owner, existing.Status, owner)
	}
	existing.Status = normStatus
	existing.Note = safeNote
	existing.UpdatedAt = time.Now().UTC()
	sessClaims[taskID] = existing
	return nil
}

// Claims returns all task claims recorded for sessionID, ordered by TaskID.
func (m *Mailbox) Claims(ctx context.Context, sessionID string) ([]TaskClaim, error) {
	if m == nil {
		return nil, errors.New("whiteboard: mailbox is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("whiteboard: session_id is required")
	}

	if m.store != nil {
		rows, err := m.store.ListPeerTaskClaims(sessionID)
		if err != nil {
			return nil, err
		}
		out := make([]TaskClaim, len(rows))
		for i, r := range rows {
			out[i] = fromStoreTaskClaim(r)
		}
		return out, nil
	}

	m.memMu.RLock()
	defer m.memMu.RUnlock()
	sessClaims := m.memClaims[sessionID]
	out := make([]TaskClaim, 0, len(sessClaims))
	for _, c := range sessClaims {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskID < out[j].TaskID })
	return out, nil
}

func (m *Mailbox) subscribe(sessionID, recipient string) *mailboxWaiter {
	w := &mailboxWaiter{
		recipient: recipient,
		ch:        make(chan struct{}, 1),
	}
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	if m.waiters[sessionID] == nil {
		m.waiters[sessionID] = make(map[*mailboxWaiter]struct{})
	}
	m.waiters[sessionID][w] = struct{}{}
	return w
}

func (m *Mailbox) unsubscribe(sessionID string, w *mailboxWaiter) {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	if set := m.waiters[sessionID]; set != nil {
		delete(set, w)
		if len(set) == 0 {
			delete(m.waiters, sessionID)
		}
	}
}

func (m *Mailbox) notify(sessionID, msgRecipient string) {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	set := m.waiters[sessionID]
	for w := range set {
		if matchesRecipient(msgRecipient, w.recipient) {
			select {
			case w.ch <- struct{}{}:
			default:
			}
		}
	}
}

func matchesRecipient(msgRecipient, filter string) bool {
	if filter == "" {
		return true
	}
	return msgRecipient == filter || msgRecipient == "all"
}

func normalizeReleaseStatus(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "release", "released":
		return "released", nil
	case "done":
		return "done", nil
	default:
		return "", fmt.Errorf("whiteboard: invalid release status %q (want done or released)", raw)
	}
}

func fromStorePeerMessage(r store.PeerMessage) PeerMessage {
	return PeerMessage{
		Seq:       r.Seq,
		SessionID: r.SessionID,
		Sender:    r.Sender,
		Recipient: r.Recipient,
		Kind:      r.Kind,
		Body:      r.Body,
		CreatedAt: r.CreatedAt,
	}
}

func fromStoreTaskClaim(r store.PeerTaskClaim) TaskClaim {
	return TaskClaim{
		SessionID: r.SessionID,
		TaskID:    r.TaskID,
		Owner:     r.Owner,
		Status:    r.Status,
		Note:      r.Note,
		UpdatedAt: r.UpdatedAt,
	}
}
