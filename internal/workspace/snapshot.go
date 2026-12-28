package workspace

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const snapshotMessage = "uta: workspace snapshot"

// gitFunc is the shape shared by Manager.run and Manager.mainGit.
type gitFunc func(ctx context.Context, dir string, env []string, stdin io.Reader, args ...string) ([]byte, error)

// stageTree stages the whole working tree that dir belongs to into a
// private index — tracked, modified and untracked files, minus what the
// ignore rules and Exclude leave out, plus what Include forces in — and
// returns the resulting tree id and the index file. The repository's own
// index is only read (to reuse its stat cache), never written.
func (m *Manager) stageTree(ctx context.Context, git gitFunc, dir, seedIndex string, dropPaths ...string) (tree, index string, err error) {
	f, err := os.CreateTemp(m.runDir, "index-*")
	if err != nil {
		return "", "", err
	}
	index = f.Name()
	_ = f.Close()
	// git rejects an empty index file, so start from a copy of the seed or
	// from no file at all.
	if cerr := copyFile(seedIndex, index); cerr != nil {
		_ = os.Remove(index)
	}
	env := []string{"GIT_INDEX_FILE=" + index}

	args := []string{"add", "-A", "--", ":/"}
	for _, ex := range m.opts.Exclude {
		if spec := excludeSpec(ex); spec != "" {
			args = append(args, spec)
		}
	}
	if _, err := git(ctx, dir, env, nil, args...); err != nil {
		return "", index, err
	}

	// Remove hydrated dependency paths (e.g., symlinked node_modules or target)
	// from the throwaway index. Trailing-slash .gitignore rules ("node_modules/")
	// do not ignore symlinks, so git add -A stages the symlink entry; dropping
	// it via rm --cached avoids git add's literal-exclude-vs-.gitignore error
	// while keeping hydrated deps out of Integrate.
	var toDrop []string
	for _, p := range dropPaths {
		if p = strings.TrimSpace(p); p != "" {
			toDrop = append(toDrop, p)
		}
	}
	if len(toDrop) > 0 {
		rmArgs := append([]string{"--literal-pathspecs", "rm", "-r", "-f", "--cached", "--ignore-unmatch", "--"}, toDrop...)
		if _, rerr := git(ctx, dir, env, nil, rmArgs...); rerr != nil {
			return "", index, rerr
		}
	}

	var includes []string
	for _, inc := range m.opts.Include {
		if inc = strings.TrimSpace(inc); inc != "" {
			includes = append(includes, inc)
		}
	}
	if len(includes) > 0 {
		// Every path matching an include, whether the pass above staged it,
		// an ignore rule kept it untracked or Exclude skipped it. Staging
		// them by name picks up new files, edits and deletions alike — the
		// pass above cannot, for a path Exclude covers.
		matched, lerr := git(ctx, dir, env, nil, append([]string{"ls-files", "-z", "--cached", "--others", "--"}, includes...)...)
		if lerr != nil {
			return "", index, lerr
		}
		if len(matched) > 0 {
			if _, aerr := git(ctx, dir, env, bytes.NewReader(matched),
				"--literal-pathspecs", "add", "-A", "-f", "--pathspec-from-file=-", "--pathspec-file-nul"); aerr != nil {
				return "", index, aerr
			}
		}
	}

	out, err := git(ctx, dir, env, nil, "write-tree")
	if err != nil {
		return "", index, err
	}
	return strings.TrimSpace(string(out)), index, nil
}

// excludeSpec turns an operator-supplied pathspec into an excluding one.
func excludeSpec(p string) string {
	p = strings.TrimSpace(p)
	switch {
	case p == "":
		return ""
	case strings.HasPrefix(p, ":(exclude") || strings.HasPrefix(p, ":!") || strings.HasPrefix(p, ":^"):
		return p
	case strings.HasPrefix(p, ":("):
		return ":(exclude," + p[2:]
	case strings.HasPrefix(p, ":/"):
		return ":(exclude,top)" + p[2:]
	}
	return ":(exclude)" + p
}

// snapshotMain captures the main tree as a commit and returns its id. A
// clean tree at HEAD is represented by HEAD itself; anything else becomes
// an unreferenced commit on top of it.
func (m *Manager) snapshotMain(ctx context.Context) (string, error) {
	// Seed the private index from the previous snapshot's when there is
	// one, so git re-reads only the files that changed since; otherwise
	// from the repository's own index.
	cache := m.snapshotIndex()
	seed := cache
	if _, err := os.Stat(cache); err != nil && m.gitDir == "" {
		seed = ""
		if out, rerr := m.run(ctx, m.top, nil, nil, "rev-parse", "--git-path", "index"); rerr == nil {
			seed = absFrom(m.top, strings.TrimSpace(string(out)))
		}
	}
	tree, index, err := m.stageTree(ctx, m.mainGit, m.root, seed)
	if err != nil {
		if index != "" {
			_ = os.Remove(index)
		}
		return "", fmt.Errorf("workspace: snapshot %s: %w", m.root, err)
	}
	if rerr := os.Rename(index, cache); rerr != nil {
		_ = os.Remove(index)
	}

	commitArgs := []string{"commit-tree", tree, "-m", snapshotMessage}
	if m.gitDir == "" {
		if out, herr := m.run(ctx, m.top, nil, nil, "rev-parse", "-q", "--verify", "HEAD^{commit}"); herr == nil {
			head := strings.TrimSpace(string(out))
			if tout, terr := m.run(ctx, m.top, nil, nil, "rev-parse", "HEAD^{tree}"); terr == nil && strings.TrimSpace(string(tout)) == tree {
				return head, nil
			}
			commitArgs = []string{"commit-tree", tree, "-p", head, "-m", snapshotMessage}
		}
	}
	out, err := m.mainGit(ctx, m.top, nil, nil, commitArgs...)
	if err != nil {
		return "", fmt.Errorf("workspace: snapshot %s: %w", m.root, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// snapshotIndex is where the index of the latest main-tree snapshot is
// kept between snapshots: in the shadow repository, which outlives the run,
// or in the run directory.
func (m *Manager) snapshotIndex() string {
	if m.gitDir != "" {
		return filepath.Join(m.gitDir, "index")
	}
	return filepath.Join(m.runDir, "index-main")
}

// stageWorkspace stages a workspace's working tree and returns its tree id
// and the private index it was staged in.
func (m *Manager) stageWorkspace(ctx context.Context, ws *Workspace) (tree, index string, err error) {
	seed := ""
	out, err := m.wsGit(ctx, ws.Root, nil, nil, "rev-parse", "--git-path", "index")
	if err != nil {
		return "", "", fmt.Errorf("the checkout is no longer a git worktree (was its .git removed?): %w", err)
	}
	seed = absFrom(ws.Root, strings.TrimSpace(string(out)))
	return m.stageTree(ctx, m.wsGit, ws.Dir, seed, ws.hydratedPaths...)
}

// ignoredPaths lists the untracked, ignored paths in a workspace, relative
// to its top, with whole ignored directories collapsed to one entry. index,
// when set, is the private index to judge "untracked" against.
func (m *Manager) ignoredPaths(ctx context.Context, ws *Workspace, index *string) ([]string, error) {
	var env []string
	if index != nil && *index != "" {
		env = []string{"GIT_INDEX_FILE=" + *index}
	}
	out, err := m.wsGit(ctx, ws.Root, env, nil,
		"ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory", "--no-empty-directory")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return paths, nil
}

// absFrom resolves a path git printed relative to dir.
func absFrom(dir, p string) string {
	if p == "" {
		return ""
	}
	p = filepath.FromSlash(p)
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(dir, p)
}

// copyFile copies src to dst and gives dst the same modification time. git
// compares each index entry's timestamp with the index file's own to decide
// which files it must re-read ("racy git"), so a copy that looked newer
// than its source could hide an edit made right after the source was
// written.
func copyFile(src, dst string) error {
	if src == "" {
		return os.ErrNotExist
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, fi.ModTime(), fi.ModTime())
}
