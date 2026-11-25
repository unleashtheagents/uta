//go:build unix

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestHoldDir(t *testing.T) {
	work := tree(t, "real/keep.txt")
	dir := filepath.Join(work, ".uta")

	// Missing: a placeholder appears, and goes when the last user is done.
	first, err := holdDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSticky == 0 {
		t.Fatalf("no placeholder: %v %v", info, err)
	}
	second, err := holdDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	first()
	if _, err := os.Lstat(dir); err != nil {
		t.Fatal("the placeholder went away while a second command still used it")
	}
	second()
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the placeholder was left behind: %v", err)
	}

	// A marker of a process that is gone does not keep the placeholder.
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Skip(err)
	}
	stale, _ := holdDir(dir)
	os.WriteFile(filepath.Join(dir, holdPrefix+itoa(dead.Process.Pid)+"-1"), nil, 0o644)
	again, err := holdDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	stale()
	again()
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		entries, _ := os.ReadDir(dir)
		t.Fatalf("a stale marker kept the placeholder: %v", entries)
	}

	// A real directory is left alone.
	real := filepath.Join(work, "real")
	release, err := holdDir(real)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if entries, _ := os.ReadDir(real); len(entries) != 1 {
		t.Errorf("a real directory was changed: %v", entries)
	}

	// A link cannot be protected: refuse.
	link := filepath.Join(work, "link")
	if os.Symlink(real, link) == nil {
		if _, err := holdDir(link); err == nil {
			t.Error("a symbolic link was accepted")
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
