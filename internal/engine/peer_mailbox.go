package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// PeerMailboxMCPServerName is the canonical MCP server key written into
// materialized MCP config files for the ephemeral peer-mailbox server.
const PeerMailboxMCPServerName = "uta_board"

const (
	peerMailboxEndpointPath       = "/mcp"
	peerMailboxDefaultReadLimit   = 50
	peerMailboxMaxReadLimit       = 200
	peerMailboxDefaultWaitSeconds = 15
	peerMailboxMaxWaitSeconds     = 30
)

// PeerMailboxServer runs an ephemeral loopback Streamable HTTP MCP server
// exposing mid-turn peer-mailbox tools (board_post, board_read, board_wait,
// task_claim) authenticated by a per-session random Bearer token.
type PeerMailboxServer struct {
	sessionID string
	mailbox   *whiteboard.Mailbox
	token     string
	url       string

	mcpSrv  *mcp.Server
	httpSrv *http.Server
	ln      net.Listener

	srvCancel context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// StartPeerMailbox starts an ephemeral loopback MCP server bound strictly to
// 127.0.0.1:0 with a cryptographically random 32-byte hex Bearer token.
// Callers must invoke Close when the orchestration session completes.
func StartPeerMailbox(ctx context.Context, mailbox *whiteboard.Mailbox, sessionID string) (*PeerMailboxServer, error) {
	if mailbox == nil {
		return nil, errors.New("peer mailbox: mailbox is required")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("peer mailbox: session_id is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var tokenBytes [32]byte
	if _, err := rand.Read(tokenBytes[:]); err != nil {
		return nil, fmt.Errorf("peer mailbox: generate token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes[:])

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("peer mailbox: listen loopback: %w", err)
	}

	mcpSrv := mcp.NewServer("uta-peer-mailbox", "1.0.0")
	if err := registerPeerMailboxTools(mcpSrv, mailbox, sessionID); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("peer mailbox: register tools: %w", err)
	}

	srvCtx, srvCancel := context.WithCancel(ctx)
	httpSrv := &http.Server{
		Handler:           mcpSrv.HTTPHandler(mcp.HTTPServerOptions{Token: token, Path: peerMailboxEndpointPath}),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return srvCtx
		},
	}

	srv := &PeerMailboxServer{
		sessionID: sessionID,
		mailbox:   mailbox,
		token:     token,
		url:       "http://" + ln.Addr().String() + peerMailboxEndpointPath,
		mcpSrv:    mcpSrv,
		httpSrv:   httpSrv,
		ln:        ln,
		srvCancel: srvCancel,
		done:      make(chan struct{}),
	}

	go func() {
		defer close(srv.done)
		_ = httpSrv.Serve(ln)
	}()

	return srv, nil
}

// URL returns the Streamable HTTP MCP endpoint URL (http://127.0.0.1:<port>/mcp).
func (s *PeerMailboxServer) URL() string {
	if s == nil {
		return ""
	}
	return s.url
}

// Token returns the per-session random Bearer token required on all MCP requests.
func (s *PeerMailboxServer) Token() string {
	if s == nil {
		return ""
	}
	return s.token
}

// SessionID returns the orchestration session ID bound to this server.
func (s *PeerMailboxServer) SessionID() string {
	if s == nil {
		return ""
	}
	return s.sessionID
}

// Close cancels in-flight waits, shuts down the HTTP server, and waits for its
// serving goroutine to exit. Safe to call multiple times or on a nil receiver.
func (s *PeerMailboxServer) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.srvCancel()
		shutdownCtx := ctx
		var cancel context.CancelFunc
		if shutdownCtx == nil {
			shutdownCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		err := s.httpSrv.Shutdown(shutdownCtx)
		if err != nil {
			_ = s.httpSrv.Close()
			if !errors.Is(err, http.ErrServerClosed) {
				s.closeErr = err
			}
		}
		<-s.done
	})
	return s.closeErr
}

// WriteMCPConfigFile writes a `.mcp.json`-shaped configuration file under dir
// (or os.TempDir() when dir is empty) with 0600 permissions containing the
// "uta_board" Streamable HTTP MCP server entry. When baseMCPConfigPath is
// non-empty, its existing JSON fields and mcpServers entries are preserved and
// "uta_board" is merged in cleanly.
func (s *PeerMailboxServer) WriteMCPConfigFile(dir, baseMCPConfigPath string) (string, error) {
	if s == nil {
		return "", errors.New("peer mailbox: server is nil")
	}
	doc := make(map[string]any)
	servers := make(map[string]any)

	baseMCPConfigPath = strings.TrimSpace(baseMCPConfigPath)
	if baseMCPConfigPath != "" {
		raw, err := os.ReadFile(baseMCPConfigPath)
		if err != nil {
			return "", fmt.Errorf("peer mailbox: read base mcp config: %w", err)
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &doc); err != nil {
				return "", fmt.Errorf("peer mailbox: parse base mcp config: invalid JSON")
			}
			if existing, ok := doc["mcpServers"]; ok && existing != nil {
				m, ok := existing.(map[string]any)
				if !ok {
					return "", errors.New("peer mailbox: base mcp config mcpServers must be a JSON object")
				}
				for k, v := range m {
					servers[k] = v
				}
			}
		}
	}

	servers[PeerMailboxMCPServerName] = map[string]any{
		"type": "http",
		"url":  s.url,
		"headers": map[string]string{
			"Authorization": "Bearer " + s.token,
		},
	}
	doc["mcpServers"] = servers

	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", fmt.Errorf("peer mailbox: marshal mcp config: %w", err)
	}
	body = append(body, '\n')

	dir = strings.TrimSpace(dir)
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("peer mailbox: mkdir %q: %w", dir, err)
		}
	}
	f, err := os.CreateTemp(dir, "uta-peer-mcp-*.json")
	if err != nil {
		return "", fmt.Errorf("peer mailbox: create temp mcp config: %w", err)
	}
	path := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("peer mailbox: chmod mcp config: %w", err)
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("peer mailbox: write mcp config: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("peer mailbox: close mcp config: %w", err)
	}
	return path, nil
}

// PeerMailboxAllowPatterns returns the sorted Claude/MCP pre-approve tool
// patterns for the peer mailbox server's four tools.
func PeerMailboxAllowPatterns() []string {
	return []string{
		MCPClaudeToolName(PeerMailboxMCPServerName, "board_post"),
		MCPClaudeToolName(PeerMailboxMCPServerName, "board_read"),
		MCPClaudeToolName(PeerMailboxMCPServerName, "board_wait"),
		MCPClaudeToolName(PeerMailboxMCPServerName, "task_claim"),
	}
}

// PeerMailboxPromptHint returns a concise prompt block instructing a worker on
// how to coordinate mid-turn with sibling workers via the uta_board MCP tools.
func PeerMailboxPromptHint(workerID string, peerIDs []string) string {
	id := strings.TrimSpace(workerID)
	if id == "" {
		id = "worker"
	}
	seen := map[string]struct{}{id: {}}
	var peers []string
	for _, raw := range peerIDs {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		peers = append(peers, p)
	}

	var b strings.Builder
	b.WriteString("## Shared Peer Mailbox (`")
	b.WriteString(PeerMailboxMCPServerName)
	b.WriteString("` MCP)\n")
	fmt.Fprintf(&b, "Your worker ID is `%s`.", id)
	if len(peers) > 0 {
		fmt.Fprintf(&b, " Active sibling peers: %s.", strings.Join(peers, ", "))
	}
	b.WriteString("\nYou can coordinate mid-turn with sibling workers using these MCP tools:\n")
	fmt.Fprintf(&b, "- `board_read(since, to=%q, limit)`: read new peer messages after sequence `since`.\n", id)
	fmt.Fprintf(&b, "- `board_post(sender=%q, to=\"all\"|<peer>, kind, body)`: publish API/schema contracts, file ownership, questions, or handoffs.\n", id)
	fmt.Fprintf(&b, "- `board_wait(since, to=%q, timeout_seconds)`: wait without polling until a matching peer message arrives (max 30s).\n", id)
	fmt.Fprintf(&b, "- `task_claim(task_id, owner=%q, action=\"claim\"|\"done\"|\"release\", note)`: atomically claim open work slices and mark them done or released to avoid duplicate edits.\n", id)
	return b.String()
}

func registerPeerMailboxTools(srv *mcp.Server, mailbox *whiteboard.Mailbox, sessionID string) error {
	if err := srv.RegisterTool(mcp.Tool{
		Name:        "board_post",
		Title:       "Post Peer Board Message",
		Description: "Post a message to the shared session peer mailbox so sibling workers can read or wake on it. Secrets are automatically redacted.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"sender": {"type": "string", "description": "Sender worker or subtask identifier."},
				"to": {"type": "string", "description": "Target worker/subtask ID or 'all' for broadcast (default 'all')."},
				"body": {"type": "string", "description": "Message body (schema contract, note, question, or handoff)."},
				"kind": {"type": "string", "description": "Optional message kind such as 'note', 'contract', 'question', 'blocker', or 'handoff' (default 'note')."}
			},
			"required": ["sender", "body"],
			"additionalProperties": false
		}`),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Post Peer Board Message",
			ReadOnlyHint:    mcp.BoolPtr(false),
			DestructiveHint: mcp.BoolPtr(false),
			IdempotentHint:  mcp.BoolPtr(false),
			OpenWorldHint:   mcp.BoolPtr(false),
		},
	}, func(ctx context.Context, raw json.RawMessage) mcp.ToolResult {
		var args struct {
			Sender string `json:"sender"`
			To     string `json:"to"`
			Body   string `json:"body"`
			Kind   string `json:"kind"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return mcp.ArgError("board_post: %v", err)
		}
		if strings.TrimSpace(args.Sender) == "" {
			return mcp.ArgError("sender is required")
		}
		if strings.TrimSpace(args.Body) == "" {
			return mcp.ArgError("body is required")
		}
		if strings.TrimSpace(args.To) == "" {
			args.To = "all"
		}
		msg, err := mailbox.Post(ctx, sessionID, args.Sender, args.To, args.Kind, args.Body)
		if err != nil {
			return mcp.ErrorResult(err.Error())
		}
		return jsonTextResult(msg)
	}); err != nil {
		return err
	}

	if err := srv.RegisterTool(mcp.Tool{
		Name:        "board_read",
		Title:       "Read Peer Board Messages",
		Description: "Read messages from the shared session peer mailbox strictly after sequence cursor since.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"since": {"type": "integer", "minimum": 0, "description": "Return messages with seq > since (default 0)."},
				"to": {"type": "string", "description": "Optional worker/subtask ID to filter messages addressed to this worker or 'all'. Omit to read all session messages."},
				"limit": {"type": "integer", "minimum": 1, "maximum": 200, "description": "Maximum number of messages to return (default 50, max 200)."}
			},
			"additionalProperties": false
		}`),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Read Peer Board Messages",
			ReadOnlyHint:    mcp.BoolPtr(true),
			DestructiveHint: mcp.BoolPtr(false),
			IdempotentHint:  mcp.BoolPtr(true),
			OpenWorldHint:   mcp.BoolPtr(false),
		},
	}, func(ctx context.Context, raw json.RawMessage) mcp.ToolResult {
		var args struct {
			Since int64  `json:"since"`
			To    string `json:"to"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return mcp.ArgError("board_read: %v", err)
		}
		if args.Since < 0 {
			return mcp.ArgError("since must be >= 0")
		}
		limit := args.Limit
		if limit <= 0 {
			limit = peerMailboxDefaultReadLimit
		}
		if limit > peerMailboxMaxReadLimit {
			limit = peerMailboxMaxReadLimit
		}
		msgs, err := mailbox.Read(ctx, sessionID, args.Since, args.To, limit)
		if err != nil {
			return mcp.ErrorResult(err.Error())
		}
		if msgs == nil {
			msgs = []whiteboard.PeerMessage{}
		}
		lastSeq := args.Since
		if len(msgs) > 0 {
			lastSeq = msgs[len(msgs)-1].Seq
		}
		return jsonTextResult(map[string]any{
			"messages": msgs,
			"last_seq": lastSeq,
			"count":    len(msgs),
		})
	}); err != nil {
		return err
	}

	if err := srv.RegisterTool(mcp.Tool{
		Name:        "board_wait",
		Title:       "Wait for Peer Board Messages",
		Description: "Wait efficiently without busy polling until at least one new matching message arrives after since, or until timeout_seconds elapses (capped at 30s).",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"since": {"type": "integer", "minimum": 0, "description": "Wait for messages with seq > since (default 0)."},
				"to": {"type": "string", "description": "Optional worker/subtask ID to wake on messages addressed to this worker or 'all'. Omit to wake on any session message."},
				"timeout_seconds": {"type": "number", "minimum": 0.05, "maximum": 30, "description": "Maximum seconds to wait (default 15, capped at 30)."}
			},
			"additionalProperties": false
		}`),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Wait for Peer Board Messages",
			ReadOnlyHint:    mcp.BoolPtr(true),
			DestructiveHint: mcp.BoolPtr(false),
			IdempotentHint:  mcp.BoolPtr(true),
			OpenWorldHint:   mcp.BoolPtr(false),
		},
	}, func(ctx context.Context, raw json.RawMessage) mcp.ToolResult {
		var args struct {
			Since          int64   `json:"since"`
			To             string  `json:"to"`
			TimeoutSeconds float64 `json:"timeout_seconds"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return mcp.ArgError("board_wait: %v", err)
		}
		if args.Since < 0 {
			return mcp.ArgError("since must be >= 0")
		}
		timeoutSec := args.TimeoutSeconds
		if timeoutSec <= 0 {
			timeoutSec = peerMailboxDefaultWaitSeconds
		}
		if timeoutSec > peerMailboxMaxWaitSeconds {
			timeoutSec = peerMailboxMaxWaitSeconds
		}
		timeout := time.Duration(timeoutSec * float64(time.Second))
		msgs, err := mailbox.Wait(ctx, sessionID, args.Since, args.To, timeout)
		if err != nil {
			return mcp.ErrorResult(err.Error())
		}
		if msgs == nil {
			msgs = []whiteboard.PeerMessage{}
		}
		lastSeq := args.Since
		if len(msgs) > 0 {
			lastSeq = msgs[len(msgs)-1].Seq
		}
		return jsonTextResult(map[string]any{
			"messages":  msgs,
			"last_seq":  lastSeq,
			"count":     len(msgs),
			"timed_out": len(msgs) == 0,
		})
	}); err != nil {
		return err
	}

	if err := srv.RegisterTool(mcp.Tool{
		Name:        "task_claim",
		Title:       "Claim or Update Shared Task",
		Description: "Atomically claim an open task or mark an owned task as done or released so sibling workers avoid duplicate work.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"task_id": {"type": "string", "description": "Unique identifier of the task or work slice."},
				"owner": {"type": "string", "description": "Worker or subtask identifier performing the action."},
				"action": {"type": "string", "enum": ["claim", "done", "release"], "description": "Action to perform: 'claim', 'done', or 'release'."},
				"note": {"type": "string", "description": "Optional note about the claim, completion, or release reason."}
			},
			"required": ["task_id", "owner", "action"],
			"additionalProperties": false
		}`),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Claim or Update Shared Task",
			ReadOnlyHint:    mcp.BoolPtr(false),
			DestructiveHint: mcp.BoolPtr(false),
			IdempotentHint:  mcp.BoolPtr(true),
			OpenWorldHint:   mcp.BoolPtr(false),
		},
	}, func(ctx context.Context, raw json.RawMessage) mcp.ToolResult {
		var args struct {
			TaskID string `json:"task_id"`
			Owner  string `json:"owner"`
			Action string `json:"action"`
			Note   string `json:"note"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return mcp.ArgError("task_claim: %v", err)
		}
		if strings.TrimSpace(args.TaskID) == "" {
			return mcp.ArgError("task_id is required")
		}
		if strings.TrimSpace(args.Owner) == "" {
			return mcp.ArgError("owner is required")
		}
		switch strings.ToLower(strings.TrimSpace(args.Action)) {
		case "claim":
			claim, acquired, err := mailbox.Claim(ctx, sessionID, args.TaskID, args.Owner, args.Note)
			if err != nil {
				return mcp.ErrorResult(err.Error())
			}
			return jsonTextResult(map[string]any{
				"claimed": acquired,
				"action":  "claim",
				"claim":   claim,
			})
		case "done":
			if err := mailbox.Release(ctx, sessionID, args.TaskID, args.Owner, "done", args.Note); err != nil {
				return mcp.ErrorResult(err.Error())
			}
			return jsonTextResult(map[string]any{
				"updated": true,
				"action":  "done",
				"task_id": strings.TrimSpace(args.TaskID),
				"owner":   strings.TrimSpace(args.Owner),
				"status":  "done",
			})
		case "release":
			if err := mailbox.Release(ctx, sessionID, args.TaskID, args.Owner, "released", args.Note); err != nil {
				return mcp.ErrorResult(err.Error())
			}
			return jsonTextResult(map[string]any{
				"updated": true,
				"action":  "release",
				"task_id": strings.TrimSpace(args.TaskID),
				"owner":   strings.TrimSpace(args.Owner),
				"status":  "released",
			})
		default:
			return mcp.ArgError("action must be one of claim, done, release (got %q)", args.Action)
		}
	}); err != nil {
		return err
	}

	return nil
}

func jsonTextResult(v any) mcp.ToolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return mcp.ErrorResult("marshal result: " + err.Error())
	}
	return mcp.TextResult(string(b))
}
