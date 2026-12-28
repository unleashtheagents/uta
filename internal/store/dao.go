package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/ledger"
)

// Session is one orchestration run.
type Session struct {
	ID             string
	Goal           string
	Worker         string
	Planner        string
	Status         string
	CreatedAt      time.Time
	CompletedAt    *time.Time
	FinalAnswerRef string
	WorkflowPath   string
	MetaJSON       string
	// ModeName is the name of the active MissionProfile when the session
	// was created. Empty when the run had no profile attached. Surfaced by
	// `uta mode list` (last_used_at + totals) and `uta dash`.
	ModeName string
	// Surface overrides the store's default audit surface (cli, shell, mcp,
	// web, ci, acp) when sealing this session's ledger genesis hash. When
	// empty, CreateSession falls back to the store's principal/SetSurface
	// default.
	Surface string
}

// Subtask is one decomposed unit dispatched to a provider.
type Subtask struct {
	ID        string
	SessionID string
	Ord       int
	// SpecID is the planner-assigned identifier (e.g. "s1") for plan-derived
	// subtasks. Empty for rows the engine creates outside a Plan (resume
	// turns, reflector critics/tools/reviser).
	SpecID            string
	Title             string
	PromptRef         string
	Worker            string
	ProviderSessionID string
	Status            string
	StartedAt         *time.Time
	CompletedAt       *time.Time
	ResultText        string
	RawOutputRef      string
	Error             string
	ErrorKind         string
	MetaJSON          string
}

// CreateSession persists a freshly-started run row. The row is sealed with
// the process's principal and surface (using sess.Surface when non-empty,
// otherwise falling back to the store's default), and its chain starts at the
// seal's genesis hash (see ledger.go).
func (s *Store) CreateSession(sess Session) error {
	who := s.principal()
	surface := nonEmpty(sess.Surface, who.Surface)
	genesis := ledger.Genesis(ledger.Seal{
		SessionID:       sess.ID,
		CreatedAtNano:   sess.CreatedAt.UnixNano(),
		PrincipalID:     who.ID,
		PrincipalSource: who.Source,
		Surface:         surface,
	})
	_, err := s.DB.Exec(
		`INSERT INTO sessions (id, goal, worker, planner, status, created_at, workflow_path, meta_json, mode_name,
		                       principal_id, principal_source, surface, ledger_head)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.Goal, sess.Worker, nullable(sess.Planner), sess.Status,
		sess.CreatedAt.UnixNano(), nullable(sess.WorkflowPath), nonEmpty(sess.MetaJSON, "{}"),
		nullable(sess.ModeName),
		who.ID, who.Source, surface, genesis,
	)
	return err
}

// MarkSession sets status, completed_at, and final answer ref atomically.
func (s *Store) MarkSession(id, status, finalAnswerRef string) error {
	_, err := s.DB.Exec(
		`UPDATE sessions SET status = ?, completed_at = ?, final_answer_ref = ? WHERE id = ?`,
		status, time.Now().UnixNano(), nullable(finalAnswerRef), id,
	)
	return err
}

// UpdateSessionMeta updates sessions.meta_json for an existing session row
// (used by durable checkpoints such as Reflector iteration state).
func (s *Store) UpdateSessionMeta(id, metaJSON string) error {
	_, err := s.DB.Exec(
		`UPDATE sessions SET meta_json = ? WHERE id = ?`,
		nonEmpty(metaJSON, "{}"), id,
	)
	return err
}

// CreateSubtask inserts a pending subtask row.
func (s *Store) CreateSubtask(t Subtask) error {
	_, err := s.DB.Exec(
		`INSERT INTO subtasks (id, session_id, ord, spec_id, title, prompt_ref, worker, status, meta_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.SessionID, t.Ord, nullable(t.SpecID), t.Title, t.PromptRef, t.Worker, t.Status,
		nonEmpty(t.MetaJSON, "{}"),
	)
	return err
}

// UpdateSubtask applies the terminal-state fields after a subtask finishes.
// When t.MetaJSON is empty, any previously stored meta_json (such as DAG spec
// metadata recorded at CreateSubtask time) is preserved.
func (s *Store) UpdateSubtask(t Subtask) error {
	var started, completed any
	if t.StartedAt != nil {
		started = t.StartedAt.UnixNano()
	}
	if t.CompletedAt != nil {
		completed = t.CompletedAt.UnixNano()
	}
	_, err := s.DB.Exec(
		`UPDATE subtasks SET provider_session_id = ?, status = ?, started_at = ?, completed_at = ?,
		 result_text = ?, raw_output_ref = ?, error = ?, error_kind = ?,
		 meta_json = CASE WHEN ? = '' THEN meta_json ELSE ? END WHERE id = ?`,
		nullable(t.ProviderSessionID), t.Status, started, completed,
		nullable(t.ResultText), nullable(t.RawOutputRef), nullable(t.Error), nullable(t.ErrorKind),
		t.MetaJSON, t.MetaJSON,
		t.ID,
	)
	return err
}

// InsertEvent persists one trajectory event and chains it to the event
// before it. The seq value must be supplied by the caller (the recorder
// maintains a monotonic counter per session).
func (s *Store) InsertEvent(sessionID, subtaskID string, seq int64, ts time.Time, kind string, payload json.RawMessage) error {
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	return s.insertChainedEvent(sessionID, subtaskID, seq, ts, kind, payload)
}

// ListSessions returns sessions newest-first. limit<=0 means no row cap;
// offset<=0 means start at the first row. Callers that want a default
// page size (e.g. the CLI) supply it themselves.
func (s *Store) ListSessions(limit, offset int, statusFilter string) ([]Session, error) {
	q := `SELECT id, goal, worker, COALESCE(planner, ''), status, created_at, completed_at, COALESCE(final_answer_ref, ''), COALESCE(workflow_path, ''), meta_json, COALESCE(mode_name, '') FROM sessions`
	args := []any{}
	if statusFilter != "" {
		q += ` WHERE status = ?`
		args = append(args, statusFilter)
	}
	q += ` ORDER BY created_at DESC`
	pageSQL, pageArgs := paginationSQL(limit, offset)
	q += pageSQL
	args = append(args, pageArgs...)

	rows, err := s.ReadDB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var sess Session
		var createdNs int64
		var completedNs sql.NullInt64
		if err := rows.Scan(&sess.ID, &sess.Goal, &sess.Worker, &sess.Planner, &sess.Status,
			&createdNs, &completedNs, &sess.FinalAnswerRef, &sess.WorkflowPath, &sess.MetaJSON, &sess.ModeName); err != nil {
			return nil, err
		}
		sess.CreatedAt = time.Unix(0, createdNs)
		sess.CompletedAt = nullTime(completedNs)
		out = append(out, sess)
	}
	return out, rows.Err()
}

// GetSession returns one session by id, or sql.ErrNoRows.
func (s *Store) GetSession(id string) (Session, error) {
	var sess Session
	var createdNs int64
	var completedNs sql.NullInt64
	err := s.ReadDB().QueryRow(
		`SELECT id, goal, worker, COALESCE(planner, ''), status, created_at, completed_at, COALESCE(final_answer_ref, ''), COALESCE(workflow_path, ''), meta_json, COALESCE(mode_name, '') FROM sessions WHERE id = ?`, id,
	).Scan(&sess.ID, &sess.Goal, &sess.Worker, &sess.Planner, &sess.Status,
		&createdNs, &completedNs, &sess.FinalAnswerRef, &sess.WorkflowPath, &sess.MetaJSON, &sess.ModeName)
	if err != nil {
		return sess, err
	}
	sess.CreatedAt = time.Unix(0, createdNs)
	sess.CompletedAt = nullTime(completedNs)
	return sess, nil
}

// EventRow is one row from trajectory_events.
type EventRow struct {
	ID        int64
	SessionID string
	SubtaskID string
	Seq       int64
	Ts        time.Time
	Kind      string
	Payload   json.RawMessage
}

// ListEvents returns events for a session in seq order. limit<=0 means no
// row cap; offset<=0 means start at the first row.
func (s *Store) ListEvents(sessionID string, limit, offset int) ([]EventRow, error) {
	q := `SELECT id, session_id, COALESCE(subtask_id, ''), seq, ts, kind, payload_json FROM trajectory_events WHERE session_id = ? ORDER BY seq ASC`
	args := []any{sessionID}
	pageSQL, pageArgs := paginationSQL(limit, offset)
	q += pageSQL
	args = append(args, pageArgs...)
	rows, err := s.ReadDB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventRow
	for rows.Next() {
		var ev EventRow
		var tsNs int64
		var payload string
		if err := rows.Scan(&ev.ID, &ev.SessionID, &ev.SubtaskID, &ev.Seq, &tsNs, &ev.Kind, &payload); err != nil {
			return nil, err
		}
		ev.Ts = time.Unix(0, tsNs)
		ev.Payload = json.RawMessage(payload)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// LastSubtask returns the highest-ord subtask for a session — used by resume
// to recover the provider's session id.
func (s *Store) LastSubtask(sessionID string) (Subtask, error) {
	var t Subtask
	var started, completed sql.NullInt64
	err := s.ReadDB().QueryRow(
		`SELECT id, session_id, ord, COALESCE(spec_id, ''), title, prompt_ref, worker, COALESCE(provider_session_id, ''), status, started_at, completed_at, COALESCE(result_text, ''), COALESCE(raw_output_ref, ''), COALESCE(error, ''), COALESCE(error_kind, ''), meta_json FROM subtasks WHERE session_id = ? ORDER BY ord DESC LIMIT 1`, sessionID,
	).Scan(&t.ID, &t.SessionID, &t.Ord, &t.SpecID, &t.Title, &t.PromptRef, &t.Worker, &t.ProviderSessionID, &t.Status,
		&started, &completed, &t.ResultText, &t.RawOutputRef, &t.Error, &t.ErrorKind, &t.MetaJSON)
	if err != nil {
		return t, err
	}
	t.StartedAt = nullTime(started)
	t.CompletedAt = nullTime(completed)
	return t, nil
}

// RecordProvidersSeen upserts current detection results so `uta doctor` and
// `uta providers --refresh` keep a persistent snapshot.
func (s *Store) RecordProvidersSeen(name, binaryPath, version string, capabilities []string, notes string) error {
	_, err := s.DB.Exec(
		`INSERT INTO providers_seen (name, binary_path, version, capabilities, last_detected, notes)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET binary_path=excluded.binary_path, version=excluded.version,
		   capabilities=excluded.capabilities, last_detected=excluded.last_detected, notes=excluded.notes`,
		name, nullable(binaryPath), nullable(version), strings.Join(capabilities, ","), time.Now().UnixNano(), nullable(notes),
	)
	return err
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// nullTime converts a nullable nanosecond timestamp into a *time.Time,
// returning nil when the column was NULL.
func nullTime(ns sql.NullInt64) *time.Time {
	if !ns.Valid {
		return nil
	}
	t := time.Unix(0, ns.Int64)
	return &t
}

// paginationSQL builds the trailing " LIMIT ?[ OFFSET ?]" fragment and the
// matching positional args. SQLite treats LIMIT -1 as no row cap, which lets
// us express "offset only, unbounded" without conditional joining.
func paginationSQL(limit, offset int) (string, []any) {
	switch {
	case limit > 0 && offset > 0:
		return " LIMIT ? OFFSET ?", []any{limit, offset}
	case limit > 0:
		return " LIMIT ?", []any{limit}
	case offset > 0:
		return " LIMIT -1 OFFSET ?", []any{offset}
	default:
		return "", nil
	}
}

func nonEmpty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// ModeStat is an aggregated usage summary for one MissionProfile.
// LastUsedAt is the latest sessions.created_at where mode_name matched.
// TotalSessions counts every session ever run under the mode. SubtaskSeconds
// sums (completed_at - started_at) across every subtask of those sessions;
// subtasks missing either timestamp contribute zero. RecentSessions are the
// most recent session IDs (newest-first), capped by the caller-supplied
// limit when querying. SentinelAlerts24h counts sentinel_alert trajectory
// events for the mode's sessions in the last 24h.
type ModeStat struct {
	ModeName          string
	LastUsedAt        *time.Time
	TotalSessions     int
	SubtaskSeconds    float64
	RecentSessions    []Session
	SentinelAlerts24h int
}

// ModeStats returns aggregated stats for every distinct mode_name seen on
// sessions plus an "" entry for sessions that ran without a profile. Each
// stat carries up to recentLimit newest sessions for that mode.
func (s *Store) ModeStats(recentLimit int) (map[string]*ModeStat, error) {
	if recentLimit <= 0 {
		recentLimit = 5
	}
	out := map[string]*ModeStat{}

	rows, err := s.ReadDB().Query(
		`SELECT COALESCE(mode_name, '') AS mn,
		        COUNT(*) AS n,
		        MAX(created_at) AS last_used
		   FROM sessions
		  GROUP BY mn`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var mn string
		var n int
		var lastNs sql.NullInt64
		if err := rows.Scan(&mn, &n, &lastNs); err != nil {
			return nil, err
		}
		ms := &ModeStat{ModeName: mn, TotalSessions: n}
		if lastNs.Valid {
			t := time.Unix(0, lastNs.Int64)
			ms.LastUsedAt = &t
		}
		out[mn] = ms
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Subtask wall-clock seconds per mode. completed_at IS NOT NULL means
	// the subtask terminated; we ignore in-flight rows.
	stRows, err := s.ReadDB().Query(
		`SELECT COALESCE(s.mode_name, '') AS mn,
		        COALESCE(SUM(CAST(t.completed_at AS REAL) - CAST(t.started_at AS REAL)), 0) AS ns
		   FROM subtasks t
		   JOIN sessions s ON s.id = t.session_id
		  WHERE t.started_at IS NOT NULL AND t.completed_at IS NOT NULL
		  GROUP BY mn`,
	)
	if err != nil {
		return nil, err
	}
	defer stRows.Close()
	for stRows.Next() {
		var mn string
		var ns float64
		if err := stRows.Scan(&mn, &ns); err != nil {
			return nil, err
		}
		ms, ok := out[mn]
		if !ok {
			ms = &ModeStat{ModeName: mn}
			out[mn] = ms
		}
		ms.SubtaskSeconds = ns / 1e9
	}
	if err := stRows.Err(); err != nil {
		return nil, err
	}

	// Recent sessions per mode.
	for mn, ms := range out {
		recent, err := s.recentSessionsForMode(mn, recentLimit)
		if err != nil {
			return nil, err
		}
		ms.RecentSessions = recent
	}

	// Sentinel-alert counts last 24h per mode.
	since := time.Now().Add(-24 * time.Hour).UnixNano()
	alertRows, err := s.ReadDB().Query(
		`SELECT COALESCE(s.mode_name, '') AS mn, COUNT(*) AS n
		   FROM trajectory_events e
		   JOIN sessions s ON s.id = e.session_id
		  WHERE e.kind = 'sentinel_alert' AND e.ts >= ?
		  GROUP BY mn`, since,
	)
	if err != nil {
		return nil, err
	}
	defer alertRows.Close()
	for alertRows.Next() {
		var mn string
		var n int
		if err := alertRows.Scan(&mn, &n); err != nil {
			return nil, err
		}
		ms, ok := out[mn]
		if !ok {
			ms = &ModeStat{ModeName: mn}
			out[mn] = ms
		}
		ms.SentinelAlerts24h = n
	}
	return out, alertRows.Err()
}

// CountSessionsByMode returns the total number of sessions whose mode_name
// equals modeName. Empty modeName counts the "no profile attached" bucket
// (mode_name IS NULL OR mode_name = ”).
func (s *Store) CountSessionsByMode(modeName string) (int, error) {
	var n int
	var err error
	if modeName == "" {
		err = s.ReadDB().QueryRow(
			`SELECT COUNT(*) FROM sessions WHERE mode_name IS NULL OR mode_name = ''`,
		).Scan(&n)
	} else {
		err = s.ReadDB().QueryRow(
			`SELECT COUNT(*) FROM sessions WHERE mode_name = ?`, modeName,
		).Scan(&n)
	}
	if err != nil {
		return 0, err
	}
	return n, nil
}

// RecentSessionsByMode returns the newest sessions whose mode_name matches
// modeName (or the empty string for the no-profile bucket), capped at limit.
// Public wrapper around recentSessionsForMode for callers outside this
// package (e.g. the retrospective scheduler).
func (s *Store) RecentSessionsByMode(modeName string, limit int) ([]Session, error) {
	return s.recentSessionsForMode(modeName, limit)
}

// recentSessionsForMode returns the newest sessions whose mode_name
// matches modeName (or the empty string for the no-profile bucket).
func (s *Store) recentSessionsForMode(modeName string, limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 5
	}
	var rows *sql.Rows
	var err error
	if modeName == "" {
		rows, err = s.ReadDB().Query(
			`SELECT id, goal, worker, COALESCE(planner, ''), status, created_at, completed_at,
			        COALESCE(final_answer_ref, ''), COALESCE(workflow_path, ''), meta_json,
			        COALESCE(mode_name, '')
			   FROM sessions
			  WHERE mode_name IS NULL OR mode_name = ''
			  ORDER BY created_at DESC
			  LIMIT ?`, limit)
	} else {
		rows, err = s.ReadDB().Query(
			`SELECT id, goal, worker, COALESCE(planner, ''), status, created_at, completed_at,
			        COALESCE(final_answer_ref, ''), COALESCE(workflow_path, ''), meta_json,
			        COALESCE(mode_name, '')
			   FROM sessions
			  WHERE mode_name = ?
			  ORDER BY created_at DESC
			  LIMIT ?`, modeName, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var sess Session
		var createdNs int64
		var completedNs sql.NullInt64
		if err := rows.Scan(&sess.ID, &sess.Goal, &sess.Worker, &sess.Planner, &sess.Status,
			&createdNs, &completedNs, &sess.FinalAnswerRef, &sess.WorkflowPath, &sess.MetaJSON, &sess.ModeName); err != nil {
			return nil, err
		}
		sess.CreatedAt = time.Unix(0, createdNs)
		sess.CompletedAt = nullTime(completedNs)
		out = append(out, sess)
	}
	return out, rows.Err()
}

// SentinelAlertRow is one persisted sentinel_alert trajectory event,
// joined with the session it belongs to so dashboard renderers can
// present "rule, severity, mode, when" without extra round-trips.
type SentinelAlertRow struct {
	SessionID string
	ModeName  string
	Ts        time.Time
	Rule      string
	Severity  string
	Message   string
}

// ListSentinelAlertsSince returns persisted sentinel_alert events that fired
// at or after since, newest-first, capped by limit (<=0 means default 50).
func (s *Store) ListSentinelAlertsSince(since time.Time, limit int) ([]SentinelAlertRow, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.ReadDB().Query(
		`SELECT e.session_id, COALESCE(s.mode_name, ''), e.ts, e.payload_json
		   FROM trajectory_events e
		   JOIN sessions s ON s.id = e.session_id
		  WHERE e.kind = 'sentinel_alert' AND e.ts >= ?
		  ORDER BY e.ts DESC
		  LIMIT ?`, since.UnixNano(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SentinelAlertRow
	for rows.Next() {
		var row SentinelAlertRow
		var tsNs int64
		var payload string
		if err := rows.Scan(&row.SessionID, &row.ModeName, &tsNs, &payload); err != nil {
			return nil, err
		}
		row.Ts = time.Unix(0, tsNs)
		var parsed struct {
			Rule     string `json:"rule"`
			Severity string `json:"severity"`
			Message  string `json:"message"`
		}
		if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
			// Malformed payload: surface the raw bytes as the message so the
			// alert is still visible in dashboards instead of rendering as
			// an empty row.
			row.Message = payload
		} else {
			row.Rule = parsed.Rule
			row.Severity = parsed.Severity
			row.Message = parsed.Message
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// ResolveSessionID expands a session-id prefix to the full id. The CLI
// prints 8-char short ids everywhere (`uta sessions`, dash, the hello
// tour), so every command that accepts a session id must accept what
// those surfaces display. Resolution rules:
//
//   - "latest" / "last" resolve to the most recently created session
//   - exact match wins immediately (full UUIDs never get prefix-scanned)
//   - a unique prefix resolves to its full id
//   - an ambiguous prefix errors and lists the candidates
//   - no match errors with "session not found"
func (s *Store) ResolveSessionID(idOrPrefix string) (string, error) {
	idOrPrefix = strings.TrimSpace(idOrPrefix)
	if idOrPrefix == "" {
		return "", errors.New("session id is empty")
	}
	if idOrPrefix == "latest" || idOrPrefix == "last" {
		var id string
		err := s.ReadDB().QueryRow(`SELECT id FROM sessions ORDER BY created_at DESC LIMIT 1`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", errors.New("no sessions recorded yet")
		}
		if err != nil {
			return "", err
		}
		return id, nil
	}
	var exact string
	err := s.ReadDB().QueryRow(`SELECT id FROM sessions WHERE id = ?`, idOrPrefix).Scan(&exact)
	if err == nil {
		return exact, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	// ESCAPE so a prefix containing % or _ can't widen the scan.
	pattern := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(idOrPrefix) + "%"
	rows, err := s.ReadDB().Query(
		`SELECT id FROM sessions WHERE id LIKE ? ESCAPE '\' ORDER BY created_at DESC LIMIT 5`, pattern)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var matches []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		matches = append(matches, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("session not found: %s", idOrPrefix)
	case 1:
		return matches[0], nil
	default:
		short := make([]string, len(matches))
		for i, m := range matches {
			if len(m) > 8 {
				short[i] = m[:8]
			} else {
				short[i] = m
			}
		}
		return "", fmt.Errorf("session id prefix %q is ambiguous (matches %s…) — use more characters",
			idOrPrefix, strings.Join(short, "…, "))
	}
}

// CostBucket is one row of the cost rollup `uta perf --cost` renders.
// Mode/Provider/Day are the three rollup dimensions; counts are summed
// across every subtask that completed within the time window with a
// recorded meta_json usage stanza. Mode is empty for sessions that ran
// without a profile.
type CostBucket struct {
	Day       string // YYYY-MM-DD in UTC
	ModeName  string
	Provider  string
	Calls     int
	TokensIn  int64
	TokensOut int64
	USDCents  int64
}

// CostRollups returns per-(day, mode, provider) usage totals for every
// subtask that completed at or after cutoff. Reads tokens_in/tokens_out/
// usd_cents from subtasks.meta_json (set by the supervisor at completion
// time); subtasks without those fields contribute zero.
//
// Buckets are ordered: day DESC, mode ASC, provider ASC, so the most
// recent activity surfaces first.
func (s *Store) CostRollups(cutoff time.Time, modeFilter string) ([]CostBucket, error) {
	// json_extract reads from meta_json without a column shape change.
	// COALESCE+integer fallback handles sessions written before usage was
	// persisted (older subtasks have meta_json="{}").
	q := `
SELECT
  strftime('%Y-%m-%d', t.completed_at / 1000000000, 'unixepoch') AS day,
  COALESCE(s.mode_name, '') AS mode_name,
  t.worker AS provider,
  COUNT(*) AS calls,
  COALESCE(SUM(CAST(json_extract(t.meta_json, '$.tokens_in')  AS INTEGER)), 0) AS tokens_in,
  COALESCE(SUM(CAST(json_extract(t.meta_json, '$.tokens_out') AS INTEGER)), 0) AS tokens_out,
  COALESCE(SUM(CAST(json_extract(t.meta_json, '$.usd_cents')  AS INTEGER)), 0) AS usd_cents
FROM subtasks t
JOIN sessions s ON s.id = t.session_id
WHERE t.completed_at IS NOT NULL
  AND t.completed_at >= ?`
	args := []any{cutoff.UnixNano()}
	if modeFilter != "" {
		q += ` AND COALESCE(s.mode_name, '') = ?`
		args = append(args, modeFilter)
	}
	q += `
GROUP BY day, mode_name, provider
ORDER BY day DESC, mode_name ASC, provider ASC`
	rows, err := s.ReadDB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CostBucket
	for rows.Next() {
		var b CostBucket
		if err := rows.Scan(&b.Day, &b.ModeName, &b.Provider, &b.Calls, &b.TokensIn, &b.TokensOut, &b.USDCents); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SubtaskListBySession returns subtasks ordered by ord. limit<=0 means no
// row cap; offset<=0 means start at the first row.
func (s *Store) SubtaskListBySession(sessionID string, limit, offset int) ([]Subtask, error) {
	q := `SELECT id, session_id, ord, COALESCE(spec_id, ''), title, prompt_ref, worker, COALESCE(provider_session_id, ''), status, started_at, completed_at, COALESCE(result_text, ''), COALESCE(raw_output_ref, ''), COALESCE(error, ''), COALESCE(error_kind, ''), meta_json FROM subtasks WHERE session_id = ? ORDER BY ord ASC`
	args := []any{sessionID}
	pageSQL, pageArgs := paginationSQL(limit, offset)
	q += pageSQL
	args = append(args, pageArgs...)
	rows, err := s.ReadDB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Subtask
	for rows.Next() {
		var t Subtask
		var started, completed sql.NullInt64
		if err := rows.Scan(&t.ID, &t.SessionID, &t.Ord, &t.SpecID, &t.Title, &t.PromptRef, &t.Worker,
			&t.ProviderSessionID, &t.Status, &started, &completed,
			&t.ResultText, &t.RawOutputRef, &t.Error, &t.ErrorKind, &t.MetaJSON); err != nil {
			return nil, err
		}
		t.StartedAt = nullTime(started)
		t.CompletedAt = nullTime(completed)
		out = append(out, t)
	}
	return out, rows.Err()
}

// FileCheckpoint is one row of file_checkpoints: what a workspace file
// looked like right before a tool call changed it.
type FileCheckpoint struct {
	ID        int64
	SessionID string
	SubtaskID string
	Seq       int64
	Ts        time.Time
	Tool      string
	Path      string
	Workdir   string
	Existed   bool
	BeforeRef string
}

// InsertFileCheckpoint records a pre-change snapshot. seq is assigned
// server-side as max(seq)+1 within the session so concurrent workers
// never collide.
func (s *Store) InsertFileCheckpoint(cp FileCheckpoint) (int64, error) {
	existed := 0
	if cp.Existed {
		existed = 1
	}
	if cp.Ts.IsZero() {
		cp.Ts = time.Now()
	}
	res, err := s.DB.Exec(`INSERT INTO file_checkpoints (session_id, subtask_id, seq, ts, tool, path, workdir, existed, before_ref)
		VALUES (?, ?, COALESCE((SELECT MAX(seq) FROM file_checkpoints WHERE session_id = ?), 0) + 1, ?, ?, ?, ?, ?, ?)`,
		cp.SessionID, nullable(cp.SubtaskID), cp.SessionID, cp.Ts.UnixNano(), cp.Tool, cp.Path, cp.Workdir, existed, cp.BeforeRef)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListFileCheckpoints returns a session's checkpoints in the order they
// were taken.
func (s *Store) ListFileCheckpoints(sessionID string) ([]FileCheckpoint, error) {
	rows, err := s.ReadDB().Query(`SELECT id, session_id, COALESCE(subtask_id, ''), seq, ts, tool, path, workdir, existed, before_ref
		FROM file_checkpoints WHERE session_id = ? ORDER BY seq ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileCheckpoint
	for rows.Next() {
		var cp FileCheckpoint
		var ts int64
		var existed int
		if err := rows.Scan(&cp.ID, &cp.SessionID, &cp.SubtaskID, &cp.Seq, &ts, &cp.Tool, &cp.Path, &cp.Workdir, &existed, &cp.BeforeRef); err != nil {
			return nil, err
		}
		cp.Ts = time.Unix(0, ts)
		cp.Existed = existed == 1
		out = append(out, cp)
	}
	return out, rows.Err()
}

// LatestCheckpointSession returns the most recent session that recorded a
// file checkpoint, or "" when none has.
func (s *Store) LatestCheckpointSession() (string, error) {
	var id string
	err := s.ReadDB().QueryRow(`SELECT session_id FROM file_checkpoints ORDER BY ts DESC LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// sortableUTCLayout formats UTC timestamps as fixed-width RFC3339Nano strings
// so SQLite lexicographical ordering and comparisons (<=, >, ORDER BY) match
// chronological nanosecond order without precision loss.
const sortableUTCLayout = "2006-01-02T15:04:05.000000000Z"

func formatSortableUTC(t time.Time) string {
	return t.UTC().Format(sortableUTCLayout)
}

func parseStoreTime(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// SuspendedRun is one durable checkpoint row in suspended_runs for zero-process
// HITL suspension across DAG and Reflector runs.
type SuspendedRun struct {
	SessionID  string
	Kind       string // "dag" | "reflector"
	ActionID   string
	StateJSON  string
	DeadlineAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// SaveSuspendedRun upserts a suspended run checkpoint keyed by SessionID.
func (s *Store) SaveSuspendedRun(run SuspendedRun) error {
	if strings.TrimSpace(run.SessionID) == "" {
		return errors.New("store: suspended run session_id is required")
	}
	if run.Kind != "dag" && run.Kind != "reflector" {
		return fmt.Errorf("store: invalid suspended run kind %q (want dag or reflector)", run.Kind)
	}
	if strings.TrimSpace(run.ActionID) == "" {
		return errors.New("store: suspended run action_id is required")
	}
	now := time.Now().UTC()
	if run.CreatedAt.IsZero() {
		run.CreatedAt = now
	}
	if run.UpdatedAt.IsZero() {
		run.UpdatedAt = now
	}
	var deadline any
	if run.DeadlineAt != nil && !run.DeadlineAt.IsZero() {
		deadline = formatSortableUTC(*run.DeadlineAt)
	}
	_, err := s.DB.Exec(
		`INSERT INTO suspended_runs (session_id, kind, action_id, state_json, deadline_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET
		   kind        = excluded.kind,
		   action_id   = excluded.action_id,
		   state_json  = excluded.state_json,
		   deadline_at = excluded.deadline_at,
		   updated_at  = excluded.updated_at`,
		run.SessionID, run.Kind, run.ActionID, nonEmpty(run.StateJSON, "{}"),
		deadline, formatSortableUTC(run.CreatedAt), formatSortableUTC(run.UpdatedAt),
	)
	return err
}

func scanSuspendedRun(scan func(dest ...any) error) (SuspendedRun, error) {
	var (
		run        SuspendedRun
		deadline   sql.NullString
		createdStr string
		updatedStr string
	)
	if err := scan(&run.SessionID, &run.Kind, &run.ActionID, &run.StateJSON, &deadline, &createdStr, &updatedStr); err != nil {
		return SuspendedRun{}, err
	}
	if deadline.Valid && strings.TrimSpace(deadline.String) != "" {
		if t, err := parseStoreTime(deadline.String); err == nil {
			run.DeadlineAt = &t
		}
	}
	if t, err := parseStoreTime(createdStr); err == nil {
		run.CreatedAt = t
	}
	if t, err := parseStoreTime(updatedStr); err == nil {
		run.UpdatedAt = t
	}
	return run, nil
}

// GetSuspendedRun returns the suspended run checkpoint for sessionID, or sql.ErrNoRows.
func (s *Store) GetSuspendedRun(sessionID string) (SuspendedRun, error) {
	row := s.ReadDB().QueryRow(
		`SELECT session_id, kind, action_id, state_json, deadline_at, created_at, updated_at
		   FROM suspended_runs WHERE session_id = ?`, sessionID,
	)
	return scanSuspendedRun(row.Scan)
}

// GetSuspendedRunByAction returns the suspended run checkpoint waiting on actionID,
// or sql.ErrNoRows.
func (s *Store) GetSuspendedRunByAction(actionID string) (SuspendedRun, error) {
	row := s.ReadDB().QueryRow(
		`SELECT session_id, kind, action_id, state_json, deadline_at, created_at, updated_at
		   FROM suspended_runs WHERE action_id = ? ORDER BY updated_at DESC LIMIT 1`, actionID,
	)
	return scanSuspendedRun(row.Scan)
}

// ListSuspendedRuns lists suspended runs newest-first. Pass kind="" for all
// kinds, or "dag"/"reflector" to filter.
func (s *Store) ListSuspendedRuns(kind string, limit, offset int) ([]SuspendedRun, error) {
	q := `SELECT session_id, kind, action_id, state_json, deadline_at, created_at, updated_at FROM suspended_runs`
	var args []any
	if strings.TrimSpace(kind) != "" {
		q += ` WHERE kind = ?`
		args = append(args, kind)
	}
	q += ` ORDER BY updated_at DESC, session_id ASC`
	pageSQL, pageArgs := paginationSQL(limit, offset)
	q += pageSQL
	args = append(args, pageArgs...)

	rows, err := s.ReadDB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SuspendedRun
	for rows.Next() {
		run, err := scanSuspendedRun(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// DeleteSuspendedRun removes a suspended run checkpoint by sessionID (idempotent).
func (s *Store) DeleteSuspendedRun(sessionID string) error {
	_, err := s.DB.Exec(`DELETE FROM suspended_runs WHERE session_id = ?`, sessionID)
	return err
}

// NodeCacheEntry is one row in node_cache referencing a content-addressed
// subtask output blob.
type NodeCacheEntry struct {
	CacheKey     string
	OutputBlobID string
	Provider     string
	Model        string
	ExpiresAt    time.Time
	CreatedAt    time.Time
}

// PutNodeCache upserts a cached node result entry.
func (s *Store) PutNodeCache(entry NodeCacheEntry) error {
	if strings.TrimSpace(entry.CacheKey) == "" {
		return errors.New("store: node_cache cache_key is required")
	}
	if strings.TrimSpace(entry.OutputBlobID) == "" {
		return errors.New("store: node_cache output_blob_id is required")
	}
	if entry.ExpiresAt.IsZero() {
		return errors.New("store: node_cache expires_at is required")
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}
	_, err := s.DB.Exec(
		`INSERT INTO node_cache (cache_key, output_blob_id, provider, model, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(cache_key) DO UPDATE SET
		   output_blob_id = excluded.output_blob_id,
		   provider       = excluded.provider,
		   model          = excluded.model,
		   expires_at     = excluded.expires_at,
		   created_at     = excluded.created_at`,
		entry.CacheKey, entry.OutputBlobID, nullable(entry.Provider), nullable(entry.Model),
		formatSortableUTC(entry.ExpiresAt), formatSortableUTC(entry.CreatedAt),
	)
	return err
}

// GetNodeCache looks up an unexpired node_cache entry for cacheKey relative to
// now (defaults to time.Now().UTC() when zero). Returns (entry, true, nil) on
// hit, (zero, false, nil) on miss or expiry.
func (s *Store) GetNodeCache(cacheKey string, now time.Time) (NodeCacheEntry, bool, error) {
	if strings.TrimSpace(cacheKey) == "" {
		return NodeCacheEntry{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var (
		e          NodeCacheEntry
		expiresStr string
		createdStr string
	)
	err := s.ReadDB().QueryRow(
		`SELECT cache_key, output_blob_id, COALESCE(provider, ''), COALESCE(model, ''), expires_at, created_at
		   FROM node_cache WHERE cache_key = ?`, cacheKey,
	).Scan(&e.CacheKey, &e.OutputBlobID, &e.Provider, &e.Model, &expiresStr, &createdStr)
	if errors.Is(err, sql.ErrNoRows) {
		return NodeCacheEntry{}, false, nil
	}
	if err != nil {
		return NodeCacheEntry{}, false, err
	}
	exp, err := parseStoreTime(expiresStr)
	if err != nil {
		return NodeCacheEntry{}, false, nil
	}
	e.ExpiresAt = exp
	if cr, cerr := parseStoreTime(createdStr); cerr == nil {
		e.CreatedAt = cr
	}
	if !e.ExpiresAt.After(now.UTC()) {
		return NodeCacheEntry{}, false, nil
	}
	return e, true, nil
}

// PruneNodeCache deletes all node_cache entries expired at or before now
// (defaults to time.Now().UTC() when zero) and returns the number removed.
func (s *Store) PruneNodeCache(now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	res, err := s.DB.Exec(`DELETE FROM node_cache WHERE expires_at <= ?`, formatSortableUTC(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// A2ATaskRow is one persisted A2A task record in a2a_tasks.
type A2ATaskRow struct {
	TaskID      string
	ContextID   string
	State       string
	PayloadJSON string
	UpdatedAt   time.Time
}

// SaveA2ATask upserts an A2A task record keyed by TaskID.
func (s *Store) SaveA2ATask(task A2ATaskRow) error {
	if strings.TrimSpace(task.TaskID) == "" {
		return errors.New("store: a2a task_id is required")
	}
	if strings.TrimSpace(task.State) == "" {
		return errors.New("store: a2a state is required")
	}
	if task.UpdatedAt.IsZero() {
		task.UpdatedAt = time.Now().UTC()
	}
	_, err := s.DB.Exec(
		`INSERT INTO a2a_tasks (task_id, context_id, state, payload_json, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(task_id) DO UPDATE SET
		   context_id   = excluded.context_id,
		   state        = excluded.state,
		   payload_json = excluded.payload_json,
		   updated_at   = excluded.updated_at`,
		task.TaskID, task.ContextID, task.State, nonEmpty(task.PayloadJSON, "{}"), formatSortableUTC(task.UpdatedAt),
	)
	return err
}

// GetA2ATask returns one persisted A2A task by taskID, or sql.ErrNoRows.
func (s *Store) GetA2ATask(taskID string) (A2ATaskRow, error) {
	var (
		row        A2ATaskRow
		updatedStr string
	)
	err := s.ReadDB().QueryRow(
		`SELECT task_id, context_id, state, payload_json, updated_at FROM a2a_tasks WHERE task_id = ?`, taskID,
	).Scan(&row.TaskID, &row.ContextID, &row.State, &row.PayloadJSON, &updatedStr)
	if err != nil {
		return A2ATaskRow{}, err
	}
	if t, terr := parseStoreTime(updatedStr); terr == nil {
		row.UpdatedAt = t
	}
	return row, nil
}

// ListA2ATasks returns persisted A2A tasks newest-first, optionally filtered
// by contextID and/or state.
func (s *Store) ListA2ATasks(contextID, state string, limit, offset int) ([]A2ATaskRow, error) {
	q := `SELECT task_id, context_id, state, payload_json, updated_at FROM a2a_tasks`
	var (
		clauses []string
		args    []any
	)
	if strings.TrimSpace(contextID) != "" {
		clauses = append(clauses, `context_id = ?`)
		args = append(args, contextID)
	}
	if strings.TrimSpace(state) != "" {
		clauses = append(clauses, `state = ?`)
		args = append(args, state)
	}
	if len(clauses) > 0 {
		q += ` WHERE ` + strings.Join(clauses, ` AND `)
	}
	q += ` ORDER BY updated_at DESC, task_id ASC`
	pageSQL, pageArgs := paginationSQL(limit, offset)
	q += pageSQL
	args = append(args, pageArgs...)

	rows, err := s.ReadDB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []A2ATaskRow
	for rows.Next() {
		var (
			row        A2ATaskRow
			updatedStr string
		)
		if err := rows.Scan(&row.TaskID, &row.ContextID, &row.State, &row.PayloadJSON, &updatedStr); err != nil {
			return nil, err
		}
		if t, terr := parseStoreTime(updatedStr); terr == nil {
			row.UpdatedAt = t
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// DeleteA2ATask removes a persisted A2A task by taskID (idempotent).
func (s *Store) DeleteA2ATask(taskID string) error {
	_, err := s.DB.Exec(`DELETE FROM a2a_tasks WHERE task_id = ?`, taskID)
	return err
}
