package workspace

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// ErrCoWUnsupported reports that copy-on-write reflink cloning is not supported
// by the current OS or filesystem (e.g., ext4, tmpfs, cross-device mount, or
// Windows).
var ErrCoWUnsupported = errors.New("workspace: copy-on-write reflink clone unsupported on this filesystem")

// DefaultCoWCloneTimeout bounds subprocess-based CoW clones (Linux
// `cp -R --reflink=always`) so a stalled or slow filesystem can never wedge
// workspace hydration.
const DefaultCoWCloneTimeout = 15 * time.Second

// cowClonerFunc executes the OS-specific Copy-on-Write recursive clone from src
// into tmpDst. Tests may override this variable via a localized helper to
// verify clean fallback when a filesystem rejects reflinks partway through.
var cowClonerFunc = runOSCoWClone

// CloneDirCoW atomically clones directory src to dst using kernel-level
// Copy-on-Write reflinks (APFS unix.Clonefile on darwin; 15s-timeout
// `cp -R --reflink=always` on Linux Btrfs/XFS). On any error (including
// unsupported filesystems), any partial temporary tree is cleaned up and dst
// is left untouched.
func CloneDirCoW(src, dst string) error {
	return cloneDirCoWWith(src, dst, cowClonerFunc)
}

func cloneDirCoWWith(src, dst string, cloner func(src, tmpDst string) error) error {
	if strings.TrimSpace(src) == "" || strings.TrimSpace(dst) == "" {
		return errors.New("workspace: clone src and dst are required")
	}
	lst, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("workspace: stat clone source %s: %w", src, err)
	}
	if !lst.IsDir() {
		return fmt.Errorf("workspace: clone source %s is not a directory", src)
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("workspace: clone destination %s already exists", dst)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("workspace: stat clone destination %s: %w", dst, err)
	}
	return cloneDirCoWAtomic(src, dst, cloner)
}

func cloneDirCoWAtomic(src, dst string, cloner func(src, tmpDst string) error) error {
	if cloner == nil {
		cloner = cowClonerFunc
	}
	tmpDst := dst + ".uta-cow-tmp"
	_ = os.RemoveAll(tmpDst)
	if err := cloner(src, tmpDst); err != nil {
		// GNU cp --reflink=always may create the top-level directory before
		// failing on the first regular file; remove any partial tree so any
		// subsequent symlink fallback succeeds cleanly.
		_ = os.RemoveAll(tmpDst)
		return err
	}
	if err := os.Rename(tmpDst, dst); err != nil {
		_ = os.RemoveAll(tmpDst)
		return err
	}
	return nil
}

// CoWEnabledFromEnv reports whether Copy-on-Write dependency cloning is
// enabled via UTA_ISOLATION_COW (1/true/on/yes) in env (taking precedence over
// the process environment).
func CoWEnabledFromEnv(env []string) bool {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], "UTA_ISOLATION_COW="); ok {
			return isTruthyEnv(v)
		}
	}
	return isTruthyEnv(os.Getenv("UTA_ISOLATION_COW"))
}

// HydrateDepsDisabledFromEnv reports whether dependency hydration is
// explicitly disabled via UTA_ISOLATION_HYDRATE_DEPS (0/false/off/no) in env
// (taking precedence over the process environment).
func HydrateDepsDisabledFromEnv(env []string) bool {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], "UTA_ISOLATION_HYDRATE_DEPS="); ok {
			return isFalsyEnv(v)
		}
	}
	return isFalsyEnv(os.Getenv("UTA_ISOLATION_HYDRATE_DEPS"))
}

func isTruthyEnv(v string) bool {
	v = strings.TrimSpace(v)
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on") || strings.EqualFold(v, "yes")
}

func isFalsyEnv(v string) bool {
	v = strings.TrimSpace(v)
	return v == "0" || strings.EqualFold(v, "false") || strings.EqualFold(v, "off") || strings.EqualFold(v, "no")
}
