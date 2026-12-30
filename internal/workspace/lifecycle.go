package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/unleashtheagents/uta/internal/sandbox"
)

const (
	// WorkspaceConfigRelPath is the repo-relative path to the workspace lifecycle
	// manifest.
	WorkspaceConfigRelPath = ".uta/workspace.yaml"

	// TrustedWorkspaceScriptsFileName is the content-hashed trust store under
	// <utaHome>/trusted_workspace_scripts.json.
	TrustedWorkspaceScriptsFileName = "trusted_workspace_scripts.json"

	// DefaultTeardownTimeout bounds RunTeardown execution across all teardown
	// commands.
	DefaultTeardownTimeout = 30 * time.Second

	// DefaultDevServerReadyTimeout bounds health_path readiness polling when
	// ready_timeout_seconds is unset.
	DefaultDevServerReadyTimeout = 30 * time.Second

	maxWorkspaceConfigBytes = 1 * 1024 * 1024
)

// ErrWorkspaceConfigUntrusted is returned (fail-closed) when .uta/workspace.yaml
// has not been explicitly approved for its current SHA-256 content hash and
// UTA_TRUST_REPO=1 is not set.
var ErrWorkspaceConfigUntrusted = errors.New("workspace: .uta/workspace.yaml is untrusted or modified since approval")

// WorkspaceRunSpec defines the managed per-worktree dev-server section of
// .uta/workspace.yaml.
type WorkspaceRunSpec struct {
	Command             string `yaml:"command" json:"command"`
	PortEnv             string `yaml:"port_env,omitempty" json:"port_env,omitempty"`
	DefaultPort         int    `yaml:"default_port,omitempty" json:"default_port,omitempty"`
	HealthPath          string `yaml:"health_path,omitempty" json:"health_path,omitempty"`
	ReadyTimeoutSeconds int    `yaml:"ready_timeout_seconds,omitempty" json:"ready_timeout_seconds,omitempty"`
}

// WorkspaceLifecycleSpec represents a parsed .uta/workspace.yaml manifest.
type WorkspaceLifecycleSpec struct {
	Setup    []string          `yaml:"setup,omitempty" json:"setup,omitempty"`
	Run      *WorkspaceRunSpec `yaml:"run,omitempty" json:"run,omitempty"`
	Teardown []string          `yaml:"teardown,omitempty" json:"teardown,omitempty"`
	Ports    []string          `yaml:"ports,omitempty" json:"ports,omitempty"`

	// Path is the resolved path to .uta/workspace.yaml when loaded from disk.
	Path string `yaml:"-" json:"path,omitempty"`
	// Hash is the lowercase hex SHA-256 digest of the raw .uta/workspace.yaml bytes.
	Hash string `yaml:"-" json:"hash,omitempty"`
}

// HasRun reports whether the spec defines a non-empty managed dev-server command.
func (s *WorkspaceLifecycleSpec) HasRun() bool {
	return s != nil && s.Run != nil && strings.TrimSpace(s.Run.Command) != ""
}

// ReadyTimeout returns the configured readiness timeout for the managed dev
// server, falling back to DefaultDevServerReadyTimeout.
func (r *WorkspaceRunSpec) ReadyTimeout() time.Duration {
	if r == nil || r.ReadyTimeoutSeconds <= 0 {
		return DefaultDevServerReadyTimeout
	}
	return time.Duration(r.ReadyTimeoutSeconds) * time.Second
}

// EffectivePortEnv returns the environment variable name injected with the
// allocated dev-server port (defaulting to "PORT").
func (r *WorkspaceRunSpec) EffectivePortEnv() string {
	if r == nil || strings.TrimSpace(r.PortEnv) == "" {
		return "PORT"
	}
	return strings.TrimSpace(r.PortEnv)
}

// Validate checks .uta/workspace.yaml fields for safety and well-formedness.
func (s *WorkspaceLifecycleSpec) Validate() error {
	if s == nil {
		return nil
	}
	for _, p := range s.Ports {
		name := strings.TrimSpace(p)
		if !isSafePortEnvName(name) {
			return fmt.Errorf("workspace: invalid port env var name %q in ports", p)
		}
	}
	if s.Run != nil {
		if pe := strings.TrimSpace(s.Run.PortEnv); pe != "" && !isSafePortEnvName(pe) {
			return fmt.Errorf("workspace: invalid run.port_env %q", s.Run.PortEnv)
		}
		if s.Run.DefaultPort < 0 || s.Run.DefaultPort > 65535 {
			return fmt.Errorf("workspace: invalid run.default_port %d (must be 0..65535)", s.Run.DefaultPort)
		}
		if s.Run.ReadyTimeoutSeconds < 0 {
			return fmt.Errorf("workspace: invalid run.ready_timeout_seconds %d", s.Run.ReadyTimeoutSeconds)
		}
		if hp := strings.TrimSpace(s.Run.HealthPath); hp != "" {
			if _, err := normalizeHealthPath(hp); err != nil {
				return err
			}
		}
	}
	return nil
}

// TrustedWorkspaceScriptEntry records one content-hashed .uta/workspace.yaml
// approval for a repository directory.
type TrustedWorkspaceScriptEntry struct {
	RepoDir   string    `json:"repo_dir"`
	Hash      string    `json:"hash"`
	TrustedAt time.Time `json:"trusted_at,omitempty"`
}

// TrustedWorkspaceScriptsStore is the on-disk format of
// <utaHome>/trusted_workspace_scripts.json.
type TrustedWorkspaceScriptsStore struct {
	Version int                           `json:"version"`
	Entries []TrustedWorkspaceScriptEntry `json:"entries"`
}

var workspaceTrustMu sync.Mutex

// WorkspaceConfigPath returns the path to .uta/workspace.yaml inside repoDir.
func WorkspaceConfigPath(repoDir string) string {
	return filepath.Join(repoDir, ".uta", "workspace.yaml")
}

// WorkspaceScriptHash returns the lowercase hex SHA-256 hash of raw
// .uta/workspace.yaml bytes.
func WorkspaceScriptHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// WorkspaceScriptHashFile reads <repoDir>/.uta/workspace.yaml safely and
// computes its SHA-256 hash. Returns os.ErrNotExist if the file does not exist.
func WorkspaceScriptHashFile(repoDir string) (string, error) {
	raw, _, err := safeReadWorkspaceConfig(repoDir)
	if err != nil {
		return "", err
	}
	return WorkspaceScriptHash(raw), nil
}

// ParseWorkspaceConfig parses and validates .uta/workspace.yaml bytes and
// attaches the SHA-256 content hash.
func ParseWorkspaceConfig(data []byte) (*WorkspaceLifecycleSpec, error) {
	var spec WorkspaceLifecycleSpec
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("workspace: parse %s: %w", WorkspaceConfigRelPath, err)
	}
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if spec.Run != nil && strings.TrimSpace(spec.Run.HealthPath) != "" {
		norm, err := normalizeHealthPath(spec.Run.HealthPath)
		if err != nil {
			return nil, err
		}
		spec.Run.HealthPath = norm
	}
	spec.Hash = WorkspaceScriptHash(data)
	return &spec, nil
}

// LoadWorkspaceConfig loads, validates, and hashes <repoDir>/.uta/workspace.yaml.
// Returns (nil, false, nil) if the file does not exist.
func LoadWorkspaceConfig(repoDir string) (*WorkspaceLifecycleSpec, bool, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, false, nil
	}
	raw, resolvedPath, err := safeReadWorkspaceConfig(repoDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	spec, err := ParseWorkspaceConfig(raw)
	if err != nil {
		return nil, false, err
	}
	spec.Path = resolvedPath
	return spec, true, nil
}

func safeReadWorkspaceConfig(repoDir string) ([]byte, string, error) {
	rootReal, err := realPath(repoDir)
	if err != nil {
		return nil, "", fmt.Errorf("workspace: resolve repo dir %s: %w", repoDir, err)
	}
	utaDir := filepath.Join(rootReal, ".uta")
	if lfi, lerr := os.Lstat(utaDir); lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return nil, "", os.ErrNotExist
		}
		return nil, "", fmt.Errorf("workspace: stat .uta: %w", lerr)
	} else if lfi.Mode()&os.ModeSymlink != 0 {
		resolvedDir, rerr := filepath.EvalSymlinks(utaDir)
		if rerr != nil {
			return nil, "", fmt.Errorf("workspace: resolve .uta symlink: %w", rerr)
		}
		if !isWithin(resolvedDir, rootReal) {
			return nil, "", fmt.Errorf("workspace: .uta symlink escapes repository root")
		}
	}

	cfgPath := filepath.Join(utaDir, "workspace.yaml")
	lfi, err := os.Lstat(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", os.ErrNotExist
		}
		return nil, "", fmt.Errorf("workspace: stat %s: %w", WorkspaceConfigRelPath, err)
	}
	resolved := cfgPath
	if lfi.Mode()&os.ModeSymlink != 0 {
		resolved, err = filepath.EvalSymlinks(cfgPath)
		if err != nil {
			return nil, "", fmt.Errorf("workspace: resolve %s symlink: %w", WorkspaceConfigRelPath, err)
		}
		if !isWithin(resolved, rootReal) {
			return nil, "", fmt.Errorf("workspace: %s symlink escapes repository root", WorkspaceConfigRelPath)
		}
		rel, rerr := filepath.Rel(rootReal, resolved)
		if rerr != nil || hasGitSegment(rel) {
			return nil, "", fmt.Errorf("workspace: %s symlink targets .git path", WorkspaceConfigRelPath)
		}
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return nil, "", fmt.Errorf("workspace: stat %s: %w", WorkspaceConfigRelPath, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, "", fmt.Errorf("workspace: %s is not a regular file", WorkspaceConfigRelPath)
	}
	if fi.Size() > maxWorkspaceConfigBytes {
		return nil, "", fmt.Errorf("workspace: %s exceeds %d bytes", WorkspaceConfigRelPath, maxWorkspaceConfigBytes)
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return nil, "", fmt.Errorf("workspace: read %s: %w", WorkspaceConfigRelPath, err)
	}
	return raw, resolved, nil
}

// TrustedWorkspaceScriptsFile returns the path to
// <utaHome>/trusted_workspace_scripts.json. When utaHome is empty, it falls
// back to $UTA_HOME or ~/.uta.
func TrustedWorkspaceScriptsFile(utaHome string) string {
	home := strings.TrimSpace(utaHome)
	if home == "" {
		home = strings.TrimSpace(os.Getenv("UTA_HOME"))
	}
	if home == "" {
		userHome := strings.TrimSpace(os.Getenv("HOME"))
		if userHome == "" {
			userHome, _ = os.UserHomeDir()
		}
		if userHome == "" {
			return ""
		}
		home = filepath.Join(userHome, ".uta")
	}
	return filepath.Join(home, TrustedWorkspaceScriptsFileName)
}

// IsWorkspaceConfigTrusted returns true ONLY when UTA_TRUST_REPO=1 (or other
// truthy ParseTrustEnv token) is set, OR when the exact (repoDir, sha256 hash)
// pair was explicitly approved via TrustWorkspaceConfig in
// <utaHome>/trusted_workspace_scripts.json.
//
// Explicit UTA_TRUST_REPO=0/false forces untrusted. Missing, empty, invalid,
// or corrupt trust stores always fail closed (false).
func IsWorkspaceConfigTrusted(repoDir, utaHome, hash string) bool {
	if trusted, ok := sandbox.ParseTrustEnv(os.Getenv(sandbox.TrustRepoEnv)); ok {
		return trusted
	}
	normRepo := normalizeWorkspaceTrustPath(repoDir)
	normHash := strings.ToLower(strings.TrimSpace(hash))
	if normRepo == "" || !isValidSHA256Hex(normHash) {
		return false
	}
	file := TrustedWorkspaceScriptsFile(utaHome)
	if file == "" {
		return false
	}

	workspaceTrustMu.Lock()
	store, err := readTrustedWorkspaceScriptsStore(file)
	workspaceTrustMu.Unlock()
	if err != nil {
		return false
	}
	for _, entry := range store.Entries {
		entryRepo := normalizeWorkspaceTrustPath(entry.RepoDir)
		entryHash := strings.ToLower(strings.TrimSpace(entry.Hash))
		if !sameWorkspaceTrustPath(normRepo, entryRepo) {
			continue
		}
		if len(entryHash) == len(normHash) &&
			subtle.ConstantTimeCompare([]byte(entryHash), []byte(normHash)) == 1 {
			return true
		}
	}
	return false
}

// TrustWorkspaceConfig records an explicit approval of (repoDir, hash) in
// <utaHome>/trusted_workspace_scripts.json. Any previous hash recorded for the
// same repoDir is replaced so stale script revisions do not remain trusted.
func TrustWorkspaceConfig(repoDir, utaHome, hash string) error {
	normRepo := normalizeWorkspaceTrustPath(repoDir)
	if normRepo == "" {
		return errors.New("workspace: cannot trust empty repository path")
	}
	normHash := strings.ToLower(strings.TrimSpace(hash))
	if !isValidSHA256Hex(normHash) {
		return fmt.Errorf("workspace: invalid SHA-256 content hash %q", hash)
	}
	file := TrustedWorkspaceScriptsFile(utaHome)
	if file == "" {
		return errors.New("workspace: cannot determine trusted_workspace_scripts.json path")
	}

	workspaceTrustMu.Lock()
	defer workspaceTrustMu.Unlock()

	store, err := loadTrustedWorkspaceScriptsStoreForWrite(file)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	replaced := false
	for i := range store.Entries {
		if sameWorkspaceTrustPath(normRepo, normalizeWorkspaceTrustPath(store.Entries[i].RepoDir)) {
			store.Entries[i] = TrustedWorkspaceScriptEntry{
				RepoDir:   normRepo,
				Hash:      normHash,
				TrustedAt: now,
			}
			replaced = true
			break
		}
	}
	if !replaced {
		store.Entries = append(store.Entries, TrustedWorkspaceScriptEntry{
			RepoDir:   normRepo,
			Hash:      normHash,
			TrustedAt: now,
		})
	}
	store.Version = 1
	return writeTrustedWorkspaceScriptsStore(file, store)
}

// UntrustWorkspaceConfig removes repoDir from
// <utaHome>/trusted_workspace_scripts.json.
func UntrustWorkspaceConfig(repoDir, utaHome string) error {
	normRepo := normalizeWorkspaceTrustPath(repoDir)
	if normRepo == "" {
		return nil
	}
	file := TrustedWorkspaceScriptsFile(utaHome)
	if file == "" {
		return nil
	}

	workspaceTrustMu.Lock()
	defer workspaceTrustMu.Unlock()

	store, err := readTrustedWorkspaceScriptsStore(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	kept := store.Entries[:0]
	for _, entry := range store.Entries {
		if !sameWorkspaceTrustPath(normRepo, normalizeWorkspaceTrustPath(entry.RepoDir)) {
			kept = append(kept, entry)
		}
	}
	store.Version = 1
	store.Entries = kept
	return writeTrustedWorkspaceScriptsStore(file, store)
}

func readTrustedWorkspaceScriptsStore(file string) (TrustedWorkspaceScriptsStore, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return TrustedWorkspaceScriptsStore{}, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return TrustedWorkspaceScriptsStore{}, errors.New("empty trust store")
	}
	var store TrustedWorkspaceScriptsStore
	if err := json.Unmarshal(raw, &store); err != nil {
		return TrustedWorkspaceScriptsStore{}, err
	}
	return store, nil
}

func loadTrustedWorkspaceScriptsStoreForWrite(file string) (TrustedWorkspaceScriptsStore, error) {
	store, err := readTrustedWorkspaceScriptsStore(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return TrustedWorkspaceScriptsStore{Version: 1}, nil
		}
		return TrustedWorkspaceScriptsStore{}, fmt.Errorf("workspace: read %s: %w", file, err)
	}
	if store.Version == 0 {
		store.Version = 1
	}
	return store, nil
}

func writeTrustedWorkspaceScriptsStore(file string, store TrustedWorkspaceScriptsStore) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".trusted_workspace_scripts-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, file); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// verifyWorkspaceLifecycleTrust verifies that the effective .uta/workspace.yaml
// content hash is trusted for repoDir under utaHome. If a config file exists on
// disk, it is re-hashed to catch modifications since load (e.g., malicious PR
// checkout or TOCTOU edits).
func verifyWorkspaceLifecycleTrust(workdir, repoDir, utaHome string, spec *WorkspaceLifecycleSpec) (string, error) {
	trustRepo := strings.TrimSpace(repoDir)
	if trustRepo == "" {
		trustRepo = strings.TrimSpace(workdir)
	}
	if trusted, ok := sandbox.ParseTrustEnv(os.Getenv(sandbox.TrustRepoEnv)); ok {
		if trusted {
			if spec != nil && spec.Hash != "" {
				return spec.Hash, nil
			}
			return "", nil
		}
		return "", fmt.Errorf("%w: %s explicitly disabled trust for %s",
			ErrWorkspaceConfigUntrusted, sandbox.TrustRepoEnv, trustRepo)
	}

	effectiveHash, err := resolveEffectiveWorkspaceHash(workdir, repoDir, spec)
	if err != nil {
		return "", err
	}
	if !IsWorkspaceConfigTrusted(trustRepo, utaHome, effectiveHash) {
		shortHash := effectiveHash
		if len(shortHash) > 12 {
			shortHash = shortHash[:12]
		}
		if shortHash == "" {
			shortHash = "<none>"
		}
		return "", fmt.Errorf("%w: repo %s (sha256:%s) is not approved in %s (set %s=1 or approve via TrustWorkspaceConfig)",
			ErrWorkspaceConfigUntrusted, trustRepo, shortHash, TrustedWorkspaceScriptsFile(utaHome), sandbox.TrustRepoEnv)
	}
	return effectiveHash, nil
}

func resolveEffectiveWorkspaceHash(workdir, repoDir string, spec *WorkspaceLifecycleSpec) (string, error) {
	if spec != nil && strings.TrimSpace(spec.Path) != "" {
		raw, err := os.ReadFile(spec.Path)
		if err != nil {
			return "", fmt.Errorf("%w: cannot re-hash %s: %v", ErrWorkspaceConfigUntrusted, spec.Path, err)
		}
		diskHash := WorkspaceScriptHash(raw)
		if spec.Hash != "" && !strings.EqualFold(strings.TrimSpace(spec.Hash), diskHash) {
			return "", fmt.Errorf("%w: %s changed on disk after load", ErrWorkspaceConfigUntrusted, spec.Path)
		}
		return diskHash, nil
	}

	// Check workdir first (a worktree PR checkout may have modified
	// .uta/workspace.yaml compared to main repoDir), then repoDir.
	for _, dir := range []string{workdir, repoDir} {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		diskHash, err := WorkspaceScriptHashFile(dir)
		if err == nil {
			if spec != nil && spec.Hash != "" && !strings.EqualFold(strings.TrimSpace(spec.Hash), diskHash) {
				return "", fmt.Errorf("%w: %s in %s does not match loaded hash", ErrWorkspaceConfigUntrusted, WorkspaceConfigRelPath, dir)
			}
			return diskHash, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: failed reading %s in %s: %v", ErrWorkspaceConfigUntrusted, WorkspaceConfigRelPath, dir, err)
		}
	}

	if spec != nil && strings.TrimSpace(spec.Hash) != "" {
		return strings.ToLower(strings.TrimSpace(spec.Hash)), nil
	}
	return "", nil
}

// AllocateWorkspacePorts deterministically assigns sequential ports starting at
// portBase to each named port environment variable declared in ports.
// Returns both KEY=VALUE env pairs (in declaration order) and a name->port map.
func AllocateWorkspacePorts(portBase int, ports []string) ([]string, map[string]int) {
	if portBase <= 0 || len(ports) == 0 {
		return nil, map[string]int{}
	}
	assigned := make(map[string]int, len(ports))
	env := make([]string, 0, len(ports))
	offset := 0
	for _, rawName := range ports {
		name := strings.TrimSpace(rawName)
		if !isSafePortEnvName(name) {
			continue
		}
		if _, exists := assigned[name]; exists {
			continue
		}
		p := portBase + offset
		offset++
		if p <= 0 || p > 65535 {
			continue
		}
		assigned[name] = p
		env = append(env, name+"="+strconv.Itoa(p))
	}
	return env, assigned
}

// RunTeardown executes the teardown commands from .uta/workspace.yaml inside
// sandbox.Current() with a scrubbed environment and a bounded timeout
// (DefaultTeardownTimeout = 30s) ONLY when the workspace config content hash
// is trusted.
//
// If spec is nil, RunTeardown attempts to load .uta/workspace.yaml from workdir
// (falling back to repoDir). If no workspace config exists or it defines no
// teardown commands, RunTeardown is a clean no-op returning (nil, nil).
func RunTeardown(ctx context.Context, workdir, repoDir, utaHome string, spec *WorkspaceLifecycleSpec, extraEnv []string) ([]SetupResult, error) {
	if strings.TrimSpace(workdir) == "" {
		return nil, errors.New("workspace: teardown workdir is required")
	}
	dir, err := realPath(workdir)
	if err != nil {
		return nil, fmt.Errorf("workspace: resolve teardown workdir %s: %w", workdir, err)
	}
	if st, serr := os.Stat(dir); serr != nil || !st.IsDir() {
		return nil, fmt.Errorf("workspace: teardown workdir %s is not a directory", dir)
	}

	effRepo := strings.TrimSpace(repoDir)
	if effRepo == "" {
		effRepo = dir
	}

	if spec == nil {
		loaded, found, lerr := LoadWorkspaceConfig(dir)
		if lerr != nil {
			return nil, lerr
		}
		if !found && effRepo != dir {
			loaded, found, lerr = LoadWorkspaceConfig(effRepo)
			if lerr != nil {
				return nil, lerr
			}
		}
		if !found {
			return nil, nil
		}
		spec = loaded
	} else {
		if err := spec.Validate(); err != nil {
			return nil, err
		}
	}

	var cmds []string
	for _, c := range spec.Teardown {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			cmds = append(cmds, trimmed)
		}
	}
	if len(cmds) == 0 {
		return nil, nil
	}

	// Enforce content-hash trust BEFORE executing any teardown command.
	if _, err := verifyWorkspaceLifecycleTrust(dir, effRepo, utaHome, spec); err != nil {
		return nil, err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, DefaultTeardownTimeout)
	defer cancel()

	// Build scrubbed extra env, preserving port allocation if UTA_WORKER_PORT_BASE
	// is present in extraEnv.
	injectEnv := make([]string, 0, len(extraEnv)+len(spec.Ports)+4)
	injectEnv = append(injectEnv,
		"GIT_TERMINAL_PROMPT=0",
		"UTA_WORKSPACE="+dir,
		sandbox.MainWorkdirEnv+"="+effRepo,
	)
	if portBase := parsePortBaseFromEnv(extraEnv); portBase > 0 && len(spec.Ports) > 0 {
		portEnv, _ := AllocateWorkspacePorts(portBase, spec.Ports)
		injectEnv = append(injectEnv, portEnv...)
	}
	injectEnv = append(injectEnv, ScrubLifecycleEnv(extraEnv)...)

	results := make([]SetupResult, 0, len(cmds))
	for _, command := range cmds {
		res, cmdErr := runConfinedLifecycleCommand(runCtx, ctx, dir, command, injectEnv, DefaultTeardownTimeout)
		results = append(results, res)
		if cmdErr != nil {
			return results, cmdErr
		}
	}
	return results, nil
}

func runConfinedLifecycleCommand(runCtx, parentCtx context.Context, dir, command string, injectEnv []string, timeout time.Duration) (SetupResult, error) {
	res := SetupResult{Command: command}
	shell, flag := lifecycleShell()

	var (
		cmd      *exec.Cmd
		confined *sandbox.Command
	)
	if sb := sandbox.Current(); sb != nil {
		sc, err := sb.Command(runCtx, dir, injectEnv, shell, flag, command)
		if err != nil {
			res.ExitCode = -1
			return res, fmt.Errorf("workspace: sandbox prepare teardown %q: %w", command, err)
		}
		defer sc.Release()
		confined = sc
		cmd = sc.Cmd
	} else {
		cmd = exec.CommandContext(runCtx, shell, flag, command)
		cmd.Dir = dir
	}

	if cmd.Env == nil {
		cmd.Env = mergeLifecycleEnv(ScrubLifecycleEnv(os.Environ()), injectEnv)
	} else {
		cmd.Env = mergeLifecycleEnv(ScrubLifecycleEnv(cmd.Env), injectEnv)
	}
	if confined == nil || confined.Confined == "" {
		prepareDevServerProcessGroup(cmd)
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return killDevServerProcessGroup(cmd.Process.Pid, 1500*time.Millisecond, nil)
		}
		if cmd.WaitDelay == 0 {
			cmd.WaitDelay = 2 * time.Second
		}
	}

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
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) && !errors.Is(parentCtx.Err(), context.DeadlineExceeded) {
		res.ExitCode = -1
		if res.Output != "" {
			return res, fmt.Errorf("workspace: teardown command %q timed out after %s\n%s", command, timeout, res.Output)
		}
		return res, fmt.Errorf("workspace: teardown command %q timed out after %s", command, timeout)
	}
	if parentCtx.Err() != nil {
		res.ExitCode = -1
		return res, fmt.Errorf("workspace: teardown command %q canceled: %w", command, parentCtx.Err())
	}
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		res.ExitCode = ee.ExitCode()
		if res.Output != "" {
			return res, fmt.Errorf("workspace: teardown command %q failed (exit %d)\n%s", command, res.ExitCode, res.Output)
		}
		return res, fmt.Errorf("workspace: teardown command %q failed (exit %d)", command, res.ExitCode)
	}
	res.ExitCode = -1
	if res.Output != "" {
		return res, fmt.Errorf("workspace: teardown command %q failed: %w\n%s", command, runErr, res.Output)
	}
	return res, fmt.Errorf("workspace: teardown command %q failed: %w", command, runErr)
}

func lifecycleShell() (string, string) {
	if runtime.GOOS == "windows" {
		return "cmd", "/C"
	}
	return "/bin/sh", "-c"
}

// secretLifecycleEnvPatterns mirrors sandbox/default.yaml and hooks/exec.go so
// workspace lifecycle commands and dev servers never receive credentials or
// API keys even when the OS sandbox is off.
var secretLifecycleEnvPatterns = []string{
	"*_KEY",
	"*_API_KEY*",
	"*_ACCESS_KEY*",
	"*PRIVATE_KEY*",
	"*SECRET*",
	"*_TOKEN",
	"*_TOKENS",
	"*_TOKEN_*",
	"*PASSWORD*",
	"*PASSWD*",
	"*_PWD",
	"*CREDENTIAL*",
	"SSH_AUTH_SOCK",
	"SSH_AGENT_PID",
	"GPG_AGENT_INFO",
	"DOCKER_HOST",
	"KUBECONFIG",
	"DATABASE_URL",
	"POSTGRES_URL",
	"REDIS_URL",
	"MONGODB_URI",
	"*_DSN",
	"*_AUTH",
	"AUTHORIZATION",
	"BEARER*",
	"UTA_WEB_TOKEN",
	"UTA_MCP_TOKEN",
	"UTA_HITL_WEBHOOK_SECRET",
}

var gitOverrideDropVars = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_COMMON_DIR":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_NAMESPACE":                    true,
	"GIT_PREFIX":                       true,
	"GIT_CEILING_DIRECTORIES":          true,
}

// ScrubLifecycleEnv removes secret/credential and git-override environment
// variables from env (case-insensitive glob matching).
func ScrubLifecycleEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			continue
		}
		if isDroppedLifecycleEnvVar(name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func isDroppedLifecycleEnvVar(name string) bool {
	upper := strings.ToUpper(name)
	if gitOverrideDropVars[upper] {
		return true
	}
	for _, pat := range secretLifecycleEnvPatterns {
		if matched, _ := path.Match(pat, upper); matched {
			return true
		}
	}
	return false
}

// mergeLifecycleEnv merges base and overrides while deduplicating keys (last
// value wins, preserving deterministic order).
func mergeLifecycleEnv(base, overrides []string) []string {
	idx := make(map[string]int, len(base)+len(overrides))
	out := make([]string, 0, len(base)+len(overrides))
	add := func(kv string) {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return
		}
		key := k
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(k)
		}
		if pos, exists := idx[key]; exists {
			out[pos] = kv
			return
		}
		idx[key] = len(out)
		out = append(out, kv)
	}
	for _, kv := range base {
		add(kv)
	}
	for _, kv := range overrides {
		add(kv)
	}
	return out
}

func parsePortBaseFromEnv(env []string) int {
	for _, kv := range env {
		if val, ok := strings.CutPrefix(kv, "UTA_WORKER_PORT_BASE="); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n > 0 && n <= 65535 {
				return n
			}
		}
	}
	return 0
}

var forbiddenPortEnvNames = map[string]bool{
	"PATH":             true,
	"HOME":             true,
	"SHELL":            true,
	"IFS":              true,
	"UTA_HOME":         true,
	"UTA_TRUST_REPO":   true,
	"UTA_SANDBOX":      true,
	"UTA_WORKSPACE":    true,
	"UTA_MAIN_WORKDIR": true,
}

func isSafePortEnvName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	upper := strings.ToUpper(name)
	if forbiddenPortEnvNames[upper] ||
		strings.HasPrefix(upper, "LD_") ||
		strings.HasPrefix(upper, "DYLD_") ||
		isDroppedLifecycleEnvVar(name) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func normalizeHealthPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", nil
	}
	if strings.ContainsAny(p, " \t\r\n") {
		return "", fmt.Errorf("workspace: invalid run.health_path %q (whitespace not allowed)", raw)
	}
	if strings.Contains(p, "://") || strings.HasPrefix(p, "//") {
		return "", fmt.Errorf("workspace: invalid run.health_path %q (must be a relative loopback path, not a URL)", raw)
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p, nil
}

func isValidSHA256Hex(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func normalizeWorkspaceTrustPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		userHome := strings.TrimSpace(os.Getenv("HOME"))
		if userHome == "" {
			userHome, _ = os.UserHomeDir()
		}
		if userHome != "" {
			p = filepath.Join(userHome, strings.TrimPrefix(p, "~"))
		}
	}
	resolved, err := realPath(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return filepath.Clean(resolved)
}

func sameWorkspaceTrustPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
