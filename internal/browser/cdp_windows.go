//go:build windows

package browser

import (
	"os"
	"os/exec"
	"strconv"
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
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
}

func killChromeProcessGroup(pid int, done <-chan struct{}) {
	if pid <= 0 {
		return
	}
	if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run(); err != nil {
		if p, ferr := os.FindProcess(pid); ferr == nil {
			_ = p.Kill()
			_ = p.Release()
		}
	}
	select {
	case <-done:
	case <-time.After(1 * time.Second):
	}
}

func chromeProcessGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = p.Release()
	return true
}
