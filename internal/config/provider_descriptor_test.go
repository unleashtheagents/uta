package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProviderDescriptor_Validate(t *testing.T) {
	base := func() ProviderDescriptor {
		return ProviderDescriptor{
			Name:   "myprov",
			Binary: "/usr/bin/myprov",
			Invocation: ProviderDescriptorInvocation{
				Argv: []string{"--prompt", "{{prompt}}"},
			},
		}
	}

	cases := []struct {
		name      string
		mutate    func(*ProviderDescriptor)
		wantErr   bool
		errSubstr string
	}{
		{
			name:    "ok minimal",
			mutate:  func(d *ProviderDescriptor) {},
			wantErr: false,
		},
		{
			name:      "missing name",
			mutate:    func(d *ProviderDescriptor) { d.Name = "" },
			wantErr:   true,
			errSubstr: "name",
		},
		{
			name:      "whitespace name",
			mutate:    func(d *ProviderDescriptor) { d.Name = "   " },
			wantErr:   true,
			errSubstr: "name",
		},
		{
			name:      "missing binary",
			mutate:    func(d *ProviderDescriptor) { d.Binary = "" },
			wantErr:   true,
			errSubstr: "binary",
		},
		{
			name:      "whitespace binary",
			mutate:    func(d *ProviderDescriptor) { d.Binary = "\t " },
			wantErr:   true,
			errSubstr: "binary",
		},
		{
			name:      "missing argv",
			mutate:    func(d *ProviderDescriptor) { d.Invocation.Argv = nil },
			wantErr:   true,
			errSubstr: "argv",
		},
		{
			name:      "empty argv slice",
			mutate:    func(d *ProviderDescriptor) { d.Invocation.Argv = []string{} },
			wantErr:   true,
			errSubstr: "argv",
		},
		{
			name:    "output.format empty is allowed",
			mutate:  func(d *ProviderDescriptor) { d.Output.Format = "" },
			wantErr: false,
		},
		{
			name:    "output.format stream-json allowed",
			mutate:  func(d *ProviderDescriptor) { d.Output.Format = "stream-json" },
			wantErr: false,
		},
		{
			name:    "output.format text allowed",
			mutate:  func(d *ProviderDescriptor) { d.Output.Format = "text" },
			wantErr: false,
		},
		{
			name:      "output.format unknown rejected",
			mutate:    func(d *ProviderDescriptor) { d.Output.Format = "yaml" },
			wantErr:   true,
			errSubstr: "output.format",
		},
		{
			name:      "output.format json (not aliased to stream-json) rejected",
			mutate:    func(d *ProviderDescriptor) { d.Output.Format = "json" },
			wantErr:   true,
			errSubstr: "output.format",
		},
		{
			name:    "version_regex empty is allowed (default applied later)",
			mutate:  func(d *ProviderDescriptor) { d.Detect.VersionRegex = "" },
			wantErr: false,
		},
		{
			name:    "version_regex valid",
			mutate:  func(d *ProviderDescriptor) { d.Detect.VersionRegex = `v(\d+\.\d+)` },
			wantErr: false,
		},
		{
			name:      "version_regex invalid",
			mutate:    func(d *ProviderDescriptor) { d.Detect.VersionRegex = `v(\d+` },
			wantErr:   true,
			errSubstr: "version_regex",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := base()
			tc.mutate(&d)
			err := d.Validate()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got nil")
				}
				if tc.errSubstr != "" && !strings.Contains(err.Error(), tc.errSubstr) {
					t.Errorf("error %q does not mention %q", err.Error(), tc.errSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestProviderDescriptor_applyDefaults(t *testing.T) {
	t.Run("fills empty fields", func(t *testing.T) {
		d := &ProviderDescriptor{
			Name:   "x",
			Binary: "x",
			Invocation: ProviderDescriptorInvocation{
				Argv: []string{"{{prompt}}"},
			},
		}
		d.applyDefaults()

		if got, want := d.Detect.Args, []string{"--version"}; !equalSlices(got, want) {
			t.Errorf("Detect.Args: got %v, want %v", got, want)
		}
		if d.Detect.VersionRegex != `(\d+\.\d+(?:\.\d+)?)` {
			t.Errorf("Detect.VersionRegex: got %q", d.Detect.VersionRegex)
		}
		if d.Output.Format != "text" {
			t.Errorf("Output.Format: got %q, want %q", d.Output.Format, "text")
		}
		if d.Output.TextField != "text" {
			t.Errorf("Output.TextField: got %q, want %q", d.Output.TextField, "text")
		}
	})

	t.Run("preserves user-supplied values", func(t *testing.T) {
		d := &ProviderDescriptor{
			Detect: ProviderDescriptorDetect{
				Args:         []string{"version"},
				VersionRegex: `release-(\d+)`,
			},
			Output: ProviderDescriptorOutput{
				Format:    "stream-json",
				TextField: "content",
			},
		}
		d.applyDefaults()

		if got, want := d.Detect.Args, []string{"version"}; !equalSlices(got, want) {
			t.Errorf("Detect.Args overwritten: got %v, want %v", got, want)
		}
		if d.Detect.VersionRegex != `release-(\d+)` {
			t.Errorf("Detect.VersionRegex overwritten: got %q", d.Detect.VersionRegex)
		}
		if d.Output.Format != "stream-json" {
			t.Errorf("Output.Format overwritten: got %q", d.Output.Format)
		}
		if d.Output.TextField != "content" {
			t.Errorf("Output.TextField overwritten: got %q", d.Output.TextField)
		}
	})

	t.Run("empty Detect.Args slice gets default", func(t *testing.T) {
		// Both nil and len==0 should be replaced by the default.
		d := &ProviderDescriptor{
			Detect: ProviderDescriptorDetect{Args: []string{}},
		}
		d.applyDefaults()
		if got, want := d.Detect.Args, []string{"--version"}; !equalSlices(got, want) {
			t.Errorf("Detect.Args: got %v, want %v", got, want)
		}
	})
}

func TestLoadProviderDescriptor_AppliesDefaultsAfterValidate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.yaml")
	yaml := `name: cool
binary: /usr/bin/cool
invocation:
  argv: ["--prompt", "{{prompt}}"]
`
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	d, err := LoadProviderDescriptor(path)
	if err != nil {
		t.Fatalf("LoadProviderDescriptor: %v", err)
	}
	if d.Source != path {
		t.Errorf("Source: got %q, want %q", d.Source, path)
	}
	if d.Output.Format != "text" {
		t.Errorf("Output.Format default not applied: got %q", d.Output.Format)
	}
	if d.Output.TextField != "text" {
		t.Errorf("Output.TextField default not applied: got %q", d.Output.TextField)
	}
	if d.Detect.VersionRegex == "" {
		t.Errorf("Detect.VersionRegex default not applied")
	}
	if len(d.Detect.Args) == 0 {
		t.Errorf("Detect.Args default not applied")
	}
}

func TestLoadProviderDescriptor_RejectsBadOutputFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.yaml")
	yaml := `name: cool
binary: /usr/bin/cool
invocation:
  argv: ["{{prompt}}"]
output:
  format: ndjson
`
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, err := LoadProviderDescriptor(path)
	if err == nil {
		t.Fatalf("want error for invalid output.format, got nil")
	}
	if !strings.Contains(err.Error(), "output.format") {
		t.Errorf("error should mention output.format: %v", err)
	}
}

func TestLoadProviderDescriptor_RejectsUnknownYAMLFields(t *testing.T) {
	// KnownFields(true) is set on the decoder — typos in field names must fail.
	dir := t.TempDir()
	path := filepath.Join(dir, "p.yaml")
	yaml := `name: cool
binary: /usr/bin/cool
bogus_field: oops
invocation:
  argv: ["{{prompt}}"]
`
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, err := LoadProviderDescriptor(path)
	if err == nil {
		t.Fatalf("want parse error for unknown field, got nil")
	}
}

func TestLoadProviderDescriptor_FileMissing(t *testing.T) {
	_, err := LoadProviderDescriptor(filepath.Join(t.TempDir(), "nope.yaml"))
	if err == nil {
		t.Fatalf("want error for missing file, got nil")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("want os.ErrNotExist, got %v", err)
	}
}

func TestLoadProvidersDir_MissingDirIsNotAnError(t *testing.T) {
	out, errs := LoadProvidersDir(filepath.Join(t.TempDir(), "absent"))
	if len(out) != 0 || len(errs) != 0 {
		t.Errorf("missing dir: got out=%v errs=%v, want empty/empty", out, errs)
	}
}

func TestLoadProvidersDir_SkipsNonYAMLAndCollectsErrors(t *testing.T) {
	dir := t.TempDir()
	// Valid descriptor.
	good := `name: good
binary: /usr/bin/good
invocation:
  argv: ["{{prompt}}"]
`
	if err := os.WriteFile(filepath.Join(dir, "good.yaml"), []byte(good), 0o644); err != nil {
		t.Fatalf("write good: %v", err)
	}
	// Valid .yml extension also accepted.
	if err := os.WriteFile(filepath.Join(dir, "alt.yml"), []byte(good), 0o644); err != nil {
		t.Fatalf("write alt: %v", err)
	}
	// Wrong extension — ignored.
	if err := os.WriteFile(filepath.Join(dir, "ignore.txt"), []byte("not yaml"), 0o644); err != nil {
		t.Fatalf("write ignored: %v", err)
	}
	// Subdirectory — ignored (only loose files are scanned).
	if err := os.MkdirAll(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Malformed descriptor — error collected, others still loaded.
	bad := "name: bad\nbinary: /usr/bin/bad\n: not yaml\n"
	if err := os.WriteFile(filepath.Join(dir, "bad.yaml"), []byte(bad), 0o644); err != nil {
		t.Fatalf("write bad: %v", err)
	}

	out, errs := LoadProvidersDir(dir)
	if len(out) != 2 {
		t.Errorf("loaded descriptors: got %d, want 2", len(out))
	}
	if len(errs) != 1 {
		t.Errorf("collected errors: got %d, want 1 (%v)", len(errs), errs)
	}
	names := map[string]bool{}
	for _, d := range out {
		names[d.Name] = true
	}
	if !names["good"] {
		t.Errorf("expected 'good' descriptor in output, got %v", names)
	}
}

func equalSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// writeDescriptor writes YAML to a temp file and loads it.
func writeDescriptor(t *testing.T, yaml string) (*ProviderDescriptor, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "p.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	return LoadProviderDescriptor(path)
}

func TestLoadProviderDescriptor_OpenAIKind(t *testing.T) {
	d, err := writeDescriptor(t, `name: lab
kind: OpenAI
notes: lab cluster
api:
  base_url: https://llm.lab.example/v1
  key_env: LAB_TOKEN
  headers:
    X-Team: research
model: qwen-coder
roles:
  planner: deepthink
  compact: tiny
aliases:
  big: deepthink
pricing:
  deepthink: {input_usd_per_mtok: 2.5, output_usd_per_mtok: 10}
  "*": {input_usd_per_mtok: 0.2, output_usd_per_mtok: 0.6}
options:
  stream: false
  max_tokens: 4096
  max_tokens_param: max_completion_tokens
  temperature: 0
  max_tool_rounds: 20
  reasoning_effort: medium
  sentinel: true
`)
	if err != nil {
		t.Fatalf("LoadProviderDescriptor: %v", err)
	}
	if !d.IsOpenAI() || d.Kind != ProviderKindOpenAI {
		t.Errorf("kind = %q, want it normalized to %q", d.Kind, ProviderKindOpenAI)
	}
	if d.API.BaseURL != "https://llm.lab.example/v1" || d.API.KeyEnv != "LAB_TOKEN" || d.API.Headers["X-Team"] != "research" {
		t.Errorf("api = %+v", d.API)
	}
	if d.Model != "qwen-coder" || d.Roles["planner"] != "deepthink" || d.Aliases["big"] != "deepthink" {
		t.Errorf("models = %q / %v / %v", d.Model, d.Roles, d.Aliases)
	}
	if p := d.Pricing["*"]; p.InputUSDPerMtok != 0.2 || p.OutputUSDPerMtok != 0.6 {
		t.Errorf("fallback price = %+v", p)
	}
	o := d.Options
	if o.Stream == nil || *o.Stream || o.MaxTokens == nil || *o.MaxTokens != 4096 || o.Sentinel == nil || !*o.Sentinel {
		t.Errorf("options = %+v", o)
	}
	// An explicit zero is a value, not "unset".
	if o.Temperature == nil || *o.Temperature != 0 {
		t.Errorf("temperature: 0 was lost: %v", o.Temperature)
	}
	// The CLI-wrapper defaults do not belong on an endpoint.
	if len(d.Detect.Args) != 0 || d.Output.Format != "" {
		t.Errorf("CLI defaults applied to an endpoint: detect=%v output=%q", d.Detect.Args, d.Output.Format)
	}
}

func TestLoadProviderDescriptor_OpenAIKindErrors(t *testing.T) {
	const ok = "name: lab\nkind: openai\napi:\n  base_url: http://localhost:8000/v1\nmodel: m\n"
	if _, err := writeDescriptor(t, ok); err != nil {
		t.Fatalf("minimal descriptor rejected: %v", err)
	}
	cases := []struct {
		name, yaml, want string
	}{
		{"unknown kind", "name: lab\nkind: grpc\n", "kind must be"},
		{"missing base url", "name: lab\nkind: openai\nmodel: m\n", "api.base_url is required"},
		{"base url without scheme", "name: lab\nkind: openai\napi:\n  base_url: localhost:8000/v1\nmodel: m\n", "http:// or https://"},
		{"missing model", "name: lab\nkind: openai\napi:\n  base_url: http://x/v1\n", "model is required"},
		{"upper-case name", "name: Lab\nkind: openai\napi:\n  base_url: http://x/v1\nmodel: m\n", "lower-case"},
		{"unknown role", ok + "roles:\n  reviewer: m2\n", `unknown role "reviewer"`},
		{"empty role model", ok + "roles:\n  planner: \"\"\n", "roles.planner names no model"},
		{"negative price", ok + "pricing:\n  m: {input_usd_per_mtok: -1}\n", "cannot be negative"},
		{"bad token param", ok + "options:\n  max_tokens_param: tokens\n", "max_tokens_param"},
		{"zero tool rounds", ok + "options:\n  max_tool_rounds: 0\n", "at least 1"},
		{"negative max tokens", ok + "options:\n  max_tokens: -5\n", "options.max_tokens cannot be negative"},
		{"unknown option", ok + "options:\n  top_p: 0.9\n", "top_p"},
		{"cli fields on an endpoint", ok + "binary: /usr/bin/x\n", "kind: cli"},
		{"endpoint fields without kind", "name: lab\napi:\n  base_url: http://x/v1\nmodel: m\n", "add 'kind: openai'"},
		{"endpoint fields on a cli", "name: lab\nbinary: x\ninvocation:\n  argv: [\"{{prompt}}\"]\nmodel: m\n", "only valid with 'kind: openai'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := writeDescriptor(t, tc.yaml)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestLoadProviderDescriptor_KeyInsteadOfVariableNameIsNotEchoed(t *testing.T) {
	// Assembled at runtime: a key-shaped literal in the source would trip
	// GitHub push protection (see internal/redact/redact_test.go).
	secret := "sk-" + "proj-" + strings.Repeat("abcdefghij", 4)
	_, err := writeDescriptor(t, "name: lab\nkind: openai\napi:\n  base_url: http://x/v1\n  key_env: "+secret+"\nmodel: m\n")
	if err == nil || !strings.Contains(err.Error(), "name of an environment variable") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("the pasted key is repeated in the error: %v", err)
	}
}

func TestLoadProviderDescriptor_ModelFromWorkerRole(t *testing.T) {
	d, err := writeDescriptor(t, "name: lab\nkind: openai\napi:\n  base_url: http://x/v1\nroles:\n  worker: w\n  planner: p\n")
	if err != nil {
		t.Fatalf("a descriptor with only role models was rejected: %v", err)
	}
	if d.Model != "" || d.Roles["worker"] != "w" {
		t.Errorf("descriptor = %+v", d)
	}
}

func TestLoadProviderDescriptor_ACPKind(t *testing.T) {
	d, err := writeDescriptor(t, `name: gemini-acp
kind: ACP
notes: Gemini over ACP
binary: gemini
args: ["--experimental-acp"]
mode: dev
env:
  GEMINI_MODEL: gemini-2.5-pro
`)
	if err != nil {
		t.Fatalf("LoadProviderDescriptor(acp): %v", err)
	}
	if !d.IsACP() || d.Kind != ProviderKindACP {
		t.Fatalf("Kind = %q, IsACP=%v", d.Kind, d.IsACP())
	}
	if got := d.ACPArgs(); !equalSlices(got, []string{"--experimental-acp"}) {
		t.Errorf("ACPArgs = %v", got)
	}
	if got := d.ACPEnv(); got["GEMINI_MODEL"] != "gemini-2.5-pro" {
		t.Errorf("ACPEnv = %v", got)
	}
	if d.Detect.VersionRegex == "" {
		t.Errorf("Detect.VersionRegex default should be populated for ACP")
	}

	// Missing binary is rejected for kind: acp.
	if _, err := writeDescriptor(t, "name: broken-acp\nkind: acp\nargs: [\"acp\"]\n"); err == nil || !strings.Contains(err.Error(), "binary is required") {
		t.Errorf("expected missing binary error, got %v", err)
	}
	// OpenAI fields on kind: acp are rejected.
	if _, err := writeDescriptor(t, "name: mixed\nkind: acp\nbinary: x\nmodel: gpt-4\n"); err == nil || !strings.Contains(err.Error(), "kind: openai") {
		t.Errorf("expected openai-only field error, got %v", err)
	}
}

func TestLoadProviderDescriptor_ZDRPromptCacheAndCachePricing(t *testing.T) {
	d, err := writeDescriptor(t, `name: openrouter
kind: openai
api:
  base_url: https://openrouter.ai/api/v1
model: anthropic/claude-sonnet-4.5
pricing:
  anthropic/claude-sonnet-4.5:
    input_usd_per_mtok: 3.0
    output_usd_per_mtok: 15.0
    cache_read_usd_per_mtok: 0.30
    cache_write_usd_per_mtok: 3.75
options:
  zdr: true
  prompt_cache: true
`)
	if err != nil {
		t.Fatalf("LoadProviderDescriptor: %v", err)
	}
	if d.Options.ZDR == nil || !*d.Options.ZDR {
		t.Errorf("expected options.zdr=true, got %v", d.Options.ZDR)
	}
	if d.Options.PromptCache == nil || !*d.Options.PromptCache {
		t.Errorf("expected options.prompt_cache=true, got %v", d.Options.PromptCache)
	}
	p := d.Pricing["anthropic/claude-sonnet-4.5"]
	if p.CacheReadUSDPerMtok != 0.30 || p.CacheWriteUSDPerMtok != 3.75 {
		t.Errorf("cache pricing = %+v", p)
	}
	if _, err := writeDescriptor(t, `name: openrouter
kind: openai
api:
  base_url: https://openrouter.ai/api/v1
model: m
pricing:
  m: {input_usd_per_mtok: 1, output_usd_per_mtok: 2, cache_read_usd_per_mtok: -0.1}
`); err == nil || !strings.Contains(err.Error(), "cannot be negative") {
		t.Errorf("expected negative cache price error, got %v", err)
	}
}
