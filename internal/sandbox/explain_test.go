package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// explained is a sandbox over a project that has rules of its own, with
// the built-in rules and the ones that always hold around them.
func explained(t *testing.T) (sb *Sandbox, work, home string) {
	t.Helper()
	work = tree(t, "src/a.go", ".uta/sandbox.yaml", ".git/hooks/pre-commit", ".git/config",
		"secrets/key", "secrets/public/readme", "vault/key", "vault/out/report", "migrations/001.sql")
	home = tree(t, ".ssh/id", "credentials.env")
	rules := "deny_read: [secrets, vault]\nread: [secrets/public]\nwrite: [vault/out]\ndeny_write: [migrations]\n"
	if err := os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte(rules), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	sb = New(Options{UTAHome: filepath.Join(home, "uta")})
	t.Cleanup(sb.Close)
	return sb, work, home
}

func TestExplainNamesTheRuleThatDecides(t *testing.T) {
	sb, work, home := explained(t)
	project := ProjectFile(work)
	type rule struct{ kind, entry, source string }
	none := rule{}
	// A path no rule names: not in the project, not in the home directory.
	elsewhere := filepath.Join(tree(t, "x"), "hosts")

	for _, c := range []struct {
		path        string
		read, write bool
		readBy      rule
		writeBy     rule
	}{
		// An ordinary file: nothing hides it, and it is writable because the
		// working directory is.
		{"src/a.go", true, true, none, rule{"write", "{workdir}", "built-in rules"}},
		{"src/new.go", true, true, none, rule{"write", "{workdir}", "built-in rules"}},
		// Outside every rule: what holds without rules.
		{elsewhere, true, false, none, none},
		// A built-in rule, written with a placeholder.
		{".git/hooks/pre-commit", true, false, none, rule{"deny_write", "{git_common_dir}/hooks", "built-in rules"}},
		// The rules that do not come from a file.
		{".uta/sandbox.yaml", true, false, none, rule{"deny_write", "{workdir}/.uta", Always}},
		{filepath.Join(home, "uta", "credentials.env"), false, false, rule{"deny_read", "{uta_home}", Always}, rule{"deny_read", "{uta_home}", Always}},
		// The project's own rules, by the file they are in.
		{"migrations/001.sql", true, false, none, rule{"deny_write", "migrations", project}},
		{"secrets/key", false, false, rule{"deny_read", "secrets", project}, rule{"deny_read", "secrets", project}},
		{"secrets/public/readme", true, false, rule{"read", "secrets/public", project}, rule{"deny_read", "secrets", project}},
		// A writable path below a hidden one: there the write rule is why it
		// can be read.
		{"vault/out/report", true, true, rule{"write", "vault/out", project}, rule{"write", "vault/out", project}},
		{filepath.Join(home, ".ssh", "id"), false, false, rule{"deny_read", "~/.ssh", "built-in rules"}, rule{"deny_read", "~/.ssh", "built-in rules"}},
	} {
		list, err := sb.Explain(work, nil, c.path)
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		e := list[0]
		if e.Path != c.path || !filepath.IsAbs(e.Resolved) {
			t.Errorf("%s: path=%q resolved=%q", c.path, e.Path, e.Resolved)
		}
		check := func(what string, v Verdict, allowed bool, want rule) {
			t.Helper()
			if v.Allowed != allowed {
				t.Errorf("%s: %s allowed = %v, want %v", c.path, what, v.Allowed, allowed)
			}
			switch {
			case want == none && v.Rule != nil:
				t.Errorf("%s: %s is decided by %s, want no rule", c.path, what, v.Rule)
			case want != none && (v.Rule == nil || v.Rule.Kind != want.kind || v.Rule.Entry != want.entry || v.Rule.Source != want.source):
				t.Errorf("%s: %s is decided by %v, want %+v", c.path, what, v.Rule, want)
			}
		}
		check("read", e.Read, c.read, c.readBy)
		check("write", e.Write, c.write, c.writeBy)

		// The explanation and the enforcers must never disagree.
		pol, err := sb.policy(mustLoad(t, work, sb.opts.UTAHome), work, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if pol.Readable(e.Resolved) != e.Read.Allowed || pol.Writable(e.Resolved) != e.Write.Allowed {
			t.Errorf("%s: explained read=%v write=%v, enforced read=%v write=%v", c.path,
				e.Read.Allowed, e.Write.Allowed, pol.Readable(e.Resolved), pol.Writable(e.Resolved))
		}
	}
}

func mustLoad(t *testing.T, work, home string) *Rules {
	t.Helper()
	r, err := Load(work, home)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestExplainResolvesLinksAndNamesTheRuleByItsPath(t *testing.T) {
	sb, work, home := explained(t)
	link := filepath.Join(work, "key")
	if err := os.Symlink(filepath.Join(home, ".ssh", "id"), link); err != nil {
		t.Skip("no symbolic links here:", err)
	}
	list, err := sb.Explain(work, nil, "key")
	if err != nil {
		t.Fatal(err)
	}
	e := list[0]
	if e.Resolved != filepath.Join(home, ".ssh", "id") || e.Read.Allowed {
		t.Errorf("a link to a hidden file: resolved=%q readable=%v", e.Resolved, e.Read.Allowed)
	}
	if e.Read.Rule == nil || e.Read.Rule.Path != filepath.Join(home, ".ssh") {
		t.Errorf("the rule's path here = %+v, want %s", e.Read.Rule, filepath.Join(home, ".ssh"))
	}
}

// A rule two files name belongs to the later one: that is the file whose
// word counts for the path.
func TestRuleSourceIsWhereItWasLastWritten(t *testing.T) {
	r := mustRules(t, "deny_read: ['~/.ssh', mine]\n", "deny_read: [mine, theirs]\n")
	for entry, want := range map[string]string{"~/.gnupg": "built-in rules", "~/.ssh": "file 1", "mine": "file 2", "theirs": "file 2"} {
		if got := r.sourceOf(kindDenyRead, entry); got != want {
			t.Errorf("source of %q = %q, want %q", entry, got, want)
		}
	}
	if got := r.sourceOf(kindWrite, "mine"); got != "" {
		t.Errorf("a deny_read entry is known as a write entry from %q", got)
	}
	fresh := mustRules(t, "extends: none\nwrite: [out]\n")
	if got := fresh.sourceOf(kindDenyRead, "~/.ssh"); got != "" {
		t.Errorf("extends: none keeps the source %q", got)
	}
	if got := fresh.sourceOf(kindWrite, "out"); got != "file 1" {
		t.Errorf("source after extends: none = %q", got)
	}
}

// When two rules name the same path, the one written later decides. Without
// that a rules file could not give back what the built-in rules hide, and
// a project could not take back what the user's file gave.
func TestALaterFileDecidesAboutTheSamePath(t *testing.T) {
	work := tree(t, "a.txt", "vendor/x", "open/x", "both/x")
	home := tree(t, ".ssh/id", ".config/gh/hosts.yml", ".gnupg/key", "uta/credentials.env")
	scope := Scope{Workdir: work, UserHome: home, UTAHome: filepath.Join(home, "uta")}
	type access struct{ read, write bool }

	for name, c := range map[string]struct {
		files []string
		path  string
		want  access
		by    string // the source of the rule that decides about reading
	}{
		"the built-in rules alone":           {nil, "~/.ssh/id", access{false, false}, "built-in rules"},
		"a file gives back what they hide":   {[]string{"read: ['~/.ssh']\n"}, "~/.ssh/id", access{true, false}, "file 1"},
		"and gives it back for writing":      {[]string{"write: ['~/.ssh']\n"}, "~/.ssh/id", access{true, true}, "file 1"},
		"what it does not name stays hidden": {[]string{"read: ['~/.ssh']\n"}, "~/.gnupg/key", access{false, false}, "built-in rules"},
		"the next file takes it back":        {[]string{"read: ['~/.ssh']\n", "deny_read: ['~/.ssh']\n"}, "~/.ssh/id", access{false, false}, "file 2"},
		"and the other way round":            {[]string{"deny_read: [open]\n", "read: [open]\n"}, "open/x", access{true, false}, "file 2"},
		"a later allow over an earlier deny": {[]string{"deny_write: [vendor]\n", "write: [vendor]\n"}, "vendor/x", access{true, true}, ""},
		// The second file takes writing back, not reading: making a path
		// writable also made it readable, and nothing later hides it again.
		"a later deny over an earlier allow":   {[]string{"write: ['~/.config/gh']\n", "deny_write: ['~/.config/gh']\n"}, "~/.config/gh/hosts.yml", access{true, false}, "file 1"},
		"in one file the deny decides":         {[]string{"deny_read: [both]\nread: [both]\n"}, "both/x", access{false, false}, "file 1"},
		"the deeper path before the later one": {[]string{"read: ['~/.config/gh/hosts.yml']\n", "deny_read: ['~/.config']\n"}, "~/.config/gh/hosts.yml", access{true, false}, "file 1"},
		// What holds always is read after every file.
		"no file opens .uta":       {[]string{"write: ['.uta']\n"}, ".uta/permissions.yaml", access{true, false}, ""},
		"no file shows uta's home": {[]string{"read: ['{uta_home}']\n"}, filepath.Join(home, "uta", "credentials.env"), access{false, false}, Always},
	} {
		p := mustRules(t, c.files...).resolve(scope, nil)
		target := c.path
		if rest, ok := strings.CutPrefix(target, "~/"); ok {
			target = filepath.Join(home, filepath.FromSlash(rest))
		}
		e := p.Explain(target)
		if got := (access{e.Read.Allowed, e.Write.Allowed}); got != c.want {
			t.Errorf("%s: read=%v write=%v, want read=%v write=%v", name, got.read, got.write, c.want.read, c.want.write)
		}
		if c.by != "" && (e.Read.Rule == nil || e.Read.Rule.Source != c.by) {
			t.Errorf("%s: reading is decided by %v, want a rule from %q", name, e.Read.Rule, c.by)
		}
		// Both enforcers are built from Readable and Writable; they must say
		// what the explanation says.
		if p.Readable(e.Resolved) != e.Read.Allowed || p.Writable(e.Resolved) != e.Write.Allowed {
			t.Errorf("%s: the enforcers and the explanation disagree", name)
		}
	}
}

func TestExplainWithoutASandbox(t *testing.T) {
	var none *Sandbox
	if _, err := none.Explain(".", nil, "x"); err == nil {
		t.Error("a nil sandbox explained rules it does not have")
	}
	// Off is a mode, not the absence of rules: they can still be explained.
	sb, work, _ := explained(t)
	off := New(Options{Mode: ModeOff, UTAHome: sb.opts.UTAHome})
	defer off.Close()
	list, err := off.Explain(work, nil, "secrets/key")
	if err != nil || len(list) != 1 || list[0].Read.Allowed {
		t.Errorf("explain with the sandbox off: %+v, %v", list, err)
	}
}

// hinted returns the hint for output of a command that failed in the
// project of explained.
func hinted(t *testing.T, sb *Sandbox, work, output string) string {
	t.Helper()
	fakeBackend(t, backend{name: backendSeatbelt, bin: seatbeltPath})
	selfTestMu.Lock()
	selfTestDone[seatbeltPath] = nil
	selfTestMu.Unlock()
	t.Cleanup(func() {
		selfTestMu.Lock()
		delete(selfTestDone, seatbeltPath)
		selfTestMu.Unlock()
	})
	c, err := sb.Shell(context.Background(), work, nil, "true")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	return c.Hint(output)
}

func TestHintNamesTheFileAndTheRule(t *testing.T) {
	sb, work, home := explained(t)
	key := filepath.Join(home, ".ssh", "id")
	hook := filepath.Join(work, ".git", "hooks", "pre-commit")
	// A path no rule names: not in the project, not in the home directory.
	elsewhere := filepath.Join(tree(t, "x"), "uta-test")

	for name, c := range map[string]struct {
		output string
		want   []string // all must be in the hint; none means no hint at all
		not    []string
	}{
		"a protected file, macOS wording": {
			output: "sh: " + hook + ": Operation not permitted",
			want:   []string{hook + " can be read but not written", `deny_write "{git_common_dir}/hooks" (built-in rules)`},
		},
		"a protected file, relative and quoted": {
			output: "touch: cannot touch 'migrations/002.sql': Read-only file system",
			want:   []string{filepath.Join(work, "migrations", "002.sql") + " can be read but not written", `deny_write "migrations"`, ProjectFile(work)},
		},
		// Linux hides a file by putting nothing in its place, so the error
		// says nothing of permissions.
		"a hidden file without a refusal": {
			output: "cat: " + key + ": No such file or directory",
			want:   []string{"The rules hide " + key, `deny_read "~/.ssh" (built-in rules)`},
		},
		"a hidden name in the project": {
			output: "error: could not load secrets/key",
			want:   []string{"The rules hide " + filepath.Join(work, "secrets", "key"), `deny_read "secrets"`},
		},
		"the held .uta on Linux": {
			output: "mkdir: cannot create directory ‘.uta’: File exists",
			want:   []string{filepath.Join(work, ".uta") + " can be read but not written", Always},
		},
		"outside every rule": {
			output: "touch: " + elsewhere + ": Read-only file system",
			want:   []string{elsewhere + " can be read but not written: no rule allows writing there"},
		},
		// The shell names itself first; it is not the file that was refused.
		"the program that reports is not the file": {
			output: "/bin/sh: " + hook + ": Operation not permitted",
			want:   []string{hook + " can be read but not written"},
			not:    []string{"/bin/sh can be read"},
		},
		// A file that is not a program keeps its place at the start.
		"a line that starts with the file": {
			output: elsewhere + ": Read-only file system",
			want:   []string{elsewhere + " can be read but not written"},
		},
		"a refusal without a file": {
			output: "fatal: permission denied while starting",
			want:   []string{"[uta sandbox]"},
			not:    []string{"The rules hide", "can be read but not written"},
		},
		"the network": {
			output: "curl: (6) Could not resolve host: example.com",
			want:   []string{"limited to this machine"},
			not:    []string{"can be read but not written"},
		},
		// Most files cannot be written. A mention of one is not a finding.
		"a file that cannot be written, in an ordinary failure": {
			output: "FAIL: expected " + elsewhere + " to have 3 lines\nFAIL: migrations/001.sql has a syntax error",
		},
		"a file that exists, in an ordinary failure": {
			output: "mkdir: src: File exists",
		},
		"an ordinary failure": {
			output: "--- FAIL: TestX (0.00s)\n    x_test.go:12: got 1, want 2",
		},
	} {
		got := hinted(t, sb, work, c.output)
		if len(c.want) == 0 && got != "" {
			t.Errorf("%s: an unexpected hint: %q", name, got)
		}
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: the hint lacks %q:\n%s", name, w, got)
			}
		}
		for _, n := range c.not {
			if strings.Contains(got, n) {
				t.Errorf("%s: the hint has %q:\n%s", name, n, got)
			}
		}
	}
}

func TestHintIsBounded(t *testing.T) {
	sb, work, _ := explained(t)
	var out strings.Builder
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		out.WriteString("cat: secrets/" + name + ": No such file or directory\n")
	}
	got := hinted(t, sb, work, out.String())
	if n := strings.Count(got, "The rules hide"); n != blameFindings {
		t.Errorf("%d files named, want %d:\n%s", n, blameFindings, got)
	}
	// The end of the output is where the error is.
	if !strings.Contains(got, filepath.Join(work, "secrets", "e")) {
		t.Errorf("the last line was not looked at first:\n%s", got)
	}
	// One file named many times is named once.
	got = hinted(t, sb, work, strings.Repeat("cat: secrets/key: No such file or directory\n", 50))
	if n := strings.Count(got, "The rules hide"); n != 1 {
		t.Errorf("one file named %d times", n)
	}
	// Also when it is spelled in two ways.
	got = hinted(t, sb, work, "cat: secrets/key: No such file or directory\nopen "+filepath.Join(work, "secrets", "key")+": no such file")
	if n := strings.Count(got, "The rules hide"); n != 1 {
		t.Errorf("one file spelled in two ways is named %d times:\n%s", n, got)
	}
	// Output without end does not make the hint slow or long.
	got = hinted(t, sb, work, strings.Repeat("word ", 100000)+"\ncat: secrets/key: No such file or directory")
	if !strings.Contains(got, "The rules hide") || len(got) > 2000 {
		t.Errorf("long output: hint of %d bytes", len(got))
	}
}
