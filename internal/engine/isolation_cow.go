package engine

import (
	"errors"
	"os"
	"strings"
	"time"
)

var errCoWUnsupported = errors.New("copy-on-write reflink clone unsupported on this filesystem")

// cowCloneTimeout bounds subprocess-based CoW clones (Linux cp --reflink=always)
// so a stalled or slow filesystem can never wedge workspace hydration.
const cowCloneTimeout = 15 * time.Second

// cowHydrationEnabled reports whether Copy-on-Write dependency cloning is
// enabled for an isolated workspace via UTA_ISOLATION_COW=1 (either in the
// per-run env slice or process environment).
func cowHydrationEnabled(env []string) bool {
	for i := len(env) - 1; i >= 0; i-- {
		kv := env[i]
		if v, ok := strings.CutPrefix(kv, "UTA_ISOLATION_COW="); ok {
			return isTruthyEnv(v)
		}
	}
	return isTruthyEnv(os.Getenv("UTA_ISOLATION_COW"))
}

func isTruthyEnv(v string) bool {
	v = strings.TrimSpace(v)
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on") || strings.EqualFold(v, "yes")
}

// cowClonerFunc executes the OS-specific Copy-on-Write recursive clone from src
// into tmpDst. Tests may override this variable via a localized helper to
// verify clean fallback when a filesystem rejects reflinks partway through.
var cowClonerFunc = runOSCoWClone

// hydrateSingleDepCoWOrSymlink clones src to dst using Copy-on-Write reflinks
// when cow==true and src is a real directory, falling back atomically and
// cleanly to a zero-copy symlink when cow==false or when the underlying
// filesystem does not support reflinks.
func hydrateSingleDepCoWOrSymlink(src, dst string, cow bool, cloner func(src, tmpDst string) error) {
	if cow {
		if lst, err := os.Lstat(src); err == nil && lst.IsDir() {
			if cloneDirCoWAtomic(src, dst, cloner) == nil {
				return
			}
		}
	}
	_ = os.Symlink(src, dst)
}

func cloneDirCoWAtomic(src, dst string, cloner func(src, tmpDst string) error) error {
	if cloner == nil {
		cloner = cowClonerFunc
	}
	tmpDst := dst + ".uta-cow-tmp"
	_ = os.RemoveAll(tmpDst)
	if err := cloner(src, tmpDst); err != nil {
		// GNU cp --reflink=always may create the top-level directory before
		// failing on the first regular file; remove any partial tree so the
		// symlink fallback always succeeds cleanly.
		_ = os.RemoveAll(tmpDst)
		return err
	}
	if err := os.Rename(tmpDst, dst); err != nil {
		_ = os.RemoveAll(tmpDst)
		return err
	}
	return nil
}
