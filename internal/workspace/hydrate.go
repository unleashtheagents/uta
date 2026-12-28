package workspace

import (
	"os"
	"path/filepath"
	"strings"
)

// DefaultHydrateDirs lists the heavy ignored dependency/build directories
// populated from the main tree into freshly created worktrees when absent.
var DefaultHydrateDirs = []string{
	"node_modules",
	".venv",
	"venv",
	"vendor",
	"target",
}

// HydrateMode reports how a dependency directory was materialized into a
// worktree.
type HydrateMode string

const (
	// HydrateModeSymlink means a zero-copy symlink pointing at the main tree
	// was created.
	HydrateModeSymlink HydrateMode = "symlink"
	// HydrateModeCoW means an atomic kernel Copy-on-Write directory clone was
	// created.
	HydrateModeCoW HydrateMode = "cow"
)

// HydrateEntry describes one dependency directory materialized into a worktree.
type HydrateEntry struct {
	Dir      string      `json:"dir"`
	Mode     HydrateMode `json:"mode"`
	Fallback bool        `json:"fallback,omitempty"`
}

// HydrateResult summarizes what HydrateDeps materialized into a worktree.
type HydrateResult struct {
	Disabled bool           `json:"disabled,omitempty"`
	Hydrated []HydrateEntry `json:"hydrated,omitempty"`
	Skipped  []SkipEntry    `json:"skipped,omitempty"`
}

// HydrateOptions configures HydrateDeps.
type HydrateOptions struct {
	// CoW requests atomic kernel Copy-on-Write directory clones instead of
	// symlinks, falling back cleanly to symlinks when the filesystem does not
	// support reflinks. When false, UTA_ISOLATION_COW in Env or the process
	// environment is still honored.
	CoW bool
	// Dirs overrides DefaultHydrateDirs when non-empty. Entries must be safe
	// relative paths (no "..", absolute paths, or ".git").
	Dirs []string
	// Env supplies per-run KEY=VALUE overrides consulted for
	// UTA_ISOLATION_HYDRATE_DEPS and UTA_ISOLATION_COW.
	Env []string
	// cloner overrides cowClonerFunc in unit tests.
	cloner func(src, tmpDst string) error
}

// HydrateDeps populates wsDir with heavy ignored dependency/build directories
// (DefaultHydrateDirs: node_modules, .venv, venv, vendor, target) present in
// mainRoot when absent in wsDir:
//   - Default: fast zero-copy symlinks.
//   - When opts.CoW is true (or UTA_ISOLATION_COW=1): atomic Copy-on-Write
//     directory clones (APFS unix.Clonefile on darwin, 15s-timeout
//     `cp -R --reflink=always` on Linux Btrfs/XFS), falling back cleanly to
//     symlinks when the filesystem does not support reflinks.
//
// Hydration is disabled when UTA_ISOLATION_HYDRATE_DEPS=0/off/false/no is set
// in opts.Env or the process environment. Call before MarkBaseline so
// Integrate treats hydrated directories as pre-existing ignored baseline
// entries and never merges them back into mainRoot.
func HydrateDeps(mainRoot, wsDir string, opts HydrateOptions) HydrateResult {
	var res HydrateResult
	if strings.TrimSpace(mainRoot) == "" || strings.TrimSpace(wsDir) == "" {
		return res
	}
	if HydrateDepsDisabledFromEnv(opts.Env) {
		res.Disabled = true
		return res
	}
	mainReal, merr := realPath(mainRoot)
	wsReal, werr := realPath(wsDir)
	if merr != nil || werr != nil || mainReal == wsReal {
		return res
	}

	dirs := opts.Dirs
	if len(dirs) == 0 {
		dirs = DefaultHydrateDirs
	}
	cow := opts.CoW || CoWEnabledFromEnv(opts.Env)
	cloner := opts.cloner
	if cloner == nil {
		cloner = cowClonerFunc
	}

	cleanMain := filepath.Clean(mainRoot)
	cleanWS := filepath.Clean(wsDir)
	seen := make(map[string]bool, len(dirs))

	for _, rawDir := range dirs {
		dep := strings.ReplaceAll(strings.TrimSpace(rawDir), "\\", "/")
		dep = strings.TrimSuffix(dep, "/")
		dep = strings.TrimPrefix(dep, "./")
		if reason := validateRelativePattern(dep); reason != "" {
			res.Skipped = append(res.Skipped, SkipEntry{Path: rawDir, Reason: reason})
			continue
		}
		if seen[dep] {
			continue
		}
		seen[dep] = true

		src := filepath.Join(cleanMain, filepath.FromSlash(dep))
		if !isWithin(src, cleanMain) {
			res.Skipped = append(res.Skipped, SkipEntry{Path: dep, Reason: "source path escapes main root"})
			continue
		}
		st, err := os.Stat(src)
		if err != nil || !st.IsDir() {
			continue
		}

		dst := filepath.Join(cleanWS, filepath.FromSlash(dep))
		if !isWithin(dst, cleanWS) {
			res.Skipped = append(res.Skipped, SkipEntry{Path: dep, Reason: "destination escapes worktree root"})
			continue
		}
		if _, derr := os.Lstat(dst); derr == nil {
			res.Skipped = append(res.Skipped, SkipEntry{Path: dep, Reason: "destination already exists"})
			continue
		}
		if strings.Contains(dep, "/") {
			if perr := ensureSafeDestParents(wsReal, dep); perr != nil {
				res.Skipped = append(res.Skipped, SkipEntry{Path: dep, Reason: perr.Error()})
				continue
			}
		}

		entry, skipReason := hydrateSingleDep(src, dst, dep, cow, cloner)
		if skipReason != "" {
			res.Skipped = append(res.Skipped, SkipEntry{Path: dep, Reason: skipReason})
			continue
		}
		res.Hydrated = append(res.Hydrated, entry)
	}
	return res
}

func hydrateSingleDep(src, dst, dep string, cow bool, cloner func(src, tmpDst string) error) (HydrateEntry, string) {
	if cow {
		if lst, err := os.Lstat(src); err == nil && lst.IsDir() {
			if cloneDirCoWAtomic(src, dst, cloner) == nil {
				return HydrateEntry{Dir: dep, Mode: HydrateModeCoW}, ""
			}
		}
		if err := os.Symlink(src, dst); err != nil {
			return HydrateEntry{}, err.Error()
		}
		return HydrateEntry{Dir: dep, Mode: HydrateModeSymlink, Fallback: true}, ""
	}
	if err := os.Symlink(src, dst); err != nil {
		return HydrateEntry{}, err.Error()
	}
	return HydrateEntry{Dir: dep, Mode: HydrateModeSymlink}, ""
}
