package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// diagnosisRules are rules that know nothing but the given entries, so a
// test does not depend on which of the built-in ones apply to the machine
// it runs on.
func diagnosisRules(t *testing.T, entries string) *Rules {
	t.Helper()
	return mustRules(t, "extends: none\ndiagnose:\n"+entries)
}

func TestDiagnoseConditions(t *testing.T) {
	dir := tree(t, "one", "zero", "sub/")
	for name, content := range map[string]string{"one": "1\n", "zero": "0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("UTA_TEST_DIAGNOSE_SET", "yes")
	t.Setenv("UTA_TEST_DIAGNOSE_EMPTY", "")
	p := func(name string) string { return filepath.Join(dir, name) }

	for name, tc := range map[string]struct {
		entry string
		want  bool
	}{
		"output, other case":      {`{output: "UID MAP", say: x}`, true},
		"output, absent":          {`{output: "seccomp", say: x}`, false},
		"file exists":             {`{file: "` + p("one") + `", say: x}`, true},
		"directory exists":        {`{file: "` + p("sub") + `", say: x}`, true},
		"file missing":            {`{file: "` + p("none") + `", say: x}`, false},
		"content equal":           {`{file: "` + p("one") + `", equals: "1", say: x}`, true},
		"content differs":         {`{file: "` + p("zero") + `", equals: "1", say: x}`, false},
		"content of nothing":      {`{file: "` + p("none") + `", equals: "", say: x}`, false},
		"variable set":            {`{env: UTA_TEST_DIAGNOSE_SET, say: x}`, true},
		"variable empty":          {`{env: UTA_TEST_DIAGNOSE_EMPTY, say: x}`, false},
		"variable unset":          {`{env: UTA_TEST_DIAGNOSE_UNSET, say: x}`, false},
		"all hold":                {`{output: "uid map", file: "` + p("one") + `", equals: "1", env: UTA_TEST_DIAGNOSE_SET, say: x}`, true},
		"one of several does not": {`{output: "uid map", file: "` + p("zero") + `", equals: "1", say: x}`, false},
	} {
		got := diagnosisRules(t, "  - "+tc.entry+"\n").diagnose("bwrap: setting up uid map: Permission denied")
		if (got != nil) != tc.want {
			t.Errorf("%s: applies = %v, want %v", name, got != nil, tc.want)
		}
	}
}

func TestDiagnoseTakesTheFirstThatApplies(t *testing.T) {
	r := diagnosisRules(t, `  - {output: "never printed", say: first}
  - {output: "permission denied", say: second, fix: "do this"}
  - {output: "permission denied", say: third}
`)
	d := r.diagnose("bwrap: Permission denied")
	if d == nil || d.Say != "second" || d.Fix != "do this" {
		t.Errorf("got %+v, want the second entry", d)
	}
	if d := r.diagnose("something nobody has seen"); d != nil {
		t.Errorf("an unknown failure got the diagnosis %q", d.Say)
	}
}

func TestDiagnoseEntriesAreChecked(t *testing.T) {
	for name, src := range map[string]string{
		"says nothing":        "diagnose: [{output: x}]\n",
		"no condition":        "diagnose: [{say: x}]\n",
		"equals without file": "diagnose: [{env: X, equals: '1', say: x}]\n",
		"unknown field":       "diagnose: [{output: x, say: x, when: y}]\n",
	} {
		if _, err := FromYAML([]byte(src)); err == nil {
			t.Errorf("%s: no error for %q", name, src)
		}
	}
}

func TestDiagnoseLayers(t *testing.T) {
	builtIn := len(DefaultRules().Diagnose)
	if builtIn == 0 {
		t.Fatal("the built-in rules know no reason")
	}
	added := mustRules(t, "diagnose: [{output: mine, say: 'our own kernel'}]\n")
	if len(added.Diagnose) != builtIn+1 {
		t.Errorf("a file adds to the built-in reasons: have %d, want %d", len(added.Diagnose), builtIn+1)
	}
	if d := added.diagnose("mine"); d == nil || d.Say != "our own kernel" {
		t.Errorf("got %+v", d)
	}
	if alone := mustRules(t, "extends: none\n"); len(alone.Diagnose) != 0 {
		t.Errorf("extends: none keeps %d reasons", len(alone.Diagnose))
	}
}

// The built-in reasons that depend only on the message can be checked on
// any machine.
func TestBuiltInDiagnoses(t *testing.T) {
	r := DefaultRules()
	for message, want := range map[string]string{
		"bubblewrap (bwrap) is not installed": "bubblewrap",
		"seatbelt cannot confine a command here (sandbox-exec: sandbox_apply: Operation not permitted)": "inside a sandbox",
	} {
		d := r.diagnose(message)
		if d == nil || !strings.Contains(d.Say, want) || d.Fix == "" {
			t.Errorf("%q: got %+v, want a cause that names %q and a fix", message, d, want)
		}
	}
	for _, d := range r.Diagnose {
		if d.Fix == "" {
			t.Errorf("the built-in reason %q has no fix", d.Say)
		}
	}
}

// A system that cannot confine says why and what to do, wherever it says
// that it cannot.
func TestUnavailableNamesTheCauseAndTheFix(t *testing.T) {
	fakeBackend(t, backend{err: errors.New("bwrap cannot confine a command here (bwrap: setting up uid map: Permission denied)")})
	work := tree(t, ".uta/sandbox.yaml")
	rules := "diagnose:\n  - {output: \"uid map\", say: \"The kernel says no.\", fix: \"allow {exe}\\nthen try again\"}\n"
	if err := os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte(rules), 0o644); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	var warnings []string
	sb := New(Options{UTAHome: tree(t, "x"), Warn: func(m string) { warnings = append(warnings, m) }})
	defer sb.Close()
	st, err := sb.Status(work, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Confined || !strings.Contains(st.Reason, "uid map") || st.Cause != "The kernel says no." {
		t.Errorf("status: confined=%v reason=%q cause=%q", st.Confined, st.Reason, st.Cause)
	}
	if want := "allow " + canon(exe) + "\nthen try again"; st.Fix != want {
		t.Errorf("fix = %q, want %q", st.Fix, want)
	}

	c, err := sb.Shell(context.Background(), work, nil, "true")
	if err != nil {
		t.Fatal(err)
	}
	c.Release()
	if len(warnings) != 1 || !strings.Contains(warnings[0], "The kernel says no.") || !strings.Contains(warnings[0], "uta sandbox show") {
		t.Errorf("the warning does not name the cause and where the fix is: %q", warnings)
	}
	if strings.Contains(warnings[0], "then try again") {
		t.Errorf("the warning is one line; the fix belongs to `uta sandbox show`: %q", warnings[0])
	}

	strict := New(Options{Mode: ModeRequire, UTAHome: tree(t, "x")})
	defer strict.Close()
	if _, err := strict.Shell(context.Background(), work, nil, "true"); err == nil || !strings.Contains(err.Error(), "The kernel says no.") {
		t.Errorf("require must refuse and say why, got %v", err)
	}
}

// A failure the rules do not know is reported as it is, without a pointer
// to a fix that does not exist.
func TestUnavailableWithoutAKnownCause(t *testing.T) {
	fakeBackend(t, backend{err: errors.New("something nobody has seen")})
	sb := New(Options{UTAHome: tree(t, "x")})
	defer sb.Close()
	st, err := sb.Status(tree(t, "a"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Cause != "" || st.Fix != "" || st.Reason != "something nobody has seen" {
		t.Errorf("status = %+v", st)
	}
	if got := (&unavailable{reason: st.Reason}).sentence(); strings.Contains(got, "uta sandbox show") {
		t.Errorf("sentence = %q", got)
	}
}
