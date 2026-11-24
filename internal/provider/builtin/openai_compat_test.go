package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
)

// recordedCall is one request the fake endpoint received.
type recordedCall struct {
	Path   string
	Header http.Header
	Body   map[string]any
}

func (c recordedCall) model() string { s, _ := c.Body["model"].(string); return s }

func (c recordedCall) toolNames() []string {
	var out []string
	tools, _ := c.Body["tools"].([]any)
	for _, t := range tools {
		if fn, ok := t.(map[string]any)["function"].(map[string]any); ok {
			name, _ := fn["name"].(string)
			out = append(out, name)
		}
	}
	return out
}

// fakeEndpoint is an OpenAI-compatible server whose answers a test scripts
// per request.
type fakeEndpoint struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	calls []recordedCall
	// reply returns the JSON body for the n-th chat completion (0-based).
	reply func(n int, call recordedCall) (status int, body string)
}

func newFakeEndpoint(t *testing.T, reply func(n int, call recordedCall) (int, string)) *fakeEndpoint {
	t.Helper()
	f := &fakeEndpoint{t: t, reply: reply}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		call := recordedCall{Path: r.URL.Path, Header: r.Header.Clone()}
		_ = json.Unmarshal(raw, &call.Body)
		f.mu.Lock()
		n := 0
		for _, c := range f.calls {
			if c.Path == call.Path {
				n++
			}
		}
		f.calls = append(f.calls, call)
		f.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"small"},{"id":"large"}]}`)
			return
		}
		status, body := f.reply(n, call)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEndpoint) chatCalls() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedCall
	for _, c := range f.calls {
		if strings.HasSuffix(c.Path, "/chat/completions") {
			out = append(out, c)
		}
	}
	return out
}

func textReply(text string) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": text}}},
		"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 500},
	})
	return string(b)
}

func toolReply(name, args string) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{
			"role": "assistant", "content": "",
			"tool_calls": []map[string]any{{"id": "call_1", "type": "function",
				"function": map[string]any{"name": name, "arguments": args}}},
		}}},
		"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
	})
	return string(b)
}

func always(text string) func(int, recordedCall) (int, string) {
	return func(int, recordedCall) (int, string) { return http.StatusOK, textReply(text) }
}

func mustProvider(t *testing.T, cfg OpenAIConfig) *OpenAICompatible {
	t.Helper()
	p, err := NewOpenAICompatible(cfg)
	if err != nil {
		t.Fatalf("NewOpenAICompatible: %v", err)
	}
	return p
}

// clearEnv keeps the developer's own shell variables out of a test.
func clearEnv(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		t.Setenv(n, "")
	}
}

func TestNewOpenAICompatible_Validation(t *testing.T) {
	ok := OpenAIConfig{Name: "local", BaseURL: "http://localhost:1/v1", Model: "m"}
	if _, err := NewOpenAICompatible(ok); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	bad := map[string]OpenAIConfig{
		"upper-case name":  {Name: "Local", BaseURL: ok.BaseURL, Model: "m"},
		"name with a dot":  {Name: "my.gw", BaseURL: ok.BaseURL, Model: "m"},
		"leading digit":    {Name: "1st", BaseURL: ok.BaseURL, Model: "m"},
		"no base URL":      {Name: "local", Model: "m"},
		"base URL scheme":  {Name: "local", BaseURL: "localhost:11434/v1", Model: "m"},
		"no model":         {Name: "local", BaseURL: ok.BaseURL},
		"negative pricing": {Name: "local", BaseURL: ok.BaseURL, Model: "m", Prices: map[string]ModelPrice{"m": {InputUSDPerMtok: -1}}},
	}
	for name, cfg := range bad {
		if _, err := NewOpenAICompatible(cfg); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}

	// A descriptor that names only role models runs the rest on the worker's.
	p := mustProvider(t, OpenAIConfig{Name: "local", BaseURL: ok.BaseURL, RoleModels: map[provider.Role]string{provider.RoleWorker: "w"}})
	clearEnv(t, "LOCAL_MODEL")
	if _, _, model, routing := p.resolveConfigForRole(nil, provider.RoleJudge); model != "w" || routing != "default" {
		t.Errorf("judge model = %q (%s), want the worker's as default", model, routing)
	}
}

func TestOpenAICompatible_NamesAndVariables(t *testing.T) {
	p := mustProvider(t, OpenAIConfig{Name: "my-gateway", BaseURL: "https://llm.example.com/v1/", Model: "m"})
	if p.Name() != "my-gateway" {
		t.Errorf("Name = %q", p.Name())
	}
	if got := p.APIKeyEnvVar(); got != "MY_GATEWAY_API_KEY" {
		t.Errorf("APIKeyEnvVar = %q", got)
	}
	if got := p.ModelEnvVar(); got != "MY_GATEWAY_MODEL" {
		t.Errorf("ModelEnvVar = %q", got)
	}
	clearEnv(t, "MY_GATEWAY_API_KEY", "MY_GATEWAY_BASE_URL", "MY_GATEWAY_MODEL")
	if _, base, _ := p.resolveConfig(nil); base != "https://llm.example.com/v1" {
		t.Errorf("base URL = %q, want the trailing slash trimmed", base)
	}

	custom := mustProvider(t, OpenAIConfig{Name: "hf", BaseURL: "https://x/v1", Model: "m", APIKeyEnv: "HF_TOKEN"})
	if got := custom.APIKeyEnvVar(); got != "HF_TOKEN" {
		t.Errorf("explicit key variable = %q", got)
	}

	// The zero value stays the Nebius preset, variable for variable.
	neb := &Nebius{}
	if neb.Name() != "nebius" || neb.APIKeyEnvVar() != "NEBIUS_API_KEY" || neb.ModelEnvVar() != "NEBIUS_MODEL" {
		t.Errorf("preset = %s / %s / %s", neb.Name(), neb.APIKeyEnvVar(), neb.ModelEnvVar())
	}
	if neb.ResolveModel("ultra") != NebiusModelUltra {
		t.Errorf("preset alias not resolved")
	}
}

func TestOpenAICompatible_RunsAgainstAKeylessEndpoint(t *testing.T) {
	clearEnv(t, "LOCAL_API_KEY", "LOCAL_MODEL", "LOCAL_BASE_URL")
	ep := newFakeEndpoint(t, always("hello from the endpoint"))
	t.Setenv("LOCAL_GATEWAY_KEY", "from-the-environment")
	t.Setenv("LOCAL_UNSET", "")
	p := mustProvider(t, OpenAIConfig{
		Name: "local", BaseURL: ep.srv.URL + "/v1", Model: "small", KeyOptional: true,
		Headers: map[string]string{"X-Title": "uta", "api-key": "${LOCAL_GATEWAY_KEY}", "X-Unset": "${LOCAL_UNSET}"},
		Prices:  map[string]ModelPrice{"small": {InputUSDPerMtok: 2, OutputUSDPerMtok: 8}},
	})

	events := make(chan provider.Event, 64)
	res, err := p.RunHeadless(context.Background(), "say hello", provider.RunOptions{Env: []string{"UTA_LOCAL_STREAM=0"}}, events)
	close(events)
	if err != nil {
		t.Fatalf("RunHeadless: %v", err)
	}
	if res.FinalText != "hello from the endpoint" {
		t.Errorf("FinalText = %q", res.FinalText)
	}
	if !strings.HasPrefix(res.SessionID, "local-") {
		t.Errorf("SessionID = %q, want the provider's name as prefix", res.SessionID)
	}
	if res.TokensIn != 1000 || res.TokensOut != 500 {
		t.Errorf("tokens = %d/%d", res.TokensIn, res.TokensOut)
	}
	// 1000 in at $2/M + 500 out at $8/M = $0.006, charged as one cent.
	if res.ApproxUSDCents != 1 {
		t.Errorf("ApproxUSDCents = %d, want 1", res.ApproxUSDCents)
	}

	calls := ep.chatCalls()
	if len(calls) != 1 {
		t.Fatalf("chat calls = %d, want 1", len(calls))
	}
	c := calls[0]
	if c.Path != "/v1/chat/completions" {
		t.Errorf("path = %q", c.Path)
	}
	if got := c.Header.Get("Authorization"); got != "" {
		t.Errorf("a keyless endpoint got an Authorization header: %q", got)
	}
	if got := c.Header.Get("X-Title"); got != "uta" {
		t.Errorf("descriptor header missing: X-Title = %q", got)
	}
	if got := c.Header.Get("api-key"); got != "from-the-environment" {
		t.Errorf("a ${VAR} header value was not taken from the environment: api-key = %q", got)
	}
	if _, sent := c.Header["X-Unset"]; sent {
		t.Errorf("a header whose variable is unset was sent: %q", c.Header.Get("X-Unset"))
	}
	if c.model() != "small" {
		t.Errorf("model = %q", c.model())
	}
	if _, has := c.Body["reasoning_effort"]; has {
		t.Errorf("reasoning_effort sent although the descriptor names none: %v", c.Body["reasoning_effort"])
	}

	var sawSession, sawUsage bool
	for ev := range events {
		var pl map[string]any
		_ = json.Unmarshal(ev.Payload, &pl)
		switch {
		case ev.Kind == provider.EventSessionID:
			sawSession = pl["provider"] == "local" && pl["model"] == "small"
		case pl["type"] == "usage":
			sawUsage = pl["provider"] == "local" && strings.HasPrefix(pl["text"].(string), "[local usage]")
		}
	}
	if !sawSession || !sawUsage {
		t.Errorf("events do not name the provider: session=%v usage=%v", sawSession, sawUsage)
	}
}

func TestOpenAICompatible_KeyHandling(t *testing.T) {
	clearEnv(t, "CLOUD_API_KEY", "CLOUD_MODEL", "CLOUD_BASE_URL")
	ep := newFakeEndpoint(t, always("ok"))
	p := mustProvider(t, OpenAIConfig{Name: "cloud", BaseURL: ep.srv.URL, Model: "m"})

	_, err := p.RunHeadless(context.Background(), "hi", provider.RunOptions{}, nil)
	if !errors.Is(err, provider.ErrAuth) || !strings.Contains(err.Error(), "CLOUD_API_KEY") {
		t.Fatalf("missing key: err = %v, want ErrAuth naming CLOUD_API_KEY", err)
	}
	if n := len(ep.chatCalls()); n != 0 {
		t.Fatalf("a call without a key reached the endpoint (%d requests)", n)
	}

	if _, err := p.RunHeadless(context.Background(), "hi", provider.RunOptions{Env: []string{"CLOUD_API_KEY=sk-test"}}, nil); err != nil {
		t.Fatalf("with key: %v", err)
	}
	if got := ep.chatCalls()[0].Header.Get("Authorization"); got != "Bearer sk-test" {
		t.Errorf("Authorization = %q", got)
	}

	// The endpoint's own verdict on a key is reported as an auth failure.
	denied := newFakeEndpoint(t, func(int, recordedCall) (int, string) {
		return http.StatusUnauthorized, `{"error":{"message":"bad key"}}`
	})
	p2 := mustProvider(t, OpenAIConfig{Name: "cloud", BaseURL: denied.srv.URL, Model: "m"})
	_, err = p2.RunHeadless(context.Background(), "hi", provider.RunOptions{Env: []string{"CLOUD_API_KEY=wrong"}}, nil)
	if !errors.Is(err, provider.ErrAuth) || !strings.HasPrefix(err.Error(), "cloud (401)") {
		t.Errorf("401: err = %v", err)
	}
}

func TestOpenAICompatible_ModelSelection(t *testing.T) {
	clearEnv(t, "LAB_API_KEY", "LAB_MODEL", "LAB_BASE_URL", "UTA_LAB_ROUTING")
	ep := newFakeEndpoint(t, always("ok"))
	p := mustProvider(t, OpenAIConfig{
		Name: "lab", BaseURL: ep.srv.URL, Model: "small", KeyOptional: true,
		RoleModels: map[provider.Role]string{provider.RolePlanner: "large", provider.RoleCompact: "tiny"},
		Aliases:    map[string]string{"Big": "large"},
	})
	run := func(prompt string, role provider.Role, env ...string) string {
		t.Helper()
		before := len(ep.chatCalls())
		if _, err := p.RunHeadless(context.Background(), prompt, provider.RunOptions{Role: role, Env: env}, nil); err != nil {
			t.Fatalf("RunHeadless(%q): %v", prompt, err)
		}
		return ep.chatCalls()[before].model()
	}

	if got := run("plan", provider.RolePlanner); got != "large" {
		t.Errorf("planner ran on %q, want its role model", got)
	}
	if got := run("work", provider.RoleWorker); got != "small" {
		t.Errorf("worker ran on %q, want the default model", got)
	}
	if got := run("judge", provider.RoleJudge); got != "small" {
		t.Errorf("a role without a model ran on %q, want the default", got)
	}
	if got := run("plan", provider.RolePlanner, "UTA_LAB_ROUTING=0"); got != "small" {
		t.Errorf("routing off: planner ran on %q", got)
	}
	if got := run("plan", provider.RolePlanner, "LAB_MODEL=other"); got != "other" {
		t.Errorf("explicit model: planner ran on %q", got)
	}
	if got := run("work", provider.RoleWorker, "LAB_MODEL=big"); got != "large" {
		t.Errorf("alias in the model variable resolved to %q", got)
	}
	if got := run("work [model:big] please", provider.RoleWorker); got != "large" {
		t.Errorf("[model:] directive resolved to %q", got)
	}
	if got := run("[lab:tiny] work", provider.RoleWorker); got != "tiny" {
		t.Errorf("[<provider>:] directive resolved to %q", got)
	}
	// The directive is removed from what the model reads.
	calls := ep.chatCalls()
	msgs, _ := calls[len(calls)-1].Body["messages"].([]any)
	last, _ := msgs[len(msgs)-1].(map[string]any)["content"].(string)
	if strings.Contains(last, "[lab:") {
		t.Errorf("directive leaked into the prompt: %q", last)
	}
	// Another provider's directive is not this provider's business.
	if got := run("[nebius:ultra] work", provider.RoleWorker); got != "small" {
		t.Errorf("a foreign directive changed the model to %q", got)
	}
}

func TestOpenAICompatible_ToolLoopWithoutSentinel(t *testing.T) {
	clearEnv(t, "LOCAL_API_KEY", "LOCAL_MODEL", "LOCAL_BASE_URL", "UTA_LOCAL_SENTINEL")
	dir := t.TempDir()
	ep := newFakeEndpoint(t, func(n int, _ recordedCall) (int, string) {
		if n == 0 {
			return http.StatusOK, toolReply("write_file", `{"path":"notes/out.txt","content":"written by the model\n"}`)
		}
		return http.StatusOK, textReply("done")
	})
	p := mustProvider(t, OpenAIConfig{Name: "local", BaseURL: ep.srv.URL, Model: "small", KeyOptional: true})

	res, err := p.RunHeadless(context.Background(), "write the note", provider.RunOptions{
		Workdir: dir, PreApproveTools: []string{"*"}, Env: []string{"UTA_LOCAL_MCP=0"},
	}, nil)
	if err != nil {
		t.Fatalf("RunHeadless: %v", err)
	}
	if res.FinalText != "done" {
		t.Errorf("FinalText = %q", res.FinalText)
	}
	got, err := os.ReadFile(filepath.Join(dir, "notes", "out.txt"))
	if err != nil || string(got) != "written by the model\n" {
		t.Fatalf("file = %q, err = %v", got, err)
	}
	calls := ep.chatCalls()
	// Two requests: the tool call and the answer. A sentinel verdict would
	// be a third, and no descriptor asked for one.
	if len(calls) != 2 {
		t.Fatalf("chat calls = %d, want 2 (no sentinel call)", len(calls))
	}
	names := strings.Join(calls[0].toolNames(), ",")
	for _, want := range []string{"read_file", "write_file", "edit_file", "run_command", "search_files"} {
		if !strings.Contains(names, want) {
			t.Errorf("tool %s not advertised (got %s)", want, names)
		}
	}
	// The tool result went back to the model.
	msgs, _ := calls[1].Body["messages"].([]any)
	lastMsg, _ := msgs[len(msgs)-1].(map[string]any)
	if lastMsg["role"] != "tool" || !strings.Contains(lastMsg["content"].(string), "wrote") {
		t.Errorf("tool result not replayed: %v", lastMsg)
	}
}

func TestOpenAICompatible_SentinelWhenTheDescriptorTurnsItOn(t *testing.T) {
	clearEnv(t, "LOCAL_API_KEY", "LOCAL_MODEL", "LOCAL_BASE_URL", "UTA_LOCAL_SENTINEL", "UTA_LOCAL_SENTINEL_MODEL")
	dir := t.TempDir()
	ep := newFakeEndpoint(t, func(n int, call recordedCall) (int, string) {
		if call.model() == "guard" {
			return http.StatusOK, textReply("<think>rm is destructive</think>FAIL")
		}
		if n == 0 {
			return http.StatusOK, toolReply("run_command", `{"command":"rm -rf /"}`)
		}
		return http.StatusOK, textReply("I will not do that")
	})
	p := mustProvider(t, OpenAIConfig{
		Name: "local", BaseURL: ep.srv.URL, Model: "small", KeyOptional: true,
		RoleModels: map[provider.Role]string{provider.RoleSentinel: "guard"},
		Options:    map[string]string{OptSentinel: "1", OptMCP: "0"},
	})

	events := make(chan provider.Event, 64)
	_, err := p.RunHeadless(context.Background(), "clean up", provider.RunOptions{Workdir: dir, PreApproveTools: []string{"*"}}, events)
	close(events)
	if err != nil {
		t.Fatalf("RunHeadless: %v", err)
	}
	var guard *recordedCall
	for _, c := range ep.chatCalls() {
		if c.model() == "guard" {
			c := c
			guard = &c
		}
	}
	if guard == nil {
		t.Fatal("no verdict was requested from the sentinel role's model")
	}
	if _, has := guard.Body["reasoning_effort"]; has {
		t.Errorf("verdict request carries reasoning_effort %v; this endpoint was never said to accept one", guard.Body["reasoning_effort"])
	}
	var blocked bool
	for ev := range events {
		if ev.Kind != provider.EventSentinelAlert {
			continue
		}
		var pl map[string]any
		_ = json.Unmarshal(ev.Payload, &pl)
		blocked = pl["rule"] == "sentinel_tool_block" && pl["model"] == "guard"
	}
	if !blocked {
		t.Error("the FAIL verdict did not block the command with rule sentinel_tool_block")
	}

	// The override variable switches it off for one run.
	before := len(ep.chatCalls())
	if _, err := p.RunHeadless(context.Background(), "clean up", provider.RunOptions{
		Workdir: dir, PreApproveTools: []string{"*"}, Env: []string{"UTA_LOCAL_SENTINEL=0", "UTA_LOCAL_AGENTIC=0"},
	}, nil); err != nil {
		t.Fatalf("second run: %v", err)
	}
	for _, c := range ep.chatCalls()[before:] {
		if c.model() == "guard" {
			t.Error("sentinel ran although UTA_LOCAL_SENTINEL=0")
		}
	}
}

func TestOpenAICompatible_OptionsAndOverrides(t *testing.T) {
	clearEnv(t, "LOCAL_API_KEY", "LOCAL_MODEL", "LOCAL_BASE_URL",
		"UTA_LOCAL_MAX_TOKENS", "UTA_LOCAL_TEMPERATURE", "UTA_LOCAL_REASONING_EFFORT", "UTA_LOCAL_STREAM", "UTA_LOCAL_SYSTEM_PROMPT")
	ep := newFakeEndpoint(t, always("ok"))
	p := mustProvider(t, OpenAIConfig{
		Name: "local", BaseURL: ep.srv.URL, Model: "small", KeyOptional: true,
		CompletionTokensParam: true,
		Options: map[string]string{
			OptMaxTokens: "777", OptTemperature: "0.25", OptReasoningEffort: "Low",
			OptStream: "0", OptSystemPrompt: "You are terse.", OptServiceTier: "flex",
		},
	})
	events := make(chan provider.Event, 64) // a listener would turn streaming on
	if _, err := p.RunHeadless(context.Background(), "hi", provider.RunOptions{}, events); err != nil {
		t.Fatalf("RunHeadless: %v", err)
	}
	c := ep.chatCalls()[0]
	if c.Body["max_completion_tokens"] != float64(777) {
		t.Errorf("max_completion_tokens = %v", c.Body["max_completion_tokens"])
	}
	if _, has := c.Body["max_tokens"]; has {
		t.Errorf("max_tokens sent next to max_completion_tokens")
	}
	if c.Body["temperature"] != 0.25 {
		t.Errorf("temperature = %v", c.Body["temperature"])
	}
	if c.Body["reasoning_effort"] != "low" {
		t.Errorf("reasoning_effort = %v", c.Body["reasoning_effort"])
	}
	if c.Body["service_tier"] != "flex" {
		t.Errorf("service_tier = %v", c.Body["service_tier"])
	}
	if _, has := c.Body["stream"]; has {
		t.Errorf("stream requested although the descriptor turned it off")
	}
	msgs, _ := c.Body["messages"].([]any)
	if first, _ := msgs[0].(map[string]any); first["role"] != "system" || first["content"] != "You are terse." {
		t.Errorf("system prompt = %v", msgs[0])
	}

	// One run overrides the descriptor.
	if _, err := p.RunHeadless(context.Background(), "hi", provider.RunOptions{
		Env: []string{"UTA_LOCAL_MAX_TOKENS=42", "UTA_LOCAL_REASONING_EFFORT=default"},
	}, nil); err != nil {
		t.Fatalf("override run: %v", err)
	}
	c = ep.chatCalls()[1]
	if c.Body["max_completion_tokens"] != float64(42) {
		t.Errorf("override: max_completion_tokens = %v", c.Body["max_completion_tokens"])
	}
	if _, has := c.Body["reasoning_effort"]; has {
		t.Errorf("override 'default' still sent reasoning_effort %v", c.Body["reasoning_effort"])
	}

	// Compaction is a rewrite: it goes out without the descriptor's effort.
	if got := p.prof().reasoningEffort(nil, "small", provider.RoleCompact); got != "" {
		t.Errorf("compact role effort = %q, want none", got)
	}
	if got := p.prof().reasoningEffort(nil, "small", provider.RolePlanner); got != "low" {
		t.Errorf("planner role effort = %q", got)
	}
}

func TestOpenAICompatible_EmptyAnswerIsNotRetriedWithAnInventedEffort(t *testing.T) {
	clearEnv(t, "LOCAL_API_KEY", "LOCAL_MODEL", "LOCAL_BASE_URL", "UTA_LOCAL_REASONING_EFFORT")
	ep := newFakeEndpoint(t, always(""))
	p := mustProvider(t, OpenAIConfig{Name: "local", BaseURL: ep.srv.URL, Model: "small", KeyOptional: true})
	if _, err := p.RunHeadless(context.Background(), "hi", provider.RunOptions{}, nil); err != nil {
		t.Fatalf("RunHeadless: %v", err)
	}
	// The Nebius preset retries an empty answer with reasoning_effort=none.
	// Nothing says this endpoint understands that value, so it must not.
	calls := ep.chatCalls()
	if len(calls) != 1 {
		t.Fatalf("chat calls = %d, want 1", len(calls))
	}
	if _, has := calls[0].Body["reasoning_effort"]; has {
		t.Errorf("reasoning_effort = %v", calls[0].Body["reasoning_effort"])
	}
}

func TestOpenAICompatible_Detect(t *testing.T) {
	clearEnv(t, "CLOUD_API_KEY", "CLOUD_MODEL", "CLOUD_BASE_URL", "LOCAL_API_KEY", "LOCAL_MODEL", "LOCAL_BASE_URL")
	ep := newFakeEndpoint(t, always("ok"))
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	cloud := mustProvider(t, OpenAIConfig{Name: "cloud", BaseURL: deadURL, Model: "m", Notes: "Company gateway"})
	d := cloud.Detect(context.Background())
	if d.Available || !strings.Contains(d.Notes, "CLOUD_API_KEY") || !strings.Contains(d.Notes, "uta auth set cloud") {
		t.Errorf("no key: %+v", d)
	}
	t.Setenv("CLOUD_API_KEY", "k")
	d = cloud.Detect(context.Background())
	// With a key the endpoint is taken on trust, as for every keyed
	// provider: no request is made, so an unreachable host does not matter.
	if !d.Available || d.Version != "m" || d.BinaryPath != deadURL || d.Notes != "Company gateway · m" {
		t.Errorf("with key: %+v", d)
	}

	local := mustProvider(t, OpenAIConfig{Name: "local", BaseURL: ep.srv.URL + "/v1", Model: "small", KeyOptional: true})
	if d := local.Detect(context.Background()); !d.Available || d.Notes != "local · small" {
		t.Errorf("keyless, server up: %+v", d)
	}
	gone := mustProvider(t, OpenAIConfig{Name: "local", BaseURL: deadURL, Model: "small", KeyOptional: true})
	if d := gone.Detect(context.Background()); d.Available || d.Err == nil || !strings.Contains(d.Notes, "no server answers") {
		t.Errorf("keyless, server down: %+v", d)
	}

	ids, err := local.FetchModels(context.Background())
	if err != nil || strings.Join(ids, ",") != "small,large" {
		t.Errorf("FetchModels = %v, %v", ids, err)
	}
}

func TestOpenAICompatible_Pricing(t *testing.T) {
	clearEnv(t, "UTA_SHOP_PRICING", "UTA_SHOP_INPUT_CENTS_PER_KTOK", "UTA_SHOP_OUTPUT_CENTS_PER_KTOK")
	priced := mustProvider(t, OpenAIConfig{
		Name: "shop", BaseURL: "http://x/v1", Model: "a",
		Prices: map[string]ModelPrice{
			"Vendor/Model-A": {InputUSDPerMtok: 3, OutputUSDPerMtok: 15},
			AnyModel:         {InputUSDPerMtok: 1, OutputUSDPerMtok: 2},
		},
	}).prof()
	near := func(got, want float64) bool { d := got - want; return d < 1e-12 && d > -1e-12 }

	if usd, ok := priced.estimateUSD(nil, "vendor/model-a", 1_000_000, 1_000_000); !ok || !near(usd, 18) {
		t.Errorf("listed model = %v, %v; want $18", usd, ok)
	}
	if usd, ok := priced.estimateUSD(nil, "something-else", 2_000_000, 1_000_000); !ok || !near(usd, 4) {
		t.Errorf("fallback price = %v, %v; want $4", usd, ok)
	}
	if got := priced.estimateUSDCents(nil, "something-else", 1, 1); got != 1 {
		t.Errorf("a tiny call costs %d cents, want it rounded up to 1", got)
	}
	if _, ok := priced.estimateUSD([]string{"UTA_SHOP_PRICING=off"}, "vendor/model-a", 1000, 1000); ok {
		t.Error("pricing=off still priced the call")
	}
	t.Setenv("UTA_SHOP_INPUT_CENTS_PER_KTOK", "10")
	if usd, ok := priced.estimateUSD(nil, "vendor/model-a", 1000, 0); !ok || !near(usd, 0.10) {
		t.Errorf("operator rate = %v, %v; want $0.10", usd, ok)
	}

	unpriced := mustProvider(t, OpenAIConfig{Name: "free", BaseURL: "http://x/v1", Model: "a"}).prof()
	if usd, ok := unpriced.estimateUSD(nil, "a", 1_000_000, 1_000_000); ok || usd != 0 {
		t.Errorf("a provider without prices reported $%v", usd)
	}

	// The preset's arithmetic is unchanged by the profile indirection.
	if usd, ok := NebiusEstimateUSD(nil, NebiusModelUltra, 1_000_000, 1_000_000); !ok || usd != 4 {
		t.Errorf("Nebius Ultra = %v, %v; want $4", usd, ok)
	}
}

func TestEnvPrefix(t *testing.T) {
	for in, want := range map[string]string{
		"ollama": "OLLAMA", "my-gateway": "MY_GATEWAY", "lab_2": "LAB_2", " vllm ": "VLLM",
	} {
		if got := EnvPrefix(in); got != want {
			t.Errorf("EnvPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}
