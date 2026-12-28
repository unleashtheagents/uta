package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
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
		Available:  true,
		BinaryPath: path,
		Version:    ver,
		Capabilities: []provider.Capability{
			provider.CapResume,
			provider.CapStreamJSON,
			provider.CapToolPreApprove,
		},
		Notes: "OpenAI Codex CLI",
	}
}

func buildCodexArgs(opts provider.RunOptions, resumeID string) []string {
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
	args = append(args, opts.ExtraArgs...)
	args = append(args, "-") // read prompt from stdin to avoid argv E2BIG
	return args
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
	args := buildCodexArgs(opts, resumeID)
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
		stderr := strings.TrimSpace(stderrBuf.String())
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
