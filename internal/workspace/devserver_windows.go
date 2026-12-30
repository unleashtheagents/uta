//go:build windows

package workspace

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// prepareDevServerProcessGroup places cmd in its own Windows process group.
func prepareDevServerProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
}

// killDevServerProcessGroup terminates pid and its entire child process tree
// on Windows via taskkill /T /F, falling back to os.Process.Kill.
func killDevServerProcessGroup(pid int, grace time.Duration, done <-chan struct{}) error {
	if pid <= 0 {
		return nil
	}
	if grace <= 0 {
		grace = 1500 * time.Millisecond
	}

	if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run(); err != nil {
		if p, ferr := os.FindProcess(pid); ferr == nil {
			_ = p.Kill()
			_ = p.Release()
		}
	}

	if done != nil {
		select {
		case <-done:
		case <-time.After(grace):
		}
	}
	return nil
}
