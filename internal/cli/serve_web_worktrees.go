package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/unleashtheagents/uta/internal/redact"
)

const maxWorktreeDiffBytes = 256 * 1024 // 256 KiB cap for diff responses

var safeWorktreeIDRe = regexp.MustCompile(`^wt-[0-9a-f]{12}$`)

// ---------------------------------------------------------------------------
// Worktrees & Checkpoints

type webWorktreeRow struct {
	ID           string `json:"id"`
	Path         string `json:"path"`
	Branch       string `json:"branch"`
	Head         string `json:"head"`
	IsMain       bool   `json:"is_main"`
	Dirty        bool   `json:"dirty"`
	FilesChanged int    `json:"files_changed"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
}

type webWorktreeDiffFile struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

func worktreeIDForPath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		clean = resolved
	}
	sum := sha256.Sum256([]byte(clean))
	return "wt-" + hex.EncodeToString(sum[:6])
}

func runGit(ctx context.Context, dir string, args ...string) ([]byte, string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), strings.TrimSpace(stderr.String()), err
}

func listGitWorktrees(ctx context.Context, workdir string) (bool, []webWorktreeRow) {
	if strings.TrimSpace(workdir) == "" {
		return false, []webWorktreeRow{}
	}
	if _, err := exec.LookPath("git"); err != nil {
		return false, []webWorktreeRow{}
	}
	topOut, _, err := runGit(ctx, workdir, "rev-parse", "--show-toplevel")
	if err != nil {
		return false, []webWorktreeRow{}
	}
	mainTop := strings.TrimSpace(string(topOut))
	if resolved, rerr := filepath.EvalSymlinks(mainTop); rerr == nil {
		mainTop = resolved
	}

	out, _, err := runGit(ctx, workdir, "worktree", "list", "--porcelain")
	if err != nil {
		return false, []webWorktreeRow{}
	}

	blocks := strings.Split(strings.TrimSpace(string(out)), "\n\n")
	rows := make([]webWorktreeRow, 0, len(blocks))
	for i, blk := range blocks {
		blk = strings.TrimSpace(blk)
		if blk == "" {
			continue
		}
		var wt webWorktreeRow
		for _, line := range strings.Split(blk, "\n") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				wt.Path = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
			case strings.HasPrefix(line, "HEAD "):
				wt.Head = strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
			case strings.HasPrefix(line, "branch "):
				br := strings.TrimSpace(strings.TrimPrefix(line, "branch "))
				wt.Branch = strings.TrimPrefix(br, "refs/heads/")
			case line == "detached":
				if wt.Branch == "" {
					wt.Branch = "(detached)"
				}
			}
		}
		if wt.Path == "" {
			continue
		}
		normPath := wt.Path
		if resolved, rerr := filepath.EvalSymlinks(normPath); rerr == nil {
			normPath = resolved
		}
		wt.ID = worktreeIDForPath(normPath)
		wt.IsMain = (i == 0) || (mainTop != "" && filepath.Clean(normPath) == filepath.Clean(mainTop))
		if len(wt.Head) > 12 {
			wt.Head = wt.Head[:12]
		}
		if st, serr := os.Stat(wt.Path); serr == nil && st.IsDir() {
			wt.Dirty, wt.FilesChanged, wt.Additions, wt.Deletions = inspectWorktreeStats(ctx, wt.Path)
		}
		rows = append(rows, wt)
	}
	return true, rows
}

func inspectWorktreeStats(ctx context.Context, wtPath string) (dirty bool, filesChanged, additions, deletions int) {
	statusOut, _, err := runGit(ctx, wtPath, "status", "--porcelain")
	if err == nil {
		trimmed := strings.TrimSpace(string(statusOut))
		if trimmed != "" {
			dirty = true
			for _, line := range strings.Split(trimmed, "\n") {
				if strings.TrimSpace(line) != "" {
					filesChanged++
				}
			}
		}
	}
	numOut, _, nerr := runGit(ctx, wtPath, "diff", "--no-ext-diff", "--numstat", "HEAD")
	if nerr != nil {
		numOut, _, nerr = runGit(ctx, wtPath, "diff", "--no-ext-diff", "--numstat")
	}
	if nerr == nil {
		files := parseGitNumstat(string(numOut))
		for _, f := range files {
			additions += f.Additions
			deletions += f.Deletions
		}
		if len(files) > filesChanged {
			filesChanged = len(files)
		}
	}
	return dirty, filesChanged, additions, deletions
}

func parseGitNumstat(raw string) []webWorktreeDiffFile {
	out := []webWorktreeDiffFile{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		adds, _ := strconv.Atoi(parts[0])
		dels, _ := strconv.Atoi(parts[1])
		out = append(out, webWorktreeDiffFile{
			Path:      parts[2],
			Additions: adds,
			Deletions: dels,
		})
	}
	return out
}

func findWorktreeByID(ctx context.Context, workdir, id string) (target *webWorktreeRow, main *webWorktreeRow, available bool) {
	if !safeWorktreeIDRe.MatchString(id) {
		return nil, nil, true
	}
	avail, rows := listGitWorktrees(ctx, workdir)
	if !avail {
		return nil, nil, false
	}
	for i := range rows {
		if rows[i].IsMain && main == nil {
			main = &rows[i]
		}
		if rows[i].ID == id {
			target = &rows[i]
		}
	}
	return target, main, true
}

func truncateUTF8Bytes(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	cut := s[:maxBytes]
	if i := strings.LastIndexByte(cut, '\n'); i > maxBytes/2 {
		cut = cut[:i+1]
	} else {
		for len(cut) > 0 && !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
	}
	return cut, true
}

func handleWebWorktreesList(w http.ResponseWriter, r *http.Request, app *App) {
	avail, rows := listGitWorktrees(r.Context(), webWorkdir(app))
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"available": avail,
		"worktrees": rows,
	})
}

func handleWebWorktreeDiff(w http.ResponseWriter, r *http.Request, app *App) {
	id := strings.TrimSpace(r.PathValue("id"))
	target, _, avail := findWorktreeByID(r.Context(), webWorkdir(app), id)
	if !avail || target == nil {
		writeJSONError(w, http.StatusNotFound, "worktree not found")
		return
	}

	diffOut, _, err := runGit(r.Context(), target.Path, "diff", "--no-ext-diff", "--no-color", "HEAD")
	if err != nil {
		diffOut, _, _ = runGit(r.Context(), target.Path, "diff", "--no-ext-diff", "--no-color")
	}
	numOut, _, nerr := runGit(r.Context(), target.Path, "diff", "--no-ext-diff", "--numstat", "HEAD")
	if nerr != nil {
		numOut, _, _ = runGit(r.Context(), target.Path, "diff", "--no-ext-diff", "--numstat")
	}
	files := parseGitNumstat(string(numOut))

	// Include untracked file paths in the summary list so the UI surfaces them.
	seen := map[string]bool{}
	for _, f := range files {
		seen[f.Path] = true
	}
	if stOut, _, serr := runGit(r.Context(), target.Path, "status", "--porcelain"); serr == nil {
		for _, line := range strings.Split(string(stOut), "\n") {
			if strings.HasPrefix(line, "?? ") {
				p := strings.TrimSpace(strings.TrimPrefix(line, "?? "))
				if p != "" && !seen[p] {
					seen[p] = true
					files = append(files, webWorktreeDiffFile{Path: p})
				}
			}
		}
	}

	diffStr, truncated := truncateUTF8Bytes(string(diffOut), maxWorktreeDiffBytes)
	diffStr, _ = redact.String(diffStr)

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"id":        target.ID,
		"branch":    target.Branch,
		"path":      target.Path,
		"diff":      diffStr,
		"files":     files,
		"truncated": truncated,
	})
}

func handleWebWorktreeIntegrate(w http.ResponseWriter, r *http.Request, app *App, hub *webNotifyHub) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	target, mainWT, avail := findWorktreeByID(r.Context(), webWorkdir(app), id)
	if !avail || target == nil {
		writeJSONError(w, http.StatusNotFound, "worktree not found")
		return
	}
	if target.IsMain {
		writeJSONError(w, http.StatusBadRequest, "cannot integrate the main worktree")
		return
	}
	if mainWT == nil {
		writeJSONError(w, http.StatusConflict, "main worktree could not be resolved")
		return
	}
	if mainWT.Dirty {
		writeJSONError(w, http.StatusConflict, "main repository has uncommitted changes; commit or clean before integrating")
		return
	}
	if target.Dirty {
		writeJSONError(w, http.StatusConflict, "worktree has uncommitted changes; commit or clean before integrating")
		return
	}

	ref := target.Branch
	if ref == "" || ref == "(detached)" {
		ref = target.Head
	}
	if ref == "" || strings.HasPrefix(ref, "-") {
		writeJSONError(w, http.StatusConflict, "worktree has no valid branch or commit to integrate")
		return
	}

	out, stderr, err := runGit(r.Context(), mainWT.Path, "merge", "--no-edit", ref)
	if err != nil {
		// Leave the main repo clean on conflict or merge failure.
		_, _, _ = runGit(r.Context(), mainWT.Path, "merge", "--abort")
		msg := stderr
		if msg == "" {
			msg = strings.TrimSpace(string(out))
		}
		if msg == "" {
			msg = err.Error()
		}
		writeJSONError(w, http.StatusConflict, "merge conflict or failure: "+msg)
		return
	}

	hub.notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":     true,
		"id":     target.ID,
		"branch": target.Branch,
		"ref":    ref,
		"status": "integrated",
		"output": strings.TrimSpace(string(out)),
	})
}

func handleWebWorktreeDiscard(w http.ResponseWriter, r *http.Request, app *App, hub *webNotifyHub) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req struct {
		Force bool `json:"force"`
	}
	if r.Body != nil {
		if err := decodeBoundedJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeDecodeJSONError(w, err)
			return
		}
	}

	id := strings.TrimSpace(r.PathValue("id"))
	target, mainWT, avail := findWorktreeByID(r.Context(), webWorkdir(app), id)
	if !avail || target == nil {
		writeJSONError(w, http.StatusNotFound, "worktree not found")
		return
	}
	if target.IsMain {
		writeJSONError(w, http.StatusBadRequest, "cannot discard the main worktree")
		return
	}
	if target.Dirty && !req.Force {
		writeJSONError(w, http.StatusConflict, "worktree has uncommitted changes; pass force=true to discard")
		return
	}
	if !filepath.IsAbs(target.Path) {
		writeJSONError(w, http.StatusBadRequest, "invalid worktree path")
		return
	}

	runDir := webWorkdir(app)
	if mainWT != nil && mainWT.Path != "" {
		runDir = mainWT.Path
	}
	args := []string{"worktree", "remove"}
	if req.Force {
		args = append(args, "--force")
	}
	args = append(args, target.Path)
	_, stderr, err := runGit(r.Context(), runDir, args...)
	if err != nil {
		msg := stderr
		if msg == "" {
			msg = err.Error()
		}
		if strings.Contains(strings.ToLower(msg), "modified or untracked") || strings.Contains(strings.ToLower(msg), "use --force") {
			writeJSONError(w, http.StatusConflict, msg)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "worktree remove failed: "+msg)
		return
	}

	hub.notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":     true,
		"id":     target.ID,
		"branch": target.Branch,
		"status": "discarded",
	})
}

type webCheckpointRow struct {
	ID        int64     `json:"id"`
	SessionID string    `json:"session_id"`
	SubtaskID string    `json:"subtask_id,omitempty"`
	Seq       int64     `json:"seq"`
	Ts        time.Time `json:"ts"`
	Tool      string    `json:"tool"`
	Path      string    `json:"path"`
	Workdir   string    `json:"workdir"`
	Existed   bool      `json:"existed"`
	BeforeRef string    `json:"before_ref,omitempty"`
}

func handleWebSessionCheckpoints(w http.ResponseWriter, r *http.Request, app *App) {
	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isSafeHITLID(rawID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session id")
		return
	}
	resolvedID, err := app.Store.ResolveSessionID(rawID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	cps, err := app.Store.ListFileCheckpoints(resolvedID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rows := make([]webCheckpointRow, 0, len(cps))
	for _, cp := range cps {
		rows = append(rows, webCheckpointRow{
			ID:        cp.ID,
			SessionID: cp.SessionID,
			SubtaskID: cp.SubtaskID,
			Seq:       cp.Seq,
			Ts:        cp.Ts,
			Tool:      cp.Tool,
			Path:      cp.Path,
			Workdir:   cp.Workdir,
			Existed:   cp.Existed,
			BeforeRef: cp.BeforeRef,
		})
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"session_id":  resolvedID,
		"checkpoints": rows,
	})
}
