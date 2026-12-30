package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/improve"
)

const maxAutomationQueueBytes = 8 << 20 // 8 MiB safety cap for queue.json

// QueueFile mirrors Track 3's <stateDir>/automations/queue.json schema.
type QueueFile struct {
	UpdatedAt string      `json:"updated_at"`
	Items     []QueueItem `json:"items"`
}

// QueueItem represents one automation review queue item from Track 3.
type QueueItem struct {
	ID           string  `json:"id"`
	Automation   string  `json:"automation"`
	Source       string  `json:"source"`
	SourceRef    string  `json:"source_ref,omitempty"`
	Title        string  `json:"title"`
	Goal         string  `json:"goal,omitempty"`
	Status       string  `json:"status"` // queued | running | review | merged | dismissed | failed
	WorktreeID   string  `json:"worktree_id,omitempty"`
	SessionID    string  `json:"session_id,omitempty"`
	VerifyPassed bool    `json:"verify_passed"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
	Error        string  `json:"error,omitempty"`
	CreatedAt    string  `json:"created_at"`
	UpdatedAt    string  `json:"updated_at"`
}

// BoardCard is a unified Kanban card aggregated across automation queue items,
// active/stored sessions, git worktrees, Best-of-N races, and backlog ideas.
type BoardCard struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`   // queue | session | worktree | race | idea
	Column       string    `json:"column"` // queued | in_progress | in_review | done
	Title        string    `json:"title"`
	Subtitle     string    `json:"subtitle,omitempty"`
	Status       string    `json:"status"`
	Source       string    `json:"source,omitempty"`
	SourceRef    string    `json:"source_ref,omitempty"`
	Automation   string    `json:"automation,omitempty"`
	SessionID    string    `json:"session_id,omitempty"`
	WorktreeID   string    `json:"worktree_id,omitempty"`
	RaceID       string    `json:"race_id,omitempty"`
	VerifyPassed *bool     `json:"verify_passed,omitempty"`
	CostUSD      float64   `json:"cost_usd,omitempty"`
	Error        string    `json:"error,omitempty"`
	Tags         []string  `json:"tags,omitempty"`
	Route        string    `json:"route,omitempty"`
	CreatedAt    time.Time `json:"created_at,omitzero"`
	UpdatedAt    time.Time `json:"updated_at,omitzero"`
}

func (s *Server) registerBoardRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/board", s.handleBoard)
	mux.HandleFunc("GET /api/automations/queue", s.handleAutomationsQueueList)
	mux.HandleFunc("POST /api/automations/queue/{id}/action", s.handleAutomationsQueueAction)
}

func (s *Server) automationQueuePath() string {
	if strings.TrimSpace(s.deps.StateDir) == "" {
		return ""
	}
	return filepath.Join(s.deps.StateDir, "automations", "queue.json")
}

func readAutomationQueueFile(queuePath string) (QueueFile, error) {
	empty := QueueFile{Items: []QueueItem{}}
	if strings.TrimSpace(queuePath) == "" {
		return empty, nil
	}
	f, err := os.Open(queuePath)
	if err != nil {
		if os.IsNotExist(err) {
			return empty, nil
		}
		return empty, err
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxAutomationQueueBytes+1))
	if err != nil {
		return empty, err
	}
	if len(raw) > maxAutomationQueueBytes {
		return empty, fmt.Errorf("automation queue file exceeds max size (%d bytes)", maxAutomationQueueBytes)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return empty, nil
	}
	var qf QueueFile
	if err := json.Unmarshal(raw, &qf); err != nil {
		return empty, err
	}
	if qf.Items == nil {
		qf.Items = []QueueItem{}
	}
	return qf, nil
}

func writeAutomationQueueFileAtomic(queuePath string, qf QueueFile) error {
	if strings.TrimSpace(queuePath) == "" {
		return errors.New("state directory is not configured")
	}
	if qf.Items == nil {
		qf.Items = []QueueItem{}
	}
	dir := filepath.Dir(queuePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(qf, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".queue-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, queuePath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func mapQueueStatusToColumn(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "queued", "pending":
		return "queued"
	case "running", "in_progress":
		return "in_progress"
	case "review", "in_review":
		return "in_review"
	case "merged", "dismissed", "failed", "done", "completed":
		return "done"
	default:
		return "queued"
	}
}

func mapSessionStatusToColumn(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending", "queued":
		return "queued"
	case "running", "in_progress", "dispatched":
		return "in_progress"
	case "awaiting_signature", "awaiting_plan_approval", "awaiting_breakpoint", "paused", "review", "in_review":
		return "in_review"
	case "completed", "done", "failed", "cancelled", "canceled":
		return "done"
	default:
		return "in_progress"
	}
}

func mapRaceStatusToColumn(rec RaceRecord) string {
	if strings.TrimSpace(rec.PickedID) != "" {
		return "done"
	}
	switch strings.ToLower(strings.TrimSpace(rec.Status)) {
	case "pending", "queued":
		return "queued"
	case "running", "in_progress":
		return "in_progress"
	case "picked", "failed", "cancelled", "canceled":
		return "done"
	default:
		// Completed unpicked races await human winner selection in review.
		return "in_review"
	}
}

func mapIdeaStatusToColumn(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "in_progress", "running", "active", "working":
		return "in_progress"
	case "review", "in_review":
		return "in_review"
	case "done", "completed", "closed", "implemented", "dismissed", "wontfix", "rejected", "archived":
		return "done"
	default:
		return "queued"
	}
}

func parseFlexibleTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func boardCardSortTime(c BoardCard) time.Time {
	if !c.UpdatedAt.IsZero() {
		return c.UpdatedAt
	}
	return c.CreatedAt
}

func (s *Server) handleAutomationsQueueList(w http.ResponseWriter, r *http.Request) {
	s.queueMu.Lock()
	qf, err := readAutomationQueueFile(s.automationQueuePath())
	s.queueMu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	statusFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	items := qf.Items
	if statusFilter != "" {
		filtered := make([]QueueItem, 0, len(items))
		for _, it := range items {
			if strings.ToLower(strings.TrimSpace(it.Status)) == statusFilter {
				filtered = append(filtered, it)
			}
		}
		items = filtered
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"updated_at": qf.UpdatedAt,
		"items":      items,
		"count":      len(items),
	})
}

func (s *Server) handleAutomationsQueueAction(w http.ResponseWriter, r *http.Request) {
	if !s.isSameOriginRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if !isSafeID(id) {
		writeJSONError(w, http.StatusBadRequest, "invalid queue item id")
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	var nextStatus string
	switch action {
	case "dismiss":
		nextStatus = "dismissed"
	case "requeue":
		nextStatus = "queued"
	case "mark_merged":
		nextStatus = "merged"
	default:
		writeJSONError(w, http.StatusBadRequest, "action must be one of: dismiss, requeue, mark_merged")
		return
	}

	qPath := s.automationQueuePath()
	if qPath == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "state directory is not configured")
		return
	}

	s.queueMu.Lock()
	qf, err := readAutomationQueueFile(qPath)
	if err != nil {
		s.queueMu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	idx := -1
	for i := range qf.Items {
		if qf.Items[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.queueMu.Unlock()
		writeJSONError(w, http.StatusNotFound, "queue item not found")
		return
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	qf.Items[idx].Status = nextStatus
	if action == "requeue" {
		qf.Items[idx].Error = ""
	}
	qf.Items[idx].UpdatedAt = nowStr
	qf.UpdatedAt = nowStr
	updated := qf.Items[idx]

	if err := writeAutomationQueueFileAtomic(qPath, qf); err != nil {
		s.queueMu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, "failed to save automation queue: "+err.Error())
		return
	}
	s.queueMu.Unlock()

	s.hub.Notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":         true,
		"action":     action,
		"item":       updated,
		"updated_at": qf.UpdatedAt,
	})
}

func (s *Server) handleBoard(w http.ResponseWriter, r *http.Request) {
	columns := map[string][]BoardCard{
		"queued":      {},
		"in_progress": {},
		"in_review":   {},
		"done":        {},
	}
	kindCounts := map[string]int{
		"queue":    0,
		"session":  0,
		"worktree": 0,
		"race":     0,
		"idea":     0,
	}

	addCard := func(c BoardCard) {
		if _, ok := columns[c.Column]; !ok {
			c.Column = "queued"
		}
		columns[c.Column] = append(columns[c.Column], c)
		kindCounts[c.Kind]++
	}

	// 1. Automation queue items.
	s.queueMu.Lock()
	qf, _ := readAutomationQueueFile(s.automationQueuePath())
	s.queueMu.Unlock()
	for _, it := range qf.Items {
		vp := it.VerifyPassed
		route := ""
		if it.SessionID != "" {
			route = "sessions/" + it.SessionID
		} else if it.WorktreeID != "" {
			route = "worktrees/" + it.WorktreeID
		}
		title := strings.TrimSpace(it.Title)
		if title == "" {
			title = firstNonEmptyStr(strings.TrimSpace(it.Goal), it.ID)
		}
		addCard(BoardCard{
			ID:           it.ID,
			Kind:         "queue",
			Column:       mapQueueStatusToColumn(it.Status),
			Title:        title,
			Subtitle:     strings.TrimSpace(it.Goal),
			Status:       firstNonEmptyStr(strings.TrimSpace(it.Status), "queued"),
			Source:       it.Source,
			SourceRef:    it.SourceRef,
			Automation:   it.Automation,
			SessionID:    it.SessionID,
			WorktreeID:   it.WorktreeID,
			VerifyPassed: &vp,
			CostUSD:      it.CostUSD,
			Error:        it.Error,
			Route:        route,
			CreatedAt:    parseFlexibleTime(it.CreatedAt),
			UpdatedAt:    parseFlexibleTime(it.UpdatedAt),
		})
	}

	// 2. Active runs + recent persisted sessions.
	seenSessions := map[string]bool{}
	for _, run := range s.activeRuns.List() {
		seenSessions[run.SessionID] = true
		st := firstNonEmptyStr(strings.TrimSpace(run.Status), "running")
		sub := run.Worker
		if run.Mode != "" {
			sub = strings.TrimSpace(sub + " · " + run.Mode)
		}
		addCard(BoardCard{
			ID:        run.SessionID,
			Kind:      "session",
			Column:    mapSessionStatusToColumn(st),
			Title:     firstNonEmptyStr(strings.TrimSpace(run.Goal), shortID(run.SessionID)),
			Subtitle:  sub,
			Status:    st,
			SessionID: run.SessionID,
			Route:     "sessions/" + run.SessionID,
			CreatedAt: run.StartedAt,
			UpdatedAt: run.StartedAt,
		})
	}
	if s.deps.Store != nil {
		if sessions, err := s.deps.Store.ListSessions(50, 0, ""); err == nil {
			for _, sess := range sessions {
				if seenSessions[sess.ID] {
					continue
				}
				seenSessions[sess.ID] = true
				upd := sess.CreatedAt
				if sess.CompletedAt != nil && !sess.CompletedAt.IsZero() {
					upd = *sess.CompletedAt
				}
				sub := sess.Worker
				if sess.ModeName != "" {
					sub = strings.TrimSpace(sub + " · " + sess.ModeName)
				}
				addCard(BoardCard{
					ID:        sess.ID,
					Kind:      "session",
					Column:    mapSessionStatusToColumn(sess.Status),
					Title:     firstNonEmptyStr(strings.TrimSpace(sess.Goal), shortID(sess.ID)),
					Subtitle:  sub,
					Status:    sess.Status,
					SessionID: sess.ID,
					Route:     "sessions/" + sess.ID,
					CreatedAt: sess.CreatedAt,
					UpdatedAt: upd,
				})
			}
		}
	}

	// 3. Linked git worktrees.
	if avail, wts := listGitWorktrees(r.Context(), s.workdir()); avail {
		for _, wt := range wts {
			if wt.IsMain {
				continue
			}
			col := "in_review"
			status := "clean"
			if wt.Dirty {
				col = "in_progress"
				status = "dirty"
			}
			sub := fmt.Sprintf("%s · %d files (+%d/-%d)", shortID(wt.Head), wt.FilesChanged, wt.Additions, wt.Deletions)
			addCard(BoardCard{
				ID:         wt.ID,
				Kind:       "worktree",
				Column:     col,
				Title:      firstNonEmptyStr(wt.Branch, wt.ID),
				Subtitle:   sub,
				Status:     status,
				WorktreeID: wt.ID,
				Route:      "worktrees/" + wt.ID,
			})
		}
	}

	// 4. Best-of-N races.
	if races, err := listRaceRecords(s.racesDir()); err == nil {
		for _, rc := range races {
			upd := rc.CreatedAt
			if rc.CompletedAt != nil && !rc.CompletedAt.IsZero() {
				upd = *rc.CompletedAt
			}
			status := firstNonEmptyStr(strings.TrimSpace(rc.Status), "completed")
			if rc.PickedID != "" {
				status = "picked"
			}
			sub := fmt.Sprintf("%d candidates", len(rc.Candidates))
			if rc.PickedID != "" {
				sub += " · winner " + rc.PickedID
			} else if rc.RecommendedID != "" {
				sub += " · rec " + rc.RecommendedID
			}
			addCard(BoardCard{
				ID:        rc.ID,
				Kind:      "race",
				Column:    mapRaceStatusToColumn(rc),
				Title:     firstNonEmptyStr(strings.TrimSpace(rc.Goal), rc.ID),
				Subtitle:  sub,
				Status:    status,
				RaceID:    rc.ID,
				Route:     "worktrees/races/" + rc.ID,
				CreatedAt: rc.CreatedAt,
				UpdatedAt: upd,
			})
		}
	}

	// 5. Backlog improvement ideas.
	if s.deps.Store != nil {
		if ideas, err := improve.NewBoard(s.deps.Store).List(improve.ListOptions{Limit: 100, Newest: true}); err == nil {
			for _, idea := range ideas {
				if idea == nil {
					continue
				}
				st := firstNonEmptyStr(strings.TrimSpace(idea.Status), "open")
				addCard(BoardCard{
					ID:        idea.ID,
					Kind:      "idea",
					Column:    mapIdeaStatusToColumn(st),
					Title:     firstNonEmptyStr(strings.TrimSpace(idea.Title), idea.ID),
					Subtitle:  strings.TrimSpace(idea.Summary),
					Status:    st,
					Tags:      idea.Tags,
					Route:     "modes",
					CreatedAt: idea.CreatedAt,
					UpdatedAt: idea.CreatedAt,
				})
			}
		}
	}

	for col := range columns {
		list := columns[col]
		sort.Slice(list, func(i, j int) bool {
			ti, tj := boardCardSortTime(list[i]), boardCardSortTime(list[j])
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
			if list[i].Kind != list[j].Kind {
				return list[i].Kind < list[j].Kind
			}
			return list[i].ID < list[j].ID
		})
		columns[col] = list
	}

	total := len(columns["queued"]) + len(columns["in_progress"]) + len(columns["in_review"]) + len(columns["done"])
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"updated_at": time.Now().UTC(),
		"columns":    columns,
		"counts": map[string]int{
			"queued":      len(columns["queued"]),
			"in_progress": len(columns["in_progress"]),
			"in_review":   len(columns["in_review"]),
			"done":        len(columns["done"]),
			"total":       total,
		},
		"kind_counts": kindCounts,
	})
}
