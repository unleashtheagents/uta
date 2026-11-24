package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/provider/declarative"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

// runProvidersCmd runs `uta providers <args>` and returns its combined
// output and error.
func runProvidersCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newProvidersCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

// modelEndpoint is a server that only answers GET /v1/models.
func modelEndpoint(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"small"},{"id":"large"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestProvidersAdd_PresetWritesALoadableDescriptor(t *testing.T) {
	home := setupExportEnv(t)
	t.Setenv("OLLAMA_API_KEY", "")
	out, err := runProvidersCmd(t, "add", "ollama", "--model", "qwen2.5-coder:32b", "--planner-model", "deepseek-r1:70b")
	if err != nil {
		t.Fatalf("providers add: %v\n%s", err, out)
	}
	path := filepath.Join(home, "providers", "ollama.yaml")
	if !strings.Contains(out, "wrote "+path) || !strings.Contains(out, "none needed") || !strings.Contains(out, "OLLAMA_MODEL=<model>") {
		t.Errorf("output:\n%s", out)
	}
	d, err := config.LoadProviderDescriptor(path)
	if err != nil {
		t.Fatalf("the written descriptor does not load: %v", err)
	}
	if !d.IsOpenAI() || d.API.BaseURL != "http://localhost:11434/v1" || !d.API.KeyOptional {
		t.Errorf("api = %+v", d.API)
	}
	if d.Model != "qwen2.5-coder:32b" {
		t.Errorf("model = %q (a ':' in a model id must survive YAML)", d.Model)
	}
	for _, role := range []string{"planner", "synthesis", "judge"} {
		if d.Roles[role] != "deepseek-r1:70b" {
			t.Errorf("roles.%s = %q", role, d.Roles[role])
		}
	}
	if _, err := declarative.Build(d); err != nil {
		t.Errorf("the written descriptor does not build: %v", err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "sk-") || !strings.Contains(string(raw), "# pricing:") {
		t.Errorf("descriptor text:\n%s", raw)
	}
}

func TestProvidersAdd_OpenAIPresetUsesCompletionTokens(t *testing.T) {
	home := setupExportEnv(t)
	t.Setenv("OPENAI_API_KEY", "")
	out, err := runProvidersCmd(t, "add", "openai", "--model", "some-model")
	if err != nil {
		t.Fatalf("providers add: %v\n%s", err, out)
	}
	if !strings.Contains(out, "OPENAI_API_KEY is not set") || !strings.Contains(out, "uta auth set openai") || !strings.Contains(out, "not ready yet") {
		t.Errorf("a keyed endpoint without its key should say how to store it:\n%s", out)
	}
	d, err := config.LoadProviderDescriptor(filepath.Join(home, "providers", "openai.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Options.MaxTokensParam != "max_completion_tokens" || d.API.KeyOptional {
		t.Errorf("descriptor = %+v / %+v", d.API, d.Options)
	}
}

func TestProvidersAdd_CustomEndpointEndToEnd(t *testing.T) {
	home := setupExportEnv(t)
	t.Setenv("LAB_API_KEY", "")
	t.Setenv("UTA_DISABLED_PROVIDERS", "agy,claude,gemini") // no CLI probing in this test
	srv := modelEndpoint(t)

	// Without --model the command says what the endpoint offers.
	out, err := runProvidersCmd(t, "add", "lab", "--base-url", srv.URL+"/v1", "--no-key")
	if err == nil || !strings.Contains(err.Error(), "--model is required") || !strings.Contains(err.Error(), "large") || !strings.Contains(err.Error(), "small") {
		t.Fatalf("missing --model: err = %v\n%s", err, out)
	}
	if _, serr := os.Stat(filepath.Join(home, "providers", "lab.yaml")); serr == nil {
		t.Fatal("a failed add left a descriptor behind")
	}

	out, err = runProvidersCmd(t, "add", "lab", "--base-url", srv.URL+"/v1", "--model", "small", "--no-key")
	if err != nil {
		t.Fatalf("providers add: %v\n%s", err, out)
	}
	if !strings.Contains(out, `ready: uta run -g "<goal>" --worker lab`) {
		t.Errorf("a reachable keyless endpoint should be ready:\n%s", out)
	}

	// The next invocation knows the provider.
	out, err = runProvidersCmd(t, "--json")
	if err != nil {
		t.Fatalf("providers --json: %v\n%s", err, out)
	}
	var rows []struct {
		Name      string `json:"name"`
		Available bool   `json:"available"`
		Version   string `json:"version"`
		Binary    string `json:"binary_path"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("providers --json output: %v\n%s", err, out)
	}
	found := false
	for _, r := range rows {
		if r.Name == "lab" {
			found = r.Available && r.Version == "small" && r.Binary == srv.URL+"/v1"
		}
	}
	if !found {
		t.Errorf("lab is not listed as available: %s", out)
	}

	out, err = runProvidersCmd(t, "models", "lab")
	if err != nil || !strings.Contains(out, "large\nsmall\n") || !strings.Contains(out, "LAB_MODEL=<model>") {
		t.Errorf("providers models: %v\n%s", err, out)
	}
	if _, err := runProvidersCmd(t, "models", "nope"); err == nil {
		t.Error("models for an unknown provider should fail")
	}

	// Adding it again needs --force; a built-in's name is never available.
	if _, err := runProvidersCmd(t, "add", "lab", "--base-url", srv.URL+"/v1", "--model", "large", "--no-key"); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("second add: err = %v", err)
	}
	if _, err := runProvidersCmd(t, "add", "lab", "--base-url", srv.URL+"/v1", "--model", "large", "--no-key", "--force"); err != nil {
		t.Errorf("add --force: %v", err)
	}
	if _, err := runProvidersCmd(t, "add", "nebius", "--base-url", srv.URL+"/v1", "--model", "m"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("taking a built-in's name: err = %v", err)
	}

	out, err = runProvidersCmd(t, "remove", "lab")
	if err != nil || !strings.Contains(out, "removed ") {
		t.Fatalf("providers remove: %v\n%s", err, out)
	}
	if out, _ := runProvidersCmd(t, "--json"); strings.Contains(out, `"lab"`) {
		t.Errorf("lab is still listed after remove: %s", out)
	}
	if _, err := runProvidersCmd(t, "remove", "lab"); err == nil {
		t.Error("removing a provider twice should fail")
	}
}

func TestProvidersAdd_NameWithoutPresetNeedsAnAddress(t *testing.T) {
	setupExportEnv(t)
	_, err := runProvidersCmd(t, "add", "mystery", "--model", "m")
	if err == nil || !strings.Contains(err.Error(), "--base-url") || !strings.Contains(err.Error(), "ollama") {
		t.Errorf("err = %v, want a hint at --base-url and the presets", err)
	}
	if _, err := runProvidersCmd(t, "add", "mine", "--preset", "nonsense", "--model", "m"); err == nil || !strings.Contains(err.Error(), "unknown preset") {
		t.Errorf("unknown preset: err = %v", err)
	}
	// A preset can be the address for a provider of another name.
	if out, err := runProvidersCmd(t, "add", "local-big", "--preset", "vllm", "--model", "m"); err != nil || !strings.Contains(out, "http://localhost:8000/v1") {
		t.Errorf("--preset: %v\n%s", err, out)
	}
}

func TestEndpointPresets_AreValidDescriptors(t *testing.T) {
	for _, p := range endpointPresets {
		d := &config.ProviderDescriptor{Name: p.Name, Kind: config.ProviderKindOpenAI, Model: "m", Notes: p.Notes}
		d.API.BaseURL, d.API.KeyOptional = p.BaseURL, p.KeyOptional
		if p.CompletionTokensParam {
			d.Options.MaxTokensParam = "max_completion_tokens"
		}
		if err := d.Validate(); err != nil {
			t.Errorf("preset %s: %v", p.Name, err)
		}
		// What the command writes must read back as what was asked for.
		path := filepath.Join(t.TempDir(), p.Name+".yaml")
		if err := os.WriteFile(path, []byte(renderOpenAIDescriptor(d)), 0o644); err != nil {
			t.Fatal(err)
		}
		back, err := config.LoadProviderDescriptor(path)
		if err != nil {
			t.Errorf("preset %s does not load back: %v", p.Name, err)
			continue
		}
		if back.API.BaseURL != p.BaseURL || back.API.KeyOptional != p.KeyOptional || back.Notes != p.Notes ||
			back.Options.MaxTokensParam != d.Options.MaxTokensParam {
			t.Errorf("preset %s read back as %+v", p.Name, back)
		}
	}
}

func TestAuth_ResolvesTheKeyVariableOfADescribedProvider(t *testing.T) {
	setupExportEnv(t)
	if _, err := credentialVarFor("lab"); err == nil {
		t.Fatal("an unknown provider resolved before it was added")
	}
	if out, err := runProvidersCmd(t, "add", "lab", "--base-url", "http://127.0.0.1:1/v1", "--model", "m"); err != nil {
		t.Fatalf("add lab: %v\n%s", err, out)
	}
	if out, err := runProvidersCmd(t, "add", "hub", "--base-url", "http://127.0.0.1:1/v1", "--model", "m", "--key-env", "HUB_TOKEN"); err != nil {
		t.Fatalf("add hub: %v\n%s", err, out)
	}
	if v, err := credentialVarFor("lab"); err != nil || v != "LAB_API_KEY" {
		t.Errorf("lab -> %q, %v", v, err)
	}
	if v, err := credentialVarFor("Hub"); err != nil || v != "HUB_TOKEN" {
		t.Errorf("hub -> %q, %v", v, err)
	}
	names := strings.Join(knownCredentialNames(), ",")
	if !strings.Contains(names, "hub") || !strings.Contains(names, "lab") || !strings.Contains(names, "nebius") {
		t.Errorf("known names = %s", names)
	}
}

func TestShell_SetModelForADescribedProvider(t *testing.T) {
	home := setupExportEnv(t)
	t.Setenv("UTA_DISABLED_PROVIDERS", "agy,claude,gemini")
	desc := "name: lab\nkind: openai\napi:\n  base_url: http://127.0.0.1:1/v1\nmodel: small\naliases:\n  big: vendor/large-model\n"
	if err := os.MkdirAll(filepath.Join(home, "providers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "providers", "lab.yaml"), []byte(desc), 0o644); err != nil {
		t.Fatal(err)
	}
	app, err := newApp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	s := &utaShell{app: app, worker: "lab", models: map[string]string{}}
	if err := s.SetModel("big"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if got := s.Model(); got != "LAB_MODEL=vendor/large-model" {
		t.Errorf("Model() = %q, want the provider's own variable and the alias expanded", got)
	}
	// The built-in preset goes through the same interface.
	s.worker = "nebius"
	if err := s.SetModel("ultra"); err != nil {
		t.Fatalf("SetModel(nebius): %v", err)
	}
	if got := s.Model(); !strings.HasPrefix(got, "NEBIUS_MODEL=nvidia/") {
		t.Errorf("nebius Model() = %q", got)
	}
}

func TestEndpointFooterLines(t *testing.T) {
	usage := func(prov, model string, in, out int64, usd float64) store.EventRow {
		pl, _ := json.Marshal(map[string]any{"type": "usage", "provider": prov, "model": model,
			"tokens_in": in, "tokens_out": out, "usd": usd})
		return store.EventRow{Kind: "subtask_stdout", Payload: pl}
	}
	events := []store.EventRow{
		usage("ollama", "llama3.3", 12_000, 800, 0),
		usage("ollama", "llama3.3", 9_000, 400, 0),
		usage("gateway", "big", 1_500_000, 20_000, 3.06),
		usage("gateway", "small", 4_000, 100, 0.0012),
		usage("nebius", "nvidia/nemotron-3-super-120b-a12b", 100, 100, 0.0001),
		usage("", "nvidia/nemotron-3-super-120b-a12b", 100, 100, 0.0001), // recorded before the field existed
		{Kind: "subtask_stdout", Payload: json.RawMessage(`{"type":"retry","model":"llama3.3"}`)},
		{Kind: "subtask_tool_call", Payload: json.RawMessage(`{"tool_name":"read_file"}`)},
	}
	lines := endpointFooterLines(events)
	want := []string{
		"[uta] gateway: big 1 call 1.5M in / 20.0k out $3.0600 · small 1 call 4000 in / 100 out $0.0012 · total $3.0612",
		"[uta] ollama: llama3.3 2 calls 21.0k in / 1200 out",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("footer lines:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}

	// The Nebius report counts its own calls only.
	rep := buildNebiusCostReport(store.Session{}, events)
	if rep.Calls != 2 {
		t.Errorf("Nebius report counted %d calls, want the 2 that are Nebius's", rep.Calls)
	}
	if got := endpointFooterLines(events[4:]); len(got) != 0 {
		t.Errorf("a Nebius-only run printed endpoint lines: %v", got)
	}
}

func TestRenderer_TextToolCallsNote(t *testing.T) {
	r, buf := newTestRenderer(t)
	emit := func(payload string) {
		r.handle(trajectory.Event{Kind: trajectory.SubtaskStdout, Ts: time.Now(), Payload: json.RawMessage(payload)})
	}
	emit(`{"type":"text_tool_calls","model":"llama3.3","count":2}`)
	emit(`{"type":"usage","model":"llama3.3","tokens_in":10}`)
	out := buf.String()
	if !strings.Contains(out, "the model wrote 2 tool call(s) as text; running them") {
		t.Errorf("renderer output lacks the note:\n%s", out)
	}
	if strings.Contains(out, "usage") {
		t.Errorf("an ordinary stdout event should stay a progress dot:\n%s", out)
	}
}
