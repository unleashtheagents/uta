package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/ledger"
)

// Principal is who a session is attributed to and how it was started. It is
// a declaration, not a proof: uta records what the environment says.
type Principal struct {
	// ID is the declared identity, for example an e-mail address or a
	// service name. Empty when it was withheld.
	ID string
	// Source says where ID came from: env, git, os, or withheld.
	Source string
	// Surface is the way in: cli, shell, mcp, web, ci.
	Surface string
}

// principalState holds the process-wide attribution every new session is
// sealed with. The resolver runs once, the first time a session is created,
// so commands that never start a session do not pay for it.
type principalState struct {
	mu       sync.Mutex
	resolve  func() Principal
	resolved bool
	value    Principal
	surface  string
}

// SetPrincipal installs the function that answers "who is running this
// process". It is called at most once.
func (s *Store) SetPrincipal(resolve func() Principal) {
	s.who.mu.Lock()
	defer s.who.mu.Unlock()
	s.who.resolve = resolve
	s.who.resolved = false
}

// SetSurface names the default way sessions of this process are started. It
// overrides the surface the resolver reports.
//
// Deprecated: for concurrent multi-surface callers, set Session.Surface on
// CreateSession instead so concurrent surfaces cannot overwrite each other.
// Retained as a backwards-compatibility default when Session.Surface is empty.
func (s *Store) SetSurface(surface string) {
	s.who.mu.Lock()
	defer s.who.mu.Unlock()
	s.who.surface = surface
}

func (s *Store) principal() Principal {
	s.who.mu.Lock()
	defer s.who.mu.Unlock()
	if !s.who.resolved {
		if s.who.resolve != nil {
			s.who.value = s.who.resolve()
		}
		s.who.resolved = true
	}
	p := s.who.value
	if s.who.surface != "" {
		p.Surface = s.who.surface
	}
	return p
}

// LedgerSession is a session's chain state.
type LedgerSession struct {
	ID              string
	CreatedAt       time.Time
	PrincipalID     string
	PrincipalSource string
	Surface         string
	Head            string
	Count           int64
	Base            int64
	// Origin is "" for a session recorded here, "import" or
	// "import-redacted" for one restored from an export file.
	Origin string
}

// Seal returns what the session's chain starts from.
func (l LedgerSession) Seal() ledger.Seal {
	return ledger.Seal{
		SessionID:       l.ID,
		CreatedAtNano:   l.CreatedAt.UnixNano(),
		PrincipalID:     l.PrincipalID,
		PrincipalSource: l.PrincipalSource,
		Surface:         l.Surface,
		Base:            l.Base,
	}
}

// LedgerEvent is one event with its chain fields.
type LedgerEvent struct {
	EventRow
	Pos      int64
	PrevHash string
	Hash     string
}

// LedgerSession returns one session's chain state, or sql.ErrNoRows.
func (s *Store) LedgerSession(id string) (LedgerSession, error) {
	var l LedgerSession
	var createdNs int64
	err := s.DB.QueryRow(
		`SELECT id, created_at, principal_id, principal_source, surface, ledger_head, ledger_count, ledger_base, ledger_origin
		 FROM sessions WHERE id = ?`, id,
	).Scan(&l.ID, &createdNs, &l.PrincipalID, &l.PrincipalSource, &l.Surface, &l.Head, &l.Count, &l.Base, &l.Origin)
	if err != nil {
		return l, err
	}
	l.CreatedAt = time.Unix(0, createdNs)
	return l, nil
}

// LedgerEvents returns every event of a session with its chain fields, in
// the order the events were written.
func (s *Store) LedgerEvents(sessionID string) ([]LedgerEvent, error) {
	rows, err := s.DB.Query(
		`SELECT id, session_id, COALESCE(subtask_id, ''), seq, ts, kind, payload_json, ledger_pos, prev_hash, event_hash
		 FROM trajectory_events WHERE session_id = ? ORDER BY id ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LedgerEvent
	for rows.Next() {
		var ev LedgerEvent
		var tsNs int64
		var payload string
		if err := rows.Scan(&ev.ID, &ev.SessionID, &ev.SubtaskID, &ev.Seq, &tsNs, &ev.Kind, &payload,
			&ev.Pos, &ev.PrevHash, &ev.Hash); err != nil {
			return nil, err
		}
		ev.Ts = time.Unix(0, tsNs)
		ev.Payload = json.RawMessage(payload)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// insertChainedEvent writes one event and extends its session's chain in a
// single transaction, so two writers (goroutines or processes) can never
// chain to the same predecessor. The first statement is a write, which makes
// SQLite take the write lock up front instead of failing on a lock upgrade.
func (s *Store) insertChainedEvent(sessionID, subtaskID string, seq int64, ts time.Time, kind string, payload json.RawMessage) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			_ = tx.Rollback()
		}
	}()

	var seal ledger.Seal
	var head string
	var pos int64
	seal.SessionID = sessionID
	err = tx.QueryRow(
		`UPDATE sessions SET ledger_count = ledger_count + 1 WHERE id = ?
		 RETURNING ledger_head, ledger_count, ledger_base, created_at, principal_id, principal_source, surface`,
		sessionID,
	).Scan(&head, &pos, &seal.Base, &seal.CreatedAtNano, &seal.PrincipalID, &seal.PrincipalSource, &seal.Surface)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("insert event: session %s does not exist", sessionID)
	}
	if err != nil {
		return err
	}

	if head == "" {
		// A session recorded before the ledger existed is being continued.
		// The chain starts here; the seal remembers how many events came
		// before it.
		if err := tx.QueryRow(`SELECT COUNT(*) FROM trajectory_events WHERE session_id = ?`, sessionID).Scan(&seal.Base); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE sessions SET ledger_base = ? WHERE id = ?`, seal.Base, sessionID); err != nil {
			return err
		}
		head = ledger.Genesis(seal)
	}

	hash := ledger.EventHash(head, ledger.EventData{
		SessionID: sessionID,
		SubtaskID: subtaskID,
		Pos:       pos,
		Seq:       seq,
		TsNano:    ts.UnixNano(),
		Kind:      kind,
		Payload:   payload,
	})
	if _, err := tx.Exec(
		`INSERT INTO trajectory_events (session_id, subtask_id, seq, ts, kind, payload_json, ledger_pos, prev_hash, event_hash)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, nullable(subtaskID), seq, ts.UnixNano(), kind, string(payload), pos, head, hash,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE sessions SET ledger_head = ? WHERE id = ?`, hash, sessionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	done = true
	return nil
}
