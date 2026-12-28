package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/version"
	"github.com/unleashtheagents/uta/internal/web/assets"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func webTestRedactionFixtureToken() string {
	return strings.Join([]string{"sk", "-ant-", "api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEF"}, "")
}

func newTestDeps(t *testing.T) (Deps, string) {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "uta.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := os.MkdirAll(filepath.Join(tmp, "blobs"), 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	reg := provider.NewRegistry()
	deps := Deps{
		Context:     context.Background(),
		Store:       st,
		Blobs:       store.NewBlobs(filepath.Join(tmp, "blobs")),
		Registry:    reg,
		StateDir:    tmp,
		ProjectRoot: tmp,
		GlobalHome:  tmp,
		ProjectName: "test-web-proj",
		Version:     version.Version,
		Workdir:     tmp,
		ErrOut:      &bytes.Buffer{},
		MCPServer: func() *mcp.Server {
			return newTestMCPServer(st, reg)
		},
		ACPConfig: func(client string) (string, bool) {
			switch client {
			case "zed":
				return `{"agent_servers":{"uta":{"command":"uta","args":["serve","--acp"]}}}`, true
			case "jetbrains":
				return `{"acp":{"uta":{"command":"uta","args":["serve","--acp"]}}}`, true
			case "neovim":
				return `{"adapters":{"uta":{"command":"uta","args":["serve","--acp"]}}}`, true
			default:
				return "", false
			}
		},
		NebiusStatus: func() any {
			return map[string]any{"endpoint": "https://api.studio.nebius.ai/v1", "authenticated": false}
		},
	}
	return deps, tmp
}

func newTestMCPServer(st *store.Store, reg *provider.Registry) *mcp.Server {
	s := mcp.NewServer("uta", version.Version)

	mustReg := func(t mcp.Tool, h mcp.Handler) {
		if err := s.RegisterTool(t, h); err != nil {
			panic(err)
		}
	}

	mustReg(mcp.Tool{
		Name:        "uta_providers_list",
		Description: "List detected providers.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	}, func(_ context.Context, _ json.RawMessage) mcp.ToolResult {
		names := []string{}
		if reg != nil {
			names = reg.Names()
		}
		return mcp.TextResult(redactedJSONDump(names))
	})

	mustReg(mcp.Tool{
		Name:        "uta_sessions_list",
		Description: "List recent sessions.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"limit":{"type":"integer"}}}`),
	}, func(_ context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Limit int `json:"limit"`
		}
		_ = json.Unmarshal(args, &p)
		if p.Limit <= 0 {
			p.Limit = 20
		}
		rows, err := st.ListSessions(p.Limit, 0, "")
		if err != nil {
			return mcp.ErrorResult(err.Error())
		}
		return mcp.TextResult(redactedJSONDump(rows))
	})

	mustReg(mcp.Tool{
		Name:        "uta_ideas_list",
		Description: "List backlog ideas.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	}, func(_ context.Context, _ json.RawMessage) mcp.ToolResult {
		ideas, err := improve.NewBoard(st).List(improve.ListOptions{Limit: 100, Newest: true})
		if err != nil {
			return mcp.ErrorResult(err.Error())
		}
		return mcp.TextResult(redactedJSONDump(ideas))
	})

	mustReg(mcp.Tool{
		Name:        "uta_ideas_add",
		Description: "Add a backlog idea.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]}`),
	}, func(_ context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Title string `json:"title"`
		}
		if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.Title) == "" {
			return mcp.ArgError("title is required")
		}
		idea := &improve.Idea{Title: p.Title}
		if err := improve.NewBoard(st).Insert(idea); err != nil {
			return mcp.ErrorResult(err.Error())
		}
		return mcp.TextResult(redactedJSONDump(idea))
	})

	mustReg(mcp.Tool{
		Name:        "uta_whiteboard_set",
		Description: "Write a whiteboard entry.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"},"value_json":{"type":"string"}},"required":["key","value_json"]}`),
	}, func(_ context.Context, args json.RawMessage) mcp.ToolResult {
		var p struct {
			Key       string `json:"key"`
			ValueJSON string `json:"value_json"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return mcp.ArgError("%v", err)
		}
		id, err := whiteboard.New(st.DB).Set(whiteboard.Entry{Key: p.Key, ValueJSON: p.ValueJSON, Ts: time.Now()})
		if err != nil {
			return mcp.ErrorResult(err.Error())
		}
		return mcp.TextResult(redactedJSONDump(map[string]any{"id": id, "key": p.Key}))
	})

	for _, stub := range []struct {
		name string
		desc string
	}{
		{"uta_run", "Run a supervisor goal."},
		{"uta_mission_run", "Run a steer mission."},
		{"uta_mission_check", "Check a steer mission."},
		{"uta_audit", "Run an audit."},
	} {
		stub := stub
		mustReg(mcp.Tool{
			Name:        stub.name,
			Description: stub.desc,
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		}, func(_ context.Context, _ json.RawMessage) mcp.ToolResult {
			return mcp.TextResult(`{"ok":true}`)
		})
	}

	s.RegisterResource(mcp.Resource{
		URI:      "uta://sessions",
		Name:     "sessions",
		MIMEType: "application/json",
	}, func(_ context.Context, uri string) ([]mcp.ResourceContents, error) {
		rows, err := st.ListSessions(50, 0, "")
		if err != nil {
			return nil, err
		}
		return []mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     redactedJSONDump(rows),
		}}, nil
	})

	s.RegisterResourceTemplate(mcp.ResourceTemplate{
		URITemplate: "uta://sessions/{id}/trajectory",
		Name:        "session_trajectory",
		MIMEType:    "application/json",
	}, func(_ context.Context, uri string, vars map[string]string) ([]mcp.ResourceContents, error) {
		id := vars["id"]
		resolved, err := st.ResolveSessionID(id)
		if err != nil {
			return nil, mcp.ErrResourceNotFound
		}
		evs, err := st.ListEvents(resolved, 0, 0)
		if err != nil {
			return nil, err
		}
		return []mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     redactedJSONDump(evs),
		}}, nil
	})

	s.RegisterPrompt(mcp.Prompt{
		Name:        "uta_review",
		Description: "Review recent session trajectory.",
	}, func(_ context.Context, _ map[string]string) (mcp.PromptResult, error) {
		return mcp.PromptResult{
			Description: "Review recent session trajectory.",
			Messages: []mcp.PromptMessage{{
				Role:    "user",
				Content: mcp.Content{Type: "text", Text: "Inspect recent uta sessions."},
			}},
		}, nil
	})

	return s
}

func doWebReq(t *testing.T, handler http.Handler, method, target, body, origin string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:8080"+target, strings.NewReader(body))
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

func writePendingHITLFixture(t *testing.T, stateDir string, p hitl.Pending) {
	t.Helper()
	dir := hitl.SessionDir(stateDir, p.SessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir hitl dir: %v", err)
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatalf("marshal pending: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pending.json"), b, 0o644); err != nil {
		t.Fatalf("write pending.json: %v", err)
	}
	if err := os.WriteFile(hitl.PendingPath(dir, p.ActionID), b, 0o644); err != nil {
		t.Fatalf("write action pending: %v", err)
	}
}

type stubForkProvider struct {
	name string
}

func (p *stubForkProvider) Name() string { return p.name }

func (p *stubForkProvider) Detect(_ context.Context) provider.Detection {
	return provider.Detection{Available: true, Version: "stub-1.0"}
}

func (p *stubForkProvider) RunHeadless(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	if strings.Contains(prompt, `"subtasks"`) {
		return provider.RunResult{
			FinalText: `{"subtasks":[{"id":"s1","title":"Redis layer","prompt":"Implement Redis cache"}]}`,
			TokensIn:  50,
			TokensOut: 30,
		}, nil
	}
	return provider.RunResult{
		FinalText: "forked output seeing: " + fmt.Sprintf("has_s1=%v", strings.Contains(prompt, "preserved-s1-payload")),
		TokensIn:  100,
		TokensOut: 40,
	}, nil
}

func TestSecurityGuards_HostAndBearerToken(t *testing.T) {
	deps, _ := newTestDeps(t)
	deps.Token = "super-secret-token"
	handler := NewHandler(deps)

	// DNS-rebinding Host header rejected.
	req := httptest.NewRequest(http.MethodGet, "http://evil.example.com/api/sessions", nil)
	req.Host = "evil.example.com"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("bad Host status = %d, want 403", rec.Code)
	}

	// Static shell stays accessible without token so UI can prompt cleanly.
	reqRoot := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	reqRoot.Host = "127.0.0.1:8080"
	recRoot := httptest.NewRecorder()
	handler.ServeHTTP(recRoot, reqRoot)
	if recRoot.Code != http.StatusOK {
		t.Errorf("GET / without token status = %d, want 200", recRoot.Code)
	}
	if got := recRoot.Header().Get("Content-Security-Policy"); got != CSPHeader {
		t.Errorf("CSP header = %q, want %q", got, CSPHeader)
	}
	if got := recRoot.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := recRoot.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", got)
	}
	if strings.Contains(strings.ToLower(recRoot.Body.String()), "onclick=") {
		t.Errorf("embedded index.html must not contain inline onclick handlers")
	}

	// /api/* requires token when UTA_WEB_TOKEN is configured.
	reqNoTok := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/sessions", nil)
	reqNoTok.Host = "127.0.0.1:8080"
	recNoTok := httptest.NewRecorder()
	handler.ServeHTTP(recNoTok, reqNoTok)
	if recNoTok.Code != http.StatusUnauthorized {
		t.Errorf("GET /api/sessions without token = %d, want 401", recNoTok.Code)
	}

	// Wrong token rejected.
	reqBadTok := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/sessions", nil)
	reqBadTok.Host = "127.0.0.1:8080"
	reqBadTok.Header.Set("Authorization", "Bearer wrong")
	recBadTok := httptest.NewRecorder()
	handler.ServeHTTP(recBadTok, reqBadTok)
	if recBadTok.Code != http.StatusUnauthorized {
		t.Errorf("GET /api/sessions wrong token = %d, want 401", recBadTok.Code)
	}

	// Valid Bearer token allowed.
	reqOK := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/sessions", nil)
	reqOK.Host = "127.0.0.1:8080"
	reqOK.Header.Set("Authorization", "Bearer super-secret-token")
	recOK := httptest.NewRecorder()
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Errorf("GET /api/sessions valid bearer = %d, want 200", recOK.Code)
	}

	// Valid cookie allowed (for EventSource SSE).
	reqCookie := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/sessions", nil)
	reqCookie.Host = "127.0.0.1:8080"
	reqCookie.AddCookie(&http.Cookie{Name: TokenCookieName, Value: "super-secret-token"})
	recCookie := httptest.NewRecorder()
	handler.ServeHTTP(recCookie, reqCookie)
	if recCookie.Code != http.StatusOK {
		t.Errorf("GET /api/sessions valid cookie = %d, want 200", recCookie.Code)
	}
}

func TestSecurityGuards_SameOriginHostAndPort(t *testing.T) {
	cases := []struct {
		name   string
		host   string
		origin string
		sec    string
		want   bool
	}{
		{"no_origin_cli", "127.0.0.1:8080", "", "", true},
		{"exact_match_ipv4", "127.0.0.1:8080", "http://127.0.0.1:8080", "same-origin", true},
		{"exact_match_localhost", "localhost:8080", "http://localhost:8080", "", true},
		{"exact_match_ipv6", "[::1]:8080", "http://[::1]:8080", "", true},
		{"default_port_match", "127.0.0.1", "http://127.0.0.1", "", true},
		{"cross_port_localhost", "localhost:8080", "http://localhost:9999", "", false},
		{"cross_port_ipv4", "127.0.0.1:8080", "http://127.0.0.1:3000", "", false},
		{"missing_origin_port_mismatch", "127.0.0.1:8080", "http://127.0.0.1", "", false},
		{"cross_host_loopback", "127.0.0.1:8080", "http://localhost:8080", "", false},
		{"evil_origin", "127.0.0.1:8080", "https://evil.example.com", "", false},
		{"null_origin", "127.0.0.1:8080", "null", "", false},
		{"cross_site_fetch_hdr", "127.0.0.1:8080", "http://127.0.0.1:8080", "cross-site", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/runs", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.sec != "" {
				req.Header.Set("Sec-Fetch-Site", tc.sec)
			}
			if got := IsSameOriginLocalRequest(req); got != tc.want {
				t.Errorf("IsSameOriginLocalRequest(host=%q origin=%q sec=%q) = %v, want %v", tc.host, tc.origin, tc.sec, got, tc.want)
			}
		})
	}
}

func TestJSONError_RedactsSecrets(t *testing.T) {
	secret := webTestRedactionFixtureToken()
	dbURI := strings.Join([]string{"postgres://", "bob", ":", "topSecretDB9", "@db.local:5432/uta"}, "")
	rec := httptest.NewRecorder()
	writeJSONError(rec, http.StatusInternalServerError, "upstream failed: "+secret+" dsn="+dbURI)

	body := rec.Body.String()
	if strings.Contains(body, secret) || strings.Contains(body, "api03-") {
		t.Errorf("writeJSONError leaked secret token: %s", body)
	}
	if strings.Contains(body, "topSecretDB9") {
		t.Errorf("writeJSONError leaked db password: %s", body)
	}
	if !strings.Contains(body, "[REDACTED:") {
		t.Errorf("writeJSONError missing redaction marker: %s", body)
	}
}

func TestAssets_GzipETagCacheControlAnd304(t *testing.T) {
	deps, _ := newTestDeps(t)
	handler := NewHandler(deps)

	// 1. Compressible asset with Accept-Encoding: gzip -> gzipped + ETag + Cache-Control + 304.
	for _, tc := range []struct {
		urlPath string
		fsPath  string
		wantCT  string
	}{
		{"/", "index.html", "text/html"},
		{"/js/app.js", "js/app.js", "application/javascript"},
		{"/css/layout.css", "css/layout.css", "text/css"},
		{"/assets/mark.svg", "assets/mark.svg", "image/svg+xml"},
	} {
		rawWant, err := assets.Assets.ReadFile(tc.fsPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", tc.fsPath, err)
		}

		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+tc.urlPath, nil)
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Accept-Encoding", "gzip, deflate")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", tc.urlPath, rec.Code)
		}
		if ce := rec.Header().Get("Content-Encoding"); ce != "gzip" {
			t.Errorf("GET %s Content-Encoding = %q, want gzip", tc.urlPath, ce)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != AssetCacheControl {
			t.Errorf("GET %s Cache-Control = %q, want %q", tc.urlPath, cc, AssetCacheControl)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), tc.wantCT) {
			t.Errorf("GET %s Content-Type = %q, want %q", tc.urlPath, rec.Header().Get("Content-Type"), tc.wantCT)
		}
		etag := rec.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("GET %s missing ETag", tc.urlPath)
		}
		gzr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("gzip.NewReader(%s): %v", tc.urlPath, err)
		}
		unzipped, err := io.ReadAll(gzr)
		_ = gzr.Close()
		if err != nil {
			t.Fatalf("gunzip(%s): %v", tc.urlPath, err)
		}
		if !bytes.Equal(unzipped, rawWant) {
			t.Errorf("GET %s decompressed body mismatch (got %d bytes, want %d)", tc.urlPath, len(unzipped), len(rawWant))
		}

		// Conditional If-None-Match -> 304 Not Modified with empty body.
		condReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+tc.urlPath, nil)
		condReq.Host = "127.0.0.1:8080"
		condReq.Header.Set("Accept-Encoding", "gzip")
		condReq.Header.Set("If-None-Match", etag)
		condRec := httptest.NewRecorder()
		handler.ServeHTTP(condRec, condReq)
		if condRec.Code != http.StatusNotModified {
			t.Errorf("GET %s If-None-Match = %d, want 304", tc.urlPath, condRec.Code)
		}
		if condRec.Body.Len() != 0 {
			t.Errorf("304 response for %s should have empty body, got %d bytes", tc.urlPath, condRec.Body.Len())
		}
	}

	// 2. Without Accept-Encoding: gzip -> raw bytes served uncompressed.
	plainReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/js/app.js", nil)
	plainReq.Host = "127.0.0.1:8080"
	plainRec := httptest.NewRecorder()
	handler.ServeHTTP(plainRec, plainReq)
	if plainRec.Code != http.StatusOK || plainRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("plain GET /js/app.js = %d encoding=%q", plainRec.Code, plainRec.Header().Get("Content-Encoding"))
	}

	// 3. Pre-compressed woff2 font is NOT re-gzipped, but still sets ETag & Cache-Control.
	fontReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/fonts/geist-latin.woff2", nil)
	fontReq.Host = "127.0.0.1:8080"
	fontReq.Header.Set("Accept-Encoding", "gzip")
	fontRec := httptest.NewRecorder()
	handler.ServeHTTP(fontRec, fontReq)
	if fontRec.Code != http.StatusOK {
		t.Fatalf("GET woff2 = %d, want 200", fontRec.Code)
	}
	if ce := fontRec.Header().Get("Content-Encoding"); ce != "" {
		t.Errorf("woff2 should not be gzipped, got Content-Encoding=%q", ce)
	}
	if fontRec.Header().Get("ETag") == "" || fontRec.Header().Get("Cache-Control") != AssetCacheControl {
		t.Errorf("woff2 missing ETag/Cache-Control: etag=%q cc=%q", fontRec.Header().Get("ETag"), fontRec.Header().Get("Cache-Control"))
	}
}

func TestUnknownAPI404AndWrongMethod405(t *testing.T) {
	deps, _ := newTestDeps(t)
	handler := NewHandler(deps)

	unknownRec := doWebReq(t, handler, http.MethodGet, "/api/does-not-exist", "", "")
	if unknownRec.Code != http.StatusNotFound {
		t.Errorf("GET /api/does-not-exist status = %d, want 404", unknownRec.Code)
	}
	if ct := unknownRec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("GET /api/does-not-exist Content-Type = %q, want application/json", ct)
	}
	var errBody map[string]string
	if err := json.Unmarshal(unknownRec.Body.Bytes(), &errBody); err != nil || errBody["error"] != "not found" {
		t.Errorf("GET /api/does-not-exist body = %q, want {\"error\":\"not found\"}", unknownRec.Body.String())
	}

	if rec := doWebReq(t, handler, http.MethodPost, "/api/dash", "", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/dash status = %d, want 405", rec.Code)
	}
	if rec := doWebReq(t, handler, http.MethodGet, "/api/hitl/action", "", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /api/hitl/action status = %d, want 405", rec.Code)
	}
	if rec := doWebReq(t, handler, http.MethodPost, "/", "", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST / status = %d, want 405", rec.Code)
	}
}

func TestConcurrencyCaps_RunsAndSSE(t *testing.T) {
	// 1. Concurrent web runs semaphore cap rejects excess POST /api/runs with 429.
	deps, _ := newTestDeps(t)
	reg := provider.NewRegistry()
	_ = reg.Register(&stubForkProvider{name: "stub"}, false)
	deps.Registry = reg

	activeRuns := NewActiveRunRegistryWithLimit(1)
	if !activeRuns.AcquireSlot() {
		t.Fatal("expected initial slot acquisition to succeed")
	}
	deps.ActiveRuns = activeRuns
	handler := NewHandler(deps)

	capRec := doWebReq(t, handler, http.MethodPost, "/api/runs", `{"goal":"blocked by cap","worker":"stub"}`, "")
	if capRec.Code != http.StatusTooManyRequests {
		t.Errorf("over-capacity POST /api/runs = %d, want 429 (%s)", capRec.Code, capRec.Body.String())
	}

	// Fork execute=true shares the same concurrency semaphore cap.
	const parentID = "eeeeeeee-1111-2222-3333-444444444444"
	_ = deps.Store.CreateSession(store.Session{
		ID:        parentID,
		Goal:      "cap fork parent",
		Worker:    "stub",
		Status:    "completed",
		CreatedAt: time.Now(),
	})
	forkCapRec := doWebReq(t, handler, http.MethodPost, "/api/sessions/fork",
		`{"session_id":"eeeeeeee","worker":"stub","execute":true}`, "")
	if forkCapRec.Code != http.StatusTooManyRequests {
		t.Errorf("over-capacity POST /api/sessions/fork execute=true = %d, want 429 (%s)", forkCapRec.Code, forkCapRec.Body.String())
	}
	activeRuns.ReleaseSlot()

	// 2. Concurrent SSE client cap rejects excess subscribers with 429.
	hub := NewNotifyHubWithLimit(2)
	c1, ok1 := hub.TrySubscribe()
	c2, ok2 := hub.TrySubscribe()
	if !ok1 || !ok2 {
		t.Fatalf("expected first 2 SSE subscriptions to succeed")
	}
	if _, ok3 := hub.TrySubscribe(); ok3 {
		t.Fatalf("expected 3rd SSE subscription to be rejected at cap=2")
	}
	deps.Hub = hub
	srv := NewServer(deps)

	sseReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/events/stream", nil)
	sseReq.Host = "127.0.0.1:8080"
	sseRec := httptest.NewRecorder()
	srv.handleEventsStream(sseRec, sseReq)
	if sseRec.Code != http.StatusTooManyRequests {
		t.Errorf("over-capacity /api/events/stream = %d, want 429", sseRec.Code)
	}
	aguiReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/ag-ui/stream", nil)
	aguiReq.Host = "127.0.0.1:8080"
	aguiRec := httptest.NewRecorder()
	srv.handleAGUIStream(aguiRec, aguiReq)
	if aguiRec.Code != http.StatusTooManyRequests {
		t.Errorf("over-capacity /api/ag-ui/stream = %d, want 429", aguiRec.Code)
	}
	hub.Unsubscribe(c1)
	hub.Unsubscribe(c2)
}

func TestSingletonMCPServerReusedConcurrently(t *testing.T) {
	deps, _ := newTestDeps(t)
	srv := NewServer(deps)

	ptrs := make([]*mcp.Server, 12)
	var wg sync.WaitGroup
	for i := range ptrs {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			ptrs[i] = srv.MCPServer()
		}()
	}
	wg.Wait()
	for i := 1; i < len(ptrs); i++ {
		if ptrs[i] == nil || ptrs[i] != ptrs[0] {
			t.Fatalf("MCPServer() returned distinct instance at %d: %p != %p", i, ptrs[i], ptrs[0])
		}
	}

	// Hit schema, invoke, card, and A2A RPC concurrently on the shared handler under -race.
	handler := srv.Handler()
	var reqWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		reqWG.Add(4)
		go func() {
			defer reqWG.Done()
			if r := doWebReq(t, handler, http.MethodGet, "/api/mcp/schema", "", ""); r.Code != http.StatusOK {
				t.Errorf("concurrent /api/mcp/schema = %d", r.Code)
			}
		}()
		go func() {
			defer reqWG.Done()
			if r := doWebReq(t, handler, http.MethodPost, "/api/mcp/invoke", `{"tool":"uta_providers_list"}`, ""); r.Code != http.StatusOK {
				t.Errorf("concurrent /api/mcp/invoke = %d", r.Code)
			}
		}()
		go func() {
			defer reqWG.Done()
			if r := doWebReq(t, handler, http.MethodGet, "/api/a2a/card", "", ""); r.Code != http.StatusOK {
				t.Errorf("concurrent /api/a2a/card = %d", r.Code)
			}
		}()
		go func() {
			defer reqWG.Done()
			if r := doWebReq(t, handler, http.MethodPost, "/api/a2a/rpc", `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"skill":"uta_providers_list"}}`, ""); r.Code != http.StatusOK {
				t.Errorf("concurrent /api/a2a/rpc = %d", r.Code)
			}
		}()
	}
	reqWG.Wait()
}
