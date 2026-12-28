// Package acp implements the Agent Client Protocol (ACP) JSON-RPC 2.0 server
// over stdio so ACP-native editors (Zed, JetBrains, Neovim, VS Code) can drive
// uta directly as a multi-agent AI Director with live plan, tool-call, and
// streaming text updates.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/trajectory"
)

// ProtocolVersion is the ACP integer protocol version negotiated during initialize.
const ProtocolVersion = 1

// Message is a JSON-RPC 2.0 request, notification, or response envelope.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is a JSON-RPC 2.0 error payload.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// PromptRunRequest describes one IDE turn delegated to uta's Supervisor.
type PromptRunRequest struct {
	ACPSessionID   string
	PriorSessionID string
	Cwd            string
	Goal           string
	Mode           string
}

// PromptRunResult is returned by RunnerFunc when a turn finishes.
type PromptRunResult struct {
	EngineSessionID string
	FinalAnswer     string
	StreamedText    bool
}

// RunnerFunc executes a goal and publishes trajectory events onto bus while running.
type RunnerFunc func(ctx context.Context, req PromptRunRequest, bus *trajectory.Bus) (PromptRunResult, error)

type acpSession struct {
	id              string
	cwd             string
	mode            string
	engineSessionID string
}

// Server speaks ACP JSON-RPC 2.0 over line-delimited stdio.
type Server struct {
	name    string
	version string
	runner  RunnerFunc

	mu       sync.Mutex
	sessions map[string]*acpSession
	cancels  map[string]context.CancelFunc

	writeMu sync.Mutex
}

// NewServer constructs an ACP stdio server backed by runner.
func NewServer(name, version string, runner RunnerFunc) *Server {
	return &Server{
		name:     name,
		version:  version,
		runner:   runner,
		sessions: map[string]*acpSession{},
		cancels:  map[string]context.CancelFunc{},
	}
}

// Serve processes ACP JSON-RPC 2.0 messages until r reaches EOF or ctx is cancelled.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "")

	var writeErr error
	write := func(msg *Message) {
		if msg == nil {
			return
		}
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		if writeErr != nil {
			return
		}
		if err := enc.Encode(msg); err != nil {
			writeErr = err
		}
	}

	var wg sync.WaitGroup
	for sc.Scan() {
		select {
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		default:
		}
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var msg Message
		if err := json.Unmarshal([]byte(raw), &msg); err != nil {
			write(errResp(json.RawMessage("null"), CodeParseError, "parse error: "+err.Error()))
			continue
		}
		if msg.Method == "session/prompt" && len(msg.ID) > 0 && string(msg.ID) != "null" {
			wg.Add(1)
			go func(m Message) {
				defer wg.Done()
				write(s.handlePrompt(ctx, m.ID, m.Params, write))
			}(msg)
			continue
		}
		write(s.handleSync(msg))
	}
	wg.Wait()
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return writeErr
}

func (s *Server) handleSync(msg Message) *Message {
	isNotif := len(msg.ID) == 0 || string(msg.ID) == "null"
	switch msg.Method {
	case "initialize":
		res := map[string]any{
			"protocolVersion": ProtocolVersion,
			"agentCapabilities": map[string]any{
				"loadSession": true,
				"promptCapabilities": map[string]any{
					"embeddedContext": true,
					"image":           false,
				},
			},
			"agentInfo": map[string]any{
				"name":    s.name,
				"title":   "uta — AI Director & Multi-Agent Coordinator",
				"version": s.version,
			},
		}
		return okResp(msg.ID, res)

	case "initialized", "notifications/initialized":
		return nil

	case "ping":
		return okResp(msg.ID, map[string]any{})

	case "session/new":
		var p struct {
			Cwd  string `json:"cwd"`
			Mode string `json:"mode"`
		}
		if len(msg.Params) > 0 {
			_ = json.Unmarshal(msg.Params, &p)
		}
		sid := "acp-" + uuid.NewString()
		s.mu.Lock()
		s.sessions[sid] = &acpSession{id: sid, cwd: p.Cwd, mode: p.Mode}
		s.mu.Unlock()
		return okResp(msg.ID, map[string]any{
			"sessionId": sid,
			"modes": map[string]any{
				"currentModeId": firstNonEmpty(p.Mode, "default"),
				"availableModes": []map[string]any{
					{"id": "default", "name": "Director (Default)", "description": "DAG decomposition across available agents"},
					{"id": "dev", "name": "Developer", "description": "Full edit/test/worktree engineering mode"},
					{"id": "audit", "name": "Security Audit", "description": "Read-only hash-chained audit mode"},
					{"id": "research", "name": "Deep Research", "description": "Parallel multi-agent synthesis"},
					{"id": "ops", "name": "Operations", "description": "Guarded operational diagnosis and remediation"},
				},
			},
		})

	case "session/load":
		var p struct {
			SessionID string `json:"sessionId"`
			Cwd       string `json:"cwd"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil || strings.TrimSpace(p.SessionID) == "" {
			return errResp(msg.ID, CodeInvalidParams, "sessionId is required")
		}
		s.mu.Lock()
		if _, exists := s.sessions[p.SessionID]; !exists {
			s.sessions[p.SessionID] = &acpSession{
				id:              p.SessionID,
				cwd:             p.Cwd,
				engineSessionID: strings.TrimPrefix(p.SessionID, "acp-"),
			}
		}
		s.mu.Unlock()
		return okResp(msg.ID, map[string]any{"sessionId": p.SessionID})

	case "session/set_mode":
		var p struct {
			SessionID string `json:"sessionId"`
			ModeID    string `json:"modeId"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil || p.SessionID == "" {
			return errResp(msg.ID, CodeInvalidParams, "sessionId and modeId are required")
		}
		s.mu.Lock()
		if sess, ok := s.sessions[p.SessionID]; ok {
			sess.mode = p.ModeID
		}
		s.mu.Unlock()
		return okResp(msg.ID, map[string]any{})

	case "session/cancel":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(msg.Params, &p) == nil && p.SessionID != "" {
			s.mu.Lock()
			cancel := s.cancels[p.SessionID]
			s.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		}
		if isNotif {
			return nil
		}
		return okResp(msg.ID, map[string]any{})

	default:
		if isNotif {
			return nil
		}
		return errResp(msg.ID, CodeMethodNotFound, "method not found: "+msg.Method)
	}
}

type contentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Resource *struct {
		URI  string `json:"uri"`
		Text string `json:"text"`
	} `json:"resource,omitempty"`
}

func (s *Server) handlePrompt(parent context.Context, id, paramsRaw json.RawMessage, write func(*Message)) *Message {
	var p struct {
		SessionID string         `json:"sessionId"`
		Prompt    []contentBlock `json:"prompt"`
	}
	if err := json.Unmarshal(paramsRaw, &p); err != nil {
		return errResp(id, CodeInvalidParams, "invalid session/prompt params: "+err.Error())
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return errResp(id, CodeInvalidParams, "sessionId is required")
	}
	goal := extractPromptGoal(p.Prompt)
	if strings.TrimSpace(goal) == "" {
		return errResp(id, CodeInvalidParams, "prompt contains no text")
	}
	if s.runner == nil {
		return errResp(id, CodeInternalError, "ACP runner is not configured")
	}

	s.mu.Lock()
	sess, ok := s.sessions[p.SessionID]
	if !ok {
		sess = &acpSession{id: p.SessionID}
		s.sessions[p.SessionID] = sess
	}
	priorEngineSession := sess.engineSessionID
	cwd := sess.cwd
	mode := sess.mode
	promptCtx, cancel := context.WithCancel(parent)
	if prev := s.cancels[p.SessionID]; prev != nil {
		prev()
	}
	s.cancels[p.SessionID] = cancel
	s.mu.Unlock()

	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.cancels, p.SessionID)
		s.mu.Unlock()
	}()

	bus := trajectory.NewBus()
	streamedChunks := false
	bridgeDone := make(chan struct{})
	events := bus.Subscribe(256)
	go func() {
		defer close(bridgeDone)
		type planEntry struct {
			id      string
			content string
			status  string
		}
		var entries []planEntry
		subtaskToSpec := map[string]string{}

		emitUpdate := func(update map[string]any) {
			b, err := json.Marshal(map[string]any{
				"sessionId": p.SessionID,
				"update":    update,
			})
			if err != nil {
				return
			}
			write(&Message{
				JSONRPC: "2.0",
				Method:  "session/update",
				Params:  b,
			})
		}
		emitPlan := func() {
			if len(entries) == 0 {
				return
			}
			wire := make([]map[string]any, 0, len(entries))
			for _, e := range entries {
				wire = append(wire, map[string]any{
					"content":  e.content,
					"status":   e.status,
					"priority": "medium",
				})
			}
			emitUpdate(map[string]any{
				"sessionUpdate": "plan",
				"entries":       wire,
			})
		}

		for ev := range events {
			switch ev.Kind {
			case trajectory.PlanProposed:
				var pl struct {
					Subtasks []struct {
						ID     string `json:"id"`
						Title  string `json:"title"`
						Worker string `json:"worker"`
					} `json:"subtasks"`
				}
				if json.Unmarshal(ev.Payload, &pl) == nil && len(pl.Subtasks) > 0 {
					entries = entries[:0]
					for i, st := range pl.Subtasks {
						sid := firstNonEmpty(st.ID, fmt.Sprintf("s%d", i+1))
						label := firstNonEmpty(st.Title, sid)
						if st.Worker != "" {
							label = fmt.Sprintf("[%s @%s] %s", sid, st.Worker, label)
						} else {
							label = fmt.Sprintf("[%s] %s", sid, label)
						}
						entries = append(entries, planEntry{id: sid, content: label, status: "pending"})
					}
					emitPlan()
				}
			case trajectory.SubtaskStarted:
				var st struct {
					SpecID string `json:"spec_id"`
				}
				if json.Unmarshal(ev.Payload, &st) == nil && st.SpecID != "" {
					subtaskToSpec[ev.SubtaskID] = st.SpecID
					for i := range entries {
						if entries[i].id == st.SpecID {
							entries[i].status = "in_progress"
						}
					}
					emitPlan()
				}
			case trajectory.SubtaskCompleted:
				specID := subtaskToSpec[ev.SubtaskID]
				for i := range entries {
					if entries[i].id == specID {
						entries[i].status = "completed"
					}
				}
				emitPlan()
			case trajectory.SubtaskFailed:
				specID := subtaskToSpec[ev.SubtaskID]
				for i := range entries {
					if entries[i].id == specID {
						entries[i].status = "failed"
					}
				}
				emitPlan()
			case trajectory.SubtaskToolCall:
				var tc struct {
					ID        string          `json:"id"`
					ToolName  string          `json:"tool_name"`
					Name      string          `json:"name"`
					Tool      string          `json:"tool"`
					Arguments json.RawMessage `json:"arguments"`
					Input     json.RawMessage `json:"input"`
					Args      json.RawMessage `json:"args"`
				}
				if json.Unmarshal(ev.Payload, &tc) == nil {
					toolTitle := firstNonEmpty(tc.ToolName, tc.Name, tc.Tool)
					if toolTitle != "" {
						callID := tc.ID
						if callID == "" {
							callID = ev.SubtaskID + ":" + fmt.Sprint(ev.Seq)
						}
						rawInput := acpRawFieldString(tc.Arguments, tc.Input, tc.Args)
						emitUpdate(map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    callID,
							"title":         toolTitle,
							"status":        "in_progress",
							"rawInput":      rawInput,
						})
					}
				}
			case trajectory.SubtaskToolResult:
				var tr struct {
					ToolCallID string `json:"tool_call_id"`
					ID         string `json:"id"`
					ToolName   string `json:"tool_name"`
					Name       string `json:"name"`
					Output     string `json:"output"`
					IsError    bool   `json:"is_error"`
				}
				if json.Unmarshal(ev.Payload, &tr) == nil {
					callID := firstNonEmpty(tr.ToolCallID, tr.ID)
					if callID == "" {
						callID = ev.SubtaskID + ":" + fmt.Sprint(ev.Seq)
					}
					st := "completed"
					if tr.IsError {
						st = "failed"
					}
					upd := map[string]any{
						"sessionUpdate": "tool_call_update",
						"toolCallId":    callID,
						"status":        st,
					}
					if tr.Output != "" {
						upd["rawOutput"] = tr.Output
					}
					emitUpdate(upd)
				}
			case trajectory.SubtaskAssistantText:
				var txt struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(ev.Payload, &txt) == nil && txt.Text != "" {
					// Only stream inline worker text when running a single-step / direct turn;
					// multi-subtask runs emit the synthesized FinalAnswer cleanly at completion.
					if len(entries) <= 1 {
						streamedChunks = true
						emitUpdate(map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content": map[string]any{
								"type": "text",
								"text": txt.Text,
							},
						})
					}
				}
			}
		}
	}()

	res, runErr := s.runner(promptCtx, PromptRunRequest{
		ACPSessionID:   p.SessionID,
		PriorSessionID: priorEngineSession,
		Cwd:            cwd,
		Goal:           goal,
		Mode:           mode,
	}, bus)
	bus.Shutdown()
	<-bridgeDone

	if res.EngineSessionID != "" {
		s.mu.Lock()
		if sess, exists := s.sessions[p.SessionID]; exists {
			sess.engineSessionID = res.EngineSessionID
		}
		s.mu.Unlock()
	}

	if runErr != nil {
		if errors.Is(runErr, context.Canceled) && parent.Err() == nil {
			return okResp(id, map[string]any{"stopReason": "cancelled"})
		}
		return errResp(id, CodeInternalError, runErr.Error())
	}

	if !streamedChunks && !res.StreamedText && strings.TrimSpace(res.FinalAnswer) != "" {
		b, err := json.Marshal(map[string]any{
			"sessionId": p.SessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content": map[string]any{
					"type": "text",
					"text": res.FinalAnswer,
				},
			},
		})
		if err == nil {
			write(&Message{JSONRPC: "2.0", Method: "session/update", Params: b})
		}
	}

	return okResp(id, map[string]any{
		"stopReason": "end_turn",
	})
}

func extractPromptGoal(blocks []contentBlock) string {
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case "resource":
			if b.Resource != nil && strings.TrimSpace(b.Resource.Text) != "" {
				header := b.Resource.URI
				if header == "" {
					header = "embedded-resource"
				}
				parts = append(parts, fmt.Sprintf("--- %s ---\n%s", header, b.Resource.Text))
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

func okResp(id json.RawMessage, result any) *Message {
	b, err := json.Marshal(result)
	if err != nil {
		return errResp(id, CodeInternalError, err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func errResp(id json.RawMessage, code int, message string) *Message {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &Message{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &RPCError{Code: code, Message: message},
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func acpRawFieldString(fields ...json.RawMessage) string {
	for _, raw := range fields {
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" || trimmed == "null" {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return trimmed
	}
	return ""
}
