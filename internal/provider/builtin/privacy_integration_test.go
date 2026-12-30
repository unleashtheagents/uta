package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/unleashtheagents/uta/internal/privacy"
	"github.com/unleashtheagents/uta/internal/provider"
)

type spyPrivacyToolGate struct {
	mu   sync.Mutex
	reqs []provider.ToolRequest
}

func (g *spyPrivacyToolGate) Check(_ context.Context, req provider.ToolRequest) (provider.ToolDecision, error) {
	g.mu.Lock()
	g.reqs = append(g.reqs, req)
	g.mu.Unlock()
	return provider.ToolDecision{Allow: true, Source: "test"}, nil
}

func (g *spyPrivacyToolGate) After(_ context.Context, _ provider.ToolRequest, _ string, _ bool) string {
	return ""
}

type failingPrivacyExtractor struct{}

func (failingPrivacyExtractor) ExtractSpans(_ context.Context, _ string) ([]privacy.Span, error) {
	return nil, fmt.Errorf("%w: mock local SLM offline", privacy.ErrLocalExtractorUnavailable)
}

func newTestDeterministicShield(t *testing.T, customTerms ...privacy.CustomTerm) *privacy.Shield {
	t.Helper()
	cfg := privacy.DefaultConfig()
	cfg.Mode = privacy.ModeDeterministic
	cfg.VaultMode = privacy.VaultModeEphemeral
	cfg.CustomTerms = customTerms
	sh, err := privacy.NewShield("test-builtin-session", cfg, nil)
	if err != nil {
		t.Fatalf("NewShield: %v", err)
	}
	t.Cleanup(func() { _ = sh.Close() })
	return sh
}

func TestPrivacy_OpenAICompat_OutboundMaskingUnmaskedHistoryAndLocalBypass(t *testing.T) {
	const (
		rawOrg    = "Helix Robotics"
		rawProj   = "Project Phoenix"
		rawEmail  = "alice.rivera@acme.internal"
		rawHost   = "db-01.prod.internal"
		rawIP     = "10.42.8.15"
		rawSecret = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	)

	shield := newTestDeterministicShield(t,
		privacy.CustomTerm{Value: rawOrg, Type: "ORG"},
		privacy.CustomTerm{Value: rawProj, Type: "PROJECT"},
	)

	var (
		mu             sync.Mutex
		capturedBodies []string
		placeholderRe  = regexp.MustCompile(`__UTA_[0-9A-F]{4}_[A-Z0-9_]+_[0-9]+__`)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		bodyStr := string(rawBody)
		mu.Lock()
		capturedBodies = append(capturedBodies, bodyStr)
		mu.Unlock()

		var req nebiusChatRequest
		_ = json.Unmarshal(rawBody, &req)
		lastUser := ""
		if len(req.Messages) > 0 {
			lastUser = req.Messages[len(req.Messages)-1].Content
		}
		tokens := placeholderRe.FindAllString(lastUser, -1)
		reply := "Ack tokens: " + strings.Join(tokens, " | ")
		if strings.Contains(lastUser, "[REDACTED:") {
			reply += " (secret scrubbed)"
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-priv-1",
			"model": req.Model,
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           reply,
						"reasoning_content": "Checked " + strings.Join(tokens, ", "),
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 20},
		})
	}))
	defer srv.Close()

	cloudProv, err := NewOpenAICompatible(OpenAIConfig{
		Name:    "openai",
		BaseURL: srv.URL,
		Model:   "gpt-4.1-mini",
		Options: map[string]string{OptAgentic: "0", OptStream: "0"},
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatible: %v", err)
	}
	cloudProv.APIKey = "test-api-key"

	events := make(chan provider.Event, 32)
	prompt := fmt.Sprintf(
		"Review %s for %s: owner=%s host=%s ip=%s key=%s",
		rawProj, rawOrg, rawEmail, rawHost, rawIP, rawSecret,
	)
	res, err := cloudProv.RunHeadless(context.Background(), prompt, provider.RunOptions{
		PrivacyShield: shield,
	}, events)
	close(events)
	if err != nil {
		t.Fatalf("RunHeadless: %v", err)
	}

	mu.Lock()
	if len(capturedBodies) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 outbound cloud HTTP call, got %d", len(capturedBodies))
	}
	outbound := capturedBodies[0]
	mu.Unlock()

	// 1. Outbound wire payload MUST NOT contain any raw sensitive string or secret.
	for _, forbidden := range []string{rawOrg, rawProj, rawEmail, rawHost, rawIP, rawSecret} {
		if strings.Contains(outbound, forbidden) {
			t.Fatalf("SECURITY FAILURE: outbound cloud request leaked %q:\n%s", forbidden, outbound)
		}
	}
	if !strings.Contains(outbound, "__UTA_") || !strings.Contains(outbound, "[REDACTED:") {
		t.Fatalf("expected salted placeholders and one-way secret marker in outbound body:\n%s", outbound)
	}

	// 2. Final answer MUST restore all reversible values while keeping hard secret scrubbed.
	for _, want := range []string{rawOrg, rawProj, rawEmail, rawHost, rawIP} {
		if !strings.Contains(res.FinalText, want) {
			t.Errorf("FinalText missing restored %q:\n%s", want, res.FinalText)
		}
	}
	if strings.Contains(res.FinalText, rawSecret) {
		t.Errorf("hard secret leaked into FinalText: %s", res.FinalText)
	}
	if strings.Contains(res.FinalText, "__UTA_") {
		t.Errorf("unrestored placeholder leaked into FinalText: %s", res.FinalText)
	}

	// 3. Reasoning event MUST also be restored.
	sawReasoning := false
	for ev := range events {
		if ev.Kind == provider.EventStdoutChunk && strings.Contains(string(ev.Payload), `"reasoning"`) {
			sawReasoning = true
			if strings.Contains(string(ev.Payload), "__UTA_") {
				t.Errorf("reasoning event contained unrestored placeholder: %s", string(ev.Payload))
			}
			if !strings.Contains(string(ev.Payload), rawEmail) {
				t.Errorf("reasoning event missing restored email: %s", string(ev.Payload))
			}
		}
	}
	if !sawReasoning {
		t.Errorf("expected reasoning event on events channel")
	}

	// 4. Local conversation history MUST stay 100% unmasked.
	hist := cloudProv.loadSessionHistory(res.SessionID)
	if len(hist) < 2 {
		t.Fatalf("expected >= 2 history messages, got %d", len(hist))
	}
	for i, msg := range hist {
		if strings.Contains(msg.Content, "__UTA_") {
			t.Errorf("local history[%d] must stay unmasked, got placeholder: %s", i, msg.Content)
		}
	}
	if !strings.Contains(hist[0].Content, rawEmail) || !strings.Contains(hist[1].Content, rawOrg) {
		t.Errorf("local history missing original unmasked values: %+v", hist)
	}

	// 5. Local providers (ollama, lmstudio) bypass wire masking even when PrivacyShield is set.
	for _, localName := range []string{"ollama", "lmstudio"} {
		localProv, err := NewOpenAICompatible(OpenAIConfig{
			Name:        localName,
			BaseURL:     srv.URL,
			KeyOptional: true,
			Model:       "llama3.2",
			Options:     map[string]string{OptAgentic: "0", OptStream: "0"},
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatible(%s): %v", localName, err)
		}
		mu.Lock()
		beforeLen := len(capturedBodies)
		mu.Unlock()

		_, err = localProv.RunHeadless(context.Background(), "Direct local check for "+rawEmail, provider.RunOptions{
			PrivacyShield: shield,
		}, nil)
		if err != nil {
			t.Fatalf("%s RunHeadless: %v", localName, err)
		}
		mu.Lock()
		localBody := capturedBodies[beforeLen]
		mu.Unlock()
		if !strings.Contains(localBody, rawEmail) {
			t.Errorf("local provider %q should bypass privacy masking, got: %s", localName, localBody)
		}
	}
}

func TestPrivacy_OpenAICompat_SSE1ByteSplitChunksAndThinking(t *testing.T) {
	const (
		rawOrg   = "Quantum Dynamics"
		rawEmail = "sec@quantum.internal"
	)
	shield := newTestDeterministicShield(t, privacy.CustomTerm{Value: rawOrg, Type: "ORG"})
	placeholderRe := regexp.MustCompile(`__UTA_[0-9A-F]{4}_[A-Z0-9_]+_[0-9]+__`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		var req nebiusChatRequest
		_ = json.Unmarshal(rawBody, &req)
		userText := req.Messages[len(req.Messages)-1].Content
		tokens := placeholderRe.FindAllString(userText, -1)
		if len(tokens) < 2 {
			http.Error(w, "expected masked tokens", http.StatusBadRequest)
			return
		}
		// Build a response with split tokens and a literal trailing underscore fragment.
		fullThink := fmt.Sprintf("Inspecting %s and %s carefully", tokens[0], tokens[1])
		fullContent := fmt.Sprintf("Report for %s (%s) — done _tail_ok", tokens[0], tokens[1])

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		writeChunk := func(delta map[string]any) {
			payload, _ := json.Marshal(map[string]any{
				"id":    "chatcmpl-sse",
				"model": req.Model,
				"choices": []map[string]any{
					{"index": 0, "delta": delta},
				},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
			if flusher != nil {
				flusher.Flush()
			}
		}

		// Stream thinking 1 rune at a time (1-byte ASCII splits across every placeholder).
		for _, r := range fullThink {
			writeChunk(map[string]any{"reasoning_content": string(r)})
		}
		// Stream assistant content 1 rune at a time (1-byte ASCII splits across every placeholder).
		for _, r := range fullContent {
			writeChunk(map[string]any{"content": string(r)})
		}
		// Usage chunk + [DONE]
		usagePayload, _ := json.Marshal(map[string]any{
			"id":      "chatcmpl-sse",
			"model":   req.Model,
			"choices": []any{},
			"usage":   map[string]any{"prompt_tokens": 30, "completion_tokens": 25},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", usagePayload)
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	prov, err := NewOpenAICompatible(OpenAIConfig{
		Name:    "openrouter",
		BaseURL: srv.URL,
		Model:   "anthropic/claude-sonnet-4",
		Options: map[string]string{OptAgentic: "0", OptStream: "1"},
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatible: %v", err)
	}
	prov.APIKey = "test-or-key"

	events := make(chan provider.Event, 256)
	res, err := prov.RunHeadless(context.Background(), fmt.Sprintf("Audit %s contact %s", rawOrg, rawEmail), provider.RunOptions{
		PrivacyShield: shield,
	}, events)
	close(events)
	if err != nil {
		t.Fatalf("SSE RunHeadless: %v", err)
	}

	var streamedText strings.Builder
	var reasoningText string
	for ev := range events {
		switch ev.Kind {
		case provider.EventAssistantText:
			var p struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err == nil {
				if strings.Contains(p.Text, "__UTA_") {
					t.Fatalf("SSE chunk leaked partial/raw placeholder: %q", p.Text)
				}
				streamedText.WriteString(p.Text)
			}
		case provider.EventStdoutChunk:
			var p struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err == nil && p.Type == "reasoning" {
				reasoningText = p.Text
			}
		}
	}

	wantContent := fmt.Sprintf("Report for %s (%s) — done _tail_ok", rawOrg, rawEmail)
	if res.FinalText != wantContent {
		t.Errorf("FinalText = %q, want %q", res.FinalText, wantContent)
	}
	if streamedText.String() != wantContent {
		t.Errorf("streamed EventAssistantText = %q, want %q", streamedText.String(), wantContent)
	}
	wantThink := fmt.Sprintf("Inspecting %s and %s carefully", rawOrg, rawEmail)
	if reasoningText != wantThink {
		t.Errorf("streamed reasoning = %q, want %q", reasoningText, wantThink)
	}
}

func TestPrivacy_OpenAICompat_ToolCallsJSONQuotesNewlinesAndEditFile(t *testing.T) {
	// Vaulted values containing quotes AND newlines that MUST remain valid JSON
	// when restored into edit_file tool_call arguments.
	const (
		rawPerson = `Alice "Chief" Rivera`
		rawNote   = "alpha \"quoted\"\nsecond line"
		rawEmail  = "alice.chief@acme.internal"
	)

	shield := newTestDeterministicShield(t,
		privacy.CustomTerm{Value: rawPerson, Type: "PERSON"},
		privacy.CustomTerm{Value: rawNote, Type: "CUSTOM"},
	)

	workdir := t.TempDir()
	filePath := filepath.Join(workdir, "config.txt")
	initialContent := fmt.Sprintf("owner=%s\nemail=%s\nnote=%s\nstatus=draft\n", rawPerson, rawEmail, rawNote)
	if err := os.WriteFile(filePath, []byte(initialContent), 0o644); err != nil {
		t.Fatalf("write config.txt: %v", err)
	}

	var (
		mu       sync.Mutex
		requests []string
	)
	placeholderRe := regexp.MustCompile(`__UTA_[0-9A-F]{4}_([A-Z0-9_]+)_[0-9]+__`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		bodyStr := string(rawBody)
		mu.Lock()
		round := len(requests)
		requests = append(requests, bodyStr)
		mu.Unlock()

		var req nebiusChatRequest
		_ = json.Unmarshal(rawBody, &req)

		w.Header().Set("Content-Type", "application/json")
		if round == 0 {
			// Extract the exact placeholders for PERSON, EMAIL, CUSTOM from the masked user prompt.
			userMsg := req.Messages[len(req.Messages)-1].Content
			byCat := map[string]string{}
			for _, m := range placeholderRe.FindAllStringSubmatch(userMsg, -1) {
				byCat[m[1]] = m[0]
			}
			personTok := byCat["PERSON"]
			emailTok := byCat["EMAIL"]
			customTok := byCat["CUSTOM"]
			if personTok == "" || emailTok == "" || customTok == "" {
				http.Error(w, fmt.Sprintf("missing placeholders in %q (got %v)", userMsg, byCat), http.StatusBadRequest)
				return
			}

			argsObj := map[string]any{
				"path":        "config.txt",
				"target":      fmt.Sprintf("owner=%s\nemail=%s\nnote=%s\nstatus=draft", personTok, emailTok, customTok),
				"replacement": fmt.Sprintf("owner=%s\nemail=%s\nnote=%s\nstatus=approved", personTok, emailTok, customTok),
			}
			argsBytes, _ := json.Marshal(argsObj)

			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "chatcmpl-tool-1",
				"model": req.Model,
				"choices": []map[string]any{
					{
						"index": 0,
						"message": map[string]any{
							"role":    "assistant",
							"content": "",
							"tool_calls": []map[string]any{
								{
									"id":   "call_edit_1",
									"type": "function",
									"function": map[string]any{
										"name":      "edit_file",
										"arguments": string(argsBytes),
									},
								},
							},
						},
						"finish_reason": "tool_calls",
					},
				},
			})
			return
		}

		// Round 2: confirm edit completed and echo back the tool result cleanly.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-tool-2",
			"model": req.Model,
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": "Updated config.txt cleanly.",
					},
					"finish_reason": "stop",
				},
			},
		})
	}))
	defer srv.Close()

	prov, err := NewOpenAICompatible(OpenAIConfig{
		Name:    "anthropic",
		BaseURL: srv.URL,
		Model:   "claude-sonnet-4",
		Options: map[string]string{OptStream: "0", OptInjectRules: "0", OptSentinel: "0"},
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatible: %v", err)
	}
	prov.APIKey = "test-ant-key"

	gate := &spyPrivacyToolGate{}
	prompt := fmt.Sprintf(
		"In config.txt update status=draft to status=approved for owner=%s email=%s note=%s",
		rawPerson, rawEmail, rawNote,
	)
	res, err := prov.RunHeadless(context.Background(), prompt, provider.RunOptions{
		Workdir:         workdir,
		PreApproveTools: []string{"*"},
		ToolGate:        gate,
		PrivacyShield:   shield,
	}, nil)
	if err != nil {
		t.Fatalf("RunHeadless with edit_file tool call: %v", err)
	}
	if res.FinalText != "Updated config.txt cleanly." {
		t.Errorf("FinalText = %q, want confirmation", res.FinalText)
	}

	// 1. Verify ToolGate received VALID JSON with restored quotes & newlines BEFORE execution!
	gate.mu.Lock()
	if len(gate.reqs) != 1 {
		gate.mu.Unlock()
		t.Fatalf("expected 1 ToolGate check, got %d", len(gate.reqs))
	}
	gateReq := gate.reqs[0]
	gate.mu.Unlock()

	if !json.Valid([]byte(gateReq.Arguments)) {
		t.Fatalf("ToolGate received invalid JSON after DeanonymizeJSON: %s", gateReq.Arguments)
	}
	var parsedArgs map[string]string
	if err := json.Unmarshal([]byte(gateReq.Arguments), &parsedArgs); err != nil {
		t.Fatalf("unmarshal restored ToolGate args: %v", err)
	}
	if !strings.Contains(parsedArgs["target"], rawPerson) || !strings.Contains(parsedArgs["target"], rawNote) || !strings.Contains(parsedArgs["target"], rawEmail) {
		t.Errorf("ToolGate target missing restored quotes/newlines/email: %q", parsedArgs["target"])
	}

	// 2. Verify edit_file succeeded on disk with the exact unmasked text!
	gotDisk, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("read edited config.txt: %v", err)
	}
	wantDisk := fmt.Sprintf("owner=%s\nemail=%s\nnote=%s\nstatus=approved\n", rawPerson, rawEmail, rawNote)
	if string(gotDisk) != wantDisk {
		t.Fatalf("edited file mismatch:\ngot:\n%q\nwant:\n%q", string(gotDisk), wantDisk)
	}

	// 3. Verify NEITHER Round 1 NOR Round 2 outbound HTTP bodies leaked ANY raw value!
	mu.Lock()
	reqs := append([]string(nil), requests...)
	mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 outbound rounds, got %d", len(reqs))
	}
	for roundIdx, body := range reqs {
		for _, leak := range []string{rawEmail, "Alice", "Chief", "second line"} {
			if strings.Contains(body, leak) {
				t.Errorf("round %d outbound HTTP body leaked %q:\n%s", roundIdx+1, leak, body)
			}
		}
	}
}

func TestPrivacy_OpenAICompat_DriftFailClosedAndHistoryCompaction(t *testing.T) {
	// Subtest 1: Placeholder drift emits a non-fatal warning event.
	t.Run("drift_warning", func(t *testing.T) {
		shield := newTestDeterministicShield(t)
		salt := shield.Vault().Salt()
		driftedToken := "uta_" + strings.ToLower(salt) + "_email_1"

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "chatcmpl-drift",
				"model": "gpt-4.1-mini",
				"choices": []map[string]any{
					{
						"index": 0,
						"message": map[string]any{
							"role":    "assistant",
							"content": "Referencing drifted token " + driftedToken,
						},
						"finish_reason": "stop",
					},
				},
			})
		}))
		defer srv.Close()

		prov, err := NewOpenAICompatible(OpenAIConfig{
			Name:    "openai",
			BaseURL: srv.URL,
			Model:   "gpt-4.1-mini",
			Options: map[string]string{OptAgentic: "0", OptStream: "0"},
		})
		if err != nil {
			t.Fatal(err)
		}
		prov.APIKey = "test-key"

		events := make(chan provider.Event, 16)
		_, err = prov.RunHeadless(context.Background(), "Contact bob@acme.internal", provider.RunOptions{
			PrivacyShield: shield,
		}, events)
		close(events)
		if err != nil {
			t.Fatalf("expected non-fatal run on drift, got error: %v", err)
		}

		sawDrift := false
		for ev := range events {
			if ev.Kind == provider.EventStdoutChunk && strings.Contains(string(ev.Payload), "privacy_drift_warning") {
				sawDrift = true
			}
		}
		if !sawDrift {
			t.Errorf("expected privacy_drift_warning event when model drifts placeholder")
		}
	})

	// Subtest 2: Fail-closed when hybrid Stage 2 local SLM extractor fails -> 0 cloud calls!
	t.Run("fail_closed_zero_cloud_calls", func(t *testing.T) {
		cfg := privacy.DefaultConfig()
		cfg.Mode = privacy.ModeHybrid
		cfg.FailClosed = privacy.BoolPtr(true)
		shield, err := privacy.NewShield("fail-closed-test", cfg, failingPrivacyExtractor{})
		if err != nil {
			t.Fatalf("NewShield: %v", err)
		}
		defer shield.Close()

		cloudHits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cloudHits++
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		prov, err := NewOpenAICompatible(OpenAIConfig{
			Name:    "openai",
			BaseURL: srv.URL,
			Model:   "gpt-4.1-mini",
			Options: map[string]string{OptAgentic: "0", OptStream: "0"},
		})
		if err != nil {
			t.Fatal(err)
		}
		prov.APIKey = "test-key"

		_, err = prov.RunHeadless(context.Background(), "Secret project notes for alice@acme.internal", provider.RunOptions{
			PrivacyShield: shield,
		}, nil)
		if !errors.Is(err, privacy.ErrLocalExtractorUnavailable) {
			t.Fatalf("expected ErrLocalExtractorUnavailable, got: %v", err)
		}
		if cloudHits != 0 {
			t.Fatalf("SECURITY FAILURE: cloud endpoint received %d requests despite fail-closed mask error", cloudHits)
		}
	})

	// Subtest 3: History compaction masks outbound transcript & restores summary in local history.
	t.Run("history_compaction_masked", func(t *testing.T) {
		const rawEmail = "compact.owner@acme.internal"
		shield := newTestDeterministicShield(t)
		placeholderRe := regexp.MustCompile(`__UTA_[0-9A-F]{4}_[A-Z0-9_]+_[0-9]+__`)

		var compactBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawBody, _ := io.ReadAll(r.Body)
			compactBody = string(rawBody)
			var req nebiusChatRequest
			_ = json.Unmarshal(rawBody, &req)
			userMsg := req.Messages[len(req.Messages)-1].Content
			tok := placeholderRe.FindString(userMsg)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "chatcmpl-compact",
				"model": req.Model,
				"choices": []map[string]any{
					{
						"index": 0,
						"message": map[string]any{
							"role":    "assistant",
							"content": "Compacted summary referencing " + tok,
						},
						"finish_reason": "stop",
					},
				},
				"usage": map[string]any{"prompt_tokens": 40, "completion_tokens": 12},
			})
		}))
		defer srv.Close()

		prov, err := NewOpenAICompatible(OpenAIConfig{
			Name:    "openai",
			BaseURL: srv.URL,
			Model:   "gpt-4.1-mini",
			Options: map[string]string{OptCompactHistoryTokens: "10"},
		})
		if err != nil {
			t.Fatal(err)
		}

		history := []nebiusChatMessage{
			{Role: "system", Content: "System instructions."},
			{Role: "user", Content: "Earlier discussion about " + rawEmail + " " + strings.Repeat("details ", 40)},
			{Role: "assistant", Content: "Understood for " + rawEmail},
			{Role: "user", Content: "Follow-up about " + rawEmail},
			{Role: "assistant", Content: "Confirmed details for " + rawEmail},
			{Role: "user", Content: "Recent message 1"},
			{Role: "assistant", Content: "Recent reply 1"},
			{Role: "user", Content: "Recent message 2"},
			{Role: "assistant", Content: "Recent reply 2"},
		}

		newHist, _, _ := prov.compactHistory(context.Background(), srv.Client(), "test-key", srv.URL, history, provider.RunOptions{
			PrivacyShield: shield,
		}, nil)

		if compactBody == "" {
			t.Fatal("expected compaction call to hit server")
		}
		if strings.Contains(compactBody, rawEmail) {
			t.Fatalf("SECURITY FAILURE: compaction request leaked raw email:\n%s", compactBody)
		}
		if len(newHist) >= len(history) {
			t.Fatalf("expected history to be compacted: before=%d after=%d", len(history), len(newHist))
		}
		summaryMsg := newHist[1].Content
		if !strings.Contains(summaryMsg, rawEmail) || strings.Contains(summaryMsg, "__UTA_") {
			t.Fatalf("compacted local history should contain restored email without placeholders, got: %q", summaryMsg)
		}
	})
}
