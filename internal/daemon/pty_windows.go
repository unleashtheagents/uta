//go:build windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// PrepareDetachedProcess configures cmd to start in its own detached process
// group on Windows (CREATE_NEW_PROCESS_GROUP) so it survives parent CLI
// disconnection.
func PrepareDetachedProcess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
}

func prepareDetachedCmd(cmd *exec.Cmd) {
	PrepareDetachedProcess(cmd)
}

// processAlive reports whether an OS process with pid is currently active.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(h)

	var exitCode uint32
	if err := windows.GetExitCodeProcess(h, &exitCode); err != nil {
		return false
	}
	const stillActive = 259 // STILL_ACTIVE
	return exitCode == stillActive
}

// stopProcess terminates a child process on Windows and waits briefly for exit.
func stopProcess(proc *os.Process, done <-chan struct{}, grace time.Duration) error {
	if proc == nil {
		return nil
	}
	if err := proc.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	if done != nil {
		if grace <= 0 {
			grace = 3 * time.Second
		}
		select {
		case <-done:
		case <-time.After(grace):
		}
	}
	return nil
}

// stopOrphanPID terminates a detached process survived from a prior daemon.
func stopOrphanPID(pid int, grace time.Duration) error {
	if pid <= 0 || !processAlive(pid) {
		return nil
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	return stopProcess(proc, nil, grace)
}

type controlTransport struct {
	listener   net.Listener
	socketPath string
	actualSock string
	addrFile   string
}

func (t *controlTransport) cleanup() {
	if t == nil {
		return
	}
	if t.listener != nil {
		_ = t.listener.Close()
	}
	if t.addrFile != "" {
		_ = os.Remove(t.addrFile)
	}
}

func listenControl(stateDir string) (*controlTransport, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create daemon state dir: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen loopback control port: %w", err)
	}

	addr := ln.Addr().String()
	addrFile := AddrPath(stateDir)
	if err := writeFileAtomic(addrFile, []byte(addr+"\n"), 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("write daemon addr file: %w", err)
	}

	return &controlTransport{
		listener: ln,
		addrFile: addrFile,
	}, nil
}

func resolveDialTarget(stateDir string) (network, address string, err error) {
	raw, rerr := os.ReadFile(AddrPath(stateDir))
	if rerr != nil {
		return "", "", fmt.Errorf("%w: %v", ErrDaemonNotRunning, rerr)
	}
	addr := strings.TrimSpace(string(raw))
	host, _, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		return "", "", fmt.Errorf("invalid daemon address %q: %w", addr, splitErr)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return "", "", fmt.Errorf("refusing non-loopback daemon address %q", addr)
	}
	return "tcp", addr, nil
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
	return "http://127.0.0.1"
}
