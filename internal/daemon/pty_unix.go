//go:build !windows

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// maxUnixSocketPathLen keeps sun_path safely below macOS (104) and Linux (108)
// kernel limits when a stateDir is deeply nested (e.g. long test temp paths).
const maxUnixSocketPathLen = 96

// PrepareDetachedProcess configures cmd to start in its own detached session
// and process group (Setsid: true) so it survives parent CLI disconnection or
// terminal hangup.
func PrepareDetachedProcess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}

func prepareDetachedCmd(cmd *exec.Cmd) {
	PrepareDetachedProcess(cmd)
}

// processAlive reports whether an OS process with pid currently exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

// stopProcess gracefully terminates a detached child process group (SIGTERM to
// -pid, escalating to SIGKILL after grace if done has not closed).
func stopProcess(proc *os.Process, done <-chan struct{}, grace time.Duration) error {
	if proc == nil {
		return nil
	}
	if grace <= 0 {
		grace = 3 * time.Second
	}
	pid := proc.Pid
	if pid <= 0 {
		return nil
	}

	// Because the child was started with Setsid: true, pgid == pid.
	err := syscall.Kill(-pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		// Fall back to direct signal in case the group already collapsed.
		err = proc.Signal(syscall.SIGTERM)
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return nil
		}
	}

	if done != nil {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-done:
			return nil
		case <-timer.C:
		}
	}

	// Escalate to SIGKILL for the entire detached process group.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = proc.Kill()
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// stopOrphanPID terminates a detached process group survived from a prior
// daemon instance when no *os.Process handle is held.
func stopOrphanPID(pid int, grace time.Duration) error {
	if pid <= 0 || !processAlive(pid) {
		return nil
	}
	if grace <= 0 {
		grace = 2 * time.Second
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	return nil
}

type controlTransport struct {
	listener   net.Listener
	socketPath string // logical <stateDir>/daemon.sock
	actualSock string // actual bound unix socket path
	addrFile   string // set only when short-path fallback was used
}

func (t *controlTransport) cleanup() {
	if t == nil {
		return
	}
	if t.listener != nil {
		_ = t.listener.Close()
	}
	if t.actualSock != "" {
		_ = os.Remove(t.actualSock)
	}
	if t.socketPath != "" && t.socketPath != t.actualSock {
		_ = os.Remove(t.socketPath)
	}
	if t.addrFile != "" {
		_ = os.Remove(t.addrFile)
	}
}

func listenControl(stateDir string) (*controlTransport, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create daemon state dir: %w", err)
	}

	sockPath := SocketPath(stateDir)
	actualSock := sockPath
	addrFile := ""

	if len(sockPath) > maxUnixSocketPathLen {
		sum := sha256.Sum256([]byte(sockPath))
		shortName := "uta-d-" + hex.EncodeToString(sum[:8]) + ".sock"
		tmpDir := os.TempDir()
		candidate := filepath.Join(tmpDir, shortName)
		if len(candidate) > maxUnixSocketPathLen {
			candidate = filepath.Join("/tmp", shortName)
		}
		actualSock = candidate
		addrFile = AddrPath(stateDir)
	}

	// Remove stale socket/symlink artifacts before binding.
	_ = os.Remove(actualSock)
	if actualSock != sockPath {
		_ = os.Remove(sockPath)
	}

	ln, err := net.Listen("unix", actualSock)
	if err != nil {
		return nil, fmt.Errorf("listen unix socket %s: %w", actualSock, err)
	}
	if err := os.Chmod(actualSock, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(actualSock)
		return nil, fmt.Errorf("chmod daemon socket 0600: %w", err)
	}

	if addrFile != "" {
		if err := writeFileAtomic(addrFile, []byte("unix:"+actualSock+"\n"), 0o600); err != nil {
			_ = ln.Close()
			_ = os.Remove(actualSock)
			return nil, fmt.Errorf("write daemon addr file: %w", err)
		}
		// Best-effort symlink at <stateDir>/daemon.sock so path checks see it.
		_ = os.Symlink(actualSock, sockPath)
	}

	return &controlTransport{
		listener:   ln,
		socketPath: sockPath,
		actualSock: actualSock,
		addrFile:   addrFile,
	}, nil
}

func resolveDialTarget(stateDir string) (network, address string, err error) {
	if raw, rerr := os.ReadFile(AddrPath(stateDir)); rerr == nil {
		line := strings.TrimSpace(string(raw))
		if strings.HasPrefix(line, "unix:") {
			target := strings.TrimPrefix(line, "unix:")
			if target != "" {
				if _, serr := os.Stat(target); serr == nil {
					return "unix", target, nil
				}
			}
		}
	}

	sockPath := SocketPath(stateDir)
	if _, serr := os.Stat(sockPath); serr != nil {
		return "", "", fmt.Errorf("%w: %v", ErrDaemonNotRunning, serr)
	}
	return "unix", sockPath, nil
}

func dialControl(ctx context.Context, stateDir string) (net.Conn, error) {
	network, address, err := resolveDialTarget(stateDir)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	return d.DialContext(ctx, network, address)
}

func controlBaseURL() string {
	return "http://uta-daemon.local"
}
