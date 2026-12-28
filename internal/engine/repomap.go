package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// RepoMap is a lightweight, zero-subprocess structural summary of a working
// directory injected into the AI Director planner so decomposition names real
// packages, files, rules, and verification commands without burning tokens on
// blind guesswork.
type RepoMap struct {
	Root         string
	Tree         []string
	VerifyCmd    string
	Languages    []string
	RulesSnippet string
}

var ignoredRepoDirs = map[string]bool{
	".git": true, ".uta": true, "node_modules": true, ".venv": true, "venv": true,
	"vendor": true, "dist": true, "build": true, "target": true, "__pycache__": true,
	".next": true, ".turbo": true, ".pytest_cache": true, "coverage": true,
}

const (
	repoMapMaxDepth    = 3
	repoMapSubdirDirs  = 24
	repoMapSubdirFiles = 8
)

// BuildRepoMap walks up to depth 3 (capped at maxEntries) under workdir in
// breadth-first order with a per-directory cap and basic .gitignore awareness,
// ensuring top-level files and sibling packages are never starved by a single
// dense directory. It also detects the primary build/test toolchain and
// workspace rule headers.
func BuildRepoMap(workdir string, maxEntries int) RepoMap {
	if strings.TrimSpace(workdir) == "" {
		return RepoMap{}
	}
	info, err := os.Stat(workdir)
	if err != nil || !info.IsDir() {
		return RepoMap{}
	}
	if maxEntries <= 0 {
		maxEntries = 100
	}

	rm := RepoMap{Root: workdir}
	langSeen := map[string]bool{}
	ignoreRules := loadGitignoreRules(workdir)

	type treeItem struct {
		rel   string
		isDir bool
	}

	readFiltered := func(rel string, depth int) (dirs []treeItem, files []treeItem) {
		dir := workdir
		if rel != "" {
			dir = filepath.Join(workdir, filepath.FromSlash(rel))
		}
		entries, rerr := os.ReadDir(dir)
		if rerr != nil {
			return nil, nil
		}
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".DS_Store") {
				continue
			}
			entryRel := name
			if rel != "" {
				entryRel = rel + "/" + name
			}
			isDir := e.IsDir()
			if isDir {
				if ignoredRepoDirs[name] || (strings.HasPrefix(name, ".") && name != ".github" && name != ".agents") {
					continue
				}
			}
			if ignoreRules.ignored(entryRel, name, isDir) {
				continue
			}
			if isDir {
				dirs = append(dirs, treeItem{rel: entryRel, isDir: true})
			} else {
				files = append(files, treeItem{rel: entryRel, isDir: false})
				recordRepoLanguage(langSeen, name)
			}
		}
		sort.Slice(dirs, func(i, j int) bool {
			di := strings.HasPrefix(path.Base(dirs[i].rel), ".")
			dj := strings.HasPrefix(path.Base(dirs[j].rel), ".")
			if di != dj {
				return !di // surface non-dot dirs (cmd/, internal/) before .agents/.github
			}
			return dirs[i].rel < dirs[j].rel
		})
		sort.Slice(files, func(i, j int) bool {
			return files[i].rel < files[j].rel
		})
		return dirs, files
	}

	// Depth 1 (root): keep both top-level directories and top-level files visible.
	rootDirs, rootFiles := readFiltered("", 1)
	var currentLevel []string
	if len(rootDirs)+len(rootFiles) <= maxEntries {
		for _, d := range rootDirs {
			rm.Tree = append(rm.Tree, d.rel+"/")
			currentLevel = append(currentLevel, d.rel)
		}
		for _, f := range rootFiles {
			rm.Tree = append(rm.Tree, f.rel)
		}
	} else {
		dirBudget := maxEntries / 2
		if dirBudget < 1 {
			dirBudget = 1
		}
		if len(rootDirs) < dirBudget {
			dirBudget = len(rootDirs)
		}
		fileBudget := maxEntries - dirBudget
		if len(rootFiles) < fileBudget {
			fileBudget = len(rootFiles)
			dirBudget = maxEntries - fileBudget
			if dirBudget > len(rootDirs) {
				dirBudget = len(rootDirs)
			}
		}
		for _, d := range rootDirs[:dirBudget] {
			rm.Tree = append(rm.Tree, d.rel+"/")
			currentLevel = append(currentLevel, d.rel)
		}
		for _, f := range rootFiles[:fileBudget] {
			rm.Tree = append(rm.Tree, f.rel)
		}
	}

	// Depth 2..repoMapMaxDepth: breadth-first with per-directory cap and
	// round-robin fair share across siblings at the same depth so one dense
	// directory cannot starve sibling packages.
	for depth := 2; depth <= repoMapMaxDepth && len(currentLevel) > 0 && len(rm.Tree) < maxEntries; depth++ {
		candidates := make([][]treeItem, len(currentLevel))
		totalCandidates := 0
		for i, parentRel := range currentLevel {
			dirs, files := readFiltered(parentRel, depth)
			if len(dirs) > repoMapSubdirDirs {
				dirs = dirs[:repoMapSubdirDirs]
			}
			if len(files) > repoMapSubdirFiles {
				files = files[:repoMapSubdirFiles]
			}
			merged := make([]treeItem, 0, len(dirs)+len(files))
			merged = append(merged, dirs...)
			merged = append(merged, files...)
			candidates[i] = merged
			totalCandidates += len(merged)
		}

		remaining := maxEntries - len(rm.Tree)
		alloc := make([]int, len(currentLevel))
		if totalCandidates <= remaining {
			for i := range candidates {
				alloc[i] = len(candidates[i])
			}
		} else {
			used := 0
			for used < remaining {
				progressed := false
				for i := range candidates {
					if alloc[i] < len(candidates[i]) && used < remaining {
						alloc[i]++
						used++
						progressed = true
					}
				}
				if !progressed {
					break
				}
			}
		}

		var nextLevel []string
		for i, items := range candidates {
			for _, item := range items[:alloc[i]] {
				if item.isDir {
					rm.Tree = append(rm.Tree, item.rel+"/")
					if depth < repoMapMaxDepth {
						nextLevel = append(nextLevel, item.rel)
					}
				} else {
					rm.Tree = append(rm.Tree, item.rel)
				}
			}
		}
		currentLevel = nextLevel
	}

	for l := range langSeen {
		rm.Languages = append(rm.Languages, l)
	}
	sort.Strings(rm.Languages)
	rm.VerifyCmd = detectVerifyCommand(workdir)
	rm.RulesSnippet = readWorkspaceRulesSnippet(workdir, 1000)
	return rm
}

func recordRepoLanguage(langSeen map[string]bool, name string) {
	switch filepath.Ext(name) {
	case ".go":
		langSeen["Go"] = true
	case ".ts", ".tsx":
		langSeen["TypeScript"] = true
	case ".js", ".jsx":
		langSeen["JavaScript"] = true
	case ".py":
		langSeen["Python"] = true
	case ".rs":
		langSeen["Rust"] = true
	case ".sol":
		langSeen["Solidity"] = true
	}
}

type gitignoreRule struct {
	pattern string
	dirOnly bool
	rooted  bool
	hasPath bool
	negate  bool
}

type gitignoreRules []gitignoreRule

func loadGitignoreRules(workdir string) gitignoreRules {
	raw, err := os.ReadFile(filepath.Join(workdir, ".gitignore"))
	if err != nil {
		return nil
	}
	var rules gitignoreRules
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var r gitignoreRule
		if strings.HasPrefix(line, "!") {
			r.negate = true
			line = strings.TrimPrefix(line, "!")
		}
		if strings.HasPrefix(line, "**/") {
			line = strings.TrimPrefix(line, "**/")
		} else if strings.HasPrefix(line, "/") {
			r.rooted = true
			line = strings.TrimPrefix(line, "/")
		} else if strings.HasPrefix(line, "./") {
			r.rooted = true
			line = strings.TrimPrefix(line, "./")
		}
		if strings.HasSuffix(line, "/**") {
			r.dirOnly = true
			line = strings.TrimSuffix(line, "/**")
		} else if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		r.pattern = line
		r.hasPath = strings.Contains(line, "/")
		rules = append(rules, r)
	}
	return rules
}

func (rules gitignoreRules) ignored(rel, base string, isDir bool) bool {
	if len(rules) == 0 {
		return false
	}
	ignored := false
	for _, r := range rules {
		if r.dirOnly && !isDir {
			continue
		}
		if r.matches(rel, base) {
			ignored = !r.negate
		}
	}
	return ignored
}

func (r gitignoreRule) matches(rel, base string) bool {
	if r.rooted || r.hasPath {
		if ok, err := path.Match(r.pattern, rel); err == nil && ok {
			return true
		}
		return rel == r.pattern
	}
	if ok, err := path.Match(r.pattern, base); err == nil && ok {
		return true
	}
	return base == r.pattern
}

func detectVerifyCommand(workdir string) string {
	exists := func(rel string) bool {
		_, err := os.Stat(filepath.Join(workdir, rel))
		return err == nil
	}
	switch {
	case exists("go.mod"):
		return "go test ./..."
	case exists("foundry.toml"):
		return "forge test"
	case exists("Cargo.toml"):
		return "cargo test"
	case exists("package.json"):
		if raw, err := os.ReadFile(filepath.Join(workdir, "package.json")); err == nil {
			var pkg struct {
				Scripts map[string]string `json:"scripts"`
			}
			if json.Unmarshal(raw, &pkg) == nil {
				if t := strings.TrimSpace(pkg.Scripts["test"]); t != "" && !strings.Contains(t, "no test specified") {
					return "npm test"
				}
			}
		}
	case exists("pytest.ini") || exists("pyproject.toml"):
		return "pytest -q"
	}
	if raw, err := os.ReadFile(filepath.Join(workdir, "Makefile")); err == nil {
		text := string(raw)
		if strings.Contains(text, "\ntest:") || strings.HasPrefix(text, "test:") {
			return "make test"
		}
	}
	return ""
}

func readWorkspaceRulesSnippet(workdir string, maxChars int) string {
	for _, fname := range []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md"} {
		raw, err := os.ReadFile(filepath.Join(workdir, fname))
		if err != nil {
			continue
		}
		s := strings.TrimSpace(string(raw))
		if s == "" {
			continue
		}
		if len(s) > maxChars {
			s = s[:maxChars] + "…"
		}
		return fname + ":\n" + s
	}
	return ""
}

// Render formats the RepoMap as a compact prompt block, or "" when empty.
func (r RepoMap) Render() string {
	if len(r.Tree) == 0 && r.VerifyCmd == "" && r.RulesSnippet == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Repository Structural Map\n")
	if len(r.Languages) > 0 {
		b.WriteString("- Languages: " + strings.Join(r.Languages, ", ") + "\n")
	}
	if r.VerifyCmd != "" {
		fmt.Fprintf(&b, "- Detected Verification Command: `%s`\n", r.VerifyCmd)
	}
	if len(r.Tree) > 0 {
		b.WriteString("- Workspace Layout:\n  ")
		b.WriteString(strings.Join(r.Tree, "\n  "))
		b.WriteString("\n")
	}
	if r.RulesSnippet != "" {
		b.WriteString("- Workspace Rules Summary:\n")
		b.WriteString(r.RulesSnippet)
		b.WriteString("\n")
	}
	b.WriteString("\n")
	return b.String()
}
