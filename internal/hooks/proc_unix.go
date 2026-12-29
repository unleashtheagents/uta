//go:build !windows

package hooks

import (
	"os/exec"
	"syscall"
	"time"
)

func prepareProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if !cmd.SysProcAttr.Setsid {
		cmd.SysProcAttr.Setpgid = true
	}
	if cmd.Cancel == nil {
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			pgid := -cmd.Process.Pid
			err := syscall.Kill(pgid, syscall.SIGTERM)
			go func() {
				time.Sleep(1500 * time.Millisecond)
				_ = syscall.Kill(pgid, syscall.SIGKILL)
			}()
			return err
		}
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 2 * time.Second
	}
}
