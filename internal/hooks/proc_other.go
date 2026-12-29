//go:build windows

package hooks

import "os/exec"

func prepareProcessGroup(cmd *exec.Cmd) {}
