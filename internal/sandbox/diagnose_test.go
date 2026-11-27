package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSystem replaces what a diagnosis looks at: files maps a path to its
// content and env a variable to its value. Without it a test would depend
// on the machine it runs on: on Ubuntu the built-in reason for AppArmor
// applies to any failure of bubblewrap.
func fakeSystem(t *testing.T, files, env map[string]string) {
	t.Helper()
	old := system
	system.readFile = func(p string) ([]byte, error) {
		if content, ok := files[p]; ok {
			return []byte(content), nil
		}
		return nil, os.ErrNotExist
	}
	system.exists = func(p string) bool { _, ok := files[p]; return ok }
	system.getenv = func(name string) string { return env[name] }
	t.Cleanup(func() { system = old })
}

// diagnosisRules are rules that know nothing but the given entries.
func diagnosisRules(t *testing.T, entries string) *Rules {
	t.Helper()
	return mustRules(t, "extends: none\ndiagnose:\n"+entries)
}

func TestDiagnoseConditions(t *testing.T) {
	fakeSystem(t, map[string]string{"/sys/one": "1\n", "/sys/zero": "0\n", "/sys/dir": ""}, map[string]string{"SET": "yes", "EMPTY": ""})
	for name, tc := range map[string]struct {
		entry string
		want  bool
	}{
		"output, other case":      {`{output: "UID MAP", say: x}`, true},
		"output, absent":          {`{output: "seccomp", say: x}`, false},
		"file exists":             {`{file: /sys/one, say: x}`, true},
		"file missing":            {`{file: /sys/none, say: x}`, false},
		"content equal":           {`{file: /sys/one, equals: "1", say: x}`, true},
		"content differs":         {`{file: /sys/zero, equals: "1", say: x}`, false},
		"content of nothing":      {`{file: /sys/none, equals: "", say: x}`, false},
		"empty content":           {`{file: /sys/dir, equals: "", say: x}`, true},
		"variable set":            {`{env: SET, say: x}`, true},
		"variable empty":          {`{env: EMPTY, say: x}`, false},
		"variable unset":          {`{env: UNSET, say: x}`, false},
		"all hold":                {`{output: "uid map", file: /sys/one, equals: "1", env: SET, say: x}`, true},
		"one of several does not": {`{output: "uid map", file: /sys/zero, equals: "1", env: SET, say: x}`, false},
	} {
		got := diagnosisRules(t, "  - "+tc.entry+"\n").diagnose("bwrap: setting up uid map: Permission denied")
		if (got != nil) != tc.want {
			t.Errorf("%s: applies = %v, want %v", name, got != nil, tc.want)
		}
	}
}

// The real lookups, once: a file, its content, a variable.
func TestDiagnoseLooksAtTheRealSystem(t *testing.T) {
	dir := tree(t, "flag")
	if err := os.WriteFile(filepath.Join(dir, "flag"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UTA_TEST_DIAGNOSE", "yes")
	// Single quotes: a path on Windows has backslashes.
	r := diagnosisRules(t, `  - {file: '`+filepath.Join(dir, "flag")+`', equals: "1", env: UTA_TEST_DIAGNOSE, say: found}
`)
	if d := r.diagnose("anything"); d == nil || d.Say != "found" {
		t.Errorf("got %+v", d)
	}
	r = diagnosisRules(t, `  - {file: '`+filepath.Join(dir, "missing")+`', say: found}
`)
	if d := r.diagnose("anything"); d != nil {
		t.Errorf("a file that is not there applied: %+v", d)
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
	fakeSystem(t, nil, nil)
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

// The built-in reasons, on the systems they are written for. The messages
// and the files are the ones the sandbox workflow printed on those systems.
func TestBuiltInDiagnoses(t *testing.T) {
	const (
		appArmor  = "/proc/sys/kernel/apparmor_restrict_unprivileged_userns"
		clone     = "/proc/sys/kernel/unprivileged_userns_clone"
		maxUserNS = "/proc/sys/user/max_user_namespaces"
		failed    = "bwrap cannot confine a command here "
	)
	ubuntu := map[string]string{appArmor: "1\n", clone: "1\n", maxUserNS: "55554\n"}
	with := func(base map[string]string, extra ...string) map[string]string {
		out := map[string]string{}
		for k, v := range base {
			out[k] = v
		}
		for _, name := range extra {
			out[name] = ""
		}
		return out
	}
	for name, tc := range map[string]struct {
		files   map[string]string
		env     map[string]string
		message string
		// say is text of the cause, fix text of the fix; an empty say means
		// that no reason may apply.
		say, fix string
	}{
		"bubblewrap missing": {
			message: "bubblewrap (bwrap) is not installed",
			say:     "bubblewrap is the program", fix: "bubblewrap",
		},
		"uta inside a sandbox on macOS": {
			message: "seatbelt cannot confine a command here (sandbox-exec: sandbox_apply: Operation not permitted)",
			say:     "inside a sandbox", fix: "--sandbox off",
		},
		"Ubuntu 24.04": {
			files:   ubuntu,
			message: failed + "(bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted)",
			say:     "AppArmor", fix: "apparmor_parser -r /etc/apparmor.d/uta",
		},
		"Ubuntu, another bubblewrap": {
			files:   ubuntu,
			message: failed + "(bwrap: setting up uid map: Permission denied)",
			say:     "AppArmor", fix: "apparmor_parser",
		},
		"Ubuntu, a failure not seen before": {
			files:   ubuntu,
			message: failed + "(bwrap: Can't mount proc on /newroot/proc: Operation not permitted)",
			say:     "AppArmor", fix: "apparmor_parser",
		},
		"a plain container": {
			files:   with(ubuntu, "/.dockerenv"),
			message: failed + "(bwrap: No permissions to create a new namespace, likely because the kernel does not allow non-privileged user namespaces.)",
			say:     "in a container", fix: "--security-opt seccomp=unconfined --security-opt apparmor=unconfined --security-opt systempaths=unconfined",
		},
		"a container that may not mount": {
			files:   with(nil, "/.dockerenv"),
			message: failed + "(bwrap: Failed to make / slave: Permission denied)",
			say:     "in a container", fix: "systempaths=unconfined",
		},
		// With the three options the container is out of the way, and what
		// is left is the machine that runs it.
		"a container with the three options on Ubuntu 24.04": {
			files:   with(ubuntu, "/.dockerenv"),
			message: failed + "(bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted)",
			say:     "AppArmor", fix: "--security-opt apparmor=uta in place of apparmor=unconfined",
		},
		"a Podman container": {
			files:   with(nil, "/run/.containerenv"),
			message: failed + "(bwrap: No permissions to create a new namespace)",
			say:     "in a container", fix: "seccomp=unconfined",
		},
		"a pod": {
			env:     map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1"},
			message: failed + "(bwrap: No permissions to create a new namespace)",
			say:     "in a container", fix: "seccomp=unconfined",
		},
		"user namespaces switched off for normal users": {
			files:   map[string]string{clone: "0\n", maxUserNS: "100\n"},
			message: failed + "(bwrap: No permissions to create a new namespace)",
			say:     "normal user", fix: "kernel.unprivileged_userns_clone=1",
		},
		"user namespaces switched off": {
			files:   map[string]string{maxUserNS: "0\n"},
			message: failed + "(bwrap: No permissions to create a new namespace)",
			say:     "not to allow user namespaces", fix: "user.max_user_namespaces",
		},
		"nothing known": {
			files:   map[string]string{clone: "1\n", maxUserNS: "100\n"},
			message: failed + "(bwrap: something new)",
		},
		// A sandbox that ran the command without confining it is not a
		// question of permissions; no cause may be claimed for it.
		"Ubuntu, but the failure is not one of permissions": {
			files:   ubuntu,
			message: "bwrap ran a command but did not confine it",
		},
	} {
		fakeSystem(t, tc.files, tc.env)
		d := DefaultRules().diagnose(tc.message)
		switch {
		case tc.say == "" && d != nil:
			t.Errorf("%s: got the cause %q, want none", name, d.Say)
		case tc.say != "" && (d == nil || !strings.Contains(d.Say, tc.say) || !strings.Contains(d.Fix, tc.fix)):
			t.Errorf("%s: got %+v, want a cause with %q and a fix with %q", name, d, tc.say, tc.fix)
		}
	}
	for _, d := range DefaultRules().Diagnose {
		if d.Fix == "" || d.Say == "" {
			t.Errorf("a built-in reason is incomplete: %+v", d)
		}
	}
}

// A system that cannot confine says why and what to do, wherever it says
// that it cannot.
func TestUnavailableNamesTheCauseAndTheFix(t *testing.T) {
	fakeSystem(t, nil, nil)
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
	fakeSystem(t, nil, nil)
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
