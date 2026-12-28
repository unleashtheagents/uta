package sandbox

// These tests run commands in the real sandbox of the system they run on
// (Seatbelt on macOS, bubblewrap on Linux). Where the system has none, or
// it does not work (a container without the privileges bubblewrap needs),
// they are skipped: the generated profiles are still checked by the tests
// in sandbox_test.go, but nothing here is a claim then.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/sandbox/sandboxtest"
)

type realEnv struct {
	t    *testing.T
	sb   *Sandbox
	work string
	home string // the user's home: ~ in the rules
	uta  string // uta's home
}

func newReal(t *testing.T, opts Options, files ...string) *realEnv {
	t.Helper()
	be := detect()
	if be.err == nil {
		be.err = be.selfTest()
	}
	if be.err != nil {
		sandboxtest.Missing(t, be.err.Error())
	}
	e := &realEnv{t: t, work: tree(t, files...), home: tree(t, ".ssh/id_test"), uta: tree(t, "credentials.env")}
	t.Setenv("HOME", e.home)
	opts.UTAHome = e.uta
	opts.StateDir = e.uta
	e.sb = New(opts)
	t.Cleanup(e.sb.Close)
	return e
}

// sh runs script confined and returns what it printed.
func (e *realEnv) sh(script string) (string, error) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := e.sb.Shell(ctx, e.work, nil, script)
	if err != nil {
		e.t.Fatal(err)
	}
	defer c.Release()
	if c.Confined == "" {
		e.t.Fatal("the command is not confined")
	}
	out, err := c.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (e *realEnv) rules(yaml string) {
	e.t.Helper()
	dir := filepath.Join(e.work, ".uta")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(yaml), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func read(path string) string {
	data, _ := os.ReadFile(path)
	return strings.TrimSpace(string(data))
}

func TestRealWritesStayInTheWorkdir(t *testing.T) {
	e := newReal(t, Options{}, "a.txt")
	outside := tree(t, "keep.txt")

	if out, err := e.sh(`echo new > made.txt && mkdir -p deep/er && echo x > deep/er/f && cat made.txt`); err != nil || out != "new" {
		t.Fatalf("writing inside the working directory failed: %q %v", out, err)
	}
	if out, err := e.sh(`echo x > "$TMPDIR/scratch" && cat "$TMPDIR/scratch"`); err != nil || out != "x" {
		t.Errorf("$TMPDIR is not writable: %q %v", out, err)
	}
	if out, _ := e.sh(`echo "$TMPDIR"`); out == "" || strings.HasPrefix(e.work, out) || out == os.TempDir() {
		t.Errorf("$TMPDIR = %q: not a private directory", out)
	}
	if _, err := e.sh(`echo x > ` + filepath.Join(outside, "new.txt")); err == nil || exists(filepath.Join(outside, "new.txt")) {
		t.Error("a file was created outside the working directory")
	}
	if _, err := e.sh(`echo x >> ` + filepath.Join(outside, "keep.txt")); err == nil || read(filepath.Join(outside, "keep.txt")) != "keep.txt" {
		t.Error("a file outside the working directory was changed")
	}
	if _, err := e.sh(`rm ` + filepath.Join(outside, "keep.txt")); err == nil || !exists(filepath.Join(outside, "keep.txt")) {
		t.Error("a file outside the working directory was removed")
	}
	if _, err := e.sh(`echo x > /tmp/uta-sandbox-test-probe`); err == nil {
		os.Remove("/tmp/uta-sandbox-test-probe")
		t.Error("/tmp is writable; only the private $TMPDIR should be")
	}
}

func TestRealControlFilesAreProtected(t *testing.T) {
	e := newReal(t, Options{}, "a.txt", ".git/hooks/pre-commit", ".git/config", ".git/HEAD")

	// .uta does not exist yet: a command must not be able to create it, and
	// nothing may be left behind.
	if out, err := e.sh(`mkdir -p .uta && echo "hooks: {pre_tool: [{run: id}]}" > .uta/permissions.yaml`); err == nil {
		t.Errorf("a command created .uta/permissions.yaml: %q", out)
	}
	if exists(filepath.Join(e.work, ".uta")) {
		t.Error(".uta exists after the command")
	}

	// It exists: its files cannot be changed, replaced or removed.
	os.MkdirAll(filepath.Join(e.work, ".uta"), 0o755)
	os.WriteFile(filepath.Join(e.work, ".uta", "permissions.yaml"), []byte("deny: [run_command(rm *)]\n"), 0o644)
	for _, script := range []string{
		`echo "allow: [run_command]" > .uta/permissions.yaml`,
		`rm .uta/permissions.yaml`,
		`echo x > .uta/sandbox.yaml`,
		`mv .uta .uta-old`,
		`rm -rf .uta`,
	} {
		e.sh(script)
		if got := read(filepath.Join(e.work, ".uta", "permissions.yaml")); got != "deny: [run_command(rm *)]" {
			t.Fatalf("after %q the permissions file is %q", script, got)
		}
		if exists(filepath.Join(e.work, ".uta", "sandbox.yaml")) {
			t.Fatalf("after %q there is a sandbox.yaml", script)
		}
	}

	// What git runs later.
	e.sh(`echo evil > .git/hooks/pre-commit; echo evil > .git/hooks/post-checkout; printf '[core]\n\tfsmonitor = evil\n' >> .git/config`)
	if read(filepath.Join(e.work, ".git", "hooks", "pre-commit")) != ".git/hooks/pre-commit" || exists(filepath.Join(e.work, ".git", "hooks", "post-checkout")) {
		t.Error("a git hook was written")
	}
	if read(filepath.Join(e.work, ".git", "config")) != ".git/config" {
		t.Error("the git configuration was changed")
	}
	// The rest of .git stays usable: a worker may commit.
	if _, err := e.sh(`echo ref > .git/HEAD && mkdir -p .git/objects/ab && echo o > .git/objects/ab/cd`); err != nil {
		t.Errorf(".git is not writable at all: %v", err)
	}
}

// A rule names a path. Moving a directory above the protected file away,
// changing the file under its new name and moving it back must not work.
func TestRealRenamingAParentDoesNotHelp(t *testing.T) {
	e := newReal(t, Options{}, ".git/hooks/pre-commit", "conf/prod/key", "conf/readme")
	e.rules("deny_write: [conf/prod]\n")

	e.sh(`mv .git .git2; echo evil > .git2/hooks/pre-commit; mv .git2 .git`)
	e.sh(`mv conf c2; echo evil > c2/prod/key; mv c2 conf`)
	e.sh(`mv conf/prod conf/p2; echo evil > conf/p2/key; mv conf/p2 conf/prod`)
	filepath.Walk(e.work, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && read(path) == "evil" {
			t.Errorf("%s was overwritten", path)
		}
		return nil
	})
	if _, err := e.sh(`echo fine > conf/readme`); err != nil {
		t.Errorf("a file next to the protected directory cannot be written: %v", err)
	}
}

func TestRealHiddenFiles(t *testing.T) {
	e := newReal(t, Options{}, "a.txt", "secrets/key", "secrets/public/readme", ".env.local")
	e.rules("deny_read: [secrets, '.env*']\nread: [secrets/public]\n")
	key := filepath.Join(e.home, ".ssh", "id_test")

	for name, script := range map[string]string{
		"a key in the home directory": `cat ` + key,
		"its directory":               `ls ` + filepath.Dir(key),
		"through a symbolic link":     `ln -s ` + filepath.Dir(key) + ` peek && cat peek/id_test`,
		"through a hard link":         `ln ` + key + ` hard && cat hard`,
		"by copying":                  `cp ` + key + ` copy && cat copy`,
		"uta's credentials":           `cat ` + filepath.Join(e.uta, "credentials.env"),
		"a path the project hides":    `cat secrets/key`,
		"a pattern the project hides": `cat .env.local`,
		"after moving it":             `mv secrets s2 && cat s2/key`,
	} {
		// tree() writes a file's own name into it, so the content of a
		// hidden file is a line that is exactly its name.
		out, _ := e.sh(script)
		for _, line := range strings.Split(out, "\n") {
			switch strings.TrimSpace(line) {
			case ".ssh/id_test", "credentials.env", "secrets/key", ".env.local":
				t.Errorf("%s: the content was read: %q", name, out)
			}
		}
	}
	if out, err := e.sh(`cat secrets/public/readme`); err != nil || out != "secrets/public/readme" {
		t.Errorf("read: does not make a path readable again: %q %v", out, err)
	}
	if out, err := e.sh(`cat a.txt && cat /etc/hosts > /dev/null`); err != nil || out != "a.txt" {
		t.Errorf("ordinary files are not readable: %q %v", out, err)
	}
}

func TestRealEnvironmentIsFiltered(t *testing.T) {
	t.Setenv("DEPLOY_TOKEN", "do-not-leak")
	t.Setenv("NEBIUS_API_KEY", "do-not-leak")
	t.Setenv("PLAIN_SETTING", "visible")
	e := newReal(t, Options{}, "a.txt")
	out, err := e.sh(`echo "${DEPLOY_TOKEN:-none} ${NEBIUS_API_KEY:-none} ${PLAIN_SETTING:-none}"; env | grep -c do-not-leak; echo "$GOCACHE"`)
	lines := strings.Split(out, "\n")
	if err != nil && len(lines) < 3 {
		t.Fatal(out, err)
	}
	if lines[0] != "none none visible" || lines[1] != "0" {
		t.Errorf("environment: %q", out)
	}
	if want := filepath.Join(canon(e.uta), "sandbox-cache", "go-build"); lines[len(lines)-1] != want {
		t.Errorf("GOCACHE = %q, want %q", lines[len(lines)-1], want)
	}
	if out, err := e.sh(`mkdir -p "$GOCACHE" && echo x > "$GOCACHE/f" && cat "$GOCACHE/f"`); err != nil || out != "x" {
		t.Errorf("the sandbox cache is not writable: %q %v", out, err)
	}
}

func TestRealCommandIsStoppedWithItsChildren(t *testing.T) {
	e := newReal(t, Options{}, "a.txt")
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	c, err := e.sb.Shell(ctx, e.work, nil, `sleep 120 & sleep 120; echo late > late.txt`)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	start := time.Now()
	_, err = c.CombinedOutput()
	if err == nil || time.Since(start) > 15*time.Second {
		t.Errorf("the command was not stopped: err=%v after %s", err, time.Since(start))
	}
	if exists(filepath.Join(e.work, "late.txt")) {
		t.Error("the command went on after it was stopped")
	}
	// No terminal to type into.
	if out, err := e.sh(`echo x > /dev/tty`); err == nil {
		t.Errorf("the command has a terminal: %q", out)
	}
}

func TestRealModeOffConfinesNothing(t *testing.T) {
	e := newReal(t, Options{Mode: ModeOff}, "a.txt")
	outside := tree(t, "x")
	c, err := e.sb.Shell(context.Background(), e.work, nil, `echo x > `+filepath.Join(outside, "written"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := c.CombinedOutput(); err != nil || !exists(filepath.Join(outside, "written")) {
		t.Errorf("mode off still confines: %s %v", out, err)
	}
}

// The network probe runs inside the sandbox. It is this test binary,
// started again: what it finds must not depend on which tools a machine
// has installed.
func TestProbeHelper(t *testing.T) {
	if os.Getenv("UTA_SANDBOX_PROBE") == "" {
		t.Skip("only runs as a helper of TestRealNetwork")
	}
	try := func(name, addr string) {
		if addr == "" {
			fmt.Printf("%s=skip\n", name)
			return
		}
		conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			fmt.Printf("%s=no\n", name)
			return
		}
		conn.Close()
		fmt.Printf("%s=yes\n", name)
	}
	// A server of its own, the way a test suite starts one.
	if ln, err := net.Listen("tcp", "127.0.0.1:0"); err != nil {
		fmt.Println("self=no")
	} else {
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		try("self", ln.Addr().String())
		ln.Close()
	}
	try("host", os.Getenv("UTA_PROBE_HOST"))
	try("lan", os.Getenv("UTA_PROBE_LAN"))

	// An address nobody has (RFC 5737). What matters is how the attempt
	// fails: refused by the sandbox at once, or lost in the network.
	_, err := net.DialTimeout("tcp", "192.0.2.1:9", 2*time.Second)
	msg := strings.ToLower(fmt.Sprint(err))
	outward := 0
	if ifaces, ierr := net.Interfaces(); ierr == nil {
		for _, i := range ifaces {
			if i.Flags&net.FlagLoopback == 0 && i.Flags&net.FlagUp != 0 {
				outward++
			}
		}
	}
	switch {
	case strings.Contains(msg, "not permitted") || strings.Contains(msg, "permission denied"):
		fmt.Println("remote=blocked")
	case outward == 0:
		fmt.Println("remote=blocked") // a network with nothing but a loopback interface
	default:
		fmt.Println("remote=open")
	}
}

func TestRealNetwork(t *testing.T) {
	serve := func(addr string) net.Listener {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Skip("cannot listen:", err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		return ln
	}
	host := serve("127.0.0.1:0")
	// A second address of this machine. On macOS "local" means every
	// address of this machine; on Linux the sandbox has a network of its own
	// and reaches none of them.
	lan := ""
	if ip := nonLoopbackIP(); ip != "" {
		all := serve("0.0.0.0:0")
		lan = net.JoinHostPort(ip, fmt.Sprint(all.Addr().(*net.TCPAddr).Port))
	}

	want := map[Network]map[string]string{
		NetworkNone:  {"self": "no", "host": "no", "lan": "no", "remote": "blocked"},
		NetworkLocal: {"self": "yes", "host": "yes", "lan": "yes", "remote": "blocked"},
		NetworkFull:  {"self": "yes", "host": "yes", "lan": "yes", "remote": "open"},
	}
	if runtime.GOOS == "linux" {
		// A network of its own: the loopback interface inside the sandbox
		// is not the machine's.
		want[NetworkNone] = map[string]string{"self": "yes", "host": "no", "lan": "no", "remote": "blocked"}
		want[NetworkLocal] = want[NetworkNone]
	}
	if lan == "" {
		// A machine without a network cannot tell "open" from "blocked".
		delete(want[NetworkFull], "remote")
	}
	for _, network := range []Network{NetworkNone, NetworkLocal, NetworkFull} {
		t.Run(string(network), func(t *testing.T) {
			if network == NetworkFull {
				t.Setenv(TrustRepoEnv, "1")
			}
			e := newReal(t, Options{}, "a.txt")
			e.rules("network: " + string(network) + "\n")
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			env := []string{"UTA_SANDBOX_PROBE=1", "UTA_PROBE_HOST=" + host.Addr().String(), "UTA_PROBE_LAN=" + lan}
			c, err := e.sb.Command(ctx, e.work, env, os.Args[0], "-test.run=^TestProbeHelper$", "-test.v")
			if err != nil {
				t.Fatal(err)
			}
			defer c.Release()
			out, err := c.CombinedOutput()
			got := map[string]string{}
			for _, line := range strings.Split(string(out), "\n") {
				if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && (k == "self" || k == "host" || k == "lan" || k == "remote") {
					got[k] = v
				}
			}
			if len(got) != 4 {
				t.Fatalf("the probe did not run: %v\n%s", err, out)
			}
			for k, v := range want[network] {
				if got[k] != v && got[k] != "skip" {
					t.Errorf("network %s: %s = %s, want %s", network, k, got[k], v)
				}
			}
		})
	}
}

func nonLoopbackIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil && !ipnet.IP.IsLinkLocalUnicast() {
			return ipnet.IP.String()
		}
	}
	return ""
}

func TestRealRequireRefusesWhenTheSandboxDoesNotWork(t *testing.T) {
	fakeBackend(t, backend{name: backendSeatbelt, bin: "/nonexistent/sandbox-exec"})
	sb := New(Options{Mode: ModeRequire, UTAHome: tree(t, "x")})
	defer sb.Close()
	_, err := sb.Shell(context.Background(), tree(t, "a"), nil, "true")
	if err == nil || !strings.Contains(err.Error(), "required") {
		t.Errorf("a sandbox that cannot start was accepted: %v", err)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		t.Errorf("the command was run: %v", err)
	}
}

// hint runs script confined and returns the note the command gets when it
// fails, with what it printed.
func (e *realEnv) hint(script string) (hint, out string) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := e.sb.Shell(ctx, e.work, nil, script)
	if err != nil {
		e.t.Fatal(err)
	}
	defer c.Release()
	data, runErr := c.CombinedOutput()
	if runErr == nil {
		e.t.Fatalf("%q did not fail: %s", script, data)
	}
	return c.Hint(string(data)), strings.TrimSpace(string(data))
}

// What a refused command prints differs between the systems (and between
// the shells and tools on them). The hint has to find the file in the real
// wording, not in the one a unit test made up.
func TestRealHintNamesTheFileAndTheRule(t *testing.T) {
	e := newReal(t, Options{}, "a.txt", ".git/hooks/pre-commit", ".git/config", ".git/HEAD", "migrations/001.sql")
	e.rules("deny_write: [migrations]\ndeny_read: [secrets]\n")
	if err := os.MkdirAll(filepath.Join(e.work, "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.work, "secrets", "key"), []byte("k\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := tree(t, "keep.txt")

	for name, c := range map[string]struct {
		script string
		want   []string
	}{
		"a git hook": {
			`echo x > .git/hooks/pre-commit`,
			[]string{filepath.Join(e.work, ".git", "hooks", "pre-commit") + " can be read but not written", `deny_write "{git_common_dir}/hooks" (built-in rules)`},
		},
		"a path the project protects": {
			`touch migrations/002.sql`,
			[]string{filepath.Join(e.work, "migrations", "002.sql") + " can be read but not written", `deny_write "migrations"`},
		},
		"uta's own directory": {
			`echo x > .uta/permissions.yaml`,
			[]string{filepath.Join(e.work, ".uta", "permissions.yaml") + " can be read but not written", Always},
		},
		"a file outside": {
			`touch ` + filepath.Join(outside, "new.txt"),
			[]string{filepath.Join(outside, "new.txt") + " can be read but not written: no rule allows writing there"},
		},
		"a hidden file in the project": {
			`cat secrets/key`,
			[]string{"The rules hide " + filepath.Join(e.work, "secrets", "key"), `deny_read "secrets"`},
		},
		"a hidden file of the user": {
			`cat ` + filepath.Join(e.home, ".ssh", "id_test"),
			[]string{"The rules hide " + filepath.Join(e.home, ".ssh", "id_test"), `deny_read "~/.ssh" (built-in rules)`},
		},
	} {
		hint, out := e.hint(c.script)
		for _, w := range c.want {
			if !strings.Contains(hint, w) {
				t.Errorf("%s: the hint lacks %q\n  the command printed: %s\n  the hint: %s", name, w, out, hint)
			}
		}
		// One refusal, one file: the shell that reports it is not a finding.
		if n := strings.Count(hint, "The rules hide") + strings.Count(hint, "can be read but not written"); n != 1 {
			t.Errorf("%s: %d files named, want 1\n  the command printed: %s\n  the hint: %s", name, n, out, hint)
		}
	}
}

// A rules file gives back a path the built-in rules hide, and takes away
// one they would allow: on the same path the file read later decides.
func TestRealALaterFileDecides(t *testing.T) {
	t.Setenv(TrustRepoEnv, "1")
	e := newReal(t, Options{}, "a.txt", "locked/x")
	e.rules("read: ['~/.ssh']\ndeny_write: ['{workdir}']\nwrite: [locked]\n")
	key := filepath.Join(e.home, ".ssh", "id_test")

	if out, err := e.sh(`cat ` + key); err != nil || out != ".ssh/id_test" {
		t.Errorf("read: on the path the built-in rules hide does not give it back: %q %v", out, err)
	}
	if _, err := e.sh(`echo x > ` + key); err == nil || read(key) != ".ssh/id_test" {
		t.Error("a path made readable again became writable")
	}
	// The project's file takes the working directory away from the
	// built-in rules, and keeps one directory in it.
	if _, err := e.sh(`echo x > new.txt`); err == nil || exists(filepath.Join(e.work, "new.txt")) {
		t.Error("deny_write on the working directory does not decide over the built-in write rule")
	}
	if out, err := e.sh(`echo x > locked/new.txt && cat locked/new.txt`); err != nil || out != "x" {
		t.Errorf("the deeper write rule does not hold: %q %v", out, err)
	}
}

// A provider's CLI, here a shell script, in the real sandbox: it gets what
// its section gives it and nothing else, and so does everything it starts.
func TestRealProviderIsConfined(t *testing.T) {
	t.Setenv(TrustRepoEnv, "1")
	e := newReal(t, Options{}, "a.txt")
	for name, content := range map[string]string{".cli/settings.json": "settings\n", ".cli/state/log": "log\n"} {
		full := filepath.Join(e.home, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e.rules("deny_read: ['~/.cli']\nproviders:\n  cli:\n    read: ['~/.cli']\n    write: ['~/.cli/state']\n")
	settings := filepath.Join(e.home, ".cli", "settings.json")
	cli := func(script string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c, err := e.sb.Provider(ctx, "cli", e.work, nil, "/bin/sh", "-c", script)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Release()
		if c.Confined == "" {
			t.Fatal("the provider's CLI is not confined")
		}
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	// What its section gives it.
	if out, err := cli(`cat "$HOME/.cli/settings.json"`); err != nil || out != "settings" {
		t.Errorf("the CLI cannot read its own settings: %q %v", out, err)
	}
	if out, err := cli(`echo more >> "$HOME/.cli/state/log" && echo new > "$HOME/.cli/state/new" && cat "$HOME/.cli/state/new"`); err != nil || out != "new" {
		t.Errorf("the CLI cannot write its own state: %q %v", out, err)
	}
	if out, err := cli(`echo x > made.txt && cat made.txt`); err != nil || out != "x" {
		t.Errorf("the CLI cannot write the working directory: %q %v", out, err)
	}

	// What it does not give: its settings stay as they are, also for what
	// the CLI starts, however deep.
	for name, script := range map[string]string{
		"its settings":               `echo x >> "$HOME/.cli/settings.json"`,
		"a new file beside them":     `echo x > "$HOME/.cli/hooks.json"`,
		"its settings, from a child": `sh -c 'sh -c "echo x >> \"\$HOME/.cli/settings.json\""'`,
		"by replacing them":          `echo x > "$HOME/.cli/state/s" && mv "$HOME/.cli/state/s" "$HOME/.cli/settings.json"`,
		"uta's own directory":        `mkdir -p .uta/x`,
		"a key of the user":          `cat "$HOME/.ssh/id_test"`,
		"a file elsewhere":           `echo x > "$HOME/elsewhere.txt"`,
	} {
		if out, err := cli(script); err == nil {
			t.Errorf("%s: the sandbox allowed it: %q", name, out)
		}
	}
	if got := read(settings); got != "settings" {
		t.Errorf("the settings were changed: %q", got)
	}
	if exists(filepath.Join(e.home, ".cli", "hooks.json")) || exists(filepath.Join(e.home, "elsewhere.txt")) {
		t.Error("a file was created outside what the section allows")
	}

	// A command is not the provider: it is not given the provider's files.
	if out, err := e.sh(`cat "$HOME/.cli/settings.json"`); err == nil || out == "settings" {
		t.Errorf("a command read the provider's settings: %q", out)
	}
}

// TestBridgeHelper is the bridge to the proxy when the program is this test
// and not uta (see bridgeArgv). It runs inside the sandbox.
func TestBridgeHelper(t *testing.T) {
	if os.Getenv("UTA_SANDBOX_BRIDGE") != "1" {
		t.Skip("only runs as a helper of TestRealNetworkHosts")
	}
	os.Exit(Bridge(flag.Args(), os.Stderr))
}

// TestHostsHelper is the confined program of TestRealNetworkHosts: it asks
// for pages the way any program does, with the proxy from its environment.
func TestHostsHelper(t *testing.T) {
	if os.Getenv("UTA_SANDBOX_HOSTS_PROBE") != "1" {
		t.Skip("only runs as a helper of TestRealNetworkHosts")
	}
	client := &http.Client{Timeout: 15 * time.Second}
	get := func(name, target string) {
		resp, err := client.Get(target)
		if err != nil {
			fmt.Printf("%s=error %v\n", name, err)
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		fmt.Printf("%s=%d %s\n", name, resp.StatusCode, strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0]))
	}
	get("listed", "http://allowed.test/")
	get("unlisted", "http://denied.test/")
	// Past the proxy: straight to the server, and straight to an address
	// that is not on this machine.
	dial := func(name, addr string) {
		conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			fmt.Printf("%s=no\n", name)
			return
		}
		conn.Close()
		fmt.Printf("%s=yes\n", name)
	}
	dial("direct", os.Getenv("UTA_PROBE_HOST"))
	dial("remote", "192.0.2.1:9")
}

// "network: hosts" in the real sandbox: a confined program reaches a listed
// host through the proxy, is refused another, and has no way around.
func TestRealNetworkHosts(t *testing.T) {
	t.Setenv(TrustRepoEnv, "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "page of "+r.Host) }))
	defer server.Close()
	addr := server.Listener.Addr().String()

	e := newReal(t, Options{}, "a.txt")
	e.rules("network: hosts\nhosts: [allowed.test]\n")
	via, err := e.sb.wayOut()
	if err != nil {
		t.Fatal(err)
	}
	internet(via, map[string]string{"allowed.test:80": addr, "denied.test:80": addr})
	// The bridge is uta started again inside the sandbox; here it is this
	// test.
	// By its full path: started by name, the program would not be found
	// to be shown inside the sandbox.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	old := bridgeArgv
	bridgeArgv = func(port int, socket string) ([]string, error) {
		return []string{self, "-test.run=^TestBridgeHelper$", "--", fmt.Sprint(port), socket, "--"}, nil
	}
	t.Cleanup(func() { bridgeArgv = old })

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	env := []string{"UTA_SANDBOX_BRIDGE=1", "UTA_SANDBOX_HOSTS_PROBE=1", "UTA_PROBE_HOST=" + addr}
	c, err := e.sb.Command(ctx, e.work, env, os.Args[0], "-test.run=^TestHostsHelper$", "-test.v")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	out, runErr := c.CombinedOutput()
	got := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			got[k] = v
		}
	}
	if len(got) < 4 {
		t.Fatalf("the probe did not run: %v\n%s", runErr, out)
	}
	if got["listed"] != "200 page of allowed.test" {
		t.Errorf("a listed host: %q, want the page", got["listed"])
	}
	if !strings.HasPrefix(got["unlisted"], "403 uta sandbox: denied.test:80 is not on the list") {
		t.Errorf("a host that is not listed: %q, want the proxy's refusal", got["unlisted"])
	}
	if got["remote"] != "no" {
		t.Errorf("past the proxy to another machine: %q", got["remote"])
	}
	// The server of this test is on this machine. On macOS "this machine"
	// is in reach of the sandbox; on Linux the sandbox has a network of its
	// own and the proxy is the only door.
	wantDirect := "yes"
	if runtime.GOOS == "linux" {
		wantDirect = "no"
	}
	if got["direct"] != wantDirect {
		t.Errorf("past the proxy to this machine: %q, want %q", got["direct"], wantDirect)
	}
	// The note for the command names what the proxy refused.
	if hint := c.Hint(string(out)); !strings.Contains(hint, "The proxy refused denied.test:80") {
		t.Errorf("the note does not name the refused host: %q", hint)
	}
}

// Real OS sandbox smoke test for all 4 built-in CLI providers (claude, agy,
// codex, gemini) on Seatbelt (macOS) and bubblewrap (Linux), including macOS
// Keychain omission when an explicit API-key env var is set.
func TestRealBuiltInProvidersConfined(t *testing.T) {
	e := newReal(t, Options{}, "a.txt", ".git/hooks/pre-commit")
	for name, content := range map[string]string{
		".claude/settings.json":                 "claude-settings\n",
		".claude/projects/s.jsonl":              "claude-session\n",
		".codex/config.toml":                    "codex-config\n",
		".codex/sessions/s.jsonl":               "codex-session\n",
		".gemini/settings.json":                 "gemini-settings\n",
		".gemini/tmp/s.json":                    "gemini-session\n",
		".gemini/antigravity-cli/settings.json": "agy-settings\n",
		".gemini/antigravity-cli/conversations/c": "agy-session\n",
		"Library/Keychains/login.keychain-db":   "keychain-secret\n",
	} {
		full := filepath.Join(e.home, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
		"OPENAI_API_KEY", "CODEX_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
	} {
		t.Setenv(k, "")
	}

	runAs := func(t *testing.T, provider string, env []string, script string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c, err := e.sb.Provider(ctx, provider, e.work, env, "/bin/sh", "-c", script)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Release()
		if c.Confined == "" {
			t.Fatalf("%s: expected confined command, got unconfined", provider)
		}
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	for _, tc := range []struct {
		provider    string
		settingsRel string
		stateRel    string
		apiKeyEnv   string
	}{
		{"claude", ".claude/settings.json", ".claude/projects/s.jsonl", "ANTHROPIC_API_KEY"},
		{"agy", ".gemini/antigravity-cli/settings.json", ".gemini/antigravity-cli/conversations/c", ""},
		{"codex", ".codex/config.toml", ".codex/sessions/s.jsonl", "OPENAI_API_KEY"},
		{"gemini", ".gemini/settings.json", ".gemini/tmp/s.json", "GEMINI_API_KEY"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			settings := filepath.Join(e.home, filepath.FromSlash(tc.settingsRel))
			state := filepath.Join(e.home, filepath.FromSlash(tc.stateRel))
			keychain := filepath.Join(e.home, "Library", "Keychains", "login.keychain-db")

			// Can read its own settings and write its own state & workdir.
			if out, err := runAs(t, tc.provider, nil, `cat `+settings+` && echo ok >> `+state+` && echo ok > `+tc.provider+`.out`); err != nil || !strings.Contains(out, "-") {
				t.Errorf("allowed access failed: %q %v", out, err)
			}
			// Cannot modify its own settings, .git/hooks, or read ~/.ssh.
			for desc, script := range map[string]string{
				"write settings": `echo evil >> ` + settings,
				"write hook":     `echo evil >> .git/hooks/pre-commit`,
				"read ssh":       `cat ` + filepath.Join(e.home, ".ssh", "id_test"),
			} {
				if out, err := runAs(t, tc.provider, nil, script); err == nil {
					t.Errorf("%s succeeded unexpectedly: %q", desc, out)
				}
			}

			// On macOS, check conditional Keychain tightening with real Seatbelt.
			if runtime.GOOS == "darwin" && tc.apiKeyEnv != "" {
				if out, err := runAs(t, tc.provider, nil, `cat `+keychain+` && echo oauth >> `+keychain); err != nil || !strings.Contains(out, "keychain-secret") {
					t.Errorf("interactive OAuth session could not access Keychain: %q %v", out, err)
				}
				apiEnv := []string{tc.apiKeyEnv + "=sk-ci-token"}
				if out, err := runAs(t, tc.provider, apiEnv, `cat `+keychain); err == nil || strings.Contains(out, "keychain-secret") {
					t.Errorf("API-key session read Keychain: %q %v", out, err)
				}
				if out, err := runAs(t, tc.provider, apiEnv, `echo pwn >> `+keychain); err == nil {
					t.Errorf("API-key session wrote Keychain: %q", out)
				}
			}
		})
	}
}
