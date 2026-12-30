//go:build !windows

package workspace

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// prepareDevServerProcessGroup isolates cmd in its own process group so
// Stop/StopAll can terminate the shell and all child/grandchild servers
// (node, vite, next, etc.) cleanly without leaking orphans.
func prepareDevServerProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// If the OS sandbox already enabled Setsid, the child leads a new session
	// and process group (pgid == pid); setting Setpgid alongside Setsid fails
	// with EPERM on Unix.
	if !cmd.SysProcAttr.Setsid {
		cmd.SysProcAttr.Setpgid = true
	}
}

// killDevServerProcessGroup sends SIGTERM to the entire process group (-pid),
// waits up to grace for both done and any remaining group members to exit,
// and escalates to SIGKILL on -pid so no orphaned child processes survive.
func killDevServerProcessGroup(pid int, grace time.Duration, done <-chan struct{}) error {
	if pid <= 0 {
		return nil
	}
	if grace <= 0 {
		grace = 1500 * time.Millisecond
	}

	pgid := -pid
	if err := syscall.Kill(pgid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		// Fall back to signaling the leader directly if process group failed.
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}

	deadline := time.NewTimer(grace)
	defer deadline.Stop()

	if done != nil {
		select {
		case <-done:
		case <-deadline.C:
		}
	} else {
		poll := time.NewTicker(25 * time.Millisecond)
		defer poll.Stop()
	waitLoop:
		for processGroupAlive(pid) {
			select {
			case <-deadline.C:
				break waitLoop
			case <-poll.C:
			}
		}
	}

	// Even if the direct shell leader already exited, a backgrounded grandchild
	// in the same process group may still be shutting down or ignoring SIGTERM.
	if processGroupAlive(pid) {
		if err := syscall.Kill(pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		killDeadline := time.Now().Add(500 * time.Millisecond)
		for processGroupAlive(pid) && time.Now().Before(killDeadline) {
			time.Sleep(15 * time.Millisecond)
		}
	}

	if done != nil {
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil
}

func processGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
