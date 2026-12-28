package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// TrustRepoEnv is the environment variable that explicitly trusts (or, when
// set to a false value like "0", explicitly untrusts) repository-local rules
// and hooks for the current invocation.
const TrustRepoEnv = "UTA_TRUST_REPO"

// TrustedReposFileName is the workspace trust store file under UTA's home
// directory (~/.uta/trusted_repos.json).
const TrustedReposFileName = "trusted_repos.json"

// TrustedRepoEntry records one explicitly trusted repository path.
type TrustedRepoEntry struct {
	Path      string    `json:"path"`
	TrustedAt time.Time `json:"trusted_at,omitempty"`
}

// TrustedReposStore is the on-disk format of trusted_repos.json.
type TrustedReposStore struct {
	Version int                `json:"version,omitempty"`
	Repos   []TrustedRepoEntry `json:"repos,omitempty"`
}

// ParseTrustEnv parses an opt-in boolean environment variable.
// ok is true when val is explicitly set to a recognized true or false token.
func ParseTrustEnv(val string) (trusted, ok bool) {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

// TrustedReposFile returns the path to trusted_repos.json for utaHome.
// When utaHome is empty, it falls back to $UTA_HOME or ~/.uta.
func TrustedReposFile(utaHome string) string {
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
	return filepath.Join(home, TrustedReposFileName)
}

// IsRepoTrusted reports whether workdir is explicitly trusted via
// UTA_TRUST_REPO or the workspace trust store (~/.uta/trusted_repos.json).
// Untrusted is always the default; malformed or unreadable trust stores fail
// closed.
func IsRepoTrusted(workdir, utaHome string) bool {
	if trusted, ok := ParseTrustEnv(os.Getenv(TrustRepoEnv)); ok {
		return trusted
	}
	if strings.TrimSpace(workdir) == "" {
		return false
	}
	target := normalizeTrustPath(workdir)
	if target == "" {
		return false
	}
	file := TrustedReposFile(utaHome)
	if file == "" {
		return false
	}
	entries, err := readTrustedRepoPaths(file)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if sameTrustPath(target, entry) {
			return true
		}
	}
	return false
}

// TrustRepo records workdir in utaHome's trusted_repos.json.
func TrustRepo(workdir, utaHome string) error {
	target := normalizeTrustPath(workdir)
	if target == "" {
		return errors.New("sandbox: cannot trust empty repository path")
	}
	file := TrustedReposFile(utaHome)
	if file == "" {
		return errors.New("sandbox: cannot determine trusted_repos.json path")
	}
	store, err := loadTrustedReposStore(file)
	if err != nil {
		return err
	}
	for _, existing := range store.Repos {
		if sameTrustPath(target, normalizeTrustPath(existing.Path)) {
			return nil
		}
	}
	store.Version = 1
	store.Repos = append(store.Repos, TrustedRepoEntry{
		Path:      target,
		TrustedAt: time.Now().UTC(),
	})
	return writeTrustedReposStore(file, store)
}

// UntrustRepo removes workdir from utaHome's trusted_repos.json.
func UntrustRepo(workdir, utaHome string) error {
	target := normalizeTrustPath(workdir)
	if target == "" {
		return nil
	}
	file := TrustedReposFile(utaHome)
	if file == "" {
		return nil
	}
	store, err := loadTrustedReposStore(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	kept := store.Repos[:0]
	for _, existing := range store.Repos {
		if !sameTrustPath(target, normalizeTrustPath(existing.Path)) {
			kept = append(kept, existing)
		}
	}
	store.Version = 1
	store.Repos = kept
	return writeTrustedReposStore(file, store)
}

func normalizeTrustPath(p string) string {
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
	return canon(absolute(p, ""))
}

func sameTrustPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if foldCase {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// readTrustedRepoPaths reads canonical trusted repo paths from file.
// Supports the structured TrustedReposStore format as well as a JSON array of
// path strings or a {"path": true} map.
func readTrustedRepoPaths(file string) ([]string, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return nil, nil
	}
	var out []string
	add := func(p string) {
		if norm := normalizeTrustPath(p); norm != "" {
			out = appendUnique(out, norm)
		}
	}
	// Format 1: ["path1", "path2"]
	if raw[0] == '[' {
		var list []string
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, err
		}
		for _, p := range list {
			add(p)
		}
		return out, nil
	}
	// Format 2: {"version": 1, "repos": [{"path": "..."}]} or {"repos": ["..."]}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	if reposRaw, ok := obj["repos"]; ok {
		var entries []TrustedRepoEntry
		if err := json.Unmarshal(reposRaw, &entries); err == nil {
			for _, e := range entries {
				add(e.Path)
			}
			return out, nil
		}
		var list []string
		if err := json.Unmarshal(reposRaw, &list); err != nil {
			return nil, err
		}
		for _, p := range list {
			add(p)
		}
		return out, nil
	}
	// Format 3: {"/path/to/repo": true}
	for k, v := range obj {
		var allowed bool
		if err := json.Unmarshal(v, &allowed); err == nil && allowed {
			add(k)
		}
	}
	return out, nil
}

func loadTrustedReposStore(file string) (TrustedReposStore, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return TrustedReposStore{Version: 1}, nil
		}
		return TrustedReposStore{}, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return TrustedReposStore{Version: 1}, nil
	}
	var store TrustedReposStore
	if err := json.Unmarshal(raw, &store); err == nil && (len(store.Repos) > 0 || store.Version != 0) {
		return store, nil
	}
	paths, err := readTrustedRepoPaths(file)
	if err != nil {
		return TrustedReposStore{}, fmt.Errorf("sandbox: read %s: %w", file, err)
	}
	store.Version = 1
	for _, p := range paths {
		store.Repos = append(store.Repos, TrustedRepoEntry{Path: p})
	}
	return store, nil
}

func writeTrustedReposStore(file string, store TrustedReposStore) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".trusted_repos-*.tmp")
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
