package engine

import (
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
