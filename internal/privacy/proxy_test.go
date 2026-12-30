package privacy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// proxyTestMasker is a self-contained deterministic ProxyMasker for proxy tests.
type proxyTestMasker struct {
	mu      sync.Mutex
	forward map[string]string // real -> placeholder
	reverse map[string]string // placeholder -> real
	keys    []string          // sorted longest-first for deterministic Mask
	maskErr error
}

func proxyTestNewMasker(pairs map[string]string) *proxyTestMasker {
	m := &proxyTestMasker{
		forward: make(map[string]string, len(pairs)),
		reverse: make(map[string]string, len(pairs)),
		keys:    make([]string, 0, len(pairs)),
	}
	for realVal, tok := range pairs {
		m.forward[realVal] = tok
		m.reverse[tok] = realVal
		m.keys = append(m.keys, realVal)
	}
	sort.Slice(m.keys, func(i, j int) bool {
		if len(m.keys[i]) != len(m.keys[j]) {
			return len(m.keys[i]) > len(m.keys[j])
		}
		return m.keys[i] < m.keys[j]
	})
	return m
}

func (m *proxyTestMasker) Mask(_ context.Context, text string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maskErr != nil {
		return "", m.maskErr
	}
	out := text
	for _, k := range m.keys {
		out = strings.ReplaceAll(out, k, m.forward[k])
	}
	return out, nil
}

func (m *proxyTestMasker) Restore(text string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := text
	for tok, realVal := range m.reverse {
		out = strings.ReplaceAll(out, tok, realVal)
	}
	return out
}

func (m *proxyTestMasker) RestoreJSON(raw string) (string, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return "", err
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			return m.Restore(x)
		case []any:
			for i, elem := range x {
				x[i] = walk(elem)
			}
			return x
		case map[string]any:
			for k, elem := range x {
				x[k] = walk(elem)
			}
			return x
		default:
			return v
		}
	}
	restored := walk(parsed)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(restored); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func (m *proxyTestMasker) NewStreamBuffer() ProxyStreamBuffer {
	return &proxyTestStreamBuf{masker: m}
}

const (
	proxyTestTokenPrefix = "__UTA_"
	proxyTestMaxHoldLen  = 64
)

type proxyTestStreamBuf struct {
	masker *proxyTestMasker
	buf    string
}

func (b *proxyTestStreamBuf) Push(delta string) string {
	b.buf += delta
	b.buf = b.masker.Restore(b.buf)

	holdStart := proxyTestHoldbackIndex(b.buf)
	if holdStart < 0 {
		out := b.buf
		b.buf = ""
		return out
	}
	out := b.buf[:holdStart]
	b.buf = b.buf[holdStart:]
	return out
}

func (b *proxyTestStreamBuf) Flush() string {
	out := b.masker.Restore(b.buf)
	b.buf = ""
	return out
}

// proxyTestHoldbackIndex returns the start index of a trailing candidate
// incomplete placeholder ("__UTA_..." without closing "__", or a trailing
// prefix of "__UTA_"), or -1 if nothing needs to be held back.
func proxyTestHoldbackIndex(s string) int {
	if s == "" {
		return -1
	}
	// Check for an unclosed "__UTA_" token within the bounded tail window.
	windowStart := 0
	if len(s) > proxyTestMaxHoldLen {
		windowStart = len(s) - proxyTestMaxHoldLen
	}
	if idx := strings.LastIndex(s[windowStart:], proxyTestTokenPrefix); idx >= 0 {
		absIdx := windowStart + idx
		after := s[absIdx+len(proxyTestTokenPrefix):]
		if !strings.Contains(after, "__") && len(s)-absIdx < proxyTestMaxHoldLen {
			return absIdx
		}
	}
	// Check for any non-empty proper prefix of "__UTA_" at the end of s.
	maxPrefix := len(proxyTestTokenPrefix) - 1
	if len(s) < maxPrefix {
		maxPrefix = len(s)
	}
	for n := maxPrefix; n >= 1; n-- {
		if strings.HasSuffix(s, proxyTestTokenPrefix[:n]) {
			return len(s) - n
		}
	}
	return -1
}

type proxyTestParsedSSE struct {
	event string
	data  string
}

func proxyTestParseSSE(t *testing.T, body io.Reader) []proxyTestParsedSSE {
	t.Helper()
	var events []proxyTestParsedSSE
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var cur proxyTestParsedSSE
	var dataLines []string
	hasAny := false
	flush := func() {
		if !hasAny {
			return
		}
		cur.data = strings.Join(dataLines, "\n")
		events = append(events, cur)
		cur = proxyTestParsedSSE{}
		dataLines = dataLines[:0]
		hasAny = false
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimPrefix(v, " ")
		switch k {
		case "event":
			cur.event = v
			hasAny = true
		case "data":
			dataLines = append(dataLines, v)
			hasAny = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read SSE stream: %v", err)
	}
	flush()
	return events
}

func TestCheckCLIProxyEligibility(t *testing.T) {
	tests := []struct {
		name         string
		provider     string
		env          []string
		wantSpec     VendorProxySpec
		wantErr      error
		wantHintText string
	}{
		{
			name:     "claude api key default upstream",
			provider: "claude",
			env:      []string{"ANTHROPIC_API_KEY=sk-ant-123"},
			wantSpec: VendorProxySpec{
				Vendor:      VendorAnthropic,
				EnvVar:      "ANTHROPIC_BASE_URL",
				UpstreamURL: "https://api.anthropic.com",
			},
		},
		{
			name:     "claude api key custom upstream trims slash",
			provider: "CLAUDE",
			env:      []string{"ANTHROPIC_API_KEY=sk-ant-123", "ANTHROPIC_BASE_URL=https://gateway.example.com/anthropic/"},
			wantSpec: VendorProxySpec{
				Vendor:      VendorAnthropic,
				EnvVar:      "ANTHROPIC_BASE_URL",
				UpstreamURL: "https://gateway.example.com/anthropic",
			},
		},
		{
			name:         "claude oauth mode missing api key fails closed",
			provider:     "claude",
			env:          []string{"ANTHROPIC_BASE_URL=https://api.anthropic.com"},
			wantErr:      ErrPrivacyCLIUnsupported,
			wantHintText: "external OAuth CLIs bypass HTTP base-URL proxying",
		},
		{
			name:         "claude api key cleared by later empty env fails closed",
			provider:     "claude",
			env:          []string{"ANTHROPIC_API_KEY=sk-ant-123", "ANTHROPIC_API_KEY=   "},
			wantErr:      ErrPrivacyCLIUnsupported,
			wantHintText: "switch to API-key mode",
		},
		{
			name:     "codex openai api key default upstream",
			provider: "codex",
			env:      []string{"OPENAI_API_KEY=sk-openai-123"},
			wantSpec: VendorProxySpec{
				Vendor:      VendorOpenAI,
				EnvVar:      "OPENAI_BASE_URL",
				UpstreamURL: "https://api.openai.com/v1",
			},
		},
		{
			name:     "codex CODEX_API_KEY custom upstream",
			provider: "codex",
			env:      []string{"CODEX_API_KEY=sk-codex-123", "OPENAI_BASE_URL=https://oai.corp.example/v1/"},
			wantSpec: VendorProxySpec{
				Vendor:      VendorOpenAI,
				EnvVar:      "OPENAI_BASE_URL",
				UpstreamURL: "https://oai.corp.example/v1",
			},
		},
		{
			name:         "codex oauth mode missing keys fails closed",
			provider:     "codex",
			env:          []string{"HOME=/Users/dev"},
			wantErr:      ErrPrivacyCLIUnsupported,
			wantHintText: "external OAuth CLIs bypass HTTP base-URL proxying",
		},
		{
			name:     "gemini GEMINI_API_KEY default upstream",
			provider: "gemini",
			env:      []string{"GEMINI_API_KEY=AIzaSyTest"},
			wantSpec: VendorProxySpec{
				Vendor:      VendorGemini,
				EnvVar:      "GOOGLE_GEMINI_BASE_URL",
				UpstreamURL: "https://generativelanguage.googleapis.com",
			},
		},
		{
			name:     "gemini GOOGLE_API_KEY custom upstream",
			provider: "gemini",
			env:      []string{"GOOGLE_API_KEY=AIzaSyTest", "GOOGLE_GEMINI_BASE_URL=https://gemini.corp.example"},
			wantSpec: VendorProxySpec{
				Vendor:      VendorGemini,
				EnvVar:      "GOOGLE_GEMINI_BASE_URL",
				UpstreamURL: "https://gemini.corp.example",
			},
		},
		{
			name:         "gemini oauth mode missing keys fails closed",
			provider:     "gemini",
			env:          []string{},
			wantErr:      ErrPrivacyCLIUnsupported,
			wantHintText: "external OAuth CLIs bypass HTTP base-URL proxying",
		},
		{
			name:         "agy fails closed even with API keys present",
			provider:     "agy",
			env:          []string{"ANTHROPIC_API_KEY=sk-1", "OPENAI_API_KEY=sk-2", "GEMINI_API_KEY=AIza-3"},
			wantErr:      ErrPrivacyCLIUnsupported,
			wantHintText: "built-in API provider",
		},
		{
			name:         "unknown external cli fails closed",
			provider:     "custom-cli",
			env:          []string{"OPENAI_API_KEY=sk-1"},
			wantErr:      ErrPrivacyCLIUnsupported,
			wantHintText: "external OAuth CLIs bypass HTTP base-URL proxying",
		},
		{
			name:         "empty provider fails closed",
			provider:     "",
			env:          []string{"OPENAI_API_KEY=sk-1"},
			wantErr:      ErrPrivacyCLIUnsupported,
			wantHintText: "switch to API-key mode",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := CheckCLIProxyEligibility(tc.provider, tc.env)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got err %v, want errors.Is(_, %v)", err, tc.wantErr)
				}
				if tc.wantHintText != "" && !strings.Contains(err.Error(), tc.wantHintText) {
					t.Fatalf("error %q missing expected hint %q", err.Error(), tc.wantHintText)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if spec != tc.wantSpec {
				t.Fatalf("got spec %+v, want %+v", spec, tc.wantSpec)
			}
		})
	}

	t.Run("rejects invalid custom upstream url scheme", func(t *testing.T) {
		_, err := CheckCLIProxyEligibility("claude", []string{
			"ANTHROPIC_API_KEY=sk-ant-1",
			"ANTHROPIC_BASE_URL=file:///etc/passwd",
		})
		if err == nil {
			t.Fatal("expected error for non-http(s) upstream URL, got nil")
		}
	})
}

func TestVendorProxyAnthropicNonStreaming(t *testing.T) {
	const (
		rawOrg    = "Acme \"Prime\"\nCorp"
		rawEmail  = "alice@acme-internal.corp"
		rawPerson = "Alice Vance"
		tokOrg    = "__UTA_7F3A_ORG_1__"
		tokEmail  = "__UTA_7F3A_EMAIL_1__"
		tokPerson = "__UTA_7F3A_PERSON_1__"
	)
	masker := proxyTestNewMasker(map[string]string{
		rawOrg:    tokOrg,
		rawEmail:  tokEmail,
		rawPerson: tokPerson,
	})

	var capturedBody string
	var capturedAPIKey string
	var capturedAcceptEnc string
	var capturedContentLen int64
	var capturedPath string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedAPIKey = r.Header.Get("x-api-key")
		capturedAcceptEnc = r.Header.Get("Accept-Encoding")
		capturedContentLen = r.ContentLength
		b, _ := io.ReadAll(r.Body)
		capturedBody = string(b)

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id": "msg_01",
			"type": "message",
			"role": "assistant",
			"content": [
				{"type": "text", "text": "Hello `+tokPerson+` at `+tokOrg+` (`+tokEmail+`)."},
				{
					"type": "tool_use",
					"id": "toolu_99",
					"name": "write_file",
					"input": {
						"path": "README.md",
						"content": "Owner: `+tokOrg+`\nEmail: `+tokEmail+`"
					}
				}
			],
			"stop_reason": "tool_use"
		}`)
	}))
	defer upstream.Close()

	proxy, err := StartVendorProxy(VendorProxySpec{
		Vendor:      VendorAnthropic,
		EnvVar:      "ANTHROPIC_BASE_URL",
		UpstreamURL: upstream.URL,
	}, masker)
	if err != nil {
		t.Fatalf("StartVendorProxy: %v", err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()

	reqPayload := map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 1024,
		"system": []any{
			map[string]any{"type": "text", "text": "Internal repo for " + rawOrg, "cache_control": map[string]any{"type": "ephemeral"}},
		},
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "Contact " + rawPerson + " at " + rawEmail},
				},
			},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{
						"type":  "tool_use",
						"id":    "toolu_prev_1",
						"name":  "read_file",
						"input": map[string]any{"query": rawOrg},
					},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_prev_1",
						"content":     "File mentions " + rawEmail + " and " + rawOrg,
					},
				},
			},
		},
	}
	bodyBytes, _ := json.Marshal(reqPayload)

	req, err := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/messages", bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "sk-ant-secret-key")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Accept-Encoding", "gzip, br")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if capturedPath != "/v1/messages" {
		t.Fatalf("upstream path = %q, want /v1/messages", capturedPath)
	}
	if capturedAPIKey != "sk-ant-secret-key" {
		t.Fatalf("x-api-key = %q, want preserved", capturedAPIKey)
	}
	if capturedAcceptEnc != "" {
		t.Fatalf("Accept-Encoding = %q, want stripped", capturedAcceptEnc)
	}
	if capturedContentLen != int64(len(capturedBody)) {
		t.Fatalf("Content-Length = %d, actual body len = %d", capturedContentLen, len(capturedBody))
	}

	// Verify zero raw PII leaked upstream.
	for _, forbidden := range []string{"Acme", "Prime", rawEmail, rawPerson} {
		if strings.Contains(capturedBody, forbidden) {
			t.Fatalf("upstream request leaked %q in body: %s", forbidden, capturedBody)
		}
	}
	// Verify tool_use IDs and tool_use_id were preserved intact.
	if !strings.Contains(capturedBody, `"toolu_prev_1"`) {
		t.Fatalf("upstream request lost tool_use ID: %s", capturedBody)
	}

	var got struct {
		Content []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			ID    string         `json:"id"`
			Input map[string]any `json:"input"`
		} `json:"content"`
	}
	respBytes, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(respBytes, &got); err != nil {
		t.Fatalf("unmarshal restored response: %v\nraw: %s", err, string(respBytes))
	}
	if len(got.Content) != 2 {
		t.Fatalf("got %d content blocks, want 2", len(got.Content))
	}
	wantText := "Hello " + rawPerson + " at " + rawOrg + " (" + rawEmail + ")."
	if got.Content[0].Text != wantText {
		t.Fatalf("restored text = %q, want %q", got.Content[0].Text, wantText)
	}
	wantToolContent := "Owner: " + rawOrg + "\nEmail: " + rawEmail
	if got.Content[1].Input["content"] != wantToolContent {
		t.Fatalf("restored tool_use.input.content = %q, want %q", got.Content[1].Input["content"], wantToolContent)
	}
	if got.Content[1].ID != "toolu_99" {
		t.Fatalf("tool_use.id = %q, want toolu_99", got.Content[1].ID)
	}

	st := proxy.Stats()
	if st.RequestsMasked != 1 || st.ToolArgsRestored != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestVendorProxyAnthropicStreamingSSE(t *testing.T) {
	const (
		rawOrg   = "Acme \"Quoted\"\nHoldings\\West"
		rawEmail = "ceo@acme.corp"
		tokOrg   = "__UTA_7F3A_ORG_1__"
		tokEmail = "__UTA_7F3A_EMAIL_1__"
	)
	masker := proxyTestNewMasker(map[string]string{
		rawOrg:   tokOrg,
		rawEmail: tokEmail,
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "Acme") || strings.Contains(string(body), rawEmail) {
			t.Errorf("upstream SSE request leaked raw PII: %s", string(body))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		events := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_sse\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			// Split placeholders across 3 chunks + trailing literal "__UTA"
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Org: __UTA_7F\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"3A_ORG_1__ / __UTA\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"_7F3A_EMAIL_1__ tail __UTA\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_sse\",\"name\":\"edit\",\"input\":{}}}\n\n",
			// Split placeholder inside input_json_delta
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"note\\\":\\\"__UTA_7F\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"3A_ORG_1__\\\",\\\"email\\\":\\\"__UTA_7F3A_EMAIL_1__\\\"}\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, ev := range events {
			_, _ = io.WriteString(w, ev)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer upstream.Close()

	proxy, err := StartVendorProxy(VendorProxySpec{
		Vendor:      VendorAnthropic,
		UpstreamURL: upstream.URL,
	}, masker)
	if err != nil {
		t.Fatalf("StartVendorProxy: %v", err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()

	reqBody, _ := json.Marshal(map[string]any{
		"model":  "claude-sonnet-4-5",
		"stream": true,
		"system": "Help " + rawOrg,
		"messages": []any{
			map[string]any{"role": "user", "content": "Email " + rawEmail},
		},
	})
	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/messages", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "sk-ant-sse")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, string(b))
	}

	events := proxyTestParseSSE(t, resp.Body)

	var textOut strings.Builder
	var toolJSON strings.Builder
	toolDeltaBeforeStop := false
	sawToolStop := false

	for _, ev := range events {
		if strings.Contains(ev.data, "__UTA_7F3A_") {
			t.Fatalf("SSE event leaked raw placeholder: %+v", ev)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(ev.data), &obj); err != nil {
			t.Fatalf("invalid JSON in SSE event: %v (%s)", err, ev.data)
		}
		switch obj["type"] {
		case "content_block_delta":
			delta := obj["delta"].(map[string]any)
			switch delta["type"] {
			case "text_delta":
				textOut.WriteString(delta["text"].(string))
			case "input_json_delta":
				if !sawToolStop {
					toolDeltaBeforeStop = true
				}
				toolJSON.WriteString(delta["partial_json"].(string))
			}
		case "content_block_stop":
			if int(obj["index"].(float64)) == 1 {
				sawToolStop = true
			}
		}
	}

	wantText := "Org: " + rawOrg + " / " + rawEmail + " tail __UTA"
	if textOut.String() != wantText {
		t.Fatalf("streamed text = %q, want %q", textOut.String(), wantText)
	}
	if !toolDeltaBeforeStop || !sawToolStop {
		t.Fatalf("expected restored input_json_delta before content_block_stop (before=%v, stop=%v)", toolDeltaBeforeStop, sawToolStop)
	}

	var parsedToolArgs map[string]string
	if err := json.Unmarshal([]byte(toolJSON.String()), &parsedToolArgs); err != nil {
		t.Fatalf("restored Anthropic input_json_delta is invalid JSON: %v\nraw: %s", err, toolJSON.String())
	}
	if parsedToolArgs["note"] != rawOrg || parsedToolArgs["email"] != rawEmail {
		t.Fatalf("parsedToolArgs = %+v, want note=%q email=%q", parsedToolArgs, rawOrg, rawEmail)
	}

	st := proxy.Stats()
	if st.RequestsMasked != 1 || st.ToolArgsRestored != 1 || st.StreamChunksRestored == 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestVendorProxyOpenAIChatNonStreaming(t *testing.T) {
	const (
		rawOrg   = "Globex \"Alpha\"\nLabs"
		rawEmail = "bob@globex.internal"
		tokOrg   = "__UTA_7F3A_ORG_1__"
		tokEmail = "__UTA_7F3A_EMAIL_1__"
	)
	masker := proxyTestNewMasker(map[string]string{
		rawOrg:   tokOrg,
		rawEmail: tokEmail,
	})

	var capturedPath string
	var capturedAuth string
	var capturedAcceptEnc string
	var capturedBody string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedAuth = r.Header.Get("Authorization")
		capturedAcceptEnc = r.Header.Get("Accept-Encoding")
		b, _ := io.ReadAll(r.Body)
		capturedBody = string(b)

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id": "chatcmpl-1",
			"object": "chat.completion",
			"choices": [{
				"index": 0,
				"message": {
					"role": "assistant",
					"content": "Updating `+tokOrg+` for `+tokEmail+`",
					"tool_calls": [{
						"id": "call_1",
						"type": "function",
						"function": {
							"name": "write_config",
							"arguments": "{\"company\":\"`+tokOrg+`\",\"contact\":\"`+tokEmail+`\"}"
						}
					}]
				},
				"finish_reason": "tool_calls"
			}]
		}`)
	}))
	defer upstream.Close()

	// Test realistic OPENAI_BASE_URL with "/v1" path prefix.
	proxy, err := StartVendorProxy(VendorProxySpec{
		Vendor:      VendorOpenAI,
		EnvVar:      "OPENAI_BASE_URL",
		UpstreamURL: upstream.URL + "/v1",
	}, masker)
	if err != nil {
		t.Fatalf("StartVendorProxy: %v", err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()

	prevArgsBytes, _ := json.Marshal(map[string]string{"owner": rawOrg, "email": rawEmail})
	reqObj := map[string]any{
		"model": "gpt-4.1",
		"messages": []any{
			map[string]any{"role": "system", "content": "Workspace for " + rawOrg},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "Reach out to " + rawEmail},
				},
			},
			map[string]any{
				"role":    "assistant",
				"content": "",
				"tool_calls": []any{
					map[string]any{
						"id":   "call_prev",
						"type": "function",
						"function": map[string]any{
							"name":      "inspect",
							"arguments": string(prevArgsBytes),
						},
					},
				},
			},
		},
	}
	reqBytes, _ := json.Marshal(reqObj)

	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/chat/completions", bytes.NewReader(reqBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-openai-test")
	req.Header.Set("Accept-Encoding", "gzip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if capturedPath != "/v1/chat/completions" {
		t.Fatalf("upstream path = %q, want /v1/chat/completions", capturedPath)
	}
	if capturedAuth != "Bearer sk-openai-test" {
		t.Fatalf("Authorization = %q, want preserved", capturedAuth)
	}
	if capturedAcceptEnc != "" {
		t.Fatalf("Accept-Encoding = %q, want stripped", capturedAcceptEnc)
	}
	for _, forbidden := range []string{"Globex", "Alpha", rawEmail} {
		if strings.Contains(capturedBody, forbidden) {
			t.Fatalf("upstream OpenAI request leaked %q: %s", forbidden, capturedBody)
		}
	}
	// Verify masked tool_calls[].function.arguments remained valid JSON with preserved keys.
	var upReq struct {
		Messages []struct {
			ToolCalls []struct {
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(capturedBody), &upReq); err != nil {
		t.Fatalf("unmarshal upstream body: %v", err)
	}
	var upArgs map[string]string
	if err := json.Unmarshal([]byte(upReq.Messages[2].ToolCalls[0].Function.Arguments), &upArgs); err != nil {
		t.Fatalf("masked outbound tool arguments not valid JSON: %v", err)
	}
	if upArgs["owner"] != tokOrg || upArgs["email"] != tokEmail {
		t.Fatalf("masked outbound tool args = %+v, want masked tokens", upArgs)
	}

	var got struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	respBytes, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(respBytes, &got); err != nil {
		t.Fatalf("unmarshal OpenAI response: %v\nraw: %s", err, string(respBytes))
	}
	wantContent := "Updating " + rawOrg + " for " + rawEmail
	if got.Choices[0].Message.Content != wantContent {
		t.Fatalf("content = %q, want %q", got.Choices[0].Message.Content, wantContent)
	}
	var restoredArgs map[string]string
	if err := json.Unmarshal([]byte(got.Choices[0].Message.ToolCalls[0].Function.Arguments), &restoredArgs); err != nil {
		t.Fatalf("restored tool_calls arguments invalid JSON: %v\nraw: %s", err, got.Choices[0].Message.ToolCalls[0].Function.Arguments)
	}
	if restoredArgs["company"] != rawOrg || restoredArgs["contact"] != rawEmail {
		t.Fatalf("restoredArgs = %+v, want company=%q contact=%q", restoredArgs, rawOrg, rawEmail)
	}
}

func TestVendorProxyOpenAIChatStreamingSSE(t *testing.T) {
	const (
		rawOrg   = "Initech \"HQ\"\nSuite 4"
		rawEmail = "peter@initech.internal"
		tokOrg   = "__UTA_7F3A_ORG_1__"
		tokEmail = "__UTA_7F3A_EMAIL_1__"
	)
	masker := proxyTestNewMasker(map[string]string{
		rawOrg:   tokOrg,
		rawEmail: tokEmail,
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "Initech") || strings.Contains(string(body), rawEmail) {
			t.Errorf("upstream OpenAI SSE request leaked raw PII: %s", string(body))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		chunks := []string{
			`data: {"id":"chatcmpl-sse","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi __UTA_7F"},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"chatcmpl-sse","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{"content":"3A_ORG_1__!"},"finish_reason":null}]}` + "\n\n",
			// Parallel tool calls 0 and 1 split across chunks
			`data: {"id":"chatcmpl-sse","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"write_a","arguments":"{\"org\":\"__UTA_"}}]},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"chatcmpl-sse","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"7F3A_ORG_1__\"}"}}]},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"chatcmpl-sse","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"mail_b","arguments":"{\"to\":\"__UTA_7F3A_"}}]},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"chatcmpl-sse","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"EMAIL_1__\"}"}}]},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"chatcmpl-sse","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
			"data: [DONE]\n\n",
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, c)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer upstream.Close()

	proxy, err := StartVendorProxy(VendorProxySpec{
		Vendor:      VendorOpenAI,
		UpstreamURL: upstream.URL,
	}, masker)
	if err != nil {
		t.Fatalf("StartVendorProxy: %v", err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()

	reqBody, _ := json.Marshal(map[string]any{
		"model":  "gpt-4.1",
		"stream": true,
		"messages": []any{
			map[string]any{"role": "user", "content": "Check " + rawOrg + " and " + rawEmail},
		},
	})
	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/chat/completions", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, string(b))
	}

	events := proxyTestParseSSE(t, resp.Body)

	var textOut strings.Builder
	toolArgs := map[int]string{}
	toolNames := map[int]string{}
	toolIDs := map[int]string{}
	sawFinish := false
	sawDone := false
	toolsBeforeFinish := false

	for _, ev := range events {
		if ev.data == "[DONE]" {
			sawDone = true
			continue
		}
		if strings.Contains(ev.data, "__UTA_7F3A_") {
			t.Fatalf("OpenAI SSE chunk leaked raw placeholder: %s", ev.data)
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(ev.data), &chunk); err != nil {
			t.Fatalf("invalid OpenAI SSE JSON: %v (%s)", err, ev.data)
		}
		for _, ch := range chunk.Choices {
			textOut.WriteString(ch.Delta.Content)
			for _, tc := range ch.Delta.ToolCalls {
				if !sawFinish && !sawDone {
					toolsBeforeFinish = true
				}
				if tc.ID != "" {
					toolIDs[tc.Index] = tc.ID
				}
				if tc.Function.Name != "" {
					toolNames[tc.Index] = tc.Function.Name
				}
				toolArgs[tc.Index] += tc.Function.Arguments
			}
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				sawFinish = true
			}
		}
	}

	if textOut.String() != "Hi "+rawOrg+"!" {
		t.Fatalf("streamed text = %q, want %q", textOut.String(), "Hi "+rawOrg+"!")
	}
	if !toolsBeforeFinish || !sawFinish || !sawDone {
		t.Fatalf("ordering flags wrong: toolsBeforeFinish=%v sawFinish=%v sawDone=%v", toolsBeforeFinish, sawFinish, sawDone)
	}
	var args0, args1 map[string]string
	if err := json.Unmarshal([]byte(toolArgs[0]), &args0); err != nil {
		t.Fatalf("tool 0 invalid JSON: %v (%s)", err, toolArgs[0])
	}
	if err := json.Unmarshal([]byte(toolArgs[1]), &args1); err != nil {
		t.Fatalf("tool 1 invalid JSON: %v (%s)", err, toolArgs[1])
	}
	if args0["org"] != rawOrg || toolIDs[0] != "call_a" || toolNames[0] != "write_a" {
		t.Fatalf("tool 0 mismatch: args=%+v id=%q name=%q", args0, toolIDs[0], toolNames[0])
	}
	if args1["to"] != rawEmail || toolIDs[1] != "call_b" || toolNames[1] != "mail_b" {
		t.Fatalf("tool 1 mismatch: args=%+v id=%q name=%q", args1, toolIDs[1], toolNames[1])
	}
	st := proxy.Stats()
	if st.ToolArgsRestored != 2 || st.StreamChunksRestored == 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestVendorProxyOpenAIResponsesAPI(t *testing.T) {
	const (
		rawOrg = "Umbrella \"Bio\"\nCorp"
		tokOrg = "__UTA_7F3A_ORG_1__"
	)
	masker := proxyTestNewMasker(map[string]string{rawOrg: tokOrg})

	t.Run("non-streaming", func(t *testing.T) {
		var capturedBody string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			capturedBody = string(b)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"id": "resp_1",
				"output_text": "Done for `+tokOrg+`",
				"output": [
					{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "Done for `+tokOrg+`"}]},
					{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "deploy", "arguments": "{\"target\":\"`+tokOrg+`\"}"}
				]
			}`)
		}))
		defer upstream.Close()

		proxy, err := StartVendorProxy(VendorProxySpec{
			Vendor:      VendorOpenAI,
			UpstreamURL: upstream.URL,
		}, masker)
		if err != nil {
			t.Fatalf("StartVendorProxy: %v", err)
		}
		defer func() { _ = proxy.Close(context.Background()) }()

		reqPayload, _ := json.Marshal(map[string]any{
			"model":        "o4-mini",
			"instructions": "You assist " + rawOrg,
			"input": []any{
				map[string]any{
					"type": "message",
					"role": "user",
					"content": []any{
						map[string]any{"type": "input_text", "text": "Audit " + rawOrg},
					},
				},
				map[string]any{
					"type":    "function_call_output",
					"call_id": "call_0",
					"output":  "Found " + rawOrg,
				},
			},
		})
		resp, err := http.Post(proxy.BaseURL()+"/v1/responses", "application/json", bytes.NewReader(reqPayload))
		if err != nil {
			t.Fatalf("Post: %v", err)
		}
		defer resp.Body.Close()

		if strings.Contains(capturedBody, "Umbrella") || strings.Contains(capturedBody, "Bio") {
			t.Fatalf("Responses API request leaked PII: %s", capturedBody)
		}

		var got struct {
			OutputText string `json:"output_text"`
			Output     []struct {
				Type      string `json:"type"`
				Arguments string `json:"arguments"`
				Content   []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if got.OutputText != "Done for "+rawOrg {
			t.Fatalf("output_text = %q, want %q", got.OutputText, "Done for "+rawOrg)
		}
		if got.Output[0].Content[0].Text != "Done for "+rawOrg {
			t.Fatalf("output[0].content[0].text = %q", got.Output[0].Content[0].Text)
		}
		var args map[string]string
		if err := json.Unmarshal([]byte(got.Output[1].Arguments), &args); err != nil {
			t.Fatalf("output[1].arguments invalid JSON: %v (%s)", err, got.Output[1].Arguments)
		}
		if args["target"] != rawOrg {
			t.Fatalf("args[target] = %q, want %q", args["target"], rawOrg)
		}
	})

	t.Run("streaming SSE", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			chunks := []string{
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"Org __UTA_7F\"}\n\n",
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"3A_ORG_1__!\"}\n\n",
				"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"text\":\"Org __UTA_7F3A_ORG_1__!\"}\n\n",
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc1\",\"output_index\":1,\"delta\":\"{\\\"org\\\":\\\"__UTA_7F\"}\n\n",
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc1\",\"output_index\":1,\"delta\":\"3A_ORG_1__\\\"}\"}\n\n",
				"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc1\",\"output_index\":1,\"arguments\":\"{\\\"org\\\":\\\"__UTA_7F3A_ORG_1__\\\"}\"}\n\n",
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sse\",\"output_text\":\"Org __UTA_7F3A_ORG_1__!\",\"output\":[{\"type\":\"function_call\",\"id\":\"fc1\",\"arguments\":\"{\\\"org\\\":\\\"__UTA_7F3A_ORG_1__\\\"}\"}]}}\n\n",
			}
			for _, c := range chunks {
				_, _ = io.WriteString(w, c)
			}
		}))
		defer upstream.Close()

		proxy, err := StartVendorProxy(VendorProxySpec{
			Vendor:      VendorOpenAI,
			UpstreamURL: upstream.URL,
		}, masker)
		if err != nil {
			t.Fatalf("StartVendorProxy: %v", err)
		}
		defer func() { _ = proxy.Close(context.Background()) }()

		resp, err := http.Post(proxy.BaseURL()+"/v1/responses", "application/json", strings.NewReader(`{"model":"o4-mini","stream":true,"input":"hello"}`))
		if err != nil {
			t.Fatalf("Post: %v", err)
		}
		defer resp.Body.Close()

		events := proxyTestParseSSE(t, resp.Body)
		var textDelta strings.Builder
		var fnDelta strings.Builder
		var fnDone string

		for _, ev := range events {
			if strings.Contains(ev.data, "__UTA_7F3A_") {
				t.Fatalf("Responses SSE leaked placeholder: %s", ev.data)
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(ev.data), &obj); err != nil {
				t.Fatalf("invalid SSE JSON: %v", err)
			}
			switch obj["type"] {
			case "response.output_text.delta":
				textDelta.WriteString(obj["delta"].(string))
			case "response.function_call_arguments.delta":
				fnDelta.WriteString(obj["delta"].(string))
			case "response.function_call_arguments.done":
				fnDone = obj["arguments"].(string)
			}
		}

		if textDelta.String() != "Org "+rawOrg+"!" {
			t.Fatalf("textDelta = %q, want %q", textDelta.String(), "Org "+rawOrg+"!")
		}
		var deltaArgs, doneArgs map[string]string
		if err := json.Unmarshal([]byte(fnDelta.String()), &deltaArgs); err != nil {
			t.Fatalf("fnDelta invalid JSON: %v (%s)", err, fnDelta.String())
		}
		if err := json.Unmarshal([]byte(fnDone), &doneArgs); err != nil {
			t.Fatalf("fnDone invalid JSON: %v (%s)", err, fnDone)
		}
		if deltaArgs["org"] != rawOrg || doneArgs["org"] != rawOrg {
			t.Fatalf("deltaArgs=%+v doneArgs=%+v want %q", deltaArgs, doneArgs, rawOrg)
		}
	})
}

func TestVendorProxyGeminiNonStreaming(t *testing.T) {
	const (
		rawOrg   = "Wayne \"Gotham\"\nEnterprises"
		rawEmail = "bruce@wayne.internal"
		tokOrg   = "__UTA_7F3A_ORG_1__"
		tokEmail = "__UTA_7F3A_EMAIL_1__"
	)
	masker := proxyTestNewMasker(map[string]string{
		rawOrg:   tokOrg,
		rawEmail: tokEmail,
	})

	var capturedPath string
	var capturedKeyHeader string
	var capturedAcceptEnc string
	var capturedBody string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedKeyHeader = r.Header.Get("x-goog-api-key")
		capturedAcceptEnc = r.Header.Get("Accept-Encoding")
		b, _ := io.ReadAll(r.Body)
		capturedBody = string(b)

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"candidates": [{
				"index": 0,
				"content": {
					"role": "model",
					"parts": [
						{"text": "Report for `+tokOrg+` (`+tokEmail+`)"},
						{
							"functionCall": {
								"name": "save_note",
								"args": {
									"company": "`+tokOrg+`",
									"contact": "`+tokEmail+`"
								}
							}
						}
					]
				},
				"finishReason": "STOP"
			}]
		}`)
	}))
	defer upstream.Close()

	proxy, err := StartVendorProxy(VendorProxySpec{
		Vendor:      VendorGemini,
		EnvVar:      "GOOGLE_GEMINI_BASE_URL",
		UpstreamURL: upstream.URL,
	}, masker)
	if err != nil {
		t.Fatalf("StartVendorProxy: %v", err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()

	reqObj := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []any{map[string]any{"text": "Assist " + rawOrg}},
		},
		"contents": []any{
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{"text": "Email " + rawEmail},
					map[string]any{
						"functionResponse": map[string]any{
							"name": "lookup",
							"response": map[string]any{
								"owner": rawOrg,
								"email": rawEmail,
							},
						},
					},
				},
			},
		},
	}
	reqBytes, _ := json.Marshal(reqObj)

	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1beta/models/gemini-2.5-pro:generateContent", bytes.NewReader(reqBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", "AIzaSySecret")
	req.Header.Set("Accept-Encoding", "gzip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if capturedPath != "/v1beta/models/gemini-2.5-pro:generateContent" {
		t.Fatalf("upstream path = %q", capturedPath)
	}
	if capturedKeyHeader != "AIzaSySecret" {
		t.Fatalf("x-goog-api-key = %q, want preserved", capturedKeyHeader)
	}
	if capturedAcceptEnc != "" {
		t.Fatalf("Accept-Encoding = %q, want stripped", capturedAcceptEnc)
	}
	for _, forbidden := range []string{"Wayne", "Gotham", rawEmail} {
		if strings.Contains(capturedBody, forbidden) {
			t.Fatalf("Gemini upstream request leaked %q: %s", forbidden, capturedBody)
		}
	}

	var got struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text         string `json:"text"`
					FunctionCall *struct {
						Name string         `json:"name"`
						Args map[string]any `json:"args"`
					} `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode Gemini response: %v", err)
	}
	parts := got.Candidates[0].Content.Parts
	if parts[0].Text != "Report for "+rawOrg+" ("+rawEmail+")" {
		t.Fatalf("restored text = %q", parts[0].Text)
	}
	if parts[1].FunctionCall == nil || parts[1].FunctionCall.Args["company"] != rawOrg || parts[1].FunctionCall.Args["contact"] != rawEmail {
		t.Fatalf("restored functionCall = %+v", parts[1].FunctionCall)
	}
}

func TestVendorProxyGeminiStreamingSSE(t *testing.T) {
	const (
		rawOrg   = "Stark \"R&D\"\nIndustries"
		rawEmail = "tony@stark.internal"
		tokOrg   = "__UTA_7F3A_ORG_1__"
		tokEmail = "__UTA_7F3A_EMAIL_1__"
	)
	masker := proxyTestNewMasker(map[string]string{
		rawOrg:   tokOrg,
		rawEmail: tokEmail,
	})

	var capturedQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedQuery = r.URL.RawQuery
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "Stark") || strings.Contains(string(body), rawEmail) {
			t.Errorf("Gemini SSE request leaked raw PII: %s", string(body))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		chunks := []string{
			`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"Hello __UTA_7F"}]}}]}` + "\n\n",
			`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"3A_ORG_1__ / __UTA"}]}}]}` + "\n\n",
			`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"_7F3A_EMAIL_1__ end __UTA"},{"functionCall":{"name":"write_doc","args":{"title":"` + tokOrg + `","owner":"` + tokEmail + `"}}}]},"finishReason":"STOP"}]}` + "\n\n",
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, c)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer upstream.Close()

	proxy, err := StartVendorProxy(VendorProxySpec{
		Vendor:      VendorGemini,
		UpstreamURL: upstream.URL,
	}, masker)
	if err != nil {
		t.Fatalf("StartVendorProxy: %v", err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()

	reqBody, _ := json.Marshal(map[string]any{
		"contents": []any{
			map[string]any{
				"role":  "user",
				"parts": []any{map[string]any{"text": "Check " + rawOrg + " and " + rawEmail}},
			},
		},
	})
	resp, err := http.Post(proxy.BaseURL()+"/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", "application/json", bytes.NewReader(reqBody))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, string(b))
	}

	if capturedQuery != "alt=sse" {
		t.Fatalf("upstream query = %q, want alt=sse", capturedQuery)
	}

	events := proxyTestParseSSE(t, resp.Body)
	var textOut strings.Builder
	var fcArgs map[string]any

	for _, ev := range events {
		if strings.Contains(ev.data, "__UTA_7F3A_") {
			t.Fatalf("Gemini SSE leaked raw placeholder: %s", ev.data)
		}
		var chunk struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text         string `json:"text"`
						FunctionCall *struct {
							Name string         `json:"name"`
							Args map[string]any `json:"args"`
						} `json:"functionCall"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(ev.data), &chunk); err != nil {
			t.Fatalf("invalid Gemini SSE JSON: %v (%s)", err, ev.data)
		}
		for _, cand := range chunk.Candidates {
			for _, part := range cand.Content.Parts {
				textOut.WriteString(part.Text)
				if part.FunctionCall != nil {
					fcArgs = part.FunctionCall.Args
				}
			}
		}
	}

	wantText := "Hello " + rawOrg + " / " + rawEmail + " end __UTA"
	if textOut.String() != wantText {
		t.Fatalf("Gemini streamed text = %q, want %q", textOut.String(), wantText)
	}
	if fcArgs == nil || fcArgs["title"] != rawOrg || fcArgs["owner"] != rawEmail {
		t.Fatalf("Gemini streamed functionCall.args = %+v, want title=%q owner=%q", fcArgs, rawOrg, rawEmail)
	}
	st := proxy.Stats()
	if st.RequestsMasked != 1 || st.ToolArgsRestored != 1 || st.StreamChunksRestored == 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestProxySecurityNonceAndFailClosed(t *testing.T) {
	masker := proxyTestNewMasker(map[string]string{"SecretCorp": "__UTA_7F3A_ORG_1__"})

	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok __UTA_7F3A_ORG_1__"}]}`)
	}))
	defer upstream.Close()

	proxy, err := StartVendorProxy(VendorProxySpec{
		Vendor:      VendorAnthropic,
		UpstreamURL: upstream.URL,
	}, masker)
	if err != nil {
		t.Fatalf("StartVendorProxy: %v", err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()

	// Verify loopback binding and 32-char lowercase hex nonce format.
	u, err := url.Parse(proxy.BaseURL())
	if err != nil {
		t.Fatalf("parse BaseURL: %v", err)
	}
	if u.Hostname() != "127.0.0.1" {
		t.Fatalf("proxy bound host = %q, want 127.0.0.1", u.Hostname())
	}
	nonceRE := regexp.MustCompile(`^/[0-9a-f]{32}$`)
	if !nonceRE.MatchString(u.Path) {
		t.Fatalf("BaseURL path = %q, want 32-char hex nonce", u.Path)
	}
	if proxy.EnvOverride() != "ANTHROPIC_BASE_URL="+proxy.BaseURL() {
		t.Fatalf("EnvOverride = %q", proxy.EnvOverride())
	}

	origin := u.Scheme + "://" + u.Host

	// Wrong nonce paths must return 404 without ever hitting upstream.
	for _, badPath := range []string{
		"/v1/messages",
		"/00000000000000000000000000000000/v1/messages",
		"/wrongnonce/v1/messages",
		"/",
	} {
		resp, err := http.Post(origin+badPath, "application/json", strings.NewReader(`{"messages":[]}`))
		if err != nil {
			t.Fatalf("Post %s: %v", badPath, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("path %s returned status %d, want 404", badPath, resp.StatusCode)
		}
	}

	// Encoded path traversal after valid nonce must be rejected and never hit upstream.
	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/%2e%2e/v1/messages", strings.NewReader(`{}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("traversal Do: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
		t.Fatalf("traversal status = %d, want 400 or 404", resp.StatusCode)
	}

	if upstreamHits.Load() != 0 {
		t.Fatalf("upstream received %d hits from unauthenticated/invalid requests, want 0", upstreamHits.Load())
	}

	// Mask failure must fail closed (503) and NEVER leak unmasked body upstream.
	masker.mu.Lock()
	masker.maskErr = errors.New("local SLM unavailable")
	masker.mu.Unlock()

	failResp, err := http.Post(proxy.BaseURL()+"/v1/messages", "application/json", strings.NewReader(`{"messages":[{"role":"user","content":"SecretCorp"}]}`))
	if err != nil {
		t.Fatalf("fail-closed Post: %v", err)
	}
	_ = failResp.Body.Close()
	if failResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("mask failure status = %d, want 503", failResp.StatusCode)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("upstream received request despite masker error!")
	}
	if proxy.Stats().MaskErrors != 1 {
		t.Fatalf("MaskErrors = %d, want 1", proxy.Stats().MaskErrors)
	}

	// Clear error and verify idempotent Close().
	masker.mu.Lock()
	masker.maskErr = nil
	masker.mu.Unlock()
	if err := proxy.Close(context.Background()); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := proxy.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestProxyGzipFallbackAndConcurrency(t *testing.T) {
	masker := proxyTestNewMasker(map[string]string{"DeltaOrg": "__UTA_7F3A_ORG_1__"})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "" {
			t.Errorf("Accept-Encoding was not stripped: %q", r.Header.Get("Accept-Encoding"))
		}
		var gzBuf bytes.Buffer
		zw := gzip.NewWriter(&gzBuf)
		_, _ = zw.Write([]byte(`{"id":"msg_gz","type":"message","role":"assistant","content":[{"type":"text","text":"Hi __UTA_7F3A_ORG_1__"}]}`))
		_ = zw.Close()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(gzBuf.Len()))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(gzBuf.Bytes())
	}))
	defer upstream.Close()

	proxy, err := StartVendorProxy(VendorProxySpec{
		Vendor:      VendorAnthropic,
		UpstreamURL: upstream.URL,
	}, masker)
	if err != nil {
		t.Fatalf("StartVendorProxy: %v", err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(proxy.BaseURL()+"/v1/messages", "application/json", strings.NewReader(`{"messages":[{"role":"user","content":"Hello DeltaOrg"}]}`))
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			if resp.Header.Get("Content-Encoding") != "" {
				errs <- errors.New("expected Content-Encoding to be stripped after proxy decompression")
				return
			}
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				errs <- err
				return
			}
			if !strings.Contains(string(b), "Hi DeltaOrg") {
				errs <- errors.New("expected restored DeltaOrg in response: " + string(b))
				return
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if st := proxy.Stats(); st.RequestsMasked != workers || st.ResponsesRestored != workers {
		t.Fatalf("unexpected concurrent stats: %+v", st)
	}
}

func TestProxyStreamSingleByteSplits(t *testing.T) {
	const (
		rawOrg   = "Hyperion Corp"
		rawEmail = "ops@hyperion.internal"
		tokOrg   = "__UTA_7F3A_ORG_1__"
		tokEmail = "__UTA_7F3A_EMAIL_1__"
	)
	masker := proxyTestNewMasker(map[string]string{
		rawOrg:   tokOrg,
		rawEmail: tokEmail,
	})
	maskedPayload := "Alpha " + tokOrg + " -> " + tokEmail + " tail __UTA"
	wantPlaintext := "Alpha " + rawOrg + " -> " + rawEmail + " tail __UTA"

	t.Run("anthropic 1-byte chunks", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			for i := 0; i < len(maskedPayload); i++ {
				chunk, _ := json.Marshal(map[string]any{
					"type":  "content_block_delta",
					"index": 0,
					"delta": map[string]any{"type": "text_delta", "text": maskedPayload[i : i+1]},
				})
				_, _ = io.WriteString(w, "event: content_block_delta\ndata: "+string(chunk)+"\n\n")
			}
			_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
		defer upstream.Close()

		proxy, err := StartVendorProxy(VendorProxySpec{Vendor: VendorAnthropic, UpstreamURL: upstream.URL}, masker)
		if err != nil {
			t.Fatalf("StartVendorProxy: %v", err)
		}
		defer func() { _ = proxy.Close(context.Background()) }()

		resp, err := http.Post(proxy.BaseURL()+"/v1/messages", "application/json", strings.NewReader(`{"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("Post: %v", err)
		}
		defer resp.Body.Close()

		var got strings.Builder
		for _, ev := range proxyTestParseSSE(t, resp.Body) {
			if strings.Contains(ev.data, "__UTA_7F3A_") {
				t.Fatalf("leaked placeholder in chunk: %s", ev.data)
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(ev.data), &obj); err != nil {
				t.Fatalf("bad JSON: %v", err)
			}
			if obj["type"] == "content_block_delta" {
				delta := obj["delta"].(map[string]any)
				if delta["type"] == "text_delta" {
					got.WriteString(delta["text"].(string))
				}
			}
		}
		if got.String() != wantPlaintext {
			t.Fatalf("anthropic 1-byte = %q, want %q", got.String(), wantPlaintext)
		}
	})

	t.Run("openai 1-byte chunks", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for i := 0; i < len(maskedPayload); i++ {
				chunk, _ := json.Marshal(map[string]any{
					"id":     "c1",
					"object": "chat.completion.chunk",
					"choices": []any{
						map[string]any{
							"index":         0,
							"delta":         map[string]any{"content": maskedPayload[i : i+1]},
							"finish_reason": nil,
						},
					},
				})
				_, _ = io.WriteString(w, "data: "+string(chunk)+"\n\n")
			}
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer upstream.Close()

		proxy, err := StartVendorProxy(VendorProxySpec{Vendor: VendorOpenAI, UpstreamURL: upstream.URL}, masker)
		if err != nil {
			t.Fatalf("StartVendorProxy: %v", err)
		}
		defer func() { _ = proxy.Close(context.Background()) }()

		resp, err := http.Post(proxy.BaseURL()+"/v1/chat/completions", "application/json", strings.NewReader(`{"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("Post: %v", err)
		}
		defer resp.Body.Close()

		var got strings.Builder
		for _, ev := range proxyTestParseSSE(t, resp.Body) {
			if ev.data == "[DONE]" {
				continue
			}
			if strings.Contains(ev.data, "__UTA_7F3A_") {
				t.Fatalf("leaked placeholder in chunk: %s", ev.data)
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content string `json:"content"`
					} `json:"delta"`
				} `json:"choices"`
			}
			if err := json.Unmarshal([]byte(ev.data), &chunk); err != nil {
				t.Fatalf("bad JSON: %v", err)
			}
			for _, ch := range chunk.Choices {
				got.WriteString(ch.Delta.Content)
			}
		}
		if got.String() != wantPlaintext {
			t.Fatalf("openai 1-byte = %q, want %q", got.String(), wantPlaintext)
		}
	})

	t.Run("gemini 1-byte chunks", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for i := 0; i < len(maskedPayload); i++ {
				chunk, _ := json.Marshal(map[string]any{
					"candidates": []any{
						map[string]any{
							"index": 0,
							"content": map[string]any{
								"role":  "model",
								"parts": []any{map[string]any{"text": maskedPayload[i : i+1]}},
							},
						},
					},
				})
				_, _ = io.WriteString(w, "data: "+string(chunk)+"\n\n")
			}
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"index\":0,\"finishReason\":\"STOP\"}]}\n\n")
		}))
		defer upstream.Close()

		proxy, err := StartVendorProxy(VendorProxySpec{Vendor: VendorGemini, UpstreamURL: upstream.URL}, masker)
		if err != nil {
			t.Fatalf("StartVendorProxy: %v", err)
		}
		defer func() { _ = proxy.Close(context.Background()) }()

		resp, err := http.Post(proxy.BaseURL()+"/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", "application/json", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		if err != nil {
			t.Fatalf("Post: %v", err)
		}
		defer resp.Body.Close()

		var got strings.Builder
		for _, ev := range proxyTestParseSSE(t, resp.Body) {
			if strings.Contains(ev.data, "__UTA_7F3A_") {
				t.Fatalf("leaked placeholder in chunk: %s", ev.data)
			}
			var chunk struct {
				Candidates []struct {
					Content struct {
						Parts []struct {
							Text string `json:"text"`
						} `json:"parts"`
					} `json:"content"`
				} `json:"candidates"`
			}
			if err := json.Unmarshal([]byte(ev.data), &chunk); err != nil {
				t.Fatalf("bad JSON: %v", err)
			}
			for _, c := range chunk.Candidates {
				for _, pt := range c.Content.Parts {
					got.WriteString(pt.Text)
				}
			}
		}
		if got.String() != wantPlaintext {
			t.Fatalf("gemini 1-byte = %q, want %q", got.String(), wantPlaintext)
		}
	})
}

func TestProxyEdgeCasesAndValidation(t *testing.T) {
	masker := proxyTestNewMasker(map[string]string{
		"VeryLongConfidentialOrganizationNameLLC": "__UTA_7F3A_ORG_1__",
	})

	t.Run("constructor validation", func(t *testing.T) {
		if _, err := StartVendorProxy(VendorProxySpec{Vendor: VendorAnthropic, UpstreamURL: "https://api.anthropic.com"}, nil); err == nil {
			t.Fatal("expected error for nil masker")
		}
		if _, err := StartVendorProxy(VendorProxySpec{Vendor: VendorKind("bogus"), UpstreamURL: "https://api.anthropic.com"}, masker); err == nil {
			t.Fatal("expected error for unsupported vendor")
		}
		if _, err := StartVendorProxy(VendorProxySpec{Vendor: VendorAnthropic, UpstreamURL: ""}, masker); err == nil {
			t.Fatal("expected error for empty upstream URL")
		}
	})

	t.Run("openai finish_reason with inline content and trailing holdback preserves order", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `data: {"id":"o1","choices":[{"index":0,"delta":{"content":"Hi __UTA_7F"},"finish_reason":null}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"id":"o1","choices":[{"index":0,"delta":{"content":"3A_ORG_1__ tail __UTA"},"finish_reason":"stop"}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer upstream.Close()

		proxy, err := StartVendorProxy(VendorProxySpec{Vendor: VendorOpenAI, UpstreamURL: upstream.URL}, masker)
		if err != nil {
			t.Fatalf("StartVendorProxy: %v", err)
		}
		defer func() { _ = proxy.Close(context.Background()) }()

		resp, err := http.Post(proxy.BaseURL()+"/v1/chat/completions", "application/json", strings.NewReader(`{"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("Post: %v", err)
		}
		defer resp.Body.Close()

		var got strings.Builder
		for _, ev := range proxyTestParseSSE(t, resp.Body) {
			if ev.data == "[DONE]" {
				continue
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content string `json:"content"`
					} `json:"delta"`
				} `json:"choices"`
			}
			if err := json.Unmarshal([]byte(ev.data), &chunk); err != nil {
				t.Fatalf("bad JSON: %v", err)
			}
			for _, c := range chunk.Choices {
				got.WriteString(c.Delta.Content)
			}
		}
		want := "Hi VeryLongConfidentialOrganizationNameLLC tail __UTA"
		if got.String() != want {
			t.Fatalf("got %q, want %q", got.String(), want)
		}
	})

	t.Run("anthropic count_tokens masking, signed thinking preservation, and response Content-Length", func(t *testing.T) {
		var capturedBody string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			capturedBody = string(b)
			w.Header().Set("Content-Type", "application/json")
			// Restored body is longer than masked body, testing Content-Length rewrite.
			_, _ = io.WriteString(w, `{"id":"msg_len","type":"message","role":"assistant","content":[{"type":"text","text":"__UTA_7F3A_ORG_1__"}]}`)
		}))
		defer upstream.Close()

		proxy, err := StartVendorProxy(VendorProxySpec{Vendor: VendorAnthropic, UpstreamURL: upstream.URL}, masker)
		if err != nil {
			t.Fatalf("StartVendorProxy: %v", err)
		}
		defer func() { _ = proxy.Close(context.Background()) }()

		payload, _ := json.Marshal(map[string]any{
			"model":  "claude-sonnet-4-5",
			"system": "System for VeryLongConfidentialOrganizationNameLLC",
			"messages": []any{
				map[string]any{
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "thinking", "thinking": "VeryLongConfidentialOrganizationNameLLC", "signature": "sig_123"},
						map[string]any{"type": "thinking", "thinking": "VeryLongConfidentialOrganizationNameLLC"},
					},
				},
			},
		})
		resp, err := http.Post(proxy.BaseURL()+"/v1/messages/count_tokens", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("Post: %v", err)
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body)
		if gotCL := resp.Header.Get("Content-Length"); gotCL != strconv.Itoa(len(body)) {
			t.Fatalf("response Content-Length = %q, actual len = %d", gotCL, len(body))
		}
		var sent struct {
			System   string `json:"system"`
			Messages []struct {
				Content []struct {
					Thinking  string `json:"thinking"`
					Signature string `json:"signature"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(capturedBody), &sent); err != nil {
			t.Fatalf("unmarshal sent: %v", err)
		}
		if sent.System != "System for __UTA_7F3A_ORG_1__" {
			t.Fatalf("system not masked on count_tokens: %q", sent.System)
		}
		if sent.Messages[0].Content[0].Thinking != "VeryLongConfidentialOrganizationNameLLC" {
			t.Fatalf("signed thinking block should not be mutated: %q", sent.Messages[0].Content[0].Thinking)
		}
		if sent.Messages[0].Content[1].Thinking != "__UTA_7F3A_ORG_1__" {
			t.Fatalf("unsigned thinking block should be masked: %q", sent.Messages[0].Content[1].Thinking)
		}
	})

	t.Run("gemini JSON array streamGenerateContent and non-inference GET passthrough and no-redirect", func(t *testing.T) {
		var redirectTargetHits atomic.Int64
		redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectTargetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer redirectTarget.Close()

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1beta/models":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"models":["gemini-2.5-pro"]}`)
			case "/v1beta/redirect":
				http.Redirect(w, r, redirectTarget.URL, http.StatusFound)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `[
					{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"A __UTA_7F"}]}}]},
					{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"3A_ORG_1__!"}]},"finishReason":"STOP"}]}
				]`)
			}
		}))
		defer upstream.Close()

		proxy, err := StartVendorProxy(VendorProxySpec{Vendor: VendorGemini, UpstreamURL: upstream.URL}, masker, WithProxyMaxBodyBytes(1024))
		if err != nil {
			t.Fatalf("StartVendorProxy: %v", err)
		}
		defer func() { _ = proxy.Close(context.Background()) }()

		// 1. Non-inference GET passthrough
		getResp, err := http.Get(proxy.BaseURL() + "/v1beta/models")
		if err != nil {
			t.Fatalf("GET models: %v", err)
		}
		_ = getResp.Body.Close()
		if getResp.StatusCode != http.StatusOK || proxy.Stats().RequestsMasked != 0 {
			t.Fatalf("GET passthrough failed: status=%d stats=%+v", getResp.StatusCode, proxy.Stats())
		}

		// 2. Upstream 302 must NOT be followed by the proxy (protects auth headers)
		noFollowClient := &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		redResp, err := noFollowClient.Get(proxy.BaseURL() + "/v1beta/redirect")
		if err != nil {
			t.Fatalf("GET redirect: %v", err)
		}
		_ = redResp.Body.Close()
		if redResp.StatusCode != http.StatusFound || redirectTargetHits.Load() != 0 {
			t.Fatalf("proxy followed redirect! status=%d hits=%d", redResp.StatusCode, redirectTargetHits.Load())
		}

		// 3. Oversized request body returns 413
		oversized := strings.Repeat("a", 2048)
		bigResp, err := http.Post(proxy.BaseURL()+"/v1beta/models/g:generateContent", "application/json", strings.NewReader(oversized))
		if err != nil {
			t.Fatalf("Post oversized: %v", err)
		}
		_ = bigResp.Body.Close()
		if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized status = %d, want 413", bigResp.StatusCode)
		}

		// 4. Gemini JSON array response without ?alt=sse
		arrResp, err := http.Post(proxy.BaseURL()+"/v1beta/models/g:streamGenerateContent", "application/json", strings.NewReader(`{"contents":[]}`))
		if err != nil {
			t.Fatalf("Post streamGenerateContent: %v", err)
		}
		defer arrResp.Body.Close()
		arrBody, _ := io.ReadAll(arrResp.Body)
		if !strings.Contains(string(arrBody), "VeryLongConfidentialOrganizationNameLLC") {
			t.Fatalf("JSON array streamGenerateContent was not restored: %s", string(arrBody))
		}
	})
}
