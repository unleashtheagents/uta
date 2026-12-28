package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/ghpr"
)

func initCLIStackGitEnv(t *testing.T) (work string, origin string, git func(dir string, args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	setupExportEnv(t)
	t.Setenv("UTA_PRINCIPAL", "tester")
	for _, kv := range []string{
		"GIT_AUTHOR_NAME=t",
		"GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
	} {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin = filepath.Join(root, "origin.git")
	work = filepath.Join(root, "work")
	git = func(dir string, args ...string) string {
		t.Helper()
		out, gerr := ghpr.ExecGit(context.Background(), dir, args...)
		if gerr != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), gerr, out)
		}
		return out
	}
	git(root, "init", "-q", "--bare", origin)
	git(root, "init", "-q", "-b", "main", work)
	return work, origin, git
}

func writeWorkFile(t *testing.T, work, rel, content string) {
	t.Helper()
	p := filepath.Join(work, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPRStackStatusAndSync_CascadesAndPushes(t *testing.T) {
	work, origin, git := initCLIStackGitEnv(t)

	writeWorkFile(t, work, ".gitignore", ".uta/\n")
	writeWorkFile(t, work, "README.md", "base\n")
	git(work, "add", "-A")
	git(work, "commit", "-q", "-m", "initial")
	git(work, "remote", "add", "origin", origin)
	git(work, "push", "-q", "-u", "origin", "main")
	m0 := git(work, "rev-parse", "HEAD")

	st, err := ghpr.PlanWaves("Auth Stack", "main", []ghpr.WaveTask{
		{ID: "db"},
		{ID: "api", Needs: []string{"db"}},
		{ID: "ui", Needs: []string{"api"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	st.Goal = "Implement layered auth"

	// Create and push 3 chained wave branches.
	git(work, "checkout", "-q", "-B", st.Waves[0].Branch, "main")
	writeWorkFile(t, work, "db.txt", "v1\n")
	git(work, "add", "-A")
	git(work, "commit", "-q", "-m", "wave 1")
	w1a := git(work, "rev-parse", "HEAD")
	git(work, "push", "-q", "-u", "origin", st.Waves[0].Branch)
	st.Waves[0].BaseOID = m0
	st.Waves[0].HeadOID = w1a
	st.Waves[0].PRNumber = 11
	st.Waves[0].PRState = "OPEN"

	git(work, "checkout", "-q", "-B", st.Waves[1].Branch, st.Waves[0].Branch)
	writeWorkFile(t, work, "api.txt", "v1\n")
	git(work, "add", "-A")
	git(work, "commit", "-q", "-m", "wave 2")
	w2a := git(work, "rev-parse", "HEAD")
	git(work, "push", "-q", "-u", "origin", st.Waves[1].Branch)
	st.Waves[1].BaseOID = w1a
	st.Waves[1].HeadOID = w2a
	st.Waves[1].PRNumber = 12
	st.Waves[1].PRState = "OPEN"

	git(work, "checkout", "-q", "-B", st.Waves[2].Branch, st.Waves[1].Branch)
	writeWorkFile(t, work, "ui.txt", "v1\n")
	git(work, "add", "-A")
	git(work, "commit", "-q", "-m", "wave 3")
	w3a := git(work, "rev-parse", "HEAD")
	git(work, "push", "-q", "-u", "origin", st.Waves[2].Branch)
	st.Waves[2].BaseOID = w2a
	st.Waves[2].HeadOID = w3a
	st.Waves[2].PRNumber = 13
	st.Waves[2].PRState = "OPEN"

	if err := ghpr.SaveStack(work, st); err != nil {
		t.Fatal(err)
	}

	// Land an extra fix commit on Wave 1 and push Wave 1.
	git(work, "checkout", "-q", st.Waves[0].Branch)
	writeWorkFile(t, work, "db.txt", "v2-repaired\n")
	git(work, "add", "db.txt")
	git(work, "commit", "-q", "-m", "fix wave 1")
	git(work, "push", "-q", "origin", st.Waves[0].Branch)
	git(work, "checkout", "-q", "main")

	wave1State := "OPEN"
	var editCalls []string
	ghRunner := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		key := strings.Join(args[:2], " ")
		switch key {
		case "pr view":
			num := args[2]
			state := "OPEN"
			if num == "11" {
				state = wave1State
			}
			return []byte(fmt.Sprintf(`{"number":%s,"url":"https://github.com/o/r/pull/%s","title":"w","state":%q,"headRefName":"b","headRefOid":"00","isCrossRepository":false}`, num, num, state)), nil
		case "pr edit":
			editCalls = append(editCalls, strings.Join(args, " "))
			return nil, nil
		default:
			return nil, fmt.Errorf("unexpected gh call: %v", args)
		}
	}

	// Status JSON reports NeedsSync on waves 2 and 3.
	statusCmd := newPRStackCmdWithRunner(ghRunner)
	var out, errBuf bytes.Buffer
	statusCmd.SetOut(&out)
	statusCmd.SetErr(&errBuf)
	statusCmd.SetArgs([]string{"status", "auth-stack", "--workdir", work, "--json"})
	if err := statusCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("stack status --json: %v\n%s", err, errBuf.String())
	}
	var rep stackStatusReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode status json: %v\n%s", err, out.String())
	}
	if rep.Waves[0].NeedsSync || !rep.Waves[1].NeedsSync || !rep.Waves[2].NeedsSync {
		t.Errorf("unexpected NeedsSync flags: %+v", rep.Waves)
	}

	// Human-readable table status renders all waves and sync indicators.
	statusTableCmd := newPRStackCmdWithRunner(ghRunner)
	out.Reset()
	errBuf.Reset()
	statusTableCmd.SetOut(&out)
	statusTableCmd.SetErr(&errBuf)
	statusTableCmd.SetArgs([]string{"status", "--workdir", work})
	if err := statusTableCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("stack status table: %v", err)
	}
	for _, want := range []string{"Stack: auth-stack (base: main)", "needs-rebase", "#11 (OPEN)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status table missing %q:\n%s", want, out.String())
		}
	}

	// Dry-run sync prints planned rebases and leaves remote wave 2 untouched.
	syncDry := newPRStackCmdWithRunner(ghRunner)
	out.Reset()
	errBuf.Reset()
	syncDry.SetOut(&out)
	syncDry.SetErr(&errBuf)
	syncDry.SetArgs([]string{"sync", "auth-stack", "--workdir", work, "--dry-run"})
	if err := syncDry.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("stack sync --dry-run: %v", err)
	}
	if !strings.Contains(out.String(), "2 wave(s) in stack \"auth-stack\" would update") {
		t.Errorf("dry-run output:\n%s", out.String())
	}
	if got := git(work, "--git-dir", origin, "rev-parse", "refs/heads/"+st.Waves[1].Branch); got != w2a {
		t.Fatal("dry run pushed to origin")
	}

	// Real sync cascades git rebase --onto and pushes waves 2 and 3 with --force-with-lease.
	syncCmd := newPRStackCmdWithRunner(ghRunner)
	out.Reset()
	errBuf.Reset()
	syncCmd.SetOut(&out)
	syncCmd.SetErr(&errBuf)
	syncCmd.SetArgs([]string{"sync", "--workdir", work})
	if err := syncCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("stack sync: %v\n%s", err, errBuf.String())
	}
	if got := git(work, "--git-dir", origin, "show", st.Waves[2].Branch+":db.txt"); got != "v2-repaired" {
		t.Errorf("origin wave 3 db.txt = %q, want v2-repaired", got)
	}

	// Now merge Wave 1 into main and verify Wave 2 retargets its GitHub PR base to main.
	git(work, "checkout", "-q", "main")
	writeWorkFile(t, work, "db.txt", "v2-repaired\n")
	git(work, "add", "-A")
	git(work, "commit", "-q", "-m", "merge wave 1 (#11)")
	git(work, "push", "-q", "origin", "main")
	wave1State = "MERGED"

	syncMerged := newPRStackCmdWithRunner(ghRunner)
	out.Reset()
	errBuf.Reset()
	syncMerged.SetOut(&out)
	syncMerged.SetErr(&errBuf)
	syncMerged.SetArgs([]string{"sync", "auth-stack", "--workdir", work})
	if err := syncMerged.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("stack sync after merge: %v\n%s", err, errBuf.String())
	}
	if len(editCalls) != 1 || editCalls[0] != "pr edit 12 --base main" {
		t.Errorf("expected pr edit 12 --base main, got %v", editCalls)
	}
}

const fakeStackGH = `#!/bin/sh
echo "$*" >> "$FAKE_GH_LOG"
case "$1 $2" in
"pr create")
  n=1
  if [ -f "$FAKE_GH_SEQ" ]; then
    n=$(( $(cat "$FAKE_GH_SEQ") + 1 ))
  fi
  echo "$n" > "$FAKE_GH_SEQ"
  printf 'https://github.com/o/r/pull/%d\n' "$((100 + n))"
  ;;
*)
  echo "fake gh: unexpected: $*" >&2
  exit 2
  ;;
esac
`

func TestPRStackCreate_EndToEndFromDAGYAML(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh scripts")
	}
	work, origin, git := initCLIStackGitEnv(t)

	writeWorkFile(t, work, "README.md", "service\n")
	git(work, "add", "-A")
	git(work, "commit", "-q", "-m", "initial")
	git(work, "remote", "add", "origin", origin)
	git(work, "push", "-q", "-u", "origin", "main")

	root := filepath.Dir(work)
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	ghLog := filepath.Join(root, "gh.log")
	ghSeq := filepath.Join(root, "gh.seq")
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeStackGH), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_GH_LOG", ghLog)
	t.Setenv("FAKE_GH_SEQ", ghSeq)

	workerScript := filepath.Join(bin, "builder.sh")
	scriptBody := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "builder 1.0.0"; exit 0; fi
case "$1" in
*CREATE_SCHEMA*)
  echo "table users" > schema.txt
  echo "SCHEMA_READY"
  ;;
*CREATE_API*)
  echo "routes v1" > api.txt
  if echo "$1" | grep -q "SCHEMA_READY"; then
    echo "used-upstream" > upstream.txt
  fi
  echo "API_READY"
  ;;
*CREATE_DOCS*)
  echo "docs v1" > docs.txt
  echo "DOCS_READY"
  ;;
esac
`
	if err := os.WriteFile(workerScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	provDir := filepath.Join(os.Getenv("UTA_HOME"), "providers")
	if err := os.MkdirAll(provDir, 0o755); err != nil {
		t.Fatal(err)
	}
	desc := fmt.Sprintf("name: builder\nbinary: %s\ndetect:\n  args: [\"--version\"]\ninvocation:\n  argv: [\"{{prompt}}\"]\noutput:\n  format: text\n", workerScript)
	if err := os.WriteFile(filepath.Join(provDir, "builder.yaml"), []byte(desc), 0o644); err != nil {
		t.Fatal(err)
	}

	dagYAML := `version: 2
goal: Build Service
defaults:
  worker: builder
subtasks:
  - id: schema
    title: Create schema
    prompt: CREATE_SCHEMA
  - id: api
    title: Create API
    needs: [schema]
    prompt: CREATE_API
  - id: docs
    title: Create docs
    needs: [schema]
    isolation: worktree
    prompt: CREATE_DOCS
`
	dagPath := filepath.Join(root, "dag.yaml")
	if err := os.WriteFile(dagPath, []byte(dagYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := newPRCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--stack", "-f", dagPath, "--workdir", work, "--draft"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("uta pr --stack: %v\nstderr:\n%s", err, stderr.String())
	}

	for _, wantURL := range []string{"https://github.com/o/r/pull/101", "https://github.com/o/r/pull/102"} {
		if !strings.Contains(stdout.String(), wantURL) {
			t.Errorf("stdout missing %s:\n%s", wantURL, stdout.String())
		}
	}

	// Verify persisted stack metadata under .uta/pr-stacks/build-service.json.
	saved, err := ghpr.LoadStack(work, "build-service")
	if err != nil {
		t.Fatalf("LoadStack: %v", err)
	}
	if len(saved.Waves) != 2 {
		t.Fatalf("waves = %d, want 2: %+v", len(saved.Waves), saved.Waves)
	}
	w1, w2 := saved.Waves[0], saved.Waves[1]
	if w1.Branch != "uta/build-service/01-schema" || w1.BaseBranch != "main" || w1.PRNumber != 101 {
		t.Errorf("wave 1 = %+v", w1)
	}
	if w2.Branch != "uta/build-service/02-api-docs" || w2.BaseBranch != w1.Branch || w2.PRNumber != 102 {
		t.Errorf("wave 2 = %+v", w2)
	}

	// Verify remote branches and upstream outcome propagation.
	if got := git(work, "--git-dir", origin, "show", w1.Branch+":schema.txt"); got != "table users" {
		t.Errorf("wave 1 schema.txt = %q", got)
	}
	if got := git(work, "--git-dir", origin, "show", w2.Branch+":api.txt"); got != "routes v1" {
		t.Errorf("wave 2 api.txt = %q", got)
	}
	if got := git(work, "--git-dir", origin, "show", w2.Branch+":docs.txt"); got != "docs v1" {
		t.Errorf("wave 2 docs.txt = %q", got)
	}
	if got := git(work, "--git-dir", origin, "show", w2.Branch+":upstream.txt"); got != "used-upstream" {
		t.Errorf("wave 2 did not receive wave 1 outcome: %q", got)
	}

	ghLogBytes, _ := os.ReadFile(ghLog)
	logStr := string(ghLogBytes)
	if !strings.Contains(logStr, "--base main --head uta/build-service/01-schema --draft") {
		t.Errorf("gh log missing wave 1 pr create:\n%s", logStr)
	}
	if !strings.Contains(logStr, "--base uta/build-service/01-schema --head uta/build-service/02-api-docs --draft") {
		t.Errorf("gh log missing wave 2 chained pr create:\n%s", logStr)
	}
}
