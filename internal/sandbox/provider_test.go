package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// cliRules are rules with a section for a provider called "cli".
const cliRules = `
deny_read: ['~/.cli']
providers:
  cli:
    network: full
    read: ['~/.cli']
    write: ['~/.cli/state']
    env:
      keep: [CLI_API_KEY]
      set: {CLI_TMP: "{tmp}"}
    seatbelt:
      - '(allow mach-lookup (global-name "com.example.login"))'
`

func TestProviderSectionIsReadAndLayered(t *testing.T) {
	r := mustRules(t, cliRules)
	p := r.Providers["cli"]
	if p == nil || !p.Confine || p.Network != NetworkFull || len(p.Systems) != 0 {
		t.Fatalf("section = %+v", p)
	}
	if r.Network != NetworkLocal || contains(r.Read, "~/.cli") || len(r.Seatbelt) != 0 {
		t.Errorf("what a section says leaked into the rules for commands: network=%s read=%v seatbelt=%v", r.Network, r.Read, r.Seatbelt)
	}

	// A later file adds to a section and can switch it off.
	r = mustRules(t, cliRules, "providers: {cli: {write: ['~/.cli/more'], systems: [plan9]}}\n")
	p = r.Providers["cli"]
	if !contains(p.Write, "~/.cli/state") || !contains(p.Write, "~/.cli/more") || !p.Confine {
		t.Errorf("a later file does not add to the section: %+v", p)
	}
	if own, why := r.forProvider("cli"); own != nil || !strings.Contains(why, "plan9") {
		t.Errorf("a section for another system applies here: %v, %q", own, why)
	}
	r = mustRules(t, cliRules, "providers: {cli: {confine: false}}\n")
	if own, why := r.forProvider("cli"); own != nil || !strings.Contains(why, "confine: false") {
		t.Errorf("confine: false is not honoured: %v, %q", own, why)
	}
	if own, why := mustRules(t).forProvider("nobody"); own != nil || !strings.Contains(why, "no section") {
		t.Errorf("a provider without a section: %v, %q", own, why)
	}
	if r := mustRules(t, "extends: none\n"); len(r.Providers) != 0 {
		t.Errorf("extends: none keeps the sections %v", r.Providers)
	}
}

func TestProviderSectionErrors(t *testing.T) {
	for name, src := range map[string]string{
		"unknown field":         "providers: {cli: {writes: [x]}}\n",
		"bad network":           "providers: {cli: {network: intranet}}\n",
		"empty entry":           "providers: {cli: {read: ['']}}\n",
		"empty name":            "providers: {'': {read: [x]}}\n",
		"name with spaces":      "providers: {' cli': {read: [x]}}\n",
		"empty system":          "providers: {cli: {systems: ['']}}\n",
		"mode is not for one":   "providers: {cli: {mode: off}}\n",
		"profile line, no (":    "seatbelt: ['allow default']\n",
		"profile line, open":    "seatbelt: ['(allow file-read* (subpath \"/x\")']\n",
		"profile line, two":     "seatbelt: ['(allow a)(allow b)']\n",
		"profile line, string":  "seatbelt: ['(allow file-read* (literal \"/x))']\n",
		"profile line, closed":  "seatbelt: ['(allow a))']\n",
		"profile line, section": "providers: {cli: {seatbelt: ['nope']}}\n",
	} {
		if _, err := FromYAML([]byte(src)); err == nil {
			t.Errorf("%s: no error for %q", name, src)
		}
	}
	for _, line := range []string{
		`(allow mach-lookup (global-name "com.apple.SecurityServer"))`,
		`(allow file-write* (regex #"^/Users/x/\.claude\.json(\..*)?$"))`,
		`(allow file-read* (literal "/a (b)"))`,
		`(allow file-read* (literal "a \" quote )"))`,
	} {
		if err := checkSeatbelt(line); err != nil {
			t.Errorf("a valid line was refused: %s: %v", line, err)
		}
	}
}

// What a provider's section says is read after what the same file says for
// commands, and before the next file.
func TestProviderSectionDecidesOverItsOwnFile(t *testing.T) {
	work := tree(t, "a.txt")
	home := tree(t, ".cli/settings.json", ".cli/state/log", ".ssh/id")
	scope := Scope{Workdir: work, UserHome: home, UTAHome: filepath.Join(home, "uta")}
	at := func(rel string) string { return filepath.Join(home, filepath.FromSlash(rel)) }

	commands := mustRules(t, cliRules).resolve(scope, nil)
	if commands.Readable(at(".cli/settings.json")) {
		t.Error("a command can read what only the provider was given")
	}

	own, why := mustRules(t, cliRules).forProvider("cli")
	if own == nil {
		t.Fatal(why)
	}
	p := own.resolve(scope, nil)
	for _, c := range []struct {
		path        string
		read, write bool
	}{
		{at(".cli/settings.json"), true, false}, // given back for reading, not for writing
		{at(".cli/state/log"), true, true},
		{at(".ssh/id"), false, false},                    // the rules for commands still hold
		{filepath.Join(work, "a.txt"), true, true},       // and so does this one
		{filepath.Join(work, ".uta", "x"), true, false},  // and what holds always
		{at("uta/credentials.env"), false, false},        // uta's own home
		{filepath.Join(home, "elsewhere"), true, false},  // nothing was said about it
		{at(".cli/state/../settings.json"), true, false}, // by any spelling
	} {
		target := p.Resolve(c.path)
		if p.Readable(target) != c.read || p.Writable(target) != c.write {
			t.Errorf("%s: read=%v write=%v, want read=%v write=%v", c.path, p.Readable(target), p.Writable(target), c.read, c.write)
		}
	}
	if e := p.Explain(at(".cli/settings.json")); e.Read.Rule == nil || e.Read.Rule.Source != "file 1, providers.cli" {
		t.Errorf("the rule is credited to %+v, want the section", e.Read.Rule)
	}
	if p.Network != NetworkFull {
		t.Errorf("network = %s", p.Network)
	}

	// The user's own file, read later, can take it back for everything.
	later, _ := mustRules(t, cliRules, "deny_read: ['~/.cli']\n").forProvider("cli")
	if later.resolve(scope, nil).Readable(at(".cli/settings.json")) {
		t.Error("a later file cannot hide what an earlier section gave")
	}
	// ... or only for the provider.
	later, _ = mustRules(t, cliRules, "providers: {cli: {deny_read: ['~/.cli']}}\n").forProvider("cli")
	if later.resolve(scope, nil).Readable(at(".cli/settings.json")) {
		t.Error("a later section cannot hide what an earlier section gave")
	}
}

func TestProviderEnvironmentAndProfile(t *testing.T) {
	work := tree(t, "a.txt")
	home := tree(t, ".cli/settings.json")
	own, _ := mustRules(t, cliRules).forProvider("cli")
	p := own.resolve(Scope{Workdir: work, UserHome: home, Tmp: tree(t, "x")},
		[]string{"CLI_API_KEY=k", "OTHER_API_KEY=o", "PATH=/bin"})
	env := strings.Join(p.Env, "\n")
	if !strings.Contains(env, "CLI_API_KEY=k") || strings.Contains(env, "OTHER_API_KEY") || !strings.Contains(env, "CLI_TMP="+p.Tmp) {
		t.Errorf("environment = %q", p.Env)
	}
	// A command does not get the key the provider keeps.
	cmdEnv := mustRules(t, cliRules).resolve(Scope{Workdir: work, UserHome: home}, []string{"CLI_API_KEY=k"}).Env
	if strings.Contains(strings.Join(cmdEnv, "\n"), "CLI_API_KEY") {
		t.Error("a command got the key only the provider keeps")
	}

	profile := seatbeltProfile(p)
	line := `(allow mach-lookup (global-name "com.example.login"))`
	at := strings.Index(profile, line)
	firstPath := strings.Index(profile, "(subpath ")
	if at < 0 || firstPath < 0 || at > firstPath {
		t.Errorf("the line of the section must be in the profile, before the path rules:\n%s", profile)
	}
	if !strings.Contains(profile, "(allow network*)") {
		t.Error("network: full of the section is not in the profile")
	}
	if strings.Contains(seatbeltProfile(mustRules(t, cliRules).resolve(Scope{Workdir: work, UserHome: home}, nil)), "com.example.login") {
		t.Error("the line of the section is in the profile of a command")
	}
}

func TestProfileLinesExpandPlaceholders(t *testing.T) {
	work := tree(t, "a.txt")
	home := tree(t, "x")
	r := mustRules(t, `seatbelt:
  - '(allow file-write* (literal "{home}/.cli.json"))'
  - '(allow file-write* (subpath "{runtime_dir}/cli"))'
  - '(allow file-read* (literal "{not_a_placeholder}"))'
`)
	p := r.resolve(Scope{Workdir: work, UserHome: home}, nil)
	want := []string{
		`(allow file-write* (literal "` + home + `/.cli.json"))`,
		`(allow file-read* (literal "{not_a_placeholder}"))`,
	}
	if strings.Join(p.Seatbelt, "\n") != strings.Join(want, "\n") {
		t.Errorf("lines = %q, want %q (a placeholder without a value drops the line)", p.Seatbelt, want)
	}
}

// A provider's CLI is run as before where nothing confines it, and the
// record says which of the two it was.
func TestProviderCommand(t *testing.T) {
	t.Setenv(TrustRepoEnv, "1")
	work := tree(t, ".uta/sandbox.yaml")
	if err := os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte(cliRules), 0o644); err != nil {
		t.Fatal(err)
	}
	home := tree(t, ".cli/settings.json")
	t.Setenv("HOME", home)
	t.Setenv("CLI_API_KEY", "k")
	t.Setenv("OTHER_API_KEY", "o")
	ctx := context.Background()
	asBefore := func(name string, c *Command, label string) {
		t.Helper()
		env := strings.Join(c.Env, "\n")
		if strings.TrimSuffix(filepath.Base(c.Path), ".exe") != "cli" || c.Dir != work || c.Confined != "" || c.Label() != label ||
			!strings.Contains(env, "X=1") || !strings.Contains(env, "OTHER_API_KEY=o") {
			t.Errorf("%s: path=%s dir=%s confined=%q label=%q env has X=%v OTHER=%v", name, c.Path, c.Dir, c.Confined, c.Label(),
				strings.Contains(env, "X=1"), strings.Contains(env, "OTHER_API_KEY=o"))
		}
		c.Release()
	}

	var none *Sandbox
	c, err := none.Provider(ctx, "cli", work, []string{"X=1"}, "cli", "-p")
	if err != nil {
		t.Fatal(err)
	}
	asBefore("no sandbox", c, "")

	off := New(Options{Mode: ModeOff, UTAHome: tree(t, "x")})
	defer off.Close()
	if c, err = off.Provider(ctx, "cli", work, []string{"X=1"}, "cli", "-p"); err != nil {
		t.Fatal(err)
	}
	asBefore("sandbox off", c, "")

	fakeBackend(t, backend{name: backendSeatbelt, bin: seatbeltPath})
	selfTestMu.Lock()
	selfTestDone[seatbeltPath] = nil
	selfTestMu.Unlock()
	t.Cleanup(func() { selfTestMu.Lock(); delete(selfTestDone, seatbeltPath); selfTestMu.Unlock() })

	sb := New(Options{UTAHome: tree(t, "x")})
	defer sb.Close()
	// A provider the rules say nothing about runs as before, and the
	// record does not call it confined.
	if c, err = sb.Provider(ctx, "another", work, []string{"X=1"}, "cli", "-p"); err != nil {
		t.Fatal(err)
	}
	if note := c.ProviderNote("another", "Error: authentication required"); note != "" {
		t.Errorf("a CLI that was not confined got a note about the sandbox: %s", note)
	}
	asBefore("no section", c, "unconfined")

	if c, err = sb.Provider(ctx, "cli", work, []string{"X=1"}, "cli", "-p"); err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	env := strings.Join(c.Env, "\n")
	args := strings.Join(c.Args, " ")
	if c.Confined != backendSeatbelt || c.Label() != backendSeatbelt || c.Path != seatbeltPath || !strings.HasSuffix(args, "-- cli -p") {
		t.Errorf("confined=%q label=%q path=%s args end %q", c.Confined, c.Label(), c.Path, args[max(0, len(args)-20):])
	}
	if !strings.Contains(env, "CLI_API_KEY=k") || strings.Contains(env, "OTHER_API_KEY") || !strings.Contains(env, "X=1") {
		t.Errorf("the environment of a confined CLI: keeps its key=%v drops others=%v has X=%v",
			strings.Contains(env, "CLI_API_KEY=k"), !strings.Contains(env, "OTHER_API_KEY"), strings.Contains(env, "X=1"))
	}
	if !strings.Contains(args, "com.example.login") || !strings.Contains(args, "(allow network*)") {
		t.Error("the profile lacks what the section adds")
	}
	// A confined CLI that fails says that it was confined, whatever the
	// failure looks like: one that is kept from its login talks of logging
	// in.
	note := c.ProviderNote("cli", "Error: authentication required. Run 'cli login'.")
	for _, want := range []string{`The CLI of the provider "cli" ran in the sandbox (seatbelt)`, "uta sandbox exec --provider cli", "confine: false"} {
		if !strings.Contains(note, want) {
			t.Errorf("the note lacks %q: %s", want, note)
		}
	}
	if got := c.ProviderNote("cli", "open "+filepath.Join(home, ".ssh", "id")+": operation not permitted"); !strings.Contains(got, "The rules hide "+filepath.Join(home, ".ssh", "id")) {
		t.Errorf("the note does not name the file the rules hide: %s", got)
	}

	// Required: a provider that cannot be confined is refused, with the
	// reason.
	strict := New(Options{Mode: ModeRequire, UTAHome: tree(t, "x")})
	defer strict.Close()
	if _, err := strict.Provider(ctx, "another", work, nil, "cli"); err == nil || !strings.Contains(err.Error(), "required") || !strings.Contains(err.Error(), `"another"`) {
		t.Errorf("require must refuse a provider without a section, got %v", err)
	}
	if c, err := strict.Provider(ctx, "cli", work, nil, "cli"); err != nil || c.Confined == "" {
		t.Errorf("require must run a provider that is confined: %v", err)
	} else {
		c.Release()
	}
	if _, err := sb.Provider(ctx, "cli", work, nil); err == nil {
		t.Error("an empty command is not an error")
	}
}

func TestProviderStatusAndExplain(t *testing.T) {
	t.Setenv(TrustRepoEnv, "1")
	work := tree(t, ".uta/sandbox.yaml")
	if err := os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte(cliRules), 0o644); err != nil {
		t.Fatal(err)
	}
	home := tree(t, ".cli/settings.json", ".cli/state/log")
	t.Setenv("HOME", home)
	fakeBackend(t, backend{err: errors.New("nothing to confine with")})
	sb := New(Options{UTAHome: tree(t, "x")})
	defer sb.Close()

	st, err := sb.StatusFor("cli", work, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Provider != "cli" || st.NoRules || st.Network != NetworkFull || !contains(st.Writable, filepath.Join(home, ".cli", "state")) {
		t.Errorf("status = %+v", st)
	}
	st, err = sb.StatusFor("another", work, nil)
	if err != nil || !st.NoRules || !strings.Contains(st.Reason, `"another"`) || len(st.Writable) != 0 {
		t.Errorf("a provider without a section: %+v, %v", st, err)
	}
	if st, _ := sb.Status(work, nil); st.Provider != "" || st.Network != NetworkLocal || contains(st.Writable, filepath.Join(home, ".cli", "state")) {
		t.Errorf("the status of a command shows what only the provider has: %+v", st)
	}

	settings := filepath.Join(home, ".cli", "settings.json")
	forCLI, err := sb.ExplainFor("cli", work, nil, settings)
	if err != nil || !forCLI[0].Read.Allowed || forCLI[0].Write.Allowed {
		t.Errorf("for the provider: %+v, %v", forCLI, err)
	}
	forCommand, err := sb.Explain(work, nil, settings)
	if err != nil || forCommand[0].Read.Allowed {
		t.Errorf("for a command: %+v, %v", forCommand, err)
	}
	if _, err := sb.ExplainFor("another", work, nil, settings); err == nil {
		t.Error("explained rules a provider does not have")
	}
}

// The sections uta comes with, checked as rules: what each CLI may write is
// its state and not its settings, which it reads later outside the sandbox
// and which can name programs to run.
func TestBuiltInProviderSections(t *testing.T) {
	home := tree(t, ".claude/settings.json", ".claude/projects/p/s.jsonl", ".claude/plugins/x", ".claude.json",
		".gemini/antigravity-cli/settings.json", ".gemini/antigravity-cli/bin/agentapi", ".gemini/antigravity-cli/conversations/c",
		".gemini/settings.json", ".ssh/id", "Library/Keychains/login.keychain-db")
	work := tree(t, "a.txt")
	scope := Scope{Workdir: work, UserHome: home, UTAHome: filepath.Join(home, ".uta")}
	at := func(rel string) string { return filepath.Join(home, filepath.FromSlash(rel)) }

	for name, c := range map[string]struct {
		writable, readOnly []string
	}{
		"claude": {
			writable: []string{".claude/projects/p/s.jsonl", ".claude/projects/new/x", ".claude/todos/t.json", "Library/Keychains/login.keychain-db"},
			readOnly: []string{".claude/settings.json", ".claude/settings.local.json", ".claude/plugins/x", ".claude/skills/s/SKILL.md", ".claude/CLAUDE.md", ".claude.json", ".claude.json.tmp.1.x"},
		},
		"agy": {
			writable: []string{".gemini/antigravity-cli/conversations/c", ".gemini/antigravity-cli/history.jsonl", "Library/Keychains/login.keychain-db"},
			readOnly: []string{".gemini/antigravity-cli/settings.json", ".gemini/antigravity-cli/bin/agentapi", ".gemini/antigravity-cli/mcp/x", ".gemini/settings.json", ".gemini/GEMINI.md"},
		},
	} {
		r := DefaultRules()
		section := r.Providers[name]
		if section == nil {
			t.Fatalf("no built-in section for %s", name)
		}
		if len(section.Systems) == 0 {
			t.Errorf("%s: the section names no system; it must name the ones it was tried on", name)
		}
		// Checked as rules on any system: the test is about what they say.
		section.Systems = []string{runtime.GOOS}
		own, why := r.forProvider(name)
		if own == nil {
			t.Fatal(name, why)
		}
		p := own.resolve(scope, nil)
		if p.Network != NetworkFull {
			t.Errorf("%s: network = %s; the CLI has to reach its service", name, p.Network)
		}
		for _, rel := range c.writable {
			if !p.Writable(p.Resolve(at(rel))) {
				t.Errorf("%s: cannot write its own %s", name, rel)
			}
		}
		for _, rel := range c.readOnly {
			target := p.Resolve(at(rel))
			if !p.Readable(target) || p.Writable(target) {
				t.Errorf("%s: %s must be readable and not writable: read=%v write=%v", name, rel, p.Readable(target), p.Writable(target))
			}
		}
		// The rules for commands still hold for the CLI.
		for _, target := range []string{at(".ssh/id"), at(".uta/credentials.env")} {
			if p.Readable(p.Resolve(target)) {
				t.Errorf("%s: can read %s", name, target)
			}
		}
		for _, target := range []string{filepath.Join(work, ".uta", "permissions.yaml"), at("elsewhere.txt")} {
			if p.Writable(p.Resolve(target)) {
				t.Errorf("%s: can write %s", name, target)
			}
		}
		if !p.Writable(filepath.Join(work, "new.txt")) {
			t.Errorf("%s: cannot write the working directory", name)
		}
	}
	// A command is given none of it.
	commands := DefaultRules().resolve(scope, nil)
	for _, rel := range []string{".claude/settings.json", ".gemini/settings.json", "Library/Keychains/login.keychain-db"} {
		if commands.Readable(at(rel)) {
			t.Errorf("a command can read %s", rel)
		}
	}
}
