package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Status says what integration did to a path in the main tree.
type Status string

const (
	Added    Status = "added"
	Modified Status = "modified"
	Deleted  Status = "deleted"
)

// Change is one path a workspace changed in the main tree.
type Change struct {
	// Path is slash-separated and relative to Manager.Top.
	Path   string `json:"path"`
	Status Status `json:"status"`
	// Merged is true when the main tree had changed the file too and the
	// two versions were combined by a three-way merge.
	Merged bool `json:"merged,omitempty"`
}

// Result reports what Integrate did.
type Result struct {
	Changes []Change
	// Skipped lists changed paths that cannot be carried over (nested
	// repositories).
	Skipped []string
	// LeftBehind lists ignored paths the subtask created. They stay in the
	// workspace and are lost with it unless Options.Include names them.
	LeftBehind []string
}

// FileState is what a path in the main tree held right before Integrate
// changed it.
type FileState struct {
	Path    string // slash-separated, relative to Manager.Top
	Existed bool
	Before  []byte
}

// IntegrateOptions tunes one Integrate call.
type IntegrateOptions struct {
	// BeforeChange, when set, receives every file's prior state just before
	// it is overwritten or removed, so the caller can record an undo point.
	BeforeChange func(FileState)
	// RefereeBase maps Top-relative slash paths resolved by an AI Merge Referee
	// to the exact main-tree bytes the referee merged against. Under the
	// integration lock, if main still holds those exact bytes, Integrate accepts
	// the workspace's merged file directly (firing BeforeChange and preserving
	// permissions) instead of re-running a 3-way merge against stale ws.Base.
	RefereeBase map[string][]byte
}

// Conflict is one path that could not be integrated.
type Conflict struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ConflictError is returned by Integrate when the main tree changed, since
// the workspace was created, in a way that cannot be reconciled with what
// the subtask did. Nothing was written.
type ConflictError struct {
	Conflicts []Conflict
}

func (e *ConflictError) Error() string {
	parts := make([]string, 0, len(e.Conflicts))
	for i, c := range e.Conflicts {
		if i == 5 {
			parts = append(parts, fmt.Sprintf("and %d more", len(e.Conflicts)-i))
			break
		}
		parts = append(parts, c.Path+" ("+c.Reason+")")
	}
	return fmt.Sprintf("%d path(s) conflict with changes made to the main tree meanwhile: %s",
		len(e.Conflicts), strings.Join(parts, "; "))
}

// Paths lists the conflicting paths.
func (e *ConflictError) Paths() []string {
	out := make([]string, len(e.Conflicts))
	for i, c := range e.Conflicts {
		out[i] = c.Path
	}
	return out
}

// git file modes as they appear in a raw diff.
const (
	modeNone    = "000000"
	modeExec    = "100755"
	modeSymlink = "120000"
	modeGitlink = "160000"
)

// diffEntry is one path that differs between the snapshot and the
// workspace.
type diffEntry struct {
	path             string // slash-separated, relative to the top
	oldMode, newMode string
	oldSha, newSha   string
}

// mainState is what the main tree holds at a path right now.
type mainState struct {
	exists  bool
	dir     bool
	symlink bool
	exec    bool
	perm    os.FileMode
	sha     string // regular files: the blob id git would store for it
	target  string // symlinks
}

// step is one change to make in the main tree.
type step struct {
	path      string
	status    Status
	remove    bool
	merged    bool
	chmodOnly bool
	symlink   bool
	target    string
	fromWS    bool   // content comes from the workspace's file
	data      []byte // content when not copied from the workspace
	exec      bool
	main      mainState
}

// Integrate merges what the workspace changed, relative to its snapshot,
// into the main tree. It returns a *ConflictError — and writes nothing —
// when a path cannot be reconciled with what the main tree holds now.
func (m *Manager) Integrate(ctx context.Context, ws *Workspace, opts IntegrateOptions) (*Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	theirTree, index, err := m.stageWorkspace(ctx, ws)
	if index != "" {
		defer os.Remove(index)
	}
	if err != nil {
		return nil, fmt.Errorf("workspace: read %s: %w", ws.Name, err)
	}
	out, err := m.wsGit(ctx, ws.Root, nil, nil, "rev-parse", ws.Base+"^{tree}")
	if err != nil {
		return nil, fmt.Errorf("workspace: read %s: %w", ws.Name, err)
	}
	baseTree := strings.TrimSpace(string(out))

	res := &Result{}
	if baseTree != theirTree {
		entries, derr := m.diffTrees(ctx, ws, baseTree, theirTree)
		if derr != nil {
			return nil, fmt.Errorf("workspace: diff %s: %w", ws.Name, derr)
		}
		steps, conflicts, skipped, perr := m.plan(ctx, ws, entries, opts.RefereeBase)
		if perr != nil {
			return nil, fmt.Errorf("workspace: integrate %s: %w", ws.Name, perr)
		}
		res.Skipped = skipped
		if len(conflicts) > 0 {
			return nil, &ConflictError{Conflicts: conflicts}
		}
		changes, aerr := m.apply(ws, steps, opts)
		res.Changes = changes
		if aerr != nil {
			return res, fmt.Errorf("workspace: integrate %s: %w", ws.Name, aerr)
		}
	}

	if ignored, ierr := m.ignoredPaths(ctx, ws, &index); ierr == nil {
		for _, p := range ignored {
			if ws.ignoredBaseline[p] {
				continue
			}
			if len(res.LeftBehind) == 20 {
				res.LeftBehind = append(res.LeftBehind, "...")
				break
			}
			res.LeftBehind = append(res.LeftBehind, p)
		}
	}
	return res, nil
}

// diffTrees lists the paths that differ between two trees.
func (m *Manager) diffTrees(ctx context.Context, ws *Workspace, a, b string) ([]diffEntry, error) {
	out, err := m.wsGit(ctx, ws.Root, nil, nil, "diff-tree", "-r", "-z", "--no-renames", "--raw", "--no-abbrev", a, b)
	if err != nil {
		return nil, err
	}
	// Records look like ":100644 100644 <old> <new> M\0<path>\0".
	tokens := strings.Split(string(out), "\x00")
	var entries []diffEntry
	for i := 0; i+1 < len(tokens); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(tokens[i], ":"))
		if len(meta) < 5 {
			return nil, fmt.Errorf("unexpected diff record %q", tokens[i])
		}
		entries = append(entries, diffEntry{
			path: tokens[i+1], oldMode: meta[0], newMode: meta[1], oldSha: meta[2], newSha: meta[3],
		})
	}
	return entries, nil
}

// plan decides, for every changed path, what to do in the main tree. It
// writes nothing.
func (m *Manager) plan(ctx context.Context, ws *Workspace, entries []diffEntry, refereeBase map[string][]byte) (steps []step, conflicts []Conflict, skipped []string, err error) {
	states := make(map[string]mainState, len(entries))
	var regular []string
	for _, e := range entries {
		st := mainState{}
		fi, lerr := os.Lstat(m.mainPath(e.path))
		switch {
		case lerr == nil:
			st.exists = true
			st.perm = fi.Mode().Perm()
			switch {
			case fi.Mode()&os.ModeSymlink != 0:
				st.symlink = true
				if target, rerr := os.Readlink(m.mainPath(e.path)); rerr == nil {
					st.target = target
				}
			case fi.IsDir():
				st.dir = true
			default:
				st.exec = fi.Mode().Perm()&0o111 != 0
				regular = append(regular, e.path)
			}
		case os.IsNotExist(lerr) || isNotDir(lerr):
			// Missing, or a parent is a file where a directory used to be.
		default:
			return nil, nil, nil, lerr
		}
		states[e.path] = st
	}
	shas, err := m.hashMain(ctx, regular)
	if err != nil {
		return nil, nil, nil, err
	}
	for p, sha := range shas {
		st := states[p]
		st.sha = sha
		states[p] = st
	}

	// same reports whether the main tree's file is the blob (mode, sha).
	same := func(st mainState, mode, sha string) (bool, error) {
		if mode == modeSymlink {
			if !st.symlink {
				return false, nil
			}
			target, berr := m.wsGit(ctx, ws.Root, nil, nil, "cat-file", "blob", sha)
			if berr != nil {
				return false, berr
			}
			return string(target) == st.target, nil
		}
		return !st.symlink && st.sha == sha, nil
	}

	conflict := func(path, reason string) {
		conflicts = append(conflicts, Conflict{Path: path, Reason: reason})
	}
	var dirToFile []step

	for _, e := range entries {
		if e.oldMode == modeGitlink || e.newMode == modeGitlink {
			skipped = append(skipped, e.path)
			continue
		}
		st := states[e.path]
		baseExists := e.oldMode != modeNone
		theirExists := e.newMode != modeNone
		baseExec := e.oldMode == modeExec
		theirExec := e.newMode == modeExec

		mainIsBase, mainIsTheirs := false, false
		if st.exists && !st.dir {
			if baseExists {
				if mainIsBase, err = same(st, e.oldMode, e.oldSha); err != nil {
					return nil, nil, nil, err
				}
			}
			if theirExists {
				if mainIsTheirs, err = same(st, e.newMode, e.newSha); err != nil {
					return nil, nil, nil, err
				}
			}
		}

		// The exec bit follows the subtask when it changed it, the main
		// tree otherwise.
		exec := theirExec
		if st.exists && baseExists && theirExec == baseExec {
			exec = st.exec
		}
		write := step{path: e.path, status: Modified, fromWS: true, exec: exec, main: st}
		if e.newMode == modeSymlink {
			write.fromWS = false
			write.symlink = true
		}

		switch {
		case !theirExists:
			switch {
			case !st.exists || st.dir:
				// Already gone, or replaced by a directory: nothing to remove.
			case mainIsBase:
				steps = append(steps, step{path: e.path, status: Deleted, remove: true, main: st})
			default:
				conflict(e.path, "deleted by the subtask, changed in the main tree")
			}
		case st.dir:
			// The subtask turned a directory into a file. That works when
			// everything in the main tree's directory is going away with
			// this very integration; decided below, once all removals are
			// known.
			if baseExists {
				conflict(e.path, "is a directory in the main tree")
				continue
			}
			write.status = Added
			write.main = mainState{}
			dirToFile = append(dirToFile, write)
		case !st.exists:
			if baseExists {
				conflict(e.path, "changed by the subtask, deleted in the main tree")
				continue
			}
			write.status = Added
			steps = append(steps, write)
		case mainIsTheirs:
			// Same content on both sides; carry an exec-bit change over.
			if !st.symlink && theirExec != baseExec && st.exec != theirExec {
				steps = append(steps, step{path: e.path, status: Modified, chmodOnly: true, exec: theirExec, main: st})
			}
		case mainIsBase:
			steps = append(steps, write)
		case !baseExists:
			conflict(e.path, "added by both the subtask and the main tree")
		case st.symlink || e.oldMode == modeSymlink || e.newMode == modeSymlink:
			conflict(e.path, "changed by both the subtask and the main tree")
		default:
			if expectedMain, ok := refereeBase[e.path]; ok {
				curMain, rerr := os.ReadFile(m.mainPath(e.path))
				if rerr == nil && bytes.Equal(curMain, expectedMain) {
					write.merged = true
					steps = append(steps, write)
					continue
				}
				conflict(e.path, "changed in the main tree while merge referee ran")
				continue
			}
			merged, clean, merr := m.merge3(ctx, ws, e)
			if merr != nil {
				return nil, nil, nil, merr
			}
			if !clean {
				conflict(e.path, "changed by both the subtask and the main tree")
				continue
			}
			write.fromWS = false
			write.data = merged
			write.merged = true
			steps = append(steps, write)
		}
	}

	if len(dirToFile) > 0 {
		removing := make(map[string]bool, len(steps))
		for _, st := range steps {
			if st.remove {
				removing[st.path] = true
			}
		}
		for _, st := range dirToFile {
			if m.dirEmptiedBy(st.path, removing) {
				steps = append(steps, st)
			} else {
				conflict(st.path, "is a directory in the main tree")
			}
		}
	}

	// Symlink targets are read now so apply cannot fail on them halfway, and
	// rejected if they escape the repository or point into protected state dirs.
	for i := range steps {
		if !steps[i].symlink {
			continue
		}
		target, rerr := os.Readlink(filepath.Join(ws.Root, filepath.FromSlash(steps[i].path)))
		if rerr != nil {
			return nil, nil, nil, rerr
		}
		if err := m.validateSymlinkTarget(steps[i].path, target); err != nil {
			return nil, nil, nil, err
		}
		steps[i].target = target
	}
	return steps, conflicts, skipped, nil
}

// validateSymlinkTarget ensures a workspace-created symlink stays within m.top
// and does not point into .git or .uta.
func (m *Manager) validateSymlinkTarget(relPath, target string) error {
	var resolved string
	if filepath.IsAbs(target) {
		resolved = filepath.Clean(target)
	} else {
		linkDir := filepath.Dir(m.mainPath(relPath))
		resolved = filepath.Clean(filepath.Join(linkDir, target))
	}
	if !isWithin(resolved, m.top) {
		return fmt.Errorf("workspace: refusing symlink %q targeting outside repository (%q)", relPath, target)
	}
	rel, err := filepath.Rel(m.top, resolved)
	if err == nil {
		slash := filepath.ToSlash(rel)
		if slash == ".git" || strings.HasPrefix(slash, ".git/") || slash == ".uta" || strings.HasPrefix(slash, ".uta/") {
			return fmt.Errorf("workspace: refusing symlink %q targeting protected path (%q)", relPath, target)
		}
	}
	return nil
}

// hasSymlinkParent reports whether any existing ancestor directory between
// top and target (exclusive of both) is a symbolic link.
func hasSymlinkParent(top, target string) bool {
	rel, err := filepath.Rel(top, target)
	if err != nil || strings.HasPrefix(rel, "..") {
		return true
	}
	parts := strings.Split(filepath.ToSlash(filepath.Dir(rel)), "/")
	cur := top
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			break
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// hashMain returns, for each regular file in the main tree, the blob id git
// would store for it. Going through git keeps line-ending conversion and
// clean filters in the comparison, so an unchanged file always matches the
// snapshot's id.
func (m *Manager) hashMain(ctx context.Context, paths []string) (map[string]string, error) {
	out := make(map[string]string, len(paths))
	const chunk = 100
	for start := 0; start < len(paths); start += chunk {
		end := start + chunk
		if end > len(paths) {
			end = len(paths)
		}
		args := append([]string{"hash-object", "--"}, paths[start:end]...)
		raw, err := m.mainGit(ctx, m.top, nil, nil, args...)
		if err != nil {
			return nil, err
		}
		lines := strings.Fields(string(raw))
		if len(lines) != end-start {
			return nil, fmt.Errorf("hash-object returned %d ids for %d files", len(lines), end-start)
		}
		for i, sha := range lines {
			out[paths[start+i]] = sha
		}
	}
	return out, nil
}

// merge3 combines the main tree's and the workspace's version of a file
// that both changed since the snapshot. clean is false when they overlap.
func (m *Manager) merge3(ctx context.Context, ws *Workspace, e diffEntry) (merged []byte, clean bool, err error) {
	ours, err := os.ReadFile(m.mainPath(e.path))
	if err != nil {
		return nil, false, err
	}
	theirs, err := os.ReadFile(filepath.Join(ws.Root, filepath.FromSlash(e.path)))
	if err != nil {
		return nil, false, err
	}
	// --filters yields the snapshot's version as it sits in a working tree,
	// so all three inputs share line endings.
	base, err := m.wsGit(ctx, ws.Root, nil, nil, "cat-file", "--filters", ws.Base+":"+e.path)
	if err != nil {
		return nil, false, err
	}
	dir, err := os.MkdirTemp(m.runDir, "merge-*")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(dir)
	for name, data := range map[string][]byte{"main": ours, "base": base, "subtask": theirs} {
		if werr := os.WriteFile(filepath.Join(dir, name), data, 0o600); werr != nil {
			return nil, false, werr
		}
	}
	out, err := m.run(ctx, dir, nil, nil, "merge-file", "-p", "main", "base", "subtask")
	if err == nil {
		return out, true, nil
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	// merge-file exits with the number of conflicts, or with an error status
	// for input it cannot merge at all (binary files). Either way the two
	// versions do not combine.
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return nil, false, nil
	}
	return nil, false, err
}

// apply carries the planned steps out. On a failure it puts back what it
// had already changed.
func (m *Manager) apply(ws *Workspace, steps []step, opts IntegrateOptions) ([]Change, error) {
	// Removals go first so a file can turn into a directory and back.
	sort.SliceStable(steps, func(i, j int) bool {
		if steps[i].remove != steps[j].remove {
			return steps[i].remove
		}
		return steps[i].path < steps[j].path
	})

	type undo struct {
		path    string
		existed bool
		before  []byte
		perm    os.FileMode
	}
	var done []undo
	rollback := func() {
		for i := len(done) - 1; i >= 0; i-- {
			u := done[i]
			if u.existed {
				_ = writeFileAtomic(u.path, u.before, u.perm)
			} else {
				_ = os.Remove(u.path)
			}
		}
	}

	var changes []Change
	for _, st := range steps {
		target := m.mainPath(st.path)
		if hasSymlinkParent(m.top, target) {
			rollback()
			return nil, fmt.Errorf("workspace: refusing to write %q through symlinked parent directory", st.path)
		}
		var before []byte
		if st.main.exists && !st.main.symlink {
			data, err := os.ReadFile(target)
			if err != nil {
				rollback()
				return nil, err
			}
			before = data
		}
		if !st.chmodOnly && !st.main.symlink {
			if opts.BeforeChange != nil {
				opts.BeforeChange(FileState{Path: st.path, Existed: st.main.exists, Before: before})
			}
			done = append(done, undo{path: target, existed: st.main.exists, before: before, perm: st.main.perm})
		}

		var err error
		switch {
		case st.remove:
			if err = os.Remove(target); err == nil {
				pruneEmptyDirs(filepath.Dir(target), m.top)
			}
		case st.chmodOnly:
			err = os.Chmod(target, withExec(st.main.perm, st.exec))
		case st.symlink:
			if st.main.exists {
				err = os.Remove(target)
			}
			if err == nil {
				err = os.MkdirAll(filepath.Dir(target), 0o755)
			}
			if err == nil {
				err = os.Symlink(st.target, target)
			}
		default:
			data := st.data
			if st.fromWS {
				data, err = os.ReadFile(filepath.Join(ws.Root, filepath.FromSlash(st.path)))
			}
			if err == nil {
				perm := os.FileMode(0o644)
				if st.main.exists && !st.main.symlink {
					perm = st.main.perm
				}
				if st.main.symlink {
					err = os.Remove(target)
				}
				if err == nil {
					err = writeFileAtomic(target, data, withExec(perm, st.exec))
				}
			}
		}
		if err != nil {
			rollback()
			return nil, fmt.Errorf("%s: %w", st.path, err)
		}
		changes = append(changes, Change{Path: st.path, Status: st.status, Merged: st.merged})
	}
	return changes, nil
}

// dirEmptiedBy reports whether the main tree's directory at rel holds
// nothing but files this integration removes, so that the directory will
// be gone by the time a file is written in its place.
func (m *Manager) dirEmptiedBy(rel string, removing map[string]bool) bool {
	emptied := true
	root := m.mainPath(rel)
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			emptied = false
			return filepath.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		sub, rerr := filepath.Rel(m.top, p)
		if rerr != nil || !removing[filepath.ToSlash(sub)] {
			emptied = false
			return filepath.SkipAll
		}
		return nil
	})
	return emptied
}

func (m *Manager) mainPath(rel string) string {
	return filepath.Join(m.top, filepath.FromSlash(rel))
}

// withExec sets or clears the execute bits, mirroring the read bits.
func withExec(perm os.FileMode, exec bool) os.FileMode {
	if exec {
		return perm | (perm&0o444)>>2
	}
	return perm &^ 0o111
}

// writeFileAtomic writes data next to path and renames it into place, so
// readers never see a half-written file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".uta-merge-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// pruneEmptyDirs removes dir and its parents while they are empty, never
// going above (or removing) stop.
func pruneEmptyDirs(dir, stop string) {
	for dir != stop && isWithin(dir, stop) {
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// isNotDir reports the error a path lookup returns when one of its parents
// is a regular file.
func isNotDir(err error) bool {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return strings.Contains(strings.ToLower(pe.Err.Error()), "not a directory")
	}
	return false
}
