package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

const (
	liveSteerNotesKeyPrefix = "steer:notes:"
	liveSteerPauseKeyPrefix = "steer:pause:"
)

// LiveSteerNotesKey returns the SQLite whiteboard key storing accumulated
// mid-flight operator steering notes for sessionID.
func LiveSteerNotesKey(sessionID string) string {
	return liveSteerNotesKeyPrefix + strings.TrimSpace(sessionID)
}

// LiveSteerPauseKey returns the SQLite whiteboard key storing an operator
// pause-after-wave request for sessionID.
func LiveSteerPauseKey(sessionID string) string {
	return liveSteerPauseKeyPrefix + strings.TrimSpace(sessionID)
}

type liveSteerNoteRecord struct {
	Type      string   `json:"type"`
	SessionID string   `json:"session_id,omitempty"`
	Note      string   `json:"note,omitempty"`
	Notes     []string `json:"notes,omitempty"`
	Ts        string   `json:"ts,omitempty"`
}

type liveSteerPauseRecord struct {
	Type           string `json:"type"`
	SessionID      string `json:"session_id,omitempty"`
	PauseAfterWave bool   `json:"pause_after_wave"`
	Pause          bool   `json:"pause,omitempty"`
	Ts             string `json:"ts,omitempty"`
}

// PostLiveSteerNote appends a mid-flight operator guidance note for sessionID
// into the SQLite-backed Whiteboard under `steer:notes:<sessionID>`. Because
// Whiteboard.Set appends immutable rows in SQLite WAL mode, both in-process
// callers (Web Mission Control, `uta shell`) and separate terminal processes
// sharing the SQLite database can steer an active DAG run without races.
func PostLiveSteerNote(wb *whiteboard.Store, sessionID, note string) error {
	if wb == nil || wb.DB == nil {
		return errors.New("live steer: whiteboard store is not initialised")
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return errors.New("live steer: session_id is required")
	}
	trimmed := strings.TrimSpace(note)
	if trimmed == "" {
		return errors.New("live steer: note is required")
	}
	payload, err := json.Marshal(liveSteerNoteRecord{
		Type:      "operator_steer",
		SessionID: sid,
		Note:      trimmed,
		Ts:        time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return fmt.Errorf("live steer: encode note: %w", err)
	}
	_, err = wb.Set(whiteboard.Entry{
		Key:           LiveSteerNotesKey(sid),
		ValueJSON:     string(payload),
		AuthorMode:    "operator",
		AuthorSession: sid,
	})
	return err
}

// RequestPauseAfterWave records an operator pause-after-wave signal for
// sessionID under `steer:pause:<sessionID>` in the SQLite Whiteboard. At the
// next inter-wave boundary, runDAG finishes the active wave cleanly, skips
// launching further waves, and leaves completed outcomes ready for
// `uta run --resume-session <id>`.
func RequestPauseAfterWave(wb *whiteboard.Store, sessionID string) error {
	if wb == nil || wb.DB == nil {
		return errors.New("live steer: whiteboard store is not initialised")
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return errors.New("live steer: session_id is required")
	}
	payload, err := json.Marshal(liveSteerPauseRecord{
		Type:           "operator_pause",
		SessionID:      sid,
		PauseAfterWave: true,
		Ts:             time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return fmt.Errorf("live steer: encode pause flag: %w", err)
	}
	_, err = wb.Set(whiteboard.Entry{
		Key:           LiveSteerPauseKey(sid),
		ValueJSON:     string(payload),
		AuthorMode:    "operator",
		AuthorSession: sid,
	})
	return err
}

type liveSteerCursorKey struct {
	sup       *Supervisor
	sessionID string
}

var (
	liveSteerMu       sync.Mutex
	liveSteerConsumed = map[liveSteerCursorKey]int{}
)

func (s *Supervisor) clearLiveSteerSession(sessionID string) {
	sid := strings.TrimSpace(sessionID)
	if s == nil || sid == "" {
		return
	}
	liveSteerMu.Lock()
	delete(liveSteerConsumed, liveSteerCursorKey{sup: s, sessionID: sid})
	liveSteerMu.Unlock()
}

func (s *Supervisor) liveSteerWhiteboard() *whiteboard.Store {
	if s == nil {
		return nil
	}
	if s.deps.Whiteboard != nil && s.deps.Whiteboard.DB != nil {
		return s.deps.Whiteboard
	}
	if s.deps.Store != nil && s.deps.Store.DB != nil {
		return whiteboard.New(s.deps.Store.DB)
	}
	return nil
}

// drainLiveSteer reads any newly posted operator steering notes and the
// pause-after-wave flag for sessionID from the SQLite Whiteboard. Each newly
// consumed note is emitted once to the session trajectory as
// `trajectory.SubtaskStdout` (`{"type":"operator_steer","note":...}`) and
// returned so runDAG can append it to the active `liveSteerContext` block
// injected into subsequent wave worker prompts and final synthesis.
func (s *Supervisor) drainLiveSteer(sessionID string) (notes []string, pause bool) {
	sid := strings.TrimSpace(sessionID)
	wb := s.liveSteerWhiteboard()
	if wb == nil || sid == "" {
		return nil, false
	}

	entries, err := wb.History(LiveSteerNotesKey(sid))
	if err != nil {
		if s.deps.Recorder != nil {
			s.dbErr(sid, "", "whiteboard_steer_notes", err)
		}
	} else if len(entries) > 0 {
		allNotes := make([]string, 0, len(entries))
		for _, e := range entries {
			var rec liveSteerNoteRecord
			if uerr := json.Unmarshal([]byte(e.ValueJSON), &rec); uerr != nil {
				continue
			}
			if n := strings.TrimSpace(rec.Note); n != "" {
				allNotes = append(allNotes, n)
			}
			for _, item := range rec.Notes {
				if n := strings.TrimSpace(item); n != "" {
					allNotes = append(allNotes, n)
				}
			}
		}

		key := liveSteerCursorKey{sup: s, sessionID: sid}
		liveSteerMu.Lock()
		consumed := liveSteerConsumed[key]
		if len(allNotes) > consumed {
			notes = append([]string(nil), allNotes[consumed:]...)
			liveSteerConsumed[key] = len(allNotes)
		}
		liveSteerMu.Unlock()

		if s.deps.Recorder != nil {
			for _, n := range notes {
				s.emit(sid, "", trajectory.SubtaskStdout, map[string]any{
					"type": "operator_steer",
					"note": n,
				})
			}
		}
	}

	pEntry, ok, perr := wb.Get(LiveSteerPauseKey(sid))
	if perr != nil {
		if s.deps.Recorder != nil {
			s.dbErr(sid, "", "whiteboard_steer_pause", perr)
		}
	} else if ok {
		var pRec liveSteerPauseRecord
		if uerr := json.Unmarshal([]byte(pEntry.ValueJSON), &pRec); uerr == nil {
			pause = pRec.PauseAfterWave || pRec.Pause
		} else {
			var rawBool bool
			if berr := json.Unmarshal([]byte(pEntry.ValueJSON), &rawBool); berr == nil {
				pause = rawBool
			}
		}
	}

	return notes, pause
}

func formatLiveSteerContext(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## Live Operator Steering\n\n")
	sb.WriteString("The human operator sent mid-flight steering guidance during execution. Honor these instructions:\n\n")
	for i, n := range notes {
		fmt.Fprintf(&sb, "%d. %s\n", i+1, n)
	}
	sb.WriteString("\n---\n\n")
	return sb.String()
}
