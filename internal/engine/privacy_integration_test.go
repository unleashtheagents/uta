package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/unleashtheagents/uta/internal/privacy"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/provider/builtin"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

type spyExternalCLIProvider struct {
	name  string
	calls atomic.Int32
	onRun func(ctx context.Context, prompt string, opts provider.RunOptions) (provider.RunResult, error)
}

func (p *spyExternalCLIProvider) Name() string { return p.name }

func (p *spyExternalCLIProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{Available: true, BinaryPath: "/fake/" + p.name}
}

func (p *spyExternalCLIProvider) RunHeadless(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	p.calls.Add(1)
	if p.onRun != nil {
		return p.onRun(ctx, prompt, opts)
	}
	return provider.RunResult{FinalText: "ok"}, nil
}

func TestPrivacy_Supervisor_CloudMaskingAndZeroLeakAuditSummary(t *testing.T) {
	t.Setenv(privacy.EnvPrivacyShield, "")
	t.Setenv(privacy.EnvPrivacyModel, "")
	t.Setenv(privacy.EnvPrivacyEndpoint, "")

	const (
		rawProj   = "Project Titan"
		rawEmail  = "bob.ops@corp.internal"
		rawHost   = "payments.prod.internal"
		rawIP     = "10.88.1.9"
		rawSecret = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	)

	utaHome := t.TempDir()
	workdir := t.TempDir()
	t.Setenv("UTA_HOME", utaHome)

	// Configure repo .uta/privacy.yaml with custom term.
	repoCfg := privacy.DefaultConfig()
	repoCfg.Mode = privacy.ModeOff // overridden to deterministic by RunRequest.PrivacyShield
	repoCfg.CustomTerms = []privacy.CustomTerm{
		{Value: rawProj, Type: "PROJECT"},
	}
	if err := privacy.SaveConfig(filepath.Join(workdir, ".uta", "privacy.yaml"), repoCfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	var (
		mu             sync.Mutex
		outboundBodies []string
	)
	placeholderRe := regexp.MustCompile(`__UTA_[0-9A-F]{4}_[A-Z0-9_]+_[0-9]+__`)

	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		mu.Lock()
		outboundBodies = append(outboundBodies, bodyStr)
		mu.Unlock()

		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &req)
		last := ""
		if len(req.Messages) > 0 {
			last = req.Messages[len(req.Messages)-1].Content
		}
		toks := placeholderRe.FindAllString(last, -1)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-sup-priv",
			"model": req.Model,
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": "Resolved entities: " + strings.Join(toks, ", "),
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{"prompt_tokens": 45, "completion_tokens": 18},
		})
	}))
	defer cloudSrv.Close()

	cloudProv, err := builtin.NewOpenAICompatible(builtin.OpenAIConfig{
		Name:    "openai",
		BaseURL: cloudSrv.URL,
		Model:   "gpt-4.1-mini",
		Options: map[string]string{builtin.OptAgentic: "0", builtin.OptStream: "0", builtin.OptInjectRules: "0"},
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatible: %v", err)
	}
	cloudProv.APIKey = "test-openai-key"

	deps := newTestDeps(t)
	if err := deps.Registry.Register(cloudProv, true); err != nil {
		t.Fatalf("register openai: %v", err)
	}
	sup := New(deps)

	subPrompt := fmt.Sprintf("Audit %s owned by %s on %s (%s) with leaked token %s", rawProj, rawEmail, rawHost, rawIP, rawSecret)
	res, err := sup.Run(context.Background(), RunRequest{
		Goal:          "Run privacy-shielded audit",
		WorkerName:    "openai",
		Workdir:       workdir,
		PrivacyShield: "deterministic",
		SkipSynthesis: true,
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "Audit service", Prompt: subPrompt},
		},
	})
	if err != nil {
		t.Fatalf("Supervisor.Run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("Status = %q, want completed", res.Status)
	}

	// 1. Outbound cloud traffic MUST NEVER contain any raw sensitive string or secret.
	mu.Lock()
	bodies := append([]string(nil), outboundBodies...)
	mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("expected at least 1 cloud API request")
	}
	for i, body := range bodies {
		for _, leak := range []string{rawProj, rawEmail, rawHost, rawIP, rawSecret} {
			if strings.Contains(body, leak) {
				t.Fatalf("SECURITY FAILURE: outbound cloud request #%d leaked %q:\n%s", i+1, leak, body)
			}
		}
	}

	// 2. FinalAnswer MUST restore reversible entities while keeping hard secret scrubbed.
	for _, want := range []string{rawProj, rawEmail, rawHost, rawIP} {
		if !strings.Contains(res.FinalAnswer, want) {
			t.Errorf("FinalAnswer missing restored %q:\n%s", want, res.FinalAnswer)
		}
	}
	if strings.Contains(res.FinalAnswer, rawSecret) {
		t.Errorf("hard secret must remain one-way redacted in FinalAnswer: %s", res.FinalAnswer)
	}

	// 3. Trajectory MUST contain zero-leak privacy_audit_summary with category counts ONLY!
	events, err := deps.Store.ListEvents(res.SessionID, 0, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var auditPayload string
	var audit struct {
		Type           string         `json:"type"`
		Mode           string         `json:"mode"`
		TotalVaulted   int            `json:"total_vaulted"`
		TotalOneWay    int            `json:"total_one_way"`
		CategoryCounts map[string]int `json:"category_counts"`
	}
	foundAudit := false
	for _, ev := range events {
		if ev.Kind == string(trajectory.SubtaskStdout) && strings.Contains(string(ev.Payload), `"privacy_audit_summary"`) {
			auditPayload = string(ev.Payload)
			if err := json.Unmarshal(ev.Payload, &audit); err != nil {
				t.Fatalf("unmarshal privacy_audit_summary: %v", err)
			}
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("expected privacy_audit_summary event in session trajectory")
	}
	if audit.Mode != "deterministic" || audit.TotalVaulted < 4 || audit.TotalOneWay < 1 {
		t.Fatalf("unexpected privacy_audit_summary counts: %+v", audit)
	}
	if audit.CategoryCounts["EMAIL"] < 1 || audit.CategoryCounts["PROJECT"] < 1 || audit.CategoryCounts["IP"] < 1 {
		t.Errorf("missing expected category counts: %+v", audit.CategoryCounts)
	}
	// Verify zero-leak property of audit summary payload.
	for _, leak := range []string{rawProj, rawEmail, rawHost, rawIP, rawSecret, "__UTA_"} {
		if strings.Contains(auditPayload, leak) {
			t.Fatalf("SECURITY FAILURE: privacy_audit_summary leaked %q:\n%s", leak, auditPayload)
		}
	}
}

func TestPrivacy_Supervisor_ExternalCLIOAuthFailsClosed(t *testing.T) {
	t.Setenv(privacy.EnvPrivacyShield, "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CODEX_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("UTA_HOME", t.TempDir())

	for _, cliName := range []string{"claude", "codex", "gemini", "agy"} {
		t.Run(cliName+"_oauth_fails_closed", func(t *testing.T) {
			deps := newTestDeps(t)
			spy := &spyExternalCLIProvider{name: cliName}
			if err := deps.Registry.Register(spy, true); err != nil {
				t.Fatalf("register %s: %v", cliName, err)
			}
			sup := New(deps)

			res, err := sup.Run(context.Background(), RunRequest{
				Goal:          "Refactor internal service",
				WorkerName:    cliName,
				Workdir:       t.TempDir(),
				PrivacyShield: "deterministic",
				SkipSynthesis: true,
				PreSetSubtasks: []SubtaskSpec{
					{ID: "s1", Title: "Refactor", Prompt: "Check alice@acme.internal"},
				},
			})
			if !errors.Is(err, privacy.ErrPrivacyCLIUnsupported) {
				t.Fatalf("%s OAuth err = %v, want ErrPrivacyCLIUnsupported", cliName, err)
			}
			if res.Status != "failed" {
				t.Errorf("%s OAuth status = %q, want failed", cliName, res.Status)
			}
			if got := spy.calls.Load(); got != 0 {
				t.Fatalf("SECURITY FAILURE: external CLI %q was invoked %d times despite OAuth fail-closed!", cliName, got)
			}
		})
	}
}

func TestPrivacy_Supervisor_ExternalCLIAPIKeyProxiedCleanly(t *testing.T) {
	t.Setenv(privacy.EnvPrivacyShield, "")
	t.Setenv("UTA_HOME", t.TempDir())

	const (
		rawEmail = "carol.lead@acme.internal"
		rawIP    = "192.168.50.10"
	)

	var (
		mu             sync.Mutex
		upstreamBodies []string
		upstreamAPIKey string
	)
	placeholderRe := regexp.MustCompile(`__UTA_[0-9A-F]{4}_([A-Z0-9_]+)_[0-9]+__`)

	// Mock Anthropic upstream server behind the loopback privacy proxy.
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		mu.Lock()
		upstreamBodies = append(upstreamBodies, bodyStr)
		upstreamAPIKey = r.Header.Get("x-api-key")
		mu.Unlock()

		byCat := map[string]string{}
		for _, m := range placeholderRe.FindAllStringSubmatch(bodyStr, -1) {
			byCat[m[1]] = m[0]
		}
		emailTok := byCat["EMAIL"]
		ipTok := byCat["IP"]

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":   "msg_proxy_1",
			"type": "message",
			"role": "assistant",
			"content": []map[string]any{
				{
					"type": "text",
					"text": fmt.Sprintf("Contact %s on host %s.", emailTok, ipTok),
				},
				{
					"type": "tool_use",
					"id":   "toolu_1",
					"name": "edit_file",
					"input": map[string]any{
						"path":   "hosts.txt",
						"target": fmt.Sprintf("email=%s\nip=%s", emailTok, ipTok),
					},
				},
			},
			"stop_reason": "end_turn",
		})
	}))
	defer upstreamSrv.Close()

	var observedProxyBaseURL string
	fakeClaude := &spyExternalCLIProvider{
		name: "claude",
		onRun: func(ctx context.Context, prompt string, opts provider.RunOptions) (provider.RunResult, error) {
			// Verify RunOptions.Env received loopback proxy ANTHROPIC_BASE_URL (NOT raw upstream URL).
			baseURL, ok := envLookupLast(opts.Env, "ANTHROPIC_BASE_URL")
			if !ok || !strings.HasPrefix(baseURL, "http://127.0.0.1:") {
				return provider.RunResult{}, fmt.Errorf("expected loopback proxy ANTHROPIC_BASE_URL in opts.Env, got %q", baseURL)
			}
			observedProxyBaseURL = baseURL

			// Simulate Claude CLI calling its configured ANTHROPIC_BASE_URL/v1/messages with real local data!
			payload, _ := json.Marshal(map[string]any{
				"model":      "claude-sonnet-4",
				"max_tokens": 256,
				"messages": []map[string]any{
					{"role": "user", "content": prompt},
				},
			})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/messages", bytes.NewReader(payload))
			if err != nil {
				return provider.RunResult{}, err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", "sk-ant-api03-test-proxy-key")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return provider.RunResult{}, err
			}
			defer resp.Body.Close()
			respBytes, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				return provider.RunResult{}, fmt.Errorf("proxy HTTP %d: %s", resp.StatusCode, string(respBytes))
			}

			var parsed struct {
				Content []struct {
					Type  string         `json:"type"`
					Text  string         `json:"text"`
					Input map[string]any `json:"input"`
				} `json:"content"`
			}
			if err := json.Unmarshal(respBytes, &parsed); err != nil {
				return provider.RunResult{}, err
			}
			var out strings.Builder
			for _, blk := range parsed.Content {
				if blk.Type == "text" {
					out.WriteString(blk.Text)
				}
				if blk.Type == "tool_use" {
					out.WriteString(" | tool_target=")
					out.WriteString(fmt.Sprint(blk.Input["target"]))
				}
			}
			return provider.RunResult{FinalText: out.String()}, nil
		},
	}

	deps := newTestDeps(t)
	if err := deps.Registry.Register(fakeClaude, true); err != nil {
		t.Fatalf("register claude: %v", err)
	}
	sup := New(deps)

	res, err := sup.Run(context.Background(), RunRequest{
		Goal:          "Patch internal hosts",
		WorkerName:    "claude",
		Workdir:       t.TempDir(),
		PrivacyShield: "deterministic",
		SkipSynthesis: true,
		Env: []string{
			"ANTHROPIC_API_KEY=sk-ant-api03-test-proxy-key",
			"ANTHROPIC_BASE_URL=" + upstreamSrv.URL,
		},
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "Patch hosts", Prompt: fmt.Sprintf("Owner is %s at %s", rawEmail, rawIP)},
		},
	})
	if err != nil {
		t.Fatalf("Supervisor.Run API-key CLI proxy failed: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("Status = %q, want completed", res.Status)
	}
	if observedProxyBaseURL == "" || observedProxyBaseURL == upstreamSrv.URL {
		t.Fatalf("expected loopback proxy URL, got %q", observedProxyBaseURL)
	}

	// 1. Upstream server received masked payload + preserved x-api-key.
	mu.Lock()
	if len(upstreamBodies) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 proxied upstream call, got %d", len(upstreamBodies))
	}
	upBody := upstreamBodies[0]
	gotKey := upstreamAPIKey
	mu.Unlock()

	if gotKey != "sk-ant-api03-test-proxy-key" {
		t.Errorf("upstream x-api-key = %q, want preserved API key", gotKey)
	}
	for _, leak := range []string{rawEmail, rawIP} {
		if strings.Contains(upBody, leak) {
			t.Fatalf("SECURITY FAILURE: proxied upstream request leaked %q:\n%s", leak, upBody)
		}
	}

	// 2. CLI received fully restored text AND tool_use input.
	if !strings.Contains(res.FinalAnswer, rawEmail) || !strings.Contains(res.FinalAnswer, rawIP) {
		t.Fatalf("CLI FinalAnswer missing restored values:\n%s", res.FinalAnswer)
	}
	if !strings.Contains(res.FinalAnswer, "tool_target=email="+rawEmail+"\nip="+rawIP) {
		t.Fatalf("CLI tool_use input not cleanly restored:\n%s", res.FinalAnswer)
	}

	// 3. Trajectory recorded zero-leak AuditSummary including proxied counts.
	events, err := deps.Store.ListEvents(res.SessionID, 0, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	foundSummary := false
	for _, ev := range events {
		if ev.Kind == string(trajectory.SubtaskStdout) && strings.Contains(string(ev.Payload), `"privacy_audit_summary"`) {
			foundSummary = true
			if strings.Contains(string(ev.Payload), rawEmail) || strings.Contains(string(ev.Payload), rawIP) {
				t.Fatalf("privacy_audit_summary leaked raw values: %s", string(ev.Payload))
			}
			var summary struct {
				CategoryCounts map[string]int `json:"category_counts"`
			}
			_ = json.Unmarshal(ev.Payload, &summary)
			if summary.CategoryCounts["EMAIL"] < 1 || summary.CategoryCounts["IP"] < 1 {
				t.Errorf("proxied counts missing in audit summary: %+v", summary.CategoryCounts)
			}
		}
	}
	if !foundSummary {
		t.Errorf("expected privacy_audit_summary trajectory event for proxied CLI run")
	}
}

func TestPrivacy_Supervisor_HybridFailClosedActionableHint(t *testing.T) {
	t.Setenv(privacy.EnvPrivacyShield, "")
	t.Setenv(privacy.EnvPrivacyModel, "")
	t.Setenv(privacy.EnvPrivacyEndpoint, "")
	t.Setenv("UTA_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // no llama-server binary

	// Point OLLAMA_HOST at a closed loopback port so DetectRuntimeStatus fails fast.
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	deadURL := deadSrv.URL
	deadSrv.Close()
	t.Setenv("OLLAMA_HOST", deadURL)

	deps := newTestDeps(t)
	worker := &spyExternalCLIProvider{name: "openai"}
	if err := deps.Registry.Register(worker, true); err != nil {
		t.Fatalf("register openai: %v", err)
	}
	sup := New(deps)

	_, err := sup.Run(context.Background(), RunRequest{
		Goal:          "Analyze internal code",
		WorkerName:    "openai",
		Workdir:       t.TempDir(),
		PrivacyShield: "hybrid",
		SkipSynthesis: true,
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "Analyze", Prompt: "hello"},
		},
	})
	if !errors.Is(err, privacy.ErrLocalExtractorUnavailable) {
		t.Fatalf("hybrid unreachable err = %v, want ErrLocalExtractorUnavailable", err)
	}
	for _, hint := range []string{"uta privacy setup", "--privacy-shield deterministic"} {
		if !strings.Contains(err.Error(), hint) {
			t.Errorf("error missing actionable hint %q: %v", hint, err)
		}
	}
	if worker.calls.Load() != 0 {
		t.Fatalf("worker must not be called when hybrid privacy shield fails closed")
	}
}
