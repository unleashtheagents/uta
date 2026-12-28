//go:build windows

package mcp

import (
	"os"
	"os/exec"
	"syscall"
)

func setProcGroup(_ *exec.Cmd) {}

func signalProcGroup(cmd *exec.Cmd, _ syscall.Signal) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(os.Interrupt)
}

func killProcGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
