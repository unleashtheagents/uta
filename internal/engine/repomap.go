package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// RepoMap is a lightweight, zero-subprocess structural summary of a working
// directory injected into the AI Director planner so decomposition names real
// packages, files, rules, and verification commands without burning tokens on
// blind guesswork.
type RepoMap struct {
	Root          string
	Tree          []string
	VerifyCmd     string
	Languages     []string
	RulesSnippet  string
}

var ignoredRepoDirs = map[string]bool{
	".git": true, ".uta": true, "node_modules": true, ".venv": true, "venv": true,
	"vendor": true, "dist": true, "build": true, "target": true, "__pycache__": true,
	".next": true, ".turbo": true, ".pytest_cache": true, "coverage": true,
}

// BuildRepoMap walks up to depth 3 (capped at maxEntries) under workdir and
// detects the primary build/test toolchain plus workspace rule headers.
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
	var walk func(rel string, depth int)
	walk = func(rel string, depth int) {
		if len(rm.Tree) >= maxEntries || depth > 3 {
			return
		}
		dir := workdir
		if rel != "" {
			dir = filepath.Join(workdir, rel)
		}
		entries, rerr := os.ReadDir(dir)
		if rerr != nil {
			return
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].IsDir() != entries[j].IsDir() {
				return entries[i].IsDir()
			}
			return entries[i].Name() < entries[j].Name()
		})
		for _, e := range entries {
			if len(rm.Tree) >= maxEntries {
				break
			}
			name := e.Name()
			if strings.HasPrefix(name, ".DS_Store") {
				continue
			}
			if e.IsDir() {
				if ignoredRepoDirs[name] || (strings.HasPrefix(name, ".") && name != ".github" && name != ".agents") {
					continue
				}
				entryRel := name
				if rel != "" {
					entryRel = filepath.ToSlash(filepath.Join(rel, name))
				}
				rm.Tree = append(rm.Tree, entryRel+"/")
				walk(entryRel, depth+1)
				continue
			}
			entryRel := name
			if rel != "" {
				entryRel = filepath.ToSlash(filepath.Join(rel, name))
			}
			rm.Tree = append(rm.Tree, entryRel)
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
	}
	walk("", 1)

	for l := range langSeen {
		rm.Languages = append(rm.Languages, l)
	}
	sort.Strings(rm.Languages)
	rm.VerifyCmd = detectVerifyCommand(workdir)
	rm.RulesSnippet = readWorkspaceRulesSnippet(workdir, 1000)
	return rm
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
