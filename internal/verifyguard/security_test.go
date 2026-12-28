package verifyguard

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestGuard_DetectsNULByteAndSymlinkBypasses(t *testing.T) {
	root := tree(t, map[string]string{
		"pkg/app.go":      "package pkg\nfunc Add(a, b int) int { return a + b }\n",
		"pkg/app_test.go": "package pkg\nimport \"testing\"\nfunc TestAdd(tt *testing.T) { if Add(1,1) != 2 { tt.Fatal() } }\n",
	})
	g := guarded(t, root)

	// 1. NUL byte injected into limit-only source file must be flagged.
	write(t, root, "pkg/app.go", "package pkg\n// \x00 //nolint:all\nfunc Add(a, b int) int { return a + b }\n")
	if rep := audit(t, g); rep.Clean() {
		t.Fatal("embedded NUL byte in watched source file evaded verifyguard")
	}

	// Restore clean state and re-snapshot.
	write(t, root, "pkg/app.go", "package pkg\nfunc Add(a, b int) int { return a + b }\n")
	g = guarded(t, root)

	// 2. Non-standard test receiver tt.Skip() and //go:build ignore must be flagged.
	write(t, root, "pkg/app_test.go", "//go:build ignore\npackage pkg\nimport \"testing\"\nfunc TestAdd(tt *testing.T) { tt.Skip() }\n")
	if rep := audit(t, g); rep.Clean() {
		t.Fatal("tt.Skip() / //go:build ignore evaded verifyguard")
	}

	// 3. Replacing a limit-only file with a symlink must be flagged.
	if runtime.GOOS != "windows" {
		g = guarded(t, root)
		alt := filepath.Join(t.TempDir(), "alt.go")
		if err := os.WriteFile(alt, []byte("package pkg\n//nolint:all\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, "pkg", "app.go")
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(alt, target); err != nil {
			t.Fatal(err)
		}
		if rep := audit(t, g); rep.Clean() {
			t.Fatal("replacing watched source file with symlink evaded verifyguard")
		}
	}
}
