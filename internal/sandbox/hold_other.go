//go:build !unix

package sandbox

import (
	"errors"
	"os"
	"syscall"
)

// There is no sandbox on this system, so nothing ever asks for these with
// an effect; they exist so the package builds everywhere.

func holdDir(string) (func(), error) {
	return nil, errors.New("not supported on this system")
}

func holdFile(string) (func(), error) {
	return nil, errors.New("not supported on this system")
}

func isolateProcess(attr *syscall.SysProcAttr) *syscall.SysProcAttr { return attr }

func killGroup(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
