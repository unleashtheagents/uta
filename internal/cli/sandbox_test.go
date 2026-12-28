package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/sandbox"
	"github.com/unleashtheagents/uta/internal/sandbox/sandboxtest"
)

// sandboxEnv gives a test its own uta home and working directory, and
// makes the working directory the current one.
func sandboxEnv(t *testing.T) (work string) {
	t.Helper()
	real := func() string {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	t.Setenv("UTA_HOME", real())
	t.Setenv("UTA_SANDBOX", "")
	old := sandboxFlag
	sandboxFlag = ""
	t.Cleanup(func() { sandboxFlag = old })
	work = real()
	t.Chdir(work)
	return work
}

func runSandbox(t *testing.T, args ...string) (out string, code int, err error) {
	t.Helper()
	cmd := newSandboxCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	err = cmd.ExecuteContext(context.Background())
	var ee *exitError
	if errors.As(err, &ee) {
		return buf.String(), ee.code, nil
	}
	return buf.String(), 0, err
}

func sandboxStatus(t *testing.T) sandbox.Status {
	t.Helper()
	out, _, err := runSandbox(t, "show", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var st sandbox.Status
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return st
}

func TestSandboxShow(t *testing.T) {
	work := sandboxEnv(t)
	t.Setenv("SHOW_TEST_TOKEN", "x")
	st := sandboxStatus(t)
	if st.Mode != sandbox.ModeAuto || st.Network != sandbox.NetworkLocal || !st.Checks || st.Workdir != work {
		t.Errorf("status: %+v", st)
	}
	if len(st.Writable) == 0 || st.Writable[0] != work {
		t.Errorf("writable = %v; the working directory comes first", st.Writable)
	}
	dropped := strings.Join(st.EnvDropped, " ")
	if !strings.Contains(dropped, "SHOW_TEST_TOKEN") || strings.Contains(dropped, "PATH") {
		t.Errorf("dropped variables: %v", st.EnvDropped)
	}
	if st.EnvSet["GOCACHE"] == "" || st.EnvSet["TMPDIR"] == "" {
		t.Errorf("set variables: %v", st.EnvSet)
	}
	if !st.Confined && st.Reason == "" {
		t.Error("not confined, and no reason given")
	}

	out, _, err := runSandbox(t, "show")
	if err != nil || !strings.Contains(out, "a command may write:") || strings.Contains(out, "=x") {
		t.Errorf("text output: %v\n%s", err, out)
	}
	if st.Confined && !strings.Contains(out, "a test command was confined") {
		t.Errorf("text output does not say the sandbox holds:\n%s", out)
	}
}

func TestSandboxModeFromFlagAndVariable(t *testing.T) {
	sandboxEnv(t)
	t.Setenv("UTA_SANDBOX", "off")
	if st := sandboxStatus(t); st.Mode != sandbox.ModeOff || st.Confined {
		t.Errorf("UTA_SANDBOX=off: %+v", st)
	}
	sandboxFlag = "require"
	if st := sandboxStatus(t); st.Mode != sandbox.ModeRequire {
		t.Errorf("the flag must decide over the variable: %s", st.Mode)
	}
	sandboxFlag = "sometimes"
	if _, _, err := runSandbox(t, "show"); err == nil || !strings.Contains(err.Error(), "sometimes") {
		t.Errorf("a bad --sandbox value: %v", err)
	}
	sandboxFlag = ""
	t.Setenv("UTA_SANDBOX", "perhaps")
	if _, _, err := runSandbox(t, "show"); err == nil || !strings.Contains(err.Error(), "UTA_SANDBOX") {
		t.Errorf("a bad UTA_SANDBOX value: %v", err)
	}
}

func TestSandboxInit(t *testing.T) {
	work := sandboxEnv(t)
	out, _, err := runSandbox(t, "init")
	file := filepath.Join(work, ".uta", "sandbox.yaml")
	if err != nil || !strings.Contains(out, file) {
		t.Fatalf("%v %s", err, out)
	}
	if _, _, err := runSandbox(t, "init"); err == nil {
		t.Error("an existing file was overwritten without --force")
	}
	if _, _, err := runSandbox(t, "init", "--force"); err != nil {
		t.Error(err)
	}
	// The template is a valid rules file and changes nothing.
	rules, err := sandbox.Load(work, "")
	if err != nil {
		t.Fatal(err)
	}
	if def := sandbox.DefaultRules(); rules.Mode != def.Mode || rules.Network != def.Network || len(rules.DenyRead) != len(def.DenyRead) || len(rules.Write) != len(def.Write) {
		t.Error("the template changes the rules")
	}
	if _, _, err := runSandbox(t, "init", "--global"); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("UTA_HOME"), "sandbox.yaml")); err != nil {
		t.Error(err)
	}
}

func TestSandboxExec(t *testing.T) {
	work := sandboxEnv(t)
	if st := sandboxStatus(t); !st.Confined {
		sandboxtest.Missing(t, st.Reason)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, code, err := runSandbox(t, "exec", "--", "exit 7"); err != nil || code != 7 {
		t.Errorf("exit code = %d, %v", code, err)
	}
	if out, code, err := runSandbox(t, "exec", "--", "echo in > made.txt && cat made.txt"); err != nil || code != 0 || strings.TrimSpace(out) != "in" {
		t.Errorf("%q %d %v", out, code, err)
	}
	if _, code, _ := runSandbox(t, "exec", "--", "touch", filepath.Join(outside, "x")); code == 0 {
		t.Error("a command given as program and arguments wrote outside the working directory")
	}
	if _, err := os.Stat(filepath.Join(outside, "x")); err == nil {
		t.Error("the file exists")
	}
	if _, err := os.Stat(filepath.Join(work, "made.txt")); err != nil {
		t.Error(err)
	}
}

// A verify command executes what the worker wrote, so it is confined.
func TestVerifyCommandRunsInTheSandbox(t *testing.T) {
	work := sandboxEnv(t)
	if st := sandboxStatus(t); !st.Confined {
		sandboxtest.Missing(t, st.Reason)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "written")

	app, err := newApp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	code, tail := execVerifyCommand(context.Background(), "echo x > "+target, work, 0)
	if code == 0 || !strings.Contains(tail, "[uta sandbox]") {
		t.Errorf("code=%d tail=%q", code, tail)
	}
	if _, err := os.Stat(target); err == nil {
		t.Error("the verify command wrote outside the working directory")
	}
	if code, tail := execVerifyCommand(context.Background(), "echo ok > result.txt && cat result.txt", work, 0); code != 0 || strings.TrimSpace(tail) != "ok" {
		t.Errorf("an ordinary check: code=%d tail=%q", code, tail)
	}
	app.Close()
	if sandbox.Current() != nil {
		t.Error("closing the app must take its sandbox out of use")
	}

	// checks: false in a trusted project's rules, and the command runs as before.
	t.Setenv("UTA_TRUST_REPO", "1")
	os.MkdirAll(filepath.Join(work, ".uta"), 0o755)
	os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("checks: false\n"), 0o644)
	app, err = newApp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if code, tail := execVerifyCommand(context.Background(), "echo x > "+target, work, 0); code != 0 {
		t.Errorf("checks: false still confines: %q", tail)
	}
}

func TestSandboxWhy(t *testing.T) {
	work := sandboxEnv(t)
	for _, dir := range []string{".uta", ".git/hooks", "secrets"} {
		if err := os.MkdirAll(filepath.Join(work, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("deny_read: [secrets]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := runSandbox(t, "why", "src/main.go", ".git/hooks/pre-commit", "secrets/key", filepath.Join(outside, "x"), ".uta/permissions.yaml")
	if err != nil {
		t.Fatal(err)
	}
	blocks := strings.Split(strings.TrimSpace(out), "\n\n")
	if len(blocks) != 5 {
		t.Fatalf("want one block per path, got %d:\n%s", len(blocks), out)
	}
	for i, want := range [][]string{
		{filepath.Join(work, "src", "main.go"), "asked as  src/main.go", "read      yes  no rule hides it", `write     yes  write "{workdir}" (built-in rules)`},
		{`write     no   deny_write "{git_common_dir}/hooks" (built-in rules)`},
		{`read      no   deny_read "secrets" (` + sandbox.ProjectFile(work) + `)`, `write     no   hidden by deny_read "secrets"`},
		{filepath.Join(outside, "x") + "\n  read      yes  no rule hides it", "write     no   no rule allows writing here"},
		{`write     no   deny_write "{workdir}/.uta" (` + sandbox.Always + `)`},
	} {
		for _, w := range want {
			if !strings.Contains(blocks[i], w) {
				t.Errorf("block %d lacks %q:\n%s", i+1, w, blocks[i])
			}
		}
	}

	out, _, err = runSandbox(t, "why", "--json", "secrets/key")
	if err != nil {
		t.Fatal(err)
	}
	var list []sandbox.Explanation
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(list) != 1 || list[0].Read.Allowed || list[0].Read.Rule == nil || list[0].Read.Rule.Kind != "deny_read" || list[0].Read.Rule.Entry != "secrets" {
		t.Errorf("json = %+v", list)
	}

	if _, _, err := runSandbox(t, "why"); err == nil {
		t.Error("why without a path must be an error")
	}

	// With the sandbox off the rules are still explained, and the answer
	// says that nothing enforces them.
	t.Setenv("UTA_SANDBOX", "off")
	out, _, err = runSandbox(t, "why", "secrets/key")
	if err != nil || !strings.Contains(out, "The sandbox is off") || !strings.Contains(out, `deny_read "secrets"`) {
		t.Errorf("with the sandbox off: %v\n%s", err, out)
	}
}

// A command the sandbox stopped is followed by the note an agent would
// get, and a command that fails for its own reasons is not.
func TestSandboxExecExplainsARefusal(t *testing.T) {
	work := sandboxEnv(t)
	if st := sandboxStatus(t); !st.Confined {
		sandboxtest.Missing(t, st.Reason)
	}
	if err := os.MkdirAll(filepath.Join(work, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code, err := runSandbox(t, "exec", "--", "echo x > .git/hooks/pre-commit")
	if err != nil || code == 0 {
		t.Fatalf("code=%d err=%v\n%s", code, err, out)
	}
	for _, want := range []string{"[uta sandbox]", filepath.Join(work, ".git", "hooks", "pre-commit") + " can be read but not written", `deny_write "{git_common_dir}/hooks"`} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	out, code, err = runSandbox(t, "exec", "--", "echo plain failure; exit 3")
	if err != nil || code != 3 || strings.Contains(out, "[uta sandbox]") || !strings.Contains(out, "plain failure") {
		t.Errorf("an ordinary failure: code=%d err=%v\n%s", code, err, out)
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	tail := &tailBuffer{max: 8}
	for _, part := range []string{"abc", "defgh", "ij", "k"} {
		if n, err := tail.Write([]byte(part)); n != len(part) || err != nil {
			t.Fatal(n, err)
		}
	}
	if got := tail.String(); got != "defghijk" {
		t.Errorf("tail = %q", got)
	}
	tail.Write([]byte("0123456789ABCDEF"))
	if got := tail.String(); got != "89ABCDEF" {
		t.Errorf("tail after a long write = %q", got)
	}
}

func TestSandboxShowNamesSecretFiles(t *testing.T) {
	work := sandboxEnv(t)
	for name, content := range map[string]string{".envrc": "export X=1\n", "deploy/prod.pem": "key\n", ".env.example": "X=\n", "main.go": "package main\n"} {
		full := filepath.Join(work, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, _, err := runSandbox(t, "show")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(out, "files here that look like secrets")
	if !found {
		t.Fatalf("no section about secrets:\n%s", out)
	}
	section, _, _ = strings.Cut(section, "\n\n")
	for _, want := range []string{"  .envrc\n", "  deploy/prod.pem\n", "deny_read"} {
		if !strings.Contains(section, want) {
			t.Errorf("the section lacks %q:\n%s", want, section)
		}
	}
	if strings.Contains(section, ".env.example") || strings.Contains(section, "main.go") {
		t.Errorf("the section names a file that is not a secret:\n%s", section)
	}
	if st := sandboxStatus(t); len(st.Secrets.Files) != 2 {
		t.Errorf("json: %+v", st.Secrets)
	}

	// Once the operator has decided, there is nothing left to say.
	if err := os.MkdirAll(filepath.Join(work, ".uta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("deny_read: ['.envrc']\nread: [deploy]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = runSandbox(t, "show")
	if err != nil || strings.Contains(out, "look like secrets") {
		t.Errorf("after deciding about both files: %v\n%s", err, out)
	}
}

// --provider shows, explains and runs what applies to a provider's CLI.
func TestSandboxForAProvider(t *testing.T) {
	work := sandboxEnv(t)
	t.Setenv("UTA_TRUST_REPO", "1")
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for name, content := range map[string]string{
		filepath.Join(work, ".uta", "sandbox.yaml"):  "deny_read: ['~/.mycli']\nproviders:\n  mycli:\n    network: full\n    read: ['~/.mycli']\n    write: ['~/.mycli/state']\n",
		filepath.Join(home, ".mycli", "config.json"): "config\n",
		filepath.Join(home, ".mycli", "state", "s"):  "state\n",
	} {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(home, ".mycli", "config.json")

	out, _, err := runSandbox(t, "show", "--provider", "mycli")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"provider:  mycli", "network:   full", filepath.Join(home, ".mycli", "state")} {
		if !strings.Contains(out, want) {
			t.Errorf("show --provider lacks %q:\n%s", want, out)
		}
	}
	out, _, err = runSandbox(t, "show", "--provider", "nobody")
	if err != nil || !strings.Contains(out, "NOT CONFINED") || !strings.Contains(out, `no section for the provider "nobody"`) || strings.Contains(out, "may write") {
		t.Errorf("show for a provider without a section: %v\n%s", err, out)
	}

	out, _, err = runSandbox(t, "why", "--provider", "mycli", config)
	if err != nil || !strings.Contains(out, `read      yes  read "~/.mycli" (`+sandbox.ProjectFile(work)+`, providers.mycli)`) || !strings.Contains(out, "write     no") {
		t.Errorf("why --provider: %v\n%s", err, out)
	}
	out, _, err = runSandbox(t, "why", config)
	if err != nil || !strings.Contains(out, `read      no   deny_read "~/.mycli"`) {
		t.Errorf("why for a command: %v\n%s", err, out)
	}
	if _, _, err := runSandbox(t, "why", "--provider", "nobody", config); err == nil {
		t.Error("why for a provider without a section must be an error")
	}

	if st := sandboxStatus(t); !st.Confined {
		sandboxtest.Missing(t, st.Reason)
	}
	out, code, err := runSandbox(t, "exec", "--provider", "mycli", "--", `cat "$HOME/.mycli/config.json" && echo more >> "$HOME/.mycli/state/s"`)
	if err != nil || code != 0 || !strings.Contains(out, "config") {
		t.Errorf("exec --provider: code=%d err=%v\n%s", code, err, out)
	}
	out, code, err = runSandbox(t, "exec", "--", `cat "$HOME/.mycli/config.json"`)
	if err != nil || code == 0 || strings.Contains(out, "config\n") {
		t.Errorf("exec without --provider read the provider's file: code=%d err=%v\n%s", code, err, out)
	}
	out, code, err = runSandbox(t, "exec", "--provider", "mycli", "--", "sh", "-c", `echo x >> "$HOME/.mycli/config.json"`)
	if err != nil || code == 0 {
		t.Errorf("exec --provider wrote the provider's settings: code=%d err=%v\n%s", code, err, out)
	}
}

func TestSandboxShowsTheHosts(t *testing.T) {
	work := sandboxEnv(t)
	t.Setenv("UTA_TRUST_REPO", "1")
	if err := os.MkdirAll(filepath.Join(work, ".uta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("network: hosts\nhosts: [proxy.golang.org, '*.npmjs.org']\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err := runSandbox(t, "show")
	if err != nil || !strings.Contains(out, "network:   hosts (this machine, and through uta's proxy: proxy.golang.org, *.npmjs.org)") {
		t.Errorf("show: %v\n%s", err, out)
	}
	if st := sandboxStatus(t); st.Network != sandbox.NetworkHosts || len(st.Hosts) != 2 {
		t.Errorf("json: network=%s hosts=%v", st.Network, st.Hosts)
	}
	// The variables a command gets a value for include the way out.
	if !strings.Contains(out, "HTTPS_PROXY=http://uta:") {
		t.Errorf("show does not list the proxy among the variables:\n%s", out)
	}
}

// The bridge is started by uta inside the sandbox, where uta's home cannot
// be seen: it must work without opening anything of uta's.
func TestSandboxBridgeCommand(t *testing.T) {
	t.Setenv("UTA_HOME", filepath.Join(t.TempDir(), "does", "not", "exist"))
	root := newSandboxCmd()
	bridge, _, err := root.Find([]string{"bridge"})
	if err != nil || bridge.Name() != "bridge" || !bridge.Hidden {
		t.Fatalf("no hidden bridge command: %v", err)
	}
	if out, code, err := runSandbox(t, "bridge"); err != nil || code != 2 || !strings.Contains(out, "started by uta") {
		t.Errorf("bridge without arguments: code=%d err=%v\n%s", code, err, out)
	}
}
