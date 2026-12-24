//go:build windows

package hitl

import "io"

func restoreEchoDuring(io.Reader) func() { return func() {} }
