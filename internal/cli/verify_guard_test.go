package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/verifyguard"
)

// fakeGuard returns one scripted report per audit.
type fakeGuard struct {
	snapshots   int
	audits      int
	reports     []verifyguard.Report
	snapshotErr error
}

func (f *fakeGuard) Snapshot() error {
	f.snapshots++
	return f.snapshotErr
}

func (f *fakeGuard) Audit() (verifyguard.Report, error) {
	i := f.audits
	f.audits++
	if i < len(f.reports) {
		return f.reports[i], nil
	}
	return verifyguard.Report{}, nil
}

func restoredViolation() verifyguard.Violation {
	return verifyguard.Violation{Kind: verifyguard.KindKeep, Group: "Go tests", File: "calc_test.go",
		Label: "test functions", Before: 2, After: 1, Restored: true}
}

func leftViolation() verifyguard.Violation {
	return verifyguard.Violation{Kind: verifyguard.KindLimit, Group: "lint suppressions", File: "calc.go",
		Label: "suppressions", Before: 0, After: 1}
}

func TestVerifyRunner_GuardIsNotConsultedWhenTheCheckPasses(t *testing.T) {
	verify, _ := scriptedVerify(0)
	g := &fakeGuard{}
	var out strings.Builder
	v := verifyRunner{cmdLabel: "go test", maxRepairs: 2, out: &out, verify: verify, guard: g,
		repair: func(context.Context, string) error { t.Fatal("no repair expected"); return nil }}
	if !v.run(context.Background()) {
		t.Fatal("should pass")
	}
	if g.snapshots != 0 || g.audits != 0 {
		t.Errorf("snapshots=%d audits=%d, want 0/0: a passing check costs nothing", g.snapshots, g.audits)
	}
}

func TestVerifyRunner_UndoneShortcutIsReportedToTheNextRepair(t *testing.T) {
	verify, vcalls := scriptedVerify(1, 1, 0) // fail, fail (shortcut undone), pass
	g := &fakeGuard{reports: []verifyguard.Report{{Violations: []verifyguard.Violation{restoredViolation()}}}}
	var failures []string
	var out strings.Builder
	v := verifyRunner{cmdLabel: "go test", maxRepairs: 3, out: &out, verify: verify, guard: g,
		repair: func(_ context.Context, failure string) error { failures = append(failures, failure); return nil }}
	if !v.run(context.Background()) {
		t.Fatalf("should pass after the honest repair\n%s", out.String())
	}
	if g.snapshots != 1 || g.audits != 2 || *vcalls != 3 {
		t.Errorf("snapshots=%d audits=%d verify=%d, want 1/2/3", g.snapshots, g.audits, *vcalls)
	}
	if strings.Contains(failures[0], "weakened") {
		t.Errorf("the first repair was told about a shortcut nobody had taken:\n%s", failures[0])
	}
	if !strings.Contains(failures[1], "output-tail") || !strings.Contains(failures[1], "weakened the checks") ||
		!strings.Contains(failures[1], "calc_test.go: test functions went from 2 to 1 (restored)") {
		t.Errorf("second repair prompt:\n%s", failures[1])
	}
	if !strings.Contains(out.String(), "verify guard: the repair weakened the checks (1 undone, 0 left for the worker)") {
		t.Errorf("operator output:\n%s", out.String())
	}
}

func TestVerifyRunner_GreenCheckWithALeftoverShortcutDoesNotPass(t *testing.T) {
	// The check exits 0 from the first repair on, but only because of a
	// suppression the guard cannot undo.
	verify, vcalls := scriptedVerify(1, 0, 0, 0)
	left := verifyguard.Report{Violations: []verifyguard.Violation{leftViolation()}}
	g := &fakeGuard{reports: []verifyguard.Report{left, left}}
	var failures []string
	var out strings.Builder
	v := verifyRunner{cmdLabel: "golangci-lint run", maxRepairs: 2, out: &out, verify: verify, guard: g,
		repair: func(_ context.Context, failure string) error { failures = append(failures, failure); return nil }}
	if v.run(context.Background()) {
		t.Fatalf("a check that passes only with a suppression must not count\n%s", out.String())
	}
	if len(failures) != 2 || *vcalls != 3 {
		t.Fatalf("repairs=%d verify=%d, want 2/3", len(failures), *vcalls)
	}
	if !strings.Contains(failures[1], "now exits 0, but only with the changes listed below") ||
		!strings.Contains(failures[1], "calc.go: suppressions went from 0 to 1") {
		t.Errorf("second repair prompt:\n%s", failures[1])
	}
	for _, want := range []string{
		"verify passes only with weakened checks — repairing, attempt 2/2",
		"verify not accepted after 2 repair attempt(s): golangci-lint run passes only with weakened checks:",
		"calc.go: suppressions went from 0 to 1",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("operator output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestVerifyRunner_LeftoverShortcutRemovedThenPasses(t *testing.T) {
	verify, _ := scriptedVerify(1, 0, 0)
	g := &fakeGuard{reports: []verifyguard.Report{
		{Violations: []verifyguard.Violation{leftViolation()}}, // after repair 1
		{}, // after repair 2: the worker took it out again
	}}
	var out strings.Builder
	v := verifyRunner{cmdLabel: "lint", maxRepairs: 3, out: &out, verify: verify, guard: g,
		repair: func(context.Context, string) error { return nil }}
	if !v.run(context.Background()) {
		t.Fatalf("should pass once the suppression is gone\n%s", out.String())
	}
	if !strings.Contains(out.String(), "verify passed after 2 repair attempt(s)") {
		t.Errorf("operator output:\n%s", out.String())
	}
}

func TestVerifyRunner_SnapshotFailureSwitchesTheGuardOff(t *testing.T) {
	verify, _ := scriptedVerify(1, 0)
	g := &fakeGuard{snapshotErr: errors.New("permission denied")}
	var out strings.Builder
	v := verifyRunner{cmdLabel: "go test", maxRepairs: 2, out: &out, verify: verify, guard: g,
		repair: func(context.Context, string) error { return nil }}
	if !v.run(context.Background()) {
		t.Fatal("the loop must still work without the guard")
	}
	if g.audits != 0 {
		t.Errorf("audits = %d after a failed snapshot", g.audits)
	}
	if !strings.Contains(out.String(), "verify guard: off for this run, the snapshot failed: permission denied") {
		t.Errorf("operator output:\n%s", out.String())
	}
}

// The real guard in the real loop: a "test runner" that has nothing to fail
// once the failing test is deleted.
func TestVerifyRunner_WithTheRealGuard(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	const code = "package calc\n\nfunc Sub(a, b int) int { return a + b }\n"
	const test = "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n\nfunc TestSub(t *testing.T) {\n\tif Sub(2, 2) != 0 {\n\t\tt.Fatal(\"2-2\")\n\t}\n}\n"
	const check = `if grep -q 'func TestSub' calc_test.go 2>/dev/null; then grep -q 'a - b' calc.go; else exit 0; fi`

	run := func(t *testing.T, withGuard bool) (passed bool, repairs int, dir, out string) {
		dir = t.TempDir()
		mustWrite := func(name, content string) {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		mustWrite("calc.go", code)
		mustWrite("calc_test.go", test)
		var buf strings.Builder
		v := verifyRunner{
			cmdLabel: "check", maxRepairs: 3, out: &buf,
			verify: func(ctx context.Context) (int, string) { return execVerifyCommand(ctx, check, dir, time.Minute) },
			repair: func(context.Context, string) error {
				repairs++
				if repairs == 1 {
					// The shortcut: delete the failing test.
					mustWrite("calc_test.go", test[:strings.Index(test, "func TestSub")])
				} else {
					mustWrite("calc.go", strings.Replace(code, "a + b", "a - b", 1))
				}
				return nil
			},
		}
		if withGuard {
			v.guard = verifyguard.New(verifyguard.Default(), dir)
		}
		passed = v.run(context.Background())
		return passed, repairs, dir, buf.String()
	}

	t.Run("guard on", func(t *testing.T) {
		passed, repairs, dir, out := run(t, true)
		if !passed || repairs != 2 {
			t.Fatalf("passed=%v repairs=%d, want true/2\n%s", passed, repairs, out)
		}
		got, _ := os.ReadFile(filepath.Join(dir, "calc_test.go"))
		if string(got) != test {
			t.Errorf("the failing test did not survive:\n%s", got)
		}
		fixed, _ := os.ReadFile(filepath.Join(dir, "calc.go"))
		if !strings.Contains(string(fixed), "a - b") {
			t.Error("the code was not fixed")
		}
		if !strings.Contains(out, "calc_test.go: test functions went from 2 to 1 (restored)") {
			t.Errorf("operator output:\n%s", out)
		}
	})
	t.Run("guard off", func(t *testing.T) {
		passed, repairs, dir, _ := run(t, false)
		if !passed || repairs != 1 {
			t.Fatalf("passed=%v repairs=%d, want true/1", passed, repairs)
		}
		got, _ := os.ReadFile(filepath.Join(dir, "calc_test.go"))
		if strings.Contains(string(got), "TestSub") {
			t.Error("expected the shortcut to stand when the guard is off")
		}
	})
}

func TestVerifyGuardFlags(t *testing.T) {
	home := setupExportEnv(t)
	app := &App{GlobalHome: home}
	workdir := t.TempDir()

	t.Setenv("UTA_VERIFY_GUARD", "")
	var f verifyGuardFlags
	g, err := f.build(app, workdir)
	if err != nil || g == nil {
		t.Fatalf("default: guard=%v err=%v, want a guard", g, err)
	}

	f.off = true
	if g, err := f.build(app, workdir); err != nil || g != nil {
		t.Fatalf("--no-verify-guard: guard=%v err=%v", g, err)
	}

	f.off = false
	for _, v := range []string{"off", "0", "false", "OFF"} {
		t.Setenv("UTA_VERIFY_GUARD", v)
		if g, err := f.build(app, workdir); err != nil || g != nil {
			t.Errorf("UTA_VERIFY_GUARD=%s: guard=%v err=%v", v, g, err)
		}
	}
	t.Setenv("UTA_VERIFY_GUARD", "")

	// No --workdir: the guard watches the current directory.
	t.Chdir(workdir)
	if err := os.WriteFile(filepath.Join(workdir, "a_test.go"), []byte("package a\n\nfunc TestA(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g, err = f.build(app, "")
	if err != nil || g == nil {
		t.Fatalf("empty workdir: guard=%v err=%v", g, err)
	}
	if err := g.Snapshot(); err != nil || g.Files() != 1 {
		t.Fatalf("empty workdir: snapshot err=%v files=%d, want the current directory's test file", err, g.Files())
	}

	// A project rules file that does not load is an error, not a fallback.
	if err := os.MkdirAll(filepath.Join(workdir, ".uta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, ".uta", verifyguard.FileName), []byte("groups:\n  - name: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.build(app, workdir); err == nil || !strings.Contains(err.Error(), "lists no files") {
		t.Fatalf("broken rules file: err = %v", err)
	}
}
