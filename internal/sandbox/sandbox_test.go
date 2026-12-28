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

// tree makes files (and directories, for names that end in /) under a new
// temporary directory and returns its real path.
func tree(t *testing.T, names ...string) string {
	t.Helper()
	root := canon(t.TempDir())
	for _, name := range names {
		full := filepath.Join(root, filepath.FromSlash(name))
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(full, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func mustRules(t *testing.T, files ...string) *Rules {
	t.Helper()
	var data [][]byte
	for _, f := range files {
		data = append(data, []byte(f))
	}
	r, err := FromYAML(data...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestBuiltInRules(t *testing.T) {
	r := DefaultRules()
	if r.Mode != ModeAuto || r.Network != NetworkLocal || !r.Checks {
		t.Fatalf("defaults: mode=%s network=%s checks=%v", r.Mode, r.Network, r.Checks)
	}
	if len(r.Write) != 1 || r.Write[0] != "{workdir}" {
		t.Fatalf("write = %v; the working directory must be the only writable path a rules file names", r.Write)
	}
	for _, want := range []string{"~/.ssh", "~/.aws", "~/.config/gh"} {
		if !contains(r.DenyRead, want) {
			t.Errorf("deny_read lacks %s", want)
		}
	}
	if r.EnvSet["GOCACHE"] != "{cache}/go-build" {
		t.Errorf("GOCACHE = %q", r.EnvSet["GOCACHE"])
	}
}

func contains(list []string, s string) bool {
	for _, have := range list {
		if have == s {
			return true
		}
	}
	return false
}

func TestRulesFilesLayer(t *testing.T) {
	r := mustRules(t,
		"network: full\ndeny_read: [secrets]\nenv: {keep: [MY_TOKEN], set: {CI: 'true'}}\n",
		"mode: require\nchecks: false\nwrite: ['../shared']\n")
	if r.Mode != ModeRequire || r.Network != NetworkFull || r.Checks {
		t.Fatalf("mode=%s network=%s checks=%v", r.Mode, r.Network, r.Checks)
	}
	if !contains(r.DenyRead, "secrets") || !contains(r.DenyRead, "~/.ssh") {
		t.Errorf("a file must add to the built-in deny_read, got %v", r.DenyRead)
	}
	if !contains(r.Write, "../shared") || !contains(r.Write, "{workdir}") {
		t.Errorf("write = %v", r.Write)
	}
	if r.EnvSet["CI"] != "true" || r.EnvSet["GOCACHE"] == "" || !contains(r.EnvKeep, "MY_TOKEN") {
		t.Errorf("env: set=%v keep=%v", r.EnvSet, r.EnvKeep)
	}
	if len(r.Sources) != 3 {
		t.Errorf("sources = %v", r.Sources)
	}
}

func TestExtendsNoneStartsFromNothing(t *testing.T) {
	r := mustRules(t, "extends: none\nwrite: [out]\n")
	if len(r.DenyRead) != 0 || len(r.EnvDrop) != 0 || len(r.EnvSet) != 0 {
		t.Fatalf("built-in rules survived extends: none: %+v", r)
	}
	if len(r.Write) != 1 || r.Write[0] != "out" {
		t.Fatalf("write = %v", r.Write)
	}
	// What protects uta itself is not in any rules file and stays.
	work := tree(t, ".uta/permissions.yaml")
	p := r.resolve(Scope{Workdir: work, UTAHome: tree(t, "credentials.env")}, nil)
	if p.Writable(filepath.Join(work, "x")) {
		t.Error("the working directory is writable although no rule says so")
	}
	if !p.Writable(filepath.Join(work, "out", "x")) {
		t.Error("write: [out] has no effect")
	}
	if p.Writable(filepath.Join(work, ".uta", "permissions.yaml")) {
		t.Error(".uta is writable")
	}
}

func TestRulesFileErrors(t *testing.T) {
	for name, src := range map[string]string{
		"unknown field": "writes: [x]\n",
		"bad mode":      "mode: sometimes\n",
		"bad network":   "network: intranet\n",
		"bad version":   "version: 2\n",
		"bad extends":   "extends: other\n",
		"empty entry":   "write: ['']\n",
		"bad pattern":   "deny_read: ['[']\n",
		"bad env name":  "env: {set: {'A=B': x}}\n",
	} {
		if _, err := FromYAML([]byte(src)); err == nil {
			t.Errorf("%s: no error for %q", name, src)
		}
	}
}

func TestLoadReadsUserThenProject(t *testing.T) {
	home := tree(t, "sandbox.yaml")
	work := tree(t, ".uta/sandbox.yaml")
	os.WriteFile(filepath.Join(home, "sandbox.yaml"), []byte("network: full\ndeny_read: [from-user]\n"), 0o644)
	os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("network: none\ndeny_read: [from-project]\n"), 0o644)
	r, err := Load(work, home)
	if err != nil {
		t.Fatal(err)
	}
	if r.Network != NetworkNone {
		t.Errorf("network = %s; the project's file is read last", r.Network)
	}
	if !contains(r.DenyRead, "from-user") || !contains(r.DenyRead, "from-project") {
		t.Errorf("deny_read = %v", r.DenyRead)
	}
	os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("nope: 1\n"), 0o644)
	if _, err := Load(work, home); err == nil || !strings.Contains(err.Error(), "sandbox.yaml") {
		t.Errorf("a broken rules file must be an error that names it, got %v", err)
	}
}

func TestDeepestRuleDecides(t *testing.T) {
	work := tree(t, "src/a.go", ".uta/permissions.yaml", "secrets/key", "secrets/public/readme", "vendor/lib/x", "vendor/lib/patches/p", "both/f")
	home := tree(t, ".ssh/id", "credentials.env", "sandbox-cache/")
	elsewhere := tree(t, "x")
	r := mustRules(t, "deny_read: [secrets, both]\nread: [secrets/public, both]\ndeny_write: [vendor, src/a.go]\nwrite: [vendor/lib/patches, src/a.go]\n")
	p := r.resolve(Scope{Workdir: work, UserHome: home, UTAHome: home, Cache: filepath.Join(home, "sandbox-cache")}, nil)

	for _, c := range []struct {
		path            string
		read, writeable bool
	}{
		{"src/b.go", true, true},
		{"src/a.go", true, false}, // named by a deny and an allow: the deny decides
		{"both/f", false, false},  // the same for reading
		{".uta/permissions.yaml", true, false},
		{".uta/new-file", true, false},
		{"secrets/key", false, false},
		{"secrets/public/readme", true, false}, // readable again, but below a hidden path: not writable
		{"vendor/lib/x", true, false},
		{"vendor/lib/patches/p", true, true},
		{filepath.Join(home, ".ssh", "id"), false, false},
		{filepath.Join(home, "credentials.env"), false, false}, // uta's home is hidden
		{filepath.Join(home, "sandbox-cache", "go-build", "x"), true, true},
		{filepath.Join(elsewhere, "hosts"), true, false}, // no rule names it
	} {
		target := p.Resolve(c.path)
		if got := p.Readable(target); got != c.read {
			t.Errorf("Readable(%s) = %v, want %v", c.path, got, c.read)
		}
		if got := p.Writable(target); got != c.writeable {
			t.Errorf("Writable(%s) = %v, want %v", c.path, got, c.writeable)
		}
	}
}

func TestSiblingWithTheSamePrefixIsNotCovered(t *testing.T) {
	work := tree(t, "secrets/key", "secrets-example/key")
	p := mustRules(t, "deny_read: [secrets]\n").resolve(Scope{Workdir: work}, nil)
	if !p.Readable(filepath.Join(work, "secrets-example", "key")) {
		t.Error("deny_read: secrets hides secrets-example")
	}
}

func TestSymbolicLinksAreResolved(t *testing.T) {
	work := tree(t, "a.txt")
	outside := tree(t, "private/key", "conf/permissions.yaml")
	link := filepath.Join(work, "peek")
	if err := os.Symlink(filepath.Join(outside, "private"), link); err != nil {
		t.Skip("no symbolic links here:", err)
	}
	// .uta itself is a link to somewhere else.
	if err := os.Symlink(filepath.Join(outside, "conf"), filepath.Join(work, ".uta")); err != nil {
		t.Fatal(err)
	}
	p := mustRules(t, "deny_read: ['"+filepath.ToSlash(filepath.Join(outside, "private"))+"']\n").resolve(Scope{Workdir: work}, nil)

	if p.Readable(p.Resolve("peek/key")) {
		t.Error("a link in the working directory makes a hidden file readable")
	}
	if p.Writable(p.Resolve(".uta/permissions.yaml")) {
		t.Error("what .uta links to is writable")
	}
	// The link itself must be protected too, or it could be replaced by a
	// real directory.
	if p.Writable(filepath.Join(work, ".uta")) {
		t.Error("the .uta link itself is writable")
	}
}

func TestPatternsAreExpandedAgainstTheFiles(t *testing.T) {
	work := tree(t, ".env", ".env.local", "env.example", "sub/.env")
	p := mustRules(t, "deny_read: ['.env*']\n").resolve(Scope{Workdir: work}, nil)
	for name, hidden := range map[string]bool{".env": true, ".env.local": true, "env.example": false, "sub/.env": false} {
		if got := !p.Readable(p.Resolve(name)); got != hidden {
			t.Errorf("%s hidden = %v, want %v", name, got, hidden)
		}
	}
}

func TestPlaceholderWithoutValueDropsTheEntry(t *testing.T) {
	work := tree(t, "a")
	p := mustRules(t, "deny_read: ['{runtime_dir}', '{no_such}/x']\n").resolve(Scope{Workdir: work}, nil)
	for _, r := range p.rules {
		if r.path == "/" || strings.Contains(r.path, "{runtime_dir}") {
			t.Errorf("an entry without a value became the rule %q", r.path)
		}
	}
	// Braces that are not a placeholder are part of the path.
	if !contains(p.paths(), filepath.Join(work, "{no_such}", "x")) {
		t.Errorf("paths = %v", p.paths())
	}
}

func TestGitDirectories(t *testing.T) {
	repo := tree(t, ".git/config", ".git/hooks/", "pkg/a.go")
	if dir, common := gitDirs(filepath.Join(repo, "pkg")); dir != filepath.Join(repo, ".git") || common != dir {
		t.Errorf("subdirectory: %q %q", dir, common)
	}
	// A worktree: .git is a file that points into the main repository.
	admin := filepath.Join(repo, ".git", "worktrees", "w1")
	os.MkdirAll(admin, 0o755)
	os.WriteFile(filepath.Join(admin, "commondir"), []byte("../..\n"), 0o644)
	wt := tree(t, "pkg/a.go")
	os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+admin+"\n"), 0o644)
	dir, common := gitDirs(wt)
	if dir != admin || common != filepath.Join(repo, ".git") {
		t.Errorf("worktree: %q %q", dir, common)
	}
	if dir, common := gitDirs(tree(t, "plain/x")); dir != "" || common != "" {
		// A temporary directory is not inside a repository on any machine
		// these tests run on.
		t.Errorf("outside a repository: %q %q", dir, common)
	}

	p := DefaultRules().resolve(Scope{Workdir: repo}, nil)
	if p.Writable(filepath.Join(repo, ".git", "hooks", "pre-commit")) || p.Writable(filepath.Join(repo, ".git", "config")) {
		t.Error("git hooks or config are writable")
	}
	if !p.Writable(filepath.Join(repo, ".git", "index")) {
		t.Error("the rest of .git must stay writable: a worker may commit")
	}
}

func TestEnvironment(t *testing.T) {
	r := mustRules(t, "env: {keep: [TEST_TOKEN], drop: ['INTERNAL_*'], set: {CI: 'true', WHERE: '{cache}/x', SKIPPED: '{runtime_dir}/y'}}\n")
	base := []string{
		"PATH=/bin", "HOME=/h", "NEBIUS_API_KEY=k", "github_token=t", "AWS_SECRET_ACCESS_KEY=s",
		"TEST_TOKEN=keep-me", "INTERNAL_URL=u", "PGPASSWORD=p", "SSH_AUTH_SOCK=/s", "TMPDIR=/old", "GOCACHE=/mine",
		"KEYBOARD=us", "malformed",
	}
	p := r.resolve(Scope{Workdir: tree(t, "a"), Tmp: "/t/private", Cache: "/c"}, base)
	env := map[string]string{}
	for _, kv := range p.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	for _, gone := range []string{"NEBIUS_API_KEY", "github_token", "AWS_SECRET_ACCESS_KEY", "INTERNAL_URL", "PGPASSWORD", "SSH_AUTH_SOCK", "SKIPPED"} {
		if _, ok := env[gone]; ok {
			t.Errorf("%s was passed on", gone)
		}
	}
	for k, want := range map[string]string{
		"PATH": "/bin", "HOME": "/h", "TEST_TOKEN": "keep-me", "KEYBOARD": "us",
		// The two directories are written the way this system writes paths.
		"CI": "true", "WHERE": canon("/c") + "/x", "TMPDIR": canon("/t/private"), "GOCACHE": canon("/c") + "/go-build",
	} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
}

func TestSeatbeltProfile(t *testing.T) {
	work := tree(t, ".git/hooks/pre-commit", ".git/config", "a/b/secret/key")
	home := tree(t, ".ssh/id")
	r := mustRules(t, "deny_read: [a/b/secret]\n")
	p := r.resolve(Scope{Workdir: work, UserHome: home, Tmp: tree(t, "t/")}, nil)
	prof := seatbeltProfile(p)

	mustOrder := func(first, second string) {
		t.Helper()
		i, j := strings.Index(prof, first), strings.Index(prof, second)
		if i < 0 || j < 0 || i > j {
			t.Errorf("want %q before %q in the profile (positions %d, %d)", first, second, i, j)
		}
	}
	q := seatbeltQuote
	if !strings.HasPrefix(prof, "(version 1)\n(deny default)\n") {
		t.Error("the profile must start from nothing")
	}
	mustOrder("(allow file-read*)\n", "(deny file-read* (subpath "+q(filepath.Join(home, ".ssh"))+"))")
	// Parents first: the last matching rule decides.
	mustOrder("(allow file-write* (subpath "+q(work)+"))", "(deny file-write* (subpath "+q(filepath.Join(work, ".git", "hooks"))+"))")
	mustOrder("(allow file-write* (subpath "+q(work)+"))", "(deny file-write* (subpath "+q(filepath.Join(work, ".uta"))+"))")
	mustOrder("(allow file-write* (subpath "+q(work)+"))", "(deny file-read* (subpath "+q(filepath.Join(work, "a", "b", "secret"))+"))")
	// A directory above a protected path must not be renamed.
	for _, dir := range []string{work, filepath.Join(work, ".git"), filepath.Join(work, "a"), filepath.Join(work, "a", "b")} {
		if !strings.Contains(prof, "(deny file-write-unlink (literal "+q(dir)+"))") {
			t.Errorf("no rename guard for %s", dir)
		}
	}
	if strings.Contains(prof, "(deny file-write-unlink (literal "+q(filepath.Join(work, "a", "b", "secret"))+"))") {
		t.Error("a protected path needs no rename guard of its own")
	}
	if !strings.Contains(prof, `(remote ip "localhost:*")`) || strings.Contains(prof, "(allow network*)") {
		t.Error("network: local must allow the loopback interface only")
	}

	p.Network = NetworkNone
	if strings.Contains(seatbeltProfile(p), "network") {
		t.Error("network: none must not mention the network")
	}
	p.Network = NetworkFull
	full := seatbeltProfile(p)
	if !strings.Contains(full, "(allow network*)") || !strings.Contains(full, `(deny network* (regex #"^/"))`) {
		t.Error("network: full must open the network and keep file system sockets closed")
	}
	if got := seatbeltQuote(`/a "b"\c`); got != `"/a \"b\"\\c"` {
		t.Errorf("quote = %s", got)
	}
}

func TestBwrapArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bubblewrap builds its view out of paths with forward slashes; there is none for Windows")
	}
	root := tree(t, "work/.uta/", "work/.git/hooks/", "home/.uta/sandbox-cache/", "home/.ssh/keys/", "home/.ssh/known_hosts", "home/.netrc")
	at := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
	p := &Policy{Workdir: at("work"), Network: NetworkLocal}
	p.addRule(kindWrite, at("work"))
	p.addRule(kindWrite, at("home/.uta/sandbox-cache"))
	p.addRule(kindDenyWrite, at("work/.uta"))
	p.addRule(kindDenyWrite, at("work/.git/hooks"))
	p.addRule(kindDenyWrite, at("work/later")) // does not exist yet
	p.addRule(kindDenyRead, at("home/.uta"))
	p.addRule(kindDenyRead, at("home/.ssh"))
	p.addRule(kindDenyRead, at("home/.ssh/keys")) // below a hidden path
	p.addRule(kindDenyRead, at("home/.netrc"))
	p.addRule(kindDenyRead, at("home/.missing"))
	p.addRule(kindRead, at("home/.ssh/known_hosts"))
	args, skipped := bwrapArgs(p, lookupPath)
	joined := " " + strings.Join(args, " ") + " "

	for _, want := range []string{
		" --ro-bind / / ", " --die-with-parent ", " --new-session ", " --unshare-pid ", " --unshare-net ",
		" --bind " + at("work") + " " + at("work") + " ",
		" --ro-bind " + at("work/.uta") + " " + at("work/.uta") + " ",
		" --ro-bind " + at("work/.git/hooks") + " " + at("work/.git/hooks") + " ",
		" --tmpfs " + at("home/.uta") + " ",
		" --bind " + at("home/.uta/sandbox-cache") + " " + at("home/.uta/sandbox-cache") + " ",
		" --tmpfs " + at("home/.ssh") + " ",
		" --ro-bind /dev/null " + at("home/.netrc") + " ",
		" --ro-bind " + at("home/.ssh/known_hosts") + " " + at("home/.ssh/known_hosts") + " ",
		" --chdir " + at("work") + " ",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing%sin: %s", want, joined)
		}
	}
	for _, bad := range []string{at("home/.missing"), at("home/.ssh/keys"), at("work/later")} {
		if strings.Contains(joined, " "+bad+" ") {
			t.Errorf("%s must not be mounted", bad)
		}
	}
	order := func(first, second string) {
		t.Helper()
		if i, j := strings.Index(joined, first), strings.Index(joined, second); i < 0 || j < 0 || i > j {
			t.Errorf("want %q before %q", first, second)
		}
	}
	order(" --ro-bind / / ", " --bind "+at("work")+" ")
	order(" --bind "+at("work")+" ", " --ro-bind "+at("work/.uta")+" ")
	order(" --tmpfs "+at("home/.uta")+" ", " --bind "+at("home/.uta/sandbox-cache")+" ")
	order(" --tmpfs "+at("home/.ssh")+" ", " --ro-bind "+at("home/.ssh/known_hosts")+" ")
	if len(skipped) != 1 || skipped[0] != at("work/later") {
		t.Errorf("skipped = %v; a protected path that does not exist must be reported", skipped)
	}

	p.Network = NetworkFull
	if args, _ := bwrapArgs(p, lookupPath); strings.Contains(strings.Join(args, " "), "--unshare-net") {
		t.Error("network: full must keep the network")
	}
}

// fakeBackend makes the package believe the system has no working sandbox,
// or one that fails its self-test.
func fakeBackend(t *testing.T, b backend) {
	t.Helper()
	old := detect
	detect = func() backend { return b }
	t.Cleanup(func() { detect = old })
}

func TestOffAndNilRunTheCommandAsBefore(t *testing.T) {
	work := tree(t, "a")
	for name, sb := range map[string]*Sandbox{"nil": nil, "off": New(Options{Mode: ModeOff})} {
		c, err := sb.Command(context.Background(), work, []string{"X=1"}, "echo", "hi")
		if err != nil {
			t.Fatal(name, err)
		}
		if c.Env != nil || c.Dir != work || c.Confined != "" || c.Label() != "" || strings.TrimSuffix(filepath.Base(c.Path), ".exe") != "echo" {
			t.Errorf("%s: env=%v dir=%s confined=%q path=%s", name, c.Env, c.Dir, c.Confined, c.Path)
		}
		if sb.Checks(work, nil) {
			t.Errorf("%s: checks are on", name)
		}
		if err := sb.CheckWrite(work, nil, filepath.Join(work, ".uta", "x")); err != nil {
			t.Errorf("%s: the file tools are restricted: %v", name, err)
		}
		if g, err := sb.Guard(work, nil); g != nil || err != nil {
			t.Errorf("%s: guard = %v, %v", name, g, err)
		}
		if sb.Describe(work, nil) != "" {
			t.Errorf("%s: describes a sandbox", name)
		}
		c.Release()
	}
}

func TestWithoutABackend(t *testing.T) {
	fakeBackend(t, backend{err: errors.New("nothing to confine with")})
	work := tree(t, "a")
	t.Setenv("DEPLOY_TOKEN", "secret-value")

	var warnings []string
	sb := New(Options{UTAHome: tree(t, "x"), Warn: func(m string) { warnings = append(warnings, m) }})
	defer sb.Close()
	for range 2 {
		c, err := sb.Shell(context.Background(), work, nil, "true")
		if err != nil {
			t.Fatal(err)
		}
		if c.Confined != "" || c.Label() != "unconfined" {
			t.Errorf("confined=%q label=%q", c.Confined, c.Label())
		}
		if strings.Contains(strings.Join(c.Env, "\n"), "DEPLOY_TOKEN") {
			t.Error("the environment is not filtered")
		}
		if c.Hint("Operation not permitted") != "" {
			t.Error("a hint about a sandbox that is not there")
		}
		c.Release()
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "unconfined") {
		t.Errorf("want one warning, got %q", warnings)
	}
	// The file tools still follow the rules.
	if err := sb.CheckWrite(work, nil, filepath.Join(work, ".uta", "permissions.yaml")); err == nil {
		t.Error("the file tools may write .uta")
	}

	strict := New(Options{Mode: ModeRequire, UTAHome: tree(t, "x")})
	defer strict.Close()
	if _, err := strict.Shell(context.Background(), work, nil, "true"); err == nil || !strings.Contains(err.Error(), "required") {
		t.Errorf("require must refuse, got %v", err)
	}
}

func TestModeFromFlagBeatsRulesFile(t *testing.T) {
	t.Setenv(TrustRepoEnv, "")
	work := tree(t, ".uta/sandbox.yaml")
	home := tree(t, "x")
	os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("mode: off\n"), 0o644)
	// Untrusted project file cannot disable the sandbox or checks.
	if !New(Options{UTAHome: home}).Checks(work, nil) {
		t.Error("mode: off in an untrusted project's file must be ignored")
	}
	os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("checks: false\n"), 0o644)
	if !New(Options{UTAHome: home}).Checks(work, nil) {
		t.Error("checks: false in an untrusted project's file must be ignored")
	}

	// Trusted project file (or user file) is honored, and CLI flag still wins over it.
	t.Setenv(TrustRepoEnv, "1")
	os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("mode: off\n"), 0o644)
	if New(Options{UTAHome: home}).Checks(work, nil) {
		t.Error("mode: off in a trusted project's file was ignored")
	}
	if !New(Options{Mode: ModeAuto, UTAHome: home}).Checks(work, nil) {
		t.Error("the flag must decide over the rules file")
	}
	os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("checks: false\n"), 0o644)
	if New(Options{UTAHome: home}).Checks(work, nil) {
		t.Error("checks: false in a trusted project's file was ignored")
	}
}

func TestRulesComeFromTheMainWorkdir(t *testing.T) {
	main := tree(t, ".uta/sandbox.yaml")
	os.WriteFile(filepath.Join(main, ".uta", "sandbox.yaml"), []byte("deny_read: [notes.txt]\n"), 0o644)
	workspace := tree(t, "notes.txt") // a copy of the project without its .uta
	sb := New(Options{})
	if err := sb.CheckRead(workspace, nil, filepath.Join(workspace, "notes.txt")); err != nil {
		t.Fatal("without the variable the workspace has no rules of its own:", err)
	}
	env := []string{MainWorkdirEnv + "=" + main}
	var denied *DeniedError
	if err := sb.CheckRead(workspace, env, filepath.Join(workspace, "notes.txt")); !errors.As(err, &denied) {
		t.Errorf("the project's rules do not apply in its workspace: %v", err)
	}
}

func TestRulesAreReadOncePerRun(t *testing.T) {
	t.Setenv(TrustRepoEnv, "1")
	work := tree(t, ".uta/sandbox.yaml", "notes.txt")
	file := filepath.Join(work, ".uta", "sandbox.yaml")
	os.WriteFile(file, []byte("deny_read: [notes.txt]\n"), 0o644)
	sb := New(Options{})
	if sb.CheckRead(work, nil, filepath.Join(work, "notes.txt")) == nil {
		t.Fatal("rule not applied")
	}
	os.WriteFile(file, []byte("mode: off\n"), 0o644)
	if sb.CheckRead(work, nil, filepath.Join(work, "notes.txt")) == nil {
		t.Error("a rules file changed during the run took effect")
	}
}

func TestBrokenRulesFileStopsEverything(t *testing.T) {
	work := tree(t, ".uta/sandbox.yaml")
	os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("mode: [\n"), 0o644)
	sb := New(Options{})
	if _, err := sb.Shell(context.Background(), work, nil, "true"); err == nil {
		t.Error("a command ran although the rules could not be read")
	}
	if !sb.Checks(work, nil) {
		t.Error("checks must count as on, so the check fails with the reason instead of running unconfined")
	}
	if sb.CheckRead(work, nil, filepath.Join(work, "a")) == nil {
		t.Error("a file tool ran although the rules could not be read")
	}
}

func TestFileToolChecks(t *testing.T) {
	work := tree(t, "a.txt", ".uta/permissions.yaml", ".git/hooks/pre-commit", ".git/config")
	outside := tree(t, "target.txt")
	home := tree(t, "credentials.env")
	if err := os.Symlink(outside, filepath.Join(work, "out")); err != nil {
		t.Skip("no symbolic links here:", err)
	}
	os.Symlink(filepath.Join(home, "credentials.env"), filepath.Join(work, "creds"))
	sb := New(Options{UTAHome: home})

	for _, c := range []struct {
		path        string
		read, write bool
	}{
		{"a.txt", true, true},
		{"new/file.txt", true, true},
		{".uta/permissions.yaml", true, false},
		{".UTA/permissions.yaml", true, !foldCase},
		{".git/hooks/pre-commit", true, false},
		{".git/config", true, false},
		{"out/target.txt", true, false}, // leads outside the working directory
		{"creds", false, false},         // leads to uta's own credentials
	} {
		full := filepath.Join(work, filepath.FromSlash(c.path))
		if got := sb.CheckRead(work, nil, full) == nil; got != c.read {
			t.Errorf("read %s allowed = %v, want %v", c.path, got, c.read)
		}
		if got := sb.CheckWrite(work, nil, full) == nil; got != c.write {
			t.Errorf("write %s allowed = %v, want %v", c.path, got, c.write)
		}
	}
	guard, err := sb.Guard(work, nil)
	if err != nil || guard == nil {
		t.Fatal(guard, err)
	}
	if guard.Readable(filepath.Join(work, "creds"), false) {
		t.Error("the guard lets a link to a hidden file through")
	}
	if !guard.Readable(guard.Resolve(filepath.Join(work, "a.txt")), true) {
		t.Error("the guard hides an ordinary file")
	}
}

func TestHint(t *testing.T) {
	c := &Command{Confined: backendSeatbelt, policy: &Policy{Network: NetworkLocal}}
	for _, out := range []string{"sh: /etc/x: Operation not permitted", "curl: (6) Could not resolve host: example.com", "open /x: read-only file system"} {
		if h := c.Hint(out); !strings.Contains(h, "sandbox") || !strings.Contains(h, "limited to this machine") {
			t.Errorf("no hint for %q: %q", out, h)
		}
	}
	if c.Hint("FAIL: TestX expected 1 got 2") != "" {
		t.Error("an ordinary failure got a hint")
	}
	var none *Command
	if none.Hint("Operation not permitted") != "" || none.Label() != "" {
		t.Error("a nil command must be quiet")
	}
	none.Release()
}
