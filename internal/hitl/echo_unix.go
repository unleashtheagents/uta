//go:build !windows

package hitl

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// restoreEchoDuring temporarily re-enables terminal ECHO on r when an outer
// command (uta run / uta shell) has suppressed echo during streaming output,
// so the operator can see what they type at a synchronous HITL prompt.
func restoreEchoDuring(r io.Reader) func() {
	f, ok := r.(*os.File)
	if !ok {
		return func() {}
	}
	fd := int(f.Fd())
	t, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return func() {}
	}
	if t.Lflag&unix.ECHO != 0 {
		return func() {}
	}
	old := *t
	t.Lflag |= unix.ECHO
	if err := unix.IoctlSetTermios(fd, ioctlWriteTermios, t); err != nil {
		return func() {}
	}
	return func() { _ = unix.IoctlSetTermios(fd, ioctlWriteTermios, &old) }
}
