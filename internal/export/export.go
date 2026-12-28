// Package export reads uta's SQLite database (and the blob store alongside
// it) into a single self-describing JSON value, and reverses the operation.
//
// Export shape:
//
//	{
//	  "header": {
//	    "uta_version": "...", "schema_version": "...",
//	    "exported_at": "...", "scope": "session" | "all",
//	    "session_ids": [...], "row_counts": {...},
//	    "body_sha256": "..."     // hash of the canonical body (excluding this field)
//	  },
//	  "sessions": [...],
//	  "subtasks": [...],
//	  "events": [...],
//	  "blobs": { "<basename>": "<base64>", ... }    // omitted when --no-blobs
//	}
//
// Blob references in rows are canonicalized to "blob:<basename>" so the export
// is portable across machines.
package export

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/version"
)

// FormatVersion is bumped if Export's on-disk shape changes incompatibly.
const FormatVersion = 1

// Header is the export's self-describing envelope.
type Header struct {
	FormatVersion int       `json:"format_version"`
	UtaVersion    string    `json:"uta_version"`
	SchemaVersion string    `json:"schema_version"`
	ExportedAt    time.Time `json:"exported_at"`
	Scope         string    `json:"scope"`
	SessionIDs    []string  `json:"session_ids"`
	IncludeBlobs  bool      `json:"include_blobs"`
	// Redacted records whether the secret-scrubbing pass ran; Redactions
	// is the per-rule replacement count (empty map when nothing matched).
	// Importers and reviewers can tell at a glance whether an export is
	// safe to share and what was removed.
	Redacted   bool           `json:"redacted"`
	Redactions map[string]int `json:"redactions,omitempty"`
	RowCounts  map[string]int `json:"row_counts"`
	BodySHA256 string         `json:"body_sha256,omitempty"`
}

// Export is the root of the JSON document.
type Export struct {
	Header   Header            `json:"header"`
	Sessions []SessionRow      `json:"sessions"`
	Subtasks []SubtaskRow      `json:"subtasks"`
	Events   []EventRow        `json:"events"`
	Blobs    map[string]string `json:"blobs,omitempty"`
}

// SessionRow is the serializable session record.
type SessionRow struct {
	ID             string     `json:"id"`
	Goal           string     `json:"goal"`
	Worker         string     `json:"worker"`
	Planner        string     `json:"planner,omitempty"`
	Status         string     `json:"status"`
	CreatedAt      time.Time  `json:"created_at"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
	FinalAnswerRef string     `json:"final_answer_ref,omitempty"`
	WorkflowPath   string     `json:"workflow_path,omitempty"`
	ModeName       string     `json:"mode_name,omitempty"`
	MetaJSON       string     `json:"meta_json,omitempty"`
	// Ledger is the session's chain state (internal/ledger). Absent for a
	// session recorded before the ledger existed.
	Ledger *SessionLedger `json:"ledger,omitempty"`
}

// SessionLedger is what a session's hash chain starts from and ends in.
type SessionLedger struct {
	PrincipalID     string `json:"principal_id,omitempty"`
	PrincipalSource string `json:"principal_source,omitempty"`
	Surface         string `json:"surface,omitempty"`
	Head            string `json:"head"`
	Count           int64  `json:"count"`
	Base            int64  `json:"base,omitempty"`
}

// SubtaskRow is the serializable subtask record.
type SubtaskRow struct {
	ID                string     `json:"id"`
	SessionID         string     `json:"session_id"`
	Ord               int        `json:"ord"`
	SpecID            string     `json:"spec_id,omitempty"`
	Title             string     `json:"title"`
	PromptRef         string     `json:"prompt_ref,omitempty"`
	Worker            string     `json:"worker"`
	ProviderSessionID string     `json:"provider_session_id,omitempty"`
	Status            string     `json:"status"`
	StartedAt         *time.Time `json:"started_at,omitempty"`
	CompletedAt       *time.Time `json:"completed_at,omitempty"`
	ResultText        string     `json:"result_text,omitempty"`
	RawOutputRef      string     `json:"raw_output_ref,omitempty"`
	Error             string     `json:"error,omitempty"`
	ErrorKind         string     `json:"error_kind,omitempty"`
	MetaJSON          string     `json:"meta_json,omitempty"`
}

// EventRow is the serializable trajectory event record.
type EventRow struct {
	SessionID string          `json:"session_id"`
	SubtaskID string          `json:"subtask_id,omitempty"`
	Seq       int64           `json:"seq"`
	Ts        time.Time       `json:"ts"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
	// Chain fields; empty for an event recorded before the ledger existed.
	Pos      int64  `json:"ledger_pos,omitempty"`
	PrevHash string `json:"prev_hash,omitempty"`
	Hash     string `json:"event_hash,omitempty"`
	// Redacted is set when the export scrubbed this payload. The event then
	// no longer matches its hash; its place in the chain still does.
	Redacted bool `json:"redacted,omitempty"`
}

// Options controls Run.
type Options struct {
	// SessionID, if non-empty, restricts the export to that session.
	SessionID string
	// All=true exports every session in the store. Mutually exclusive with SessionID.
	All bool
	// IncludeBlobs=true reads referenced blob files and inlines them as base64.
	IncludeBlobs bool
	// NoRedact=true skips the secret-scrubbing pass. The zero value keeps
	// redaction ON — exports are outward-facing artifacts and raw provider
	// output can contain keys, tokens, and env dumps. Callers that want a
	// byte-faithful local backup opt out explicitly (--no-redact).
	NoRedact bool
}

// Run produces an Export from a live store. The caller is responsible for
// JSON-marshaling the result and writing it wherever they want.
func Run(s *store.Store, blobsDir string, opts Options) (*Export, error) {
	if opts.SessionID == "" && !opts.All {
		return nil, errors.New("export: either SessionID or All must be set")
	}
	if opts.SessionID != "" && opts.All {
		return nil, errors.New("export: SessionID and All are mutually exclusive")
	}

	schemaHead, err := store.SchemaHead(s.DB)
	if err != nil {
		return nil, fmt.Errorf("read schema head: %w", err)
	}

	var sessionIDs []string
	if opts.SessionID != "" {
		// Verify it exists; surface a clean error if not.
		if _, err := s.GetSession(opts.SessionID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("session not found: %s", opts.SessionID)
			}
			return nil, err
		}
		sessionIDs = []string{opts.SessionID}
	} else {
		rows, err := s.ListSessions(0, 0, "")
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			sessionIDs = append(sessionIDs, r.ID)
		}
	}

	// Track basename → original-path mapping so we can read blob contents once.
	blobPaths := map[string]string{}
	refToBlob := func(ref string) string {
		if ref == "" {
			return ""
		}
		base := filepath.Base(ref)
		blobPaths[base] = ref
		return "blob:" + base
	}

	out := &Export{}
	for _, sid := range sessionIDs {
		sess, err := s.GetSession(sid)
		if err != nil {
			return nil, fmt.Errorf("read session %s: %w", sid, err)
		}
		out.Sessions = append(out.Sessions, SessionRow{
			ID:             sess.ID,
			Goal:           sess.Goal,
			Worker:         sess.Worker,
			Planner:        sess.Planner,
			Status:         sess.Status,
			CreatedAt:      sess.CreatedAt,
			CompletedAt:    sess.CompletedAt,
			FinalAnswerRef: refToBlob(sess.FinalAnswerRef),
			WorkflowPath:   sess.WorkflowPath,
			ModeName:       sess.ModeName,
			MetaJSON:       sess.MetaJSON,
		})
		led, err := s.LedgerSession(sid)
		if err != nil {
			return nil, fmt.Errorf("read ledger state for %s: %w", sid, err)
		}
		if led.Head != "" {
			out.Sessions[len(out.Sessions)-1].Ledger = &SessionLedger{
				PrincipalID:     led.PrincipalID,
				PrincipalSource: led.PrincipalSource,
				Surface:         led.Surface,
				Head:            led.Head,
				Count:           led.Count,
				Base:            led.Base,
			}
		}

		subs, err := s.SubtaskListBySession(sid, 0, 0)
		if err != nil {
			return nil, fmt.Errorf("read subtasks for %s: %w", sid, err)
		}
		for _, sub := range subs {
			out.Subtasks = append(out.Subtasks, SubtaskRow{
				ID:                sub.ID,
				SessionID:         sub.SessionID,
				Ord:               sub.Ord,
				SpecID:            sub.SpecID,
				Title:             sub.Title,
				PromptRef:         refToBlob(sub.PromptRef),
				Worker:            sub.Worker,
				ProviderSessionID: sub.ProviderSessionID,
				Status:            sub.Status,
				StartedAt:         sub.StartedAt,
				CompletedAt:       sub.CompletedAt,
				ResultText:        sub.ResultText,
				RawOutputRef:      refToBlob(sub.RawOutputRef),
				Error:             sub.Error,
				ErrorKind:         sub.ErrorKind,
				MetaJSON:          sub.MetaJSON,
			})
		}

		events, err := s.ListEvents(sid, 0, 0)
		if err != nil {
			return nil, fmt.Errorf("read events for %s: %w", sid, err)
		}
		chained, err := s.LedgerEvents(sid)
		if err != nil {
			return nil, fmt.Errorf("read chain for %s: %w", sid, err)
		}
		chainByID := make(map[int64]store.LedgerEvent, len(chained))
		for _, c := range chained {
			chainByID[c.ID] = c
		}
		for _, ev := range events {
			c := chainByID[ev.ID]
			out.Events = append(out.Events, EventRow{
				SessionID: ev.SessionID,
				SubtaskID: ev.SubtaskID,
				Seq:       ev.Seq,
				Ts:        ev.Ts,
				Kind:      ev.Kind,
				Payload:   ev.Payload,
				Pos:       c.Pos,
				PrevHash:  c.PrevHash,
				Hash:      c.Hash,
			})
		}
	}

	if opts.IncludeBlobs {
		out.Blobs = make(map[string]string, len(blobPaths))
		for base, path := range blobPaths {
			data, err := os.ReadFile(path)
			if err != nil {
				if os.IsNotExist(err) {
					// Blob referenced by a row but missing on disk — record as empty
					// rather than fail; importer will surface this in its report.
					out.Blobs[base] = ""
					continue
				}
				return nil, fmt.Errorf("read blob %s: %w", path, err)
			}
			out.Blobs[base] = base64.StdEncoding.EncodeToString(data)
		}
	}

	// Scrub secret-shaped strings from every text field that can carry
	// raw provider output. Applied before the body hash so the hash
	// covers what's actually in the file. Refs and IDs are left alone —
	// they're content-addressed names, not content.
	var redactions redact.Result
	if !opts.NoRedact {
		redactions = scrubExport(out)
	}

	scope := "session"
	if opts.All {
		scope = "all"
	}
	out.Header = Header{
		FormatVersion: FormatVersion,
		UtaVersion:    version.Version,
		SchemaVersion: schemaHead,
		ExportedAt:    time.Now().UTC(),
		Scope:         scope,
		SessionIDs:    sessionIDs,
		IncludeBlobs:  opts.IncludeBlobs,
		Redacted:      !opts.NoRedact,
		Redactions:    redactions.Counts,
		RowCounts: map[string]int{
			"sessions": len(out.Sessions),
			"subtasks": len(out.Subtasks),
			"events":   len(out.Events),
			"blobs":    len(out.Blobs),
		},
	}

	// Compute body hash (everything except header.body_sha256) so importers can
	// verify integrity. Marshaling with BodySHA256 empty gives us the canonical
	// pre-hash representation.
	out.Header.BodySHA256 = ""
	canonical, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("canonicalize: %w", err)
	}
	sum := sha256.Sum256(canonical)
	out.Header.BodySHA256 = hex.EncodeToString(sum[:])

	return out, nil
}

// scrubExport runs the redaction pass over every field that can carry
// raw provider output: session goals, subtask titles/results/errors,
// event payloads, and inlined blob contents. Blob values are base64 —
// they are decoded, scrubbed, and re-encoded so the secret never
// survives in either representation. Returns the merged counts.
func scrubExport(out *Export) redact.Result {
	var total redact.Result
	scrub := func(s *string) {
		if *s == "" {
			return
		}
		clean, res := redact.String(*s)
		*s = clean
		total.Merge(res)
	}
	for i := range out.Sessions {
		scrub(&out.Sessions[i].Goal)
		scrub(&out.Sessions[i].MetaJSON)
	}
	for i := range out.Subtasks {
		scrub(&out.Subtasks[i].Title)
		scrub(&out.Subtasks[i].ResultText)
		scrub(&out.Subtasks[i].Error)
		scrub(&out.Subtasks[i].MetaJSON)
	}
	for i := range out.Events {
		if len(out.Events[i].Payload) == 0 {
			continue
		}
		clean, res := redact.Bytes(out.Events[i].Payload)
		out.Events[i].Payload = clean
		if res.Total() > 0 && out.Events[i].Hash != "" {
			out.Events[i].Redacted = true
		}
		total.Merge(res)
	}
	for base, b64 := range out.Blobs {
		if b64 == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			continue // not valid base64; leave as-is rather than corrupt
		}
		clean, res := redact.Bytes(raw)
		if res.Total() > 0 {
			out.Blobs[base] = base64.StdEncoding.EncodeToString(clean)
			total.Merge(res)
		}
	}
	return total
}
