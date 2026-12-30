//go:build !darwin

package daemon

import (
	"os/exec"
	"sync"
)

// NoSleepGuardEnv disables the macOS caffeinate idle-sleep guard when set to
// "1". On non-Darwin platforms the sleep guard is always a no-op stub.
const NoSleepGuardEnv = "UTA_DAEMON_NO_SLEEP_GUARD"

// sleepGuard is a no-op reference-counting stub on Linux and Windows.
type sleepGuard struct {
	mu    sync.Mutex
	count int
}

func newSleepGuard(_ bool) *sleepGuard {
	return &sleepGuard{}
}

func newSleepGuardWithStarter(_ bool, _ func(pid int) (*exec.Cmd, error)) *sleepGuard {
	return &sleepGuard{}
}

// Acquire increments the active host count.
func (g *sleepGuard) Acquire() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.count++
	g.mu.Unlock()
}

// Release decrements the active host count.
func (g *sleepGuard) Release() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.count > 0 {
		g.count--
	}
	g.mu.Unlock()
}

// Close resets the guard count.
func (g *sleepGuard) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.count = 0
	g.mu.Unlock()
}

// Active always returns false on non-Darwin platforms.
func (g *sleepGuard) Active() bool {
	return false
}

// Count returns the current number of active hosts tracked.
func (g *sleepGuard) Count() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.count
}
