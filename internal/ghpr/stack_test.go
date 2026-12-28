package ghpr

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanWaves_DiamondDAG(t *testing.T) {
	st, err := PlanWaves("Auth Overhaul", "main", []WaveTask{
		{ID: "schema", Title: "Add DB schema"},
		{ID: "tokens", Title: "JWT token signer", Needs: []string{"schema"}},
		{ID: "middleware", Title: "HTTP middleware", Needs: []string{"schema"}},
		{ID: "routes", Title: "Wire auth routes", Needs: []string{"tokens", "middleware"}},
	})
	if err != nil {
		t.Fatalf("PlanWaves: %v", err)
	}
	if st.ID != "auth-overhaul" || st.BaseBranch != "main" {
		t.Fatalf("stack = %+v", st)
	}
	if len(st.Waves) != 3 {
		t.Fatalf("waves = %d, want 3: %+v", len(st.Waves), st.Waves)
	}

	w0, w1, w2 := st.Waves[0], st.Waves[1], st.Waves[2]
	if w0.Branch != "uta/auth-overhaul/01-schema" || w0.BaseBranch != "main" || strings.Join(w0.TaskIDs, ",") != "schema" {
		t.Errorf("wave 1 = %+v", w0)
	}
	if w1.Branch != "uta/auth-overhaul/02-tokens-middleware" || w1.BaseBranch != w0.Branch || strings.Join(w1.TaskIDs, ",") != "tokens,middleware" {
		t.Errorf("wave 2 = %+v", w1)
	}
	if w2.Branch != "uta/auth-overhaul/03-routes" || w2.BaseBranch != w1.Branch || strings.Join(w2.TaskIDs, ",") != "routes" {
		t.Errorf("wave 3 = %+v", w2)
	}
}

func TestPlanWaves_ValidationErrors(t *testing.T) {
	if _, err := PlanWaves("x", "", []WaveTask{{ID: "a"}}); err == nil {
		t.Error("empty base branch should fail")
	}
	if _, err := PlanWaves("x", "main", nil); err == nil {
		t.Error("empty tasks should fail")
	}
	if _, err := PlanWaves("x", "main", []WaveTask{{ID: "a"}, {ID: "a"}}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("duplicate id err = %v", err)
	}
	if _, err := PlanWaves("x", "main", []WaveTask{{ID: "a", Needs: []string{"missing"}}}); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("missing dep err = %v", err)
	}
	if _, err := PlanWaves("x", "main", []WaveTask{
		{ID: "a", Needs: []string{"b"}},
		{ID: "b", Needs: []string{"a"}},
	}); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("cycle err = %v", err)
	}
}

func TestStackPersistenceAndResolve(t *testing.T) {
	dir := t.TempDir()
	st, err := PlanWaves("Rate Limiter", "main", []WaveTask{
		{ID: "core"},
		{ID: "http", Needs: []string{"core"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	st.Goal = "Add rate limiter"
	if err := SaveStack(dir, st); err != nil {
		t.Fatalf("SaveStack: %v", err)
	}

	wantPath := filepath.Join(dir, ".uta", "pr-stacks", "rate-limiter.json")
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("expected stack file at %s: %v", wantPath, err)
	}

	loaded, err := LoadStack(dir, "rate-limiter")
	if err != nil {
		t.Fatalf("LoadStack: %v", err)
	}
	if loaded.Goal != "Add rate limiter" || len(loaded.Waves) != 2 {
		t.Errorf("loaded = %+v", loaded)
	}

	// Sole stack resolves without an explicit ID.
	resolved, err := ResolveStack(dir, "", "main")
	if err != nil || resolved.ID != "rate-limiter" {
		t.Fatalf("ResolveStack sole = %+v, %v", resolved, err)
	}

	// Add a second stack: branch match disambiguates, main requires explicit ID.
	st2, err := PlanWaves("Metrics", "main", []WaveTask{{ID: "prom"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveStack(dir, st2); err != nil {
		t.Fatal(err)
	}
	byBranch, err := ResolveStack(dir, "", "uta/rate-limiter/02-http")
	if err != nil || byBranch.ID != "rate-limiter" {
		t.Fatalf("ResolveStack by branch = %+v, %v", byBranch, err)
	}
	if _, err := ResolveStack(dir, "", "main"); err == nil || !strings.Contains(err.Error(), "multiple PR stacks") {
		t.Errorf("expected ambiguity error on main, got %v", err)
	}
}

func TestCreatePRAndEditBase(t *testing.T) {
	run, calls := scripted(map[string]func([]string) ([]byte, error){
		"pr create": func([]string) ([]byte, error) {
			return []byte("Creating pull request...\nhttps://github.com/o/r/pull/88\n"), nil
		},
		"pr edit": func([]string) ([]byte, error) {
			return nil, nil
		},
	})
	c := &Client{Run: run}
	u, n, err := c.CreatePR(context.Background(), CreatePROpts{
		Title: "wave 1",
		Body:  "body",
		Base:  "main",
		Head:  "uta/feat/01-db",
		Draft: true,
	})
	if err != nil || n != 88 || u != "https://github.com/o/r/pull/88" {
		t.Fatalf("CreatePR = (%q, %d, %v)", u, n, err)
	}
	if got := strings.Join((*calls)[0], " "); !strings.Contains(got, "--base main") || !strings.Contains(got, "--head uta/feat/01-db") || !strings.Contains(got, "--draft") {
		t.Errorf("create call = %s", got)
	}
	if err := c.EditBase(context.Background(), 88, "main"); err != nil {
		t.Fatalf("EditBase: %v", err)
	}
	if got := strings.Join((*calls)[1], " "); got != "pr edit 88 --base main" {
		t.Errorf("edit call = %s", got)
	}
}

func initTestStackRepo(t *testing.T) (string, func(args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	for _, kv := range []string{
		"GIT_AUTHOR_NAME=uta-test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=uta-test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
	} {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := ExecGit(context.Background(), dir, args...)
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	git("init", "-q", "-b", "main")
	return dir, git
}

func writeRepoFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCascadeRebase_UpstreamCommitCascadesAcrossThreeWaves(t *testing.T) {
	dir, git := initTestStackRepo(t)

	writeRepoFile(t, dir, "base.txt", "v0\n")
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	m0 := git("rev-parse", "HEAD")

	st, err := PlanWaves("demo", "main", []WaveTask{
		{ID: "db"},
		{ID: "api", Needs: []string{"db"}},
		{ID: "ui", Needs: []string{"api"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wave 1 on top of main.
	git("checkout", "-q", "-B", st.Waves[0].Branch, "main")
	writeRepoFile(t, dir, "db.txt", "db-v1\n")
	git("add", "-A")
	git("commit", "-q", "-m", "wave 1")
	w1a := git("rev-parse", "HEAD")
	st.Waves[0].BaseOID = m0
	st.Waves[0].HeadOID = w1a

	// Wave 2 on top of Wave 1.
	git("checkout", "-q", "-B", st.Waves[1].Branch, st.Waves[0].Branch)
	writeRepoFile(t, dir, "api.txt", "api-v1\n")
	git("add", "-A")
	git("commit", "-q", "-m", "wave 2")
	w2a := git("rev-parse", "HEAD")
	st.Waves[1].BaseOID = w1a
	st.Waves[1].HeadOID = w2a

	// Wave 3 on top of Wave 2.
	git("checkout", "-q", "-B", st.Waves[2].Branch, st.Waves[1].Branch)
	writeRepoFile(t, dir, "ui.txt", "ui-v1\n")
	git("add", "-A")
	git("commit", "-q", "-m", "wave 3")
	w3a := git("rev-parse", "HEAD")
	st.Waves[2].BaseOID = w2a
	st.Waves[2].HeadOID = w3a

	// Simulate a CI/review fix landing on Wave 1.
	git("checkout", "-q", st.Waves[0].Branch)
	writeRepoFile(t, dir, "db.txt", "db-v2-fixed\n")
	git("add", "-A")
	git("commit", "-q", "-m", "fix wave 1")
	w1b := git("rev-parse", "HEAD")
	git("checkout", "-q", "main")

	// Dry run reports that waves 2 and 3 will rebase without touching refs.
	drySteps, err := CascadeRebase(context.Background(), dir, st, true, nil)
	if err != nil {
		t.Fatalf("dry-run CascadeRebase: %v", err)
	}
	if len(drySteps) != 2 || drySteps[0].WaveIndex != 2 || drySteps[1].WaveIndex != 3 {
		t.Fatalf("drySteps = %+v", drySteps)
	}
	if git("rev-parse", st.Waves[1].Branch) != w2a {
		t.Fatal("dry run modified wave 2")
	}

	// Real cascade rebases wave 2 onto w1b, then wave 3 onto wave 2's new tip.
	steps, err := CascadeRebase(context.Background(), dir, st, false, nil)
	if err != nil {
		t.Fatalf("CascadeRebase: %v", err)
	}
	if len(steps) != 2 {
		t.Fatalf("steps = %d, want 2: %+v", len(steps), steps)
	}
	if cur := git("rev-parse", "--abbrev-ref", "HEAD"); cur != "main" {
		t.Errorf("original branch not restored: on %q", cur)
	}

	// Wave 3 now contains the Wave 1 fix, Wave 2's file, and Wave 3's file.
	if got := git("show", st.Waves[2].Branch+":db.txt"); got != "db-v2-fixed" {
		t.Errorf("wave 3 db.txt = %q, want db-v2-fixed", got)
	}
	if got := git("show", st.Waves[2].Branch+":api.txt"); got != "api-v1" {
		t.Errorf("wave 3 api.txt = %q", got)
	}
	if got := git("show", st.Waves[2].Branch+":ui.txt"); got != "ui-v1" {
		t.Errorf("wave 3 ui.txt = %q", got)
	}
	if st.Waves[1].BaseOID != w1b || st.Waves[2].BaseOID != st.Waves[1].HeadOID {
		t.Errorf("updated BaseOIDs = (%s, %s)", st.Waves[1].BaseOID, st.Waves[2].BaseOID)
	}

	// Running CascadeRebase again is a clean no-op.
	again, err := CascadeRebase(context.Background(), dir, st, false, nil)
	if err != nil || len(again) != 0 {
		t.Fatalf("second CascadeRebase = (%+v, %v), want no-op", again, err)
	}
}

func TestCascadeRebase_MergedUpstreamRetargetsToBase(t *testing.T) {
	dir, git := initTestStackRepo(t)

	writeRepoFile(t, dir, "base.txt", "v0\n")
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	m0 := git("rev-parse", "HEAD")

	st, err := PlanWaves("merge-test", "main", []WaveTask{
		{ID: "w1"},
		{ID: "w2", Needs: []string{"w1"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	git("checkout", "-q", "-B", st.Waves[0].Branch, "main")
	writeRepoFile(t, dir, "w1.txt", "one\n")
	git("add", "-A")
	git("commit", "-q", "-m", "w1")
	w1 := git("rev-parse", "HEAD")
	st.Waves[0].BaseOID = m0
	st.Waves[0].HeadOID = w1

	git("checkout", "-q", "-B", st.Waves[1].Branch, st.Waves[0].Branch)
	writeRepoFile(t, dir, "w2.txt", "two\n")
	git("add", "-A")
	git("commit", "-q", "-m", "w2")
	w2 := git("rev-parse", "HEAD")
	st.Waves[1].BaseOID = w1
	st.Waves[1].HeadOID = w2

	// Simulate squash-merging Wave 1 into main.
	git("checkout", "-q", "main")
	writeRepoFile(t, dir, "w1.txt", "one-squashed\n")
	git("add", "-A")
	git("commit", "-q", "-m", "squash w1 (#10)")
	st.Waves[0].PRState = "MERGED"

	steps, err := CascadeRebase(context.Background(), dir, st, false, nil)
	if err != nil {
		t.Fatalf("CascadeRebase: %v", err)
	}
	if len(steps) != 1 || !steps[0].Retargeted || steps[0].NewBaseBranch != "main" {
		t.Fatalf("steps = %+v", steps)
	}
	if st.Waves[1].BaseBranch != "main" {
		t.Errorf("wave 2 base = %q, want main", st.Waves[1].BaseBranch)
	}
	if got := git("show", st.Waves[1].Branch+":w1.txt"); got != "one-squashed" {
		t.Errorf("w1.txt on wave 2 = %q", got)
	}
	if got := git("show", st.Waves[1].Branch+":w2.txt"); got != "two" {
		t.Errorf("w2.txt on wave 2 = %q", got)
	}
}

func TestCascadeRebase_ConflictAbortsCleanly(t *testing.T) {
	dir, git := initTestStackRepo(t)

	writeRepoFile(t, dir, "shared.txt", "initial\n")
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	m0 := git("rev-parse", "HEAD")

	st, err := PlanWaves("conflict", "main", []WaveTask{
		{ID: "w1"},
		{ID: "w2", Needs: []string{"w1"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	git("checkout", "-q", "-B", st.Waves[0].Branch, "main")
	writeRepoFile(t, dir, "shared.txt", "from-w1\n")
	git("add", "-A")
	git("commit", "-q", "-m", "w1")
	w1a := git("rev-parse", "HEAD")
	st.Waves[0].BaseOID = m0
	st.Waves[0].HeadOID = w1a

	git("checkout", "-q", "-B", st.Waves[1].Branch, st.Waves[0].Branch)
	writeRepoFile(t, dir, "shared.txt", "from-w2\n")
	git("add", "-A")
	git("commit", "-q", "-m", "w2")
	st.Waves[1].BaseOID = w1a
	st.Waves[1].HeadOID = git("rev-parse", "HEAD")

	// Wave 1 modifies shared.txt differently so Wave 2 conflicts on rebase.
	git("checkout", "-q", st.Waves[0].Branch)
	writeRepoFile(t, dir, "shared.txt", "conflicting-w1-edit\n")
	git("add", "-A")
	git("commit", "-q", "-m", "w1 edit")
	git("checkout", "-q", "main")

	_, err = CascadeRebase(context.Background(), dir, st, false, nil)
	if err == nil || !strings.Contains(err.Error(), "rebase wave 2") {
		t.Fatalf("expected rebase conflict error, got %v", err)
	}
	if status := git("status", "--porcelain"); status != "" {
		t.Errorf("rebase was not aborted cleanly; status:\n%s", status)
	}
	if cur := git("rev-parse", "--abbrev-ref", "HEAD"); cur != "main" {
		t.Errorf("branch not restored after conflict: %q", cur)
	}
}

func TestCascadeRebase_PersistsEarlierWavesOnLaterConflict(t *testing.T) {
	dir, git := initTestStackRepo(t)

	writeRepoFile(t, dir, ".gitignore", ".uta/\n")
	writeRepoFile(t, dir, "shared.txt", "initial\n")
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	m0 := git("rev-parse", "HEAD")

	st, err := PlanWaves("partial-persist", "main", []WaveTask{
		{ID: "w1"},
		{ID: "w2", Needs: []string{"w1"}},
		{ID: "w3", Needs: []string{"w2"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wave 1 on main.
	git("checkout", "-q", "-B", st.Waves[0].Branch, "main")
	writeRepoFile(t, dir, "w1.txt", "v1\n")
	git("add", "-A")
	git("commit", "-q", "-m", "w1")
	w1a := git("rev-parse", "HEAD")
	st.Waves[0].BaseOID = m0
	st.Waves[0].HeadOID = w1a

	// Wave 2 on Wave 1 (disjoint file -> rebases cleanly).
	git("checkout", "-q", "-B", st.Waves[1].Branch, st.Waves[0].Branch)
	writeRepoFile(t, dir, "w2.txt", "w2\n")
	git("add", "-A")
	git("commit", "-q", "-m", "w2")
	w2a := git("rev-parse", "HEAD")
	st.Waves[1].BaseOID = w1a
	st.Waves[1].HeadOID = w2a

	// Wave 3 on Wave 2 (modifies shared.txt -> will conflict with Wave 1 update).
	git("checkout", "-q", "-B", st.Waves[2].Branch, st.Waves[1].Branch)
	writeRepoFile(t, dir, "shared.txt", "from-wave-3\n")
	git("add", "-A")
	git("commit", "-q", "-m", "w3")
	w3a := git("rev-parse", "HEAD")
	st.Waves[2].BaseOID = w2a
	st.Waves[2].HeadOID = w3a

	if err := SaveStack(dir, st); err != nil {
		t.Fatalf("SaveStack: %v", err)
	}

	// Update Wave 1 with an edit to shared.txt (clean for w2, conflicting for w3).
	git("checkout", "-q", st.Waves[0].Branch)
	writeRepoFile(t, dir, "shared.txt", "from-wave-1-fix\n")
	git("add", "-A")
	git("commit", "-q", "-m", "w1 fix")
	w1b := git("rev-parse", "HEAD")
	git("checkout", "-q", "main")

	steps, err := CascadeRebase(context.Background(), dir, st, false, nil)
	if err == nil || !strings.Contains(err.Error(), "rebase wave 3") {
		t.Fatalf("expected conflict on wave 3, got steps=%+v err=%v", steps, err)
	}
	if len(steps) != 1 || steps[0].WaveIndex != 2 {
		t.Fatalf("expected wave 2 to complete before wave 3 conflict, got steps=%+v", steps)
	}

	// Reload from .uta/pr-stacks/partial-persist.json and verify waves 1 and 2
	// were already persisted to disk despite wave 3's conflict!
	reloaded, lerr := LoadStack(dir, st.ID)
	if lerr != nil {
		t.Fatalf("LoadStack: %v", lerr)
	}
	w2Now := git("rev-parse", st.Waves[1].Branch)
	if reloaded.Waves[0].HeadOID != w1b {
		t.Errorf("persisted wave 1 HeadOID = %s, want %s", reloaded.Waves[0].HeadOID, w1b)
	}
	if reloaded.Waves[1].BaseOID != w1b || reloaded.Waves[1].HeadOID != w2Now || w2Now == w2a {
		t.Errorf("persisted wave 2 not updated: base=%s head=%s (want base=%s head=%s, old=%s)",
			reloaded.Waves[1].BaseOID, reloaded.Waves[1].HeadOID, w1b, w2Now, w2a)
	}
	if reloaded.Waves[2].HeadOID != w3a {
		t.Errorf("conflicted wave 3 HeadOID should remain %s, got %s", w3a, reloaded.Waves[2].HeadOID)
	}
}

func TestHasDirtyWorkingTree_IgnoresUntrackedUTA(t *testing.T) {
	if HasDirtyWorkingTree("") {
		t.Error("empty status should be clean")
	}
	if HasDirtyWorkingTree("?? .uta/\n?? .uta/pr-stacks/foo.json\n") {
		t.Error("untracked .uta metadata should be treated as clean")
	}
	if !HasDirtyWorkingTree("?? .uta/pr-stacks/foo.json\n?? README.tmp\n") {
		t.Error("untracked non-.uta file must be dirty")
	}
	if !HasDirtyWorkingTree("M main.go\n") {
		t.Error("modified tracked file must be dirty")
	}
}

func TestStackWave_StatusAndSummariesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st, err := PlanWaves("summary-rt", "main", []WaveTask{{ID: "s1"}, {ID: "s2", Needs: []string{"s1"}}})
	if err != nil {
		t.Fatal(err)
	}
	st.Worker = "claude"
	st.PRTitle = "feat: stack"
	st.Draft = true
	st.Waves[0].Status = "completed"
	st.Waves[0].Pushed = true
	st.Waves[0].PRNumber = 42
	st.Waves[0].TaskSummaries = map[string]WaveTaskSummary{
		"s1": {ID: "s1", Title: "first", Result: "done-s1"},
	}
	if !st.Waves[0].IsCompleted() || !st.Waves[0].IsPushed() {
		t.Errorf("wave 0 should report completed & pushed")
	}
	if st.Waves[1].IsCompleted() || st.Waves[1].IsPushed() {
		t.Errorf("wave 1 should report pending")
	}
	if err := SaveStack(dir, st); err != nil {
		t.Fatal(err)
	}
	got, err := LoadStack(dir, "summary-rt")
	if err != nil {
		t.Fatal(err)
	}
	if got.Worker != "claude" || got.PRTitle != "feat: stack" || !got.Draft {
		t.Errorf("stack fields not round-tripped: %+v", got)
	}
	if got.Waves[0].TaskSummaries["s1"].Result != "done-s1" {
		t.Errorf("TaskSummaries not round-tripped: %+v", got.Waves[0].TaskSummaries)
	}
}
