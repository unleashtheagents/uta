//go:build darwin

package daemon

import (
	"os"
	"os/exec"
	"strconv"
	"sync"
)

// NoSleepGuardEnv disables the macOS caffeinate idle-sleep guard when set to
// "1" (handy for CI and unit tests).
const NoSleepGuardEnv = "UTA_DAEMON_NO_SLEEP_GUARD"

// sleepGuard holds a macOS idle-sleep assertion (`caffeinate -i -w <pid>`)
// while at least one session host is actively running, and releases it as soon
// as the last active host exits. Binding to `-w <pid>` guarantees macOS also
// drops the assertion automatically if the daemon terminates unexpectedly.
type sleepGuard struct {
	mu      sync.Mutex
	enabled bool
	count   int
	cmd     *exec.Cmd
	// startFn allows unit tests to intercept process launching cleanly.
	startFn func(pid int) (*exec.Cmd, error)
}

func newSleepGuard(enabled bool) *sleepGuard {
	return newSleepGuardWithStarter(enabled, defaultStartCaffeinate)
}

func newSleepGuardWithStarter(enabled bool, startFn func(pid int) (*exec.Cmd, error)) *sleepGuard {
	if os.Getenv(NoSleepGuardEnv) == "1" {
		enabled = false
	}
	if startFn == nil {
		startFn = defaultStartCaffeinate
	}
	return &sleepGuard{
		enabled: enabled,
		startFn: startFn,
	}
}

func defaultStartCaffeinate(pid int) (*exec.Cmd, error) {
	path, err := exec.LookPath("caffeinate")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path, "-i", "-w", strconv.Itoa(pid))
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return cmd, nil
}

// Acquire increments the active-host reference count and starts caffeinate
// when transitioning from 0 to 1.
func (g *sleepGuard) Acquire() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.count++
	if !g.enabled || g.cmd != nil {
		return
	}
	if g.startFn == nil {
		return
	}
	cmd, err := g.startFn(os.Getpid())
	if err == nil && cmd != nil {
		g.cmd = cmd
	}
}

// Release decrements the active-host reference count and stops caffeinate when
// the last active host exits.
func (g *sleepGuard) Release() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.count > 0 {
		g.count--
	}
	if g.count == 0 {
		g.stopLocked()
	}
}

// Close unconditionally stops any active sleep assertion.
func (g *sleepGuard) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.count = 0
	g.stopLocked()
}

func (g *sleepGuard) stopLocked() {
	if g.cmd == nil {
		return
	}
	if g.cmd.Process != nil {
		_ = g.cmd.Process.Kill()
	}
	g.cmd = nil
}

// Active reports whether an idle-sleep assertion is currently held.
func (g *sleepGuard) Active() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cmd != nil
}

// Count returns the current number of active hosts holding the guard.
func (g *sleepGuard) Count() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.count
}
