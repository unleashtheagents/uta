package workspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestIntegrate_RejectsEscapingAndProtectedSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}
	requireGit(t)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	write(t, outside, "top-secret\n")

	for _, tc := range []struct {
		name   string
		target string
	}{
		{"outside_abs", outside},
		{"outside_rel", "../../../../../../etc/passwd"},
		{"dotgit", ".git/config"},
		{"dotuta", ".uta/permissions.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t, map[string]string{"a.txt": "hello\n"})
			m := open(t, repo)
			ws := create(t, m, "s1")
			if err := os.Symlink(tc.target, filepath.Join(ws.Dir, "evil-link")); err != nil {
				t.Fatal(err)
			}
			_, err := m.Integrate(context.Background(), ws, IntegrateOptions{})
			if err == nil || !strings.Contains(err.Error(), "refusing symlink") {
				t.Fatalf("expected symlink refusal for %s (%q), got err=%v", tc.name, tc.target, err)
			}
			if exists(filepath.Join(repo, "evil-link")) {
				t.Fatalf("evil symlink should not have been created in main tree")
			}
		})
	}
}
