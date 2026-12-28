package sandbox

import "path/filepath"

// bwrapArgs returns the arguments that make bubblewrap enforce a policy.
// lookup reports whether a path exists and whether it is a directory or a
// symbolic link.
//
// bubblewrap builds a new view of the file system out of mounts. The whole
// system is mounted read-only first; then every path a rule names is
// mounted over it, parents before children, so the deepest rule decides. A
// mount needs something to be mounted on, so a path that does not exist is
// left out. skipped lists the protected ones among those: a command could
// create them. A mount stays on its directory when a directory above it is
// renamed, so unlike on macOS there is nothing to add for that.
func bwrapArgs(p *Policy, lookup func(path string) (exists, dir, link bool)) (args, skipped []string) {
	args = []string{
		// The command dies with uta, cannot push input into the terminal it
		// was started from, and sees no process but its own: a process it
		// can see is one it can signal or attach to.
		"--die-with-parent",
		"--new-session",
		"--unshare-pid",
		"--unshare-ipc",
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
	}
	for _, target := range p.paths() {
		exists, dir, link := lookup(target)
		readable, writable := p.Readable(target), p.Writable(target)
		if !exists || link {
			// A symbolic link cannot be mounted on; the rule for what it
			// points to is a separate path and is applied there.
			if !writable && !link && p.Writable(parentOf(target)) {
				skipped = append(skipped, target)
			}
			continue
		}
		switch {
		case !readable:
			if !p.Readable(parentOf(target)) {
				continue // already out of sight
			}
			if dir {
				args = append(args, "--tmpfs", target)
			} else {
				args = append(args, "--ro-bind", "/dev/null", target)
			}
		case writable:
			args = append(args, "--bind", target, target)
		default:
			args = append(args, "--ro-bind", target, target)
		}
	}
	if p.Network != NetworkFull {
		// A network of its own: a loopback interface that reaches nothing
		// outside the sandbox.
		args = append(args, "--unshare-net")
	}
	args = append(args, "--chdir", p.Workdir)
	return args, skipped
}

// bwrapHoldPlan returns missing (or symlinked) critical protected directories
// and files inside writable existing parents that holdBwrapPaths must
// materialize before invoking bubblewrap so commands cannot create them:
//   - <workdir>/.uta (dir)
//   - {git_common_dir}/hooks and submodule hooks dirs (dir)
//   - {git_dir}/config.worktree and {git_common_dir}/config (file)
func bwrapHoldPlan(p *Policy, lookup func(path string) (exists, dir, link bool)) (dirs, files []string) {
	consider := func(target string, isDir bool) {
		if target == "" || p.Writable(target) {
			return
		}
		parent := parentOf(target)
		if !p.Writable(parent) {
			return
		}
		pExists, pDir, pLink := lookup(parent)
		if !pExists || !pDir || pLink {
			return
		}
		exists, _, link := lookup(target)
		if exists && !link {
			return
		}
		if isDir {
			dirs = appendUnique(dirs, target)
		} else {
			files = appendUnique(files, target)
		}
	}

	if p.Workdir != "" {
		consider(filepath.Join(p.Workdir, ".uta"), true)
	}
	if p.GitCommonDir != "" {
		consider(filepath.Join(p.GitCommonDir, "hooks"), true)
		consider(filepath.Join(p.GitCommonDir, "config"), false)
	}
	if p.GitDir != "" {
		consider(filepath.Join(p.GitDir, "config.worktree"), false)
	}
	for _, target := range p.paths() {
		if p.GitCommonDir == "" && p.GitDir == "" {
			break
		}
		inGit := (p.GitCommonDir != "" && within(target, p.GitCommonDir)) ||
			(p.GitDir != "" && within(target, p.GitDir))
		if !inGit {
			continue
		}
		switch filepath.Base(target) {
		case "hooks":
			consider(target, true)
		case "config", "config.worktree":
			consider(target, false)
		}
	}
	return dirs, files
}

// holdBwrapPaths secures <workdir>/.uta and any missing critical git
// protected paths (such as {git_common_dir}/hooks and {git_dir}/config.worktree)
// with temporary read-only placeholders so bubblewrap can bind-mount them.
func holdBwrapPaths(p *Policy) (func(), error) {
	var releases []func()
	rollback := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}

	utaDir := filepath.Join(p.Workdir, ".uta")
	rel, err := holdDir(utaDir)
	if err != nil {
		return nil, err
	}
	releases = append(releases, rel)

	dirs, files := bwrapHoldPlan(p, lookupPath)
	for _, d := range dirs {
		if d == utaDir {
			continue
		}
		r, err := holdDir(d)
		if err != nil {
			rollback()
			return nil, err
		}
		releases = append(releases, r)
	}
	for _, f := range files {
		r, err := holdFile(f)
		if err != nil {
			rollback()
			return nil, err
		}
		releases = append(releases, r)
	}
	return rollback, nil
}

// bwrapUnprotected returns protected paths that bubblewrap cannot mount
// because they do not exist yet and are not automatically held by
// holdBwrapPaths.
func bwrapUnprotected(p *Policy, lookup func(path string) (exists, dir, link bool)) []string {
	_, skipped := bwrapArgs(p, lookup)
	if len(skipped) == 0 {
		return nil
	}
	dirs, files := bwrapHoldPlan(p, lookup)
	held := make(map[string]bool, len(dirs)+len(files))
	for _, d := range dirs {
		held[d] = true
	}
	for _, f := range files {
		held[f] = true
	}
	var out []string
	for _, target := range skipped {
		if !held[target] {
			out = append(out, target)
		}
	}
	return out
}

func parentOf(p string) string {
	for i := len(p) - 1; i > 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return "/"
}
