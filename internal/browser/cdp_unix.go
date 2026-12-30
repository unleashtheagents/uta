//go:build !windows

package browser

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

func prepareChromeProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func killChromeProcessGroup(pid int, done <-chan struct{}) {
	if pid <= 0 {
		return
	}
	pgid := -pid
	_ = syscall.Kill(pgid, syscall.SIGTERM)

	select {
	case <-done:
	case <-time.After(1 * time.Second):
	}

	if chromeProcessGroupAlive(pid) {
		_ = syscall.Kill(pgid, syscall.SIGKILL)
		deadline := time.Now().Add(500 * time.Millisecond)
		for chromeProcessGroupAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(15 * time.Millisecond)
		}
	}

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
	}
}

func chromeProcessGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
