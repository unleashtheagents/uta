package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// ElicitAction enumerates the user actions an MCP client may return for
// elicitation/create.
type ElicitAction string

const (
	ElicitAccept  ElicitAction = "accept"
	ElicitDecline ElicitAction = "decline"
	ElicitCancel  ElicitAction = "cancel"
)

// Elicitation mode values per MCP 2025-11-25.
const (
	ElicitModeForm = "form"
	ElicitModeURL  = "url"
)

// ElicitRequest is the server-to-client params payload for elicitation/create
// (MCP 2025-06-18 Form Mode and MCP 2025-11-25 URL Mode).
type ElicitRequest struct {
	Mode            string          `json:"mode,omitempty"`
	Message         string          `json:"message"`
	RequestedSchema json.RawMessage `json:"requestedSchema,omitempty"`
	URL             string          `json:"url,omitempty"`
	ElicitationID   string          `json:"elicitationId,omitempty"`
}

// ElicitResult is the client's response payload for elicitation/create.
type ElicitResult struct {
	Action  ElicitAction   `json:"action"`
	Content map[string]any `json:"content,omitempty"`
}

type mcpSession struct {
	id         string
	mu         sync.RWMutex
	proto      string
	elicitForm bool
	elicitURL  bool
	writeFn    func(*Message) error
}

func (ms *mcpSession) setNegotiated(proto string, elicitForm, elicitURL bool) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.proto = proto
	ms.elicitForm = elicitForm
	ms.elicitURL = elicitURL
}

func (ms *mcpSession) protocolVersion() string {
	if ms == nil {
		return ProtocolVersion
	}
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	if ms.proto == "" {
		return ProtocolVersion
	}
	return ms.proto
}

func (ms *mcpSession) supportsElicitation() bool {
	if ms == nil {
		return false
	}
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	return ms.elicitForm
}

func (ms *mcpSession) supportsURLElicitation() bool {
	if ms == nil {
		return false
	}
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	return ms.elicitURL
}

func (ms *mcpSession) setWriter(fn func(*Message) error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.writeFn = fn
}

func (ms *mcpSession) send(msg *Message) error {
	if ms == nil {
		return errors.New("mcp session is nil")
	}
	ms.mu.RLock()
	fn := ms.writeFn
	ms.mu.RUnlock()
	if fn == nil {
		return errors.New("mcp session has no outbound stream")
	}
	return fn(msg)
}

func (ms *mcpSession) hasWriter() bool {
	if ms == nil {
		return false
	}
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	return ms.writeFn != nil
}

type sessionCtxKey struct{}
type requestWriterCtxKey struct{}

func withSession(ctx context.Context, sess *mcpSession) context.Context {
	return context.WithValue(ctx, sessionCtxKey{}, sess)
}

func withRequestWriter(ctx context.Context, fn func(*Message) error) context.Context {
	return context.WithValue(ctx, requestWriterCtxKey{}, fn)
}

func requestWriterFromContext(ctx context.Context) func(*Message) error {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(requestWriterCtxKey{}).(func(*Message) error)
	return fn
}

func (s *Server) setDefaultSession(sess *mcpSession) {
	s.clientReqMu.Lock()
	defer s.clientReqMu.Unlock()
	s.defaultSession = sess
}

func (s *Server) clearDefaultSession(sess *mcpSession) {
	s.clientReqMu.Lock()
	defer s.clientReqMu.Unlock()
	if s.defaultSession == sess {
		s.defaultSession = nil
	}
}

func (s *Server) getDefaultSession() *mcpSession {
	s.clientReqMu.Lock()
	defer s.clientReqMu.Unlock()
	return s.defaultSession
}

func (s *Server) sessionFromContext(ctx context.Context) *mcpSession {
	if ctx != nil {
		if sess, ok := ctx.Value(sessionCtxKey{}).(*mcpSession); ok && sess != nil {
			return sess
		}
	}
	return s.getDefaultSession()
}

// CanElicit reports whether the client on ctx advertised form-mode elicitation
// capability during initialize (including empty {} for backward compatibility)
// and has an outbound transport capable of receiving server-initiated requests.
func (s *Server) CanElicit(ctx context.Context) bool {
	sess := s.sessionFromContext(ctx)
	if !sess.supportsElicitation() {
		return false
	}
	return sess.hasWriter() || requestWriterFromContext(ctx) != nil
}

// CanElicitURL reports whether the client on ctx advertised URL-mode
// elicitation capability (capabilities.elicitation.url) during initialize
// and has an outbound transport capable of receiving server-initiated requests.
func (s *Server) CanElicitURL(ctx context.Context) bool {
	sess := s.sessionFromContext(ctx)
	if !sess.supportsURLElicitation() {
		return false
	}
	return sess.hasWriter() || requestWriterFromContext(ctx) != nil
}

// RequestClient sends a bidirectional JSON-RPC 2.0 request from the server to
// the connected client and waits for the matching response or ctx cancellation.
func (s *Server) RequestClient(ctx context.Context, method string, params any) (*Message, error) {
	sess := s.sessionFromContext(ctx)
	if sess == nil {
		return nil, errors.New("mcp server: no active client session")
	}

	idNum := s.nextClientReqID.Add(1)
	key := strconv.FormatInt(idNum, 10)
	idRaw := json.RawMessage(key)

	var paramsRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("marshal %s params: %w", method, err)
		}
		paramsRaw = b
	}

	ch := make(chan *Message, 1)
	s.clientReqMu.Lock()
	s.pendingClient[key] = ch
	s.clientReqMu.Unlock()
	defer func() {
		s.clientReqMu.Lock()
		delete(s.pendingClient, key)
		s.clientReqMu.Unlock()
	}()

	req := &Message{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	}

	var sendErr error
	if sess.hasWriter() {
		sendErr = sess.send(req)
	} else if rw := requestWriterFromContext(ctx); rw != nil {
		sendErr = rw(req)
	} else {
		sendErr = errors.New("mcp server: no outbound stream for client request")
	}
	if sendErr != nil {
		return nil, fmt.Errorf("send %s: %w", method, sendErr)
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case resp, ok := <-ch:
		if !ok || resp == nil {
			return nil, errors.New("mcp server: client connection closed before response")
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("mcp client error (%d): %s", resp.Error.Code, resp.Error.Message)
		}
		return resp, nil
	}
}

// Elicit sends an elicitation/create request to an elicitation-capable client.
func (s *Server) Elicit(ctx context.Context, req ElicitRequest) (ElicitResult, error) {
	if req.Mode == ElicitModeURL {
		return s.ElicitURL(ctx, req.Message, req.URL, req.ElicitationID)
	}
	if !s.CanElicit(ctx) {
		return ElicitResult{}, errors.New("mcp client does not support elicitation")
	}
	if len(req.RequestedSchema) == 0 {
		req.RequestedSchema = json.RawMessage(`{"type":"object","properties":{"approved":{"type":"boolean"}},"required":["approved"]}`)
	}
	resp, err := s.RequestClient(ctx, "elicitation/create", req)
	if err != nil {
		return ElicitResult{}, err
	}
	var out ElicitResult
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return ElicitResult{}, fmt.Errorf("decode elicitation/create result: %w", err)
	}
	return out, nil
}

// ElicitURL sends a URL-mode elicitation/create request (MCP 2025-11-25) to a
// client that advertised capabilities.elicitation.url. Only http and https URLs
// with a non-empty host and a non-empty elicitation ID are permitted.
func (s *Server) ElicitURL(ctx context.Context, msg, rawURL, id string) (ElicitResult, error) {
	trimmedURL := strings.TrimSpace(rawURL)
	if trimmedURL == "" {
		return ElicitResult{}, errors.New("elicitation URL is required")
	}
	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		return ElicitResult{}, errors.New("elicitation ID is required")
	}
	u, err := url.Parse(trimmedURL)
	if err != nil {
		return ElicitResult{}, fmt.Errorf("invalid elicitation URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return ElicitResult{}, fmt.Errorf("elicitation URL must use http or https scheme with a host: %q", scheme)
	}
	if !s.CanElicitURL(ctx) {
		return ElicitResult{}, errors.New("mcp client does not support URL-mode elicitation")
	}
	req := ElicitRequest{
		Mode:          ElicitModeURL,
		Message:       msg,
		URL:           trimmedURL,
		ElicitationID: trimmedID,
	}
	resp, err := s.RequestClient(ctx, "elicitation/create", req)
	if err != nil {
		return ElicitResult{}, err
	}
	var out ElicitResult
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return ElicitResult{}, fmt.Errorf("decode elicitation/create result: %w", err)
	}
	return out, nil
}

func (s *Server) deliverClientResponse(msg *Message) {
	key := idKey(msg.ID)
	if key == "" {
		return
	}
	s.clientReqMu.Lock()
	ch, ok := s.pendingClient[key]
	if ok {
		delete(s.pendingClient, key)
	}
	s.clientReqMu.Unlock()
	if ok {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (s *Server) failPendingClient(err error) {
	s.clientReqMu.Lock()
	pending := s.pendingClient
	s.pendingClient = map[string]chan *Message{}
	s.clientReqMu.Unlock()
	msg := err.Error()
	for _, ch := range pending {
		select {
		case ch <- &Message{Error: &RPCError{Code: CodeInternalError, Message: msg}}:
		default:
		}
		close(ch)
	}
}
