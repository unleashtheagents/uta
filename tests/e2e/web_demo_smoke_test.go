//go:build e2e

// web_demo_smoke_test.go exercises the compiled uta binary end-to-end across
// offline demo walkthrough (`uta demo --fast`) and the embedded Web Control
// Plane (`uta serve --web --demo --port 0`), verifying strict CSP, gzip+ETag
// asset delivery, /api/dash, A2A JSON-RPC message/send, and co-hosted MCP
// 2025-11-25 Streamable HTTP over real loopback TCP sockets.
package e2e

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func isolatedOfflineEnv(homeDir string) []string {
	strip := map[string]bool{
		"UTA_HOME":          true,
		"UTA_WEB_TOKEN":     true,
		"UTA_MCP_TOKEN":     true,
		"HOME":              true,
		"NO_COLOR":          true,
		"NEBIUS_API_KEY":    true,
		"ANTHROPIC_API_KEY": true,
		"OPENAI_API_KEY":    true,
		"GEMINI_API_KEY":    true,
	}
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if ok && strip[k] {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"UTA_HOME="+homeDir,
		"HOME="+homeDir,
		"NO_COLOR=1",
	)
}

func TestE2E_WebDemoAndDemoFastSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e smoke test skipped in -short mode")
	}
	bin := buildUta(t)

	// 1. Offline `uta demo --fast` walkthrough.
	t.Run("demo_fast_offline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		homeDir := t.TempDir()
		cmd := exec.CommandContext(ctx, bin, "demo", "--fast")
		cmd.Dir = homeDir
		cmd.Env = isolatedOfflineEnv(homeDir)
		outBytes, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("uta demo --fast failed: %v\noutput:\n%s", err, outBytes)
		}
		out := string(outBytes)
		for _, want := range []string{"verified", "broken", "[REDACTED:sk-key]"} {
			if !strings.Contains(out, want) {
				t.Errorf("uta demo --fast output missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "FAKE0000000000000000000000") {
			t.Errorf("uta demo --fast leaked unredacted synthetic secret:\n%s", out)
		}
	})

	// 2. Real-binary `uta serve --web --demo --port 0` smoke test.
	t.Run("serve_web_demo_smoke", func(t *testing.T) {
		homeDir := t.TempDir()
		cmd := exec.Command(bin, "serve", "--web", "--demo", "--port", "0")
		cmd.Dir = homeDir
		cmd.Env = isolatedOfflineEnv(homeDir)

		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			t.Fatalf("StderrPipe: %v", err)
		}
		cmd.Stdout = io.Discard

		if err := cmd.Start(); err != nil {
			t.Fatalf("start uta serve --web --demo: %v", err)
		}

		var (
			stderrMu  sync.Mutex
			stderrBuf bytes.Buffer
			urlOnce   sync.Once
			urlCh     = make(chan string, 1)
			waitCh    = make(chan error, 1)
		)
		go func() {
			sc := bufio.NewScanner(stderrPipe)
			sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
			for sc.Scan() {
				line := sc.Text()
				stderrMu.Lock()
				stderrBuf.WriteString(line)
				stderrBuf.WriteByte('\n')
				stderrMu.Unlock()
				if idx := strings.Index(line, "http://127.0.0.1:"); idx >= 0 {
					fields := strings.Fields(line[idx:])
					if len(fields) > 0 {
						urlOnce.Do(func() { urlCh <- strings.TrimSpace(fields[0]) })
					}
				}
			}
		}()
		go func() {
			waitCh <- cmd.Wait()
		}()

		stopped := false
		stopServer := func() {
			if stopped {
				return
			}
			stopped = true
			if cmd.Process != nil {
				_ = cmd.Process.Signal(os.Interrupt)
			}
			select {
			case <-waitCh:
				return
			case <-time.After(3 * time.Second):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-waitCh
			}
		}
		defer stopServer()

		stderrText := func() string {
			stderrMu.Lock()
			defer stderrMu.Unlock()
			return stderrBuf.String()
		}

		var baseURL string
		select {
		case baseURL = <-urlCh:
		case err := <-waitCh:
			stopped = true
			t.Fatalf("uta serve --web --demo exited before listening: %v\nstderr:\n%s", err, stderrText())
		case <-time.After(15 * time.Second):
			t.Fatalf("timed out waiting for uta serve --web --demo banner\nstderr:\n%s", stderrText())
		}

		transport := &http.Transport{DisableCompression: true}
		defer transport.CloseIdleConnections()
		client := &http.Client{Timeout: 10 * time.Second, Transport: transport}

		// 2a. GET / -> 200 + strict CSP + security headers.
		resp, err := client.Get(baseURL + "/")
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200; body=%s", resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Errorf("GET / Content-Type = %q, want text/html", ct)
		}
		csp := resp.Header.Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'self'", "script-src 'self'", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("GET / CSP %q missing %q", csp, want)
			}
		}
		if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
			t.Errorf("GET / CSP must not allow unsafe-inline/unsafe-eval: %q", csp)
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if !strings.Contains(string(body), `src="/js/app.js"`) {
			t.Errorf("GET / HTML missing /js/app.js module script tag")
		}

		// 2b. GET /js/app.js -> 200 + gzip + ETag + 304 conditional cache hit.
		jsReq, err := http.NewRequest(http.MethodGet, baseURL+"/js/app.js", nil)
		if err != nil {
			t.Fatal(err)
		}
		jsReq.Header.Set("Accept-Encoding", "gzip")
		jsResp, err := client.Do(jsReq)
		if err != nil {
			t.Fatalf("GET /js/app.js: %v", err)
		}
		jsGZ, _ := io.ReadAll(jsResp.Body)
		jsResp.Body.Close()
		if jsResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /js/app.js status = %d, want 200", jsResp.StatusCode)
		}
		if got := jsResp.Header.Get("Content-Encoding"); got != "gzip" {
			t.Errorf("GET /js/app.js Content-Encoding = %q, want gzip", got)
		}
		etag := jsResp.Header.Get("ETag")
		if etag == "" {
			t.Errorf("GET /js/app.js missing ETag header")
		}
		gzr, err := gzip.NewReader(bytes.NewReader(jsGZ))
		if err != nil {
			t.Fatalf("gzip.NewReader(/js/app.js): %v", err)
		}
		jsPlain, err := io.ReadAll(gzr)
		_ = gzr.Close()
		if err != nil || len(jsPlain) == 0 || !strings.Contains(string(jsPlain), "import ") {
			t.Errorf("decompressed /js/app.js invalid (len=%d err=%v)", len(jsPlain), err)
		}

		condReq, err := http.NewRequest(http.MethodGet, baseURL+"/js/app.js", nil)
		if err != nil {
			t.Fatal(err)
		}
		condReq.Header.Set("Accept-Encoding", "gzip")
		condReq.Header.Set("If-None-Match", etag)
		condResp, err := client.Do(condReq)
		if err != nil {
			t.Fatalf("conditional GET /js/app.js: %v", err)
		}
		condResp.Body.Close()
		if condResp.StatusCode != http.StatusNotModified {
			t.Errorf("conditional GET /js/app.js status = %d, want 304", condResp.StatusCode)
		}

		// 2c. GET /api/dash -> 200 + seeded demo summary.
		dashResp, err := client.Get(baseURL + "/api/dash")
		if err != nil {
			t.Fatalf("GET /api/dash: %v", err)
		}
		dashBody, _ := io.ReadAll(dashResp.Body)
		dashResp.Body.Close()
		if dashResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/dash status = %d, want 200; body=%s", dashResp.StatusCode, dashBody)
		}
		var dash struct {
			Summary struct {
				SessionsTotal int    `json:"sessions_total"`
				IdeasTotal    int    `json:"ideas_total"`
				Alerts24h     int    `json:"alerts_24h"`
				ProjectName   string `json:"project_name"`
			} `json:"summary"`
		}
		if err := json.Unmarshal(dashBody, &dash); err != nil {
			t.Fatalf("decode /api/dash: %v\nbody=%s", err, dashBody)
		}
		if dash.Summary.SessionsTotal < 3 || dash.Summary.IdeasTotal < 2 || dash.Summary.Alerts24h < 1 {
			t.Errorf("unexpected /api/dash summary: %+v", dash.Summary)
		}
		if !strings.Contains(strings.ToLower(dash.Summary.ProjectName), "demo") {
			t.Errorf("/api/dash project_name = %q, want demo label", dash.Summary.ProjectName)
		}

		// 2d. POST /api/a2a/rpc message/send uta_sessions_list.
		a2aPayload := `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"skill":"uta_sessions_list","arguments":{}}}`
		a2aResp, err := client.Post(baseURL+"/api/a2a/rpc", "application/json", strings.NewReader(a2aPayload))
		if err != nil {
			t.Fatalf("POST /api/a2a/rpc: %v", err)
		}
		a2aBody, _ := io.ReadAll(a2aResp.Body)
		a2aResp.Body.Close()
		if a2aResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/a2a/rpc status = %d, want 200; body=%s", a2aResp.StatusCode, a2aBody)
		}
		var a2aRPC struct {
			JSONRPC string `json:"jsonrpc"`
			Error   any    `json:"error"`
			Result  struct {
				Status struct {
					State string `json:"state"`
				} `json:"status"`
				Artifacts []struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"artifacts"`
			} `json:"result"`
		}
		if err := json.Unmarshal(a2aBody, &a2aRPC); err != nil {
			t.Fatalf("decode /api/a2a/rpc: %v\nbody=%s", err, a2aBody)
		}
		if a2aRPC.JSONRPC != "2.0" || a2aRPC.Error != nil {
			t.Fatalf("unexpected A2A RPC response: %s", a2aBody)
		}
		if a2aRPC.Result.Status.State != "completed" {
			t.Errorf("A2A task state = %q, want completed; body=%s", a2aRPC.Result.Status.State, a2aBody)
		}
		var a2aText strings.Builder
		for _, art := range a2aRPC.Result.Artifacts {
			for _, pt := range art.Parts {
				a2aText.WriteString(pt.Text)
			}
		}
		if !strings.Contains(a2aText.String(), "demo-mission-retry-0001") {
			t.Errorf("A2A uta_sessions_list artifact missing seeded demo session:\n%s", a2aText.String())
		}

		// 2e. Co-hosted POST /mcp (MCP 2025-11-25 Streamable HTTP).
		mcpInitPayload := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"uta-e2e-smoke","version":"1.0.0"}}}`
		mcpReq, err := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(mcpInitPayload))
		if err != nil {
			t.Fatal(err)
		}
		mcpReq.Header.Set("Content-Type", "application/json")
		mcpReq.Header.Set("Accept", "application/json, text/event-stream")
		mcpReq.Header.Set("MCP-Protocol-Version", "2025-11-25")
		mcpResp, err := client.Do(mcpReq)
		if err != nil {
			t.Fatalf("POST /mcp initialize: %v", err)
		}
		mcpBody, _ := io.ReadAll(mcpResp.Body)
		mcpResp.Body.Close()
		if mcpResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /mcp initialize status = %d, want 200; body=%s", mcpResp.StatusCode, mcpBody)
		}
		if got := mcpResp.Header.Get("MCP-Protocol-Version"); got != "2025-11-25" {
			t.Errorf("POST /mcp MCP-Protocol-Version = %q, want 2025-11-25", got)
		}
		mcpSessionID := mcpResp.Header.Get("Mcp-Session-Id")
		if mcpSessionID == "" {
			t.Errorf("POST /mcp initialize missing Mcp-Session-Id header")
		}
		var mcpInit struct {
			JSONRPC string `json:"jsonrpc"`
			Error   any    `json:"error"`
			Result  struct {
				ProtocolVersion string `json:"protocolVersion"`
				ServerInfo      struct {
					Name string `json:"name"`
				} `json:"serverInfo"`
			} `json:"result"`
		}
		if err := json.Unmarshal(mcpBody, &mcpInit); err != nil {
			t.Fatalf("decode POST /mcp initialize: %v\nbody=%s", err, mcpBody)
		}
		if mcpInit.Error != nil || mcpInit.Result.ProtocolVersion != "2025-11-25" || mcpInit.Result.ServerInfo.Name != "uta" {
			t.Fatalf("unexpected POST /mcp initialize response: %s", mcpBody)
		}

		// Follow up with tools/call on the co-hosted MCP session.
		mcpCallPayload := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"uta_sessions_list","arguments":{}}}`
		callReq, err := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(mcpCallPayload))
		if err != nil {
			t.Fatal(err)
		}
		callReq.Header.Set("Content-Type", "application/json")
		callReq.Header.Set("Accept", "application/json, text/event-stream")
		callReq.Header.Set("MCP-Protocol-Version", "2025-11-25")
		if mcpSessionID != "" {
			callReq.Header.Set("Mcp-Session-Id", mcpSessionID)
		}
		callResp, err := client.Do(callReq)
		if err != nil {
			t.Fatalf("POST /mcp tools/call: %v", err)
		}
		callBody, _ := io.ReadAll(callResp.Body)
		callResp.Body.Close()
		if callResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /mcp tools/call status = %d, want 200; body=%s", callResp.StatusCode, callBody)
		}
		if !strings.Contains(string(callBody), "demo-mission-retry-0001") {
			t.Errorf("POST /mcp uta_sessions_list missing demo session:\n%s", callBody)
		}

		// 2f. Cleanly terminate server before finishing.
		stopServer()
	})
}
