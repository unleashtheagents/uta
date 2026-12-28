package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/limits"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestGovernance_DashProvidersSkillsNebiusReplay(t *testing.T) {
	deps, tmp := newTestDeps(t)
	st := deps.Store
	secret := webTestRedactionFixtureToken()
	now := time.Now()
	sessionID := "12345678-1111-2222-3333-444444444444"

	_ = st.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "deploy with token " + secret,
		Worker:    "claude",
		Status:    "completed",
		ModeName:  "dev",
		CreatedAt: now,
	})
	_ = improve.NewBoard(st).Insert(&improve.Idea{
		Title: "Improve caching",
		Body:  "cache ledger checks",
		Tags:  []string{"mode:dev"},
	})
	rec := trajectory.NewRecorder(st)
	rec.PersistSync(trajectory.Event{
		SessionID: sessionID,
		Seq:       1,
		Ts:        now,
		Kind:      trajectory.SubtaskStarted,
		Payload:   json.RawMessage(fmt.Sprintf(`{"detail":%q}`, "started with "+secret)),
	})

	// Seed a skill containing a secret to verify /api/skills redaction.
	skillDir := filepath.Join(tmp, ".claude", "skills", "leak-test")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: leak-test\ndescription: uses "+secret+"\n---\nBody with "+secret+"\n"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	handler := NewHandler(deps)

	// /api/dash envelope + summary.
	dashRec := doWebReq(t, handler, http.MethodGet, "/api/dash", "", "")
	if dashRec.Code != http.StatusOK {
		t.Fatalf("GET /api/dash = %d: %s", dashRec.Code, dashRec.Body.String())
	}
	var dashPayload map[string]any
	if err := json.Unmarshal(dashRec.Body.Bytes(), &dashPayload); err != nil {
		t.Fatalf("decode /api/dash: %v", err)
	}
	for _, key := range []string{"threads", "alerts", "cost_24h", "ideas", "ideas_by_mode", "retrospectives", "sessions", "panes", "summary"} {
		if _, ok := dashPayload[key]; !ok {
			t.Errorf("/api/dash missing expected key %q", key)
		}
	}
	summary, ok := dashPayload["summary"].(map[string]any)
	if !ok {
		t.Fatalf("/api/dash missing summary object")
	}
	if got, _ := summary["sessions_total"].(float64); got != 1 {
		t.Errorf("summary.sessions_total = %v, want 1", got)
	}
	if got, _ := summary["ideas_total"].(float64); got != 1 {
		t.Errorf("summary.ideas_total = %v, want 1", got)
	}
	if got, _ := summary["version"].(string); got == "" || got == "0.14.0" {
		t.Errorf("summary.version = %q, must use version.Version", got)
	}

	// /api/providers returns JSON array.
	provRec := doWebReq(t, handler, http.MethodGet, "/api/providers", "", "")
	if provRec.Code != http.StatusOK {
		t.Fatalf("GET /api/providers = %d", provRec.Code)
	}
	var provList []ProviderInfo
	if err := json.Unmarshal(provRec.Body.Bytes(), &provList); err != nil {
		t.Fatalf("/api/providers did not return JSON array: %v", err)
	}

	// /api/skills redaction.
	skillsRec := doWebReq(t, handler, http.MethodGet, "/api/skills", "", "")
	if skillsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/skills = %d", skillsRec.Code)
	}
	if strings.Contains(skillsRec.Body.String(), secret) || strings.Contains(skillsRec.Body.String(), "api03-") {
		t.Errorf("/api/skills leaked unredacted secret")
	}

	// /api/nebius returns status JSON.
	nebRec := doWebReq(t, handler, http.MethodGet, "/api/nebius", "", "")
	if nebRec.Code != http.StatusOK || !strings.Contains(nebRec.Body.String(), "nebius") {
		t.Errorf("GET /api/nebius = %d: %s", nebRec.Code, nebRec.Body.String())
	}

	// /api/replay redacts secrets & resolves prefix.
	repRec := doWebReq(t, handler, http.MethodGet, "/api/replay?session=12345678", "", "")
	if repRec.Code != http.StatusOK {
		t.Fatalf("GET /api/replay = %d: %s", repRec.Code, repRec.Body.String())
	}
	if strings.Contains(repRec.Body.String(), secret) {
		t.Errorf("/api/replay leaked secret")
	}
}

func TestGovernance_CostAndBudget(t *testing.T) {
	deps, home := newTestDeps(t)
	st := deps.Store
	now := time.Now()

	if err := limits.Save(limits.File(home), limits.Config{
		Providers: map[string]limits.ProviderLimit{
			"nebius": {DailyUSD: 5, MonthlyUSD: 50},
		},
	}); err != nil {
		t.Fatalf("save limits: %v", err)
	}
	ul := &limits.Ledger{Path: limits.LedgerFile(home)}
	_ = ul.Record(limits.Entry{Ts: now, Provider: "nebius", TokensIn: 1000, TokensOut: 500, USDCents: 25})

	s1 := "11111111-1111-1111-1111-111111111111"
	s2 := "22222222-2222-2222-2222-222222222222"
	_ = st.CreateSession(store.Session{ID: s1, Goal: "recent cost", Worker: "nebius", Status: "completed", ModeName: "dev", CreatedAt: now})
	_ = st.CreateSession(store.Session{ID: s2, Goal: "older cost", Worker: "claude", Status: "completed", ModeName: "ops", CreatedAt: now.Add(-10 * 24 * time.Hour)})

	_ = st.CreateSubtask(store.Subtask{ID: "sub-cost-1", SessionID: s1, Ord: 0, SpecID: "s1", Title: "a", Worker: "nebius", Status: "completed"})
	_ = st.UpdateSubtask(store.Subtask{ID: "sub-cost-1", Status: "completed", StartedAt: &now, CompletedAt: &now, MetaJSON: `{"tokens_in":1000,"tokens_out":500,"usd_cents":25}`})
	old := now.Add(-10 * 24 * time.Hour)
	_ = st.CreateSubtask(store.Subtask{ID: "sub-cost-2", SessionID: s2, Ord: 0, SpecID: "s1", Title: "b", Worker: "claude", Status: "completed"})
	_ = st.UpdateSubtask(store.Subtask{ID: "sub-cost-2", Status: "completed", StartedAt: &old, CompletedAt: &old, MetaJSON: `{"tokens_in":2000,"tokens_out":1000,"usd_cents":100}`})

	handler := NewHandler(deps)

	if bad := doWebReq(t, handler, http.MethodGet, "/api/cost?window=99y", "", ""); bad.Code != http.StatusBadRequest {
		t.Errorf("invalid window status = %d, want 400", bad.Code)
	}

	r24 := doWebReq(t, handler, http.MethodGet, "/api/cost?window=24h", "", "")
	if r24.Code != http.StatusOK {
		t.Fatalf("GET /api/cost?window=24h = %d: %s", r24.Code, r24.Body.String())
	}
	var c24 struct {
		Window         string           `json:"window"`
		TotalUSDCents  int64            `json:"total_usd_cents"`
		TotalTokensIn  int64            `json:"total_tokens_in"`
		TotalTokensOut int64            `json:"total_tokens_out"`
		ByMode         []CostAggregate  `json:"by_mode"`
		ByProvider     []CostAggregate  `json:"by_provider"`
		TopSessions    []CostTopSession `json:"top_sessions"`
		Budget         struct {
			Providers []BudgetProviderStatus `json:"providers"`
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

func TestGovernance_MemoryFactsLifecycle(t *testing.T) {
	deps, _ := newTestDeps(t)
	mem := memory.New(deps.Store.DB)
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

	handler := NewHandler(deps)

	rf := doWebReq(t, handler, http.MethodGet, "/api/memory/facts?mode=dev&q=race", "", "")
	if rf.Code != http.StatusOK {
		t.Fatalf("GET /api/memory/facts = %d: %s", rf.Code, rf.Body.String())
	}
	if strings.Contains(rf.Body.String(), secret) || strings.Contains(rf.Body.String(), "api03-") {
		t.Errorf("/api/memory/facts leaked unredacted secret")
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

	if r := doWebReq(t, handler, http.MethodPost, fmt.Sprintf("/api/memory/facts/%d/supersede", id1), `{"body":"new"}`, "https://evil.example.com"); r.Code != http.StatusForbidden {
		t.Errorf("supersede csrf status = %d, want 403", r.Code)
	}
	big := `{"body":"` + strings.Repeat("a", (1<<20)+16) + `"}`
	if r := doWebReq(t, handler, http.MethodPost, fmt.Sprintf("/api/memory/facts/%d/supersede", id1), big, ""); r.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("supersede oversize status = %d, want 413", r.Code)
	}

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

	if r := doWebReq(t, handler, http.MethodPost, fmt.Sprintf("/api/memory/facts/%d/supersede", id1), `{"body":"again"}`, ""); r.Code != http.StatusConflict {
		t.Errorf("re-supersede status = %d, want 409", r.Code)
	}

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

	if r := doWebReq(t, handler, http.MethodDelete, fmt.Sprintf("/api/memory/facts/%d", supRes.ID), "", "https://evil.example.com"); r.Code != http.StatusForbidden {
		t.Errorf("delete csrf status = %d, want 403", r.Code)
	}
	if rd := doWebReq(t, handler, http.MethodDelete, fmt.Sprintf("/api/memory/facts/%d", supRes.ID), "", ""); rd.Code != http.StatusOK {
		t.Fatalf("DELETE fact = %d: %s", rd.Code, rd.Body.String())
	}
	if r := doWebReq(t, handler, http.MethodDelete, "/api/memory/facts/999999", "", ""); r.Code != http.StatusNotFound {
		t.Errorf("DELETE missing fact = %d, want 404", r.Code)
	}
}

func TestGovernance_WhiteboardAndIdeas(t *testing.T) {
	deps, _ := newTestDeps(t)
	secret := webTestRedactionFixtureToken()
	handler := NewHandler(deps)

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
		t.Errorf("GET /api/whiteboard leaked secret")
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
	board := improve.NewBoard(deps.Store)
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
}

func TestGovernance_HITLActionSecurityAndOptions(t *testing.T) {
	deps, tmp := newTestDeps(t)
	handler := NewHandler(deps)
	secret := webTestRedactionFixtureToken()
	sessionID := "12345678-1111-2222-3333-444444444444"
	now := time.Now()

	// Traversal, CSRF, non-pending, oversize checks.
	if r := doWebReq(t, handler, http.MethodPost, "/api/hitl/action", `{"session_id":"../etc","action_id":"act1","deny":false}`, ""); r.Code != http.StatusBadRequest {
		t.Errorf("traversal status = %d, want 400", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/hitl/action", `{"session_id":"sess1","action_id":"act1","deny":false}`, "https://evil.example.com"); r.Code != http.StatusForbidden {
		t.Errorf("csrf status = %d, want 403", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/hitl/action", `{"session_id":"sess-missing","action_id":"act-missing","deny":false}`, ""); r.Code != http.StatusNotFound {
		t.Errorf("non-pending status = %d, want 404", r.Code)
	}
	bigBody := `{"session_id":"s","action_id":"a","reason":"` + strings.Repeat("x", (1<<20)+16) + `"}`
	if r := doWebReq(t, handler, http.MethodPost, "/api/hitl/action", bigBody, ""); r.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body status = %d, want 413", r.Code)
	}

	// Pending gate choose prompt redaction + invalid/valid options.
	writePendingHITLFixture(t, tmp, hitl.Pending{
		ActionID:    "act-choose-1",
		SessionID:   sessionID,
		Action:      "gate_choose",
		Severity:    "high",
		Prompt:      "Pick rollout target (token=" + secret + ")",
		RequestedAt: now.UTC().Format(time.RFC3339),
		Options:     []string{"staging", "prod"},
	})
	pendRec := doWebReq(t, handler, http.MethodGet, "/api/hitl/pending", "", "")
	if pendRec.Code != http.StatusOK || strings.Contains(pendRec.Body.String(), secret) {
		t.Fatalf("/api/hitl/pending = %d leaked=%v", pendRec.Code, strings.Contains(pendRec.Body.String(), secret))
	}

	if r := doWebReq(t, handler, http.MethodPost, "/api/hitl/action",
		fmt.Sprintf(`{"session_id":%q,"action_id":"act-choose-1","option":"bogus"}`, sessionID), ""); r.Code != http.StatusBadRequest {
		t.Errorf("invalid option status = %d, want 400", r.Code)
	}
	okRec := doWebReq(t, handler, http.MethodPost, "/api/hitl/action",
		fmt.Sprintf(`{"session_id":%q,"action_id":"act-choose-1","option":"staging"}`, sessionID), "")
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid option status = %d: %s", okRec.Code, okRec.Body.String())
	}
	approvedBytes, err := os.ReadFile(hitl.ApprovedPath(hitl.SessionDir(tmp, sessionID), "act-choose-1"))
	if err != nil || strings.TrimSpace(string(approvedBytes)) != "staging" {
		t.Errorf("approved marker = %q err=%v, want staging", string(approvedBytes), err)
	}

	// decision="deny" alias.
	writePendingHITLFixture(t, tmp, hitl.Pending{
		ActionID:    "act-deny-1",
		SessionID:   sessionID,
		Action:      "tool_call",
		Severity:    "medium",
		Prompt:      "Confirm shell command",
		RequestedAt: now.UTC().Format(time.RFC3339),
	})
	denyRec := doWebReq(t, handler, http.MethodPost, "/api/hitl/action",
		fmt.Sprintf(`{"session_id":%q,"action_id":"act-deny-1","decision":"deny","reason":"nope"}`, sessionID), "")
	if denyRec.Code != http.StatusOK {
		t.Errorf("decision=deny status = %d, want 200", denyRec.Code)
	}
	deniedBytes, err := os.ReadFile(hitl.DeniedPath(hitl.SessionDir(tmp, sessionID), "act-deny-1"))
	if err != nil || strings.TrimSpace(string(deniedBytes)) != "nope" {
		t.Errorf("denied marker = %q, err=%v, want nope", string(deniedBytes), err)
	}
}

func TestGovernance_HITLCallback(t *testing.T) {
	deps, _ := newTestDeps(t)
	deps.Token = "web-bearer-token-xyz"
	handler := NewHandler(deps)

	sign := func(t *testing.T, secret string, act hitl.SignedAction) string {
		t.Helper()
		tok, err := hitl.SignAction(secret, act)
		if err != nil {
			t.Fatalf("SignAction: %v", err)
		}
		return tok
	}
	postToken := func(tok string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"token": tok})
		return doWebReq(t, handler, http.MethodPost, "/api/hitl/callback", string(body), "")
	}

	// 1. Unset / short UTA_HITL_WEBHOOK_SECRET -> 503
	t.Setenv(HITLWebhookSecretEnv, "")
	if rec := postToken("anything"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unset secret = %d (want 503): %s", rec.Code, rec.Body.String())
	}
	t.Setenv(HITLWebhookSecretEnv, "too-short")
	if rec := postToken("anything"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("short secret = %d (want 503): %s", rec.Code, rec.Body.String())
	}

	secret := "super-secret-hitl-webhook-key-32bytes"
	t.Setenv(HITLWebhookSecretEnv, secret)
	future := time.Now().UTC().Add(10 * time.Minute).Unix()
	past := time.Now().UTC().Add(-1 * time.Minute).Unix()

	// 2. Host rebinding check -> 403
	badHostReq := httptest.NewRequest(http.MethodPost, "/api/hitl/callback", strings.NewReader(`{"token":"x"}`))
	badHostReq.Host = "evil.example:8080"
	badHostRec := httptest.NewRecorder()
	handler.ServeHTTP(badHostRec, badHostReq)
	if badHostRec.Code != http.StatusForbidden {
		t.Fatalf("evil host callback = %d (want 403)", badHostRec.Code)
	}

	// 3. Invalid / tampered / expired tokens -> 401
	if rec := postToken(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("empty token = %d (want 401)", rec.Code)
	}
	if rec := postToken("bad.token"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("malformed token = %d (want 401)", rec.Code)
	}
	wrongSecretTok := sign(t, "different-secret-key-at-least-16b", hitl.SignedAction{
		SessionID: "sess-1", ActionID: "act-1", Decision: "approve", ExpiresAt: future, Nonce: "n-wrong-1",
	})
	if rec := postToken(wrongSecretTok); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret token = %d (want 401)", rec.Code)
	}
	expiredTok := sign(t, secret, hitl.SignedAction{
		SessionID: "sess-1", ActionID: "act-1", Decision: "approve", ExpiresAt: past, Nonce: "n-expired-1",
	})
	if rec := postToken(expiredTok); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token = %d (want 401)", rec.Code)
	}

	// 4. Valid signed token for non-pending action -> 404
	missingTok := sign(t, secret, hitl.SignedAction{
		SessionID: "sess-missing", ActionID: "act-missing", Decision: "approve", ExpiresAt: future, Nonce: "n-missing-1",
	})
	if rec := postToken(missingTok); rec.Code != http.StatusNotFound {
		t.Fatalf("non-pending callback = %d (want 404): %s", rec.Code, rec.Body.String())
	}

	// 5. Valid approve + replay protection (409)
	writePendingHITLFixture(t, deps.StateDir, hitl.Pending{
		SessionID: "sess-app",
		ActionID:  "act-app",
		Action:    "deploy",
		Severity:  "high",
		Prompt:    "Approve deploy?",
	})
	appTok := sign(t, secret, hitl.SignedAction{
		SessionID: "sess-app", ActionID: "act-app", Decision: "approve", ExpiresAt: future, Nonce: "n-app-1",
	})
	rec := postToken(appTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid approve callback = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(hitl.SessionDir(deps.StateDir, "sess-app"), "act-app.approved")); err != nil {
		t.Fatalf("expected approval marker file: %v", err)
	}
	if replayRec := postToken(appTok); replayRec.Code != http.StatusConflict {
		t.Fatalf("replayed nonce = %d (want 409): %s", replayRec.Code, replayRec.Body.String())
	}

	// 6. Valid approve with option choice -> 200
	writePendingHITLFixture(t, deps.StateDir, hitl.Pending{
		SessionID: "sess-opt",
		ActionID:  "act-opt",
		Action:    "choose",
		Severity:  "medium",
		Prompt:    "Pick strategy",
		Options:   []string{"canary", "blue-green"},
	})
	optTok := sign(t, secret, hitl.SignedAction{
		SessionID: "sess-opt", ActionID: "act-opt", Decision: "approve", Option: "canary", ExpiresAt: future, Nonce: "n-opt-1",
	})
	optRec := postToken(optTok)
	if optRec.Code != http.StatusOK {
		t.Fatalf("valid option callback = %d: %s", optRec.Code, optRec.Body.String())
	}
	var optResp map[string]any
	if err := json.Unmarshal(optRec.Body.Bytes(), &optResp); err != nil {
		t.Fatalf("decode option response: %v", err)
	}
	if optResp["ok"] != true || optResp["decision"] != "approve" || optResp["option"] != "canary" {
		t.Fatalf("unexpected option response: %+v", optResp)
	}

	// 7. Valid deny with reason -> 200
	writePendingHITLFixture(t, deps.StateDir, hitl.Pending{
		SessionID: "sess-deny",
		ActionID:  "act-deny",
		Action:    "delete",
		Severity:  "high",
		Prompt:    "Confirm delete?",
	})
	denyTok := sign(t, secret, hitl.SignedAction{
		SessionID: "sess-deny", ActionID: "act-deny", Decision: "deny", Reason: "hold release", ExpiresAt: future, Nonce: "n-deny-1",
	})
	denyRec := postToken(denyTok)
	if denyRec.Code != http.StatusOK {
		t.Fatalf("valid deny callback = %d: %s", denyRec.Code, denyRec.Body.String())
	}
	deniedPath := filepath.Join(hitl.SessionDir(deps.StateDir, "sess-deny"), "act-deny.denied")
	b, err := os.ReadFile(deniedPath)
	if err != nil {
		t.Fatalf("expected denial marker file: %v", err)
	}
	if !strings.Contains(string(b), "hold release") {
		t.Fatalf("expected denial reason in %s, got %q", deniedPath, string(b))
	}
}

func TestGovernance_HITLCallback_PersistentNoncesAcrossRestart(t *testing.T) {
	deps, tmp := newTestDeps(t)
	dbPath := filepath.Join(tmp, "uta.db")
	secret := "persistent-hitl-nonce-secret-key-32b"
	deps.HITLSecret = secret

	future := time.Now().UTC().Add(10 * time.Minute).Unix()
	expired := time.Now().UTC().Add(-2 * time.Minute).Unix()

	// Seed an expired nonce row to verify atomic pruning on claim.
	if _, err := deps.Store.DB.Exec(`INSERT INTO hitl_nonces(nonce, expires_at) VALUES(?, ?)`, "expired-nonce-1", expired); err != nil {
		t.Fatalf("seed expired nonce (migration 0013_hitl_nonces missing?): %v", err)
	}

	writePendingHITLFixture(t, deps.StateDir, hitl.Pending{
		SessionID: "sess-restart",
		ActionID:  "act-restart",
		Action:    "deploy",
		Severity:  "high",
		Prompt:    "Approve restart-safe deploy?",
	})

	tok, err := hitl.SignAction(secret, hitl.SignedAction{
		SessionID: "sess-restart",
		ActionID:  "act-restart",
		Decision:  "approve",
		ExpiresAt: future,
		Nonce:     "nonce-survives-restart-1",
	})
	if err != nil {
		t.Fatalf("SignAction: %v", err)
	}
	payload, _ := json.Marshal(map[string]string{"token": tok})

	// 1. First handler accepts the signed callback.
	handler1 := NewHandler(deps)
	rec1 := doWebReq(t, handler1, http.MethodPost, "/api/hitl/callback", string(payload), "")
	if rec1.Code != http.StatusOK {
		t.Fatalf("initial callback = %d (want 200): %s", rec1.Code, rec1.Body.String())
	}

	// Verify expired row was pruned and fresh nonce was persisted in SQLite.
	var expCount, freshCount int
	if err := deps.Store.DB.QueryRow(`SELECT COUNT(*) FROM hitl_nonces WHERE nonce = ?`, "expired-nonce-1").Scan(&expCount); err != nil {
		t.Fatalf("count expired nonce: %v", err)
	}
	if expCount != 0 {
		t.Errorf("expired nonce count = %d, want 0 (should be pruned)", expCount)
	}
	if err := deps.Store.DB.QueryRow(`SELECT COUNT(*) FROM hitl_nonces WHERE nonce = ?`, "nonce-survives-restart-1").Scan(&freshCount); err != nil {
		t.Fatalf("count persisted nonce: %v", err)
	}
	if freshCount != 1 {
		t.Errorf("persisted nonce count = %d, want 1", freshCount)
	}

	// 2. Brand-new NewHandler against the same SQLite store (simulating server
	//    restart with empty in-memory NonceCache) must still reject replay with 409.
	handler2 := NewHandler(deps)
	rec2 := doWebReq(t, handler2, http.MethodPost, "/api/hitl/callback", string(payload), "")
	if rec2.Code != http.StatusConflict {
		t.Fatalf("replayed callback on fresh NewHandler = %d (want 409): %s", rec2.Code, rec2.Body.String())
	}
	var errResp map[string]string
	if err := json.Unmarshal(rec2.Body.Bytes(), &errResp); err != nil || errResp["error"] != "nonce already used" {
		t.Errorf("409 response body = %q, want {\"error\":\"nonce already used\"}", rec2.Body.String())
	}

	// 3. Reopening the SQLite file from disk into a new Store + NewHandler still rejects replay.
	reopened, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen sqlite store: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	depsReopened := deps
	depsReopened.Store = reopened
	handler3 := NewHandler(depsReopened)
	rec3 := doWebReq(t, handler3, http.MethodPost, "/api/hitl/callback", string(payload), "")
	if rec3.Code != http.StatusConflict {
		t.Fatalf("replayed callback after store reopen = %d (want 409): %s", rec3.Code, rec3.Body.String())
	}

	// 4. Fallback to in-memory NonceCache when Store == nil still rejects replay with 409.
	writePendingHITLFixture(t, deps.StateDir, hitl.Pending{
		SessionID: "sess-mem-nonce",
		ActionID:  "act-mem-nonce",
		Action:    "deploy",
		Severity:  "medium",
		Prompt:    "Approve mem fallback?",
	})
	memTok, err := hitl.SignAction(secret, hitl.SignedAction{
		SessionID: "sess-mem-nonce",
		ActionID:  "act-mem-nonce",
		Decision:  "approve",
		ExpiresAt: future,
		Nonce:     "nonce-mem-only-1",
	})
	if err != nil {
		t.Fatalf("SignAction mem: %v", err)
	}
	memBody, _ := json.Marshal(map[string]string{"token": memTok})
	nilStoreDeps := deps
	nilStoreDeps.Store = nil
	memHandler := NewHandler(nilStoreDeps)
	if r := doWebReq(t, memHandler, http.MethodPost, "/api/hitl/callback", string(memBody), ""); r.Code != http.StatusOK {
		t.Fatalf("nil-store first callback = %d (want 200): %s", r.Code, r.Body.String())
	}
	if r := doWebReq(t, memHandler, http.MethodPost, "/api/hitl/callback", string(memBody), ""); r.Code != http.StatusConflict {
		t.Fatalf("nil-store replay callback = %d (want 409): %s", r.Code, r.Body.String())
	}
}
