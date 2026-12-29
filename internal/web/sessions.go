package web

import (
	"bytes"
	"container/list"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// DefaultMaxLedgerCacheEntries bounds the LRU ledger verification cache.
const DefaultMaxLedgerCacheEntries = 512

func (s *Server) registerSessionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/sessions", s.handleSessions)
	mux.HandleFunc("GET /api/sessions/waterfall", s.handleWaterfall)
	mux.HandleFunc("GET /api/sessions/graph", s.handleSessionGraph)
	mux.HandleFunc("GET /api/sessions/{id}/checkpoints", s.handleSessionCheckpoints)
	mux.HandleFunc("POST /api/sessions/fork", s.handleFork)
	mux.HandleFunc("POST /api/sessions/steer", s.handleSessionSteer)
	mux.HandleFunc("GET /api/ledger/verify", s.handleLedgerVerify)
}

// verifyStoredSession verifies the hash-chained trajectory ledger for a
// stored session.
func verifyStoredSession(st *store.Store, id, expect string) (ledger.Report, error) {
	led, err := st.LedgerSession(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ledger.Report{}, fmt.Errorf("session not found: %s", id)
		}
		return ledger.Report{}, err
	}
	rows, err := st.LedgerEvents(id)
	if err != nil {
		return ledger.Report{}, err
	}
	events := make([]ledger.Event, 0, len(rows))
	for _, r := range rows {
		events = append(events, ledger.Event{
			EventData: ledger.EventData{
				SessionID: r.SessionID,
				SubtaskID: r.SubtaskID,
				Pos:       r.Pos,
				Seq:       r.Seq,
				TsNano:    r.Ts.UnixNano(),
				Kind:      r.Kind,
				Payload:   r.Payload,
			},
			PrevHash: r.PrevHash,
			Hash:     r.Hash,
		})
	}
	seal := led.Seal()
	rep := ledger.Verify(
		ledger.Session{Seal: seal, Head: led.Head, Count: led.Count},
		events,
		ledger.Options{ContentUnknown: led.Origin == "import-redacted", ExpectHead: expect},
	)
	return rep, nil
}

// ---------------------------------------------------------------------------
// LRU Ledger Verification Cache

type ledgerCacheEntry struct {
	sessionID  string
	eventCount int
	lastID     int64
	report     ledger.Report
}

// LedgerCache caches ledger verification reports keyed by
// (session_id, event_count, last_id) with an LRU cap so SSE polls do not
// re-hash unchanged sessions or grow memory unboundedly. Direct operator
// endpoints (/api/sessions, /api/ledger/verify) verify fresh and call
// Invalidate so in-place payload edits are caught immediately.
type LedgerCache struct {
	mu         sync.Mutex
	maxEntries int
	entries    map[string]*list.Element
	lru        *list.List
	hits       atomic.Int64
	misses     atomic.Int64
}

// NewLedgerCache constructs a LedgerCache with DefaultMaxLedgerCacheEntries.
func NewLedgerCache() *LedgerCache {
	return NewLedgerCacheWithLimit(DefaultMaxLedgerCacheEntries)
}

// NewLedgerCacheWithLimit constructs a LedgerCache with a custom capacity.
func NewLedgerCacheWithLimit(maxEntries int) *LedgerCache {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxLedgerCacheEntries
	}
	return &LedgerCache{
		maxEntries: maxEntries,
		entries:    map[string]*list.Element{},
		lru:        list.New(),
	}
}

// Invalidate evicts any cached report for sessionID.
func (c *LedgerCache) Invalidate(sessionID string) {
	if c == nil || sessionID == "" {
		return
	}
	c.mu.Lock()
	if el, ok := c.entries[sessionID]; ok {
		c.lru.Remove(el)
		delete(c.entries, sessionID)
	}
	c.mu.Unlock()
}

// Size reports the current number of cached entries.
func (c *LedgerCache) Size() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()
	return n
}

// Hits returns the cumulative cache hit count.
func (c *LedgerCache) Hits() int64 { return c.hits.Load() }

// Misses returns the cumulative cache miss count.
func (c *LedgerCache) Misses() int64 { return c.misses.Load() }

// Verify returns a cached ledger.Report if (eventCount, lastID) is unchanged,
// otherwise verifies fresh and stores the result in the LRU cache.
func (c *LedgerCache) Verify(st *store.Store, sessionID string) (ledger.Report, error) {
	if c == nil {
		return verifyStoredSession(st, sessionID, "")
	}
	var evCount int
	var lastID int64
	if err := st.DB.QueryRow(
		`SELECT COUNT(*), COALESCE(MAX(id), 0) FROM trajectory_events WHERE session_id = ?`,
		sessionID,
	).Scan(&evCount, &lastID); err != nil {
		return verifyStoredSession(st, sessionID, "")
	}

	c.mu.Lock()
	if el, ok := c.entries[sessionID]; ok {
		ent := el.Value.(ledgerCacheEntry)
		if ent.eventCount == evCount && ent.lastID == lastID {
			c.lru.MoveToFront(el)
			rep := ent.report
			c.mu.Unlock()
			c.hits.Add(1)
			return rep, nil
		}
	}
	c.mu.Unlock()

	c.misses.Add(1)
	rep, err := verifyStoredSession(st, sessionID, "")
	if err != nil {
		return rep, err
	}
	entry := ledgerCacheEntry{
		sessionID:  sessionID,
		eventCount: evCount,
		lastID:     lastID,
		report:     rep,
	}
	c.mu.Lock()
	if el, ok := c.entries[sessionID]; ok {
		el.Value = entry
		c.lru.MoveToFront(el)
	} else {
		el := c.lru.PushFront(entry)
		c.entries[sessionID] = el
		for c.maxEntries > 0 && len(c.entries) > c.maxEntries {
			oldest := c.lru.Back()
			if oldest == nil {
				break
			}
			c.lru.Remove(oldest)
			delete(c.entries, oldest.Value.(ledgerCacheEntry).sessionID)
		}
	}
	c.mu.Unlock()
	return rep, nil
}

// ---------------------------------------------------------------------------
// Sessions list & ledger verification

// SessionRow is one session summary returned by GET /api/sessions and SSE snapshots.
type SessionRow struct {
	ID             string     `json:"id"`
	Goal           string     `json:"goal"`
	Worker         string     `json:"worker"`
	Planner        string     `json:"planner,omitempty"`
	Status         string     `json:"status"`
	CreatedAt      time.Time  `json:"created_at"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
	ModeName       string     `json:"mode_name,omitempty"`
	Principal      string     `json:"principal,omitempty"`
	Surface        string     `json:"surface,omitempty"`
	LedgerStatus   string     `json:"ledger_status"`
	LedgerHead     string     `json:"ledger_head,omitempty"`
	LedgerEvents   int        `json:"ledger_events"`
	LedgerProblems int        `json:"ledger_problems,omitempty"`
}

func buildSessionRows(st *store.Store, limit int) ([]SessionRow, error) {
	return buildSessionRowsCached(st, limit, nil)
}

func buildSessionRowsCached(st *store.Store, limit int, cache *LedgerCache) ([]SessionRow, error) {
	sessions, err := st.ListSessions(limit, 0, "")
	if err != nil {
		return nil, err
	}
	rows := make([]SessionRow, 0, len(sessions))
	for _, s := range sessions {
		row := SessionRow{
			ID:           s.ID,
			Goal:         s.Goal,
			Worker:       s.Worker,
			Planner:      s.Planner,
			Status:       s.Status,
			CreatedAt:    s.CreatedAt,
			CompletedAt:  s.CompletedAt,
			ModeName:     s.ModeName,
			LedgerStatus: string(ledger.StatusUnchained),
		}
		if led, lerr := st.LedgerSession(s.ID); lerr == nil {
			row.Principal = led.PrincipalID
			row.Surface = led.Surface
			row.LedgerHead = led.Head
		}
		var (
			rep  ledger.Report
			verr error
		)
		if cache != nil {
			rep, verr = cache.Verify(st, s.ID)
		} else {
			rep, verr = verifyStoredSession(st, s.ID, "")
		}
		if verr == nil {
			row.LedgerStatus = string(rep.Status)
			row.LedgerHead = rep.Head
			row.LedgerEvents = rep.Events
			row.LedgerProblems = len(rep.Problems)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func countTotalSessions(st *store.Store) int {
	if st == nil || st.DB == nil {
		return 0
	}
	var total int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&total); err != nil {
		return 0
	}
	return total
}

func sessionDigest(rows []SessionRow) string {
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%s:%s:%s:%d;", r.ID, r.Status, r.LedgerStatus, r.LedgerEvents)
	}
	return b.String()
}

func (s *Server) handleSessions(w http.ResponseWriter, _ *http.Request) {
	rows, err := buildSessionRows(s.deps.Store, 50)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONRedacted(w, http.StatusOK, rows)
}

func (s *Server) handleLedgerVerify(w http.ResponseWriter, r *http.Request) {
	sessionParam := strings.TrimSpace(r.URL.Query().Get("session"))
	if sessionParam == "" {
		writeJSONError(w, http.StatusBadRequest, "missing session query parameter")
		return
	}
	resolvedID, err := s.deps.Store.ResolveSessionID(sessionParam)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	expect := strings.TrimSpace(r.URL.Query().Get("expect"))
	rep, err := verifyStoredSession(s.deps.Store, resolvedID, expect)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.ledgerCache.Invalidate(resolvedID)
	writeJSONRedacted(w, http.StatusOK, rep)
}

// ---------------------------------------------------------------------------
// Session Waterfall Inspector

// WaterfallEvent is one trajectory event inside a waterfall timeline.
type WaterfallEvent struct {
	ID        int64           `json:"id"`
	Seq       int64           `json:"seq"`
	SubtaskID string          `json:"subtask_id,omitempty"`
	Kind      string          `json:"kind"`
	Ts        time.Time       `json:"ts"`
	OffsetMS  int64           `json:"offset_ms"`
	Payload   json.RawMessage `json:"payload"`
}

// WaterfallSpan represents one subtask span in GET /api/sessions/waterfall.
type WaterfallSpan struct {
	ID         string           `json:"id"`
	SpecID     string           `json:"spec_id,omitempty"`
	Ord        int              `json:"ord"`
	Title      string           `json:"title"`
	Worker     string           `json:"worker"`
	Status     string           `json:"status"`
	OffsetMS   int64            `json:"offset_ms"`
	DurationMS int64            `json:"duration_ms"`
	OffsetPct  float64          `json:"offset_pct"`
	WidthPct   float64          `json:"width_pct"`
	TokensIn   int64            `json:"tokens_in,omitempty"`
	TokensOut  int64            `json:"tokens_out,omitempty"`
	USDCents   int64            `json:"usd_cents,omitempty"`
	Error      string           `json:"error,omitempty"`
	ResultText string           `json:"result_text,omitempty"`
	Prompt     string           `json:"prompt,omitempty"`
	Events     []WaterfallEvent `json:"events"`
}

const maxWaterfallPromptBytes = 16 * 1024

func buildSessionWaterfall(st *store.Store, blobs *store.Blobs, sessionID string) (map[string]any, error) {
	sess, err := st.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	subs, err := st.SubtaskListBySession(sessionID, 0, 0)
	if err != nil {
		return nil, err
	}
	events, err := st.ListEvents(sessionID, 0, 0)
	if err != nil {
		return nil, err
	}

	start := sess.CreatedAt
	if len(events) > 0 && events[0].Ts.Before(start) {
		start = events[0].Ts
	}
	end := start
	if sess.CompletedAt != nil && sess.CompletedAt.After(end) {
		end = *sess.CompletedAt
	}
	for _, sub := range subs {
		if sub.StartedAt != nil && sub.StartedAt.Before(start) {
			start = *sub.StartedAt
		}
		if sub.CompletedAt != nil && sub.CompletedAt.After(end) {
			end = *sub.CompletedAt
		}
	}
	for _, ev := range events {
		if ev.Ts.After(end) {
			end = ev.Ts
		}
	}
	totalMS := end.Sub(start).Milliseconds()
	if totalMS <= 0 {
		totalMS = 1
	}

	subEvents := map[string][]WaterfallEvent{}
	sessionEvents := []WaterfallEvent{}
	allEvents := make([]WaterfallEvent, 0, len(events))
	for _, ev := range events {
		off := ev.Ts.Sub(start).Milliseconds()
		if off < 0 {
			off = 0
		}
		we := WaterfallEvent{
			ID:        ev.ID,
			Seq:       ev.Seq,
			SubtaskID: ev.SubtaskID,
			Kind:      ev.Kind,
			Ts:        ev.Ts,
			OffsetMS:  off,
			Payload:   ev.Payload,
		}
		allEvents = append(allEvents, we)
		if ev.SubtaskID != "" {
			subEvents[ev.SubtaskID] = append(subEvents[ev.SubtaskID], we)
		} else {
			sessionEvents = append(sessionEvents, we)
		}
	}

	spans := make([]WaterfallSpan, 0, len(subs))
	for _, sub := range subs {
		spanStart := start
		if sub.StartedAt != nil {
			spanStart = *sub.StartedAt
		} else if evs := subEvents[sub.ID]; len(evs) > 0 {
			spanStart = evs[0].Ts
		}
		spanEnd := spanStart
		if sub.CompletedAt != nil {
			spanEnd = *sub.CompletedAt
		} else if evs := subEvents[sub.ID]; len(evs) > 0 {
			spanEnd = evs[len(evs)-1].Ts
		} else if sub.Status == "running" {
			spanEnd = end
		}
		offMS := spanStart.Sub(start).Milliseconds()
		if offMS < 0 {
			offMS = 0
		}
		durMS := spanEnd.Sub(spanStart).Milliseconds()
		if durMS < 0 {
			durMS = 0
		}
		offPct := float64(offMS) * 100.0 / float64(totalMS)
		if offPct > 98 {
			offPct = 98
		}
		widthPct := float64(durMS) * 100.0 / float64(totalMS)
		if widthPct < 2 {
			widthPct = 2
		}
		if offPct+widthPct > 100 {
			widthPct = 100 - offPct
		}

		var usage struct {
			TokensIn  int64 `json:"tokens_in"`
			TokensOut int64 `json:"tokens_out"`
			USDCents  int64 `json:"usd_cents"`
		}
		if sub.MetaJSON != "" {
			_ = json.Unmarshal([]byte(sub.MetaJSON), &usage)
		}
		evs := subEvents[sub.ID]
		if evs == nil {
			evs = []WaterfallEvent{}
		}
		var promptText string
		if blobs != nil && strings.TrimSpace(sub.PromptRef) != "" {
			var pbuf bytes.Buffer
			if perr := blobs.Get(sub.PromptRef, &pbuf); perr == nil && pbuf.Len() > 0 {
				promptText = pbuf.String()
				if len(promptText) > maxWaterfallPromptBytes {
					promptText = promptText[:maxWaterfallPromptBytes]
				}
			}
		}
		spans = append(spans, WaterfallSpan{
			ID:         sub.ID,
			SpecID:     sub.SpecID,
			Ord:        sub.Ord,
			Title:      sub.Title,
			Worker:     sub.Worker,
			Status:     sub.Status,
			OffsetMS:   offMS,
			DurationMS: durMS,
			OffsetPct:  offPct,
			WidthPct:   widthPct,
			TokensIn:   usage.TokensIn,
			TokensOut:  usage.TokensOut,
			USDCents:   usage.USDCents,
			Error:      sub.Error,
			ResultText: sub.ResultText,
			Prompt:     promptText,
			Events:     evs,
		})
	}

	var principalID, principalSource, surface string
	if led, lerr := st.LedgerSession(sessionID); lerr == nil {
		principalID = led.PrincipalID
		principalSource = led.PrincipalSource
		surface = led.Surface
	}
	rep, _ := verifyStoredSession(st, sessionID, "")

	return map[string]any{
		"session": map[string]any{
			"id":               sess.ID,
			"goal":             sess.Goal,
			"worker":           sess.Worker,
			"planner":          sess.Planner,
			"status":           sess.Status,
			"mode_name":        sess.ModeName,
			"created_at":       sess.CreatedAt,
			"completed_at":     sess.CompletedAt,
			"duration_ms":      totalMS,
			"principal":        principalID,
			"principal_source": principalSource,
			"surface":          surface,
		},
		"ledger":         rep,
		"spans":          spans,
		"session_events": sessionEvents,
		"events":         allEvents,
	}, nil
}

func (s *Server) handleWaterfall(w http.ResponseWriter, r *http.Request) {
	sessionParam := strings.TrimSpace(r.URL.Query().Get("session"))
	if sessionParam == "" {
		writeJSONError(w, http.StatusBadRequest, "missing session query parameter")
		return
	}
	resolvedID, err := s.deps.Store.ResolveSessionID(sessionParam)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	wf, err := buildSessionWaterfall(s.deps.Store, s.deps.Blobs, resolvedID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONRedacted(w, http.StatusOK, wf)
}

// ---------------------------------------------------------------------------
// Session DAG Graph & File Checkpoints

// GraphNode represents a subtask node in GET /api/sessions/graph.
type GraphNode struct {
	ID         string   `json:"id"`
	SpecID     string   `json:"spec_id,omitempty"`
	Ord        int      `json:"ord"`
	Title      string   `json:"title"`
	Worker     string   `json:"worker"`
	Status     string   `json:"status"`
	DurationMS int64    `json:"duration_ms"`
	TokensIn   int64    `json:"tokens_in,omitempty"`
	TokensOut  int64    `json:"tokens_out,omitempty"`
	USDCents   int64    `json:"usd_cents,omitempty"`
	Needs      []string `json:"needs,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// GraphEdge represents a dependency edge in GET /api/sessions/graph.
type GraphEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

func (s *Server) handleSessionGraph(w http.ResponseWriter, r *http.Request) {
	sessionParam := strings.TrimSpace(r.URL.Query().Get("session"))
	if sessionParam == "" {
		writeJSONError(w, http.StatusBadRequest, "missing session query parameter")
		return
	}
	resolvedID, err := s.deps.Store.ResolveSessionID(sessionParam)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	subs, err := s.deps.Store.SubtaskListBySession(resolvedID, 0, 0)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	events, err := s.deps.Store.ListEvents(resolvedID, 0, 0)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	needsBySpec := map[string][]string{}
	addNeeds := func(specID string, deps []string) {
		specID = strings.TrimSpace(specID)
		if specID == "" || len(deps) == 0 {
			return
		}
		seen := map[string]bool{}
		for _, cur := range needsBySpec[specID] {
			seen[cur] = true
		}
		for _, d := range deps {
			d = strings.TrimSpace(d)
			if d != "" && !seen[d] {
				seen[d] = true
				needsBySpec[specID] = append(needsBySpec[specID], d)
			}
		}
	}
	for _, ev := range events {
		switch ev.Kind {
		case "plan_proposed":
			var p struct {
				Subtasks []struct {
					ID    string   `json:"id"`
					Needs []string `json:"needs"`
				} `json:"subtasks"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil {
				for _, st := range p.Subtasks {
					addNeeds(st.ID, st.Needs)
				}
			}
		case "subtask_started", "subtask_skipped":
			var p struct {
				SpecID string   `json:"spec_id"`
				Needs  []string `json:"needs"`
				Deps   []string `json:"deps"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil {
				addNeeds(p.SpecID, p.Needs)
				addNeeds(p.SpecID, p.Deps)
			}
		}
	}

	specToNodeID := map[string]string{}
	nodes := make([]GraphNode, 0, len(subs))
	for _, sub := range subs {
		if sub.SpecID != "" {
			specToNodeID[sub.SpecID] = sub.ID
		}
		var durMS int64
		if sub.StartedAt != nil && sub.CompletedAt != nil {
			if d := sub.CompletedAt.Sub(*sub.StartedAt).Milliseconds(); d > 0 {
				durMS = d
			}
		}
		var meta struct {
			TokensIn  int64    `json:"tokens_in"`
			TokensOut int64    `json:"tokens_out"`
			USDCents  int64    `json:"usd_cents"`
			Needs     []string `json:"needs"`
		}
		if sub.MetaJSON != "" {
			_ = json.Unmarshal([]byte(sub.MetaJSON), &meta)
		}
		if len(meta.Needs) > 0 && sub.SpecID != "" {
			addNeeds(sub.SpecID, meta.Needs)
		}
		needs := needsBySpec[sub.SpecID]
		if len(needs) == 0 && len(meta.Needs) > 0 {
			needs = meta.Needs
		}
		nodes = append(nodes, GraphNode{
			ID:         sub.ID,
			SpecID:     sub.SpecID,
			Ord:        sub.Ord,
			Title:      sub.Title,
			Worker:     sub.Worker,
			Status:     sub.Status,
			DurationMS: durMS,
			TokensIn:   meta.TokensIn,
			TokensOut:  meta.TokensOut,
			USDCents:   meta.USDCents,
			Needs:      needs,
			Error:      sub.Error,
		})
	}

	edgeSeen := map[string]bool{}
	edges := []GraphEdge{}
	for _, n := range nodes {
		for _, dep := range n.Needs {
			fromID := specToNodeID[dep]
			if fromID == "" {
				fromID = dep
			}
			key := fromID + "->" + n.ID
			if edgeSeen[key] {
				continue
			}
			edgeSeen[key] = true
			edges = append(edges, GraphEdge{
				From: fromID,
				To:   n.ID,
				Kind: "depends_on",
			})
		}
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"session_id": resolvedID,
		"nodes":      nodes,
		"edges":      edges,
	})
}

// CheckpointRow describes a persisted file checkpoint for a session.
type CheckpointRow struct {
	ID        int64     `json:"id"`
	SessionID string    `json:"session_id"`
	SubtaskID string    `json:"subtask_id,omitempty"`
	Seq       int64     `json:"seq"`
	Ts        time.Time `json:"ts"`
	Tool      string    `json:"tool"`
	Path      string    `json:"path"`
	Workdir   string    `json:"workdir"`
	Existed   bool      `json:"existed"`
	BeforeRef string    `json:"before_ref,omitempty"`
}

func (s *Server) handleSessionCheckpoints(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isSafeID(rawID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session id")
		return
	}
	resolvedID, err := s.deps.Store.ResolveSessionID(rawID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	cps, err := s.deps.Store.ListFileCheckpoints(resolvedID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rows := make([]CheckpointRow, 0, len(cps))
	for _, cp := range cps {
		rows = append(rows, CheckpointRow{
			ID:        cp.ID,
			SessionID: cp.SessionID,
			SubtaskID: cp.SubtaskID,
			Seq:       cp.Seq,
			Ts:        cp.Ts,
			Tool:      cp.Tool,
			Path:      cp.Path,
			Workdir:   cp.Workdir,
			Existed:   cp.Existed,
			BeforeRef: cp.BeforeRef,
		})
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"session_id":  resolvedID,
		"checkpoints": rows,
	})
}

// ---------------------------------------------------------------------------
// Live Director Steer (POST /api/sessions/steer)

func (s *Server) handleSessionSteer(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req struct {
		SessionID      string `json:"session_id"`
		Note           string `json:"note"`
		PauseAfterWave bool   `json:"pause_after_wave"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	sessionParam := strings.TrimSpace(req.SessionID)
	if !isSafeID(sessionParam) {
		writeJSONError(w, http.StatusBadRequest, "invalid session_id")
		return
	}
	note := strings.TrimSpace(req.Note)
	if note == "" && !req.PauseAfterWave {
		writeJSONError(w, http.StatusBadRequest, "note or pause_after_wave is required")
		return
	}
	resolvedID, err := s.deps.Store.ResolveSessionID(sessionParam)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	wb := whiteboard.New(s.deps.Store.DB)
	if note != "" {
		if err := engine.PostLiveSteerNote(wb, resolvedID, note); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if req.PauseAfterWave {
		if err := engine.RequestPauseAfterWave(wb, resolvedID); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.hub.BroadcastSteer(resolvedID, note, req.PauseAfterWave)
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":               true,
		"session_id":       resolvedID,
		"note_recorded":    note != "",
		"pause_after_wave": req.PauseAfterWave,
	})
}

// ---------------------------------------------------------------------------
// Counterfactual DAG Session Fork (POST /api/sessions/fork)

type sessionForkMeta struct {
	ResultRef    string       `json:"result_ref"`
	Needs        []string     `json:"needs"`
	FilesTouched []string     `json:"files_touched"`
	Gate         *engine.Gate `json:"gate"`
	Isolation    string       `json:"isolation"`
	TimeoutNS    int64        `json:"timeout_ns"`
}

type sessionForkPlan struct {
	ParentSession     store.Session
	ThroughSpecID     string
	MatchedSubtaskID  string
	EffectiveGoal     string
	GoalChanged       bool
	PriorOutcomes     []engine.SubtaskOutcome
	PreservedItems    []map[string]any
	PreservedIDs      []string
	PreservedSubtasks []store.Subtask
	RerunItems        []map[string]any
	RerunSubtasks     []store.Subtask
	RerunSpecs        []engine.SubtaskSpec
	WasDAG            bool
}

func isCompletedSubtaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "ok", "done":
		return true
	default:
		return false
	}
}

func planSessionFork(st *store.Store, blobs *store.Blobs, resolvedID, throughSpecID, goalOverride string) (sessionForkPlan, int, error) {
	return planSessionForkWithPatches(st, blobs, resolvedID, throughSpecID, goalOverride, engine.StatePatches{})
}

func planSessionForkWithPatches(st *store.Store, blobs *store.Blobs, resolvedID, throughSpecID, goalOverride string, patches engine.StatePatches) (sessionForkPlan, int, error) {
	var out sessionForkPlan
	sess, err := st.GetSession(resolvedID)
	if err != nil {
		return out, http.StatusNotFound, err
	}
	subs, err := st.SubtaskListBySession(resolvedID, 0, 0)
	if err != nil {
		return out, http.StatusInternalServerError, err
	}

	throughSpecID = strings.TrimSpace(throughSpecID)
	out.ParentSession = sess
	out.ThroughSpecID = throughSpecID

	specIDs := make([]string, len(subs))
	metas := make([]sessionForkMeta, len(subs))
	bySpec := make(map[string]int, len(subs))
	for i, sub := range subs {
		sid := firstNonEmptyStr(sub.SpecID, fmt.Sprintf("s%d", sub.Ord+1))
		specIDs[i] = sid
		bySpec[sid] = i
		if strings.TrimSpace(sub.MetaJSON) != "" {
			_ = json.Unmarshal([]byte(sub.MetaJSON), &metas[i])
		}
		if len(metas[i].Needs) > 0 || metas[i].Gate != nil {
			out.WasDAG = true
		}
	}

	// Enrich missing `needs` edges from persisted `plan_proposed` events so
	// sessions whose MetaJSON omitted `needs` still get exact transitive closure.
	if events, evErr := st.ListEvents(resolvedID, 0, 0); evErr == nil {
		for _, ev := range events {
			if ev.Kind != string(trajectory.PlanProposed) {
				continue
			}
			var p struct {
				Subtasks []struct {
					ID    string   `json:"id"`
					Needs []string `json:"needs"`
				} `json:"subtasks"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil {
				for _, ps := range p.Subtasks {
					if idx, ok := bySpec[strings.TrimSpace(ps.ID)]; ok && len(metas[idx].Needs) == 0 && len(ps.Needs) > 0 {
						metas[idx].Needs = append([]string(nil), ps.Needs...)
						out.WasDAG = true
					}
				}
			}
		}
	}

	preservedSet := make(map[string]bool, len(subs))
	if throughSpecID != "" {
		targetIdx, ok := bySpec[throughSpecID]
		if !ok {
			for i, sub := range subs {
				if sub.ID == throughSpecID || (len(throughSpecID) >= 6 && strings.HasPrefix(sub.ID, throughSpecID)) {
					targetIdx = i
					throughSpecID = specIDs[i]
					out.ThroughSpecID = throughSpecID
					ok = true
					break
				}
			}
		}
		if !ok {
			return out, http.StatusNotFound, fmt.Errorf("subtask %q not found in session %s", throughSpecID, resolvedID)
		}
		out.MatchedSubtaskID = subs[targetIdx].ID

		// Collect transitive `needs` ancestors of throughSpecID so out-of-ord
		// upstream dependencies are always included in the preserved closure.
		ancestors := map[string]bool{specIDs[targetIdx]: true}
		queue := []string{specIDs[targetIdx]}
		for len(queue) > 0 {
			curr := queue[0]
			queue = queue[1:]
			if idx, exists := bySpec[curr]; exists {
				for _, dep := range metas[idx].Needs {
					if !ancestors[dep] {
						ancestors[dep] = true
						queue = append(queue, dep)
					}
				}
			}
		}

		targetOrd := subs[targetIdx].Ord
		for i, sub := range subs {
			if !isCompletedSubtaskStatus(sub.Status) {
				continue
			}
			if sub.Ord <= targetOrd || ancestors[specIDs[i]] {
				preservedSet[specIDs[i]] = true
			}
		}
	} else {
		for i, sub := range subs {
			if isCompletedSubtaskStatus(sub.Status) {
				preservedSet[specIDs[i]] = true
			}
		}
	}

	// Ensure dependency closure: any node depending on an unpreserved node
	// cannot be preserved and must re-run.
	for changed := true; changed; {
		changed = false
		for i := range subs {
			sid := specIDs[i]
			if !preservedSet[sid] {
				continue
			}
			for _, dep := range metas[i].Needs {
				if _, known := bySpec[dep]; known && !preservedSet[dep] {
					delete(preservedSet, sid)
					changed = true
					break
				}
			}
		}
	}

	out.PriorOutcomes = make([]engine.SubtaskOutcome, 0, len(preservedSet))
	out.PreservedItems = make([]map[string]any, 0, len(preservedSet))
	out.PreservedIDs = make([]string, 0, len(preservedSet))
	out.PreservedSubtasks = make([]store.Subtask, 0, len(preservedSet))
	out.RerunItems = make([]map[string]any, 0, len(subs)-len(preservedSet))
	out.RerunSubtasks = make([]store.Subtask, 0, len(subs)-len(preservedSet))

	for i, sub := range subs {
		sid := specIDs[i]
		if !preservedSet[sid] {
			out.RerunSubtasks = append(out.RerunSubtasks, sub)
			var activeNeeds, priorNeeds []string
			for _, dep := range metas[i].Needs {
				if preservedSet[dep] {
					priorNeeds = append(priorNeeds, dep)
				} else if _, known := bySpec[dep]; known {
					activeNeeds = append(activeNeeds, dep)
				}
			}
			item := map[string]any{
				"id":         sub.ID,
				"spec_id":    sid,
				"subtask_id": sub.ID,
				"title":      sub.Title,
				"worker":     sub.Worker,
				"status":     sub.Status,
			}
			if len(activeNeeds) > 0 {
				item["needs"] = activeNeeds
			}
			if len(priorNeeds) > 0 {
				item["prior_needs"] = priorNeeds
			}
			out.RerunItems = append(out.RerunItems, item)
			continue
		}
		resText := sub.ResultText
		if metas[i].ResultRef != "" && blobs != nil {
			var buf bytes.Buffer
			if berr := blobs.Get(metas[i].ResultRef, &buf); berr == nil && buf.Len() > 0 {
				resText = buf.String()
			}
		}
		out.PriorOutcomes = append(out.PriorOutcomes, engine.SubtaskOutcome{
			ID:     sid,
			Title:  sub.Title,
			Worker: sub.Worker,
			Result: resText,
		})
		out.PreservedItems = append(out.PreservedItems, map[string]any{
			"id":         sub.ID,
			"spec_id":    sid,
			"subtask_id": sub.ID,
			"title":      sub.Title,
			"worker":     sub.Worker,
			"result":     resText,
		})
		out.PreservedIDs = append(out.PreservedIDs, sid)
		out.PreservedSubtasks = append(out.PreservedSubtasks, sub)
	}

	trimmedGoal := strings.TrimSpace(goalOverride)
	out.EffectiveGoal = firstNonEmptyStr(trimmedGoal, sess.Goal)
	out.GoalChanged = trimmedGoal != "" && trimmedGoal != sess.Goal

	// Keep through_spec_id + RerunSpecs intact whenever the goal is unchanged OR
	// counterfactual state_patches are supplied (fixing the old limitation where
	// prompt/output overrides forced a full replan).
	preserveDAGSpecs := !out.GoalChanged || !patches.IsEmpty()
	if preserveDAGSpecs && (blobs != nil || len(patches.SubtaskPrompts) > 0) {
		var rerun []engine.SubtaskSpec
		rerunSet := map[string]bool{}
		allPromptsOK := true
		for i, sub := range subs {
			sid := specIDs[i]
			if preservedSet[sid] {
				continue
			}
			var promptText string
			if patchedPrompt, hasPatch := patches.SubtaskPrompts[sid]; hasPatch && strings.TrimSpace(patchedPrompt) != "" {
				promptText = patchedPrompt
			} else {
				if blobs == nil || strings.TrimSpace(sub.PromptRef) == "" {
					allPromptsOK = false
					break
				}
				var pbuf bytes.Buffer
				if perr := blobs.Get(sub.PromptRef, &pbuf); perr != nil || strings.TrimSpace(pbuf.String()) == "" {
					allPromptsOK = false
					break
				}
				promptText = pbuf.String()
			}
			spec := engine.SubtaskSpec{
				ID:           sid,
				Title:        sub.Title,
				Prompt:       promptText,
				Worker:       sub.Worker,
				FilesTouched: metas[i].FilesTouched,
				Gate:         metas[i].Gate,
				Isolation:    metas[i].Isolation,
				Needs:        metas[i].Needs,
			}
			if metas[i].TimeoutNS > 0 {
				spec.Timeout = time.Duration(metas[i].TimeoutNS)
			}
			rerunSet[sid] = true
			rerun = append(rerun, spec)
		}
		if allPromptsOK && len(rerun) > 0 {
			for i := range rerun {
				if len(rerun[i].Needs) == 0 {
					continue
				}
				var activeNeeds, priorNeeds []string
				for _, dep := range rerun[i].Needs {
					switch {
					case rerunSet[dep]:
						activeNeeds = append(activeNeeds, dep)
					case preservedSet[dep]:
						priorNeeds = append(priorNeeds, dep)
					}
				}
				rerun[i].Needs = activeNeeds
				rerun[i].PriorNeeds = priorNeeds
			}
			out.RerunSpecs = rerun
		}
	}

	return out, http.StatusOK, nil
}

func updateMetaResultRef(metaJSON, resultRef string) string {
	if strings.TrimSpace(resultRef) == "" {
		return metaJSON
	}
	m := map[string]any{}
	if strings.TrimSpace(metaJSON) != "" {
		_ = json.Unmarshal([]byte(metaJSON), &m)
	}
	m["result_ref"] = resultRef
	b, err := json.Marshal(m)
	if err != nil {
		return metaJSON
	}
	return string(b)
}

func forkApprovePlanHook(preservedIDs []string) func(context.Context, engine.Plan) (engine.Plan, error) {
	preservedSet := make(map[string]bool, len(preservedIDs))
	for _, id := range preservedIDs {
		preservedSet[id] = true
	}
	return func(_ context.Context, p engine.Plan) (engine.Plan, error) {
		rename := map[string]string{}
		for i := range p.Subtasks {
			id := p.Subtasks[i].ID
			if preservedSet[id] {
				newID := "fork-" + id
				rename[id] = newID
				p.Subtasks[i].ID = newID
			}
		}
		planSet := make(map[string]bool, len(p.Subtasks))
		for _, s := range p.Subtasks {
			planSet[s.ID] = true
		}
		for i := range p.Subtasks {
			var activeNeeds, priorNeeds []string
			priorNeeds = append(priorNeeds, p.Subtasks[i].PriorNeeds...)
			for _, dep := range p.Subtasks[i].Needs {
				if mapped, ok := rename[dep]; ok && planSet[mapped] {
					activeNeeds = append(activeNeeds, mapped)
				} else if planSet[dep] {
					activeNeeds = append(activeNeeds, dep)
				} else if preservedSet[dep] {
					priorNeeds = append(priorNeeds, dep)
				}
			}
			if len(activeNeeds) == 0 && len(priorNeeds) == 0 {
				priorNeeds = append(priorNeeds, preservedIDs...)
			}
			p.Subtasks[i].Needs = activeNeeds
			p.Subtasks[i].PriorNeeds = priorNeeds
		}
		return p, nil
	}
}

func (s *Server) handleFork(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req struct {
		SessionID     string              `json:"session_id"`
		SubtaskID     string              `json:"subtask_id"`
		ThroughSpecID string              `json:"through_spec_id"`
		Goal          string              `json:"goal"`
		Worker        string              `json:"worker"`
		Mode          string              `json:"mode"`
		Execute       bool                `json:"execute"`
		DryRun        bool                `json:"dry_run"`
		StatePatches  engine.StatePatches `json:"state_patches"`
		PauseBefore   []string            `json:"pause_before"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	if err := req.StatePatches.Validate(); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	pauseBefore, pbErr := engine.ValidatePauseBefore(req.PauseBefore)
	if pbErr != nil {
		writeJSONError(w, http.StatusBadRequest, pbErr.Error())
		return
	}
	throughTarget := strings.TrimSpace(req.ThroughSpecID)
	if throughTarget == "" {
		throughTarget = strings.TrimSpace(req.SubtaskID)
	}
	if !isSafeID(req.SessionID) || (throughTarget != "" && !isSafeID(throughTarget)) {
		writeJSONError(w, http.StatusBadRequest, "invalid session_id or subtask_id")
		return
	}
	srcID, err := s.deps.Store.ResolveSessionID(strings.TrimSpace(req.SessionID))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}

	// Capture original unpatched rerun specs before applying prompt overrides so
	// provenance hashes reflect original -> patched transitions accurately.
	baseForkPlan, statusCode, ferr := planSessionForkWithPatches(s.deps.Store, s.deps.Blobs, srcID, throughTarget, req.Goal, engine.StatePatches{})
	if ferr != nil {
		writeJSONError(w, statusCode, ferr.Error())
		return
	}
	forkPlan, statusCode, ferr := planSessionForkWithPatches(s.deps.Store, s.deps.Blobs, srcID, throughTarget, req.Goal, req.StatePatches)
	if ferr != nil {
		writeJSONError(w, statusCode, ferr.Error())
		return
	}
	srcSess := forkPlan.ParentSession

	if req.DryRun {
		previewWorker := strings.TrimSpace(req.Worker)
		if previewWorker == "" || previewWorker == "auto" {
			previewWorker = firstNonEmptyStr(srcSess.Worker, "auto")
		}
		var previewRecords []engine.StatePatchRecord
		if !req.StatePatches.IsEmpty() {
			patchedOutcomes, outRecs, perr := req.StatePatches.ApplyToOutcomeSlice(forkPlan.PriorOutcomes, nil)
			if perr != nil {
				writeJSONError(w, http.StatusBadRequest, perr.Error())
				return
			}
			forkPlan.PriorOutcomes = patchedOutcomes
			promptRecs, _ := req.StatePatches.BuildPromptPatchRecords(baseForkPlan.RerunSpecs, nil)
			previewRecords = append(previewRecords, outRecs...)
			previewRecords = append(previewRecords, promptRecs...)
			previewRecords = append(previewRecords, req.StatePatches.BuildWhiteboardPatchRecords()...)
			for _, item := range forkPlan.PreservedItems {
				if sid, ok := item["spec_id"].(string); ok {
					if patched, exists := req.StatePatches.SubtaskOutputs[sid]; exists {
						item["result"] = patched
						item["patched"] = true
					}
				}
			}
			for _, item := range forkPlan.RerunItems {
				if sid, ok := item["spec_id"].(string); ok {
					if _, exists := req.StatePatches.SubtaskPrompts[sid]; exists {
						item["patched_prompt"] = true
					}
				}
			}
		}
		resp := map[string]any{
			"ok":                 true,
			"dry_run":            true,
			"parent_session_id":  srcID,
			"forked_from":        srcID,
			"through_spec_id":    forkPlan.ThroughSpecID,
			"subtask_id":         forkPlan.MatchedSubtaskID,
			"preserved_subtasks": forkPlan.PreservedItems,
			"rerun_subtasks":     forkPlan.RerunItems,
			"recovered_subtasks": len(forkPlan.PriorOutcomes),
			"rerun_goal":         forkPlan.EffectiveGoal,
			"worker":             previewWorker,
			"was_dag":            forkPlan.WasDAG,
		}
		if !req.StatePatches.IsEmpty() {
			resp["state_patches"] = req.StatePatches
			resp["patch_records"] = previewRecords
		}
		if len(pauseBefore) > 0 {
			resp["pause_before"] = pauseBefore
		}
		writeJSONRedacted(w, http.StatusOK, resp)
		return
	}

	// Persist counterfactual state_patches into content-addressed Blobs before
	// dispatching or persisting the forked session.
	var (
		allPatchRecords   []engine.StatePatchRecord
		patchedOutputRefs = map[string]string{}
		patchedPromptRefs = map[string]string{}
	)
	if !req.StatePatches.IsEmpty() {
		var blobPut engine.BlobPutFunc
		if s.deps.Blobs != nil {
			blobPut = s.deps.Blobs.Put
		}
		patchedOutcomes, outRecs, perr := req.StatePatches.ApplyToOutcomeSlice(forkPlan.PriorOutcomes, blobPut)
		if perr != nil {
			writeJSONError(w, http.StatusInternalServerError, perr.Error())
			return
		}
		forkPlan.PriorOutcomes = patchedOutcomes
		for _, rec := range outRecs {
			if rec.PatchedRef != "" {
				patchedOutputRefs[rec.Target] = rec.PatchedRef
			}
		}
		for _, item := range forkPlan.PreservedItems {
			if sid, ok := item["spec_id"].(string); ok {
				if patched, exists := req.StatePatches.SubtaskOutputs[sid]; exists {
					item["result"] = patched
					item["patched"] = true
				}
			}
		}
		if len(forkPlan.RerunSpecs) > 0 {
			forkPlan.RerunSpecs = req.StatePatches.ApplyToSubtasks(forkPlan.RerunSpecs)
		}
		promptRecs, prErr := req.StatePatches.BuildPromptPatchRecords(baseForkPlan.RerunSpecs, blobPut)
		if prErr != nil {
			writeJSONError(w, http.StatusInternalServerError, prErr.Error())
			return
		}
		for _, rec := range promptRecs {
			if rec.PatchedRef != "" {
				patchedPromptRefs[rec.Target] = rec.PatchedRef
			}
		}
		for _, item := range forkPlan.RerunItems {
			if sid, ok := item["spec_id"].(string); ok {
				if _, exists := req.StatePatches.SubtaskPrompts[sid]; exists {
					item["patched_prompt"] = true
				}
			}
		}
		allPatchRecords = append(allPatchRecords, outRecs...)
		allPatchRecords = append(allPatchRecords, promptRecs...)
		allPatchRecords = append(allPatchRecords, req.StatePatches.BuildWhiteboardPatchRecords()...)
	}

	// Resolve explicit mode (400 if unknown) or inherit parent session mode.
	var selectedMode *profile.MissionProfile
	if explicitMode := strings.TrimSpace(req.Mode); explicitMode != "" && explicitMode != "none" {
		profiles, _ := profile.LoadAll(s.deps.GlobalHome, s.deps.ProjectRoot)
		mp, merr := profile.Find(profiles, explicitMode)
		if merr != nil || mp == nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unknown mode %q", explicitMode))
			return
		}
		selectedMode = mp
	} else if inheritedMode := strings.TrimSpace(srcSess.ModeName); inheritedMode != "" && inheritedMode != "none" {
		if profiles, _ := profile.LoadAll(s.deps.GlobalHome, s.deps.ProjectRoot); len(profiles) > 0 {
			if mp, merr := profile.Find(profiles, inheritedMode); merr == nil && mp != nil {
				selectedMode = mp
			}
		}
	}
	effMode := srcSess.ModeName
	if selectedMode != nil {
		effMode = selectedMode.Name
	}

	workdir := s.workdir()

	// When execute=true, dispatch via Supervisor.Run with DAG fork preservation,
	// full orchestration preamble (via ConfigureRun), synchronous session_id
	// capture, active-run registry registration, and Surface: principal.SurfaceWeb.
	if req.Execute {
		if s.deps.Registry == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "no agent providers detected — run 'uta setup' or 'uta demo'")
			return
		}
		dets := s.deps.Registry.DetectAll(r.Context())
		avail := availableProviders(s.deps.Registry.Names(), dets)
		if len(avail) == 0 {
			writeJSONError(w, http.StatusServiceUnavailable, "no agent providers detected — run 'uta setup' or 'uta demo'")
			return
		}
		execWorker := strings.TrimSpace(req.Worker)
		if execWorker == "" || execWorker == "auto" {
			if srcSess.Worker != "" && containsString(avail, srcSess.Worker) {
				execWorker = srcSess.Worker
			} else {
				execWorker = s.defaultWorker(avail)
			}
		} else if !containsString(avail, execWorker) {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("provider %q is not available", execWorker))
			return
		}

		if !s.activeRuns.AcquireSlot() {
			writeJSONError(w, http.StatusTooManyRequests, "maximum concurrent web runs reached; cancel or wait for an active run to finish")
			return
		}

		bus := trajectory.NewBus()
		rec := trajectory.NewRecorder(s.deps.Store)
		var memStore *memory.Store
		var wbStore *whiteboard.Store
		if s.deps.Store.DB != nil {
			memStore = memory.NewFromEnv(s.deps.Store.DB)
			wbStore = whiteboard.New(s.deps.Store.DB)
		}
		sup := engine.New(engine.Deps{
			Store:      s.deps.Store,
			Blobs:      s.deps.Blobs,
			Recorder:   rec,
			Bus:        bus,
			Registry:   s.deps.Registry,
			Memory:     memStore,
			Whiteboard: wbStore,
			Usage:      s.resolveUsageGuard(),
		})

		strategy := ""
		if forkPlan.WasDAG || len(forkPlan.PriorOutcomes) > 0 {
			strategy = "dag"
		}
		runCtx, cancelRun := context.WithCancel(s.ctx)
		runReq := engine.RunRequest{
			Goal:               forkPlan.EffectiveGoal,
			WorkerName:         execWorker,
			ModeName:           effMode,
			Surface:            principal.SurfaceWeb,
			Strategy:           strategy,
			PreSetSubtasks:     forkPlan.RerunSpecs,
			PriorOutcomes:      forkPlan.PriorOutcomes,
			ResumedFromSession: srcID,
			Workdir:            workdir,
			Env:                s.deps.SubtaskEnv,
			HITL:               &hitl.Gate{StateDir: s.deps.StateDir, ForceAsync: true, Stderr: io.Discard},
		}
		if len(forkPlan.RerunSpecs) == 0 && len(forkPlan.PreservedIDs) > 0 {
			runReq.ApprovePlan = forkApprovePlanHook(forkPlan.PreservedIDs)
		}
		if !req.StatePatches.IsEmpty() {
			sp := req.StatePatches.Clone()
			runReq.StatePatches = &sp
		}

		cleanupRun, perr := s.configureRun(runCtx, &runReq, RunConfigOptions{
			Bus:      bus,
			Recorder: rec,
			Cancel:   cancelRun,
			Workdir:  workdir,
			Mode:     selectedMode,
			HITL:     runReq.HITL,
			ErrOut:   s.errOut(),
		})
		if perr != nil {
			cancelRun()
			bus.Shutdown()
			s.activeRuns.ReleaseSlot()
			writeJSONError(w, http.StatusInternalServerError, "orchestration setup failed: "+perr.Error())
			return
		}

		subCh := bus.Subscribe(64)
		sessionIDCh := make(chan string, 1)
		earlyErrCh := make(chan error, 1)
		var (
			sidOnce   sync.Once
			stateMu   sync.Mutex
			startedAt = time.Now().UTC()
			forkRunID string
			finished  bool
		)
		var bpGate *engine.BreakpointGate
		if len(pauseBefore) > 0 {
			bpGate = engine.NewBreakpointGate(pauseBefore)
		}
		forkOpts := ForkRunOptions{
			ParentSessionID: srcID,
			ThroughSpecID:   forkPlan.ThroughSpecID,
			RunRequest:      runReq,
			StatePatches:    req.StatePatches.Clone(),
			PatchRecords:    append([]engine.StatePatchRecord(nil), allPatchRecords...),
			PauseBefore:     append([]string(nil), pauseBefore...),
			BreakpointGate:  bpGate,
			Bus:             bus,
			Recorder:        rec,
			Supervisor:      sup,
			Mode:            selectedMode,
			Cancel:          cancelRun,
		}
		sendSID := func(id string) {
			if id == "" {
				return
			}
			sidOnce.Do(func() {
				stateMu.Lock()
				forkRunID = id
				stillRunning := !finished
				stateMu.Unlock()
				if stillRunning {
					s.activeRuns.Register(&ActiveRun{
						SessionID: id,
						Goal:      forkPlan.EffectiveGoal,
						Worker:    execWorker,
						Mode:      effMode,
						Status:    "running",
						StartedAt: startedAt,
						cancel:    cancelRun,
					})
					if bpGate != nil {
						s.RegisterBreakpointGate(id, bpGate)
					}
				}
				if len(req.StatePatches.WhiteboardKV) > 0 {
					s.applyWhiteboardPatches(id, req.StatePatches.WhiteboardKV)
				}
				if len(allPatchRecords) > 0 {
					s.recordStatePatchedEvent(id, rec, srcID, forkPlan.ThroughSpecID, allPatchRecords, pauseBefore)
				}
				sessionIDCh <- id
			})
		}
		go func() {
			for ev := range subCh {
				if ev.SessionID != "" {
					sendSID(ev.SessionID)
				}
				s.hub.Notify()
			}
		}()
		go func() {
			defer func() {
				stateMu.Lock()
				finished = true
				sid := forkRunID
				stateMu.Unlock()
				if sid != "" {
					s.UnregisterBreakpointGate(sid)
					s.activeRuns.Unregister(sid)
				}
				cleanupRun()
				cancelRun()
				bus.Shutdown()
				s.activeRuns.ReleaseSlot()
				s.hub.Notify()
			}()
			var (
				res  engine.RunResult
				rerr error
			)
			if s.deps.StartForkedRun != nil {
				res, rerr = s.deps.StartForkedRun(runCtx, forkOpts)
			} else {
				if bpGate != nil {
					runReq.BreakpointGate = bpGate
				}
				res, rerr = sup.Run(runCtx, runReq)
			}
			if res.SessionID != "" {
				sendSID(res.SessionID)
			} else if rerr != nil {
				select {
				case earlyErrCh <- rerr:
				default:
				}
			}
		}()

		var createdID string
		select {
		case createdID = <-sessionIDCh:
		case rerr := <-earlyErrCh:
			writeJSONError(w, http.StatusInternalServerError, "fork dispatch failed: "+rerr.Error())
			return
		case <-time.After(runStartTimeout):
			cancelRun()
			writeJSONError(w, http.StatusServiceUnavailable, "timed out waiting for forked run session to start")
			return
		}

		resumeCmd := ""
		if createdID != "" {
			resumeCmd = "uta run --resume-session " + shortID(createdID)
		}
		liveResp := map[string]any{
			"ok":                 true,
			"accepted":           true,
			"session_id":         createdID,
			"parent_session_id":  srcID,
			"forked_from":        srcID,
			"through_spec_id":    forkPlan.ThroughSpecID,
			"subtask_id":         forkPlan.MatchedSubtaskID,
			"preserved_subtasks": forkPlan.PreservedItems,
			"rerun_subtasks":     forkPlan.RerunItems,
			"recovered_subtasks": len(forkPlan.PriorOutcomes),
			"rerun_goal":         forkPlan.EffectiveGoal,
			"worker":             execWorker,
			"status":             "dispatched",
			"resume_cmd":         resumeCmd,
		}
		if !req.StatePatches.IsEmpty() {
			liveResp["state_patches"] = req.StatePatches
			liveResp["patch_records"] = allPatchRecords
		}
		if len(pauseBefore) > 0 {
			liveResp["pause_before"] = pauseBefore
		}
		writeJSONRedacted(w, http.StatusOK, liveResp)
		return
	}

	// Create a deterministic, hash-chained forked session in SQLite ready
	// for inspection or `uta run --resume-session <id>`.
	forkGoal := strings.TrimSpace(req.Goal)
	if forkGoal == "" {
		forkGoal = "Fork of " + shortID(srcID) + ": " + srcSess.Goal
	}
	worker := strings.TrimSpace(req.Worker)
	if worker == "" || worker == "auto" {
		worker = firstNonEmptyStr(srcSess.Worker, "uta")
	}

	forkID := uuid.NewString()
	metaObj := map[string]any{
		"forked_from":          srcID,
		"forked_subtask":       forkPlan.MatchedSubtaskID,
		"through_spec_id":      forkPlan.ThroughSpecID,
		"resumed_from_session": srcID,
	}
	if !req.StatePatches.IsEmpty() {
		metaObj["state_patches"] = req.StatePatches
	}
	if len(pauseBefore) > 0 {
		metaObj["pause_before"] = pauseBefore
	}
	metaBytes, _ := json.Marshal(metaObj)
	if err := s.deps.Store.CreateSession(store.Session{
		ID:        forkID,
		Goal:      forkGoal,
		Worker:    worker,
		Planner:   srcSess.Planner,
		Status:    "pending",
		CreatedAt: time.Now(),
		MetaJSON:  string(metaBytes),
		ModeName:  effMode,
		Surface:   principal.SurfaceWeb,
	}); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	rec := trajectory.NewRecorder(s.deps.Store)
	goalPayload, _ := json.Marshal(map[string]any{
		"goal":            forkGoal,
		"worker":          worker,
		"forked_from":     srcID,
		"forked_subtask":  forkPlan.MatchedSubtaskID,
		"through_spec_id": forkPlan.ThroughSpecID,
	})
	rec.PersistSync(trajectory.Event{
		SessionID: forkID,
		Seq:       rec.AllocSeq(forkID),
		Ts:        time.Now(),
		Kind:      trajectory.GoalReceived,
		Payload:   goalPayload,
	})

	if len(req.StatePatches.WhiteboardKV) > 0 {
		s.applyWhiteboardPatches(forkID, req.StatePatches.WhiteboardKV)
	}
	if len(allPatchRecords) > 0 {
		s.recordStatePatchedEvent(forkID, rec, srcID, forkPlan.ThroughSpecID, allPatchRecords, pauseBefore)
	}

	outcomesByID := make(map[string]engine.SubtaskOutcome, len(forkPlan.PriorOutcomes))
	for _, po := range forkPlan.PriorOutcomes {
		outcomesByID[po.ID] = po
	}
	for i, sub := range forkPlan.PreservedSubtasks {
		newSubID := uuid.NewString()
		now := time.Now()
		specID := firstNonEmptyStr(sub.SpecID, fmt.Sprintf("s%d", i+1))
		resText := sub.ResultText
		if po, ok := outcomesByID[specID]; ok && po.Result != "" {
			resText = po.Result
		} else if i < len(forkPlan.PriorOutcomes) && forkPlan.PriorOutcomes[i].Result != "" {
			resText = forkPlan.PriorOutcomes[i].Result
		}
		subMeta := sub.MetaJSON
		if ref, ok := patchedOutputRefs[specID]; ok && ref != "" {
			subMeta = updateMetaResultRef(subMeta, ref)
		}
		_ = s.deps.Store.CreateSubtask(store.Subtask{
			ID:        newSubID,
			SessionID: forkID,
			Ord:       i,
			SpecID:    specID,
			Title:     sub.Title,
			PromptRef: sub.PromptRef,
			Worker:    sub.Worker,
			Status:    "completed",
			MetaJSON:  subMeta,
		})
		_ = s.deps.Store.UpdateSubtask(store.Subtask{
			ID:                newSubID,
			ProviderSessionID: sub.ProviderSessionID,
			Status:            "completed",
			StartedAt:         sub.StartedAt,
			CompletedAt:       &now,
			ResultText:        resText,
			RawOutputRef:      sub.RawOutputRef,
			MetaJSON:          subMeta,
		})
	}

	if (!forkPlan.GoalChanged || !req.StatePatches.IsEmpty()) && len(forkPlan.RerunSubtasks) > 0 {
		for j, sub := range forkPlan.RerunSubtasks {
			specID := firstNonEmptyStr(sub.SpecID, fmt.Sprintf("fork-%d", len(forkPlan.PreservedSubtasks)+j+1))
			promptRef := sub.PromptRef
			if ref, ok := patchedPromptRefs[specID]; ok && ref != "" {
				promptRef = ref
			}
			_ = s.deps.Store.CreateSubtask(store.Subtask{
				ID:        uuid.NewString(),
				SessionID: forkID,
				Ord:       len(forkPlan.PreservedSubtasks) + j,
				SpecID:    specID,
				Title:     sub.Title,
				PromptRef: promptRef,
				Worker:    firstNonEmptyStr(sub.Worker, worker),
				Status:    "pending",
				MetaJSON:  sub.MetaJSON,
			})
		}
	} else {
		promptRef := ""
		if s.deps.Blobs != nil {
			promptRef, _ = s.deps.Blobs.Put([]byte(forkGoal), "txt")
		}
		_ = s.deps.Store.CreateSubtask(store.Subtask{
			ID:        uuid.NewString(),
			SessionID: forkID,
			Ord:       len(forkPlan.PreservedSubtasks),
			SpecID:    fmt.Sprintf("fork-%d", len(forkPlan.PreservedSubtasks)+1),
			Title:     "forked follow-up",
			PromptRef: promptRef,
			Worker:    worker,
			Status:    "pending",
		})
	}

	s.hub.Notify()
	staticResp := map[string]any{
		"ok":                 true,
		"session_id":         forkID,
		"parent_session_id":  srcID,
		"forked_from":        srcID,
		"through_spec_id":    forkPlan.ThroughSpecID,
		"subtask_id":         forkPlan.MatchedSubtaskID,
		"preserved_subtasks": forkPlan.PreservedItems,
		"rerun_subtasks":     forkPlan.RerunItems,
		"recovered_subtasks": len(forkPlan.PriorOutcomes),
		"rerun_goal":         forkGoal,
		"worker":             worker,
		"status":             "pending",
		"resume_cmd":         "uta run --resume-session " + shortID(forkID),
	}
	if !req.StatePatches.IsEmpty() {
		staticResp["state_patches"] = req.StatePatches
		staticResp["patch_records"] = allPatchRecords
	}
	if len(pauseBefore) > 0 {
		staticResp["pause_before"] = pauseBefore
	}
	writeJSONRedacted(w, http.StatusOK, staticResp)
}
