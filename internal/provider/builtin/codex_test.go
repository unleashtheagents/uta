package builtin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
)

func TestBuildCodexArgs(t *testing.T) {
	got := buildCodexArgs(provider.RunOptions{
		Workdir:         "/work",
		PreApproveTools: []string{"*"},
	}, "")
	want := []string{"exec", "--json", "--full-auto", "-C", "/work", "-"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("args[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	resumed := buildCodexArgs(provider.RunOptions{}, "thr_123")
	wantResume := []string{"exec", "resume", "thr_123", "--json", "-"}
	if len(resumed) != len(wantResume) {
		t.Fatalf("resumed = %v, want %v", resumed, wantResume)
	}
}

func TestParseCodexLine_ThreadMessageAndUsage(t *testing.T) {
	ch := make(chan provider.Event, 8)
	sid, _, _, _ := parseCodexLine([]byte(`{"type":"thread.started","thread_id":"thr_abc"}`), ch)
	if sid != "thr_abc" {
		t.Fatalf("sid = %q, want thr_abc", sid)
	}
	_, txt, _, _ := parseCodexLine([]byte(`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"fixed rate limiter"}}`), ch)
	if txt != "fixed rate limiter" {
		t.Fatalf("txt = %q", txt)
	}
	_, _, inTok, outTok := parseCodexLine([]byte(`{"type":"turn.completed","usage":{"input_tokens":420,"output_tokens":85}}`), ch)
	if inTok != 420 || outTok != 85 {
		t.Fatalf("usage = (%d, %d), want (420, 85)", inTok, outTok)
	}
}

func TestBuildCodexArgs_NoFullAutoOverEscalation(t *testing.T) {
	hasFullAuto := func(args []string) bool {
		for _, a := range args {
			if a == "--full-auto" {
				return true
			}
		}
		return false
	}

	cases := []struct {
		name     string
		opts     provider.RunOptions
		wantAuto bool
	}{
		{
			name:     "narrow read-only Read does NOT emit --full-auto",
			opts:     provider.RunOptions{Workdir: "/work", PreApproveTools: []string{"Read"}},
			wantAuto: false,
		},
		{
			name:     "multiple read-only tools do NOT emit --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"Read", "Grep", "Glob", "read_file"}},
			wantAuto: false,
		},
		{
			name:     "arg-restricted Bash does NOT emit --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"Read", "Bash(go test *)", "write_file"}},
			wantAuto: false,
		},
		{
			name:     "shell alone without write does NOT emit --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"Bash"}},
			wantAuto: false,
		},
		{
			name:     "write alone without shell does NOT emit --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"write_file", "edit_file"}},
			wantAuto: false,
		},
		{
			name:     "wildcard PreApprove with read-only AllowedTools does NOT emit --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"*"}, AllowedTools: []string{"Read", "read_file"}},
			wantAuto: false,
		},
		{
			name:     "explicit wildcard emits --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"*"}},
			wantAuto: true,
		},
		{
			name:     "explicit Bash + write_file emits --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"Bash", "write_file"}},
			wantAuto: true,
		},
		{
			name:     "explicit run_command + edit_file emits --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"run_command", "edit_file"}},
			wantAuto: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := buildCodexArgs(tc.opts, "")
			if got := hasFullAuto(args); got != tc.wantAuto {
				t.Errorf("has --full-auto = %v, want %v (args=%v)", got, tc.wantAuto, args)
			}
		})
	}
}

func TestCodex_CapabilitiesIncludesCapMCP(t *testing.T) {
	c := &Codex{}
	hasCap := func(caps []provider.Capability, want provider.Capability) bool {
		for _, cap := range caps {
			if cap == want {
				return true
			}
		}
		return false
	}
	if !hasCap(c.Capabilities(), provider.CapMCP) {
		t.Fatalf("Codex.Capabilities() = %v, want CapMCP", c.Capabilities())
	}

	// Verify Detect() also advertises CapMCP using a stub codex script on PATH.
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "codex")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho 'codex-cli 0.42.0'\n"), 0o755); err != nil {
		t.Fatalf("write stub codex: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	det := (&Codex{}).Detect(context.Background())
	if !det.Available {
		t.Fatalf("Detect().Available = false, err = %v, notes = %q", det.Err, det.Notes)
	}
	if det.Version != "0.42.0" {
		t.Fatalf("Detect().Version = %q, want 0.42.0", det.Version)
	}
	if !hasCap(det.Capabilities, provider.CapMCP) {
		t.Fatalf("Detect().Capabilities = %v, want CapMCP", det.Capabilities)
	}
}

func TestCodex_MCPConfigStdioAndHTTP(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "mcp.json")
	cfgBody := `{
		"mcpServers": {
			"uta_board": {
				"type": "http",
				"url": "http://127.0.0.1:43210/mcp",
				"headers": {
					"Authorization": "Bearer deadbeef0123456789abcdef01234567",
					"X-Session": "sess-1"
				}
			},
			"filesystem": {
				"command": "npx",
				"args": ["-y", "@modelcontextprotocol/server-filesystem", "/work/dir"],
				"env": {
					"NODE_ENV": "production",
					"ROOT_DIR": "/work/dir"
				}
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write cfg: %v", err)
	}

	got, err := buildCodexArgsWithMCP(provider.RunOptions{
		Workdir:       "/work",
		MCPConfigPath: cfgPath,
		ExtraArgs:     []string{"--model", "o3"},
	}, "")
	if err != nil {
		t.Fatalf("buildCodexArgsWithMCP: %v", err)
	}

	want := []string{
		"exec", "--json",
		"-C", "/work",
		"-c", `mcp_servers.filesystem.command="npx"`,
		"-c", `mcp_servers.filesystem.args=["-y", "@modelcontextprotocol/server-filesystem", "/work/dir"]`,
		"-c", `mcp_servers.filesystem.env={NODE_ENV = "production", ROOT_DIR = "/work/dir"}`,
		"-c", `mcp_servers.uta_board.url="http://127.0.0.1:43210/mcp"`,
		"-c", `mcp_servers.uta_board.http_headers={Authorization = "Bearer deadbeef0123456789abcdef01234567", X-Session = "sess-1"}`,
		"--model", "o3",
		"-",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("args mismatch:\n got = %#v\nwant = %#v", got, want)
	}

	// Resume path must also include translated MCP config overrides.
	resumed, err := buildCodexArgsWithMCP(provider.RunOptions{
		MCPConfigPath: cfgPath,
	}, "thr_resume_9")
	if err != nil {
		t.Fatalf("buildCodexArgsWithMCP resume: %v", err)
	}
	if resumed[0] != "exec" || resumed[1] != "resume" || resumed[2] != "thr_resume_9" {
		t.Fatalf("unexpected resume prefix: %v", resumed)
	}
	joined := strings.Join(resumed, "\n")
	if !strings.Contains(joined, `mcp_servers.uta_board.url="http://127.0.0.1:43210/mcp"`) {
		t.Fatalf("resume args missing uta_board url: %v", resumed)
	}
}

func TestCodex_MCPConfigTOMLQuotingAndKeyEscaping(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "tricky.json")
	cfgBody := `{
		"mcpServers": {
			"my.server/v1": {
				"command": "/opt/bin/run \"mcp\"\\tool",
				"args": ["line1\nline2\t\"quoted\"", "plain\\path"],
				"env": {
					"BAD.KEY": "val\r\nwith\\slash\"quote"
				}
			},
			"remote board": {
				"httpUrl": "http://127.0.0.1:9000/mcp?a=1&b=2",
				"headers": {
					"X.Custom Header": "a\"b\\c"
				}
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write tricky cfg: %v", err)
	}

	got, err := codexMCPConfigArgs(cfgPath)
	if err != nil {
		t.Fatalf("codexMCPConfigArgs: %v", err)
	}
	want := []string{
		"-c", `mcp_servers."my.server/v1".command="/opt/bin/run \"mcp\"\\tool"`,
		"-c", `mcp_servers."my.server/v1".args=["line1\nline2\t\"quoted\"", "plain\\path"]`,
		"-c", `mcp_servers."my.server/v1".env={"BAD.KEY" = "val\r\nwith\\slash\"quote"}`,
		"-c", `mcp_servers."remote board".url="http://127.0.0.1:9000/mcp?a=1&b=2"`,
		"-c", `mcp_servers."remote board".http_headers={"X.Custom Header" = "a\"b\\c"}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("quoted TOML args mismatch:\n got = %#v\nwant = %#v", got, want)
	}

	// Control bytes must be escaped as \u00XX.
	if gotStr := codexTOMLString("a\x00b\x1fc\x7fd"); gotStr != `"a\u0000b\u001Fc\u007Fd"` {
		t.Fatalf("codexTOMLString control bytes = %s", gotStr)
	}
}

func TestCodex_MCPConfigErrorsAndNoSecretLeakage(t *testing.T) {
	dir := t.TempDir()

	// 1. Missing file returns error.
	if _, err := buildCodexArgsWithMCP(provider.RunOptions{
		MCPConfigPath: filepath.Join(dir, "does-not-exist.json"),
	}, ""); err == nil {
		t.Fatal("expected error for missing MCPConfigPath")
	}

	// 2. Malformed JSON containing secrets must NOT leak secrets into error text.
	badPath := filepath.Join(dir, "bad.json")
	secretTok := "Bearer supersecrettoken9876543210abcdef9876543210"
	secretKey := "sk-ant-api03-secretvalue1234567890abcdef1234567890"
	if err := os.WriteFile(badPath, []byte(`{"mcpServers":{"uta_board":{"headers":{"Authorization":"`+secretTok+`","X-Key":"`+secretKey+`"`), 0o600); err != nil {
		t.Fatalf("write bad json: %v", err)
	}
	_, err := buildCodexArgsWithMCP(provider.RunOptions{MCPConfigPath: badPath}, "")
	if err == nil {
		t.Fatal("expected parse error for malformed MCP JSON")
	}
	if strings.Contains(err.Error(), "supersecrettoken") || strings.Contains(err.Error(), "sk-ant-") {
		t.Fatalf("parse error leaked secret: %v", err)
	}

	// 3. Server entry without command or url returns validation error.
	emptyEntryPath := filepath.Join(dir, "empty-entry.json")
	if err := os.WriteFile(emptyEntryPath, []byte(`{"mcpServers":{"broken":{}}}`), 0o600); err != nil {
		t.Fatalf("write empty-entry json: %v", err)
	}
	if _, err := codexMCPConfigArgs(emptyEntryPath); err == nil {
		t.Fatal("expected error when server defines neither url nor command")
	}

	// 4. Empty mcpServers map succeeds with no -c flags.
	emptyServersPath := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(emptyServersPath, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatalf("write empty json: %v", err)
	}
	args, err := codexMCPConfigArgs(emptyServersPath)
	if err != nil || len(args) != 0 {
		t.Fatalf("empty mcpServers = (%v, %v), want (nil, nil)", args, err)
	}
}

func TestCodex_RunHeadlessRedactsStderrSecrets(t *testing.T) {
	binDir := t.TempDir()
	secretTok := "Bearer deadbeef0123456789abcdef0123456789abcdef"
	stub := filepath.Join(binDir, "codex")
	script := "#!/bin/sh\necho 'invalid config: Authorization=" + secretTok + "' >&2\nexit 2\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub codex: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	c := &Codex{}
	_, err := c.RunHeadless(context.Background(), "hello", provider.RunOptions{}, nil)
	if !errors.Is(err, provider.ErrWorkerFailed) {
		t.Fatalf("RunHeadless err = %v, want ErrWorkerFailed", err)
	}
	if strings.Contains(err.Error(), "deadbeef0123456789abcdef") {
		t.Fatalf("RunHeadless error leaked Bearer token from stderr: %v", err)
	}
	if !strings.Contains(err.Error(), "[REDACTED:auth-header]") {
		t.Fatalf("expected redacted auth-header marker in stderr error, got: %v", err)
	}
}
