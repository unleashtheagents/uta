package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHTTPHandler_AuthAndOriginGuards(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	ts := httptest.NewServer(s.HTTPHandler(HTTPServerOptions{Token: "test-token-alpha"}))
	defer ts.Close()

	// 1. Missing token -> 401
	req1, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("POST without token: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status without token = %d, want 401", resp1.StatusCode)
	}

	// 2. Evil Origin -> 403 even with valid token
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req2.Header.Set("Authorization", "Bearer test-token-alpha")
	req2.Header.Set("Origin", "https://evil.example.com")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("POST evil origin: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("status evil origin = %d, want 403", resp2.StatusCode)
	}

	// 3. Valid localhost Origin + valid token -> 200
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req3.Header.Set("Authorization", "Bearer test-token-alpha")
	req3.Header.Set("Origin", "http://127.0.0.1:8081")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("POST valid: %v", err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("status valid = %d, want 200", resp3.StatusCode)
	}
	var m Message
	if err := json.NewDecoder(resp3.Body).Decode(&m); err != nil {
		t.Fatalf("decode ping: %v", err)
	}
	if m.Error != nil || string(m.Result) != "{}" {
		t.Fatalf("ping response = %+v", m)
	}
}

func TestHTTPHandler_HostDNSRebindingGuard(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	handler := s.HTTPHandler(HTTPServerOptions{Token: "test-token-alpha"})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	// 1. Evil Host on POST /mcp -> 403 even with valid Bearer token.
	for _, evilHost := range []string{
		"evil.example.com",
		"evil.example.com:8080",
		"localhost.evil.com",
		"127.0.0.1.nip.io",
	} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Host = evilHost
		req.Header.Set("Authorization", "Bearer test-token-alpha")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp host=%q: %v", evilHost, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /mcp host=%q status = %d, want 403", evilHost, resp.StatusCode)
		}
	}

	// 2. Evil Host on GET /.well-known/oauth-protected-resource -> 403.
	metaReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/.well-known/oauth-protected-resource", nil)
	metaReq.Host = "evil.example.com"
	metaResp, err := http.DefaultClient.Do(metaReq)
	if err != nil {
		t.Fatalf("GET metadata evil host: %v", err)
	}
	_ = metaResp.Body.Close()
	if metaResp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET metadata evil host status = %d, want 403", metaResp.StatusCode)
	}

	// 3. Valid loopback Host headers -> 200 on POST /mcp.
	for _, okHost := range []string{
		"127.0.0.1",
		"127.0.0.1:8080",
		"localhost",
		"localhost:8080",
		"LOCALHOST:9000",
		"[::1]",
		"[::1]:8080",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Host = okHost
		req.Header.Set("Authorization", "Bearer test-token-alpha")
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /mcp loopback host=%q status = %d, want 200", okHost, rec.Code)
		}
	}

	// 4. Empty Host rejected via isLocalhostHost and ServeHTTP.
	if isLocalhostHost("") || isLocalhostHost("   ") || isLocalhostHost("0.0.0.0:8080") {
		t.Fatal("expected empty/non-loopback hosts to be rejected")
	}

	// 5. Direct (*Server).ServeHTTP also enforces Host DNS-rebinding guard.
	rec := httptest.NewRecorder()
	directReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	directReq.Host = "evil.example.com"
	s.ServeHTTP(rec, directReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("ServeHTTP evil host status = %d, want 403", rec.Code)
	}
}

func TestHTTPHandler_StreamableSessionAndSSE(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	_ = s.RegisterTool(Tool{Name: "ask_approval"}, func(ctx context.Context, _ json.RawMessage) ToolResult {
		if !s.CanElicit(ctx) {
			return ErrorResult("elicitation not supported")
		}
		el, err := s.Elicit(ctx, ElicitRequest{
			Message: "Approve deployment?",
		})
		if err != nil {
			return ErrorResult(err.Error())
		}
		if el.Action == ElicitAccept {
			return TextResult("approved")
		}
		return TextResult("declined")
	})

	ts := httptest.NewServer(s.HTTPHandler(HTTPServerOptions{}))
	defer ts.Close()

	// 1. Initialize with elicitation capability
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"elicitation":{}},"clientInfo":{"name":"http-client","version":"1.0"}}}`
	initReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(initBody))
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	sid := initResp.Header.Get(SessionHeader)
	if sid == "" {
		t.Fatal("expected Mcp-Session-Id header on initialize")
	}
	var initMsg Message
	if err := json.NewDecoder(initResp.Body).Decode(&initMsg); err != nil {
		t.Fatalf("decode init: %v", err)
	}
	_ = initResp.Body.Close()
	if initMsg.Error != nil {
		t.Fatalf("init error: %+v", initMsg.Error)
	}

	// 2. Open GET /mcp SSE stream for this session
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp", nil)
	sseReq.Header.Set(SessionHeader, sid)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp status = %d, want 200", sseResp.StatusCode)
	}

	// Background reader watching for server-initiated elicitation/create on SSE
	sseReady := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		readyClosed := false
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, ": connected") && !readyClosed {
				readyClosed = true
				close(sseReady)
				continue
			}
			if strings.HasPrefix(line, "data: ") {
				payload := strings.TrimPrefix(line, "data: ")
				var srvReq Message
				if json.Unmarshal([]byte(payload), &srvReq) == nil && srvReq.Method == "elicitation/create" {
					reply := Message{
						JSONRPC: "2.0",
						ID:      srvReq.ID,
						Result:  json.RawMessage(`{"action":"accept","content":{"approved":true}}`),
					}
					rb, _ := json.Marshal(reply)
					postReply, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(string(rb)))
					postReply.Header.Set(SessionHeader, sid)
					if r, perr := http.DefaultClient.Do(postReply); perr == nil {
						_, _ = io.Copy(io.Discard, r.Body)
						_ = r.Body.Close()
					}
					return
				}
			}
		}
	}()

	select {
	case <-sseReady:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE stream did not emit connected comment")
	}

	// 3. Call ask_approval tool via POST /mcp
	callBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask_approval","arguments":{}}}`
	callReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(callBody))
	callReq.Header.Set(SessionHeader, sid)
	callResp, err := http.DefaultClient.Do(callReq)
	if err != nil {
		t.Fatalf("tools/call: %v", err)
	}
	defer callResp.Body.Close()
	var callMsg Message
	if err := json.NewDecoder(callResp.Body).Decode(&callMsg); err != nil {
		t.Fatalf("decode tools/call: %v", err)
	}
	if callMsg.Error != nil {
		t.Fatalf("tools/call error: %+v", callMsg.Error)
	}
	var tr ToolResult
	if err := json.Unmarshal(callMsg.Result, &tr); err != nil {
		t.Fatalf("decode ToolResult: %v", err)
	}
	if tr.IsError || len(tr.Content) == 0 || tr.Content[0].Text != "approved" {
		t.Fatalf("unexpected ToolResult: %+v", tr)
	}

	// 4. DELETE /mcp terminates session
	sseCancel()
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/mcp", nil)
	delReq.Header.Set(SessionHeader, sid)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE /mcp: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", delResp.StatusCode)
	}
}

func TestHTTPHandler_ProtocolVersionHeader(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	ts := httptest.NewServer(s.HTTPHandler(HTTPServerOptions{}))
	defer ts.Close()

	// 1. Unknown MCP-Protocol-Version header -> 400 JSON error (POST, GET, DELETE).
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		}
		req, _ := http.NewRequest(method, ts.URL+"/mcp", body)
		req.Header.Set(ProtocolVersionHeader, "1999-01-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s unknown proto: %v", method, err)
		}
		var m Message
		derr := json.NewDecoder(resp.Body).Decode(&m)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s unknown proto status = %d, want 400", method, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("%s unknown proto Content-Type = %q, want application/json", method, ct)
		}
		if derr != nil || m.Error == nil || m.Error.Code != CodeInvalidRequest {
			t.Fatalf("%s unknown proto body = %+v (err=%v)", method, m, derr)
		}
	}

	// 2. Initialize with 2025-06-18 echoes negotiated 2025-06-18 header.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`
	initReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(initBody))
	initReq.Header.Set(ProtocolVersionHeader, "2025-06-18")
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatalf("initialize 2025-06-18: %v", err)
	}
	_ = initResp.Body.Close()
	if got := initResp.Header.Get(ProtocolVersionHeader); got != ProtocolVersion202506 {
		t.Fatalf("init header %s = %q, want %q", ProtocolVersionHeader, got, ProtocolVersion202506)
	}
	sid := initResp.Header.Get(SessionHeader)

	// 3. Subsequent POST ping + notification + SSE GET keep echoing session's negotiated version.
	pingReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
	pingReq.Header.Set(SessionHeader, sid)
	pingReq.Header.Set(ProtocolVersionHeader, "2025-06-18")
	pingResp, err := http.DefaultClient.Do(pingReq)
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	_ = pingResp.Body.Close()
	if pingResp.StatusCode != http.StatusOK {
		t.Fatalf("ping status = %d, want 200", pingResp.StatusCode)
	}
	if got := pingResp.Header.Get(ProtocolVersionHeader); got != ProtocolVersion202506 {
		t.Fatalf("ping header %s = %q, want %q", ProtocolVersionHeader, got, ProtocolVersion202506)
	}

	notifReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notifReq.Header.Set(SessionHeader, sid)
	notifResp, err := http.DefaultClient.Do(notifReq)
	if err != nil {
		t.Fatalf("notification: %v", err)
	}
	_ = notifResp.Body.Close()
	if notifResp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", notifResp.StatusCode)
	}
	if got := notifResp.Header.Get(ProtocolVersionHeader); got != ProtocolVersion202506 {
		t.Fatalf("notification header %s = %q, want %q", ProtocolVersionHeader, got, ProtocolVersion202506)
	}

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp", nil)
	sseReq.Header.Set(SessionHeader, sid)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE GET: %v", err)
	}
	_ = sseResp.Body.Close()
	if got := sseResp.Header.Get(ProtocolVersionHeader); got != ProtocolVersion202506 {
		t.Fatalf("SSE header %s = %q, want %q", ProtocolVersionHeader, got, ProtocolVersion202506)
	}

	// 4. Default session initialized with 2025-11-25 echoes 2025-11-25.
	init25Req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"c","version":"2"}}}`))
	init25Resp, err := http.DefaultClient.Do(init25Req)
	if err != nil {
		t.Fatalf("initialize 2025-11-25: %v", err)
	}
	_ = init25Resp.Body.Close()
	if got := init25Resp.Header.Get(ProtocolVersionHeader); got != ProtocolVersion {
		t.Fatalf("init25 header %s = %q, want %q", ProtocolVersionHeader, got, ProtocolVersion)
	}
}

func TestHTTPHandler_OAuthProtectedResourceMetadata(t *testing.T) {
	s := NewServer("uta", "1.0.0")

	// 1. Auth disabled -> 404.
	noAuthTS := httptest.NewServer(s.HTTPHandler(HTTPServerOptions{}))
	defer noAuthTS.Close()
	respNoAuth, err := http.Get(noAuthTS.URL + "/.well-known/oauth-protected-resource")
	if err != nil {
		t.Fatalf("GET metadata (no auth): %v", err)
	}
	_ = respNoAuth.Body.Close()
	if respNoAuth.StatusCode != http.StatusNotFound {
		t.Fatalf("status without token = %d, want 404", respNoAuth.StatusCode)
	}

	// 2. Auth enabled -> 200 JSON (bearer header indicator only, zero external IdP).
	authTS := httptest.NewServer(s.HTTPHandler(HTTPServerOptions{Token: "tok-123"}))
	defer authTS.Close()

	resp, err := http.Get(authTS.URL + "/.well-known/oauth-protected-resource")
	if err != nil {
		t.Fatalf("GET metadata (auth): %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status with token = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var raw map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if raw["resource"] != authTS.URL+"/mcp" {
		t.Fatalf("resource = %v, want %s/mcp", raw["resource"], authTS.URL)
	}
	methods, ok := raw["bearer_methods_supported"].([]any)
	if !ok || len(methods) != 1 || methods[0] != "header" {
		t.Fatalf("bearer_methods_supported = %v, want [header]", raw["bearer_methods_supported"])
	}
	if _, hasIdP := raw["authorization_servers"]; hasIdP {
		t.Fatalf("expected no external authorization_servers, got %v", raw["authorization_servers"])
	}

	// 3. Method not allowed on POST.
	postResp, err := http.Post(authTS.URL+"/.well-known/oauth-protected-resource", "application/json", nil)
	if err != nil {
		t.Fatalf("POST metadata: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST metadata status = %d, want 405", postResp.StatusCode)
	}

	// 4. Evil origin rejected on metadata endpoint.
	evilReq, _ := http.NewRequest(http.MethodGet, authTS.URL+"/.well-known/oauth-protected-resource", nil)
	evilReq.Header.Set("Origin", "https://evil.example.com")
	evilResp, err := http.DefaultClient.Do(evilReq)
	if err != nil {
		t.Fatalf("GET metadata evil origin: %v", err)
	}
	_ = evilResp.Body.Close()
	if evilResp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil origin metadata status = %d, want 403", evilResp.StatusCode)
	}

	// 5. 401 WWW-Authenticate advertises resource_metadata URL.
	unauthReq, _ := http.NewRequest(http.MethodPost, authTS.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("POST /mcp unauth: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}
	wwwAuth := unauthResp.Header.Get("WWW-Authenticate")
	if !strings.Contains(wwwAuth, "Bearer") || !strings.Contains(wwwAuth, authTS.URL+"/.well-known/oauth-protected-resource") {
		t.Fatalf("WWW-Authenticate = %q", wwwAuth)
	}
}

func TestHTTPHandler_SessionCapacityAndTTLEviction(t *testing.T) {
	origMax := maxHTTPSessions
	origTTL := httpSessionTTL
	origNow := httpNowFunc
	t.Cleanup(func() {
		maxHTTPSessions = origMax
		httpSessionTTL = origTTL
		httpNowFunc = origNow
	})

	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	maxHTTPSessions = 4
	httpSessionTTL = 10 * time.Minute
	httpNowFunc = func() time.Time { return now }

	s := NewServer("uta", "1.0.0")
	handler := s.HTTPHandler(HTTPServerOptions{})

	postWithSID := func(sid string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Host = "127.0.0.1"
		req.Header.Set(SessionHeader, sid)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST sid=%q status = %d, want 200", sid, rec.Code)
		}
	}

	// Fill up to capacity (4) with monotonically advancing timestamps.
	for i := 0; i < 4; i++ {
		now = now.Add(time.Second)
		postWithSID(fmt.Sprintf("sess-%d", i))
	}
	s.httpMu.Lock()
	if got := len(s.httpSessions); got != 4 {
		s.httpMu.Unlock()
		t.Fatalf("len(httpSessions) = %d, want 4", got)
	}
	s.httpMu.Unlock()

	// Touch sess-0 so sess-1 becomes the least-recently-used session.
	now = now.Add(time.Second)
	postWithSID("sess-0")

	// Adding 6 more arbitrary Mcp-Session-Id values must stay bounded at 4.
	for i := 4; i < 10; i++ {
		now = now.Add(time.Second)
		postWithSID(fmt.Sprintf("sess-%d", i))
	}
	s.httpMu.Lock()
	if got := len(s.httpSessions); got != 4 {
		s.httpMu.Unlock()
		t.Fatalf("bounded len(httpSessions) = %d, want 4", got)
	}
	if _, ok := s.httpSessions["sess-1"]; ok {
		s.httpMu.Unlock()
		t.Fatalf("expected evicted LRU session sess-1 to be absent")
	}
	for _, keep := range []string{"sess-6", "sess-7", "sess-8", "sess-9"} {
		if _, ok := s.httpSessions[keep]; !ok {
			s.httpMu.Unlock()
			t.Fatalf("expected recent session %q to remain", keep)
		}
	}
	s.httpMu.Unlock()

	// Advance past idle TTL (10m) and send one new request: all prior idle
	// sessions must be evicted leaving only the fresh session.
	now = now.Add(15 * time.Minute)
	postWithSID("sess-fresh")

	s.httpMu.Lock()
	defer s.httpMu.Unlock()
	if got := len(s.httpSessions); got != 1 {
		t.Fatalf("after TTL eviction len(httpSessions) = %d, want 1 (%v)", got, s.httpSessions)
	}
	if _, ok := s.httpSessions["sess-fresh"]; !ok {
		t.Fatalf("expected sess-fresh to remain after TTL eviction")
	}
}

func TestServer_HandleMessageConcurrent(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	_ = s.RegisterTool(Tool{Name: "echo"}, func(_ context.Context, args json.RawMessage) ToolResult {
		return TextResult(string(args))
	})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			listResp := s.HandleMessage(context.Background(), Message{
				JSONRPC: "2.0",
				ID:      json.RawMessage("1"),
				Method:  "tools/list",
			})
			if listResp == nil || listResp.Error != nil {
				t.Errorf("worker %d tools/list failed: %+v", i, listResp)
				return
			}
			callParams, _ := json.Marshal(map[string]any{
				"name":      "echo",
				"arguments": map[string]int{"n": i},
			})
			callResp := s.HandleMessage(context.Background(), Message{
				JSONRPC: "2.0",
				ID:      json.RawMessage("1"),
				Method:  "tools/call",
				Params:  callParams,
			})
			if callResp == nil || callResp.Error != nil {
				t.Errorf("worker %d tools/call failed: %+v", i, callResp)
			}
		}()
	}
	wg.Wait()
}
