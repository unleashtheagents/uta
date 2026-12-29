package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

const (
	// DefaultMaxSSEClients caps concurrent SSE subscribers across /api/events/stream
	// and /api/ag-ui/stream.
	DefaultMaxSSEClients = 64

	sseFallbackPollInterval = 2 * time.Second
)

// SteerNotification carries an operator live-steer broadcast to SSE clients.
type SteerNotification struct {
	SessionID      string
	Note           string
	PauseAfterWave bool
	Ts             time.Time
}

// SSEEvent carries a named real-time server event (such as `plan_pending`,
// `plan_resolved`, `breakpoint_hit`, or `breakpoint_resolved`) pushed to
// connected `/api/events/stream` subscribers.
type SSEEvent struct {
	Event     string
	SessionID string
	Payload   map[string]any
}

// NotifyHub fans out wakeups, live Director steer notifications, and named
// control-plane events to active SSE clients with a configurable concurrency cap.
type NotifyHub struct {
	mu         sync.Mutex
	maxClients int
	subs       map[chan struct{}]struct{}
	steerSubs  map[chan SteerNotification]struct{}
	eventSubs  map[chan SSEEvent]struct{}
}

// NewNotifyHub constructs a NotifyHub with DefaultMaxSSEClients.
func NewNotifyHub() *NotifyHub {
	return NewNotifyHubWithLimit(DefaultMaxSSEClients)
}

// NewNotifyHubWithLimit constructs a NotifyHub with a custom client cap.
func NewNotifyHubWithLimit(maxClients int) *NotifyHub {
	if maxClients <= 0 {
		maxClients = DefaultMaxSSEClients
	}
	return &NotifyHub{
		maxClients: maxClients,
		subs:       map[chan struct{}]struct{}{},
		steerSubs:  map[chan SteerNotification]struct{}{},
		eventSubs:  map[chan SSEEvent]struct{}{},
	}
}

// TrySubscribe registers a wake channel if below the concurrent client cap.
func (h *NotifyHub) TrySubscribe() (chan struct{}, bool) {
	if h == nil {
		return make(chan struct{}, 1), true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.maxClients > 0 && len(h.subs) >= h.maxClients {
		return nil, false
	}
	ch := make(chan struct{}, 1)
	h.subs[ch] = struct{}{}
	return ch, true
}

// Subscribe unconditionally registers a wake channel.
func (h *NotifyHub) Subscribe() chan struct{} {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

// Unsubscribe removes a wake channel.
func (h *NotifyHub) Unsubscribe(ch chan struct{}) {
	if h == nil {
		return
	}
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

// SubscribeSteer registers a channel receiving live Director steer broadcasts.
func (h *NotifyHub) SubscribeSteer() chan SteerNotification {
	ch := make(chan SteerNotification, 32)
	h.mu.Lock()
	h.steerSubs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

// UnsubscribeSteer removes a live steer subscription channel.
func (h *NotifyHub) UnsubscribeSteer(ch chan SteerNotification) {
	if h == nil {
		return
	}
	h.mu.Lock()
	delete(h.steerSubs, ch)
	h.mu.Unlock()
}

// SubscribeEvents registers a channel receiving named SSE events (e.g. plan_pending).
func (h *NotifyHub) SubscribeEvents() chan SSEEvent {
	ch := make(chan SSEEvent, 32)
	h.mu.Lock()
	if h.eventSubs == nil {
		h.eventSubs = map[chan SSEEvent]struct{}{}
	}
	h.eventSubs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

// UnsubscribeEvents removes a named SSE event subscription channel.
func (h *NotifyHub) UnsubscribeEvents(ch chan SSEEvent) {
	if h == nil {
		return
	}
	h.mu.Lock()
	delete(h.eventSubs, ch)
	h.mu.Unlock()
}

// BroadcastEvent emits a named SSE event (e.g., "plan_pending", "breakpoint_hit")
// to connected SSE clients and wakes regular delta subscribers.
func (h *NotifyHub) BroadcastEvent(eventName, sessionID string, payload map[string]any) {
	if h == nil || strings.TrimSpace(eventName) == "" {
		return
	}
	ev := SSEEvent{
		Event:     strings.TrimSpace(eventName),
		SessionID: strings.TrimSpace(sessionID),
		Payload:   payload,
	}
	h.mu.Lock()
	for ch := range h.eventSubs {
		select {
		case ch <- ev:
		default:
		}
	}
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	h.mu.Unlock()
}

// Notify wakes all active SSE subscribers without blocking.
func (h *NotifyHub) Notify() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// BroadcastSteer pushes a live Director steer event to steer subscribers and
// wakes regular SSE clients.
func (h *NotifyHub) BroadcastSteer(sessionID, note string, pauseAfterWave bool) {
	if h == nil {
		return
	}
	ev := SteerNotification{
		SessionID:      sessionID,
		Note:           note,
		PauseAfterWave: pauseAfterWave,
		Ts:             time.Now().UTC(),
	}
	h.mu.Lock()
	for ch := range h.steerSubs {
		select {
		case ch <- ev:
		default:
		}
	}
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	h.mu.Unlock()
}

func (s *Server) registerSSERoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/events/stream", s.handleEventsStream)
	mux.HandleFunc("GET /api/ag-ui/stream", s.handleAGUIStream)
}

func queryEventsAfter(st *store.Store, afterID int64, sessionID string, limit int) ([]store.EventRow, int64, error) {
	if limit <= 0 {
		limit = 100
	}
	q := `SELECT id, session_id, COALESCE(subtask_id, ''), seq, ts, kind, payload_json
	        FROM trajectory_events
	       WHERE id > ?`
	args := []any{afterID}
	if sessionID != "" {
		q += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	q += ` ORDER BY id ASC LIMIT ?`
	args = append(args, limit)

	rows, err := st.DB.Query(q, args...)
	if err != nil {
		return nil, afterID, err
	}
	defer rows.Close()

	var out []store.EventRow
	maxID := afterID
	for rows.Next() {
		var ev store.EventRow
		var tsNs int64
		var payload string
		if err := rows.Scan(&ev.ID, &ev.SessionID, &ev.SubtaskID, &ev.Seq, &tsNs, &ev.Kind, &payload); err != nil {
			return nil, maxID, err
		}
		ev.Ts = time.Unix(0, tsNs)
		ev.Payload = json.RawMessage(payload)
		if ev.ID > maxID {
			maxID = ev.ID
		}
		out = append(out, ev)
	}
	return out, maxID, rows.Err()
}

func (s *Server) handleEventsStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	var filterSession string
	if rawSess := strings.TrimSpace(r.URL.Query().Get("session")); rawSess != "" {
		resolved, err := s.deps.Store.ResolveSessionID(rawSess)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		filterSession = resolved
	}

	var lastID int64
	if afterStr := strings.TrimSpace(r.URL.Query().Get("after_id")); afterStr != "" {
		if n, err := strconv.ParseInt(afterStr, 10, 64); err == nil && n >= 0 {
			lastID = n
		}
	} else if hdrID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); hdrID != "" {
		if n, err := strconv.ParseInt(hdrID, 10, 64); err == nil && n >= 0 {
			lastID = n
		}
	} else {
		_ = s.deps.Store.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM trajectory_events`).Scan(&lastID)
	}

	wakeCh, ok := s.hub.TrySubscribe()
	if !ok {
		writeJSONError(w, http.StatusTooManyRequests, "too many concurrent SSE clients")
		return
	}
	defer s.hub.Unsubscribe(wakeCh)
	steerCh := s.hub.SubscribeSteer()
	defer s.hub.UnsubscribeSteer(steerCh)
	eventCh := s.hub.SubscribeEvents()
	defer s.hub.UnsubscribeEvents(eventCh)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rows, _ := buildSessionRowsCached(s.deps.Store, 20, s.ledgerCache)
	totalSessions := countTotalSessions(s.deps.Store)
	pending, _ := listPendingNonNil(s.deps.StateDir)
	lastHITLDigest := hitlPendingDigest(pending)

	snapJSON := strings.ReplaceAll(redactedJSONDump(map[string]any{
		"sessions":       rows,
		"sessions_count": len(rows),
		"sessions_total": totalSessions,
	}), "\n", "")
	hitlJSON := strings.ReplaceAll(redactedJSONDump(map[string]any{
		"pending_count": len(pending),
		"pending":       pending,
	}), "\n", "")
	_, _ = fmt.Fprintf(w, ": connected\nevent: snapshot\ndata: %s\n\nevent: hitl_updated\ndata: %s\n\n", snapJSON, hitlJSON)
	flusher.Flush()

	pollTicker := time.NewTicker(sseFallbackPollInterval)
	defer pollTicker.Stop()
	keepaliveTicker := time.NewTicker(15 * time.Second)
	defer keepaliveTicker.Stop()

	lastDigest := sessionDigest(rows)
	lastTotal := totalSessions

	flushDelta := func() bool {
		evs, newMax, err := queryEventsAfter(s.deps.Store, lastID, filterSession, 100)
		if err == nil && len(evs) > 0 {
			lastID = newMax
			for _, ev := range evs {
				line := strings.ReplaceAll(redactedJSONDump(map[string]any{
					"id":         ev.ID,
					"session_id": ev.SessionID,
					"subtask_id": ev.SubtaskID,
					"seq":        ev.Seq,
					"ts":         ev.Ts,
					"kind":       ev.Kind,
					"payload":    ev.Payload,
				}), "\n", "")
				if _, werr := fmt.Fprintf(w, "id: %d\nevent: trajectory\ndata: %s\n\n", ev.ID, line); werr != nil {
					return false
				}
			}
			flusher.Flush()
		}
		curRows, serr := buildSessionRowsCached(s.deps.Store, 20, s.ledgerCache)
		curTotal := countTotalSessions(s.deps.Store)
		if serr == nil {
			dig := sessionDigest(curRows)
			if dig != lastDigest || curTotal != lastTotal {
				lastDigest = dig
				lastTotal = curTotal
				upd := strings.ReplaceAll(redactedJSONDump(map[string]any{
					"sessions":       curRows,
					"sessions_count": len(curRows),
					"sessions_total": curTotal,
				}), "\n", "")
				if _, werr := fmt.Fprintf(w, "event: sessions_updated\ndata: %s\n\n", upd); werr != nil {
					return false
				}
				flusher.Flush()
			}
		}
		if curPending, perr := listPendingNonNil(s.deps.StateDir); perr == nil {
			hdig := hitlPendingDigest(curPending)
			if hdig != lastHITLDigest {
				lastHITLDigest = hdig
				hupd := strings.ReplaceAll(redactedJSONDump(map[string]any{
					"pending_count": len(curPending),
					"pending":       curPending,
				}), "\n", "")
				if _, werr := fmt.Fprintf(w, "event: hitl_updated\ndata: %s\n\n", hupd); werr != nil {
					return false
				}
				flusher.Flush()
			}
		}
		return true
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case sev := <-steerCh:
			if filterSession != "" && sev.SessionID != filterSession {
				continue
			}
			line := strings.ReplaceAll(redactedJSONDump(map[string]any{
				"session_id": sev.SessionID,
				"ts":         sev.Ts,
				"kind":       string(trajectory.SubtaskStdout),
				"payload": map[string]any{
					"type":             "operator_steer",
					"note":             sev.Note,
					"pause_after_wave": sev.PauseAfterWave,
				},
			}), "\n", "")
			if _, werr := fmt.Fprintf(w, "event: trajectory\ndata: %s\n\n", line); werr != nil {
				return
			}
			flusher.Flush()
		case cev := <-eventCh:
			if filterSession != "" && cev.SessionID != "" && cev.SessionID != filterSession {
				continue
			}
			line := strings.ReplaceAll(redactedJSONDump(cev.Payload), "\n", "")
			if _, werr := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", cev.Event, line); werr != nil {
				return
			}
			flusher.Flush()
		case <-wakeCh:
			if !flushDelta() {
				return
			}
		case <-pollTicker.C:
			if !flushDelta() {
				return
			}
		case <-keepaliveTicker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// ---------------------------------------------------------------------------
// AG-UI Compatible SSE Adapter

func mapTrajectoryToAGUI(ev store.EventRow) map[string]any {
	var payload map[string]any
	if len(ev.Payload) > 0 {
		_ = json.Unmarshal(ev.Payload, &payload)
	}
	strField := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := payload[k]; ok {
				if s, ok := v.(string); ok && s != "" {
					return s
				}
			}
		}
		return ""
	}

	env := map[string]any{
		"id":        ev.ID,
		"seq":       ev.Seq,
		"threadId":  ev.SessionID,
		"runId":     ev.SessionID,
		"timestamp": ev.Ts.UnixMilli(),
		"kind":      ev.Kind,
	}
	if ev.SubtaskID != "" {
		env["subtaskId"] = ev.SubtaskID
	}

	switch trajectory.Kind(ev.Kind) {
	case trajectory.GoalReceived:
		env["type"] = "RUN_STARTED"
		if g := strField("goal"); g != "" {
			env["goal"] = g
		}
		if w := strField("worker"); w != "" {
			env["worker"] = w
		}
	case trajectory.SubtaskToolCall, trajectory.ToolStarted:
		env["type"] = "TOOL_CALL_START"
		env["toolCallId"] = firstNonEmptyStr(strField("tool_call_id", "call_id", "id"), fmt.Sprintf("call-%d", ev.ID))
		env["toolCallName"] = firstNonEmptyStr(strField("tool", "name", "tool_name"), "tool")
		if ev.SubtaskID != "" {
			env["parentMessageId"] = ev.SubtaskID
		}
	case trajectory.SubtaskToolResult, trajectory.ToolCompleted, trajectory.ToolFailed:
		env["type"] = "TOOL_CALL_END"
		env["toolCallId"] = firstNonEmptyStr(strField("tool_call_id", "call_id", "id"), fmt.Sprintf("call-%d", ev.ID))
		if name := strField("tool", "name", "tool_name"); name != "" {
			env["toolCallName"] = name
		}
		if errMsg := strField("error", "err"); errMsg != "" {
			env["error"] = errMsg
		}
	case trajectory.SubtaskAssistantText, trajectory.SubtaskStdout, trajectory.SynthesisCompleted, trajectory.MissionEmit:
		env["type"] = "TEXT_MESSAGE_CONTENT"
		env["messageId"] = firstNonEmptyStr(ev.SubtaskID, fmt.Sprintf("msg-%s-%d", ev.SessionID, ev.Seq))
		env["delta"] = strField("text", "delta", "chunk", "content", "output", "final_answer", "value")
	case trajectory.RunCompleted:
		env["type"] = "RUN_FINISHED"
		if ans := strField("final_answer", "summary", "status"); ans != "" {
			env["result"] = ans
		}
	case trajectory.RunFailed, trajectory.RunCancelled, trajectory.MissionHalted:
		env["type"] = "RUN_ERROR"
		env["message"] = firstNonEmptyStr(strField("error", "reason", "message"), ev.Kind)
		env["code"] = ev.Kind
	default:
		env["type"] = "STATE_DELTA"
		env["delta"] = []map[string]any{{
			"op":   "add",
			"path": "/events/-",
			"value": map[string]any{
				"kind":       ev.Kind,
				"subtask_id": ev.SubtaskID,
				"seq":        ev.Seq,
				"payload":    ev.Payload,
			},
		}}
	}
	return env
}

func (s *Server) handleAGUIStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	var filterSession string
	if rawSess := strings.TrimSpace(r.URL.Query().Get("session")); rawSess != "" {
		resolved, err := s.deps.Store.ResolveSessionID(rawSess)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		filterSession = resolved
	}

	var lastID int64
	if afterStr := strings.TrimSpace(r.URL.Query().Get("after_id")); afterStr != "" {
		if n, err := strconv.ParseInt(afterStr, 10, 64); err == nil && n >= 0 {
			lastID = n
		}
	} else if hdrID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); hdrID != "" {
		if n, err := strconv.ParseInt(hdrID, 10, 64); err == nil && n >= 0 {
			lastID = n
		}
	} else {
		_ = s.deps.Store.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM trajectory_events`).Scan(&lastID)
	}

	wakeCh, ok := s.hub.TrySubscribe()
	if !ok {
		writeJSONError(w, http.StatusTooManyRequests, "too many concurrent SSE clients")
		return
	}
	defer s.hub.Unsubscribe(wakeCh)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	pollTicker := time.NewTicker(sseFallbackPollInterval)
	defer pollTicker.Stop()
	keepaliveTicker := time.NewTicker(15 * time.Second)
	defer keepaliveTicker.Stop()

	flush := func() bool {
		evs, newMax, err := queryEventsAfter(s.deps.Store, lastID, filterSession, 100)
		if err != nil || len(evs) == 0 {
			return true
		}
		lastID = newMax
		for _, ev := range evs {
			line := strings.ReplaceAll(redactedJSONDump(mapTrajectoryToAGUI(ev)), "\n", "")
			if _, werr := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", ev.ID, line); werr != nil {
				return false
			}
		}
		flusher.Flush()
		return true
	}

	// Flush immediately so callers passing after_id=0 receive backlog right away.
	if !flush() {
		return
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case <-wakeCh:
			if !flush() {
				return
			}
		case <-pollTicker.C:
			if !flush() {
				return
			}
		case <-keepaliveTicker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
