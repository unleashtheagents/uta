package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"time"
)

// LocalRunner executes commands locally through sandbox.Current() (or an
// explicitly supplied *Sandbox) with secret-scrubbed environment variables.
// Hardware VM operations (Snapshot, Restore, Fork, Tunnel) return
// ErrRunnerUnsupported.
type LocalRunner struct {
	// Sandbox overrides sandbox.Current() when non-nil (useful in tests).
	Sandbox *Sandbox
	// AllowEnv lists env var names or globs explicitly permitted past secret
	// scrubbing when running commands.
	AllowEnv []string
}

// NewLocalRunner returns a LocalRunner backed by sandbox.Current().
func NewLocalRunner() *LocalRunner {
	return &LocalRunner{}
}

func (r *LocalRunner) Name() string { return "local" }

func (r *LocalRunner) Capabilities() RunnerCaps {
	return RunnerCaps{
		HardwareVM:       false,
		Snapshots:        false,
		Forking:          false,
		Tunnels:          false,
		Remote:           false,
		DockerInSandbox:  false,
		WindowsSupported: true,
	}
}

func (r *LocalRunner) activeSandbox() *Sandbox {
	if r != nil && r.Sandbox != nil {
		return r.Sandbox
	}
	return Current()
}

func (r *LocalRunner) Available(_ context.Context) (bool, string) {
	if sb := r.activeSandbox(); sb != nil {
		if be, missing := working(DefaultRules()); missing == nil && be.name != "" {
			return true, fmt.Sprintf("local OS sandbox (%s on %s)", be.name, runtime.GOOS)
		}
		return true, fmt.Sprintf("local execution with env scrubbing (%s)", runtime.GOOS)
	}
	return true, fmt.Sprintf("local execution with env scrubbing (%s)", runtime.GOOS)
}

func (r *LocalRunner) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	if len(req.Command) == 0 {
		return nil, errors.New("local runner: empty command")
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	start := time.Now()
	var (
		cmd *exec.Cmd
		sc  *Command
		err error
	)

	if sb := r.activeSandbox(); sb != nil {
		if req.Provider != "" {
			sc, err = sb.Provider(execCtx, req.Provider, req.Workdir, req.Env, req.Command...)
		} else {
			sc, err = sb.Command(execCtx, req.Workdir, req.Env, req.Command...)
		}
		if err != nil {
			return nil, fmt.Errorf("local runner: %w", err)
		}
		defer sc.Release()
		cmd = sc.Cmd
	} else {
		cmd = exec.CommandContext(execCtx, req.Command[0], req.Command[1:]...)
		cmd.Dir = req.Workdir
	}

	// Guarantee scrubbed environment even when sandbox is nil or ModeOff.
	// When running a provider CLI under an active sandbox policy, preserve the
	// provider's explicitly allowlisted env.keep rules from default.yaml.
	if sc == nil || sc.policy == nil {
		merged := append(os.Environ(), req.Env...)
		cmd.Env = ScrubRunnerEnv(merged, r.AllowEnv)
	} else if req.Provider == "" {
		cmd.Env = ScrubRunnerEnv(cmd.Env, r.AllowEnv)
	}

	if len(req.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	dur := time.Since(start)
	res := &ExecResult{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		Duration: dur,
	}
	if runErr == nil {
		return res, nil
	}
	if execCtx.Err() != nil {
		res.ExitCode = -1
		return res, execCtx.Err()
	}
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		res.ExitCode = ee.ExitCode()
		return res, nil
	}
	return nil, runErr
}

func (r *LocalRunner) Snapshot(_ context.Context, _ SnapshotRequest) (*Snapshot, error) {
	return nil, fmt.Errorf("%w: local runner does not support VM snapshots", ErrRunnerUnsupported)
}

func (r *LocalRunner) Restore(_ context.Context, _ string) error {
	return fmt.Errorf("%w: local runner does not support VM snapshot restore", ErrRunnerUnsupported)
}

func (r *LocalRunner) Fork(_ context.Context, _, _ string) (string, error) {
	return "", fmt.Errorf("%w: local runner does not support VM snapshot forking", ErrRunnerUnsupported)
}

func (r *LocalRunner) Tunnel(_ context.Context, _ int) (string, io.Closer, error) {
	return "", nil, fmt.Errorf("%w: local runner does not support remote tunnels", ErrRunnerUnsupported)
}

func (r *LocalRunner) Close() error { return nil }
