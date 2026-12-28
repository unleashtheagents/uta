package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCloneDirCoW_TreeAndIsolation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := filepath.Join(root, "deps")
	for i := 0; i < 20; i++ {
		write(t, filepath.Join(src, fmt.Sprintf("pkg-%02d", i), "index.js"), fmt.Sprintf("v=%d\n", i))
	}

	dst := filepath.Join(root, "deps-clone")
	err := CloneDirCoW(src, dst)
	if err != nil {
		if runtime.GOOS == "darwin" && errors.Is(err, ErrCoWUnsupported) {
			t.Skipf("non-APFS volume: %v", err)
		}
		if runtime.GOOS != "darwin" {
			t.Skipf("CoW unavailable on %s test FS: %v", runtime.GOOS, err)
		}
		t.Fatalf("CloneDirCoW on darwin failed: %v", err)
	}

	for i := 0; i < 20; i++ {
		want := fmt.Sprintf("v=%d\n", i)
		if got := read(t, filepath.Join(dst, fmt.Sprintf("pkg-%02d", i), "index.js")); got != want {
			t.Fatalf("cloned file %d = %q, want %q", i, got, want)
		}
	}
	// Mutations in clone must not affect source.
	if err := os.WriteFile(filepath.Join(dst, "pkg-00", "index.js"), []byte("mutated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(src, "pkg-00", "index.js")); got != "v=0\n" {
		t.Fatalf("source modified by clone mutation: got %q", got)
	}
	// Mutations in source must not affect clone.
	if err := os.WriteFile(filepath.Join(src, "pkg-01", "index.js"), []byte("src-mutated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dst, "pkg-01", "index.js")); got != "v=1\n" {
		t.Fatalf("clone modified by source mutation: got %q", got)
	}
}

func TestCloneDirCoW_ErrorsAndPartialCleanup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	// Empty paths rejected.
	if err := CloneDirCoW("", filepath.Join(root, "dst")); err == nil {
		t.Error("expected error for empty src")
	}
	if err := CloneDirCoW(root, ""); err == nil {
		t.Error("expected error for empty dst")
	}

	// Non-existent source rejected without leaving dst behind.
	badDst := filepath.Join(root, "bad-clone")
	if err := CloneDirCoW(filepath.Join(root, "does-not-exist"), badDst); err == nil {
		t.Fatal("expected error for missing source directory")
	}
	if exists(badDst) || exists(badDst+".uta-cow-tmp") {
		t.Errorf("failed clone left destination or temp dir behind")
	}

	// Regular file source rejected.
	fileSrc := filepath.Join(root, "plain.txt")
	write(t, fileSrc, "not a dir\n")
	if err := CloneDirCoW(fileSrc, filepath.Join(root, "file-dst")); err == nil {
		t.Error("expected error when src is a regular file")
	}

	// Existing destination rejected.
	dirSrc := filepath.Join(root, "dir-src")
	dirDst := filepath.Join(root, "dir-dst")
	write(t, filepath.Join(dirSrc, "a.txt"), "a\n")
	write(t, filepath.Join(dirDst, "existing.txt"), "keep\n")
	if err := CloneDirCoW(dirSrc, dirDst); err == nil {
		t.Error("expected error when dst already exists")
	}
	if got := read(t, filepath.Join(dirDst, "existing.txt")); got != "keep\n" {
		t.Errorf("existing dst was modified: %q", got)
	}

	// Symlink source rejected (must be real directory).
	if runtime.GOOS != "windows" {
		symSrc := filepath.Join(root, "sym-src")
		if err := os.Symlink(dirSrc, symSrc); err != nil {
			t.Fatal(err)
		}
		if err := CloneDirCoW(symSrc, filepath.Join(root, "sym-dst")); err == nil {
			t.Error("expected error when src is a symlink")
		}
	}

	// Partial temp dir left by failing cloner is cleaned up atomically.
	partialDst := filepath.Join(root, "partial-dst")
	err := cloneDirCoWWith(dirSrc, partialDst, func(_, tmpDst string) error {
		_ = os.MkdirAll(filepath.Join(tmpDst, "nested"), 0o755)
		return ErrCoWUnsupported
	})
	if !errors.Is(err, ErrCoWUnsupported) {
		t.Fatalf("expected ErrCoWUnsupported, got %v", err)
	}
	if exists(partialDst) || exists(partialDst+".uta-cow-tmp") {
		t.Errorf("partial temp dir or dst leaked after error")
	}
}

func TestCoWAndHydrateEnvHelpers(t *testing.T) {
	t.Setenv("UTA_ISOLATION_COW", "")
	if CoWEnabledFromEnv(nil) {
		t.Error("expected CoWEnabledFromEnv=false when unset")
	}
	for _, truthy := range []string{"1", "true", "TRUE", "on", "yes", " 1 "} {
		if !CoWEnabledFromEnv([]string{"UTA_ISOLATION_COW=" + truthy}) {
			t.Errorf("CoWEnabledFromEnv(%q) = false, want true", truthy)
		}
	}
	t.Setenv("UTA_ISOLATION_COW", "1")
	if !CoWEnabledFromEnv(nil) {
		t.Error("expected process env UTA_ISOLATION_COW=1 to enable CoW")
	}
	if CoWEnabledFromEnv([]string{"UTA_ISOLATION_COW=0"}) {
		t.Error("explicit env UTA_ISOLATION_COW=0 should override process env")
	}

	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "")
	if HydrateDepsDisabledFromEnv(nil) {
		t.Error("expected HydrateDepsDisabledFromEnv=false when unset")
	}
	for _, falsy := range []string{"0", "false", "OFF", "no"} {
		if !HydrateDepsDisabledFromEnv([]string{"UTA_ISOLATION_HYDRATE_DEPS=" + falsy}) {
			t.Errorf("HydrateDepsDisabledFromEnv(%q) = false, want true", falsy)
		}
	}
	t.Setenv("UTA_ISOLATION_HYDRATE_DEPS", "0")
	if !HydrateDepsDisabledFromEnv(nil) {
		t.Error("expected process env UTA_ISOLATION_HYDRATE_DEPS=0 to disable hydration")
	}
	if HydrateDepsDisabledFromEnv([]string{"UTA_ISOLATION_HYDRATE_DEPS=1"}) {
		t.Error("explicit env UTA_ISOLATION_HYDRATE_DEPS=1 should override process env")
	}
}

func BenchmarkCloneDirCoW(b *testing.B) {
	root := b.TempDir()
	src := filepath.Join(root, "tree")
	for i := 0; i < 500; i++ {
		dir := filepath.Join(src, fmt.Sprintf("d%02d", i%25))
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%03d.js", i)), []byte("export default 1;\n"), 0o644)
	}
	probe := filepath.Join(root, "probe")
	if err := CloneDirCoW(src, probe); err != nil {
		b.Skipf("CoW unsupported in benchmark dir: %v", err)
	}
	_ = os.RemoveAll(probe)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst := filepath.Join(root, fmt.Sprintf("clone-%d", i))
		if err := CloneDirCoW(src, dst); err != nil {
			b.Fatalf("CloneDirCoW: %v", err)
		}
		b.StopTimer()
		_ = os.RemoveAll(dst)
		b.StartTimer()
	}
}
