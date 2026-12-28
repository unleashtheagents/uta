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
		"empty keychain env":    "providers: {cli: {keychain_unless_env: ['']}}\n",
		"bad keychain env":      "providers: {cli: {keychain_unless_env: ['A=B']}}\n",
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

// The sections uta comes with, checked as rules on both darwin and linux:
// what each CLI may write is its state and not its settings, which it reads
// later outside the sandbox and which can name programs to run.
func TestBuiltInProviderSections(t *testing.T) {
	home := tree(t,
		".claude/settings.json", ".claude/projects/p/s.jsonl", ".claude/plugins/x", ".claude/.credentials.json", ".claude.json",
		".config/claude/config.json",
		".codex/config.toml", ".codex/AGENTS.md", ".codex/instructions.md", ".codex/skills/s/SKILL.md", ".codex/rules/r.rules",
		".codex/sessions/2026/rollout.jsonl", ".codex/auth.json", ".codex/state_5.sqlite", ".codex/log/codex.log",
		".config/codex/config.toml",
		".gemini/settings.json", ".gemini/GEMINI.md", ".gemini/extensions/e/ext.json", ".gemini/skills/s/SKILL.md",
		".gemini/tmp/proj/chats/session.json", ".gemini/oauth_creds.json", ".gemini/history/h",
		".config/gemini/settings.json",
		".gemini/antigravity-cli/settings.json", ".gemini/antigravity-cli/bin/agentapi", ".gemini/antigravity-cli/conversations/c",
		".gemini/antigravity-cli/oauth_creds.json", ".antigravity/config.json", ".config/antigravity/config.json",
		".config/gh/hosts.yml", ".config/gcloud/credentials.db", ".local/share/keyrings/login.keyring",
		".cargo/credentials.toml", ".cargo/bin/codex", ".npmrc",
		".ssh/id", "Library/Keychains/login.keychain-db")
	work := tree(t, "a.txt", ".git/hooks/pre-commit", ".git/config")
	tmpDir := tree(t, "tmp/")
	cacheDir := filepath.Join(home, ".uta", "sandbox-cache")
	scope := Scope{Workdir: work, UserHome: home, UTAHome: filepath.Join(home, ".uta"), Tmp: tmpDir, Cache: cacheDir}
	at := func(rel string) string { return filepath.Join(home, filepath.FromSlash(rel)) }

	type providerExpect struct {
		writable         []string
		darwinWritable   []string
		readOnly         []string
		hidden           []string
		keepEnv          []string
		dropEnv          []string
		wantKeychainCond bool
	}

	cases := map[string]providerExpect{
		"claude": {
			writable: []string{
				".claude/projects/p/s.jsonl", ".claude/projects/new/x", ".claude/todos/t.json",
				".claude/.credentials.json", ".cache/claude/c", ".cache/claude-cli-nodejs/c", ".local/state/claude/s",
			},
			darwinWritable: []string{"Library/Keychains/login.keychain-db"},
			readOnly: []string{
				".claude/settings.json", ".claude/settings.local.json", ".claude/plugins/x",
				".claude/skills/s/SKILL.md", ".claude/CLAUDE.md", ".claude.json", ".claude.json.tmp.1.x",
				".config/claude/config.json",
			},
			hidden: []string{
				".ssh/id", ".uta/credentials.env", ".config/gh/hosts.yml", ".config/gcloud/credentials.db",
				".local/share/keyrings/login.keyring", ".npmrc", ".cargo/credentials.toml",
				".codex/auth.json", ".config/codex/config.toml", ".gemini/settings.json",
				".config/gemini/settings.json", ".antigravity/config.json",
			},
			keepEnv:          []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"},
			dropEnv:          []string{"OPENAI_API_KEY", "GEMINI_API_KEY", "AWS_SECRET_ACCESS_KEY"},
			wantKeychainCond: true,
		},
		"agy": {
			writable: []string{
				".gemini/antigravity-cli/conversations/c", ".gemini/antigravity-cli/history.jsonl",
				".gemini/antigravity-cli/oauth_creds.json", ".cache/antigravity/c", ".local/state/antigravity/s",
			},
			darwinWritable: []string{"Library/Keychains/login.keychain-db"},
			readOnly: []string{
				".gemini/antigravity-cli/settings.json", ".gemini/antigravity-cli/bin/agentapi",
				".gemini/antigravity-cli/mcp/x", ".gemini/settings.json", ".gemini/GEMINI.md",
				".antigravity/config.json", ".config/antigravity/config.json",
			},
			hidden: []string{
				".ssh/id", ".uta/credentials.env", ".config/gh/hosts.yml", ".local/share/keyrings/login.keyring",
				".claude/settings.json", ".codex/auth.json", ".config/codex/config.toml", ".config/gemini/settings.json",
			},
			dropEnv: []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "AWS_SECRET_ACCESS_KEY"},
		},
		"codex": {
			writable: []string{
				".codex/sessions/2026/rollout.jsonl", ".codex/sessions/new/s.jsonl",
				".codex/log/codex.log", ".codex/auth.json", ".codex/state_5.sqlite",
				".codex/history.jsonl", ".cache/codex/c", ".local/state/codex/s",
			},
			darwinWritable: []string{"Library/Keychains/login.keychain-db"},
			readOnly: []string{
				".codex/config.toml", ".codex/AGENTS.md", ".codex/instructions.md",
				".codex/skills/s/SKILL.md", ".codex/rules/r.rules", ".config/codex/config.toml",
				".cargo/bin/codex",
			},
			hidden: []string{
				".ssh/id", ".uta/credentials.env", ".config/gh/hosts.yml", ".config/gcloud/credentials.db",
				".local/share/keyrings/login.keyring", ".npmrc", ".cargo/credentials.toml",
				".claude/settings.json", ".config/claude/config.json",
				".gemini/settings.json", ".config/gemini/settings.json", ".antigravity/config.json",
			},
			keepEnv:          []string{"OPENAI_API_KEY", "CODEX_API_KEY"},
			dropEnv:          []string{"ANTHROPIC_API_KEY", "GEMINI_API_KEY", "AWS_SECRET_ACCESS_KEY"},
			wantKeychainCond: true,
		},
		"gemini": {
			writable: []string{
				".gemini/tmp/proj/chats/session.json", ".gemini/tmp/new/x",
				".gemini/history/h", ".gemini/logs/l", ".gemini/oauth_creds.json",
				".gemini/google_accounts.json", ".cache/gemini/c", ".local/state/gemini/s",
			},
			darwinWritable: []string{"Library/Keychains/login.keychain-db"},
			readOnly: []string{
				".gemini/settings.json", ".gemini/GEMINI.md", ".gemini/extensions/e/ext.json",
				".gemini/skills/s/SKILL.md", ".config/gemini/settings.json",
			},
			hidden: []string{
				".ssh/id", ".uta/credentials.env", ".config/gh/hosts.yml", ".config/gcloud/credentials.db",
				".local/share/keyrings/login.keyring", ".npmrc", ".cargo/credentials.toml",
				".claude/settings.json", ".config/claude/config.json",
				".codex/auth.json", ".config/codex/config.toml",
				".antigravity/config.json", ".gemini/antigravity-cli/settings.json",
			},
			keepEnv:          []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"},
			dropEnv:          []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "AWS_SECRET_ACCESS_KEY"},
			wantKeychainCond: true,
		},
	}

	for name, c := range cases {
		r := DefaultRules()
		section := r.Providers[name]
		if section == nil {
			t.Fatalf("no built-in section for %s", name)
		}
		if !contains(section.Systems, "darwin") || !contains(section.Systems, "linux") {
			t.Errorf("%s: systems = %v, want both darwin and linux", name, section.Systems)
		}
		if own, why := r.forProviderOn(name, "windows"); own != nil || !strings.Contains(why, "windows") {
			t.Errorf("%s on windows: got (%v, %q), want nil with reason", name, own, why)
		}

		for _, goos := range []string{"darwin", "linux"} {
			t.Run(name+"/"+goos, func(t *testing.T) {
				own, why := r.forProviderOn(name, goos)
				if own == nil {
					t.Fatalf("forProviderOn(%s, %s) failed: %s", name, goos, why)
				}
				// Interactive OAuth session (no API-key env vars set).
				p := own.resolve(scope, nil)
				if p.Network != NetworkFull {
					t.Errorf("%s/%s: network = %s; the CLI has to reach its service", name, goos, p.Network)
				}
				for _, rel := range c.writable {
					if !p.Writable(p.Resolve(at(rel))) {
						t.Errorf("%s/%s: cannot write its own %s", name, goos, rel)
					}
				}
				for _, rel := range c.darwinWritable {
					target := p.Resolve(at(rel))
					if goos == "darwin" {
						if !p.Writable(target) {
							t.Errorf("%s/%s: interactive OAuth session cannot write %s", name, goos, rel)
						}
					} else if c.wantKeychainCond && (p.Readable(target) || p.Writable(target)) {
						t.Errorf("%s/%s: macOS Keychain path %s must stay hidden on linux", name, goos, rel)
					}
				}
				for _, rel := range c.readOnly {
					target := p.Resolve(at(rel))
					if !p.Readable(target) || p.Writable(target) {
						t.Errorf("%s/%s: %s must be readable and not writable: read=%v write=%v", name, goos, rel, p.Readable(target), p.Writable(target))
					}
				}
				for _, rel := range c.hidden {
					if p.Readable(p.Resolve(at(rel))) {
						t.Errorf("%s/%s: can read hidden %s", name, goos, rel)
					}
				}
				for _, target := range []string{
					filepath.Join(work, ".uta", "permissions.yaml"),
					filepath.Join(work, ".git", "hooks", "pre-commit"),
					filepath.Join(work, ".git", "config"),
					at("elsewhere.txt"),
				} {
					if p.Writable(p.Resolve(target)) {
						t.Errorf("%s/%s: can write %s", name, goos, target)
					}
				}
				if !p.Writable(filepath.Join(work, "new.txt")) {
					t.Errorf("%s/%s: cannot write the working directory", name, goos)
				}
				if !p.Writable(filepath.Join(tmpDir, "scratch")) || !p.Writable(filepath.Join(cacheDir, "xdg", "x")) {
					t.Errorf("%s/%s: cannot write private tmp or cache", name, goos)
				}

				// Verify provider keeps its own API keys and drops other providers' secrets.
				var sampleEnv []string
				for _, k := range c.keepEnv {
					sampleEnv = append(sampleEnv, k+"=secret-"+k)
				}
				for _, k := range c.dropEnv {
					sampleEnv = append(sampleEnv, k+"=secret-"+k)
				}
				pWithEnv := own.resolve(scope, sampleEnv)
				envMap := map[string]string{}
				for _, kv := range pWithEnv.Env {
					k, v, _ := strings.Cut(kv, "=")
					envMap[k] = v
				}
				for _, k := range c.keepEnv {
					if envMap[k] != "secret-"+k {
						t.Errorf("%s/%s: dropped its own key %s", name, goos, k)
					}
				}
				for _, k := range c.dropEnv {
					if _, leaked := envMap[k]; leaked {
						t.Errorf("%s/%s: leaked unrelated secret %s", name, goos, k)
					}
				}
				if envMap["TMPDIR"] != tmpDir {
					t.Errorf("%s/%s: TMPDIR = %q, want %q", name, goos, envMap["TMPDIR"], tmpDir)
				}
				if envMap["XDG_CACHE_HOME"] != filepath.Join(cacheDir, "xdg") {
					t.Errorf("%s/%s: XDG_CACHE_HOME = %q", name, goos, envMap["XDG_CACHE_HOME"])
				}
			})
		}
	}

	// An ordinary command is given none of the providers' credential dirs.
	commands := DefaultRules().resolve(scope, nil)
	for _, rel := range []string{
		".claude/settings.json", ".config/claude/config.json",
		".codex/auth.json", ".config/codex/config.toml",
		".gemini/settings.json", ".config/gemini/settings.json",
		".antigravity/config.json", ".config/antigravity/config.json",
		"Library/Keychains/login.keychain-db",
	} {
		if commands.Readable(at(rel)) {
			t.Errorf("a command can read %s", rel)
		}
	}
}

// Keychain access on macOS is omitted whenever an explicit provider API-key
// or token env var is set (CI / API-key sessions), and preserved when absent
// (interactive OAuth login sessions).
func TestProviderKeychainTightening(t *testing.T) {
	home := tree(t, "Library/Keychains/login.keychain-db")
	work := tree(t, "a.txt")
	scope := Scope{Workdir: work, UserHome: home, UTAHome: filepath.Join(home, ".uta"), Tmp: tree(t, "t/")}
	keychainDir := filepath.Join(home, "Library", "Keychains")
	keychainDB := filepath.Join(keychainDir, "login.keychain-db")

	for _, tc := range []struct {
		provider   string
		envVars    []string
		unrelated  string
	}{
		{"claude", []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}, "OPENAI_API_KEY"},
		{"codex", []string{"OPENAI_API_KEY", "CODEX_API_KEY"}, "ANTHROPIC_API_KEY"},
		{"gemini", []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}, "OPENAI_API_KEY"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			own, why := DefaultRules().forProviderOn(tc.provider, "darwin")
			if own == nil {
				t.Fatalf("forProviderOn(%s, darwin): %s", tc.provider, why)
			}

			// 1. No API-key env var -> Keychain RW preserved for interactive OAuth.
			oauthPol := own.resolve(scope, []string{"PATH=/usr/bin"})
			if !oauthPol.Readable(keychainDB) || !oauthPol.Writable(keychainDB) {
				t.Errorf("interactive OAuth: expected Keychain RW, got read=%v write=%v",
					oauthPol.Readable(keychainDB), oauthPol.Writable(keychainDB))
			}
			oauthProf := seatbeltProfile(oauthPol)
			wantAllowR := "(allow file-read* (subpath " + seatbeltQuote(keychainDir) + "))"
			wantAllowW := "(allow file-write* (subpath " + seatbeltQuote(keychainDir) + "))"
			if !strings.Contains(oauthProf, wantAllowR) || !strings.Contains(oauthProf, wantAllowW) {
				t.Errorf("interactive OAuth seatbelt profile missing Keychain RW:\n%s", oauthProf)
			}
			if exp := oauthPol.Explain(keychainDB); !exp.Write.Allowed || exp.Write.Rule == nil || exp.Write.Rule.Source != "built-in rules, providers."+tc.provider {
				t.Errorf("interactive OAuth explain = %+v", exp.Write)
			}

			// 2. Empty / whitespace env var or unrelated key does NOT drop Keychain.
			for _, base := range [][]string{
				{tc.envVars[0] + "="},
				{tc.envVars[0] + "=   "},
				{tc.envVars[0] + "=sk-first", tc.envVars[0] + "="},
				{tc.unrelated + "=sk-other"},
			} {
				pol := own.resolve(scope, base)
				if !pol.Readable(keychainDB) || !pol.Writable(keychainDB) {
					t.Errorf("base %v should preserve Keychain RW, got read=%v write=%v",
						base, pol.Readable(keychainDB), pol.Writable(keychainDB))
				}
			}

			// 3. Each explicit API-key / token env var omits Keychain RW completely.
			for _, envVar := range tc.envVars {
				apiPol := own.resolve(scope, []string{envVar + "=sk-test-token"})
				if apiPol.Readable(keychainDB) || apiPol.Writable(keychainDB) {
					t.Errorf("%s set: Keychain must be denied, got read=%v write=%v",
						envVar, apiPol.Readable(keychainDB), apiPol.Writable(keychainDB))
				}
				apiProf := seatbeltProfile(apiPol)
				wantDenyR := "(deny file-read* (subpath " + seatbeltQuote(keychainDir) + "))"
				wantDenyW := "(deny file-write* (subpath " + seatbeltQuote(keychainDir) + "))"
				if !strings.Contains(apiProf, wantDenyR) || !strings.Contains(apiProf, wantDenyW) {
					t.Errorf("%s set: seatbelt profile must deny Keychain:\n%s", envVar, apiProf)
				}
				if strings.Contains(apiProf, wantAllowW) {
					t.Errorf("%s set: seatbelt profile still allows Keychain write:\n%s", envVar, apiProf)
				}
				exp := apiPol.Explain(keychainDB)
				if exp.Read.Allowed || exp.Write.Allowed || exp.Read.Rule == nil || exp.Read.Rule.Source != "built-in rules" {
					t.Errorf("%s set: explain = %+v, want denied by built-in rules", envVar, exp)
				}
			}
		})
	}

	// Trusted user overrides work in both directions:
	// - deny_read closes Keychain even without API key
	// - explicit read/write opens Keychain even with API key
	// - keychain_unless_env: [] disables conditional Keychain
	denyRules, _ := mustRules(t, "providers: {claude: {deny_read: ['~/Library/Keychains']}}\n").forProviderOn("claude", "darwin")
	if denyPol := denyRules.resolve(scope, nil); denyPol.Readable(keychainDB) || denyPol.Writable(keychainDB) {
		t.Error("trusted user deny_read ~/Library/Keychains did not close conditional Keychain")
	}
	allowRules, _ := mustRules(t, "providers: {claude: {read: ['~/Library/Keychains'], write: ['~/Library/Keychains']}}\n").forProviderOn("claude", "darwin")
	if allowPol := allowRules.resolve(scope, []string{"ANTHROPIC_API_KEY=sk-test"}); !allowPol.Readable(keychainDB) || !allowPol.Writable(keychainDB) {
		t.Error("trusted user explicit read/write ~/Library/Keychains did not override API-key omission")
	}
	clearRules, _ := mustRules(t, "providers: {claude: {keychain_unless_env: []}}\n").forProviderOn("claude", "darwin")
	if clearPol := clearRules.resolve(scope, nil); clearPol.Readable(keychainDB) || clearPol.Writable(keychainDB) {
		t.Error("trusted user keychain_unless_env: [] did not disable conditional Keychain")
	}
}

func TestSandboxProviderKeychainEnvIntegration(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("end-to-end macOS Keychain integration via Sandbox.Provider/StatusFor/ExplainFor runs on darwin")
	}
	home := tree(t, "Library/Keychains/login.keychain-db")
	work := tree(t, "a.txt")
	t.Setenv("HOME", home)
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
		"OPENAI_API_KEY", "CODEX_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
	} {
		t.Setenv(k, "")
	}

	fakeBackend(t, backend{name: backendSeatbelt, bin: seatbeltPath})
	selfTestMu.Lock()
	selfTestDone[seatbeltPath] = nil
	selfTestMu.Unlock()
	t.Cleanup(func() { selfTestMu.Lock(); delete(selfTestDone, seatbeltPath); selfTestMu.Unlock() })

	sb := New(Options{UTAHome: tree(t, "x")})
	defer sb.Close()
	keychainDir := filepath.Join(home, "Library", "Keychains")
	keychainDB := filepath.Join(keychainDir, "login.keychain-db")

	for _, tc := range []struct {
		provider string
		apiKey   string
	}{
		{"claude", "ANTHROPIC_API_KEY"},
		{"codex", "OPENAI_API_KEY"},
		{"gemini", "GEMINI_API_KEY"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			// Without API key: StatusFor / ExplainFor / Provider allow Keychain RW.
			stOAuth, err := sb.StatusFor(tc.provider, work, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !contains(stOAuth.Writable, keychainDir) {
				t.Errorf("without %s: StatusFor.Writable missing Keychains: %v", tc.apiKey, stOAuth.Writable)
			}
			expOAuth, err := sb.ExplainFor(tc.provider, work, nil, keychainDB)
			if err != nil || !expOAuth[0].Write.Allowed {
				t.Errorf("without %s: ExplainFor = %+v, %v", tc.apiKey, expOAuth, err)
			}
			cmdOAuth, err := sb.Provider(context.Background(), tc.provider, work, nil, tc.provider)
			if err != nil {
				t.Fatal(err)
			}
			defer cmdOAuth.Release()
			if !strings.Contains(strings.Join(cmdOAuth.Args, " "), "(allow file-write* (subpath "+seatbeltQuote(keychainDir)+"))") {
				t.Errorf("without %s: Provider seatbelt args missing Keychain write allow", tc.apiKey)
			}

			// With API key: StatusFor / ExplainFor / Provider hide Keychain.
			env := []string{tc.apiKey + "=sk-ci-key"}
			stAPI, err := sb.StatusFor(tc.provider, work, env)
			if err != nil {
				t.Fatal(err)
			}
			if contains(stAPI.Writable, keychainDir) || !contains(stAPI.Hidden, keychainDir) {
				t.Errorf("with %s: expected Keychains hidden (not writable), writable=%v hidden=%v", tc.apiKey, stAPI.Writable, stAPI.Hidden)
			}
			expAPI, err := sb.ExplainFor(tc.provider, work, env, keychainDB)
			if err != nil || expAPI[0].Read.Allowed || expAPI[0].Write.Allowed {
				t.Errorf("with %s: ExplainFor = %+v, %v", tc.apiKey, expAPI, err)
			}
			cmdAPI, err := sb.Provider(context.Background(), tc.provider, work, env, tc.provider)
			if err != nil {
				t.Fatal(err)
			}
			defer cmdAPI.Release()
			joinedArgs := strings.Join(cmdAPI.Args, " ")
			if strings.Contains(joinedArgs, "(allow file-write* (subpath "+seatbeltQuote(keychainDir)+"))") {
				t.Errorf("with %s: Provider seatbelt args still allow Keychain write", tc.apiKey)
			}
			if !strings.Contains(joinedArgs, "(deny file-read* (subpath "+seatbeltQuote(keychainDir)+"))") {
				t.Errorf("with %s: Provider seatbelt args missing Keychain read deny", tc.apiKey)
			}
		})
	}
}
