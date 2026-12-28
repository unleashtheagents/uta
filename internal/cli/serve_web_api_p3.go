package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/acp"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/version"
)

// mutatingMCPTools lists registered MCP tools that execute providers, spend
// tokens, or write to persistent SQLite state. POST /api/mcp/invoke requires
// {"confirm": true} before running any tool in this map.
var mutatingMCPTools = map[string]string{
	"uta_run":            "launches a supervisor run that can invoke providers, modify workspace files, and spend tokens",
	"uta_mission_run":    "executes a steer mission program that invokes providers and spends tokens",
	"uta_audit":          "runs a Reflector audit across the target directory using providers and spending tokens",
	"uta_ideas_add":      "writes a new entry to the project improvement backlog database",
	"uta_whiteboard_set": "writes a new key/value entry to the inter-agent whiteboard database",
}

func registerWebP3Routes(mux *http.ServeMux, app *App, hub *webNotifyHub) {
	nonces := hitl.NewNonceCache(hitl.DefaultMaxNonces)
	a2aTasks := newA2ATaskRegistry(defaultMaxA2ATasks)
	mux.HandleFunc("POST /api/mcp/invoke", func(w http.ResponseWriter, r *http.Request) {
		handleWebMCPInvoke(w, r, app, hub)
	})
	mux.HandleFunc("GET /api/mcp/resource", func(w http.ResponseWriter, r *http.Request) {
		handleWebMCPResource(w, r, app)
	})
	mux.HandleFunc("GET /api/a2a/card", func(w http.ResponseWriter, r *http.Request) {
		handleWebA2ACard(w, r, app)
	})
	mux.HandleFunc("POST /api/a2a/rpc", func(w http.ResponseWriter, r *http.Request) {
		handleWebA2ARPC(w, r, app, hub, a2aTasks)
	})
	mux.HandleFunc("POST /api/hitl/callback", func(w http.ResponseWriter, r *http.Request) {
		handleWebHITLCallback(w, r, app, hub, nonces)
	})
}

func handleWebHITLCallback(w http.ResponseWriter, r *http.Request, app *App, hub *webNotifyHub, nonces *hitl.NonceCache) {
	secret := os.Getenv(hitlWebhookSecretEnv)
	if secret == "" || len(secret) < hitl.MinWebhookSecretBytes {
		writeJSONError(w, http.StatusServiceUnavailable, "HITL webhook callback disabled: "+hitlWebhookSecretEnv+" must be set (min 16 bytes)")
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	tok := strings.TrimSpace(req.Token)
	if tok == "" {
		writeJSONError(w, http.StatusUnauthorized, "signed callback token is required")
		return
	}

	now := time.Now().UTC()
	action, err := hitl.VerifySignedAction(secret, tok, now)
	if err != nil {
		if errors.Is(err, hitl.ErrEmptySecret) || errors.Is(err, hitl.ErrWeakSecret) {
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}

	if !isSafeHITLID(action.SessionID) || !isSafeHITLID(action.ActionID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session_id or action_id in token")
		return
	}

	pendingList, err := listPendingNonNil(app.StateDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var matched *hitl.Pending
	for _, p := range pendingList {
		if p != nil && p.SessionID == action.SessionID && p.ActionID == action.ActionID {
			matched = p
			break
		}
	}
	if matched == nil {
		writeJSONError(w, http.StatusNotFound, "pending HITL action not found")
		return
	}

	if !nonces.Use(action.Nonce, time.Unix(action.ExpiresAt, 0).UTC(), now) {
		writeJSONError(w, http.StatusConflict, "callback token nonce already used or cache full")
		return
	}

	sessionDir := hitl.SessionDir(app.StateDir, action.SessionID)
	chosenOption := ""
	if action.Decision == "deny" {
		reason := strings.TrimSpace(action.Reason)
		if reason == "" {
			reason = "denied via signed webhook callback"
		}
		if err := hitl.WriteDenial(sessionDir, action.ActionID, reason); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else {
		choice := strings.TrimSpace(action.Option)
		if len(matched.Options) > 0 {
			opt, ok := matchHITLOption(choice, matched.Options)
			if !ok {
				writeJSONError(w, http.StatusBadRequest, "option must match one of the pending choices")
				return
			}
			chosenOption = opt
		} else {
			chosenOption = choice
		}
		if err := hitl.WriteApprovalChoice(sessionDir, action.ActionID, chosenOption); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	if hub != nil {
		hub.notify()
	}
	resp := map[string]any{
		"ok":         true,
		"session_id": action.SessionID,
		"action_id":  action.ActionID,
		"decision":   action.Decision,
	}
	if chosenOption != "" {
		resp["option"] = chosenOption
	}
	writeJSONRedacted(w, http.StatusOK, resp)
}

func callMCPJSONRPC(ctx context.Context, srv *mcp.Server, method string, params any) (*mcp.Message, error) {
	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params != nil {
		reqObj["params"] = params
	}
	reqLine, err := json.Marshal(reqObj)
	if err != nil {
		return nil, err
	}
	reqLine = append(reqLine, '\n')

	var outBuf bytes.Buffer
	if err := srv.Serve(ctx, bytes.NewReader(reqLine), &outBuf); err != nil {
		return nil, err
	}

	sc := bufio.NewScanner(&outBuf)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg mcp.Message
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if len(msg.ID) > 0 && string(msg.ID) != "null" {
			return &msg, nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("mcp server returned no response for %s", method)
}

func listLiveMCPTools(ctx context.Context, srv *mcp.Server) ([]mcp.Tool, error) {
	msg, err := callMCPJSONRPC(ctx, srv, "tools/list", nil)
	if err != nil {
		return nil, err
	}
	if msg.Error != nil {
		return nil, fmt.Errorf("tools/list: %s", msg.Error.Message)
	}
	var body struct {
		Tools []mcp.Tool `json:"tools"`
	}
	if err := json.Unmarshal(msg.Result, &body); err != nil {
		return nil, err
	}
	if body.Tools == nil {
		return []mcp.Tool{}, nil
	}
	return body.Tools, nil
}

func handleWebMCPInvoke(w http.ResponseWriter, r *http.Request, app *App, hub *webNotifyHub) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
		Confirm   bool            `json:"confirm"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	toolName := strings.TrimSpace(req.Tool)
	if toolName == "" {
		writeJSONError(w, http.StatusBadRequest, "tool is required")
		return
	}

	args := bytes.TrimSpace(req.Arguments)
	if len(args) == 0 || bytes.Equal(args, []byte("null")) {
		args = json.RawMessage("{}")
	} else {
		if !json.Valid(args) || args[0] != '{' {
			writeJSONError(w, http.StatusBadRequest, "arguments must be a JSON object")
			return
		}
	}

	srv := newConfiguredMCPServer(app)
	tools, err := listLiveMCPTools(r.Context(), srv)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	exists := false
	for _, t := range tools {
		if t.Name == toolName {
			exists = true
			break
		}
	}
	if !exists {
		writeJSONError(w, http.StatusNotFound, "unknown tool: "+toolName)
		return
	}

	reason, isMutating := mutatingMCPTools[toolName]
	if isMutating && !req.Confirm {
		writeJSONRedacted(w, http.StatusConflict, map[string]any{
			"error":            fmt.Sprintf("tool %q has side effects (%s); pass \"confirm\": true to invoke", toolName, reason),
			"tool":             toolName,
			"requires_confirm": true,
		})
		return
	}

	start := time.Now()
	msg, err := callMCPJSONRPC(r.Context(), srv, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": json.RawMessage(args),
	})
	durMS := time.Since(start).Milliseconds()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if msg.Error != nil {
		switch msg.Error.Code {
		case mcp.CodeMethodNotFound:
			writeJSONError(w, http.StatusNotFound, msg.Error.Message)
		case mcp.CodeInvalidParams:
			writeJSONError(w, http.StatusBadRequest, msg.Error.Message)
		default:
			writeJSONError(w, http.StatusInternalServerError, msg.Error.Message)
		}
		return
	}

	var res mcp.ToolResult
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "decode tool result: "+err.Error())
		return
	}

	textParts := make([]string, 0, len(res.Content))
	cleanBlocks := make([]mcp.Content, len(res.Content))
	for i, c := range res.Content {
		cleanText, _ := redact.String(c.Text)
		cleanBlocks[i] = mcp.Content{
			Type: c.Type,
			Text: cleanText,
		}
		if cleanText != "" {
			textParts = append(textParts, cleanText)
		}
	}
	cleanResult := mcp.ToolResult{
		Content: cleanBlocks,
		IsError: res.IsError,
	}

	if isMutating && !res.IsError && hub != nil {
		hub.notify()
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":          !res.IsError,
		"tool":        toolName,
		"is_error":    res.IsError,
		"duration_ms": durMS,
		"content":     strings.Join(textParts, "\n"),
		"raw":         cleanResult,
	})
}

func handleWebMCPResource(w http.ResponseWriter, r *http.Request, app *App) {
	uri := strings.TrimSpace(r.URL.Query().Get("uri"))
	if uri == "" {
		writeJSONError(w, http.StatusBadRequest, "missing uri query parameter")
		return
	}

	srv := newConfiguredMCPServer(app)
	start := time.Now()
	msg, err := callMCPJSONRPC(r.Context(), srv, "resources/read", map[string]any{
		"uri": uri,
	})
	durMS := time.Since(start).Milliseconds()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if msg.Error != nil {
		switch msg.Error.Code {
		case mcp.CodeResourceNotFound:
			writeJSONError(w, http.StatusNotFound, msg.Error.Message)
		case mcp.CodeInvalidParams:
			writeJSONError(w, http.StatusBadRequest, msg.Error.Message)
		default:
			writeJSONError(w, http.StatusInternalServerError, msg.Error.Message)
		}
		return
	}

	var body struct {
		Contents []mcp.ResourceContents `json:"contents"`
	}
	if err := json.Unmarshal(msg.Result, &body); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "decode resource contents: "+err.Error())
		return
	}
	if body.Contents == nil {
		body.Contents = []mcp.ResourceContents{}
	}
	for i := range body.Contents {
		cleanText, _ := redact.String(body.Contents[i].Text)
		body.Contents[i].Text = cleanText
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":          true,
		"uri":         uri,
		"duration_ms": durMS,
		"contents":    body.Contents,
	})
}

type a2aAgentCard struct {
	Name               string           `json:"name"`
	Description        string           `json:"description"`
	Version            string           `json:"version"`
	URL                string           `json:"url"`
	RPCEndpoint        string           `json:"rpc_endpoint,omitempty"`
	Capabilities       a2aCapabilities  `json:"capabilities"`
	DefaultInputModes  []string         `json:"defaultInputModes"`
	DefaultOutputModes []string         `json:"defaultOutputModes"`
	Skills             []a2aSkill       `json:"skills"`
	Extensions         []a2aExtension   `json:"extensions"`
	Provider           *a2aProviderInfo `json:"provider,omitempty"`
}

type a2aProviderInfo struct {
	Organization string `json:"organization"`
	URL          string `json:"url"`
}

type a2aCapabilities struct {
	Streaming              bool `json:"streaming"`
	PushNotifications      bool `json:"pushNotifications"`
	StateTransitionHistory bool `json:"stateTransitionHistory"`
}

type a2aSkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags,omitempty"`
	InputModes  []string `json:"inputModes,omitempty"`
	OutputModes []string `json:"outputModes,omitempty"`
}

type a2aExtension struct {
	URI         string         `json:"uri"`
	Description string         `json:"description,omitempty"`
	Params      map[string]any `json:"params,omitempty"`
}

func safeLoopbackBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if r != nil && isLocalhostHost(r.Host) {
		return scheme + "://" + strings.TrimSpace(r.Host)
	}
	return "http://127.0.0.1:8080"
}

func mcpToolTags(name string) []string {
	tags := []string{"mcp"}
	if _, mut := mutatingMCPTools[name]; mut {
		tags = append(tags, "mutating")
	} else {
		tags = append(tags, "read-only")
	}
	switch {
	case strings.HasPrefix(name, "uta_whiteboard_"):
		tags = append(tags, "whiteboard")
	case strings.HasPrefix(name, "uta_ideas_") || strings.HasPrefix(name, "uta_improve_"):
		tags = append(tags, "ideas")
	case strings.HasPrefix(name, "uta_mission_"):
		tags = append(tags, "steer")
	case strings.HasPrefix(name, "uta_sessions_") || strings.HasPrefix(name, "uta_trajectory_"):
		tags = append(tags, "sessions")
	case strings.HasPrefix(name, "uta_providers_"):
		tags = append(tags, "providers")
	case name == "uta_audit":
		tags = append(tags, "audit")
	case name == "uta_run":
		tags = append(tags, "orchestration")
	}
	return tags
}

func handleWebA2ACard(w http.ResponseWriter, r *http.Request, app *App) {
	srv := newConfiguredMCPServer(app)
	tools, err := listLiveMCPTools(r.Context(), srv)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	skills := make([]a2aSkill, 0, len(tools))
	for _, t := range tools {
		skills = append(skills, a2aSkill{
			ID:          t.Name,
			Name:        t.Name,
			Description: t.Description,
			Tags:        mcpToolTags(t.Name),
			InputModes:  []string{"application/json"},
			OutputModes: []string{"text/plain", "application/json"},
		})
	}

	baseURL := safeLoopbackBaseURL(r)
	ver := version.Version
	if ver == "" {
		ver = "dev"
	}

	card := a2aAgentCard{
		Name:        "uta",
		Description: "Local-first multi-agent orchestration supervisor, steer mission runtime, and verifiable trajectory control plane.",
		Version:     ver,
		URL:         baseURL,
		RPCEndpoint: "/api/a2a/rpc",
		Capabilities: a2aCapabilities{
			Streaming:              true,
			PushNotifications:      false,
			StateTransitionHistory: true,
		},
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain", "application/json"},
		Skills:             skills,
		Extensions: []a2aExtension{
			{
				URI:         "urn:uta:protocol:mcp",
				Description: "Model Context Protocol (JSON-RPC 2.0 over stdio or Streamable HTTP)",
				Params: map[string]any{
					"protocol_version":  mcp.ProtocolVersion,
					"stdio_command":     "uta serve --mcp",
					"http_command":      "uta serve --mcp-http",
					"http_endpoint":     baseURL + "/mcp",
					"schema_endpoint":   baseURL + "/api/mcp/schema",
					"invoke_endpoint":   baseURL + "/api/mcp/invoke",
					"resource_endpoint": baseURL + "/api/mcp/resource",
				},
			},
			{
				URI:         "urn:uta:protocol:acp",
				Description: "Agent Client Protocol (JSON-RPC 2.0 over stdio for Zed, JetBrains, Neovim)",
				Params: map[string]any{
					"protocol_version": acp.DefaultProtocolVersion,
					"command":          "uta serve --acp",
					"config_endpoint":  baseURL + "/api/acp/config",
				},
			},
			{
				URI:         "urn:uta:protocol:ag-ui",
				Description: "Server-Sent Events stream for live trajectory, session, and HITL updates",
				Params: map[string]any{
					"stream_endpoint": baseURL + "/api/ag-ui/stream",
					"transport":       "text/event-stream",
				},
			},
		},
		Provider: &a2aProviderInfo{
			Organization: "unleashtheagents",
			URL:          "https://github.com/unleashtheagents/uta",
		},
	}

	writeJSONRedacted(w, http.StatusOK, card)
}
