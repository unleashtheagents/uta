package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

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

func handleWebAGUIStream(serverCtx context.Context, w http.ResponseWriter, r *http.Request, app *App, hub *webNotifyHub) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	var filterSession string
	if rawSess := strings.TrimSpace(r.URL.Query().Get("session")); rawSess != "" {
		resolved, err := app.Store.ResolveSessionID(rawSess)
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
		_ = app.Store.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM trajectory_events`).Scan(&lastID)
	}

	wakeCh, ok := hub.trySubscribe()
	if !ok {
		writeJSONError(w, http.StatusTooManyRequests, "too many concurrent SSE clients")
		return
	}
	defer hub.unsubscribe(wakeCh)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	pollTicker := time.NewTicker(webSSEFallbackPollInterval)
	defer pollTicker.Stop()
	keepaliveTicker := time.NewTicker(15 * time.Second)
	defer keepaliveTicker.Stop()

	flush := func() bool {
		evs, newMax, err := queryEventsAfter(app.Store, lastID, filterSession, 100)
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
		case <-serverCtx.Done():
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
