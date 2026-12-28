package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMissions_Check(t *testing.T) {
	deps, _ := newTestDeps(t)
	handler := NewHandler(deps)

	validSrc := `
agent fn greet(name: Text) -> Text
  costs <= 4k tokens
  prompt """
  Say hello to ${name}.
  """

mission hello_world {
  budget 20k tokens, $1, 5min
  let greeting = greet("world")
  emit greeting
}
`
	body, _ := json.Marshal(map[string]any{"source": validSrc, "name": "hello.steer"})
	rec := doWebReq(t, handler, http.MethodPost, "/api/missions/check", string(body), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid steer check = %d: %s", rec.Code, rec.Body.String())
	}
	var okResp struct {
		OK          bool        `json:"ok"`
		Valid       bool        `json:"valid"`
		Diagnostics []SteerDiag `json:"diagnostics"`
		Summary     string      `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &okResp); err != nil {
		t.Fatalf("decode valid check: %v", err)
	}
	if !okResp.OK || !okResp.Valid || len(okResp.Diagnostics) != 0 {
		t.Fatalf("expected clean valid result, got %+v", okResp)
	}

	// Semantic error: missing budget and unknown function call.
	semInvalidSrc := `
mission bad_mission {
  let x = nonexistent("a")
  emit x
}
`
	body, _ = json.Marshal(map[string]any{"source": semInvalidSrc, "name": "bad.steer"})
	rec = doWebReq(t, handler, http.MethodPost, "/api/missions/check", string(body), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("semantic invalid check = %d: %s", rec.Code, rec.Body.String())
	}
	var badResp struct {
		OK          bool        `json:"ok"`
		Valid       bool        `json:"valid"`
		Diagnostics []SteerDiag `json:"diagnostics"`
		Summary     string      `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &badResp); err != nil {
		t.Fatalf("decode semantic invalid check: %v", err)
	}
	if !badResp.OK || badResp.Valid || len(badResp.Diagnostics) == 0 {
		t.Fatalf("expected invalid semantic diagnostics, got %+v", badResp)
	}
	hasErr := false
	for _, d := range badResp.Diagnostics {
		if d.Severity == "error" && d.Line > 0 {
			hasErr = true
			break
		}
	}
	if !hasErr {
		t.Fatalf("expected error diagnostic with line number, got %+v", badResp.Diagnostics)
	}

	// Syntax error.
	synBody, _ := json.Marshal(map[string]any{"source": "mission broken { let x ="})
	rec = doWebReq(t, handler, http.MethodPost, "/api/missions/check", string(synBody), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("syntax invalid check = %d: %s", rec.Code, rec.Body.String())
	}
	var synResp struct {
		Valid       bool        `json:"valid"`
		Diagnostics []SteerDiag `json:"diagnostics"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &synResp); err != nil {
		t.Fatalf("decode syntax invalid check: %v", err)
	}
	if synResp.Valid || len(synResp.Diagnostics) != 1 || synResp.Diagnostics[0].Severity != "error" {
		t.Fatalf("expected 1 syntax error, got %+v", synResp)
	}

	// Empty source -> 400.
	rec = doWebReq(t, handler, http.MethodPost, "/api/missions/check", `{"source":"   "}`, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty source status = %d, want 400", rec.Code)
	}
}

func TestRuns_ActiveLaunchAndCancel(t *testing.T) {
	deps, _ := newTestDeps(t)
	runs := NewActiveRunRegistry()
	deps.ActiveRuns = runs
	handler := NewHandler(deps)

	// Empty initially.
	rec := doWebReq(t, handler, http.MethodGet, "/api/runs/active", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/runs/active = %d", rec.Code)
	}
	var emptyResp struct {
		Runs []ActiveRun `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyResp); err != nil {
		t.Fatalf("decode active runs: %v", err)
	}
	if emptyResp.Runs == nil || len(emptyResp.Runs) != 0 {
		t.Fatalf("expected non-nil empty runs array, got %+v", emptyResp.Runs)
	}

	// Cancel unknown -> 404 JSON.
	miss := doWebReq(t, handler, http.MethodPost, "/api/runs/unknown-session/cancel", `{}`, "")
	if miss.Code != http.StatusNotFound || !strings.Contains(miss.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("cancel unknown = %d (%s): %s", miss.Code, miss.Header().Get("Content-Type"), miss.Body.String())
	}

	// Register mock active run and cancel it.
	runCtx, cancelRun := context.WithCancel(context.Background())
	sid := "99999999-1111-2222-3333-444444444444"
	runs.Register(&ActiveRun{
		SessionID: sid,
		Goal:      "active test",
		Worker:    "nebius",
		Mode:      "dev",
		StartedAt: time.Now().UTC(),
		cancel:    cancelRun,
	})

	listRec := doWebReq(t, handler, http.MethodGet, "/api/runs/active", "", "")
	var listResp struct {
		Runs []ActiveRun `json:"runs"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	if len(listResp.Runs) != 1 || listResp.Runs[0].SessionID != sid || listResp.Runs[0].Mode != "dev" {
		t.Fatalf("expected registered active run, got %+v", listResp.Runs)
	}

	cancelRec := doWebReq(t, handler, http.MethodPost, "/api/runs/"+sid+"/cancel", `{}`, "")
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("cancel active run = %d: %s", cancelRec.Code, cancelRec.Body.String())
	}
	select {
	case <-runCtx.Done():
	default:
		t.Fatalf("expected registered run context to be cancelled")
	}

	// Launch validation: empty goal -> 400, no providers -> 503.
	emptyGoal := doWebReq(t, handler, http.MethodPost, "/api/runs", `{"goal":"  "}`, "")
	if emptyGoal.Code != http.StatusBadRequest {
		t.Fatalf("empty goal launch = %d, want 400", emptyGoal.Code)
	}
	noProv := doWebReq(t, handler, http.MethodPost, "/api/runs", `{"goal":"ship feature"}`, "")
	if noProv.Code != http.StatusServiceUnavailable {
		t.Fatalf("no provider launch = %d, want 503 (%s)", noProv.Code, noProv.Body.String())
	}
}

func TestRuns_SecurityCSRFHostTokenAnd404405(t *testing.T) {
	deps, _ := newTestDeps(t)
	deps.Token = "s3cr3t-tok"
	handler := NewHandler(deps)

	// Token required on runs endpoints.
	unauth := doWebReq(t, handler, http.MethodGet, "/api/runs/active", "", "")
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", unauth.Code)
	}

	doAuth := func(method, target, body, host, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8080"+target, strings.NewReader(body))
		req.Host = host
		req.Header.Set("Authorization", "Bearer s3cr3t-tok")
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

	// Host DNS-rebinding check.
	badHost := doAuth(http.MethodGet, "/api/worktrees", "", "evil.example:8080", "")
	if badHost.Code != http.StatusForbidden {
		t.Fatalf("evil host status = %d, want 403", badHost.Code)
	}

	// Cross-origin CSRF checks on mutating endpoints.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/runs", `{"goal":"hi"}`},
		{http.MethodPost, "/api/runs/abc/cancel", `{}`},
		{http.MethodPost, "/api/missions/check", `{"source":"mission x {}"}`},
		{http.MethodPost, "/api/worktrees/wt-000000000000/integrate", `{}`},
		{http.MethodPost, "/api/worktrees/wt-000000000000/discard", `{}`},
		{http.MethodPost, "/api/prs/1/reply", `{"thread_id":"t","body":"b"}`},
	} {
		rec := doAuth(tc.method, tc.path, tc.body, "127.0.0.1:8080", "https://evil.example")
		if rec.Code != http.StatusForbidden {
			t.Errorf("CSRF %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// JSON 404 and 405 checks.
	nf := doAuth(http.MethodGet, "/api/missing-route", "", "127.0.0.1:8080", "")
	if nf.Code != http.StatusNotFound || !strings.Contains(nf.Header().Get("Content-Type"), "application/json") {
		t.Errorf("404 check = %d (%s)", nf.Code, nf.Header().Get("Content-Type"))
	}
	mna := doAuth(http.MethodDelete, "/api/worktrees", "", "127.0.0.1:8080", "")
	if mna.Code != http.StatusMethodNotAllowed || !strings.Contains(mna.Header().Get("Content-Type"), "application/json") {
		t.Errorf("405 check = %d (%s)", mna.Code, mna.Header().Get("Content-Type"))
	}
}
