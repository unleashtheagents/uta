package engine

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"

	"github.com/unleashtheagents/uta/internal/store"
)

const (
	maxCheckpointFileSize  = 2 * 1024 * 1024  // 2 MiB per file
	maxCheckpointTotalSize = 32 * 1024 * 1024 // 32 MiB total snapshot cap
)

type workdirSnapshot struct {
	files     map[string][]byte
	skipped   map[string]bool
	truncated bool
}

// captureWorkdirSnapshot records a lightweight in-memory map of regular text/code
// files under workdir before an external CLI provider (claude, agy, codex, gemini)
// executes in-place, so post-run diffs can populate file_checkpoints and enable
// `uta undo` across every provider — not just native HTTP tool loops.
func captureWorkdirSnapshot(workdir string) *workdirSnapshot {
	if strings.TrimSpace(workdir) == "" {
		return nil
	}
	info, err := os.Stat(workdir)
	if err != nil || !info.IsDir() {
		return nil
	}
	snap := &workdirSnapshot{
		files:   map[string][]byte{},
		skipped: map[string]bool{},
	}
	var total int64
	_ = filepath.WalkDir(workdir, func(full string, d os.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if full != workdir && (ignoredRepoDirs[name] || name == ".git" || name == ".uta") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, rerr := filepath.Rel(workdir, full)
		if rerr != nil || strings.HasPrefix(rel, "..") {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		st, serr := d.Info()
		if serr != nil || st.Size() > maxCheckpointFileSize {
			snap.skipped[relSlash] = true
			return nil
		}
		if total+st.Size() > maxCheckpointTotalSize {
			snap.truncated = true
			return filepath.SkipAll
		}
		data, rerr := os.ReadFile(full)
		if rerr != nil {
			snap.skipped[relSlash] = true
			return nil
		}
		snap.files[relSlash] = data
		total += int64(len(data))
		return nil
	})
	return snap
}

// recordWorkdirDiffCheckpoints compares workdir after a CLI provider call
// against beforeSnap and writes FileCheckpoint rows for any added, edited, or
// deleted files.
func (s *Supervisor) recordWorkdirDiffCheckpoints(sessionID, subtaskID, toolLabel, workdir string, beforeSnap *workdirSnapshot) {
	if beforeSnap == nil || s.deps.Store == nil || s.deps.Blobs == nil || sessionID == "" {
		return
	}
	afterSnap := captureWorkdirSnapshot(workdir)
	if afterSnap == nil {
		return
	}

	// Modified or deleted files.
	for rel, beforeBytes := range beforeSnap.files {
		afterBytes, existsNow := afterSnap.files[rel]
		if !existsNow && afterSnap.truncated {
			// A truncated after-walk may have skipped an existing file; check disk
			// directly so untouched files aren't misclassified as deleted.
			if diskBytes, rerr := os.ReadFile(filepath.Join(workdir, filepath.FromSlash(rel))); rerr == nil {
				afterBytes = diskBytes
				existsNow = true
			}
		}
		if existsNow && bytes.Equal(beforeBytes, afterBytes) {
			continue
		}
		ref, err := s.deps.Blobs.Put(beforeBytes, "checkpoint")
		if err != nil {
			continue
		}
		_, _ = s.deps.Store.InsertFileCheckpoint(store.FileCheckpoint{
			SessionID: sessionID,
			SubtaskID: subtaskID,
			Tool:      toolLabel,
			Path:      rel,
			Workdir:   workdir,
			Existed:   true,
			BeforeRef: ref,
		})
	}

	// Newly created files. Never synthesize Existed=false deletions when the
	// before-snapshot was truncated or skipped this file (e.g. >2 MiB): untouched
	// pre-existing files would otherwise be deleted by `uta undo`.
	if !beforeSnap.truncated {
		for rel := range afterSnap.files {
			if _, existedBefore := beforeSnap.files[rel]; existedBefore {
				continue
			}
			if beforeSnap.skipped[rel] {
				continue
			}
			_, _ = s.deps.Store.InsertFileCheckpoint(store.FileCheckpoint{
				SessionID: sessionID,
				SubtaskID: subtaskID,
				Tool:      toolLabel,
				Path:      rel,
				Workdir:   workdir,
				Existed:   false,
			})
		}
	}
}
