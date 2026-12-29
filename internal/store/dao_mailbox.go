package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Peer mailbox sentinel errors.
var (
	ErrPeerTaskNotFound = errors.New("store: peer task claim not found")
	ErrPeerTaskNotOwner = errors.New("store: peer task owned by another worker")
)

// PeerMessage is one persisted row in peer_messages.
type PeerMessage struct {
	Seq       int64     `json:"seq"`
	SessionID string    `json:"session_id"`
	Sender    string    `json:"sender"`
	Recipient string    `json:"recipient"`
	Kind      string    `json:"kind"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// PeerTaskClaim is one persisted row in peer_task_claims.
type PeerTaskClaim struct {
	SessionID string    `json:"session_id"`
	TaskID    string    `json:"task_id"`
	Owner     string    `json:"owner"`
	Status    string    `json:"status"` // "claimed" | "done" | "released"
	Note      string    `json:"note,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// PostPeerMessage inserts a new peer mailbox message and returns the saved
// record populated with its assigned monotonic Seq and normalized fields.
func (s *Store) PostPeerMessage(msg PeerMessage) (PeerMessage, error) {
	if s == nil || s.DB == nil {
		return PeerMessage{}, errors.New("store: database not initialised")
	}
	msg.SessionID = strings.TrimSpace(msg.SessionID)
	msg.Sender = strings.TrimSpace(msg.Sender)
	msg.Recipient = strings.TrimSpace(msg.Recipient)
	msg.Kind = strings.TrimSpace(msg.Kind)
	if msg.SessionID == "" {
		return PeerMessage{}, errors.New("store: peer_message session_id is required")
	}
	if msg.Sender == "" {
		return PeerMessage{}, errors.New("store: peer_message sender is required")
	}
	if strings.TrimSpace(msg.Body) == "" {
		return PeerMessage{}, errors.New("store: peer_message body is required")
	}
	if msg.Recipient == "" {
		msg.Recipient = "all"
	}
	if msg.Kind == "" {
		msg.Kind = "note"
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now().UTC()
	} else {
		msg.CreatedAt = msg.CreatedAt.UTC()
	}

	res, err := s.DB.Exec(
		`INSERT INTO peer_messages (session_id, sender, recipient, kind, body, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		msg.SessionID, msg.Sender, msg.Recipient, msg.Kind, msg.Body, formatSortableUTC(msg.CreatedAt),
	)
	if err != nil {
		return PeerMessage{}, fmt.Errorf("store: post peer message: %w", err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return PeerMessage{}, fmt.Errorf("store: peer message seq: %w", err)
	}
	msg.Seq = seq
	return msg, nil
}

// ListPeerMessages returns peer messages for sessionID with seq > sinceSeq,
// ordered oldest-first by seq.
//
// When recipient is non-empty, messages addressed to recipient OR "all"
// (broadcasts) are returned. When recipient is empty, all messages for the
// session are returned. When limit > 0, at most limit messages are returned.
func (s *Store) ListPeerMessages(sessionID string, sinceSeq int64, recipient string, limit int) ([]PeerMessage, error) {
	if s == nil || s.DB == nil {
		return nil, errors.New("store: database not initialised")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("store: peer_message session_id is required")
	}
	if sinceSeq < 0 {
		sinceSeq = 0
	}

	q := `SELECT seq, session_id, sender, recipient, kind, body, created_at
	        FROM peer_messages
	       WHERE session_id = ? AND seq > ?`
	args := []any{sessionID, sinceSeq}

	recipient = strings.TrimSpace(recipient)
	if recipient != "" {
		q += ` AND (recipient = ? OR recipient = 'all')`
		args = append(args, recipient)
	}
	q += ` ORDER BY seq ASC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := s.ReadDB().Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list peer messages: %w", err)
	}
	defer rows.Close()

	var out []PeerMessage
	for rows.Next() {
		var (
			m          PeerMessage
			createdStr string
		)
		if err := rows.Scan(&m.Seq, &m.SessionID, &m.Sender, &m.Recipient, &m.Kind, &m.Body, &createdStr); err != nil {
			return nil, fmt.Errorf("store: scan peer message: %w", err)
		}
		if t, terr := parseStoreTime(createdStr); terr == nil {
			m.CreatedAt = t
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list peer messages rows: %w", err)
	}
	return out, nil
}

// ClaimPeerTask atomically claims an open task for owner inside sessionID.
//
// A task is claimable when:
//   - no claim row exists yet,
//   - the existing claim has status 'released', or
//   - the existing claim is already 'claimed' by the same owner (idempotent re-claim).
//
// If the task is currently 'claimed' by a different owner or is already 'done',
// the existing claim is preserved and ClaimPeerTask returns (currentClaim, false, nil).
func (s *Store) ClaimPeerTask(sessionID, taskID, owner, note string) (PeerTaskClaim, bool, error) {
	if s == nil || s.DB == nil {
		return PeerTaskClaim{}, false, errors.New("store: database not initialised")
	}
	sessionID = strings.TrimSpace(sessionID)
	taskID = strings.TrimSpace(taskID)
	owner = strings.TrimSpace(owner)
	if sessionID == "" {
		return PeerTaskClaim{}, false, errors.New("store: peer task session_id is required")
	}
	if taskID == "" {
		return PeerTaskClaim{}, false, errors.New("store: peer task task_id is required")
	}
	if owner == "" {
		return PeerTaskClaim{}, false, errors.New("store: peer task owner is required")
	}

	now := time.Now().UTC()
	tx, err := s.DB.Begin()
	if err != nil {
		return PeerTaskClaim{}, false, fmt.Errorf("store: begin peer task claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`INSERT INTO peer_task_claims (session_id, task_id, owner, status, note, updated_at)
		 VALUES (?, ?, ?, 'claimed', ?, ?)
		 ON CONFLICT(session_id, task_id) DO UPDATE SET
		   owner      = excluded.owner,
		   status     = 'claimed',
		   note       = excluded.note,
		   updated_at = excluded.updated_at
		 WHERE peer_task_claims.status = 'released'
		    OR (peer_task_claims.status = 'claimed' AND peer_task_claims.owner = excluded.owner)`,
		sessionID, taskID, owner, nullable(note), formatSortableUTC(now),
	)
	if err != nil {
		return PeerTaskClaim{}, false, fmt.Errorf("store: claim peer task: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return PeerTaskClaim{}, false, fmt.Errorf("store: claim peer task rows affected: %w", err)
	}

	claim, err := scanPeerTaskClaim(tx.QueryRow(
		`SELECT session_id, task_id, owner, status, COALESCE(note, ''), updated_at
		   FROM peer_task_claims
		  WHERE session_id = ? AND task_id = ?`,
		sessionID, taskID,
	).Scan)
	if err != nil {
		return PeerTaskClaim{}, false, fmt.Errorf("store: read peer task claim: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return PeerTaskClaim{}, false, fmt.Errorf("store: commit peer task claim: %w", err)
	}
	return claim, affected > 0, nil
}

// UpdatePeerTaskClaim updates the status and note of an existing peer task
// claim owned by owner. Valid statuses are "claimed", "done", and "released"
// ("release" is normalized to "released"). Returns ErrPeerTaskNotFound if no
// claim exists or ErrPeerTaskNotOwner if another worker owns the task.
func (s *Store) UpdatePeerTaskClaim(sessionID, taskID, owner, status, note string) (PeerTaskClaim, error) {
	if s == nil || s.DB == nil {
		return PeerTaskClaim{}, errors.New("store: database not initialised")
	}
	sessionID = strings.TrimSpace(sessionID)
	taskID = strings.TrimSpace(taskID)
	owner = strings.TrimSpace(owner)
	status = normalizePeerTaskStatus(status)
	if sessionID == "" {
		return PeerTaskClaim{}, errors.New("store: peer task session_id is required")
	}
	if taskID == "" {
		return PeerTaskClaim{}, errors.New("store: peer task task_id is required")
	}
	if owner == "" {
		return PeerTaskClaim{}, errors.New("store: peer task owner is required")
	}
	if status == "" {
		return PeerTaskClaim{}, errors.New("store: peer task status must be one of claimed, done, released")
	}

	now := time.Now().UTC()
	tx, err := s.DB.Begin()
	if err != nil {
		return PeerTaskClaim{}, fmt.Errorf("store: begin peer task update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`UPDATE peer_task_claims
		    SET status = ?, note = ?, updated_at = ?
		  WHERE session_id = ? AND task_id = ? AND owner = ?`,
		status, nullable(note), formatSortableUTC(now), sessionID, taskID, owner,
	)
	if err != nil {
		return PeerTaskClaim{}, fmt.Errorf("store: update peer task claim: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return PeerTaskClaim{}, fmt.Errorf("store: update peer task claim rows affected: %w", err)
	}
	if affected == 0 {
		cur, qerr := scanPeerTaskClaim(tx.QueryRow(
			`SELECT session_id, task_id, owner, status, COALESCE(note, ''), updated_at
			   FROM peer_task_claims
			  WHERE session_id = ? AND task_id = ?`,
			sessionID, taskID,
		).Scan)
		if errors.Is(qerr, sql.ErrNoRows) {
			return PeerTaskClaim{}, fmt.Errorf("%w: session=%s task=%s", ErrPeerTaskNotFound, sessionID, taskID)
		}
		if qerr != nil {
			return PeerTaskClaim{}, fmt.Errorf("store: inspect peer task claim: %w", qerr)
		}
		return cur, fmt.Errorf("%w: task %q is owned by %q (status=%s), not %q", ErrPeerTaskNotOwner, taskID, cur.Owner, cur.Status, owner)
	}

	claim, err := scanPeerTaskClaim(tx.QueryRow(
		`SELECT session_id, task_id, owner, status, COALESCE(note, ''), updated_at
		   FROM peer_task_claims
		  WHERE session_id = ? AND task_id = ?`,
		sessionID, taskID,
	).Scan)
	if err != nil {
		return PeerTaskClaim{}, fmt.Errorf("store: read updated peer task claim: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return PeerTaskClaim{}, fmt.Errorf("store: commit peer task update: %w", err)
	}
	return claim, nil
}

// ListPeerTaskClaims returns all peer task claims for sessionID ordered by task_id.
func (s *Store) ListPeerTaskClaims(sessionID string) ([]PeerTaskClaim, error) {
	if s == nil || s.DB == nil {
		return nil, errors.New("store: database not initialised")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("store: peer task session_id is required")
	}

	rows, err := s.ReadDB().Query(
		`SELECT session_id, task_id, owner, status, COALESCE(note, ''), updated_at
		   FROM peer_task_claims
		  WHERE session_id = ?
		  ORDER BY task_id ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list peer task claims: %w", err)
	}
	defer rows.Close()

	var out []PeerTaskClaim
	for rows.Next() {
		c, err := scanPeerTaskClaim(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("store: scan peer task claim: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list peer task claims rows: %w", err)
	}
	return out, nil
}

func scanPeerTaskClaim(scan func(dest ...any) error) (PeerTaskClaim, error) {
	var (
		c          PeerTaskClaim
		updatedStr string
	)
	if err := scan(&c.SessionID, &c.TaskID, &c.Owner, &c.Status, &c.Note, &updatedStr); err != nil {
		return PeerTaskClaim{}, err
	}
	if t, err := parseStoreTime(updatedStr); err == nil {
		c.UpdatedAt = t
	}
	return c, nil
}

func normalizePeerTaskStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claimed":
		return "claimed"
	case "done":
		return "done"
	case "release", "released":
		return "released"
	default:
		return ""
	}
}
