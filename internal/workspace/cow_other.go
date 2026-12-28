//go:build !darwin

package workspace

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
		ctx, cancel := context.WithTimeout(context.Background(), DefaultCoWCloneTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "cp", "-R", "--reflink=always", src, tmpDst)
		if out, err := cmd.CombinedOutput(); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("cp -R --reflink=always timed out after %s: %w", DefaultCoWCloneTimeout, ctx.Err())
			}
			msg := strings.TrimSpace(string(out))
			lower := strings.ToLower(msg)
			if strings.Contains(lower, "not supported") ||
				strings.Contains(lower, "cross-device") ||
				strings.Contains(lower, "failed to clone") {
				return fmt.Errorf("cp -R --reflink=always: %w: %w (%s)", ErrCoWUnsupported, err, msg)
			}
			return fmt.Errorf("cp -R --reflink=always: %w (%s)", err, msg)
		}
		return nil
	default:
		return ErrCoWUnsupported
	}
}
