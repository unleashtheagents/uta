package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildRepoMap_DetectsGoLayoutAndRules(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Always run table-driven tests."), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "internal", "api"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "internal", "api", "handler.go"), []byte("package api\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o755)

	rm := BuildRepoMap(dir, 50)
	if rm.VerifyCmd != "go test ./..." {
		t.Errorf("VerifyCmd = %q, want go test ./...", rm.VerifyCmd)
	}
	rendered := rm.Render()
	for _, want := range []string{"Go", "go test ./...", "internal/api/handler.go", "Always run table-driven tests."} {
		if !strings.Contains(rendered, want) {
			t.Errorf("RepoMap missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "node_modules") {
		t.Errorf("RepoMap should skip node_modules:\n%s", rendered)
	}
}

func TestBuildRepoMap_BFSSurfacesRootFilesAndSiblingDirsDespiteDenseEarlierDir(t *testing.T) {
	dir := t.TempDir()

	// Create an alphabetically earlier directory with 200 files that would
	// completely starve DFS traversal.
	denseDir := filepath.Join(dir, "aaa")
	if err := os.MkdirAll(denseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if err := os.WriteFile(filepath.Join(denseDir, fmt.Sprintf("item_%03d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Also populate .github and docs with many files.
	for _, d := range []string{".github/workflows", "docs"} {
		full := filepath.Join(dir, filepath.FromSlash(d))
		_ = os.MkdirAll(full, 0o755)
		for i := 0; i < 30; i++ {
			_ = os.WriteFile(filepath.Join(full, fmt.Sprintf("f_%02d.md", i)), []byte("doc"), 0o644)
		}
	}

	// Top-level manifest/docs and sibling packages.
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("# App\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"app"}`), 0o644)

	for _, rel := range []string{
		"cmd/app/main.go",
		"internal/api/handler.go",
		"internal/store/dao.go",
		"internal/engine/supervisor.go",
		"scripts/release.sh",
		"tests/e2e_test.go",
	} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		_ = os.WriteFile(full, []byte("package x\n"), 0o644)
	}

	rm := BuildRepoMap(dir, 50)
	if len(rm.Tree) > 50 {
		t.Fatalf("len(rm.Tree) = %d, exceeded maxEntries 50", len(rm.Tree))
	}

	treeSet := map[string]bool{}
	for _, entry := range rm.Tree {
		treeSet[entry] = true
	}

	mustContain := []string{
		"go.mod",
		"README.md",
		"package.json",
		"aaa/",
		"cmd/",
		"internal/",
		"scripts/",
		"tests/",
		"cmd/app/",
		"internal/api/",
		"internal/store/",
		"internal/engine/",
		"scripts/release.sh",
		"tests/e2e_test.go",
	}
	for _, want := range mustContain {
		if !treeSet[want] {
			t.Errorf("BFS RepoMap missing %q; got tree:\n%s", want, strings.Join(rm.Tree, "\n"))
		}
	}
	foundGo := false
	for _, l := range rm.Languages {
		if l == "Go" {
			foundGo = true
		}
	}
	if !foundGo {
		t.Errorf("expected Go in Languages, got %v", rm.Languages)
	}
}

func TestBuildRepoMap_RespectsGitignore(t *testing.T) {
	dir := t.TempDir()
	gitignore := strings.Join([]string{
		"# comment",
		"generated/",
		"/rooted_cache/",
		"*.tmp",
		"!keep.tmp",
		"docs/secret.md",
	}, "\n") + "\n"
	_ = os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(gitignore), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "scratch.tmp"), []byte("ignore"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "keep.tmp"), []byte("keep"), 0o644)

	for _, rel := range []string{
		"generated/big.go",
		"rooted_cache/a.txt",
		"sub/rooted_cache/ok.txt",
		"docs/public.md",
		"docs/secret.md",
		"internal/core/app.go",
	} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		_ = os.WriteFile(full, []byte("x"), 0o644)
	}

	rm := BuildRepoMap(dir, 80)
	rendered := rm.Render()

	for _, absent := range []string{"generated/", "generated/big.go", "scratch.tmp", "docs/secret.md"} {
		if strings.Contains(rendered, absent) {
			t.Errorf("RepoMap should skip gitignored entry %q:\n%s", absent, rendered)
		}
	}
	// Root-anchored /rooted_cache/ must be ignored at root, but not under sub/.
	for _, entry := range rm.Tree {
		if entry == "rooted_cache/" || strings.HasPrefix(entry, "rooted_cache/") {
			t.Errorf("RepoMap should skip rooted_cache/ at root, got %q", entry)
		}
	}
	for _, present := range []string{"keep.tmp", "docs/public.md", "sub/rooted_cache/", "internal/core/app.go"} {
		if !strings.Contains(rendered, present) {
			t.Errorf("RepoMap missing non-ignored entry %q:\n%s", present, rendered)
		}
	}
}
