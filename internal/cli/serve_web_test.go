package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/web"
)

func pickFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func newTestWebApp(t *testing.T) (*App, string) {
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
	app := &App{
		GlobalHome:  tmp,
		StateDir:    tmp,
		ProjectRoot: tmp,
		ProjectName: "test-web-proj",
		Store:       st,
		Blobs:       store.NewBlobs(filepath.Join(tmp, "blobs")),
		Registry:    provider.NewRegistry(),
	}
	return app, tmp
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

// TestRunWebServer_CLIIntegrationSmoke verifies the slim internal/cli adapter
// wires runWebServerWithOptions, collectDashData/emitDashJSON, buildNebiusStatus,
// acpConfigSnippet, and newConfiguredMCPServer cleanly into internal/web.
func TestRunWebServer_CLIIntegrationSmoke(t *testing.T) {
	app, tmp := newTestWebApp(t)
	st := app.Store
	secret := strings.Join([]string{"sk", "-ant-", "api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEF"}, "")
	sessionID := "12345678-1111-2222-3333-444444444444"
	now := time.Now()

	if err := st.CreateSession(store.Session{
		ID:        sessionID,
		Goal:      "deploy with token " + secret,
		Worker:    "claude",
		Status:    "completed",
		ModeName:  "dev",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	_ = improve.NewBoard(st).Insert(&improve.Idea{
		Title: "Improve caching",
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

	// Seed skill with secret to verify end-to-end redaction.
	skillDir := filepath.Join(tmp, ".claude", "skills", "leak-test")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: leak-test\ndescription: "+secret+"\n---\n"), 0o644)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var errOut bytes.Buffer
	port := pickFreePort(t)
	go func() {
		_ = runWebServerWithOptions(ctx, app, port, &errOut, webServerOptions{})
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	var resp *http.Response
	var err error
	for i := 0; i < 40; i++ {
		resp, err = http.Get(baseURL + "/")
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Security-Policy") != web.CSPHeader {
		t.Fatalf("GET / = %d csp=%q", resp.StatusCode, resp.Header.Get("Content-Security-Policy"))
	}

	// 1. /api/dash exercises CLI collectDashData + emitDashJSON + mode panes.
	dashResp, err := http.Get(baseURL + "/api/dash")
	if err != nil {
		t.Fatalf("GET /api/dash: %v", err)
	}
	defer dashResp.Body.Close()
	var dash map[string]any
	if err := json.NewDecoder(dashResp.Body).Decode(&dash); err != nil {
		t.Fatalf("decode /api/dash: %v", err)
	}
	for _, k := range []string{"threads", "alerts", "cost_24h", "ideas", "panes", "summary"} {
		if _, ok := dash[k]; !ok {
			t.Errorf("/api/dash missing %q", k)
		}
	}
	// Mode-filtered /api/dash?mode=dev hits emitDashJSON single-pane path.
	devResp, err := http.Get(baseURL + "/api/dash?mode=dev")
	if err != nil {
		t.Fatalf("GET /api/dash?mode=dev: %v", err)
	}
	_ = devResp.Body.Close()
	if devResp.StatusCode != http.StatusOK {
		t.Errorf("GET /api/dash?mode=dev = %d, want 200", devResp.StatusCode)
	}

	// 2. /api/nebius exercises buildNebiusStatus adapter.
	nebResp, err := http.Get(baseURL + "/api/nebius")
	if err != nil {
		t.Fatalf("GET /api/nebius: %v", err)
	}
	nebBody, _ := io.ReadAll(nebResp.Body)
	_ = nebResp.Body.Close()
	if nebResp.StatusCode != http.StatusOK || !strings.Contains(string(nebBody), "planner_model") {
		t.Errorf("GET /api/nebius = %d: %s", nebResp.StatusCode, string(nebBody))
	}

	// 3. /api/acp/config exercises acpConfigSnippet adapter.
	acpResp, err := http.Get(baseURL + "/api/acp/config")
	if err != nil {
		t.Fatalf("GET /api/acp/config: %v", err)
	}
	var acpObj struct {
		Clients map[string]json.RawMessage `json:"clients"`
	}
	_ = json.NewDecoder(acpResp.Body).Decode(&acpObj)
	_ = acpResp.Body.Close()
	for _, client := range []string{"zed", "jetbrains", "neovim"} {
		if len(acpObj.Clients[client]) == 0 {
			t.Errorf("missing ACP config snippet for %q", client)
		}
	}

	// 4. Real newConfiguredMCPServer wired on /api/mcp/schema, /api/mcp/invoke,
	//    /api/a2a/rpc, and co-hosted /mcp.
	mcpResp, err := http.Get(baseURL + "/api/mcp/schema")
	if err != nil {
		t.Fatalf("GET /api/mcp/schema: %v", err)
	}
	mcpBody, _ := io.ReadAll(mcpResp.Body)
	_ = mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusOK || !strings.Contains(string(mcpBody), "uta_run") {
		t.Fatalf("GET /api/mcp/schema = %d: %s", mcpResp.StatusCode, string(mcpBody))
	}

	a2aResp, err := http.Post(baseURL+"/api/a2a/rpc", "application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"skill":"uta_providers_list"}}`))
	if err != nil {
		t.Fatalf("POST /api/a2a/rpc: %v", err)
	}
	a2aBody, _ := io.ReadAll(a2aResp.Body)
	_ = a2aResp.Body.Close()
	if a2aResp.StatusCode != http.StatusOK || !strings.Contains(string(a2aBody), `"completed"`) {
		t.Fatalf("POST /api/a2a/rpc = %d: %s", a2aResp.StatusCode, string(a2aBody))
	}

	initResp, err := http.Post(baseURL+"/mcp", "application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"smoke","version":"1.0"}}}`))
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	_ = initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK || initResp.Header.Get(mcp.SessionHeader) == "" {
		t.Fatalf("POST /mcp initialize = %d sid=%q", initResp.StatusCode, initResp.Header.Get(mcp.SessionHeader))
	}

	// 5. /api/skills + /api/sessions redaction smoke.
	skillsResp, err := http.Get(baseURL + "/api/skills")
	if err != nil {
		t.Fatalf("GET /api/skills: %v", err)
	}
	skillsBody, _ := io.ReadAll(skillsResp.Body)
	_ = skillsResp.Body.Close()
	if strings.Contains(string(skillsBody), secret) {
		t.Errorf("/api/skills leaked secret")
	}

	cancel()
}

// TestWebCLIAdapter_ConfigureRunLiveFork verifies that buildWebDeps wires
// applyOrchestrationPreamble cleanly for live web execution.
func TestWebCLIAdapter_ConfigureRunLiveFork(t *testing.T) {
	app, _ := newTestWebApp(t)
	st := app.Store
	blobs := app.Blobs

	const parentID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := st.CreateSession(store.Session{
		ID:        parentID,
		Goal:      "original cache mission",
		Worker:    "stub",
		Status:    "completed",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create parent session: %v", err)
	}
	s1Ref, _ := blobs.Put([]byte("preserved-s1-payload"), "txt")
	s1Meta, _ := json.Marshal(map[string]any{"result_ref": s1Ref})
	p2Ref, _ := blobs.Put([]byte("re-execute s2"), "txt")
	s2Meta, _ := json.Marshal(map[string]any{"needs": []string{"s1"}})

	_ = st.CreateSubtask(store.Subtask{ID: "p-s1", SessionID: parentID, Ord: 0, SpecID: "s1", Title: "Step 1", PromptRef: "p1", Worker: "stub", Status: "pending"})
	_ = st.UpdateSubtask(store.Subtask{ID: "p-s1", Status: "completed", ResultText: "short", MetaJSON: string(s1Meta)})
	_ = st.CreateSubtask(store.Subtask{ID: "p-s2", SessionID: parentID, Ord: 1, SpecID: "s2", Title: "Step 2", PromptRef: p2Ref, Worker: "stub", Status: "pending", MetaJSON: string(s2Meta)})
	_ = st.UpdateSubtask(store.Subtask{ID: "p-s2", Status: "failed", Error: "timeout"})

	reg := provider.NewRegistry()
	reg.Register(&stubForkProvider{name: "stub"}, false)
	app.Registry = reg

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handler, _, _ := newWebServerHandler(ctx, app, &bytes.Buffer{}, "")

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/sessions/fork",
		strings.NewReader(`{"session_id":"aaaaaaaa","through_spec_id":"s1","worker":"stub","execute":true}`))
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("live fork = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.SessionID == "" {
		t.Fatalf("decode fork resp: %v (%s)", err, rec.Body.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s, err := st.GetSession(resp.SessionID)
		if err == nil && s.Status == "completed" {
			if led, lerr := st.LedgerSession(s.ID); lerr != nil || led.Surface != principal.SurfaceWeb {
				t.Errorf("child surface = %q (err=%v), want %q", led.Surface, lerr, principal.SurfaceWeb)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("forked child session %s did not complete within 5s", resp.SessionID)
}
