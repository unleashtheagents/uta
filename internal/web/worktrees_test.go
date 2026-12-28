package web

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTempGitRepoWithWorktree(t *testing.T, secret string) (mainDir, wtDir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	base := t.TempDir()
	mainDir = filepath.Join(base, "repo")
	wtDir = filepath.Join(base, "wt-feat")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatalf("mkdir mainDir: %v", err)
	}
	gitRun := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
	}
	gitRun(mainDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainDir, "app.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	gitRun(mainDir, "add", "app.txt")
	gitRun(mainDir, "commit", "-m", "initial")
	gitRun(mainDir, "worktree", "add", "-b", "feat/p2", wtDir)

	content := "hello\nadded line\ntoken=" + secret + "\n"
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte(content), 0o644); err != nil {
		t.Fatalf("write wt app.txt: %v", err)
	}
	return mainDir, wtDir
}

func TestWorktrees_LifecycleAndRedaction(t *testing.T) {
	// Non-git repo gracefully returns available:false.
	nonGitDeps, _ := newTestDeps(t)
	nonGitHandler := NewHandler(nonGitDeps)
	ngRec := doWebReq(t, nonGitHandler, http.MethodGet, "/api/worktrees", "", "")
	if ngRec.Code != http.StatusOK {
		t.Fatalf("non-git worktrees status = %d", ngRec.Code)
	}
	var ngResp struct {
		Available bool          `json:"available"`
		Worktrees []WorktreeRow `json:"worktrees"`
	}
	if err := json.Unmarshal(ngRec.Body.Bytes(), &ngResp); err != nil {
		t.Fatalf("decode non-git worktrees: %v", err)
	}
	if ngResp.Available || len(ngResp.Worktrees) != 0 {
		t.Fatalf("expected unavailable empty worktrees, got %+v", ngResp)
	}

	// Real git repo with a dirty linked worktree.
	secret := webTestRedactionFixtureToken()
	mainDir, _ := initTempGitRepoWithWorktree(t, secret)
	deps, _ := newTestDeps(t)
	deps.ProjectRoot = mainDir
	deps.Workdir = mainDir
	handler := NewHandler(deps)

	listRec := doWebReq(t, handler, http.MethodGet, "/api/worktrees", "", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/worktrees = %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Available bool          `json:"available"`
		Worktrees []WorktreeRow `json:"worktrees"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode worktrees list: %v", err)
	}
	if !listResp.Available || len(listResp.Worktrees) != 2 {
		t.Fatalf("expected 2 worktrees, got %+v", listResp)
	}
	var mainWT, featWT WorktreeRow
	for _, wt := range listResp.Worktrees {
		if wt.IsMain {
			mainWT = wt
		} else {
			featWT = wt
		}
	}
	if mainWT.ID == "" || featWT.ID == "" {
		t.Fatalf("expected both main and feature worktrees: %+v", listResp.Worktrees)
	}
	if !featWT.Dirty || featWT.Branch != "feat/p2" || featWT.Additions < 2 {
		t.Fatalf("unexpected feature worktree stats: %+v", featWT)
	}

	// Traversal & unknown ID rejection.
	for _, badID := range []string{"..%2F..%2Fetc%2Fpasswd", "wt-000000000000", "not-a-valid-id"} {
		rec := doWebReq(t, handler, http.MethodGet, "/api/worktrees/"+badID+"/diff", "", "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("diff %q status = %d, want 404 (%s)", badID, rec.Code, rec.Body.String())
		}
	}

	// Diff redaction check.
	diffRec := doWebReq(t, handler, http.MethodGet, "/api/worktrees/"+featWT.ID+"/diff", "", "")
	if diffRec.Code != http.StatusOK {
		t.Fatalf("GET diff = %d: %s", diffRec.Code, diffRec.Body.String())
	}
	if strings.Contains(diffRec.Body.String(), secret) {
		t.Fatalf("diff response leaked unredacted secret")
	}
	var diffResp struct {
		ID        string             `json:"id"`
		Branch    string             `json:"branch"`
		Diff      string             `json:"diff"`
		Files     []WorktreeDiffFile `json:"files"`
		Truncated bool               `json:"truncated"`
	}
	if err := json.Unmarshal(diffRec.Body.Bytes(), &diffResp); err != nil {
		t.Fatalf("decode diff: %v", err)
	}
	if diffResp.ID != featWT.ID || diffResp.Branch != "feat/p2" || len(diffResp.Files) != 1 {
		t.Fatalf("unexpected diff payload: %+v", diffResp)
	}
	if !strings.Contains(diffResp.Diff, "added line") {
		t.Fatalf("expected added line in diff, got %q", diffResp.Diff)
	}

	// Cannot discard main worktree.
	mainDisc := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+mainWT.ID+"/discard", `{}`, "")
	if mainDisc.Code != http.StatusBadRequest {
		t.Fatalf("discard main status = %d, want 400", mainDisc.Code)
	}

	// Dirty discard without force -> 409 Conflict.
	dirtyDisc := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+featWT.ID+"/discard", `{}`, "")
	if dirtyDisc.Code != http.StatusConflict {
		t.Fatalf("dirty discard without force = %d, want 409 (%s)", dirtyDisc.Code, dirtyDisc.Body.String())
	}

	// Dirty integrate refused -> 409 Conflict.
	dirtyInt := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+featWT.ID+"/integrate", `{}`, "")
	if dirtyInt.Code != http.StatusConflict {
		t.Fatalf("dirty integrate = %d, want 409 (%s)", dirtyInt.Code, dirtyInt.Body.String())
	}

	// Force discard -> 200 OK and worktree disappears.
	forceDisc := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+featWT.ID+"/discard", `{"force":true}`, "")
	if forceDisc.Code != http.StatusOK {
		t.Fatalf("force discard = %d: %s", forceDisc.Code, forceDisc.Body.String())
	}
	afterRec := doWebReq(t, handler, http.MethodGet, "/api/worktrees", "", "")
	var afterResp struct {
		Worktrees []WorktreeRow `json:"worktrees"`
	}
	_ = json.Unmarshal(afterRec.Body.Bytes(), &afterResp)
	if len(afterResp.Worktrees) != 1 {
		t.Fatalf("expected 1 worktree after discard, got %+v", afterResp.Worktrees)
	}
}

func TestWorktrees_IntegrateCleanAndDirtyMain(t *testing.T) {
	mainDir, wtDir := initTempGitRepoWithWorktree(t, "clean-change")
	gitCommit := func(dir, msg string) {
		t.Helper()
		cmd := exec.Command("git", "commit", "-am", msg)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git commit in %s: %v\n%s", dir, err, string(out))
		}
	}
	gitCommit(wtDir, "feat change")

	deps, _ := newTestDeps(t)
	deps.ProjectRoot = mainDir
	deps.Workdir = mainDir
	handler := NewHandler(deps)

	listRec := doWebReq(t, handler, http.MethodGet, "/api/worktrees", "", "")
	var listResp struct {
		Worktrees []WorktreeRow `json:"worktrees"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	var featID string
	for _, wt := range listResp.Worktrees {
		if !wt.IsMain {
			featID = wt.ID
		}
	}
	if featID == "" {
		t.Fatalf("feature worktree not found")
	}

	// Dirty main repo must refuse integrate with 409.
	if err := os.WriteFile(filepath.Join(mainDir, "untracked.tmp"), []byte("dirty"), 0o644); err != nil {
		t.Fatalf("write dirty file: %v", err)
	}
	dirtyRec := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+featID+"/integrate", `{}`, "")
	if dirtyRec.Code != http.StatusConflict {
		t.Fatalf("integrate with dirty main = %d, want 409 (%s)", dirtyRec.Code, dirtyRec.Body.String())
	}
	_ = os.Remove(filepath.Join(mainDir, "untracked.tmp"))

	// Clean integrate succeeds.
	okRec := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+featID+"/integrate", `{}`, "")
	if okRec.Code != http.StatusOK {
		t.Fatalf("clean integrate = %d: %s", okRec.Code, okRec.Body.String())
	}
	merged, err := os.ReadFile(filepath.Join(mainDir, "app.txt"))
	if err != nil {
		t.Fatalf("read merged app.txt: %v", err)
	}
	if !strings.Contains(string(merged), "added line") {
		t.Fatalf("expected merged content in main app.txt, got %q", string(merged))
	}
}
