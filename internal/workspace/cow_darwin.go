//go:build darwin

package workspace

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func runOSCoWClone(src, tmpDst string) error {
	// APFS clonefile(2) directory clone: single syscall, near-instant metadata
	// copy, zero extra blocks (avoids subprocess fork/exec of `cp -cR`).
	if err := unix.Clonefile(src, tmpDst, 0); err != nil {
		if isClonefileUnsupported(err) {
			return fmt.Errorf("clonefile: %w: %w", ErrCoWUnsupported, err)
		}
		return fmt.Errorf("clonefile: %w", err)
	}
	return nil
}

func isClonefileUnsupported(err error) bool {
	return errors.Is(err, unix.EXDEV) ||
		errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.EINVAL)
}
