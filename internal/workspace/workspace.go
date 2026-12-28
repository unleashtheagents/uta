// Package workspace gives every parallel subtask its own copy of the working
// directory and merges what it changed back into the original.
//
// The copy is a git worktree. When the working directory already lives in a
// git repository the worktree comes from that repository, so workers see the
// project's real history. Otherwise a private "shadow" repository under
// BaseDir tracks the directory, so plain folders work too. Either way the
// user's own index, branches and HEAD are never touched: snapshots are built
// in a throwaway index and stored as unreferenced commits.
//
// The life of one isolated subtask:
//
//	ws, _ := mgr.Create(ctx, "stats")       // snapshot the main tree, check it out
//	... run the worker and its gate in ws.Dir ...
//	res, err := mgr.Integrate(ctx, ws, ...)  // merge its changes into the main tree
//	mgr.Discard(ctx, ws)
//
// Integrate is all-or-nothing. A path the subtask changed is copied over when
// the main tree still holds the snapshot's version, merged three-way when
// both sides changed it, and reported as a conflict when that merge fails; on
// any conflict nothing is written.
package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options configures a Manager.
type Options struct {
	// Root is the directory the run works on: the main tree that workspaces
	// are copied from and merged back into. Empty means the current
	// directory.
	Root string
	// BaseDir is where workspaces are created. It must lie outside Root.
	BaseDir string
	// RunID names this run's directory under BaseDir (the session id).
	RunID string
	// Exclude lists git pathspecs, relative to Root, that are never copied
	// into a workspace or merged back, on top of what the ignore rules
	// already leave out.
	Exclude []string
	// Include lists git pathspecs, relative to Root, that are carried into a
	// workspace and merged back even though the ignore rules or Exclude
	// would leave them out.
	Include []string
}

// Manager creates, integrates and removes the workspaces of one run. It is
// safe for concurrent use; snapshots, checkouts and integrations are
// serialized so each one sees a consistent main tree.
type Manager struct {
	opts    Options
	git     string
	root    string // absolute, symlink-resolved Options.Root
	top     string // top of the tree being tracked (the repository top, or root)
	prefix  string // root relative to top, slash-separated; "" when equal
	gitDir  string // shadow repository; "" when top is a real git repository
	runDir  string // BaseDir/RunID
	noHooks string // empty directory handed to core.hooksPath

	mu sync.Mutex
}

// Workspace is one isolated checkout.
type Workspace struct {
	// Name is the directory name under the run directory.
	Name string
	// Root is the top of the checkout.
	Root string
	// Dir is the directory inside the checkout that corresponds to the
	// manager's Root. Workers and gates run here.
	Dir string
	// Base is the snapshot commit the checkout started from.
	Base string
	// Bootstrap summarizes what .worktreeinclude (and any opt-in setup command)
	// did when the workspace was created.
	Bootstrap BootstrapResult

	metaPath string
	// ignoredBaseline holds the ignored paths present when MarkBaseline
	// ran, so Integrate can tell which ones the subtask added afterwards.
	ignoredBaseline map[string]bool
	// hydratedPaths holds slash-separated paths relative to Workspace.Dir that
	// HydrateDeps materialized (symlink or CoW clone). Dropped from the
	// throwaway staging index in stageWorkspace so symlinked dep dirs are
	// never staged past trailing-slash .gitignore rules (e.g. "node_modules/")
	// and never merged back.
	hydratedPaths []string
}

// Info describes a workspace on disk, for listing and cleaning up.
type Info struct {
	Name    string    `json:"name"`
	RunID   string    `json:"run_id"`
	Dir     string    `json:"dir"`
	Root    string    `json:"root"`    // the main tree it was copied from
	Top     string    `json:"top"`     // repository top of that tree
	GitDir  string    `json:"git_dir"` // shadow repository, empty for a real one
	Base    string    `json:"base"`
	Created time.Time `json:"created"`
	// PID is the uta process that created the workspace.
	PID int `json:"pid"`
}

// InUse reports whether the run that created the workspace is still going.
func (i Info) InUse() bool { return pidAlive(i.PID) }

const (
	shadowDirName  = ".shadow"
	noHooksDirName = ".nohooks"
	metaSuffix     = ".json"
	minGitMajor    = 2
	minGitMinor    = 25
)

// CheckGit reports whether a usable git binary is on PATH.
func CheckGit(ctx context.Context) error {
	bin, err := exec.LookPath("git")
	if err != nil {
		return errors.New("workspace isolation needs git on PATH")
	}
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return fmt.Errorf("workspace isolation: git version: %w", err)
	}
	major, minor, ok := parseGitVersion(string(out))
	if !ok {
		return nil // unknown format: let the first real command decide
	}
	if major < minGitMajor || (major == minGitMajor && minor < minGitMinor) {
		return fmt.Errorf("workspace isolation needs git %d.%d or newer (found %d.%d)", minGitMajor, minGitMinor, major, minor)
	}
	return nil
}

// parseGitVersion reads "git version 2.54.0 (Apple Git-157)".
func parseGitVersion(s string) (major, minor int, ok bool) {
	fields := strings.Fields(s)
	if len(fields) < 3 {
		return 0, 0, false
	}
	parts := strings.SplitN(fields[2], ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return major, minor, err1 == nil && err2 == nil
}

// Open prepares a Manager for the tree at opts.Root.
func Open(ctx context.Context, opts Options) (*Manager, error) {
	if err := CheckGit(ctx); err != nil {
		return nil, err
	}
	bin, _ := exec.LookPath("git")
	if strings.TrimSpace(opts.BaseDir) == "" {
		return nil, errors.New("workspace: BaseDir is required")
	}
	if strings.TrimSpace(opts.RunID) == "" {
		return nil, errors.New("workspace: RunID is required")
	}
	root := opts.Root
	if strings.TrimSpace(root) == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("workspace: %w", err)
		}
		root = cwd
	}
	root, err := realPath(root)
	if err != nil {
		return nil, fmt.Errorf("workspace: resolve %s: %w", opts.Root, err)
	}
	if st, serr := os.Stat(root); serr != nil || !st.IsDir() {
		return nil, fmt.Errorf("workspace: %s is not a directory", root)
	}
	if err := os.MkdirAll(opts.BaseDir, 0o755); err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}
	baseDir, err := realPath(opts.BaseDir)
	if err != nil {
		return nil, fmt.Errorf("workspace: resolve %s: %w", opts.BaseDir, err)
	}
	if tooBroad(root) {
		return nil, fmt.Errorf("workspace: refusing to snapshot %s (a home or filesystem root directory); run from the project directory", root)
	}
	if isWithin(baseDir, root) {
		return nil, fmt.Errorf("workspace: workspaces directory %s must be outside the working directory %s", baseDir, root)
	}

	m := &Manager{
		opts:    opts,
		git:     bin,
		root:    root,
		runDir:  filepath.Join(baseDir, sanitizeName(opts.RunID)),
		noHooks: filepath.Join(baseDir, noHooksDirName),
	}
	if err := os.MkdirAll(m.noHooks, 0o755); err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}
	if err := os.MkdirAll(m.runDir, 0o755); err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}

	// Use the enclosing repository when there is one that actually tracks
	// this directory; fall back to a shadow repository otherwise.
	if top, ok := m.detectRepo(ctx); ok {
		m.top = top
		rel, rerr := filepath.Rel(top, root)
		if rerr != nil {
			return nil, fmt.Errorf("workspace: %w", rerr)
		}
		if rel != "." {
			m.prefix = filepath.ToSlash(rel)
		}
	} else {
		m.top = root
		m.gitDir = filepath.Join(baseDir, shadowDirName, shadowKey(root)+".git")
		if err := m.initShadow(ctx); err != nil {
			return nil, err
		}
	}
	if isWithin(baseDir, m.top) {
		return nil, fmt.Errorf("workspace: workspaces directory %s must be outside the repository %s", baseDir, m.top)
	}
	return m, nil
}

// detectRepo returns the top of the git repository that tracks root. A
// repository whose top is too broad to snapshot, or that ignores root
// outright, does not count.
func (m *Manager) detectRepo(ctx context.Context) (string, bool) {
	out, err := m.run(ctx, m.root, nil, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", false
	}
	top := strings.TrimSpace(string(out))
	if top == "" {
		return "", false
	}
	top, err = realPath(filepath.FromSlash(top))
	if err != nil || !isWithin(m.root, top) {
		return "", false
	}
	if tooBroad(top) {
		return "", false
	}
	if top != m.root {
		rel, rerr := filepath.Rel(top, m.root)
		if rerr != nil {
			return "", false
		}
		// Exit status 0 means the path is ignored.
		if _, cerr := m.run(ctx, top, nil, nil, "check-ignore", "-q", "--", filepath.ToSlash(rel)); cerr == nil {
			return "", false
		}
	}
	return top, true
}

func (m *Manager) initShadow(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(m.gitDir, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(m.gitDir), 0o755); err != nil {
		return fmt.Errorf("workspace: %w", err)
	}
	if _, err := m.run(ctx, filepath.Dir(m.gitDir), nil, nil, "init", "--bare", "-q", m.gitDir); err != nil {
		return fmt.Errorf("workspace: init shadow repository: %w", err)
	}
	return nil
}

// Root is the main tree, resolved to an absolute path.
func (m *Manager) Root() string { return m.root }

// Top is the directory that Change and FileState paths are relative to: the
// repository top, which equals Root unless Root is a subdirectory of it.
func (m *Manager) Top() string { return m.top }

// Shadow reports whether the manager tracks the tree in a private
// repository because the tree is not in a git repository of its own.
func (m *Manager) Shadow() bool { return m.gitDir != "" }

// Create snapshots the main tree as it is right now — committed, modified
// and untracked files alike — and checks the snapshot out into a new
// workspace. If .worktreeinclude exists at the repository root, matched
// local/gitignored files are safely copied into the new worktree without
// overwriting existing files. No setup commands are executed automatically.
func (m *Manager) Create(ctx context.Context, name string) (*Workspace, error) {
	ws, _, err := m.CreateWithOptions(ctx, name, WorktreeBootstrapOptions{})
	return ws, err
}

// CreateWithOptions creates a workspace like Create, applies .worktreeinclude
// unless opts.DisableInclude is set, hydrates dependency directories when
// opts.HydrateDeps is set (using CoW reflinks when opts.CoW or
// UTA_ISOLATION_COW=1 is enabled), and runs opts.SetupCmd / opts.SetupCmds
// when explicitly provided by the caller. If bootstrap or setup fails after
// checkout, the created workspace (with metadata recorded for cleanup) is
// returned alongside the BootstrapResult and error.
func (m *Manager) CreateWithOptions(ctx context.Context, name string, opts WorktreeBootstrapOptions) (*Workspace, BootstrapResult, error) {
	base, wsName, dir, err := m.reserve(ctx, name)
	if err != nil {
		return nil, BootstrapResult{}, err
	}
	// The checkout runs outside the lock: it only reads the snapshot, so
	// several workspaces can be populated at once.
	if _, err := m.mainGit(ctx, m.top, nil, nil, "worktree", "add", "--detach", dir, base); err != nil {
		_ = os.Remove(dir)
		return nil, BootstrapResult{}, fmt.Errorf("workspace: create %s: %w", wsName, err)
	}
	ws := &Workspace{
		Name:     wsName,
		Root:     dir,
		Dir:      dir,
		Base:     base,
		metaPath: filepath.Join(m.runDir, wsName+metaSuffix),
	}
	if m.prefix != "" {
		ws.Dir = filepath.Join(dir, filepath.FromSlash(m.prefix))
		// The subdirectory holds no tracked file yet: it still has to exist
		// for the worker to start in it.
		if err := os.MkdirAll(ws.Dir, 0o755); err != nil {
			return nil, BootstrapResult{}, fmt.Errorf("workspace: %w", err)
		}
	}
	info := Info{
		Name: wsName, RunID: m.opts.RunID, Dir: dir, Root: m.root, Top: m.top,
		GitDir: m.gitDir, Base: base, Created: time.Now().UTC(), PID: os.Getpid(),
	}
	if data, jerr := json.MarshalIndent(info, "", "  "); jerr == nil {
		_ = os.WriteFile(ws.metaPath, data, 0o644)
	}

	bRes, bErr := ApplyWorktreeIncludeWithOptions(m.top, ws.Root, opts)
	if bErr == nil && m.prefix != "" && !bRes.Found {
		// If Root is a subdirectory of the repository and no repo-root
		// manifest exists, honor a subdirectory .worktreeinclude safely.
		subRes, subErr := ApplyWorktreeIncludeWithOptions(m.root, ws.Dir, opts)
		if subErr != nil {
			ws.Bootstrap = subRes
			return ws, subRes, subErr
		}
		if subRes.Found {
			bRes = subRes
		}
	}
	ws.Bootstrap = bRes
	if bErr != nil {
		return ws, bRes, bErr
	}

	if opts.HydrateDeps {
		hRes := HydrateDeps(m.root, ws.Dir, HydrateOptions{
			CoW:  opts.CoW,
			Dirs: opts.HydrateDirs,
			Env:  opts.Env,
		})
		bRes.Hydrate = &hRes
		ws.Bootstrap = bRes
		for _, entry := range hRes.Hydrated {
			ws.hydratedPaths = append(ws.hydratedPaths, entry.Dir)
		}
	}

	if setupCmds := opts.setupCommands(); len(setupCmds) > 0 {
		setupOpts := opts
		setupOpts.Env = withDefaultEnv(opts.Env, "UTA_MAIN_WORKDIR", m.root)
		for _, command := range setupCmds {
			setupOpts.SetupCmd = command
			sRes, sErr := RunSetupCommandWithOptions(ctx, ws.Dir, setupOpts)
			bRes.Setup = &sRes
			bRes.SetupResults = append(bRes.SetupResults, sRes)
			ws.Bootstrap = bRes
			if sErr != nil {
				return ws, bRes, sErr
			}
		}
	}
	return ws, bRes, nil
}

func withDefaultEnv(env []string, key, value string) []string {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return append([]string(nil), env...)
		}
	}
	out := make([]string, 0, len(env)+1)
	out = append(out, prefix+value)
	out = append(out, env...)
	return out
}

// reserve takes the snapshot and claims an empty directory for the
// workspace, both under the lock so the snapshot never sees a half-applied
// integration and no two workspaces get the same directory.
func (m *Manager) reserve(ctx context.Context, name string) (base, wsName, dir string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", "", "", err
	}
	base, err = m.snapshotMain(ctx)
	if err != nil {
		return "", "", "", err
	}
	wsName, dir = m.uniqueDir(name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", "", "", fmt.Errorf("workspace: %w", err)
	}
	return base, wsName, dir, nil
}

// MarkBaseline records which ignored paths exist in the workspace now, so
// that Integrate reports only the ones the subtask adds later as left
// behind. Call it after setup commands and before the worker starts.
func (m *Manager) MarkBaseline(ctx context.Context, ws *Workspace) {
	paths, err := m.ignoredPaths(ctx, ws, nil)
	if err != nil {
		return
	}
	ws.ignoredBaseline = make(map[string]bool, len(paths))
	for _, p := range paths {
		ws.ignoredBaseline[p] = true
	}
}

// Discard removes a workspace and everything in it.
func (m *Manager) Discard(ctx context.Context, ws *Workspace) error {
	if ws == nil {
		return nil
	}
	err := removeWorktree(ctx, m, ws.Root)
	if ws.metaPath != "" {
		_ = os.Remove(ws.metaPath)
	}
	return err
}

// Close releases the run directory. Workspaces that were neither discarded
// nor removed stay on disk, with their metadata, for List and Remove.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, err := os.ReadDir(m.runDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		// Leftover private index files from interrupted operations.
		if !e.IsDir() && strings.HasPrefix(e.Name(), "index-") {
			_ = os.Remove(filepath.Join(m.runDir, e.Name()))
		}
	}
	_ = os.Remove(m.runDir) // only succeeds when nothing was kept
}

// uniqueDir picks a directory under the run directory that does not exist.
func (m *Manager) uniqueDir(name string) (string, string) {
	base := sanitizeName(name)
	candidate := base
	for i := 2; ; i++ {
		dir := filepath.Join(m.runDir, candidate)
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			if _, merr := os.Lstat(dir + metaSuffix); os.IsNotExist(merr) {
				return candidate, dir
			}
		}
		candidate = fmt.Sprintf("%s-%d", base, i)
	}
}

// removeWorktree deletes a checkout and unregisters it from its repository.
func removeWorktree(ctx context.Context, m *Manager, dir string) error {
	if _, err := m.mainGit(ctx, m.top, nil, nil, "worktree", "remove", "--force", dir); err == nil {
		return nil
	}
	// git refuses when the checkout is already damaged or half-removed:
	// delete the directory ourselves and let prune drop the registration.
	rmErr := os.RemoveAll(dir)
	_, _ = m.mainGit(ctx, m.top, nil, nil, "worktree", "prune")
	return rmErr
}

// ---------------------------------------------------------------------------
// Listing and cleaning up workspaces left on disk.

// List returns every workspace recorded under baseDir, oldest first.
func List(baseDir string) ([]Info, error) {
	runs, err := os.ReadDir(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Info
	for _, run := range runs {
		if !run.IsDir() || strings.HasPrefix(run.Name(), ".") {
			continue
		}
		entries, rerr := os.ReadDir(filepath.Join(baseDir, run.Name()))
		if rerr != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), metaSuffix) {
				continue
			}
			data, ferr := os.ReadFile(filepath.Join(baseDir, run.Name(), e.Name()))
			if ferr != nil {
				continue
			}
			var info Info
			if json.Unmarshal(data, &info) != nil || info.Dir == "" {
				continue
			}
			out = append(out, info)
		}
	}
	sortInfos(out)
	return out, nil
}

func sortInfos(infos []Info) {
	for i := 1; i < len(infos); i++ {
		for j := i; j > 0 && infos[j].Created.Before(infos[j-1].Created); j-- {
			infos[j], infos[j-1] = infos[j-1], infos[j]
		}
	}
}

// Remove deletes a listed workspace and unregisters its checkout.
func Remove(ctx context.Context, baseDir string, info Info) error {
	bin, err := exec.LookPath("git")
	if err != nil {
		return errors.New("workspace: git not found on PATH")
	}
	m := &Manager{
		git: bin, top: info.Top, root: info.Root, gitDir: info.GitDir,
		noHooks: filepath.Join(baseDir, noHooksDirName),
	}
	_ = os.MkdirAll(m.noHooks, 0o755)
	var rmErr error
	if _, serr := os.Stat(info.Top); serr == nil {
		rmErr = removeWorktree(ctx, m, info.Dir)
	} else {
		// The project itself is gone; only the checkout is left to delete.
		rmErr = os.RemoveAll(info.Dir)
	}
	runDir := filepath.Dir(info.Dir)
	_ = os.Remove(filepath.Join(runDir, info.Name+metaSuffix))
	_ = os.Remove(runDir) // only when empty
	return rmErr
}

// RemoveShadows deletes the shadow repositories under baseDir. They are a
// cache: the next isolated run in a plain directory rebuilds what it needs.
func RemoveShadows(baseDir string) error {
	return os.RemoveAll(filepath.Join(baseDir, shadowDirName))
}

// ---------------------------------------------------------------------------
// git plumbing.

// gitError carries the failing command and what it printed.
type gitError struct {
	args   []string
	stderr string
	err    error
}

func (e *gitError) Error() string {
	msg := strings.TrimSpace(e.stderr)
	if msg == "" {
		msg = e.err.Error()
	}
	return fmt.Sprintf("git %s: %s", strings.Join(e.args, " "), msg)
}

func (e *gitError) Unwrap() error { return e.err }

// run executes git in dir. env entries are added to a sanitized copy of the
// process environment.
func (m *Manager) run(ctx context.Context, dir string, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	full := []string{
		"-c", "core.hooksPath=" + m.noHooks,
		"-c", "advice.detachedHead=false",
		"-c", "gc.auto=0",
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, m.git, full...)
	cmd.Dir = dir
	cmd.Env = append(gitEnv(), env...)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return stdout.Bytes(), ctx.Err()
		}
		return stdout.Bytes(), &gitError{args: args, stderr: stderr.String(), err: err}
	}
	return stdout.Bytes(), nil
}

// mainGit runs git against the main tree's repository from dir.
func (m *Manager) mainGit(ctx context.Context, dir string, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	if m.gitDir != "" {
		args = append([]string{"--git-dir=" + m.gitDir, "--work-tree=" + m.top}, args...)
	}
	return m.run(ctx, dir, env, stdin, args...)
}

// wsGit runs git inside a workspace. Repository discovery is capped at the
// run directory: should a worker delete its checkout's link to the
// repository, git fails here instead of walking up into whatever
// repository happens to contain the workspaces directory.
func (m *Manager) wsGit(ctx context.Context, dir string, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	env = append(append([]string(nil), env...), "GIT_CEILING_DIRECTORIES="+m.runDir)
	return m.run(ctx, dir, env, stdin, args...)
}

// gitEnv is the process environment without the variables that would point
// git at another repository or index, plus a fixed identity for snapshot
// commits so no user configuration is required.
func gitEnv() []string {
	drop := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
		"GIT_COMMON_DIR": true, "GIT_OBJECT_DIRECTORY": true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true, "GIT_NAMESPACE": true,
		"GIT_PREFIX": true, "GIT_CEILING_DIRECTORIES": true,
	}
	var env []string
	for _, kv := range os.Environ() {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if drop[strings.ToUpper(name)] {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"LC_ALL=C",
		"GIT_AUTHOR_NAME=uta",
		"GIT_AUTHOR_EMAIL=uta@localhost",
		"GIT_COMMITTER_NAME=uta",
		"GIT_COMMITTER_EMAIL=uta@localhost",
	)
}

// ---------------------------------------------------------------------------
// path helpers.

// realPath returns the absolute path with symlinks resolved, so paths
// reported by git (which resolves them) compare equal to ours.
func realPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		return resolved, nil
	}
	return filepath.Clean(abs), nil
}

// isWithin reports whether child is parent or lies below it.
func isWithin(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// tooBroad reports whether dir is a directory nobody means to snapshot
// wholesale: a filesystem root or the user's home.
func tooBroad(dir string) bool {
	if filepath.Dir(dir) == dir {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if resolved, rerr := realPath(home); rerr == nil && resolved == dir {
			return true
		}
	}
	return false
}

// shadowKey names the shadow repository of a directory.
func shadowKey(root string) string {
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:8])
}

// sanitizeName keeps a name usable as one path element.
func sanitizeName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		out = "ws"
	}
	if len(out) > 80 {
		out = out[:80]
	}
	return out
}
