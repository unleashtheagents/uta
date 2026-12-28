package ghpr

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// scripted returns a Runner that answers by the first two gh arguments.
func scripted(answers map[string]func(args []string) ([]byte, error)) (Runner, *[][]string) {
	var calls [][]string
	return func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, args)
		key := strings.Join(args[:2], " ")
		if f, ok := answers[key]; ok {
			return f(args)
		}
		return nil, errors.New("unexpected gh call: " + strings.Join(args, " "))
	}, &calls
}

func TestView(t *testing.T) {
	run, calls := scripted(map[string]func([]string) ([]byte, error){
		"pr view": func([]string) ([]byte, error) {
			return []byte(`{"number":142,"url":"https://github.com/o/r/pull/142","title":"t","state":"OPEN","headRefName":"feat","headRefOid":"abc123","isCrossRepository":false}`), nil
		},
	})
	c := &Client{Dir: "/repo", Run: run}
	pr, err := c.View(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 142 || pr.HeadRefName != "feat" || pr.HeadRefOid != "abc123" || pr.State != "OPEN" || pr.IsCrossRepository {
		t.Errorf("pr = %+v", pr)
	}
	if got := strings.Join((*calls)[0], " "); !strings.HasPrefix(got, "pr view --json ") {
		t.Errorf("without a selector gh must pick the current branch's PR, got: %s", got)
	}
	if _, err := c.View(context.Background(), "142"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join((*calls)[1], " "); !strings.HasPrefix(got, "pr view 142 --json ") {
		t.Errorf("call = %s", got)
	}
	if _, err := c.View(context.Background(), "current"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join((*calls)[2], " "); !strings.HasPrefix(got, "pr view --json ") {
		t.Errorf("with 'current' selector gh must pick the current branch's PR, got: %s", got)
	}
}

func TestChecks_ExitCodesCarryTheOutcome(t *testing.T) {
	const body = `[{"name":"test","state":"FAILURE","bucket":"fail","link":"https://github.com/o/r/actions/runs/77/job/901","workflow":"ci"},
	               {"name":"lint","state":"SUCCESS","bucket":"pass","link":"https://github.com/o/r/actions/runs/77/job/902","workflow":"ci"},
	               {"name":"build","state":"IN_PROGRESS","bucket":"pending","link":"","workflow":"ci"}]`
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"all passed (exit 0)", nil},
		{"a check failed (exit 1)", &ExitError{Code: 1}},
		{"checks pending (exit 8)", &ExitError{Code: 8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, _ := scripted(map[string]func([]string) ([]byte, error){
				"pr checks": func([]string) ([]byte, error) { return []byte(body), tc.err },
			})
			checks, err := (&Client{Run: run}).Checks(context.Background(), 142)
			if err != nil {
				t.Fatalf("Checks: %v", err)
			}
			if len(checks) != 3 || checks[0].Label() != "ci / build" || checks[2].Label() != "ci / test" {
				t.Fatalf("checks = %+v", checks)
			}
			s := Summarize(checks)
			if s.Pass != 1 || s.Fail != 1 || s.Pending != 1 || s.Settled() || len(s.Failed) != 1 || s.Failed[0].Name != "test" {
				t.Errorf("summary = %+v", s)
			}
		})
	}
}

func TestChecks_NoneReportedIsNotAnError(t *testing.T) {
	run, _ := scripted(map[string]func([]string) ([]byte, error){
		"pr checks": func([]string) ([]byte, error) {
			return nil, &ExitError{Code: 1, Stderr: "no checks reported on the 'feat' branch\n"}
		},
	})
	checks, err := (&Client{Run: run}).Checks(context.Background(), 1)
	if err != nil || len(checks) != 0 {
		t.Fatalf("checks=%v err=%v", checks, err)
	}
}

func TestChecks_RealFailureIsAnError(t *testing.T) {
	run, _ := scripted(map[string]func([]string) ([]byte, error){
		"pr checks": func([]string) ([]byte, error) {
			return nil, &ExitError{Code: 1, Stderr: "HTTP 401: Bad credentials"}
		},
	})
	if _, err := (&Client{Run: run}).Checks(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "Bad credentials") {
		t.Fatalf("err = %v", err)
	}
}

func TestSummarize_UnknownAndCancelled(t *testing.T) {
	s := Summarize([]Check{
		{Name: "a", Bucket: "pass"},
		{Name: "b", Bucket: "cancel"},
		{Name: "c", Bucket: "skipping"},
		{Name: "d", Bucket: "something-new"},
		{Name: "e", Bucket: ""},
	})
	if s.Pass != 1 || s.Fail != 1 || s.Skipped != 1 || s.Pending != 2 || s.Total() != 5 {
		t.Errorf("summary = %+v", s)
	}
	if s.Settled() {
		t.Error("a state this code does not know must not be read as finished")
	}
	if Summarize(nil).Total() != 0 || !Summarize(nil).Settled() {
		t.Error("no checks: nothing pending, nothing counted")
	}
}

func TestRunID(t *testing.T) {
	for _, tc := range []struct{ link, run, job string }{
		{"https://github.com/o/r/actions/runs/123456/job/789", "123456", "789"},
		{"https://github.com/o/r/actions/runs/123456", "123456", ""},
		{"https://ghe.example.com/o/r/actions/runs/5/job/6?pr=1", "5", "6"},
		{"https://circleci.com/gh/o/r/42", "", ""},
		{"", "", ""},
	} {
		if run, job := RunID(tc.link); run != tc.run || job != tc.job {
			t.Errorf("RunID(%q) = %q, %q; want %q, %q", tc.link, run, job, tc.run, tc.job)
		}
	}
}

func TestFailedLog(t *testing.T) {
	run, calls := scripted(map[string]func([]string) ([]byte, error){
		"run view": func([]string) ([]byte, error) { return []byte("the log\n"), nil },
	})
	c := &Client{Run: run}
	log, err := c.FailedLog(context.Background(), "77", "901")
	if err != nil || log != "the log\n" {
		t.Fatalf("log=%q err=%v", log, err)
	}
	if got := strings.Join((*calls)[0], " "); got != "run view 77 --log-failed --job 901" {
		t.Errorf("call = %s", got)
	}
	if _, err := c.FailedLog(context.Background(), "", ""); err == nil {
		t.Error("a check without an Actions run has no log")
	}
}

func TestTailAndCleanLog(t *testing.T) {
	log := "test\tRun go test\t2026-11-24T10:00:01.1234567Z === RUN   TestSub\n" +
		"test\tRun go test\t2026-11-24T10:00:01.2234567Z     calc_test.go:9: 2-2\n" +
		"test\tRun go test\t2026-11-24T10:00:01.3234567Z --- FAIL: TestSub (0.00s)\r\n" +
		"a line without the prefix\n"
	clean := CleanLog(log)
	want := "=== RUN   TestSub\n    calc_test.go:9: 2-2\n--- FAIL: TestSub (0.00s)\na line without the prefix\n"
	if clean != want {
		t.Errorf("CleanLog:\n%q\nwant\n%q", clean, want)
	}
	if got := Tail("short", 100); got != "short" {
		t.Errorf("Tail kept = %q", got)
	}
	got := Tail("line one\nline two\nline three\n", 14)
	if !strings.HasPrefix(got, "...(earlier output cut)...\n") || !strings.HasSuffix(got, "line three\n") || strings.Contains(got, "one") {
		t.Errorf("Tail = %q", got)
	}
}

func TestThreadFingerprintAndFilterNewThreads(t *testing.T) {
	t1 := ReviewThread{
		ID:       "PRRT_1",
		Path:     "internal/a.go",
		Line:     12,
		Reviewer: "alice",
		Body:     "check nil error",
		Comments: []ReviewComment{
			{ID: "C1", CreatedAt: "2026-12-01T10:00:00Z", Author: "alice", Body: "check nil error"},
		},
	}
	t1Reply := ReviewThread{
		ID:       "PRRT_1",
		Path:     "internal/a.go",
		Line:     12,
		Reviewer: "alice",
		Body:     "check nil error",
		Comments: []ReviewComment{
			{ID: "C1", CreatedAt: "2026-12-01T10:00:00Z", Author: "alice", Body: "check nil error"},
			{ID: "C2", CreatedAt: "2026-12-01T10:05:00Z", Author: "alice", Body: "also wrap it"},
		},
	}
	t1Edited := ReviewThread{
		ID:       "PRRT_1",
		Path:     "internal/a.go",
		Line:     12,
		Reviewer: "alice",
		Body:     "check nil error and wrap it",
		Comments: []ReviewComment{
			{ID: "C1", CreatedAt: "2026-12-01T10:00:00Z", Author: "alice", Body: "check nil error and wrap it"},
		},
	}
	t2 := ReviewThread{
		ID:       "PRRT_2",
		Path:     "internal/b.go",
		Line:     3,
		Reviewer: "bob",
		Body:     "rename variable",
	}

	fp1 := ThreadFingerprint(t1)
	if fp1 == "" || fp1 != ThreadFingerprint(t1) {
		t.Fatalf("fingerprint not stable: %q", fp1)
	}
	if fp1 == ThreadFingerprint(t1Reply) {
		t.Error("new reply comment must change fingerprint")
	}
	if fp1 == ThreadFingerprint(t1Edited) {
		t.Error("edited comment body must change fingerprint")
	}
	if fp1 == ThreadFingerprint(t2) {
		t.Error("distinct threads must have distinct fingerprints")
	}

	seen := map[string]string{"PRRT_1": fp1}
	if got := FilterNewThreads([]ReviewThread{t1}, seen); got != nil {
		t.Fatalf("unchanged thread should be filtered out, got %+v", got)
	}
	got := FilterNewThreads([]ReviewThread{t1, t2}, seen)
	if len(got) != 1 || got[0].ID != "PRRT_2" {
		t.Fatalf("expected only PRRT_2, got %+v", got)
	}
	// Caller owns marking seen; FilterNewThreads must not mutate it.
	if _, ok := seen["PRRT_2"]; ok {
		t.Error("FilterNewThreads must not mutate seen map")
	}
	got = FilterNewThreads([]ReviewThread{t1Reply}, seen)
	if len(got) != 1 || got[0].ID != "PRRT_1" {
		t.Fatalf("thread with new reply should re-surface, got %+v", got)
	}
	if FilterNewThreads(nil, seen) != nil {
		t.Error("empty input should return nil")
	}
}
