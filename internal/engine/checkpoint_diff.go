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

type workdirSnapshot map[string][]byte

// captureWorkdirSnapshot records a lightweight in-memory map of regular text/code
// files under workdir before an external CLI provider (claude, agy, codex, gemini)
// executes in-place, so post-run diffs can populate file_checkpoints and enable
// `uta undo` across every provider — not just native HTTP tool loops.
func captureWorkdirSnapshot(workdir string) workdirSnapshot {
	if strings.TrimSpace(workdir) == "" {
		return nil
	}
	info, err := os.Stat(workdir)
	if err != nil || !info.IsDir() {
		return nil
	}
	snap := workdirSnapshot{}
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
		st, serr := d.Info()
		if serr != nil || st.Size() > maxCheckpointFileSize {
			return nil
		}
		if total+st.Size() > maxCheckpointTotalSize {
			return filepath.SkipAll
		}
		rel, rerr := filepath.Rel(workdir, full)
		if rerr != nil || strings.HasPrefix(rel, "..") {
			return nil
		}
		data, rerr := os.ReadFile(full)
		if rerr != nil {
			return nil
		}
		snap[filepath.ToSlash(rel)] = data
		total += int64(len(data))
		return nil
	})
	return snap
}

// recordWorkdirDiffCheckpoints compares workdir after a CLI provider call
// against beforeSnap and writes FileCheckpoint rows for any added, edited, or
// deleted files.
func (s *Supervisor) recordWorkdirDiffCheckpoints(sessionID, subtaskID, toolLabel, workdir string, beforeSnap workdirSnapshot) {
	if beforeSnap == nil || s.deps.Store == nil || s.deps.Blobs == nil || sessionID == "" {
		return
	}
	afterSnap := captureWorkdirSnapshot(workdir)
	if afterSnap == nil {
		return
	}

	// Modified or deleted files.
	for rel, beforeBytes := range beforeSnap {
		afterBytes, existsNow := afterSnap[rel]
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

	// Newly created files.
	for rel := range afterSnap {
		if _, existedBefore := beforeSnap[rel]; existedBefore {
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
