package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/limits"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func doWebReq(t *testing.T, handler http.Handler, method, target, body, origin string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:8080"+target, rdr)
	req.Host = "127.0.0.1:8080"
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestWebAPI_CostAndBudget(t *testing.T) {
	app, home := newTestWebApp(t)
	st := app.Store
	now := time.Now()

	// Seed limits.yaml + usage ledger.
	if err := limits.Save(limits.File(home), limits.Config{
		Providers: map[string]limits.ProviderLimit{
			"nebius": {DailyUSD: 5, MonthlyUSD: 50},
		},
	}); err != nil {
		t.Fatalf("save limits: %v", err)
	}
	ul := &limits.Ledger{Path: limits.LedgerFile(home)}
	_ = ul.Record(limits.Entry{Ts: now, Provider: "nebius", TokensIn: 1000, TokensOut: 500, USDCents: 25})

	// Seed two sessions with subtask costs in 24h and 10d windows.
	s1 := "11111111-1111-1111-1111-111111111111"
	s2 := "22222222-2222-2222-2222-222222222222"
	_ = st.CreateSession(store.Session{ID: s1, Goal: "recent cost", Worker: "nebius", Status: "completed", ModeName: "dev", CreatedAt: now})
	_ = st.CreateSession(store.Session{ID: s2, Goal: "older cost", Worker: "claude", Status: "completed", ModeName: "ops", CreatedAt: now.Add(-10 * 24 * time.Hour)})

	_ = st.CreateSubtask(store.Subtask{ID: "sub-cost-1", SessionID: s1, Ord: 0, SpecID: "s1", Title: "a", Worker: "nebius", Status: "completed"})
	_ = st.UpdateSubtask(store.Subtask{ID: "sub-cost-1", Status: "completed", StartedAt: &now, CompletedAt: &now, MetaJSON: `{"tokens_in":1000,"tokens_out":500,"usd_cents":25}`})
	old := now.Add(-10 * 24 * time.Hour)
	_ = st.CreateSubtask(store.Subtask{ID: "sub-cost-2", SessionID: s2, Ord: 0, SpecID: "s1", Title: "b", Worker: "claude", Status: "completed"})
	_ = st.UpdateSubtask(store.Subtask{ID: "sub-cost-2", Status: "completed", StartedAt: &old, CompletedAt: &old, MetaJSON: `{"tokens_in":2000,"tokens_out":1000,"usd_cents":100}`})

	var errBuf strings.Builder
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "")

	bad := doWebReq(t, handler, http.MethodGet, "/api/cost?window=99y", "", "")
	if bad.Code != http.StatusBadRequest {
		t.Errorf("invalid window status = %d, want 400", bad.Code)
	}

	r24 := doWebReq(t, handler, http.MethodGet, "/api/cost?window=24h", "", "")
	if r24.Code != http.StatusOK {
		t.Fatalf("GET /api/cost?window=24h = %d: %s", r24.Code, r24.Body.String())
	}
	var c24 struct {
		Window         string              `json:"window"`
		TotalUSDCents  int64               `json:"total_usd_cents"`
		TotalTokensIn  int64               `json:"total_tokens_in"`
		TotalTokensOut int64               `json:"total_tokens_out"`
		ByMode         []webCostAggregate  `json:"by_mode"`
		ByProvider     []webCostAggregate  `json:"by_provider"`
		TopSessions    []webCostTopSession `json:"top_sessions"`
		Budget         struct {
			Providers []webBudgetProviderStatus `json:"providers"`
		} `json:"budget"`
	}
	if err := json.Unmarshal(r24.Body.Bytes(), &c24); err != nil {
		t.Fatalf("decode 24h cost: %v", err)
	}
	if c24.Window != "24h" || c24.TotalUSDCents != 25 || c24.TotalTokensIn != 1000 || c24.TotalTokensOut != 500 {
		t.Errorf("unexpected 24h totals: %+v", c24)
	}
	if len(c24.TopSessions) != 1 || c24.TopSessions[0].SessionID != s1 {
		t.Errorf("unexpected 24h top_sessions: %+v", c24.TopSessions)
	}
	if len(c24.Budget.Providers) != 1 || c24.Budget.Providers[0].Provider != "nebius" || c24.Budget.Providers[0].DailyUSD != 5 {
		t.Errorf("unexpected budget providers: %+v", c24.Budget.Providers)
	}

	r30 := doWebReq(t, handler, http.MethodGet, "/api/cost?window=30d", "", "")
	if r30.Code != http.StatusOK {
		t.Fatalf("GET /api/cost?window=30d = %d", r30.Code)
	}
	var c30 struct {
		TotalUSDCents int64 `json:"total_usd_cents"`
	}
	if err := json.Unmarshal(r30.Body.Bytes(), &c30); err != nil {
		t.Fatalf("decode 30d cost: %v", err)
	}
	if c30.TotalUSDCents != 125 {
		t.Errorf("30d total_usd_cents = %d, want 125", c30.TotalUSDCents)
	}
}

func TestWebAPI_LedgerVerifyAndGraph(t *testing.T) {
	app, _ := newTestWebApp(t)
	st := app.Store
	sid := "33333333-3333-3333-3333-444444444444"
	now := time.Now()
	if err := st.CreateSession(store.Session{ID: sid, Goal: "dag session", Worker: "claude", Status: "completed", CreatedAt: now}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	_ = st.CreateSubtask(store.Subtask{ID: "node-1", SessionID: sid, Ord: 0, SpecID: "s1", Title: "plan", Worker: "claude", Status: "completed"})
	_ = st.CreateSubtask(store.Subtask{ID: "node-2", SessionID: sid, Ord: 1, SpecID: "s2", Title: "build", Worker: "claude", Status: "completed"})
	rec := trajectory.NewRecorder(st)
	rec.PersistSync(trajectory.Event{
		SessionID: sid,
		Seq:       rec.AllocSeq(sid),
		Ts:        now,
		Kind:      trajectory.PlanProposed,
		Payload:   json.RawMessage(`{"subtasks":[{"id":"s1"},{"id":"s2","needs":["s1"]}]}`),
	})

	var errBuf strings.Builder
	handler, _, cache := newWebServerHandler(context.Background(), app, &errBuf, "")
	_, _ = buildWebSessionRowsCached(st, 20, cache)

	// Missing session -> 400.
	if r := doWebReq(t, handler, http.MethodGet, "/api/ledger/verify", "", ""); r.Code != http.StatusBadRequest {
		t.Errorf("missing session status = %d, want 400", r.Code)
	}
	// Unknown session -> 404.
	if r := doWebReq(t, handler, http.MethodGet, "/api/ledger/verify?session=deadbeef", "", ""); r.Code != http.StatusNotFound {
		t.Errorf("unknown session status = %d, want 404", r.Code)
	}

	// Verified ledger report.
	rv := doWebReq(t, handler, http.MethodGet, "/api/ledger/verify?session=33333333", "", "")
	if rv.Code != http.StatusOK {
		t.Fatalf("GET /api/ledger/verify = %d: %s", rv.Code, rv.Body.String())
	}
	var rep ledger.Report
	if err := json.Unmarshal(rv.Body.Bytes(), &rep); err != nil {
		t.Fatalf("decode ledger report: %v", err)
	}
	if rep.Status != ledger.StatusVerified || rep.Events != 1 {
		t.Errorf("unexpected ledger report: %+v", rep)
	}

	// Graph endpoint returns derived DAG nodes & edge.
	rg := doWebReq(t, handler, http.MethodGet, "/api/sessions/graph?session=33333333", "", "")
	if rg.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions/graph = %d: %s", rg.Code, rg.Body.String())
	}
	var graph struct {
		SessionID string         `json:"session_id"`
		Nodes     []webGraphNode `json:"nodes"`
		Edges     []webGraphEdge `json:"edges"`
	}
	if err := json.Unmarshal(rg.Body.Bytes(), &graph); err != nil {
		t.Fatalf("decode graph: %v", err)
	}
	if graph.SessionID != sid || len(graph.Nodes) != 2 || len(graph.Edges) != 1 {
		t.Errorf("unexpected graph: %+v", graph)
	}
	if len(graph.Edges) == 1 && (graph.Edges[0].From != "node-1" || graph.Edges[0].To != "node-2") {
		t.Errorf("unexpected edge: %+v", graph.Edges[0])
	}

	// Tamper payload and confirm /api/ledger/verify reports broken problems.
	_, _ = st.DB.Exec(`UPDATE trajectory_events SET payload_json = '{"tampered":true}' WHERE session_id = ?`, sid)
	rvBad := doWebReq(t, handler, http.MethodGet, "/api/ledger/verify?session=33333333", "", "")
	var repBad ledger.Report
	if err := json.Unmarshal(rvBad.Body.Bytes(), &repBad); err != nil {
		t.Fatalf("decode tampered ledger report: %v", err)
	}
	if repBad.Status != ledger.StatusBroken || len(repBad.Problems) == 0 {
		t.Errorf("expected broken ledger report with problems, got %+v", repBad)
	}
}

func TestWebAPI_MemoryFactsLifecycle(t *testing.T) {
	app, _ := newTestWebApp(t)
	mem := memory.New(app.Store.DB)
	secret := webTestRedactionFixtureToken()

	t1 := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	id1, err := mem.Write(memory.Fact{
		SourceMode: "dev",
		Kind:       "note",
		Body:       "Use go test -race with token " + secret,
		Tags:       []string{"testing", "go"},
		CreatedAt:  t1,
		ValidFrom:  t1,
	})
	if err != nil {
		t.Fatalf("write fact: %v", err)
	}

	var errBuf strings.Builder
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "")

	// List facts with redaction.
	rf := doWebReq(t, handler, http.MethodGet, "/api/memory/facts?mode=dev&q=race", "", "")
	if rf.Code != http.StatusOK {
		t.Fatalf("GET /api/memory/facts = %d: %s", rf.Code, rf.Body.String())
	}
	if strings.Contains(rf.Body.String(), secret) || strings.Contains(rf.Body.String(), "api03-") {
		t.Errorf("/api/memory/facts leaked unredacted secret: %s", rf.Body.String())
	}
	var listRes struct {
		Facts []memory.Fact `json:"facts"`
	}
	if err := json.Unmarshal(rf.Body.Bytes(), &listRes); err != nil {
		t.Fatalf("decode facts: %v", err)
	}
	if len(listRes.Facts) != 1 || listRes.Facts[0].ID != id1 {
		t.Errorf("unexpected facts list: %+v", listRes.Facts)
	}

	// CSRF guard on supersede.
	if r := doWebReq(t, handler, http.MethodPost, fmt.Sprintf("/api/memory/facts/%d/supersede", id1), `{"body":"new"}`, "https://evil.example.com"); r.Code != http.StatusForbidden {
		t.Errorf("supersede csrf status = %d, want 403", r.Code)
	}
	// Oversized body on supersede.
	big := `{"body":"` + strings.Repeat("a", (1<<20)+16) + `"}`
	if r := doWebReq(t, handler, http.MethodPost, fmt.Sprintf("/api/memory/facts/%d/supersede", id1), big, ""); r.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("supersede oversize status = %d, want 413", r.Code)
	}

	// Valid supersede.
	rs := doWebReq(t, handler, http.MethodPost, fmt.Sprintf("/api/memory/facts/%d/supersede", id1), `{"body":"Use go test -count=1 ./...","reason":"faster"}`, "")
	if rs.Code != http.StatusOK {
		t.Fatalf("POST supersede = %d: %s", rs.Code, rs.Body.String())
	}
	var supRes struct {
		OK    bool  `json:"ok"`
		OldID int64 `json:"old_id"`
		ID    int64 `json:"id"`
	}
	if err := json.Unmarshal(rs.Body.Bytes(), &supRes); err != nil {
		t.Fatalf("decode supersede: %v", err)
	}
	if !supRes.OK || supRes.OldID != id1 || supRes.ID == 0 || supRes.ID == id1 {
		t.Errorf("unexpected supersede result: %+v", supRes)
	}

	// Re-superseding inactive fact returns 409.
	if r := doWebReq(t, handler, http.MethodPost, fmt.Sprintf("/api/memory/facts/%d/supersede", id1), `{"body":"again"}`, ""); r.Code != http.StatusConflict {
		t.Errorf("re-supersede status = %d, want 409", r.Code)
	}

	// Bi-temporal as_of before supersession returns original fact only.
	asOf := t1.Add(time.Minute).Format(time.RFC3339)
	ras := doWebReq(t, handler, http.MethodGet, "/api/memory/facts?as_of="+asOf, "", "")
	if ras.Code != http.StatusOK {
		t.Fatalf("GET as_of = %d: %s", ras.Code, ras.Body.String())
	}
	var asOfRes struct {
		Facts []memory.Fact `json:"facts"`
	}
	if err := json.Unmarshal(ras.Body.Bytes(), &asOfRes); err != nil {
		t.Fatalf("decode as_of: %v", err)
	}
	if len(asOfRes.Facts) != 1 || asOfRes.Facts[0].ID != id1 {
		t.Errorf("as_of expected fact %d only, got %+v", id1, asOfRes.Facts)
	}

	// DELETE CSRF guard + happy path.
	if r := doWebReq(t, handler, http.MethodDelete, fmt.Sprintf("/api/memory/facts/%d", supRes.ID), "", "https://evil.example.com"); r.Code != http.StatusForbidden {
		t.Errorf("delete csrf status = %d, want 403", r.Code)
	}
	rd := doWebReq(t, handler, http.MethodDelete, fmt.Sprintf("/api/memory/facts/%d", supRes.ID), "", "")
	if rd.Code != http.StatusOK {
		t.Fatalf("DELETE fact = %d: %s", rd.Code, rd.Body.String())
	}
	if r := doWebReq(t, handler, http.MethodDelete, "/api/memory/facts/999999", "", ""); r.Code != http.StatusNotFound {
		t.Errorf("DELETE missing fact = %d, want 404", r.Code)
	}
}

func TestWebAPI_WhiteboardIdeasMCPAndACP(t *testing.T) {
	app, _ := newTestWebApp(t)
	secret := webTestRedactionFixtureToken()
	var errBuf strings.Builder
	handler, _, _ := newWebServerHandler(context.Background(), app, &errBuf, "")

	// Whiteboard security guards.
	if r := doWebReq(t, handler, http.MethodPut, "/api/whiteboard/blocker", `{"value":{"msg":"x"}}`, "https://evil.example.com"); r.Code != http.StatusForbidden {
		t.Errorf("whiteboard PUT csrf = %d, want 403", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPut, "/api/whiteboard/..bad", `{"value":{"msg":"x"}}`, ""); r.Code != http.StatusBadRequest {
		t.Errorf("whiteboard PUT traversal = %d, want 400", r.Code)
	}
	bigWB := `{"note":"` + strings.Repeat("z", (1<<20)+16) + `"}`
	if r := doWebReq(t, handler, http.MethodPut, "/api/whiteboard/blocker", bigWB, ""); r.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("whiteboard PUT oversize = %d, want 413", r.Code)
	}

	// Whiteboard PUT + redacted GET.
	rp := doWebReq(t, handler, http.MethodPut, "/api/whiteboard/blocker", fmt.Sprintf(`{"value":{"owner":"ops","secret":%q},"note":"waiting on CI"}`, secret), "")
	if rp.Code != http.StatusOK {
		t.Fatalf("PUT whiteboard = %d: %s", rp.Code, rp.Body.String())
	}
	rw := doWebReq(t, handler, http.MethodGet, "/api/whiteboard", "", "")
	if rw.Code != http.StatusOK {
		t.Fatalf("GET whiteboard = %d: %s", rw.Code, rw.Body.String())
	}
	if strings.Contains(rw.Body.String(), secret) || strings.Contains(rw.Body.String(), "api03-") {
		t.Errorf("GET /api/whiteboard leaked secret: %s", rw.Body.String())
	}
	var wbRes struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(rw.Body.Bytes(), &wbRes); err != nil {
		t.Fatalf("decode whiteboard: %v", err)
	}
	if len(wbRes.Entries) != 1 || wbRes.Entries[0]["key"] != "blocker" {
		t.Errorf("unexpected whiteboard entries: %+v", wbRes.Entries)
	}

	// Ideas endpoint with mode filter.
	board := improve.NewBoard(app.Store)
	_ = board.Insert(&improve.Idea{Title: "Dev idea", Tags: []string{"mode:dev"}})
	_ = board.Insert(&improve.Idea{Title: "Ops idea", Tags: []string{"mode:ops"}})
	ri := doWebReq(t, handler, http.MethodGet, "/api/ideas?mode=dev", "", "")
	if ri.Code != http.StatusOK {
		t.Fatalf("GET /api/ideas = %d: %s", ri.Code, ri.Body.String())
	}
	var ideasRes struct {
		Ideas []map[string]any `json:"ideas"`
	}
	if err := json.Unmarshal(ri.Body.Bytes(), &ideasRes); err != nil {
		t.Fatalf("decode ideas: %v", err)
	}
	if len(ideasRes.Ideas) != 1 || ideasRes.Ideas[0]["title"] != "Dev idea" {
		t.Errorf("unexpected filtered ideas: %+v", ideasRes.Ideas)
	}

	// MCP schema endpoint.
	rm := doWebReq(t, handler, http.MethodGet, "/api/mcp/schema", "", "")
	if rm.Code != http.StatusOK {
		t.Fatalf("GET /api/mcp/schema = %d: %s", rm.Code, rm.Body.String())
	}
	var mcpRes struct {
		ProtocolVersion string `json:"protocol_version"`
		Tools           []any  `json:"tools"`
		Resources       []any  `json:"resources"`
		Prompts         []any  `json:"prompts"`
	}
	if err := json.Unmarshal(rm.Body.Bytes(), &mcpRes); err != nil {
		t.Fatalf("decode mcp schema: %v", err)
	}
	if mcpRes.ProtocolVersion != mcp.ProtocolVersion || len(mcpRes.Tools) == 0 {
		t.Errorf("unexpected mcp schema: proto=%q tools=%d resources=%d prompts=%d",
			mcpRes.ProtocolVersion, len(mcpRes.Tools), len(mcpRes.Resources), len(mcpRes.Prompts))
	}

	// ACP config endpoint.
	ra := doWebReq(t, handler, http.MethodGet, "/api/acp/config", "", "")
	if ra.Code != http.StatusOK {
		t.Fatalf("GET /api/acp/config = %d: %s", ra.Code, ra.Body.String())
	}
	var acpRes struct {
		Command string                     `json:"command"`
		Args    []string                   `json:"args"`
		Clients map[string]json.RawMessage `json:"clients"`
	}
	if err := json.Unmarshal(ra.Body.Bytes(), &acpRes); err != nil {
		t.Fatalf("decode acp config: %v", err)
	}
	if acpRes.Command != "uta" || len(acpRes.Args) != 2 || acpRes.Args[1] != "--acp" {
		t.Errorf("unexpected acp command/args: %+v", acpRes)
	}
	for _, client := range []string{"zed", "jetbrains", "neovim"} {
		if len(acpRes.Clients[client]) == 0 {
			t.Errorf("missing ACP config snippet for %q", client)
		}
	}
}
