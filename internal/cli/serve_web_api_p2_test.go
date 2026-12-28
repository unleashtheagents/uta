package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/ghpr"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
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

	// Make a tracked modification containing a secret fixture so diff redaction is exercised.
	content := "hello\nadded line\ntoken=" + secret + "\n"
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte(content), 0o644); err != nil {
		t.Fatalf("write wt app.txt: %v", err)
	}
	return mainDir, wtDir
}

func TestWebP2_MissionsCheck(t *testing.T) {
	app, _ := newTestWebApp(t)
	var errBuf strings.Builder
	handler, _, _ := newWebServerHandlerWithP2(context.Background(), app, &errBuf, "", nil, nil)

	validSrc := `
agent fn greet(name: Text) -> Text
  costs <= 4k tokens
  prompt """
  Say hello to ${name}.
  """

mission hello_world {
  budget 20k tokens, $1, 5min
  let greeting = greet("world")
  emit greeting
}
`
	body, _ := json.Marshal(map[string]any{"source": validSrc, "name": "hello.steer"})
	rec := doWebReq(t, handler, http.MethodPost, "/api/missions/check", string(body), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid steer check = %d: %s", rec.Code, rec.Body.String())
	}
	var okResp struct {
		OK          bool           `json:"ok"`
		Valid       bool           `json:"valid"`
		Diagnostics []webSteerDiag `json:"diagnostics"`
		Summary     string         `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &okResp); err != nil {
		t.Fatalf("decode valid check: %v", err)
	}
	if !okResp.OK || !okResp.Valid || len(okResp.Diagnostics) != 0 {
		t.Fatalf("expected clean valid result, got %+v", okResp)
	}

	// Semantic error: missing budget and unknown function call.
	semInvalidSrc := `
mission bad_mission {
  let x = nonexistent("a")
  emit x
}
`
	body, _ = json.Marshal(map[string]any{"source": semInvalidSrc, "name": "bad.steer"})
	rec = doWebReq(t, handler, http.MethodPost, "/api/missions/check", string(body), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("semantic invalid check = %d: %s", rec.Code, rec.Body.String())
	}
	var badResp struct {
		OK          bool           `json:"ok"`
		Valid       bool           `json:"valid"`
		Diagnostics []webSteerDiag `json:"diagnostics"`
		Summary     string         `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &badResp); err != nil {
		t.Fatalf("decode semantic invalid check: %v", err)
	}
	if !badResp.OK || badResp.Valid || len(badResp.Diagnostics) == 0 {
		t.Fatalf("expected invalid semantic diagnostics, got %+v", badResp)
	}
	hasErr := false
	for _, d := range badResp.Diagnostics {
		if d.Severity == "error" && d.Line > 0 {
			hasErr = true
			break
		}
	}
	if !hasErr {
		t.Fatalf("expected error diagnostic with line number, got %+v", badResp.Diagnostics)
	}

	// Syntax error.
	synBody, _ := json.Marshal(map[string]any{"source": "mission broken { let x ="})
	rec = doWebReq(t, handler, http.MethodPost, "/api/missions/check", string(synBody), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("syntax invalid check = %d: %s", rec.Code, rec.Body.String())
	}
	var synResp struct {
		Valid       bool           `json:"valid"`
		Diagnostics []webSteerDiag `json:"diagnostics"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &synResp); err != nil {
		t.Fatalf("decode syntax invalid check: %v", err)
	}
	if synResp.Valid || len(synResp.Diagnostics) != 1 || synResp.Diagnostics[0].Severity != "error" {
		t.Fatalf("expected 1 syntax error, got %+v", synResp)
	}

	// Empty source -> 400.
	rec = doWebReq(t, handler, http.MethodPost, "/api/missions/check", `{"source":"   "}`, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty source status = %d, want 400", rec.Code)
	}
}

func TestWebP2_WorktreesLifecycleAndRedaction(t *testing.T) {
	// First check non-git repo gracefully returns available:false.
	nonGitApp, _ := newTestWebApp(t)
	var errBuf strings.Builder
	nonGitHandler, _, _ := newWebServerHandlerWithP2(context.Background(), nonGitApp, &errBuf, "", nil, nil)
	ngRec := doWebReq(t, nonGitHandler, http.MethodGet, "/api/worktrees", "", "")
	if ngRec.Code != http.StatusOK {
		t.Fatalf("non-git worktrees status = %d", ngRec.Code)
	}
	var ngResp struct {
		Available bool             `json:"available"`
		Worktrees []webWorktreeRow `json:"worktrees"`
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
	app, _ := newTestWebApp(t)
	app.ProjectRoot = mainDir
	handler, _, _ := newWebServerHandlerWithP2(context.Background(), app, &errBuf, "", nil, nil)

	listRec := doWebReq(t, handler, http.MethodGet, "/api/worktrees", "", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/worktrees = %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Available bool             `json:"available"`
		Worktrees []webWorktreeRow `json:"worktrees"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode worktrees list: %v", err)
	}
	if !listResp.Available || len(listResp.Worktrees) != 2 {
		t.Fatalf("expected 2 worktrees, got %+v", listResp)
	}
	var mainWT, featWT webWorktreeRow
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
		ID        string                `json:"id"`
		Branch    string                `json:"branch"`
		Diff      string                `json:"diff"`
		Files     []webWorktreeDiffFile `json:"files"`
		Truncated bool                  `json:"truncated"`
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
		Worktrees []webWorktreeRow `json:"worktrees"`
	}
	_ = json.Unmarshal(afterRec.Body.Bytes(), &afterResp)
	if len(afterResp.Worktrees) != 1 {
		t.Fatalf("expected 1 worktree after discard, got %+v", afterResp.Worktrees)
	}
}

func TestWebP2_WorktreeIntegrateCleanAndDirtyMain(t *testing.T) {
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

	app, _ := newTestWebApp(t)
	app.ProjectRoot = mainDir
	var errBuf strings.Builder
	handler, _, _ := newWebServerHandlerWithP2(context.Background(), app, &errBuf, "", nil, nil)

	listRec := doWebReq(t, handler, http.MethodGet, "/api/worktrees", "", "")
	var listResp struct {
		Worktrees []webWorktreeRow `json:"worktrees"`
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

func TestWebP2_SessionCheckpoints(t *testing.T) {
	app, _ := newTestWebApp(t)
	sid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	secret := webTestRedactionFixtureToken()
	_ = app.Store.CreateSession(store.Session{
		ID:        sid,
		Goal:      "checkpoint test",
		Worker:    "nebius",
		Status:    "completed",
		CreatedAt: time.Now(),
	})
	if _, err := app.Store.InsertFileCheckpoint(store.FileCheckpoint{
		SessionID: sid,
		SubtaskID: "sub-1",
		Tool:      "write_file",
		Path:      "config.env",
		Workdir:   "/repo/" + secret,
		Existed:   true,
		BeforeRef: "blob-123",
	}); err != nil {
		t.Fatalf("insert checkpoint: %v", err)
	}

	var errBuf strings.Builder
	handler, _, _ := newWebServerHandlerWithP2(context.Background(), app, &errBuf, "", nil, nil)

	rec := doWebReq(t, handler, http.MethodGet, "/api/sessions/"+sid+"/checkpoints", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET checkpoints = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("checkpoints response leaked secret")
	}
	var resp struct {
		SessionID   string             `json:"session_id"`
		Checkpoints []webCheckpointRow `json:"checkpoints"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode checkpoints: %v", err)
	}
	if resp.SessionID != sid || len(resp.Checkpoints) != 1 || resp.Checkpoints[0].Path != "config.env" {
		t.Fatalf("unexpected checkpoints response: %+v", resp)
	}

	miss := doWebReq(t, handler, http.MethodGet, "/api/sessions/does-not-exist/checkpoints", "", "")
	if miss.Code != http.StatusNotFound {
		t.Fatalf("missing session checkpoints = %d, want 404", miss.Code)
	}
}

func TestWebP2_ActiveRunsAndCancel(t *testing.T) {
	app, _ := newTestWebApp(t)
	runs := newWebActiveRunRegistry()
	var errBuf strings.Builder
	handler, _, _ := newWebServerHandlerWithP2(context.Background(), app, &errBuf, "", runs, nil)

	// Empty initially.
	rec := doWebReq(t, handler, http.MethodGet, "/api/runs/active", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/runs/active = %d", rec.Code)
	}
	var emptyResp struct {
		Runs []webActiveRun `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyResp); err != nil {
		t.Fatalf("decode active runs: %v", err)
	}
	if emptyResp.Runs == nil || len(emptyResp.Runs) != 0 {
		t.Fatalf("expected non-nil empty runs array, got %+v", emptyResp.Runs)
	}

	// Cancel unknown -> 404 JSON.
	miss := doWebReq(t, handler, http.MethodPost, "/api/runs/unknown-session/cancel", `{}`, "")
	if miss.Code != http.StatusNotFound || !strings.Contains(miss.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("cancel unknown = %d (%s): %s", miss.Code, miss.Header().Get("Content-Type"), miss.Body.String())
	}

	// Register mock active run and cancel it.
	runCtx, cancelRun := context.WithCancel(context.Background())
	sid := "99999999-1111-2222-3333-444444444444"
	runs.register(&webActiveRun{
		SessionID: sid,
		Goal:      "active test",
		Worker:    "nebius",
		Mode:      "dev",
		StartedAt: time.Now().UTC(),
		cancel:    cancelRun,
	})

	listRec := doWebReq(t, handler, http.MethodGet, "/api/runs/active", "", "")
	var listResp struct {
		Runs []webActiveRun `json:"runs"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	if len(listResp.Runs) != 1 || listResp.Runs[0].SessionID != sid || listResp.Runs[0].Mode != "dev" {
		t.Fatalf("expected registered active run, got %+v", listResp.Runs)
	}

	cancelRec := doWebReq(t, handler, http.MethodPost, "/api/runs/"+sid+"/cancel", `{}`, "")
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("cancel active run = %d: %s", cancelRec.Code, cancelRec.Body.String())
	}
	select {
	case <-runCtx.Done():
	default:
		t.Fatalf("expected registered run context to be cancelled")
	}

	// Launch validation: empty goal -> 400, no providers -> 503.
	emptyGoal := doWebReq(t, handler, http.MethodPost, "/api/runs", `{"goal":"  "}`, "")
	if emptyGoal.Code != http.StatusBadRequest {
		t.Fatalf("empty goal launch = %d, want 400", emptyGoal.Code)
	}
	noProv := doWebReq(t, handler, http.MethodPost, "/api/runs", `{"goal":"ship feature"}`, "")
	if noProv.Code != http.StatusServiceUnavailable {
		t.Fatalf("no provider launch = %d, want 503 (%s)", noProv.Code, noProv.Body.String())
	}
}

func TestWebP2_PRsUnavailableAndMocked(t *testing.T) {
	app, _ := newTestWebApp(t)
	var errBuf strings.Builder

	// Unavailable gh -> 200 {available:false, prs:[]} (never 500).
	unavailRunner := func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		return nil, errors.New("gh not authenticated")
	}
	hUnavail, _, _ := newWebServerHandlerWithP2(context.Background(), app, &errBuf, "", nil, unavailRunner)
	rec := doWebReq(t, hUnavail, http.MethodGet, "/api/prs", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/prs unavailable = %d, want 200", rec.Code)
	}
	var unavailResp struct {
		Available bool            `json:"available"`
		Error     string          `json:"error"`
		PRs       []webPRListItem `json:"prs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &unavailResp); err != nil {
		t.Fatalf("decode unavailable prs: %v", err)
	}
	if unavailResp.Available || unavailResp.Error == "" || unavailResp.PRs == nil || len(unavailResp.PRs) != 0 {
		t.Fatalf("unexpected unavailable prs payload: %+v", unavailResp)
	}

	// Mocked PR list, detail (with redaction), and reply validation.
	secret := webTestRedactionFixtureToken()
	var capturedReplyBody string
	mockRunner := func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "pr" && args[1] == "list" {
			return []byte(`[{"number":42,"title":"Add p2","state":"OPEN","url":"https://github.com/org/repo/pull/42","headRefName":"feat/p2","baseRefName":"main","statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"}]}]`), nil
		}
		if len(args) >= 2 && args[0] == "pr" && args[1] == "view" {
			return []byte(`{"number":42,"title":"Add p2","state":"OPEN","url":"https://github.com/org/repo/pull/42","headRefName":"feat/p2","baseRefName":"main","headRefOid":"abc123","isCrossRepository":false}`), nil
		}
		if len(args) >= 2 && args[0] == "pr" && args[1] == "checks" {
			return []byte(`[{"name":"ci","state":"SUCCESS","bucket":"pass","link":"https://github.com/org/repo/actions/runs/1","workflow":"test"}]`), nil
		}
		if len(args) >= 2 && args[0] == "api" && args[1] == "graphql" {
			for _, a := range args {
				if strings.HasPrefix(a, "body=") {
					capturedReplyBody = strings.TrimPrefix(a, "body=")
					return []byte(`{"data":{"addPullRequestReviewThreadReply":{"comment":{"id":"c1","url":"https://github.com/org/repo/pull/42#r1"}}}}`), nil
				}
			}
			return []byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"PRRT_1","isResolved":false,"isOutdated":false,"path":"a.go","line":10,"comments":{"nodes":[{"id":"c0","body":"leak ` + secret + `","author":{"login":"alice"}}]}}]}}}}}`), nil
		}
		return nil, errors.New("unexpected gh args: " + strings.Join(args, " "))
	}

	hMock, _, _ := newWebServerHandlerWithP2(context.Background(), app, &errBuf, "", nil, mockRunner)

	listRec := doWebReq(t, hMock, http.MethodGet, "/api/prs", "", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/prs mocked = %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Available bool            `json:"available"`
		PRs       []webPRListItem `json:"prs"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode prs list: %v", err)
	}
	if !listResp.Available || len(listResp.PRs) != 1 || listResp.PRs[0].ChecksSummary != "1 pass" {
		t.Fatalf("unexpected mocked prs list: %+v", listResp)
	}

	badNum := doWebReq(t, hMock, http.MethodGet, "/api/prs/0", "", "")
	if badNum.Code != http.StatusBadRequest {
		t.Fatalf("GET /api/prs/0 = %d, want 400", badNum.Code)
	}

	detailRec := doWebReq(t, hMock, http.MethodGet, "/api/prs/42", "", "")
	if detailRec.Code != http.StatusOK {
		t.Fatalf("GET /api/prs/42 = %d: %s", detailRec.Code, detailRec.Body.String())
	}
	if strings.Contains(detailRec.Body.String(), secret) {
		t.Fatalf("PR detail leaked secret in review thread")
	}
	var detailResp struct {
		Available     bool                `json:"available"`
		Number        int                 `json:"number"`
		HeadRef       string              `json:"head_ref"`
		BaseRef       string              `json:"base_ref"`
		Checks        []ghpr.Check        `json:"checks"`
		ReviewThreads []ghpr.ReviewThread `json:"review_threads"`
	}
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detailResp); err != nil {
		t.Fatalf("decode PR detail: %v", err)
	}
	if !detailResp.Available || detailResp.Number != 42 || len(detailResp.Checks) != 1 || len(detailResp.ReviewThreads) != 1 {
		t.Fatalf("unexpected PR detail: %+v", detailResp)
	}

	// Reply validation.
	emptyThread := doWebReq(t, hMock, http.MethodPost, "/api/prs/42/reply", `{"thread_id":"","body":"done"}`, "")
	if emptyThread.Code != http.StatusBadRequest {
		t.Fatalf("empty thread_id reply = %d, want 400", emptyThread.Code)
	}
	emptyBody := doWebReq(t, hMock, http.MethodPost, "/api/prs/42/reply", `{"thread_id":"PRRT_1","body":"  "}`, "")
	if emptyBody.Code != http.StatusBadRequest {
		t.Fatalf("empty body reply = %d, want 400", emptyBody.Code)
	}

	// Valid reply (also redacts secret before passing to gh).
	okReply := doWebReq(t, hMock, http.MethodPost, "/api/prs/42/reply", `{"thread_id":"PRRT_1","body":"Fixed (`+secret+`)"}`, "")
	if okReply.Code != http.StatusOK {
		t.Fatalf("valid reply = %d: %s", okReply.Code, okReply.Body.String())
	}
	if strings.Contains(capturedReplyBody, secret) {
		t.Fatalf("reply sent unredacted secret to gh: %q", capturedReplyBody)
	}
}

func TestWebP2_AGUIStreamEventMapping(t *testing.T) {
	app, _ := newTestWebApp(t)
	sid := "77777777-1111-2222-3333-444444444444"
	secret := webTestRedactionFixtureToken()
	_ = app.Store.CreateSession(store.Session{
		ID:        sid,
		Goal:      "ag-ui test",
		Worker:    "nebius",
		Status:    "completed",
		CreatedAt: time.Now(),
	})

	rec := trajectory.NewRecorder(app.Store)
	events := []struct {
		kind    trajectory.Kind
		payload string
	}{
		{trajectory.GoalReceived, `{"goal":"ship it","worker":"nebius"}`},
		{trajectory.SubtaskToolCall, `{"tool_call_id":"tc-1","tool":"read_file"}`},
		{trajectory.SubtaskToolResult, `{"tool_call_id":"tc-1","tool":"read_file"}`},
		{trajectory.SubtaskAssistantText, `{"text":"hello ` + secret + `"}`},
		{trajectory.PlanProposed, `{"subtasks":[]}`},
		{trajectory.RunCompleted, `{"final_answer":"done"}`},
		{trajectory.RunFailed, `{"error":"boom"}`},
	}
	for i, e := range events {
		rec.PersistSync(trajectory.Event{
			SessionID: sid,
			SubtaskID: "sub-1",
			Seq:       int64(i + 1),
			Ts:        time.Now(),
			Kind:      e.kind,
			Payload:   json.RawMessage(e.payload),
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var errBuf strings.Builder
	handler, _, _ := newWebServerHandlerWithP2(ctx, app, &errBuf, "", nil, nil)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/ag-ui/stream?session="+sid+"&after_id=0", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/ag-ui/stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected stream response: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	wantTypes := []string{
		"RUN_STARTED",
		"TOOL_CALL_START",
		"TOOL_CALL_END",
		"TEXT_MESSAGE_CONTENT",
		"STATE_DELTA",
		"RUN_FINISHED",
		"RUN_ERROR",
	}
	gotTypes := []string{}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() && len(gotTypes) < len(wantTypes) {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		raw := strings.TrimPrefix(line, "data: ")
		if strings.Contains(raw, secret) {
			t.Fatalf("AG-UI stream leaked secret: %s", raw)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("invalid AG-UI JSON: %v (%s)", err, raw)
		}
		if typ, ok := env["type"].(string); ok {
			gotTypes = append(gotTypes, typ)
		}
	}
	cancel()

	if len(gotTypes) != len(wantTypes) {
		t.Fatalf("got %d AG-UI events %v, want %v", len(gotTypes), gotTypes, wantTypes)
	}
	for i := range wantTypes {
		if gotTypes[i] != wantTypes[i] {
			t.Errorf("event[%d].type = %q, want %q", i, gotTypes[i], wantTypes[i])
		}
	}
}

func TestWebP2_SecurityCSRFHostTokenAnd404405(t *testing.T) {
	app, _ := newTestWebApp(t)
	var errBuf strings.Builder
	handler, _, _ := newWebServerHandlerWithP2(context.Background(), app, &errBuf, "s3cr3t-tok", nil, nil)

	// Token required on P2 endpoints.
	unauth := doWebReq(t, handler, http.MethodGet, "/api/runs/active", "", "")
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", unauth.Code)
	}

	doAuth := func(method, target, body, host, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8080"+target, strings.NewReader(body))
		req.Host = host
		req.Header.Set("Authorization", "Bearer s3cr3t-tok")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Host DNS-rebinding check.
	badHost := doAuth(http.MethodGet, "/api/worktrees", "", "evil.example:8080", "")
	if badHost.Code != http.StatusForbidden {
		t.Fatalf("evil host status = %d, want 403", badHost.Code)
	}

	// Cross-origin CSRF checks on P2 mutating endpoints.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/runs", `{"goal":"hi"}`},
		{http.MethodPost, "/api/runs/abc/cancel", `{}`},
		{http.MethodPost, "/api/missions/check", `{"source":"mission x {}"}`},
		{http.MethodPost, "/api/worktrees/wt-000000000000/integrate", `{}`},
		{http.MethodPost, "/api/worktrees/wt-000000000000/discard", `{}`},
		{http.MethodPost, "/api/prs/1/reply", `{"thread_id":"t","body":"b"}`},
	} {
		rec := doAuth(tc.method, tc.path, tc.body, "127.0.0.1:8080", "https://evil.example")
		if rec.Code != http.StatusForbidden {
			t.Errorf("CSRF %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// JSON 404 and 405 checks.
	nf := doAuth(http.MethodGet, "/api/p2-missing", "", "127.0.0.1:8080", "")
	if nf.Code != http.StatusNotFound || !strings.Contains(nf.Header().Get("Content-Type"), "application/json") {
		t.Errorf("404 check = %d (%s)", nf.Code, nf.Header().Get("Content-Type"))
	}
	mna := doAuth(http.MethodDelete, "/api/worktrees", "", "127.0.0.1:8080", "")
	if mna.Code != http.StatusMethodNotAllowed || !strings.Contains(mna.Header().Get("Content-Type"), "application/json") {
		t.Errorf("405 check = %d (%s)", mna.Code, mna.Header().Get("Content-Type"))
	}
}
