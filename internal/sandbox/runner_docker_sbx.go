package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	// DockerSBXDefaultBinary is the Docker Sandboxes microVM CLI binary name.
	DockerSBXDefaultBinary = "sbx"

	// DockerSBXInstallHint provides actionable cross-platform install guidance
	// when the `sbx` CLI is not installed on the host.
	DockerSBXInstallHint = "sbx CLI not found in PATH. Install Docker Sandboxes (sbx) for hardware microVMs (macOS Virtualization.framework, Linux KVM, Windows Hyper-V): https://docs.docker.com/ai/sandboxes/ (macOS: `brew install docker/tap/sbx`, Windows: `winget install Docker.sbx`, Linux: install Docker Desktop / sbx package)"
)

// DockerSBXConfig configures DockerSBXRunner.
type DockerSBXConfig struct {
	// Binary overrides the `sbx` CLI executable name/path (default "sbx").
	Binary string
	// SandboxName pins a specific sandbox instance name. When empty, a unique
	// ephemeral name ("uta-sbx-<hex>") is created on first Exec and removed on
	// Close.
	SandboxName string
	// Template specifies an optional sbx template/image passed to `sbx run`.
	Template string
	// Workdir sets the default host workspace directory mounted into the microVM.
	Workdir string
	// AllowEnv lists env var names or globs explicitly allowed into the microVM
	// past secret scrubbing.
	AllowEnv []string
	// Exec overrides subprocess execution (primarily for deterministic tests).
	Exec CommandExec
	// LookPath overrides exec.LookPath (primarily for deterministic tests).
	LookPath func(string) (string, error)
}

// DockerSBXRunner executes commands inside a Docker Sandbox (`sbx`) hardware
// microVM supporting macOS Virtualization.framework, Linux KVM, and Windows
// Hyper-V with private Docker-in-Docker inside the VM.
type DockerSBXRunner struct {
	cfg DockerSBXConfig

	mu         sync.Mutex
	activeName string
	created    bool
}

// NewDockerSBXRunner constructs a DockerSBXRunner from an optional config.
func NewDockerSBXRunner(cfgs ...DockerSBXConfig) *DockerSBXRunner {
	var cfg DockerSBXConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	return &DockerSBXRunner{cfg: cfg}
}

func (r *DockerSBXRunner) Name() string { return "docker-sbx" }

func (r *DockerSBXRunner) Capabilities() RunnerCaps {
	return RunnerCaps{
		HardwareVM:       true,
		Snapshots:        false,
		Forking:          false,
		Tunnels:          false,
		Remote:           false,
		DockerInSandbox:  true,
		WindowsSupported: true,
	}
}

func (r *DockerSBXRunner) binary() string {
	if b := strings.TrimSpace(r.cfg.Binary); b != "" {
		return b
	}
	if b := strings.TrimSpace(os.Getenv("UTA_SBX_BIN")); b != "" {
		return b
	}
	return DockerSBXDefaultBinary
}

func (r *DockerSBXRunner) lookPath(file string) (string, error) {
	if r.cfg.LookPath != nil {
		return r.cfg.LookPath(file)
	}
	return exec.LookPath(file)
}

func (r *DockerSBXRunner) runCmd(ctx context.Context, name string, args []string, stdin []byte, workdir string, env []string) (*ExecResult, error) {
	if r.cfg.Exec != nil {
		return r.cfg.Exec(ctx, name, args, stdin, workdir, env)
	}
	return defaultCommandExec(ctx, name, args, stdin, workdir, env)
}

func (r *DockerSBXRunner) hostEnv() []string {
	// Keep host runtime essentials for the sbx CLI while scrubbing host API
	// keys/tokens unless explicitly allowed.
	allow := append([]string{"DOCKER_HOST"}, r.cfg.AllowEnv...)
	return ScrubRunnerEnv(os.Environ(), allow)
}

func (r *DockerSBXRunner) guestEnv(reqEnv []string) []string {
	// Never inherit arbitrary ambient host secrets into the microVM.
	// Start from explicitly requested reqEnv (scrubbed against secret rules
	// unless allowed), plus any host env vars explicitly named in AllowEnv.
	var combined []string
	if len(r.cfg.AllowEnv) > 0 {
		for _, kv := range os.Environ() {
			if name, _, ok := strings.Cut(kv, "="); ok && envMatchesAny(r.cfg.AllowEnv, name) {
				combined = append(combined, kv)
			}
		}
	}
	combined = append(combined, reqEnv...)
	return ScrubRunnerEnv(combined, r.cfg.AllowEnv)
}

func validateSBXName(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("docker-sbx: empty sandbox name")
	}
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("docker-sbx: invalid sandbox name %q (cannot start with '-')", name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return fmt.Errorf("docker-sbx: invalid character %q in sandbox name %q", c, name)
		}
	}
	return nil
}

// Available reports whether the `sbx` CLI is installed and responsive. When
// missing, it returns actionable installation instructions.
func (r *DockerSBXRunner) Available(ctx context.Context) (bool, string) {
	binPath, err := r.lookPath(r.binary())
	if err != nil {
		return false, DockerSBXInstallHint
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	res, err := r.runCmd(probeCtx, binPath, []string{"--version"}, nil, "", r.hostEnv())
	if err != nil {
		return false, fmt.Sprintf("sbx found at %s but failed version check: %v", binPath, err)
	}
	if res != nil && res.ExitCode != 0 {
		detail := strings.TrimSpace(string(res.Stderr))
		if detail == "" {
			detail = strings.TrimSpace(string(res.Stdout))
		}
		return false, fmt.Sprintf("sbx found at %s but exited %d: %s", binPath, res.ExitCode, detail)
	}
	ver := ""
	if res != nil {
		ver = strings.TrimSpace(string(res.Stdout))
	}
	if ver != "" {
		return true, fmt.Sprintf("Docker Sandboxes microVM (%s)", ver)
	}
	return true, fmt.Sprintf("Docker Sandboxes microVM (%s)", binPath)
}

// Exec runs req.Command inside the sbx microVM. The first call boots the
// sandbox via `sbx run`; subsequent calls reuse the live microVM via `sbx exec`.
func (r *DockerSBXRunner) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	if len(req.Command) == 0 {
		return nil, errors.New("docker-sbx: empty command")
	}
	binPath, err := r.lookPath(r.binary())
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrRunnerUnavailable, DockerSBXInstallHint)
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	workdir := strings.TrimSpace(req.Workdir)
	if workdir == "" {
		workdir = strings.TrimSpace(r.cfg.Workdir)
	}
	guestEnv := r.guestEnv(req.Env)

	r.mu.Lock()
	alreadyCreated := r.created
	name := r.activeName
	if name == "" {
		if configured := strings.TrimSpace(r.cfg.SandboxName); configured != "" {
			name = configured
		} else {
			name = "uta-sbx-" + randomHex(6)
		}
	}
	r.mu.Unlock()

	if err := validateSBXName(name); err != nil {
		return nil, err
	}

	var args []string
	if !alreadyCreated {
		args = append(args, "run", "--name", name)
		if tpl := strings.TrimSpace(r.cfg.Template); tpl != "" {
			args = append(args, "--template", tpl)
		}
		if workdir != "" {
			args = append(args, "-w", workdir)
		}
		for _, kv := range guestEnv {
			args = append(args, "-e", kv)
		}
		args = append(args, "--")
		args = append(args, req.Command...)
	} else {
		args = append(args, "exec")
		if workdir != "" {
			args = append(args, "-w", workdir)
		}
		for _, kv := range guestEnv {
			args = append(args, "-e", kv)
		}
		args = append(args, name, "--")
		args = append(args, req.Command...)
	}

	res, err := r.runCmd(execCtx, binPath, args, req.Stdin, workdir, r.hostEnv())
	if err != nil {
		return res, fmt.Errorf("docker-sbx: %w", err)
	}

	if !alreadyCreated {
		r.mu.Lock()
		r.activeName = name
		r.created = true
		r.mu.Unlock()
	}
	return res, nil
}

// ActiveSandbox returns the name of the active sbx microVM, or empty if none
// has been started yet.
func (r *DockerSBXRunner) ActiveSandbox() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeName
}

func (r *DockerSBXRunner) Snapshot(_ context.Context, _ SnapshotRequest) (*Snapshot, error) {
	return nil, fmt.Errorf("%w: docker-sbx runner does not support VM snapshots", ErrRunnerUnsupported)
}

func (r *DockerSBXRunner) Restore(_ context.Context, _ string) error {
	return fmt.Errorf("%w: docker-sbx runner does not support VM snapshot restore", ErrRunnerUnsupported)
}

func (r *DockerSBXRunner) Fork(_ context.Context, _, _ string) (string, error) {
	return "", fmt.Errorf("%w: docker-sbx runner does not support VM snapshot forking", ErrRunnerUnsupported)
}

func (r *DockerSBXRunner) Tunnel(_ context.Context, _ int) (string, io.Closer, error) {
	return "", nil, fmt.Errorf("%w: docker-sbx runner does not support remote tunnels", ErrRunnerUnsupported)
}

// Close removes the active sbx microVM via `sbx rm -f <name>` if one was
// started by this runner.
func (r *DockerSBXRunner) Close() error {
	r.mu.Lock()
	name := r.activeName
	created := r.created
	r.activeName = ""
	r.created = false
	r.mu.Unlock()

	if !created || name == "" {
		return nil
	}
	binPath, err := r.lookPath(r.binary())
	if err != nil {
		return fmt.Errorf("docker-sbx close: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := r.runCmd(ctx, binPath, []string{"rm", "-f", name}, nil, "", r.hostEnv())
	if err != nil {
		return fmt.Errorf("docker-sbx rm %s: %w", name, err)
	}
	if res != nil && res.ExitCode != 0 {
		msg := strings.TrimSpace(string(res.Stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(res.Stdout))
		}
		return fmt.Errorf("docker-sbx rm %s exited %d: %s", name, res.ExitCode, msg)
	}
	return nil
}
