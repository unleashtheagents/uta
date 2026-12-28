package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/acp"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/limits"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func registerWebAPIRoutes(mux *http.ServeMux, app *App, hub *webNotifyHub, ledgerCache *webLedgerCache) {
	mux.HandleFunc("GET /api/cost", func(w http.ResponseWriter, r *http.Request) {
		handleWebCost(w, r, app)
	})
	mux.HandleFunc("GET /api/ledger/verify", func(w http.ResponseWriter, r *http.Request) {
		handleWebLedgerVerify(w, r, app, ledgerCache)
	})
	mux.HandleFunc("GET /api/memory/facts", func(w http.ResponseWriter, r *http.Request) {
		handleWebMemoryFacts(w, r, app)
	})
	mux.HandleFunc("POST /api/memory/facts/{id}/supersede", func(w http.ResponseWriter, r *http.Request) {
		handleWebMemorySupersede(w, r, app, hub)
	})
	mux.HandleFunc("DELETE /api/memory/facts/{id}", func(w http.ResponseWriter, r *http.Request) {
		handleWebMemoryDelete(w, r, app, hub)
	})
	mux.HandleFunc("GET /api/whiteboard", func(w http.ResponseWriter, r *http.Request) {
		handleWebWhiteboardList(w, r, app)
	})
	mux.HandleFunc("PUT /api/whiteboard/{key}", func(w http.ResponseWriter, r *http.Request) {
		handleWebWhiteboardPut(w, r, app, hub)
	})
	mux.HandleFunc("GET /api/sessions/graph", func(w http.ResponseWriter, r *http.Request) {
		handleWebSessionGraph(w, r, app)
	})
	mux.HandleFunc("GET /api/ideas", func(w http.ResponseWriter, r *http.Request) {
		handleWebIdeas(w, r, app)
	})
	mux.HandleFunc("GET /api/mcp/schema", func(w http.ResponseWriter, r *http.Request) {
		handleWebMCPSchema(w, r, app)
	})
	mux.HandleFunc("GET /api/acp/config", func(w http.ResponseWriter, r *http.Request) {
		handleWebACPConfig(w, r)
	})
}

type webCostAggregate struct {
	Key       string `json:"key"`
	Calls     int    `json:"calls"`
	TokensIn  int64  `json:"tokens_in"`
	TokensOut int64  `json:"tokens_out"`
	USDCents  int64  `json:"usd_cents"`
}

type webCostTopSession struct {
	SessionID string `json:"session_id"`
	Goal      string `json:"goal"`
	ModeName  string `json:"mode_name,omitempty"`
	Worker    string `json:"worker"`
	Calls     int    `json:"calls"`
	TokensIn  int64  `json:"tokens_in"`
	TokensOut int64  `json:"tokens_out"`
	USDCents  int64  `json:"usd_cents"`
}

type webBudgetProviderStatus struct {
	Provider      string  `json:"provider"`
	DailyUSD      float64 `json:"daily_usd,omitempty"`
	MonthlyUSD    float64 `json:"monthly_usd,omitempty"`
	DailyTokens   int64   `json:"daily_tokens,omitempty"`
	MonthlyTokens int64   `json:"monthly_tokens,omitempty"`
	DayUSDCents   int64   `json:"day_usd_cents"`
	MonthUSDCents int64   `json:"month_usd_cents"`
	DayTokens     int64   `json:"day_tokens"`
	MonthTokens   int64   `json:"month_tokens"`
	Exceeded      string  `json:"exceeded,omitempty"`
}

func handleWebCost(w http.ResponseWriter, r *http.Request, app *App) {
	window := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("window")))
	if window == "" {
		window = "24h"
	}
	var dur time.Duration
	switch window {
	case "24h":
		dur = 24 * time.Hour
	case "7d":
		dur = 7 * 24 * time.Hour
	case "30d":
		dur = 30 * 24 * time.Hour
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid window (want 24h, 7d, or 30d)")
		return
	}
	modeFilter := strings.TrimSpace(r.URL.Query().Get("mode"))
	cutoff := time.Now().Add(-dur)

	buckets, err := app.Store.CostRollups(cutoff, modeFilter)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var totalCents, totalIn, totalOut int64
	modeMap := map[string]*webCostAggregate{}
	provMap := map[string]*webCostAggregate{}
	for _, b := range buckets {
		totalCents += b.USDCents
		totalIn += b.TokensIn
		totalOut += b.TokensOut

		mk := b.ModeName
		if mk == "" {
			mk = "(none)"
		}
		mEntry, ok := modeMap[mk]
		if !ok {
			mEntry = &webCostAggregate{Key: mk}
			modeMap[mk] = mEntry
		}
		mEntry.Calls += b.Calls
		mEntry.TokensIn += b.TokensIn
		mEntry.TokensOut += b.TokensOut
		mEntry.USDCents += b.USDCents

		pk := b.Provider
		if pk == "" {
			pk = "(unknown)"
		}
		pEntry, ok := provMap[pk]
		if !ok {
			pEntry = &webCostAggregate{Key: pk}
			provMap[pk] = pEntry
		}
		pEntry.Calls += b.Calls
		pEntry.TokensIn += b.TokensIn
		pEntry.TokensOut += b.TokensOut
		pEntry.USDCents += b.USDCents
	}

	sortAgg := func(m map[string]*webCostAggregate) []webCostAggregate {
		out := make([]webCostAggregate, 0, len(m))
		for _, v := range m {
			out = append(out, *v)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].USDCents != out[j].USDCents {
				return out[i].USDCents > out[j].USDCents
			}
			if (out[i].TokensIn + out[i].TokensOut) != (out[j].TokensIn + out[j].TokensOut) {
				return (out[i].TokensIn + out[i].TokensOut) > (out[j].TokensIn + out[j].TokensOut)
			}
			return out[i].Key < out[j].Key
		})
		return out
	}

	topSessions := queryTopCostSessions(app, cutoff, modeFilter, 10)
	budgetProviders := buildWebBudgetStatus(app.GlobalHome)

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"window":           window,
		"mode":             modeFilter,
		"total_usd_cents":  totalCents,
		"total_tokens_in":  totalIn,
		"total_tokens_out": totalOut,
		"by_mode":          sortAgg(modeMap),
		"by_provider":      sortAgg(provMap),
		"top_sessions":     topSessions,
		"budget": map[string]any{
			"providers": budgetProviders,
		},
	})
}

func queryTopCostSessions(app *App, cutoff time.Time, modeFilter string, limit int) []webCostTopSession {
	out := []webCostTopSession{}
	if app == nil || app.Store == nil || app.Store.DB == nil {
		return out
	}
	if limit <= 0 {
		limit = 10
	}
	q := `
SELECT
  s.id,
  s.goal,
  COALESCE(s.mode_name, '') AS mode_name,
  s.worker,
  COUNT(t.id) AS calls,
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
GROUP BY s.id, s.goal, mode_name, s.worker
ORDER BY usd_cents DESC, (tokens_in + tokens_out) DESC
LIMIT ?`
	args = append(args, limit)

	rows, err := app.Store.DB.Query(q, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var row webCostTopSession
		if err := rows.Scan(&row.SessionID, &row.Goal, &row.ModeName, &row.Worker, &row.Calls, &row.TokensIn, &row.TokensOut, &row.USDCents); err != nil {
			continue
		}
		out = append(out, row)
	}
	return out
}

func buildWebBudgetStatus(globalHome string) []webBudgetProviderStatus {
	out := []webBudgetProviderStatus{}
	if strings.TrimSpace(globalHome) == "" {
		return out
	}
	cfg, err := limits.Load(limits.File(globalHome))
	if err != nil {
		return out
	}
	led := &limits.Ledger{Path: limits.LedgerFile(globalHome)}
	seen := map[string]bool{}
	for name := range cfg.Providers {
		seen[name] = true
	}
	if ledgerProvs, perr := led.Providers(); perr == nil {
		for _, name := range ledgerProvs {
			seen[name] = true
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)

	guard := &limits.Guard{Config: cfg, Ledger: led}
	for _, name := range names {
		st, serr := guard.StatusFor(name)
		if serr != nil {
			continue
		}
		out = append(out, webBudgetProviderStatus{
			Provider:      name,
			DailyUSD:      st.Limit.DailyUSD,
			MonthlyUSD:    st.Limit.MonthlyUSD,
			DailyTokens:   st.Limit.DailyTokens,
			MonthlyTokens: st.Limit.MonthlyTokens,
			DayUSDCents:   st.Day.USDCents,
			MonthUSDCents: st.Month.USDCents,
			DayTokens:     st.Day.Tokens,
			MonthTokens:   st.Month.Tokens,
			Exceeded:      st.Exceeded(),
		})
	}
	return out
}

func handleWebLedgerVerify(w http.ResponseWriter, r *http.Request, app *App, ledgerCache *webLedgerCache) {
	sessionParam := strings.TrimSpace(r.URL.Query().Get("session"))
	if sessionParam == "" {
		writeJSONError(w, http.StatusBadRequest, "missing session query parameter")
		return
	}
	resolvedID, err := app.Store.ResolveSessionID(sessionParam)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	expect := strings.TrimSpace(r.URL.Query().Get("expect"))
	rep, err := verifyStoredSession(app.Store, resolvedID, expect)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ledgerCache.invalidate(resolvedID)
	writeJSONRedacted(w, http.StatusOK, rep)
}

func parseAsOfTime(raw string) (time.Time, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, true, nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.Add(24*time.Hour - time.Nanosecond), true, nil
	}
	return time.Time{}, false, fmt.Errorf("invalid as_of timestamp %q (use RFC3339 or YYYY-MM-DD)", raw)
}

func factValidAt(f memory.Fact, asOf time.Time) bool {
	if f.ValidFrom.After(asOf) {
		return false
	}
	if f.ValidUntil != nil && !f.ValidUntil.After(asOf) {
		return false
	}
	return true
}

func handleWebMemoryFacts(w http.ResponseWriter, r *http.Request, app *App) {
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	asOfRaw := strings.TrimSpace(r.URL.Query().Get("as_of"))
	asOf, hasAsOf, err := parseAsOfTime(asOfRaw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	includeHist := hasAsOf || r.URL.Query().Get("all") == "1" || r.URL.Query().Get("include_historical") == "1"

	mem := memory.NewFromEnv(app.Store.DB)
	facts := []memory.Fact{}
	if q != "" {
		hits, serr := mem.SearchHybridWithOptions(r.Context(), q, 50, memory.SearchOptions{
			IncludeHistorical: includeHist,
			SourceMode:        mode,
		})
		if serr != nil {
			writeJSONError(w, http.StatusInternalServerError, serr.Error())
			return
		}
		for _, h := range hits {
			if strings.HasPrefix(h.Document.Ref, "fact:") {
				idStr := strings.TrimPrefix(h.Document.Ref, "fact:")
				if fid, perr := strconv.ParseInt(idStr, 10, 64); perr == nil {
					if f, gerr := mem.Get(fid); gerr == nil {
						if !hasAsOf || factValidAt(f, asOf) {
							facts = append(facts, f)
						}
						continue
					}
				}
			}
			// Fallback when a RAG document has no matching fact ID (or vector/FTS hit).
			if h.Document.Body != "" {
				f := memory.Fact{
					SourceMode: h.Document.ModeName,
					Kind:       h.Document.Kind,
					Body:       h.Document.Body,
					CreatedAt:  h.Document.CreatedAt,
					ValidFrom:  h.Document.CreatedAt,
					Confidence: 1.0,
				}
				if !hasAsOf || factValidAt(f, asOf) {
					facts = append(facts, f)
				}
			}
		}
		if len(facts) == 0 {
			// Also check simple substring match over facts when FTS5 misses
			// partial terms or when historical rows are outside the active RAG index.
			all, lerr := mem.List(memory.ListOptions{
				IncludeHistorical: includeHist,
				SourceMode:        mode,
				Limit:             200,
			})
			if lerr == nil {
				loQ := strings.ToLower(q)
				for _, f := range all {
					if hasAsOf && !factValidAt(f, asOf) {
						continue
					}
					if strings.Contains(strings.ToLower(f.Body), loQ) || strings.Contains(strings.ToLower(strings.Join(f.Tags, " ")), loQ) {
						facts = append(facts, f)
					}
				}
			}
		}
	} else {
		list, lerr := mem.List(memory.ListOptions{
			IncludeHistorical: includeHist,
			SourceMode:        mode,
			Limit:             200,
		})
		if lerr != nil {
			writeJSONError(w, http.StatusInternalServerError, lerr.Error())
			return
		}
		for _, f := range list {
			if hasAsOf && !factValidAt(f, asOf) {
				continue
			}
			facts = append(facts, f)
		}
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"facts": facts,
		"mode":  mode,
		"as_of": asOfRaw,
		"query": q,
	})
}

func handleWebMemorySupersede(w http.ResponseWriter, r *http.Request, app *App, hub *webNotifyHub) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	oldID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || oldID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid fact id")
		return
	}
	var req struct {
		Body       string   `json:"body"`
		Reason     string   `json:"reason"`
		Kind       string   `json:"kind"`
		SourceMode string   `json:"mode"`
		Confidence float64  `json:"confidence"`
		Tags       []string `json:"tags"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		writeJSONError(w, http.StatusBadRequest, "body is required")
		return
	}
	cleanBody, _ := redact.String(body)
	cleanReason, _ := redact.String(strings.TrimSpace(req.Reason))

	mem := memory.NewFromEnv(app.Store.DB)
	newID, err := mem.Supersede(oldID, memory.Fact{
		Kind:       strings.TrimSpace(req.Kind),
		SourceMode: strings.TrimSpace(req.SourceMode),
		Body:       cleanBody,
		Confidence: req.Confidence,
		Tags:       req.Tags,
	})
	if err != nil {
		switch {
		case errors.Is(err, memory.ErrFactNotFound):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case strings.Contains(err.Error(), "already inactive"):
			writeJSONError(w, http.StatusConflict, err.Error())
		default:
			writeJSONError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	newFact, _ := mem.Get(newID)
	hub.notify()
	resp := map[string]any{
		"ok":     true,
		"old_id": oldID,
		"id":     newID,
		"fact":   newFact,
	}
	if cleanReason != "" {
		resp["reason"] = cleanReason
	}
	writeJSONRedacted(w, http.StatusOK, resp)
}

func handleWebMemoryDelete(w http.ResponseWriter, r *http.Request, app *App, hub *webNotifyHub) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid fact id")
		return
	}
	mem := memory.NewFromEnv(app.Store.DB)
	if err := mem.Forget(id); err != nil {
		if errors.Is(err, memory.ErrFactNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok": true,
		"id": id,
	})
}

func formatWhiteboardEntry(e whiteboard.Entry) map[string]any {
	row := map[string]any{
		"id":             e.ID,
		"key":            e.Key,
		"value_json":     e.ValueJSON,
		"author_mode":    e.AuthorMode,
		"author_session": e.AuthorSession,
		"ts":             e.Ts.UTC().Format(time.RFC3339Nano),
	}
	var parsed any
	if err := json.Unmarshal([]byte(e.ValueJSON), &parsed); err == nil {
		row["value"] = parsed
	}
	return row
}

func handleWebWhiteboardList(w http.ResponseWriter, r *http.Request, app *App) {
	wb := whiteboard.New(app.Store.DB)
	entries, err := wb.List(200)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, formatWhiteboardEntry(e))
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"entries": out,
	})
}

func handleWebWhiteboardPut(w http.ResponseWriter, r *http.Request, app *App, hub *webNotifyHub) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	key := strings.TrimSpace(r.PathValue("key"))
	if !isSafeHITLID(key) {
		writeJSONError(w, http.StatusBadRequest, "invalid whiteboard key")
		return
	}
	var req struct {
		Value      json.RawMessage `json:"value"`
		Note       string          `json:"note"`
		AuthorMode string          `json:"author_mode"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	trimmedVal := bytes.TrimSpace(req.Value)
	note := strings.TrimSpace(req.Note)
	if len(trimmedVal) == 0 && note == "" {
		writeJSONError(w, http.StatusBadRequest, "value or note is required")
		return
	}

	var valueJSON string
	if len(trimmedVal) == 0 {
		b, _ := json.Marshal(map[string]any{"note": note})
		valueJSON = string(b)
	} else {
		if !json.Valid(trimmedVal) {
			writeJSONError(w, http.StatusBadRequest, "value must be valid JSON")
			return
		}
		if note != "" {
			var obj map[string]any
			if err := json.Unmarshal(trimmedVal, &obj); err == nil && obj != nil {
				if _, exists := obj["note"]; !exists {
					obj["note"] = note
				}
				b, _ := json.Marshal(obj)
				valueJSON = string(b)
			} else {
				valueJSON = string(trimmedVal)
			}
		} else {
			valueJSON = string(trimmedVal)
		}
	}

	wb := whiteboard.New(app.Store.DB)
	entry := whiteboard.Entry{
		Key:        key,
		ValueJSON:  valueJSON,
		AuthorMode: firstNonEmptyStr(strings.TrimSpace(req.AuthorMode), "web"),
		Ts:         time.Now(),
	}
	id, err := wb.Set(entry)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	entry.ID = id
	hub.notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":    true,
		"entry": formatWhiteboardEntry(entry),
	})
}

type webGraphNode struct {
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

type webGraphEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

func handleWebSessionGraph(w http.ResponseWriter, r *http.Request, app *App) {
	sessionParam := strings.TrimSpace(r.URL.Query().Get("session"))
	if sessionParam == "" {
		writeJSONError(w, http.StatusBadRequest, "missing session query parameter")
		return
	}
	resolvedID, err := app.Store.ResolveSessionID(sessionParam)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	subs, err := app.Store.SubtaskListBySession(resolvedID, 0, 0)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	events, err := app.Store.ListEvents(resolvedID, 0, 0)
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
	nodes := make([]webGraphNode, 0, len(subs))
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
		nodes = append(nodes, webGraphNode{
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
	edges := []webGraphEdge{}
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
			edges = append(edges, webGraphEdge{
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

func handleWebIdeas(w http.ResponseWriter, r *http.Request, app *App) {
	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	board := improve.NewBoard(app.Store)
	ideas, err := board.List(improve.ListOptions{Limit: 500, Newest: true})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	prefix := normalizeTagPrefix("mode")
	out := make([]map[string]any, 0, len(ideas))
	for _, idea := range ideas {
		if idea == nil {
			continue
		}
		if mode != "" && !ideaMatchesMode(idea, prefix, mode) {
			continue
		}
		tags := idea.Tags
		if tags == nil {
			tags = []string{}
		}
		meta := idea.Meta
		if meta == nil {
			meta = map[string]any{}
		}
		out = append(out, map[string]any{
			"id":           idea.ID,
			"title":        idea.Title,
			"body":         idea.Body,
			"source":       idea.Source,
			"severity":     idea.Severity,
			"status":       idea.Status,
			"created_at":   idea.CreatedAt.UTC().Format(time.RFC3339Nano),
			"updated_at":   idea.UpdatedAt.UTC().Format(time.RFC3339Nano),
			"attempts":     idea.Attempts,
			"last_session": idea.LastSession,
			"last_error":   idea.LastError,
			"summary":      idea.Summary,
			"tags":         tags,
			"meta":         meta,
		})
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ideas": out,
		"mode":  mode,
	})
}

func handleWebMCPSchema(w http.ResponseWriter, r *http.Request, app *App) {
	srv := newConfiguredMCPServer(app)
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"resources/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"resources/templates/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"prompts/list"}`,
		"",
	}, "\n")
	var outBuf bytes.Buffer
	if err := srv.Serve(r.Context(), strings.NewReader(reqs), &outBuf); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	tools := []any{}
	resources := []any{}
	templates := []any{}
	prompts := []any{}

	sc := bufio.NewScanner(&outBuf)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var msg mcp.Message
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil || msg.Error != nil {
			continue
		}
		var id int
		if err := json.Unmarshal(msg.ID, &id); err != nil {
			continue
		}
		switch id {
		case 1:
			var body struct {
				Tools []any `json:"tools"`
			}
			if json.Unmarshal(msg.Result, &body) == nil && body.Tools != nil {
				tools = body.Tools
			}
		case 2:
			var body struct {
				Resources []any `json:"resources"`
			}
			if json.Unmarshal(msg.Result, &body) == nil && body.Resources != nil {
				resources = body.Resources
			}
		case 3:
			var body struct {
				ResourceTemplates []any `json:"resourceTemplates"`
			}
			if json.Unmarshal(msg.Result, &body) == nil && body.ResourceTemplates != nil {
				templates = body.ResourceTemplates
			}
		case 4:
			var body struct {
				Prompts []any `json:"prompts"`
			}
			if json.Unmarshal(msg.Result, &body) == nil && body.Prompts != nil {
				prompts = body.Prompts
			}
		}
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"protocol_version":   mcp.ProtocolVersion,
		"tools":              tools,
		"resources":          resources,
		"resource_templates": templates,
		"prompts":            prompts,
	})
}

func handleWebACPConfig(w http.ResponseWriter, _ *http.Request) {
	clients := map[string]json.RawMessage{}
	for _, name := range []string{"zed", "jetbrains", "neovim"} {
		if snippet, ok := acpConfigSnippet(name); ok {
			clients[name] = json.RawMessage(snippet)
		}
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"command":          "uta",
		"args":             []string{"serve", "--acp"},
		"protocol_version": acp.DefaultProtocolVersion,
		"clients":          clients,
	})
}
