//go:build !darwin

package engine

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

func runOSCoWClone(src, tmpDst string) error {
	switch runtime.GOOS {
	case "linux":
		// Btrfs / XFS FICLONE reflink tree clone; fails cleanly on ext4/tmpfs.
		ctx, cancel := context.WithTimeout(context.Background(), cowCloneTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "cp", "-R", "--reflink=always", src, tmpDst)
		if out, err := cmd.CombinedOutput(); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("cp -R --reflink=always timed out after %s: %w", cowCloneTimeout, ctx.Err())
			}
			return fmt.Errorf("cp -R --reflink=always: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	default:
		return errCoWUnsupported
	}
}
