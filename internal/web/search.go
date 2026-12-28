package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/redact"
)

const (
	defaultSearchLimit  = 20
	minSearchLimit      = 1
	maxSearchLimit      = 50
	maxSearchQueryBytes = 512
	searchSnippetRunes  = 240
)

func (s *Server) registerSearchRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/search", s.handleSearch)
}

// SearchSessionHit describes one matching session returned by GET /api/search.
type SearchSessionHit struct {
	ID        string `json:"id"`
	Goal      string `json:"goal"`
	Status    string `json:"status"`
	ModeName  string `json:"mode_name,omitempty"`
	Worker    string `json:"worker"`
	CreatedAt string `json:"created_at,omitempty"`
}

// SearchMemoryHit describes one matching active bi-temporal institutional fact.
type SearchMemoryHit struct {
	ID         int64    `json:"id"`
	Kind       string   `json:"kind,omitempty"`
	Body       string   `json:"body"`
	ModeName   string   `json:"mode_name,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	Confidence float64  `json:"confidence,omitempty"`
	CreatedAt  string   `json:"created_at,omitempty"`
}

// SearchEventHit describes one matching recent trajectory event or error.
type SearchEventHit struct {
	ID        int64  `json:"id"`
	SessionID string `json:"session_id"`
	Kind      string `json:"kind"`
	Summary   string `json:"summary"`
	Ts        string `json:"ts,omitempty"`
}

// SearchIdeaHit describes one matching improvement backlog idea.
type SearchIdeaHit struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Snippet  string   `json:"snippet,omitempty"`
	Status   string   `json:"status"`
	Severity string   `json:"severity,omitempty"`
	Mode     string   `json:"mode,omitempty"`
	Tags     []string `json:"tags,omitempty"`
}

// SearchWorktreeHit describes one matching git worktree.
type SearchWorktreeHit struct {
	ID     string `json:"id"`
	Branch string `json:"branch"`
	Path   string `json:"path"`
	IsMain bool   `json:"is_main,omitempty"`
	Dirty  bool   `json:"dirty"`
}

// SearchGroups groups unified search hits by category.
type SearchGroups struct {
	Sessions  []SearchSessionHit  `json:"sessions"`
	Memory    []SearchMemoryHit   `json:"memory"`
	Events    []SearchEventHit    `json:"events"`
	Ideas     []SearchIdeaHit     `json:"ideas"`
	Worktrees []SearchWorktreeHit `json:"worktrees"`
}

// SearchResponse is the JSON envelope returned by GET /api/search.
type SearchResponse struct {
	Query  string       `json:"query"`
	Groups SearchGroups `json:"groups"`
	Total  int          `json:"total"`
}

func parseSearchLimit(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultSearchLimit
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return defaultSearchLimit
	}
	if n < minSearchLimit {
		return minSearchLimit
	}
	if n > maxSearchLimit {
		return maxSearchLimit
	}
	return n
}

func escapeSQLiteLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func cleanSearchSnippet(s string, maxRunes int) string {
	clean, _ := redact.String(s)
	clean = strings.Join(strings.Fields(clean), " ")
	if maxRunes <= 0 {
		return clean
	}
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	return string(runes[:maxRunes-1]) + "…"
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := parseSearchLimit(r.URL.Query().Get("limit"))

	if len(q) > maxSearchQueryBytes {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("search query too long (max %d bytes)", maxSearchQueryBytes))
		return
	}

	groups := SearchGroups{
		Sessions:  []SearchSessionHit{},
		Memory:    []SearchMemoryHit{},
		Events:    []SearchEventHit{},
		Ideas:     []SearchIdeaHit{},
		Worktrees: []SearchWorktreeHit{},
	}
	if q == "" {
		writeJSONRedacted(w, http.StatusOK, SearchResponse{
			Query:  "",
			Groups: groups,
			Total:  0,
		})
		return
	}

	ctx := r.Context()
	loQ := strings.ToLower(q)
	escaped := escapeSQLiteLike(loQ)
	prefixPat := escaped + "%"
	containsPat := "%" + escaped + "%"

	if s.deps.Store != nil {
		if rdb := s.deps.Store.ReadDB(); rdb != nil {
			groups.Sessions = searchSessions(ctx, rdb, prefixPat, containsPat, limit)
			groups.Memory = searchMemoryFacts(ctx, rdb, containsPat, limit)
			groups.Events = searchTrajectoryEvents(ctx, rdb, containsPat, limit)
			groups.Ideas = searchIdeas(ctx, rdb, containsPat, limit)
		}
	}
	groups.Worktrees = searchWorktrees(ctx, s.workdir(), loQ, limit)

	total := len(groups.Sessions) + len(groups.Memory) + len(groups.Events) + len(groups.Ideas) + len(groups.Worktrees)
	cleanQuery, _ := redact.String(q)
	writeJSONRedacted(w, http.StatusOK, SearchResponse{
		Query:  cleanQuery,
		Groups: groups,
		Total:  total,
	})
}

func searchSessions(ctx context.Context, db *sql.DB, prefixPat, containsPat string, limit int) []SearchSessionHit {
	out := []SearchSessionHit{}
	rows, err := db.QueryContext(ctx,
		`SELECT id, goal, status, COALESCE(mode_name, ''), worker, created_at
		   FROM sessions
		  WHERE LOWER(id) LIKE ? ESCAPE '\'
		     OR LOWER(goal) LIKE ? ESCAPE '\'
		     OR LOWER(COALESCE(mode_name, '')) LIKE ? ESCAPE '\'
		     OR LOWER(worker) LIKE ? ESCAPE '\'
		     OR LOWER(status) LIKE ? ESCAPE '\'
		  ORDER BY created_at DESC
		  LIMIT ?`,
		prefixPat, containsPat, containsPat, containsPat, containsPat, limit,
	)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var hit SearchSessionHit
		var createdNs int64
		if err := rows.Scan(&hit.ID, &hit.Goal, &hit.Status, &hit.ModeName, &hit.Worker, &createdNs); err != nil {
			continue
		}
		hit.Goal = cleanSearchSnippet(hit.Goal, searchSnippetRunes)
		hit.ModeName = cleanSearchSnippet(hit.ModeName, 80)
		hit.Worker = cleanSearchSnippet(hit.Worker, 80)
		hit.Status = cleanSearchSnippet(hit.Status, 40)
		if createdNs > 0 {
			hit.CreatedAt = time.Unix(0, createdNs).UTC().Format(time.RFC3339)
		}
		out = append(out, hit)
	}
	return out
}

func searchMemoryFacts(ctx context.Context, db *sql.DB, containsPat string, limit int) []SearchMemoryHit {
	out := []SearchMemoryHit{}
	rows, err := db.QueryContext(ctx,
		`SELECT id, COALESCE(source_mode, ''), kind, body, tags, confidence, created_at
		   FROM institutional_facts
		  WHERE valid_until IS NULL
		    AND (
		      LOWER(body) LIKE ? ESCAPE '\'
		      OR LOWER(tags) LIKE ? ESCAPE '\'
		      OR LOWER(COALESCE(source_mode, '')) LIKE ? ESCAPE '\'
		      OR LOWER(kind) LIKE ? ESCAPE '\'
		    )
		  ORDER BY created_at DESC, id DESC
		  LIMIT ?`,
		containsPat, containsPat, containsPat, containsPat, limit,
	)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var hit SearchMemoryHit
		var tagsStr string
		var createdNs int64
		if err := rows.Scan(&hit.ID, &hit.ModeName, &hit.Kind, &hit.Body, &tagsStr, &hit.Confidence, &createdNs); err != nil {
			continue
		}
		hit.Body = cleanSearchSnippet(hit.Body, searchSnippetRunes)
		hit.ModeName = cleanSearchSnippet(hit.ModeName, 80)
		hit.Kind = cleanSearchSnippet(hit.Kind, 60)
		if fields := strings.Fields(tagsStr); len(fields) > 0 {
			hit.Tags = make([]string, 0, len(fields))
			for _, t := range fields {
				cleanTag, _ := redact.String(t)
				hit.Tags = append(hit.Tags, cleanTag)
			}
		}
		if createdNs > 0 {
			hit.CreatedAt = time.Unix(0, createdNs).UTC().Format(time.RFC3339)
		}
		out = append(out, hit)
	}
	return out
}

func searchTrajectoryEvents(ctx context.Context, db *sql.DB, containsPat string, limit int) []SearchEventHit {
	out := []SearchEventHit{}
	rows, err := db.QueryContext(ctx,
		`SELECT id, session_id, kind, ts, payload_json
		   FROM trajectory_events
		  WHERE kind IN (
		    'subtask_tool_call', 'subtask_tool_result', 'tool_call',
		    'tool_failed', 'subtask_failed', 'gate_failed',
		    'sentinel_alert', 'run_failed', 'capability_gate_denied', 'budget_exhausted'
		  )
		    AND (
		      LOWER(kind) LIKE ? ESCAPE '\'
		      OR LOWER(payload_json) LIKE ? ESCAPE '\'
		      OR LOWER(session_id) LIKE ? ESCAPE '\'
		    )
		  ORDER BY ts DESC, id DESC
		  LIMIT ?`,
		containsPat, containsPat, containsPat, limit,
	)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var hit SearchEventHit
		var tsNs int64
		var payloadJSON string
		if err := rows.Scan(&hit.ID, &hit.SessionID, &hit.Kind, &tsNs, &payloadJSON); err != nil {
			continue
		}
		hit.Summary = summarizeEventPayload(hit.Kind, payloadJSON)
		if tsNs > 0 {
			hit.Ts = time.Unix(0, tsNs).UTC().Format(time.RFC3339)
		}
		out = append(out, hit)
	}
	return out
}

func summarizeEventPayload(kind, payloadJSON string) string {
	trimmed := strings.TrimSpace(payloadJSON)
	if trimmed == "" || trimmed == "{}" {
		return cleanSearchSnippet(kind, searchSnippetRunes)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && len(obj) > 0 {
		strField := func(keys ...string) string {
			for _, k := range keys {
				if v, ok := obj[k]; ok && v != nil {
					if s, ok := v.(string); ok {
						if s = strings.TrimSpace(s); s != "" {
							return s
						}
					}
				}
			}
			return ""
		}

		rule := strField("rule")
		tool := strField("tool", "name")
		errMsg := strField("error", "err")
		msg := strField("message", "reason", "detail", "summary")
		cmd := strField("command", "cmd", "path", "args", "input", "output", "text")

		var parts []string
		switch {
		case rule != "" && msg != "":
			parts = append(parts, rule+": "+msg)
		case tool != "" && errMsg != "":
			parts = append(parts, tool+": "+errMsg)
		case tool != "" && cmd != "":
			parts = append(parts, tool+" "+cmd)
		case tool != "" && msg != "":
			parts = append(parts, tool+": "+msg)
		default:
			for _, candidate := range []string{errMsg, msg, rule, tool, cmd} {
				if candidate != "" {
					parts = append(parts, candidate)
					break
				}
			}
		}
		if len(parts) > 0 {
			return cleanSearchSnippet(strings.Join(parts, " — "), searchSnippetRunes)
		}
	}
	return cleanSearchSnippet(trimmed, searchSnippetRunes)
}

func searchIdeas(ctx context.Context, db *sql.DB, containsPat string, limit int) []SearchIdeaHit {
	out := []SearchIdeaHit{}
	rows, err := db.QueryContext(ctx,
		`SELECT id, title, body, status, severity, tags_json
		   FROM ideas
		  WHERE LOWER(title) LIKE ? ESCAPE '\'
		     OR LOWER(body) LIKE ? ESCAPE '\'
		     OR LOWER(tags_json) LIKE ? ESCAPE '\'
		     OR LOWER(COALESCE(summary, '')) LIKE ? ESCAPE '\'
		  ORDER BY created_at DESC
		  LIMIT ?`,
		containsPat, containsPat, containsPat, containsPat, limit,
	)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var hit SearchIdeaHit
		var body, tagsJSON string
		if err := rows.Scan(&hit.ID, &hit.Title, &body, &hit.Status, &hit.Severity, &tagsJSON); err != nil {
			continue
		}
		hit.Title = cleanSearchSnippet(hit.Title, searchSnippetRunes)
		if strings.TrimSpace(body) != "" {
			hit.Snippet = cleanSearchSnippet(body, searchSnippetRunes)
		}
		var tags []string
		if json.Unmarshal([]byte(tagsJSON), &tags) == nil && len(tags) > 0 {
			cleanTags := make([]string, 0, len(tags))
			for _, t := range tags {
				ct, _ := redact.String(t)
				cleanTags = append(cleanTags, ct)
				if hit.Mode == "" && strings.HasPrefix(strings.ToLower(ct), "mode:") {
					hit.Mode = strings.TrimSpace(ct[len("mode:"):])
				}
			}
			hit.Tags = cleanTags
		}
		out = append(out, hit)
	}
	return out
}

func searchWorktrees(ctx context.Context, workdir, loQ string, limit int) []SearchWorktreeHit {
	out := []SearchWorktreeHit{}
	avail, rows := listGitWorktrees(ctx, workdir)
	if !avail || len(rows) == 0 {
		return out
	}
	for _, wt := range rows {
		if len(out) >= limit {
			break
		}
		if strings.Contains(strings.ToLower(wt.Branch), loQ) ||
			strings.Contains(strings.ToLower(wt.Path), loQ) ||
			strings.HasPrefix(strings.ToLower(wt.ID), loQ) {
			cleanBranch, _ := redact.String(wt.Branch)
			cleanPath, _ := redact.String(wt.Path)
			out = append(out, SearchWorktreeHit{
				ID:     wt.ID,
				Branch: cleanBranch,
				Path:   cleanPath,
				IsMain: wt.IsMain,
				Dirty:  wt.Dirty,
			})
		}
	}
	return out
}
