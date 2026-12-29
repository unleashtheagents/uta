package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/redact"
)

// Codex is the OpenAI Codex CLI provider (`codex exec --json`).
type Codex struct {
	pathOnce sync.Once
	path     string
	pathErr  error
}

func (c *Codex) Name() string { return "codex" }

func (c *Codex) resolvePath() (string, error) {
	c.pathOnce.Do(func() {
		c.path, c.pathErr = exec.LookPath("codex")
	})
	return c.path, c.pathErr
}

var codexVersionRE = regexp.MustCompile(`(\d+\.\d+(?:\.\d+)?)`)

func (c *Codex) Detect(ctx context.Context) provider.Detection {
	path, err := c.resolvePath()
	if err != nil {
		return provider.Detection{
			Available: false,
			Notes:     "binary 'codex' not found on PATH",
			Err:       fmt.Errorf("look path 'codex': %w", err),
		}
	}
	out, err := exec.CommandContext(ctx, path, "--version").CombinedOutput()
	if err != nil {
		return provider.Detection{
			Available:  false,
			BinaryPath: path,
			Notes:      fmt.Sprintf("'codex --version' failed: %v", err),
			Err:        fmt.Errorf("codex --version: %w", err),
		}
	}
	ver := ""
	if m := codexVersionRE.FindString(strings.TrimSpace(string(out))); m != "" {
		ver = m
	}
	return provider.Detection{
		Available:    true,
		BinaryPath:   path,
		Version:      ver,
		Capabilities: c.Capabilities(),
		Notes:        "OpenAI Codex CLI",
	}
}

// Capabilities reports the capability flags advertised by the Codex CLI provider.
func (c *Codex) Capabilities() []provider.Capability {
	return []provider.Capability{
		provider.CapResume,
		provider.CapStreamJSON,
		provider.CapToolPreApprove,
		provider.CapMCP,
	}
}

func buildCodexArgs(opts provider.RunOptions, resumeID string) []string {
	args, _ := buildCodexArgsWithMCP(opts, resumeID)
	return args
}

func buildCodexArgsWithMCP(opts provider.RunOptions, resumeID string) ([]string, error) {
	var args []string
	if resumeID != "" {
		args = []string{"exec", "resume", resumeID, "--json"}
	} else {
		args = []string{"exec", "--json"}
	}
	if codexGrantsFullAuto(opts) {
		args = append(args, "--full-auto")
	}
	if opts.Workdir != "" && resumeID == "" {
		args = append(args, "-C", opts.Workdir)
	}
	if cfgPath := strings.TrimSpace(opts.MCPConfigPath); cfgPath != "" {
		mcpArgs, err := codexMCPConfigArgs(cfgPath)
		if err != nil {
			return nil, err
		}
		args = append(args, mcpArgs...)
	}
	args = append(args, opts.ExtraArgs...)
	args = append(args, "-") // read prompt from stdin to avoid argv E2BIG
	return args, nil
}

type codexMCPConfigFile struct {
	MCPServers map[string]codexMCPServerEntry `json:"mcpServers"`
}

type codexMCPServerEntry struct {
	Type    string            `json:"type,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	HTTPURL string            `json:"httpUrl,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// codexMCPConfigArgs reads a standard `.mcp.json` file and translates each
// server entry (stdio command/args/env or Streamable HTTP url/headers) into
// Codex CLI `-c mcp_servers.<name>....` TOML config overrides. Returned errors
// never include raw secret values from the config file.
func codexMCPConfigArgs(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("codex mcp config: read %q: %w", path, err)
	}
	var cfg codexMCPConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		// Never include raw file bytes or unredacted parser excerpts in errors
		// because MCP config files commonly contain Bearer tokens and API keys.
		safeErr, _ := redact.String(err.Error())
		return nil, fmt.Errorf("codex mcp config: parse %q: %s", path, safeErr)
	}
	if len(cfg.MCPServers) == 0 {
		return nil, nil
	}

	names := make([]string, 0, len(cfg.MCPServers))
	for name := range cfg.MCPServers {
		names = append(names, name)
	}
	sort.Strings(names)

	var args []string
	for _, rawName := range names {
		name := strings.TrimSpace(rawName)
		if name == "" {
			return nil, fmt.Errorf("codex mcp config: %q contains empty server name", path)
		}
		entry := cfg.MCPServers[rawName]
		prefix := "mcp_servers." + codexTOMLKey(name)

		urlStr := strings.TrimSpace(entry.URL)
		if urlStr == "" {
			urlStr = strings.TrimSpace(entry.HTTPURL)
		}
		cmdStr := strings.TrimSpace(entry.Command)

		switch {
		case urlStr != "":
			args = append(args, "-c", prefix+".url="+codexTOMLString(urlStr))
			if len(entry.Headers) > 0 {
				hdrTable, herr := codexTOMLInlineTable(entry.Headers)
				if herr != nil {
					return nil, fmt.Errorf("codex mcp config: server %q headers: %w", name, herr)
				}
				if hdrTable != "" {
					args = append(args, "-c", prefix+".http_headers="+hdrTable)
				}
			}
		case cmdStr != "":
			args = append(args, "-c", prefix+".command="+codexTOMLString(cmdStr))
			if len(entry.Args) > 0 {
				args = append(args, "-c", prefix+".args="+codexTOMLStringArray(entry.Args))
			}
			if len(entry.Env) > 0 {
				envTable, eerr := codexTOMLInlineTable(entry.Env)
				if eerr != nil {
					return nil, fmt.Errorf("codex mcp config: server %q env: %w", name, eerr)
				}
				if envTable != "" {
					args = append(args, "-c", prefix+".env="+envTable)
				}
			}
		default:
			return nil, fmt.Errorf("codex mcp config: server %q must specify url or command", name)
		}
	}
	return args, nil
}

// codexTOMLKey formats a TOML key segment: bare keys containing only ASCII
// letters, digits, underscores, and hyphens are left unquoted; all other keys
// are encoded as TOML basic strings so dots, spaces, or quotes cannot inject
// extra table paths.
func codexTOMLKey(k string) string {
	if isTOMLBareKey(k) {
		return k
	}
	return codexTOMLString(k)
}

func isTOMLBareKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// codexTOMLString encodes s as a TOML v1.0.0 basic string.
func codexTOMLString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func codexTOMLStringArray(items []string) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(codexTOMLString(item))
	}
	b.WriteByte(']')
	return b.String()
}

func codexTOMLInlineTable(m map[string]string) (string, error) {
	if len(m) == 0 {
		return "", nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		if strings.TrimSpace(k) == "" {
			return "", errors.New("empty key in map")
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(codexTOMLKey(k))
		b.WriteString(" = ")
		b.WriteString(codexTOMLString(m[k]))
	}
	b.WriteByte('}')
	return b.String(), nil
}

// codexGrantsFullAuto reports whether opts explicitly grants full shell +
// file-write autonomy (or wildcard "*") without a narrower profile allow-list,
// preventing read-only grants such as PreApproveTools: ["Read"] from
// over-escalating Codex CLI to --full-auto.
func codexGrantsFullAuto(opts provider.RunOptions) bool {
	if !grantsFullAutonomy(opts.PreApproveTools) {
		return false
	}
	if len(opts.AllowedTools) > 0 && !grantsFullAutonomy(opts.AllowedTools) {
		return false
	}
	return true
}

func grantsFullAutonomy(tools []string) bool {
	var hasShell, hasWrite bool
	for _, raw := range tools {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		if t == "*" || t == "all" {
			return true
		}
		if idx := strings.IndexByte(t, '('); idx >= 0 {
			if !strings.HasSuffix(t, ")") {
				continue
			}
			arg := strings.TrimSpace(t[idx+1 : len(t)-1])
			if arg != "*" && arg != "" {
				continue
			}
			t = strings.TrimSpace(t[:idx])
		}
		switch t {
		case "bash", "run_command", "shell":
			hasShell = true
		case "write", "write_file", "edit", "edit_file":
			hasWrite = true
		}
		if hasShell && hasWrite {
			return true
		}
	}
	return false
}

func (c *Codex) RunHeadless(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	return c.runHeadless(ctx, prompt, "", opts, events)
}

func (c *Codex) ResumeHeadless(ctx context.Context, sessionID, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return provider.RunResult{}, fmt.Errorf("codex resume: empty session id: %w", provider.ErrUnsupported)
	}
	return c.runHeadless(ctx, prompt, sessionID, opts, events)
}

func (c *Codex) runHeadless(ctx context.Context, prompt, resumeID string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	args, err := buildCodexArgsWithMCP(opts, resumeID)
	if err != nil {
		return provider.RunResult{}, err
	}
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	binPath, err := c.resolvePath()
	if err != nil {
		return provider.RunResult{}, fmt.Errorf("codex: %w: binary 'codex' not found on PATH", provider.ErrTransport)
	}
	confined, err := cliCommand(ctx, c.Name(), binPath, args, opts)
	if err != nil {
		return provider.RunResult{}, err
	}
	defer confined.Release()
	cmd := confined.Cmd

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return provider.RunResult{}, fmt.Errorf("codex stdin pipe: %w", provider.ErrTransport)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return provider.RunResult{}, fmt.Errorf("codex stdout pipe: %w", provider.ErrTransport)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return provider.RunResult{}, fmt.Errorf("codex start: %w: %v", provider.ErrTransport, err)
	}

	go func() {
		_, _ = io.WriteString(stdin, prompt)
		_ = stdin.Close()
	}()

	var (
		rawBuf          bytes.Buffer
		rawMu           sync.Mutex
		sessionID       string
		finalText       strings.Builder
		tokensIn        int64
		tokensOut       int64
		cacheReadTokens int64
	)
	tee := io.TeeReader(stdout, &lockedWriter{mu: &rawMu, w: &rawBuf})
	scanner := bufio.NewScanner(tee)
	scanner.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		sid, text, inTok, outTok, cacheRead := parseCodexLineWithCache(line, events)
		if sid != "" {
			sessionID = sid
		}
		if text != "" {
			if finalText.Len() > 0 {
				finalText.WriteByte('\n')
			}
			finalText.WriteString(text)
		}
		tokensIn += inTok
		tokensOut += outTok
		cacheReadTokens += cacheRead
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	exit := 0
	if exitErr, ok := waitErr.(*exec.ExitError); ok {
		exit = exitErr.ExitCode()
	}

	answer := strings.TrimSpace(finalText.String())
	if tokensIn == 0 {
		tokensIn = estimateTokens(prompt)
	}
	if tokensOut == 0 {
		tokensOut = estimateTokens(answer)
	}
	inRate := parseNonNegativeInt64Env("UTA_CODEX_INPUT_CENTS_PER_KTOK")
	outRate := parseNonNegativeInt64Env("UTA_CODEX_OUTPUT_CENTS_PER_KTOK")

	result := provider.RunResult{
		Sandbox:         confined.Label(),
		SessionID:       sessionID,
		FinalText:       answer,
		RawOutput:       rawBuf.Bytes(),
		ExitCode:        exit,
		TokensIn:        tokensIn,
		TokensOut:       tokensOut,
		CacheReadTokens: cacheReadTokens,
		ApproxUSDCents:  estimateUSDCents(tokensIn, tokensOut, inRate, outRate),
	}

	if waitErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return result, fmt.Errorf("codex timed out: %w", provider.ErrTimeout)
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return result, ctx.Err()
		}
		stderr, _ := redact.String(strings.TrimSpace(stderrBuf.String()))
		low := strings.ToLower(stderr)
		stderr += confined.ProviderNote(c.Name(), stderr)
		switch {
		case strings.Contains(low, "rate limit") || strings.Contains(low, "quota") || strings.Contains(low, "429"):
			return result, fmt.Errorf("codex: %w: %s", provider.ErrQuota, stderr)
		case strings.Contains(low, "unauthorized") || strings.Contains(low, "invalid api key") || strings.Contains(low, "401"):
			return result, fmt.Errorf("codex: %w: %s", provider.ErrAuth, stderr)
		case exit != 0:
			return result, fmt.Errorf("codex exit %d: %w: %s", exit, provider.ErrWorkerFailed, stderr)
		default:
			return result, fmt.Errorf("codex: %w: %v: %s", provider.ErrTransport, waitErr, stderr)
		}
	}
	if scanErr != nil {
		return result, fmt.Errorf("codex stream parse: %w: %v", provider.ErrTransport, scanErr)
	}
	return result, nil
}

func parseCodexLine(line []byte, events chan<- provider.Event) (sessionID, text string, tokensIn, tokensOut int64) {
	sid, txt, inTok, outTok, _ := parseCodexLineWithCache(line, events)
	return sid, txt, inTok, outTok
}

func parseCodexLineWithCache(line []byte, events chan<- provider.Event) (sessionID, text string, tokensIn, tokensOut, cacheReadTokens int64) {
	var generic map[string]any
	if err := json.Unmarshal(line, &generic); err != nil {
		safeEmit(events, provider.Event{
			Kind:      provider.EventStdoutChunk,
			Timestamp: time.Now(),
			Payload:   json.RawMessage(line),
		})
		return "", "", 0, 0, 0
	}

	t, _ := generic["type"].(string)
	switch t {
	case "thread.started":
		if tid, ok := pickString(generic, "thread_id", "session_id"); ok {
			payload, _ := json.Marshal(map[string]string{"session_id": tid})
			safeEmit(events, provider.Event{Kind: provider.EventSessionID, Timestamp: time.Now(), Payload: payload})
			return tid, "", 0, 0, 0
		}
	case "item.started":
		if item, ok := generic["item"].(map[string]any); ok {
			it, _ := item["type"].(string)
			switch it {
			case "command_execution":
				cmdStr, _ := item["command"].(string)
				payload, _ := json.Marshal(map[string]any{"name": "Bash", "input": map[string]any{"command": cmdStr}})
				safeEmit(events, provider.Event{Kind: provider.EventToolCall, Timestamp: time.Now(), Payload: payload})
			case "mcp_tool_call":
				name, _ := item["tool"].(string)
				payload, _ := json.Marshal(map[string]any{"name": name, "input": item["arguments"]})
				safeEmit(events, provider.Event{Kind: provider.EventToolCall, Timestamp: time.Now(), Payload: payload})
			}
		}
	case "item.completed":
		if item, ok := generic["item"].(map[string]any); ok {
			it, _ := item["type"].(string)
			switch it {
			case "agent_message", "message":
				if msg, ok := pickString(item, "text", "content"); ok {
					payload, _ := json.Marshal(map[string]string{"text": msg})
					safeEmit(events, provider.Event{Kind: provider.EventAssistantText, Timestamp: time.Now(), Payload: payload})
					return "", msg, 0, 0, 0
				}
			case "command_execution", "file_change", "mcp_tool_call":
				payload, _ := json.Marshal(item)
				safeEmit(events, provider.Event{Kind: provider.EventToolResult, Timestamp: time.Now(), Payload: payload})
			}
		}
	case "turn.completed":
		if u, ok := generic["usage"].(map[string]any); ok {
			inF, _ := u["input_tokens"].(float64)
			outF, _ := u["output_tokens"].(float64)
			cachedF, _ := u["cached_input_tokens"].(float64)
			if cachedF == 0 {
				cachedF, _ = u["cache_read_input_tokens"].(float64)
			}
			return "", "", int64(inF), int64(outF), int64(cachedF)
		}
	}
	return "", "", 0, 0, 0
}
