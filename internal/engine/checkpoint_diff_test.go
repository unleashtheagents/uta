package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

func TestRecordWorkdirDiffCheckpoints_TruncatedBeforeNeverSynthesizesDeletions(t *testing.T) {
	deps := newTestDeps(t)
	sup := New(deps)

	workdir := t.TempDir()
	// Pre-existing files on disk.
	if err := os.WriteFile(filepath.Join(workdir, "keep.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "beyond_cap.txt"), []byte("pre-existing beyond 32MB cap"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := deps.Store.CreateSession(store.Session{
		ID: "sess-trunc-1", Goal: "g", Worker: "claude", Status: "running", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate a truncated before-snapshot that captured keep.txt before hitting
	// the 32 MiB cap, so beyond_cap.txt was not in beforeSnap.files.
	before := &workdirSnapshot{
		files:     map[string][]byte{"keep.txt": []byte("original")},
		skipped:   map[string]bool{},
		truncated: true,
	}

	// Modify keep.txt; leave beyond_cap.txt untouched.
	if err := os.WriteFile(filepath.Join(workdir, "keep.txt"), []byte("modified"), 0o644); err != nil {
		t.Fatal(err)
	}

	sup.recordWorkdirDiffCheckpoints("sess-trunc-1", "st-1", "claude", workdir, before)

	cps, err := deps.Store.ListFileCheckpoints("sess-trunc-1")
	if err != nil {
		t.Fatalf("ListFileCheckpoints: %v", err)
	}
	if len(cps) != 1 {
		t.Fatalf("expected exactly 1 checkpoint (keep.txt), got %d: %+v", len(cps), cps)
	}
	if cps[0].Path != "keep.txt" || !cps[0].Existed {
		t.Fatalf("unexpected checkpoint: %+v", cps[0])
	}
}

func TestRecordWorkdirDiffCheckpoints_SkippedLargeFileNotMarkedNew(t *testing.T) {
	deps := newTestDeps(t)
	sup := New(deps)

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "big.txt"), []byte("now small"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "brand_new.txt"), []byte("created"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := deps.Store.CreateSession(store.Session{
		ID: "sess-skip-1", Goal: "g", Worker: "claude", Status: "running", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate big.txt having exceeded maxCheckpointFileSize during beforeSnap.
	before := &workdirSnapshot{
		files:     map[string][]byte{},
		skipped:   map[string]bool{"big.txt": true},
		truncated: false,
	}
	sup.recordWorkdirDiffCheckpoints("sess-skip-1", "st-1", "claude", workdir, before)

	cps, err := deps.Store.ListFileCheckpoints("sess-skip-1")
	if err != nil {
		t.Fatalf("ListFileCheckpoints: %v", err)
	}
	if len(cps) != 1 || cps[0].Path != "brand_new.txt" || cps[0].Existed {
		t.Fatalf("expected only brand_new.txt with Existed=false, got %+v", cps)
	}
}
