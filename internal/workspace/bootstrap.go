package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	// WorktreeIncludeFile is the repo-root manifest listing gitignored or local
	// files to copy into newly created worktrees.
	WorktreeIncludeFile = ".worktreeinclude"

	// DefaultWorktreeIncludeMaxFileBytes caps the size of any single file copied
	// by .worktreeinclude (10 MiB).
	DefaultWorktreeIncludeMaxFileBytes int64 = 10 * 1024 * 1024

	// DefaultWorktreeIncludeMaxTotalBytes caps the total bytes copied by
	// .worktreeinclude per worktree (100 MiB).
	DefaultWorktreeIncludeMaxTotalBytes int64 = 100 * 1024 * 1024

	// DefaultWorktreeIncludeMaxFiles caps the number of files copied by
	// .worktreeinclude per worktree.
	DefaultWorktreeIncludeMaxFiles = 1000

	// DefaultSetupTimeout bounds RunSetupCommand when no explicit timeout is set.
	DefaultSetupTimeout = 5 * time.Minute

	maxWorktreeIncludeManifestBytes = 1 * 1024 * 1024
	maxSetupOutputBytes             = 4096
)

// SkipEntry records a pattern or path skipped during .worktreeinclude bootstrap.
type SkipEntry struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// BootstrapResult summarizes what worktree bootstrap (.worktreeinclude,
// optional dependency hydration, and optional setup commands) performed.
type BootstrapResult struct {
	// Found is true when the include manifest existed at the source root.
	Found bool `json:"found"`
	// Copied lists slash-separated relative paths copied into the destination.
	Copied []string `json:"copied,omitempty"`
	// Skipped lists patterns or paths that were rejected or skipped.
	Skipped []SkipEntry `json:"skipped,omitempty"`
	// Bytes is the total number of bytes copied.
	Bytes int64 `json:"bytes,omitempty"`
	// Warnings records non-fatal issues encountered during bootstrap.
	Warnings []string `json:"warnings,omitempty"`
	// Hydrate summarizes dependency hydration when HydrateDeps was enabled via
	// CreateWithOptions.
	Hydrate *HydrateResult `json:"hydrate,omitempty"`
	// Setup captures the result of the last (or failing) opt-in setup command
	// when run via CreateWithOptions.
	Setup *SetupResult `json:"setup,omitempty"`
	// SetupResults captures every opt-in setup command result executed via
	// CreateWithOptions, in order.
	SetupResults []SetupResult `json:"setup_results,omitempty"`
}

// SetupResult captures the outcome of RunSetupCommand.
type SetupResult struct {
	Command  string        `json:"command"`
	Output   string        `json:"output,omitempty"`
	Duration time.Duration `json:"duration"`
	ExitCode int           `json:"exit_code"`
}

// WorktreeBootstrapOptions configures optional worktree bootstrap behavior.
//
// Contract between copy-only bootstrap and merge-back includes:
//   - Options.Include (on Manager Open) carries git pathspecs that are staged
//     into snapshots AND merged back into the main tree during Integrate.
//   - .worktreeinclude (applied here unless DisableInclude is true) is strictly
//     copy-only: matched local/gitignored files are copied safely into the
//     worktree (symlink-escape & .git protected) and never merged back once
//     MarkBaseline is called.
//   - HydrateDeps (and CoW) materialize heavy ignored dependency directories
//     (node_modules, .venv, venv, vendor, target) before MarkBaseline so gates
//     and setup commands use them without merging dependencies back.
type WorktreeBootstrapOptions struct {
	// IncludeFile overrides the manifest filename relative to the repo root.
	// Empty defaults to WorktreeIncludeFile (".worktreeinclude").
	IncludeFile string
	// DisableInclude skips reading and applying .worktreeinclude when true.
	DisableInclude bool
	// CoW upgrades dependency hydration from zero-copy symlinks to atomic
	// kernel Copy-on-Write directory clones (APFS unix.Clonefile on darwin,
	// 15s-timeout `cp -R --reflink=always` on Linux), falling back cleanly to
	// symlinks when reflinks are unsupported. Applies when HydrateDeps is true.
	CoW bool
	// HydrateDeps populates absent dependency/build directories
	// (DefaultHydrateDirs: node_modules, .venv, venv, vendor, target) from the
	// main tree into the new worktree before setup commands run. Disabled when
	// UTA_ISOLATION_HYDRATE_DEPS=0/off/false/no is set in Env or process env.
	HydrateDeps bool
	// HydrateDirs overrides DefaultHydrateDirs when non-empty.
	HydrateDirs []string
	// SetupCmd is an opt-in shell command executed inside the new worktree
	// after .worktreeinclude files are copied and dependencies are hydrated.
	// Empty means no command is run. Callers must explicitly opt in; setup
	// scripts are never executed automatically from repository files alone.
	SetupCmd string
	// SetupCmds lists additional opt-in shell commands executed in order inside
	// the new worktree (after SetupCmd when both are set).
	SetupCmds []string
	// SetupTimeout bounds each setup command execution. Zero uses
	// DefaultSetupTimeout.
	SetupTimeout time.Duration
	// Env supplies extra KEY=VALUE environment variables for dependency
	// hydration flags (UTA_ISOLATION_COW / UTA_ISOLATION_HYDRATE_DEPS) and
	// setup commands.
	Env []string
	// MaxFileBytes overrides DefaultWorktreeIncludeMaxFileBytes when > 0.
	MaxFileBytes int64
	// MaxTotalBytes overrides DefaultWorktreeIncludeMaxTotalBytes when > 0.
	MaxTotalBytes int64
	// MaxFiles overrides DefaultWorktreeIncludeMaxFiles when > 0.
	MaxFiles int
}

func (o WorktreeBootstrapOptions) setupCommands() []string {
	var cmds []string
	if strings.TrimSpace(o.SetupCmd) != "" {
		cmds = append(cmds, o.SetupCmd)
	}
	for _, cmd := range o.SetupCmds {
		if strings.TrimSpace(cmd) != "" {
			cmds = append(cmds, cmd)
		}
	}
	return cmds
}

func (o WorktreeBootstrapOptions) withDefaults() WorktreeBootstrapOptions {
	if strings.TrimSpace(o.IncludeFile) == "" {
		o.IncludeFile = WorktreeIncludeFile
	}
	if o.MaxFileBytes <= 0 {
		o.MaxFileBytes = DefaultWorktreeIncludeMaxFileBytes
	}
	if o.MaxTotalBytes <= 0 {
		o.MaxTotalBytes = DefaultWorktreeIncludeMaxTotalBytes
	}
	if o.MaxFiles <= 0 {
		o.MaxFiles = DefaultWorktreeIncludeMaxFiles
	}
	if o.SetupTimeout <= 0 {
		o.SetupTimeout = DefaultSetupTimeout
	}
	return o
}

// ApplyWorktreeInclude reads .worktreeinclude from srcRoot (if present) and
// safely copies matched local/gitignored files into dstRoot without overwriting
// existing files in dstRoot or escaping either root.
func ApplyWorktreeInclude(srcRoot, dstRoot string) (BootstrapResult, error) {
	return ApplyWorktreeIncludeWithOptions(srcRoot, dstRoot, WorktreeBootstrapOptions{})
}

// ApplyWorktreeIncludeWithOptions applies a worktree include manifest using the
// provided safety limits and manifest path options.
func ApplyWorktreeIncludeWithOptions(srcRoot, dstRoot string, opts WorktreeBootstrapOptions) (BootstrapResult, error) {
	opts = opts.withDefaults()
	var res BootstrapResult
	if opts.DisableInclude {
		return res, nil
	}
	if strings.TrimSpace(srcRoot) == "" || strings.TrimSpace(dstRoot) == "" {
		return res, errors.New("workspace: srcRoot and dstRoot are required")
	}

	srcReal, err := realPath(srcRoot)
	if err != nil {
		return res, fmt.Errorf("workspace: resolve source root %s: %w", srcRoot, err)
	}
	dstReal, err := realPath(dstRoot)
	if err != nil {
		return res, fmt.Errorf("workspace: resolve destination root %s: %w", dstRoot, err)
	}
	if st, serr := os.Stat(srcReal); serr != nil || !st.IsDir() {
		return res, fmt.Errorf("workspace: source root %s is not a directory", srcReal)
	}
	if st, serr := os.Stat(dstReal); serr != nil || !st.IsDir() {
		return res, fmt.Errorf("workspace: destination root %s is not a directory", dstReal)
	}

	includeFile := filepath.ToSlash(strings.TrimSpace(opts.IncludeFile))
	if reason := validateRelativePattern(includeFile); reason != "" {
		return res, fmt.Errorf("workspace: invalid include manifest %q: %s", opts.IncludeFile, reason)
	}

	manifestPath := filepath.Join(srcReal, filepath.FromSlash(includeFile))
	lfi, err := os.Lstat(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return res, fmt.Errorf("workspace: stat %s: %w", includeFile, err)
	}
	res.Found = true

	manifestResolved := manifestPath
	if lfi.Mode()&os.ModeSymlink != 0 {
		manifestResolved, err = filepath.EvalSymlinks(manifestPath)
		if err != nil {
			res.Skipped = append(res.Skipped, SkipEntry{Path: includeFile, Reason: "broken symlink"})
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s skipped: broken symlink", includeFile))
			return res, nil
		}
		if !isWithin(manifestResolved, srcReal) {
			res.Skipped = append(res.Skipped, SkipEntry{Path: includeFile, Reason: "symlink escapes repository root"})
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s skipped: symlink escapes repository root", includeFile))
			return res, nil
		}
		resolvedRel, rerr := filepath.Rel(srcReal, manifestResolved)
		if rerr != nil || hasGitSegment(resolvedRel) {
			res.Skipped = append(res.Skipped, SkipEntry{Path: includeFile, Reason: "symlink targets .git path"})
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s skipped: symlink targets .git path", includeFile))
			return res, nil
		}
	}

	mfi, err := os.Stat(manifestResolved)
	if err != nil {
		return res, fmt.Errorf("workspace: stat %s: %w", includeFile, err)
	}
	if !mfi.Mode().IsRegular() {
		res.Skipped = append(res.Skipped, SkipEntry{Path: includeFile, Reason: "not a regular file"})
		res.Warnings = append(res.Warnings, fmt.Sprintf("%s skipped: not a regular file", includeFile))
		return res, nil
	}
	if mfi.Size() > maxWorktreeIncludeManifestBytes {
		return res, fmt.Errorf("workspace: %s exceeds %d bytes", includeFile, maxWorktreeIncludeManifestBytes)
	}

	raw, err := os.ReadFile(manifestResolved)
	if err != nil {
		return res, fmt.Errorf("workspace: read %s: %w", includeFile, err)
	}

	entries := parseWorktreeInclude(string(raw))
	seen := make(map[string]bool)
	c := &includeCopier{
		srcReal: srcReal,
		dstReal: dstReal,
		opts:    opts,
		seen:    seen,
		res:     &res,
	}
	for _, entry := range entries {
		c.applyPattern(entry)
	}

	sort.Strings(res.Copied)
	return res, nil
}

// parseWorktreeInclude extracts trimmed, non-blank, non-comment entries.
func parseWorktreeInclude(content string) []string {
	var out []string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

type includeCopier struct {
	srcReal string
	dstReal string
	opts    WorktreeBootstrapOptions
	seen    map[string]bool
	res     *BootstrapResult
}

func (c *includeCopier) skip(path, reason string) {
	c.res.Skipped = append(c.res.Skipped, SkipEntry{Path: path, Reason: reason})
}

func (c *includeCopier) warn(msg string) {
	c.res.Warnings = append(c.res.Warnings, msg)
}

func (c *includeCopier) applyPattern(rawPattern string) {
	if strings.HasPrefix(rawPattern, "!") {
		c.skip(rawPattern, "negation patterns are not supported")
		c.warn(fmt.Sprintf("%s skipped: negation patterns are not supported", rawPattern))
		return
	}

	pattern := strings.ReplaceAll(rawPattern, "\\", "/")
	dirOnly := strings.HasSuffix(pattern, "/")
	pattern = strings.TrimSuffix(pattern, "/")
	pattern = strings.TrimPrefix(pattern, "./")
	if pattern == "" {
		c.skip(rawPattern, "empty or root path not allowed")
		return
	}
	if reason := validateRelativePattern(pattern); reason != "" {
		c.skip(rawPattern, reason)
		c.warn(fmt.Sprintf("%s skipped: %s", rawPattern, reason))
		return
	}

	if hasGlobMeta(pattern) {
		c.applyGlob(rawPattern, pattern, dirOnly)
		return
	}

	candidate := filepath.Join(c.srcReal, filepath.FromSlash(pattern))
	if !isWithin(candidate, c.srcReal) {
		c.skip(rawPattern, "path escapes repository root")
		c.warn(fmt.Sprintf("%s skipped: path escapes repository root", rawPattern))
		return
	}
	lfi, err := os.Lstat(candidate)
	if err != nil {
		if os.IsNotExist(err) {
			c.skip(rawPattern, "not found")
			return
		}
		c.skip(rawPattern, err.Error())
		return
	}
	c.applyMatch(pattern, candidate, lfi, dirOnly)
}

func (c *includeCopier) applyGlob(rawPattern, pattern string, dirOnly bool) {
	globPattern := filepath.Join(c.srcReal, filepath.FromSlash(pattern))
	matches, err := filepath.Glob(globPattern)
	if err != nil {
		c.skip(rawPattern, "invalid glob pattern: "+err.Error())
		c.warn(fmt.Sprintf("%s skipped: invalid glob pattern: %v", rawPattern, err))
		return
	}
	if len(matches) == 0 {
		c.skip(rawPattern, "no match")
		return
	}
	sort.Strings(matches)
	for _, match := range matches {
		if !isWithin(match, c.srcReal) {
			c.skip(rawPattern, "match escapes repository root")
			c.warn(fmt.Sprintf("%s skipped: match escapes repository root", rawPattern))
			continue
		}
		rel, rerr := filepath.Rel(c.srcReal, match)
		if rerr != nil {
			continue
		}
		relSlash := filepath.ToSlash(rel)
		if reason := validateRelativePattern(relSlash); reason != "" {
			c.skip(relSlash, reason)
			continue
		}
		lfi, lerr := os.Lstat(match)
		if lerr != nil {
			c.skip(relSlash, lerr.Error())
			continue
		}
		c.applyMatch(relSlash, match, lfi, dirOnly)
	}
}

func (c *includeCopier) applyMatch(relSlash, absPath string, lfi os.FileInfo, dirOnly bool) {
	resolved, resolvedFI, reason := c.resolveSafeSource(absPath, lfi)
	if reason != "" {
		c.skip(relSlash, reason)
		if strings.Contains(reason, "escape") || strings.Contains(reason, ".git") {
			c.warn(fmt.Sprintf("%s skipped: %s", relSlash, reason))
		}
		return
	}

	if resolvedFI.IsDir() {
		if lfi.Mode()&os.ModeSymlink != 0 {
			c.skip(relSlash, "symlinked directories are not copied")
			c.warn(fmt.Sprintf("%s skipped: symlinked directories are not copied", relSlash))
			return
		}
		c.copyDir(resolved, relSlash)
		return
	}
	if dirOnly {
		c.skip(relSlash, "not a directory")
		return
	}
	if !resolvedFI.Mode().IsRegular() {
		c.skip(relSlash, "not a regular file")
		return
	}
	c.copyFile(relSlash, resolved, resolvedFI)
}

func (c *includeCopier) copyDir(dirAbs, relPrefix string) {
	_ = filepath.WalkDir(dirAbs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			rel, rerr := filepath.Rel(c.srcReal, path)
			if rerr == nil {
				c.skip(filepath.ToSlash(rel), err.Error())
			}
			return nil
		}
		rel, rerr := filepath.Rel(c.srcReal, path)
		if rerr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == "." {
			return nil
		}
		if hasGitSegment(rel) {
			c.skip(relSlash, ".git paths are forbidden")
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		lfi, lerr := os.Lstat(path)
		if lerr != nil {
			c.skip(relSlash, lerr.Error())
			return nil
		}
		c.applyMatch(relSlash, path, lfi, false)
		return nil
	})
}

func (c *includeCopier) resolveSafeSource(absPath string, lfi os.FileInfo) (string, os.FileInfo, string) {
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		if lfi.Mode()&os.ModeSymlink != 0 {
			return "", nil, "broken symlink"
		}
		return "", nil, "cannot resolve path: " + err.Error()
	}
	if !isWithin(resolved, c.srcReal) {
		return "", nil, "symlink escapes repository root"
	}
	resolvedRel, err := filepath.Rel(c.srcReal, resolved)
	if err != nil || hasGitSegment(resolvedRel) {
		return "", nil, "symlink targets .git path"
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", nil, err.Error()
	}
	return resolved, fi, ""
}

func (c *includeCopier) copyFile(relSlash, srcResolved string, fi os.FileInfo) {
	if c.seen[relSlash] {
		return
	}
	c.seen[relSlash] = true

	if reason := validateRelativePattern(relSlash); reason != "" {
		c.skip(relSlash, reason)
		c.warn(fmt.Sprintf("%s skipped: %s", relSlash, reason))
		return
	}

	if len(c.res.Copied) >= c.opts.MaxFiles {
		reason := fmt.Sprintf("max file count (%d) reached", c.opts.MaxFiles)
		c.skip(relSlash, reason)
		c.warn(fmt.Sprintf("%s skipped: %s", relSlash, reason))
		return
	}
	if fi.Size() > c.opts.MaxFileBytes {
		reason := fmt.Sprintf("file size %d exceeds limit %d", fi.Size(), c.opts.MaxFileBytes)
		c.skip(relSlash, reason)
		c.warn(fmt.Sprintf("%s skipped: %s", relSlash, reason))
		return
	}
	if c.res.Bytes+fi.Size() > c.opts.MaxTotalBytes {
		reason := fmt.Sprintf("total copy limit %d exceeded", c.opts.MaxTotalBytes)
		c.skip(relSlash, reason)
		c.warn(fmt.Sprintf("%s skipped: %s", relSlash, reason))
		return
	}

	dstPath := filepath.Join(c.dstReal, filepath.FromSlash(relSlash))
	if !isWithin(dstPath, c.dstReal) {
		c.skip(relSlash, "destination escapes worktree root")
		c.warn(fmt.Sprintf("%s skipped: destination escapes worktree root", relSlash))
		return
	}
	if _, err := os.Lstat(dstPath); err == nil {
		c.skip(relSlash, "destination already exists")
		return
	} else if !os.IsNotExist(err) {
		c.skip(relSlash, err.Error())
		return
	}

	if err := ensureSafeDestParents(c.dstReal, relSlash); err != nil {
		c.skip(relSlash, err.Error())
		c.warn(fmt.Sprintf("%s skipped: %v", relSlash, err))
		return
	}

	n, err := copyRegularFileExclusive(srcResolved, dstPath, fi.Mode().Perm(), fi.ModTime(), c.opts.MaxFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			c.skip(relSlash, "destination already exists")
			return
		}
		c.skip(relSlash, err.Error())
		c.warn(fmt.Sprintf("%s skipped: %v", relSlash, err))
		return
	}

	c.res.Copied = append(c.res.Copied, relSlash)
	c.res.Bytes += n
}

func ensureSafeDestParents(dstReal, relSlash string) error {
	dir := filepath.Dir(filepath.FromSlash(relSlash))
	if dir == "." || dir == "" {
		return nil
	}
	cur := dstReal
	for _, seg := range strings.Split(filepath.ToSlash(dir), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." || strings.EqualFold(seg, ".git") {
			return fmt.Errorf("unsafe destination segment %q", seg)
		}
		cur = filepath.Join(cur, seg)
		st, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				if merr := os.Mkdir(cur, 0o755); merr != nil {
					return merr
				}
				continue
			}
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return errors.New("destination parent is a symlink")
		}
		if !st.IsDir() {
			return errors.New("destination parent is not a directory")
		}
	}
	return nil
}

func copyRegularFileExclusive(src, dst string, perm os.FileMode, modTime time.Time, maxBytes int64) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()

	// Create exclusively with 0600 so secrets are never briefly world-readable
	// and an existing file or symlink cannot be overwritten.
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(out, io.LimitReader(in, maxBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return 0, copyErr
	}
	if n > maxBytes {
		_ = os.Remove(dst)
		return 0, fmt.Errorf("file grew past limit %d", maxBytes)
	}
	if closeErr != nil {
		_ = os.Remove(dst)
		return 0, closeErr
	}
	if err := os.Chmod(dst, perm); err != nil {
		_ = os.Remove(dst)
		return 0, err
	}
	_ = os.Chtimes(dst, modTime, modTime)
	return n, nil
}

func validateRelativePattern(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "empty path"
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") || hasWindowsDrivePrefix(p) {
		return "absolute paths are forbidden"
	}
	normalized := strings.ReplaceAll(p, "\\", "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return "parent directory traversal (..) is forbidden"
		}
		if strings.EqualFold(seg, ".git") {
			return ".git paths are forbidden"
		}
	}
	return ""
}

func hasGitSegment(rel string) bool {
	normalized := strings.ReplaceAll(rel, "\\", "/")
	for _, seg := range strings.Split(normalized, "/") {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	return false
}

func hasWindowsDrivePrefix(p string) bool {
	if len(p) < 2 {
		return false
	}
	c := p[0]
	return ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) && p[1] == ':'
}

func hasGlobMeta(p string) bool {
	return strings.ContainsAny(p, "*?[")
}

// RunSetupCommand executes an explicit, caller-supplied setup command inside
// worktreePath with a sanitized environment and DefaultSetupTimeout. It is
// strictly opt-in: callers must never pass untrusted commands from cloned
// repositories without user approval.
func RunSetupCommand(ctx context.Context, worktreePath, command string) (SetupResult, error) {
	return RunSetupCommandWithOptions(ctx, worktreePath, WorktreeBootstrapOptions{
		SetupCmd: command,
	})
}

// RunSetupCommandWithOptions executes opts.SetupCmd inside worktreePath using
// opts.SetupTimeout (default DefaultSetupTimeout) and a sanitized environment
// extended with opts.Env.
func RunSetupCommandWithOptions(ctx context.Context, worktreePath string, opts WorktreeBootstrapOptions) (SetupResult, error) {
	opts = opts.withDefaults()
	command := strings.TrimSpace(opts.SetupCmd)
	res := SetupResult{Command: command}
	if command == "" {
		return res, nil
	}
	if strings.TrimSpace(worktreePath) == "" {
		return res, errors.New("workspace: worktreePath is required")
	}
	dir, err := realPath(worktreePath)
	if err != nil {
		return res, fmt.Errorf("workspace: resolve worktree %s: %w", worktreePath, err)
	}
	if st, serr := os.Stat(dir); serr != nil || !st.IsDir() {
		return res, fmt.Errorf("workspace: worktree %s is not a directory", dir)
	}

	runCtx, cancel := context.WithTimeout(ctx, opts.SetupTimeout)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(runCtx, "cmd", "/C", command)
	} else {
		cmd = exec.CommandContext(runCtx, "sh", "-c", command)
	}
	cmd.Dir = dir
	cmd.Env = setupEnv(dir, opts.Env)
	cmd.WaitDelay = 5 * time.Second

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	start := time.Now()
	runErr := cmd.Run()
	res.Duration = time.Since(start)
	res.Output = tailOutput(out.String(), maxSetupOutputBytes)

	if runErr == nil {
		return res, nil
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		res.ExitCode = -1
		if res.Output != "" {
			return res, fmt.Errorf("workspace: setup command %q timed out after %s\n%s", command, opts.SetupTimeout, res.Output)
		}
		return res, fmt.Errorf("workspace: setup command %q timed out after %s", command, opts.SetupTimeout)
	}
	if ctx.Err() != nil {
		res.ExitCode = -1
		return res, fmt.Errorf("workspace: setup command %q canceled: %w", command, ctx.Err())
	}
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		res.ExitCode = ee.ExitCode()
		if res.Output != "" {
			return res, fmt.Errorf("workspace: setup command %q failed (exit %d)\n%s", command, res.ExitCode, res.Output)
		}
		return res, fmt.Errorf("workspace: setup command %q failed (exit %d)", command, res.ExitCode)
	}
	res.ExitCode = -1
	if res.Output != "" {
		return res, fmt.Errorf("workspace: setup command %q failed: %w\n%s", command, runErr, res.Output)
	}
	return res, fmt.Errorf("workspace: setup command %q failed: %w", command, runErr)
}

func setupEnv(worktreeDir string, extra []string) []string {
	drop := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
		"GIT_COMMON_DIR": true, "GIT_OBJECT_DIRECTORY": true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true, "GIT_NAMESPACE": true,
		"GIT_PREFIX": true, "GIT_CEILING_DIRECTORIES": true,
	}
	env := make([]string, 0, len(os.Environ())+len(extra)+2)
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
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"UTA_WORKSPACE="+worktreeDir,
	)
	env = append(env, extra...)
	return env
}

func tailOutput(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return "..." + s[len(s)-maxBytes:]
}
