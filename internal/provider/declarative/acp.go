package declarative

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	acpclient "github.com/unleashtheagents/uta/internal/acp/client"
	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/sandbox"
	"github.com/unleashtheagents/uta/internal/version"
)

// ACPProvider adapts any external Agent Client Protocol (`kind: acp`) stdio
// agent binary into a first-class uta provider.AgentProvider + provider.Resumable,
// bridging ACP's bidirectional `session/request_permission` callbacks directly
// into uta's ToolGate and capability governance.
type ACPProvider struct {
	cfg          ACPDescriptorConfig
	versionRE    *regexp.Regexp
	capabilities []provider.Capability
}

// NewACP constructs an ACPProvider from a `kind: acp` descriptor.
func NewACP(desc *config.ProviderDescriptor) (*ACPProvider, error) {
	if desc == nil {
		return nil, errors.New("acp provider: nil descriptor")
	}
	if strings.TrimSpace(desc.Name) == "" {
		return nil, errors.New("acp provider: name is required")
	}
	if strings.TrimSpace(desc.Binary) == "" {
		return nil, fmt.Errorf("acp provider %q: binary is required", desc.Name)
	}
	cfg := ACPConfig(desc)
	re, err := regexp.Compile(cfg.VersionRegex)
	if err != nil {
		return nil, fmt.Errorf("acp provider %q: compile version regex: %w", desc.Name, err)
	}

	seen := map[provider.Capability]bool{}
	var caps []provider.Capability
	addCap := func(c provider.Capability) {
		if c != "" && !seen[c] {
			seen[c] = true
			caps = append(caps, c)
		}
	}
	addCap(provider.CapResume)
	addCap(provider.CapStreamJSON)
	addCap(provider.CapToolPreApprove)
	if len(cfg.MCPConfigArgv) > 0 {
		addCap(provider.CapMCP)
	}
	for _, raw := range cfg.Capabilities {
		addCap(provider.Capability(raw))
	}

	return &ACPProvider{
		cfg:          cfg,
		versionRE:    re,
		capabilities: caps,
	}, nil
}

func (p *ACPProvider) Name() string { return p.cfg.Name }

func (p *ACPProvider) Detect(ctx context.Context) provider.Detection {
	binPath, err := exec.LookPath(p.cfg.Binary)
	if err != nil {
		return provider.Detection{
			Available: false,
			Notes:     fmt.Sprintf("binary %q not found on PATH", p.cfg.Binary),
			Err:       fmt.Errorf("look path %q: %w", p.cfg.Binary, err),
		}
	}

	var detectEnv []string
	if len(p.cfg.Env) > 0 {
		detectEnv = append(os.Environ(), p.envPairs()...)
	}

	ver := ""
	if len(p.cfg.DetectArgs) > 0 {
		cmd := exec.CommandContext(ctx, binPath, p.cfg.DetectArgs...)
		cmd.Stdin = strings.NewReader("")
		if len(detectEnv) > 0 {
			cmd.Env = detectEnv
		}
		out, derr := cmd.CombinedOutput()
		if derr != nil {
			return provider.Detection{
				Available:  false,
				BinaryPath: binPath,
				Notes:      fmt.Sprintf("'%s %s' failed: %v", p.cfg.Binary, strings.Join(p.cfg.DetectArgs, " "), derr),
				Err:        fmt.Errorf("%s %s: %w", p.cfg.Binary, strings.Join(p.cfg.DetectArgs, " "), derr),
			}
		}
		ver = p.extractVersion(string(out))
	} else {
		// Best-effort version probe with closed stdin and short timeout so
		// pure stdio ACP servers without a --version flag never block or fail Detect.
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		cmd := exec.CommandContext(probeCtx, binPath, "--version")
		cmd.Stdin = strings.NewReader("")
		if len(detectEnv) > 0 {
			cmd.Env = detectEnv
		}
		if out, derr := cmd.CombinedOutput(); derr == nil {
			ver = p.extractVersion(string(out))
		}
		cancel()
	}

	caps := make([]provider.Capability, len(p.capabilities))
	copy(caps, p.capabilities)
	return provider.Detection{
		Available:    true,
		BinaryPath:   binPath,
		Version:      ver,
		Capabilities: caps,
		Notes:        p.cfg.Notes,
	}
}

func (p *ACPProvider) envPairs() []string {
	if len(p.cfg.Env) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.cfg.Env))
	for k, v := range p.cfg.Env {
		out = append(out, k+"="+v)
	}
	return out
}

func (p *ACPProvider) extractVersion(out string) string {
	if p.versionRE == nil {
		return ""
	}
	if m := p.versionRE.FindStringSubmatch(out); len(m) > 1 {
		return m[1]
	}
	return p.versionRE.FindString(out)
}

func (p *ACPProvider) RunHeadless(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	return p.run(ctx, "", prompt, opts, events)
}

func (p *ACPProvider) ResumeHeadless(ctx context.Context, sessionID, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return provider.RunResult{}, fmt.Errorf("acp provider %q resume: empty session id: %w", p.cfg.Name, provider.ErrUnsupported)
	}
	return p.run(ctx, sessionID, prompt, opts, events)
}

func (p *ACPProvider) renderArgv(sessionID string, opts provider.RunOptions) []string {
	vars := map[string]string{
		"session_id": sessionID,
		"workdir":    opts.Workdir,
		"mcp_config": opts.MCPConfigPath,
	}
	rendered := make([]string, 0, len(p.cfg.Args)+len(p.cfg.MCPConfigArgv)+len(opts.ExtraArgs))
	for _, a := range p.cfg.Args {
		rendered = append(rendered, substitute(a, vars))
	}
	if opts.MCPConfigPath != "" && len(p.cfg.MCPConfigArgv) > 0 {
		for _, a := range p.cfg.MCPConfigArgv {
			rendered = append(rendered, substitute(a, vars))
		}
	}
	rendered = append(rendered, opts.ExtraArgs...)
	return rendered
}

func (p *ACPProvider) run(ctx context.Context, sessionID, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	binPath, err := exec.LookPath(p.cfg.Binary)
	if err != nil {
		return provider.RunResult{}, fmt.Errorf("%s: %w: binary %q not found on PATH", p.cfg.Name, provider.ErrTransport, p.cfg.Binary)
	}

	args := p.renderArgv(sessionID, opts)
	env := make([]string, 0, len(p.cfg.Env)+len(opts.Env))
	for k, v := range p.cfg.Env {
		env = append(env, k+"="+v)
	}
	env = append(env, opts.Env...)

	confined, err := sandbox.Current().Provider(ctx, p.cfg.Name, opts.Workdir, env, append([]string{binPath}, args...)...)
	if err != nil {
		return provider.RunResult{}, fmt.Errorf("%s: %w", p.cfg.Name, err)
	}
	defer confined.Release()
	cmd := confined.Cmd

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return provider.RunResult{}, fmt.Errorf("%s stdin pipe: %w", p.cfg.Name, provider.ErrTransport)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return provider.RunResult{}, fmt.Errorf("%s stdout pipe: %w", p.cfg.Name, provider.ErrTransport)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return provider.RunResult{}, fmt.Errorf("%s start: %w: %v", p.cfg.Name, provider.ErrTransport, err)
	}

	client := acpclient.NewClient("uta", version.Version)
	turnRes, turnErr := client.RunTurn(ctx, stdout, stdin, acpclient.TurnRequest{
		Prompt:          prompt,
		PriorSessionID:  sessionID,
		Workdir:         opts.Workdir,
		Mode:            p.cfg.Mode,
		PreApproveTools: opts.PreApproveTools,
		AllowedTools:    opts.AllowedTools,
		DeniedTools:     opts.DeniedTools,
		ToolGate:        opts.ToolGate,
	}, events)

	// Close stdin so the ACP server loop hits EOF and terminates cleanly.
	_ = stdin.Close()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-time.After(2 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		waitErr = <-waitCh
		// If the ACP turn itself already succeeded cleanly (stopReason=end_turn),
		// terminating an idle stdio daemon after closing stdin is normal cleanup.
		if turnErr == nil {
			waitErr = nil
		}
	}

	exit := 0
	if exitErr, ok := waitErr.(*exec.ExitError); ok {
		exit = exitErr.ExitCode()
	}
	if turnErr == nil && exit != 0 && turnRes.FinalText != "" && turnRes.StopReason == "end_turn" {
		// Turn completed cleanly over ACP before subprocess teardown.
		exit = 0
		waitErr = nil
	}

	result := provider.RunResult{
		Sandbox:   confined.Label(),
		SessionID: turnRes.SessionID,
		FinalText: turnRes.FinalText,
		RawOutput: turnRes.RawOutput,
		ExitCode:  exit,
	}

	if turnErr != nil || waitErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(turnErr, provider.ErrTimeout) {
			return result, fmt.Errorf("%s timed out: %w", p.cfg.Name, provider.ErrTimeout)
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return result, ctx.Err()
		}
		stderr := strings.TrimSpace(stderrBuf.String())
		low := strings.ToLower(stderr)
		stderr += confined.ProviderNote(p.cfg.Name, stderr)
		switch {
		case strings.Contains(low, "quota") || strings.Contains(low, "rate limit") || strings.Contains(low, "status 429"):
			return result, fmt.Errorf("%s: %w: %s", p.cfg.Name, provider.ErrQuota, stderr)
		case strings.Contains(low, "auth") || strings.Contains(low, "unauthorized") || strings.Contains(low, "api key"):
			return result, fmt.Errorf("%s: %w: %s", p.cfg.Name, provider.ErrAuth, stderr)
		}
		if turnErr != nil {
			if stderr != "" {
				return result, fmt.Errorf("%s: %w (%s)", p.cfg.Name, turnErr, stderr)
			}
			return result, fmt.Errorf("%s: %w", p.cfg.Name, turnErr)
		}
		return result, fmt.Errorf("%s exit %d: %w: %s", p.cfg.Name, exit, provider.ErrWorkerFailed, stderr)
	}

	return result, nil
}
