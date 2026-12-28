package sandbox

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
		"--unshare-uts",
		"--cap-drop", "ALL",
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
				args = append(args, "--size", "1048576", "--tmpfs", target)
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

func parentOf(p string) string {
	for i := len(p) - 1; i > 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return "/"
}
