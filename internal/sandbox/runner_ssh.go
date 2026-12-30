package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

const (
	// SSHDefaultBinary is the OpenSSH client binary name.
	SSHDefaultBinary = "ssh"
	// SSHHostEnv configures the BYO remote workstation/VPS host (`user@host` or `host`).
	SSHHostEnv = "UTA_SSH_HOST"
	// SSHPortEnv configures an optional custom SSH port.
	SSHPortEnv = "UTA_SSH_PORT"
	// SSHUserEnv configures an optional SSH username when not embedded in UTA_SSH_HOST.
	SSHUserEnv = "UTA_SSH_USER"
	// SSHKeyEnv configures an optional SSH identity file path (`-i`).
	SSHKeyEnv = "UTA_SSH_KEY"
	// SSHWorkdirEnv configures a default remote working directory.
	SSHWorkdirEnv = "UTA_SSH_WORKDIR"
)

// SSHConfig configures SSHRunner.
type SSHConfig struct {
	// Host is the remote SSH host or `user@host` (defaults to UTA_SSH_HOST).
	Host string
	// Port overrides the SSH port (defaults to UTA_SSH_PORT when set).
	Port int
	// User optionally prepends `<user>@` when Host has no `@` (defaults to UTA_SSH_USER).
	User string
	// IdentityFile passes `-i <path>` to ssh (defaults to UTA_SSH_KEY).
	IdentityFile string
	// RemoteWorkdir sets a default remote workdir when ExecRequest.Workdir is empty.
	RemoteWorkdir string
	// Binary overrides the `ssh` executable (default "ssh").
	Binary string
	// ConnectTimeout sets SSH ConnectTimeout in seconds (default 10).
	ConnectTimeout int
	// StrictHostKey sets StrictHostKeyChecking option (default "accept-new").
	StrictHostKey string
	// AllowEnv lists env var names or globs explicitly allowed past secret
	// scrubbing when forwarding env vars to the remote command.
	AllowEnv []string
	// Exec overrides subprocess execution (for deterministic tests).
	Exec CommandExec
	// LookPath overrides exec.LookPath (for deterministic tests).
	LookPath func(string) (string, error)
}

// SSHRunner executes commands on a BYO remote workstation or VPS over SSH
// using non-interactive BatchMode, StrictHostKeyChecking=accept-new,
// ConnectTimeout=10, strict POSIX shell quoting, and scrubbed environment
// variables.
type SSHRunner struct {
	cfg SSHConfig
}

// NewSSHRunner constructs an SSHRunner from an optional config.
func NewSSHRunner(cfgs ...SSHConfig) *SSHRunner {
	var cfg SSHConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	return &SSHRunner{cfg: cfg}
}

func (r *SSHRunner) Name() string { return "ssh" }

func (r *SSHRunner) Capabilities() RunnerCaps {
	return RunnerCaps{
		HardwareVM:       false,
		Snapshots:        false,
		Forking:          false,
		Tunnels:          false,
		Remote:           true,
		DockerInSandbox:  false,
		WindowsSupported: true,
	}
}

func (r *SSHRunner) binary() string {
	if b := strings.TrimSpace(r.cfg.Binary); b != "" {
		return b
	}
	return SSHDefaultBinary
}

func (r *SSHRunner) lookPath(file string) (string, error) {
	if r.cfg.LookPath != nil {
		return r.cfg.LookPath(file)
	}
	return exec.LookPath(file)
}

func (r *SSHRunner) runCmd(ctx context.Context, name string, args []string, stdin []byte, env []string) (*ExecResult, error) {
	if r.cfg.Exec != nil {
		return r.cfg.Exec(ctx, name, args, stdin, "", env)
	}
	return defaultCommandExec(ctx, name, args, stdin, "", env)
}

func (r *SSHRunner) effectiveHost() string {
	if h := strings.TrimSpace(r.cfg.Host); h != "" {
		return h
	}
	return strings.TrimSpace(os.Getenv(SSHHostEnv))
}

func (r *SSHRunner) effectiveUser() string {
	if u := strings.TrimSpace(r.cfg.User); u != "" {
		return u
	}
	return strings.TrimSpace(os.Getenv(SSHUserEnv))
}

func (r *SSHRunner) effectivePort() (int, error) {
	if r.cfg.Port > 0 {
		if r.cfg.Port > 65535 {
			return 0, fmt.Errorf("ssh runner: invalid port %d", r.cfg.Port)
		}
		return r.cfg.Port, nil
	}
	raw := strings.TrimSpace(os.Getenv(SSHPortEnv))
	if raw == "" {
		return 0, nil
	}
	p, err := strconv.Atoi(raw)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("ssh runner: invalid %s %q", SSHPortEnv, raw)
	}
	return p, nil
}

func (r *SSHRunner) effectiveIdentityFile() string {
	if k := strings.TrimSpace(r.cfg.IdentityFile); k != "" {
		return k
	}
	return strings.TrimSpace(os.Getenv(SSHKeyEnv))
}

func (r *SSHRunner) effectiveWorkdir(reqWorkdir string) string {
	if w := strings.TrimSpace(reqWorkdir); w != "" {
		return w
	}
	if w := strings.TrimSpace(r.cfg.RemoteWorkdir); w != "" {
		return w
	}
	return strings.TrimSpace(os.Getenv(SSHWorkdirEnv))
}

func (r *SSHRunner) connectTimeout() int {
	if r.cfg.ConnectTimeout > 0 {
		return r.cfg.ConnectTimeout
	}
	return 10
}

func (r *SSHRunner) strictHostKey() string {
	if s := strings.TrimSpace(r.cfg.StrictHostKey); s != "" {
		return s
	}
	return "accept-new"
}

func validateSSHToken(kind, val string) error {
	if val == "" {
		return fmt.Errorf("ssh runner: empty %s", kind)
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("ssh runner: invalid %s %q (cannot start with '-')", kind, val)
	}
	if strings.ContainsAny(val, " \t\r\n\x00") {
		return fmt.Errorf("ssh runner: invalid %s %q (contains whitespace or control characters)", kind, val)
	}
	return nil
}

func (r *SSHRunner) target() (string, error) {
	host := r.effectiveHost()
	if host == "" {
		return "", fmt.Errorf("%w: %s not set; export %s=user@host to use the SSH runner", ErrRunnerUnavailable, SSHHostEnv, SSHHostEnv)
	}
	if err := validateSSHToken("host", host); err != nil {
		return "", err
	}
	user := r.effectiveUser()
	if user != "" && !strings.Contains(host, "@") {
		if err := validateSSHToken("user", user); err != nil {
			return "", err
		}
		if strings.Contains(user, "@") {
			return "", fmt.Errorf("ssh runner: invalid user %q", user)
		}
		return user + "@" + host, nil
	}
	return host, nil
}

// ShellQuote safely single-quotes s for POSIX shells (/bin/sh, bash, zsh).
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func isValidPOSIXEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func buildSSHRemoteCommand(workdir string, env []string, command []string) (string, error) {
	var parts []string
	if workdir != "" {
		parts = append(parts, "cd "+ShellQuote(workdir)+" &&")
	}
	if len(env) > 0 {
		envParts := make([]string, 0, len(env)+1)
		envParts = append(envParts, "env")
		for _, kv := range env {
			name, val, ok := strings.Cut(kv, "=")
			if !ok || !isValidPOSIXEnvName(name) {
				return "", fmt.Errorf("ssh runner: invalid environment variable name %q", name)
			}
			envParts = append(envParts, name+"="+ShellQuote(val))
		}
		parts = append(parts, strings.Join(envParts, " "))
	}
	quotedCmd := make([]string, len(command))
	for i, arg := range command {
		quotedCmd[i] = ShellQuote(arg)
	}
	parts = append(parts, strings.Join(quotedCmd, " "))
	return strings.Join(parts, " "), nil
}

func (r *SSHRunner) localSSHEnv() []string {
	// Preserve SSH_AUTH_SOCK for local ssh agent auth while scrubbing host API
	// keys/tokens from the ssh subprocess environment.
	allow := append([]string{"SSH_AUTH_SOCK"}, r.cfg.AllowEnv...)
	return ScrubRunnerEnv(os.Environ(), allow)
}

func (r *SSHRunner) Available(_ context.Context) (bool, string) {
	target, err := r.target()
	if err != nil {
		return false, err.Error()
	}
	if _, err := r.effectivePort(); err != nil {
		return false, err.Error()
	}
	if _, err := r.lookPath(r.binary()); err != nil {
		return false, fmt.Sprintf("ssh binary %q not found in PATH", r.binary())
	}
	return true, fmt.Sprintf("SSH remote runner (%s)", target)
}

func (r *SSHRunner) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	if len(req.Command) == 0 {
		return nil, errors.New("ssh runner: empty command")
	}
	target, err := r.target()
	if err != nil {
		return nil, err
	}
	port, err := r.effectivePort()
	if err != nil {
		return nil, err
	}
	binPath, err := r.lookPath(r.binary())
	if err != nil {
		return nil, fmt.Errorf("%w: ssh binary %q not found in PATH", ErrRunnerUnavailable, r.binary())
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	scrubbedEnv := ScrubRunnerEnv(req.Env, r.cfg.AllowEnv)
	remoteCmd, err := buildSSHRemoteCommand(r.effectiveWorkdir(req.Workdir), scrubbedEnv, req.Command)
	if err != nil {
		return nil, err
	}

	sshArgs := []string{
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=" + r.strictHostKey(),
		"-o", fmt.Sprintf("ConnectTimeout=%d", r.connectTimeout()),
	}
	if port > 0 {
		sshArgs = append(sshArgs, "-p", strconv.Itoa(port))
	}
	if key := r.effectiveIdentityFile(); key != "" {
		if strings.ContainsAny(key, "\r\n\x00") {
			return nil, fmt.Errorf("ssh runner: invalid identity file path %q", key)
		}
		sshArgs = append(sshArgs, "-i", key)
	}
	sshArgs = append(sshArgs, "--", target, remoteCmd)

	return r.runCmd(execCtx, binPath, sshArgs, req.Stdin, r.localSSHEnv())
}

func (r *SSHRunner) Snapshot(_ context.Context, _ SnapshotRequest) (*Snapshot, error) {
	return nil, fmt.Errorf("%w: ssh runner does not support VM snapshots", ErrRunnerUnsupported)
}

func (r *SSHRunner) Restore(_ context.Context, _ string) error {
	return fmt.Errorf("%w: ssh runner does not support VM snapshot restore", ErrRunnerUnsupported)
}

func (r *SSHRunner) Fork(_ context.Context, _, _ string) (string, error) {
	return "", fmt.Errorf("%w: ssh runner does not support VM snapshot forking", ErrRunnerUnsupported)
}

func (r *SSHRunner) Tunnel(_ context.Context, _ int) (string, io.Closer, error) {
	return "", nil, fmt.Errorf("%w: ssh runner does not support managed remote tunnels", ErrRunnerUnsupported)
}

func (r *SSHRunner) Close() error { return nil }
