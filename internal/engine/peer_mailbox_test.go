package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

type mcpHTTPWorkerClient struct {
	endpoint  string
	token     string
	sessionID string
	client    *http.Client
}

func newMCPHTTPWorkerClient(endpoint, token string) *mcpHTTPWorkerClient {
	return &mcpHTTPWorkerClient{
		endpoint: endpoint,
		token:    token,
		client:   &http.Client{Timeout: 10 * time.Second},
	}
}

func (c *mcpHTTPWorkerClient) rpc(t *testing.T, id int, method string, params any) mcp.Message {
	t.Helper()
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		rawParams = b
	}
	reqMsg := mcp.Message{
		JSONRPC: "2.0",
		ID:      json.RawMessage(jsonNumber(id)),
		Method:  method,
		Params:  rawParams,
	}
	body, err := json.Marshal(reqMsg)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.sessionID != "" {
		req.Header.Set(mcp.SessionHeader, c.sessionID)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		t.Fatalf("POST %s (%s): %v", c.endpoint, method, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST %s (%s) status = %d, body = %s", c.endpoint, method, resp.StatusCode, string(raw))
	}
	if sid := resp.Header.Get(mcp.SessionHeader); sid != "" {
		c.sessionID = sid
	}
	var out mcp.Message
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response (%s): %v", method, err)
	}
	if out.Error != nil {
		t.Fatalf("rpc error (%s): %+v", method, out.Error)
	}
	return out
}

func (c *mcpHTTPWorkerClient) initialize(t *testing.T, name string) {
	t.Helper()
	c.rpc(t, 1, "initialize", map[string]any{
		"protocolVersion": mcp.ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": name, "version": "1.0.0"},
	})
}

func (c *mcpHTTPWorkerClient) callTool(t *testing.T, id int, tool string, args map[string]any) mcp.ToolResult {
	t.Helper()
	msg := c.rpc(t, id, "tools/call", map[string]any{
		"name":      tool,
		"arguments": args,
	})
	var res mcp.ToolResult
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		t.Fatalf("unmarshal tool result (%s): %v", tool, err)
	}
	return res
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestPeerMailbox_EndToEndClaudeAndCodexWorkers(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "mailbox.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	mb := whiteboard.NewMailbox(st)
	ctx := context.Background()
	srv, err := StartPeerMailbox(ctx, mb, "sess-cross-vendor")
	if err != nil {
		t.Fatalf("StartPeerMailbox: %v", err)
	}
	defer func() { _ = srv.Close(context.Background()) }()

	// 1. Verify strictly loopback URL and 32-byte hex Bearer token.
	u, err := url.Parse(srv.URL())
	if err != nil {
		t.Fatalf("parse URL %q: %v", srv.URL(), err)
	}
	if u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Path != "/mcp" {
		t.Fatalf("unexpected endpoint URL: %q", srv.URL())
	}
	if len(srv.Token()) != 64 {
		t.Fatalf("token len = %d, want 64 hex chars (32 bytes)", len(srv.Token()))
	}

	// 2. Verify missing or invalid Bearer token is rejected with 401.
	for _, hdr := range []string{"", "Bearer wrong-token"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("unauth POST: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth header %q: status = %d, want 401", hdr, resp.StatusCode)
		}
	}

	// 3. Initialize two independent worker clients (claude + codex) and inspect tool metadata.
	claude := newMCPHTTPWorkerClient(srv.URL(), srv.Token())
	codex := newMCPHTTPWorkerClient(srv.URL(), srv.Token())
	claude.initialize(t, "claude")
	codex.initialize(t, "codex")

	listMsg := claude.rpc(t, 2, "tools/list", nil)
	var listBody struct {
		Tools []mcp.Tool `json:"tools"`
	}
	if err := json.Unmarshal(listMsg.Result, &listBody); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listBody.Tools) != 4 {
		t.Fatalf("tools count = %d, want 4", len(listBody.Tools))
	}
	toolsByName := map[string]mcp.Tool{}
	for _, tool := range listBody.Tools {
		toolsByName[tool.Name] = tool
		if tool.Annotations == nil {
			t.Fatalf("tool %q missing ToolAnnotations", tool.Name)
		}
		if tool.Annotations.ReadOnlyHint == nil || tool.Annotations.DestructiveHint == nil ||
			tool.Annotations.IdempotentHint == nil || tool.Annotations.OpenWorldHint == nil {
			t.Fatalf("tool %q has incomplete ToolAnnotations: %+v", tool.Name, tool.Annotations)
		}
		if *tool.Annotations.DestructiveHint || *tool.Annotations.OpenWorldHint {
			t.Errorf("tool %q unexpected destructive/openWorld hints: %+v", tool.Name, tool.Annotations)
		}
	}
	if !*toolsByName["board_read"].Annotations.ReadOnlyHint || !*toolsByName["board_wait"].Annotations.ReadOnlyHint {
		t.Errorf("board_read and board_wait must set readOnlyHint=true")
	}
	if *toolsByName["board_post"].Annotations.ReadOnlyHint || *toolsByName["task_claim"].Annotations.ReadOnlyHint {
		t.Errorf("board_post and task_claim must set readOnlyHint=false")
	}

	// 4. Mid-turn peer coordination: codex parks on board_wait, claude posts a
	//    schema contract via board_post, and codex wakes immediately and receives it.
	const schemaContract = `{"endpoint":"/v2/orders","request":{"order_id":"string","cents":"int64"}}`
	type waitOutcome struct {
		res     mcp.ToolResult
		elapsed time.Duration
	}
	waitCh := make(chan waitOutcome, 1)
	go func() {
		t0 := time.Now()
		res := codex.callTool(t, 10, "board_wait", map[string]any{
			"since":           0,
			"to":              "codex",
			"timeout_seconds": 10,
		})
		waitCh <- waitOutcome{res: res, elapsed: time.Since(t0)}
	}()

	time.Sleep(35 * time.Millisecond)
	postTime := time.Now()
	postRes := claude.callTool(t, 11, "board_post", map[string]any{
		"sender": "claude",
		"to":     "all",
		"kind":   "contract",
		"body":   schemaContract,
	})
	if postRes.IsError || len(postRes.Content) == 0 {
		t.Fatalf("board_post failed: %+v", postRes)
	}
	var posted whiteboard.PeerMessage
	if err := json.Unmarshal([]byte(postRes.Content[0].Text), &posted); err != nil {
		t.Fatalf("decode board_post result: %v", err)
	}

	var gotWait waitOutcome
	select {
	case gotWait = <-waitCh:
	case <-time.After(3 * time.Second):
		t.Fatal("codex board_wait did not wake after claude board_post")
	}
	if gotWait.res.IsError {
		t.Fatalf("board_wait error: %+v", gotWait.res)
	}
	if sincePost := time.Since(postTime); sincePost > time.Second {
		t.Fatalf("codex wakeup too slow (%v)", sincePost)
	}
	var waitPayload struct {
		Messages []whiteboard.PeerMessage `json:"messages"`
		LastSeq  int64                    `json:"last_seq"`
		Count    int                      `json:"count"`
		TimedOut bool                     `json:"timed_out"`
	}
	if err := json.Unmarshal([]byte(gotWait.res.Content[0].Text), &waitPayload); err != nil {
		t.Fatalf("decode board_wait payload: %v", err)
	}
	if waitPayload.TimedOut || waitPayload.Count != 1 || waitPayload.LastSeq != posted.Seq {
		t.Fatalf("unexpected board_wait payload: %+v", waitPayload)
	}
	if waitPayload.Messages[0].Sender != "claude" || waitPayload.Messages[0].Body != schemaContract || waitPayload.Messages[0].Kind != "contract" {
		t.Fatalf("codex received wrong contract message: %+v", waitPayload.Messages[0])
	}

	// Verify board_read cursor + redaction end-to-end.
	secretRes := codex.callTool(t, 12, "board_post", map[string]any{
		"sender": "codex",
		"to":     "claude",
		"body":   "ack contract; token sk-ant-api03-1234567890abcdef1234567890abcdef",
	})
	if secretRes.IsError {
		t.Fatalf("codex board_post failed: %+v", secretRes)
	}
	readRes := claude.callTool(t, 13, "board_read", map[string]any{
		"since": posted.Seq,
		"to":    "claude",
		"limit": 10,
	})
	if readRes.IsError {
		t.Fatalf("board_read failed: %+v", readRes)
	}
	var readPayload struct {
		Messages []whiteboard.PeerMessage `json:"messages"`
		LastSeq  int64                    `json:"last_seq"`
		Count    int                      `json:"count"`
	}
	if err := json.Unmarshal([]byte(readRes.Content[0].Text), &readPayload); err != nil {
		t.Fatalf("decode board_read payload: %v", err)
	}
	if readPayload.Count != 1 || strings.Contains(readPayload.Messages[0].Body, "sk-ant-") || !strings.Contains(readPayload.Messages[0].Body, "[REDACTED:anthropic-key]") {
		t.Fatalf("unexpected board_read payload: %+v", readPayload)
	}

	// 5. Both claude and codex race concurrently on task_claim -> EXACTLY ONE winner!
	type claimOutcome struct {
		worker  string
		claimed bool
		claim   whiteboard.TaskClaim
	}
	startRace := make(chan struct{})
	outcomes := make(chan claimOutcome, 2)
	var wg sync.WaitGroup
	for _, entry := range []struct {
		name   string
		client *mcpHTTPWorkerClient
		id     int
	}{
		{name: "claude", client: claude, id: 20},
		{name: "codex", client: codex, id: 21},
	} {
		wg.Add(1)
		go func(name string, client *mcpHTTPWorkerClient, id int) {
			defer wg.Done()
			<-startRace
			res := client.callTool(t, id, "task_claim", map[string]any{
				"task_id": "orders-v2-handler",
				"owner":   name,
				"action":  "claim",
				"note":    "implementing handler",
			})
			if res.IsError {
				t.Errorf("%s task_claim returned error: %+v", name, res)
				return
			}
			var payload struct {
				Claimed bool                 `json:"claimed"`
				Action  string               `json:"action"`
				Claim   whiteboard.TaskClaim `json:"claim"`
			}
			if err := json.Unmarshal([]byte(res.Content[0].Text), &payload); err != nil {
				t.Errorf("%s decode task_claim: %v", name, err)
				return
			}
			outcomes <- claimOutcome{worker: name, claimed: payload.Claimed, claim: payload.Claim}
		}(entry.name, entry.client, entry.id)
	}
	close(startRace)
	wg.Wait()
	close(outcomes)

	var winner, loser string
	for o := range outcomes {
		if o.claimed {
			if winner != "" {
				t.Fatalf("two winners claimed the same task: %q and %q", winner, o.worker)
			}
			winner = o.worker
		} else {
			loser = o.worker
		}
	}
	if winner == "" || loser == "" {
		t.Fatalf("expected 1 winner and 1 loser, got winner=%q loser=%q", winner, loser)
	}

	// Loser cannot mark winner's task done.
	loserClient := claude
	winnerClient := codex
	if winner == "claude" {
		winnerClient = claude
		loserClient = codex
	}
	hijackRes := loserClient.callTool(t, 22, "task_claim", map[string]any{
		"task_id": "orders-v2-handler",
		"owner":   loser,
		"action":  "done",
	})
	if !hijackRes.IsError {
		t.Fatalf("expected non-owner done to return tool error, got %+v", hijackRes)
	}

	// Winner releases -> loser claims -> loser marks done.
	relRes := winnerClient.callTool(t, 23, "task_claim", map[string]any{
		"task_id": "orders-v2-handler",
		"owner":   winner,
		"action":  "release",
		"note":    "handing off",
	})
	if relRes.IsError {
		t.Fatalf("winner release failed: %+v", relRes)
	}
	reclaimRes := loserClient.callTool(t, 24, "task_claim", map[string]any{
		"task_id": "orders-v2-handler",
		"owner":   loser,
		"action":  "claim",
		"note":    "taking over",
	})
	var reclaimPayload struct {
		Claimed bool                 `json:"claimed"`
		Claim   whiteboard.TaskClaim `json:"claim"`
	}
	if err := json.Unmarshal([]byte(reclaimRes.Content[0].Text), &reclaimPayload); err != nil {
		t.Fatalf("decode reclaim: %v", err)
	}
	if !reclaimPayload.Claimed || reclaimPayload.Claim.Owner != loser {
		t.Fatalf("reclaim = %+v, want claimed=true owner=%q", reclaimPayload, loser)
	}
	doneRes := loserClient.callTool(t, 25, "task_claim", map[string]any{
		"task_id": "orders-v2-handler",
		"owner":   loser,
		"action":  "done",
		"note":    "implemented and tested",
	})
	if doneRes.IsError {
		t.Fatalf("loser done failed: %+v", doneRes)
	}
}

func TestPeerMailbox_BoardWaitTimeoutReturnsEmpty(t *testing.T) {
	mb := whiteboard.NewMailbox(nil)
	srv, err := StartPeerMailbox(context.Background(), mb, "sess-timeout")
	if err != nil {
		t.Fatalf("StartPeerMailbox: %v", err)
	}
	defer func() { _ = srv.Close(context.Background()) }()

	worker := newMCPHTTPWorkerClient(srv.URL(), srv.Token())
	worker.initialize(t, "codex")

	res := worker.callTool(t, 2, "board_wait", map[string]any{
		"since":           0,
		"to":              "codex",
		"timeout_seconds": 0.08,
	})
	if res.IsError {
		t.Fatalf("board_wait timeout returned error: %+v", res)
	}
	var payload struct {
		Messages []whiteboard.PeerMessage `json:"messages"`
		Count    int                      `json:"count"`
		TimedOut bool                     `json:"timed_out"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &payload); err != nil {
		t.Fatalf("decode timeout payload: %v", err)
	}
	if !payload.TimedOut || payload.Count != 0 || len(payload.Messages) != 0 {
		t.Fatalf("unexpected timeout payload: %+v", payload)
	}
}

func TestPeerMailbox_CloseUnblocksInFlightBoardWait(t *testing.T) {
	mb := whiteboard.NewMailbox(nil)
	srv, err := StartPeerMailbox(context.Background(), mb, "sess-close")
	if err != nil {
		t.Fatalf("StartPeerMailbox: %v", err)
	}

	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		reqBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"board_wait","arguments":{"since":0,"to":"codex","timeout_seconds":30}}}`
		req, _ := http.NewRequest(http.MethodPost, srv.URL(), strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+srv.Token())
		close(started)
		resp, err := http.DefaultClient.Do(req)
		if err == nil && resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()

	<-started
	time.Sleep(40 * time.Millisecond)

	t0 := time.Now()
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if dt := time.Since(t0); dt > time.Second {
		t.Fatalf("Close took too long (%v) — in-flight board_wait did not cancel promptly", dt)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("in-flight board_wait HTTP client did not return after Close")
	}
}

func TestPeerMailbox_WriteMCPConfigFile_FreshAndMerge(t *testing.T) {
	mb := whiteboard.NewMailbox(nil)
	srv, err := StartPeerMailbox(context.Background(), mb, "sess-cfg")
	if err != nil {
		t.Fatalf("StartPeerMailbox: %v", err)
	}
	defer func() { _ = srv.Close(context.Background()) }()

	dir := t.TempDir()

	// 1. Fresh config file with strict 0600 permissions.
	freshPath, err := srv.WriteMCPConfigFile(dir, "")
	if err != nil {
		t.Fatalf("WriteMCPConfigFile fresh: %v", err)
	}
	info, err := os.Stat(freshPath)
	if err != nil {
		t.Fatalf("stat freshPath: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("freshPath perm = %o, want 0600", perm)
	}
	var freshDoc struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	raw, err := os.ReadFile(freshPath)
	if err != nil {
		t.Fatalf("read freshPath: %v", err)
	}
	if err := json.Unmarshal(raw, &freshDoc); err != nil {
		t.Fatalf("parse freshPath: %v", err)
	}
	entry, ok := freshDoc.MCPServers[PeerMailboxMCPServerName]
	if !ok {
		t.Fatalf("missing %q in mcpServers: %+v", PeerMailboxMCPServerName, freshDoc.MCPServers)
	}
	if entry.Type != "http" || entry.URL != srv.URL() || entry.Headers["Authorization"] != "Bearer "+srv.Token() {
		t.Fatalf("unexpected uta_board entry: %+v", entry)
	}

	// 2. Merge into existing base MCP config preserving stdio servers.
	basePath := filepath.Join(dir, "base.mcp.json")
	baseBody := `{"mcpServers":{"github":{"command":"npx","args":["-y","@modelcontextprotocol/server-github"],"env":{"GITHUB_TOKEN":"tok"}}}}`
	if err := os.WriteFile(basePath, []byte(baseBody), 0o600); err != nil {
		t.Fatalf("write base config: %v", err)
	}
	mergedPath, err := srv.WriteMCPConfigFile(dir, basePath)
	if err != nil {
		t.Fatalf("WriteMCPConfigFile merged: %v", err)
	}
	mInfo, err := os.Stat(mergedPath)
	if err != nil {
		t.Fatalf("stat mergedPath: %v", err)
	}
	if perm := mInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mergedPath perm = %o, want 0600", perm)
	}
	mergedRaw, err := os.ReadFile(mergedPath)
	if err != nil {
		t.Fatalf("read mergedPath: %v", err)
	}
	var mergedDoc map[string]any
	if err := json.Unmarshal(mergedRaw, &mergedDoc); err != nil {
		t.Fatalf("parse mergedPath: %v", err)
	}
	servers := mergedDoc["mcpServers"].(map[string]any)
	if _, ok := servers["github"]; !ok {
		t.Fatalf("base server 'github' lost during merge: %+v", servers)
	}
	if _, ok := servers[PeerMailboxMCPServerName]; !ok {
		t.Fatalf("server %q missing after merge: %+v", PeerMailboxMCPServerName, servers)
	}

	// 3. Invalid base JSON returns clean error without leaking token.
	badBase := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badBase, []byte("{not valid json"), 0o600); err != nil {
		t.Fatalf("write badBase: %v", err)
	}
	if _, err := srv.WriteMCPConfigFile(dir, badBase); err == nil {
		t.Fatal("expected error for malformed base MCP config")
	} else if strings.Contains(err.Error(), srv.Token()) {
		t.Fatalf("error leaked bearer token: %v", err)
	}
}

func TestPeerMailbox_PromptHintAndAllowPatterns(t *testing.T) {
	hint := PeerMailboxPromptHint("codex", []string{"codex", "claude", "gemini", "claude", " "})
	for _, want := range []string{
		"uta_board",
		"`codex`",
		"claude, gemini",
		"board_post",
		"board_read",
		"board_wait",
		"task_claim",
	} {
		if !strings.Contains(hint, want) {
			t.Errorf("PromptHint missing %q:\n%s", want, hint)
		}
	}
	if strings.Contains(hint, "Active sibling peers: codex") {
		t.Errorf("PromptHint must exclude self from sibling peer list:\n%s", hint)
	}

	patterns := PeerMailboxAllowPatterns()
	want := []string{
		"mcp__uta_board__board_post",
		"mcp__uta_board__board_read",
		"mcp__uta_board__board_wait",
		"mcp__uta_board__task_claim",
	}
	if len(patterns) != len(want) {
		t.Fatalf("patterns = %v, want %v", patterns, want)
	}
	for i := range want {
		if patterns[i] != want[i] {
			t.Errorf("patterns[%d] = %q, want %q", i, patterns[i], want[i])
		}
	}
}
