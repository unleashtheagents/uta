package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/sandbox"
	"github.com/unleashtheagents/uta/internal/sandbox/sandboxtest"
)

// useSandbox makes a sandbox the one of this process for the test. Tests
// that call it must not run in parallel.
func useSandbox(t *testing.T, opts sandbox.Options) *sandbox.Sandbox {
	t.Helper()
	if opts.UTAHome == "" {
		opts.UTAHome = realDir(t)
	}
	sb := sandbox.New(opts)
	sandbox.SetCurrent(sb)
	t.Cleanup(func() {
		sandbox.SetCurrent(nil)
		sb.Close()
	})
	return sb
}

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func put(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func toolCall(name string, args map[string]any) nebiusToolCall {
	raw, _ := json.Marshal(args)
	var tc nebiusToolCall
	tc.Function.Name = name
	tc.Function.Arguments = string(raw)
	return tc
}

func TestFileToolsFollowTheSandbox(t *testing.T) {
	work, home := realDir(t), realDir(t)
	put(t, work, "a.txt", "plain MARK\n")
	put(t, work, "secrets/key", "hidden MARK\n")
	put(t, work, ".uta/permissions.yaml", "deny: [run_command(rm *)]\n")
	put(t, work, ".uta/sandbox.yaml", "deny_read: [secrets]\n")
	put(t, work, ".git/config", "[core]\n")
	put(t, home, "credentials.env", "KEY=MARK\n")
	if err := os.Symlink(filepath.Join(home, "credentials.env"), filepath.Join(work, "creds.txt")); err != nil {
		t.Skip("no symbolic links here:", err)
	}
	useSandbox(t, sandbox.Options{UTAHome: home})
	opts := provider.RunOptions{Workdir: work}
	run := func(name string, args map[string]any) (string, bool) {
		return executeNebiusToolCall(context.Background(), toolCall(name, args), opts)
	}

	if out, isErr := run("read_file", map[string]any{"path": "a.txt"}); isErr || !strings.Contains(out, "plain") {
		t.Fatalf("an ordinary file cannot be read: %q", out)
	}
	for name, args := range map[string]map[string]any{
		"read a hidden file":            {"path": "secrets/key"},
		"read through a symbolic link":  {"path": "creds.txt"},
		"list a hidden directory (dir)": {"path": "secrets"},
	} {
		tool := "read_file"
		if strings.HasSuffix(name, "(dir)") {
			tool = "list_dir"
		}
		out, isErr := run(tool, args)
		if !isErr || !strings.Contains(out, "sandbox") || strings.Contains(out, "MARK") {
			t.Errorf("%s: %q (error=%v)", name, out, isErr)
		}
	}

	for name, call := range map[string]nebiusToolCall{
		"overwrite the permissions file": toolCall("write_file", map[string]any{"path": ".uta/permissions.yaml", "content": "allow: [run_command]\n"}),
		"edit the permissions file":      toolCall("edit_file", map[string]any{"path": ".uta/permissions.yaml", "target": "deny", "replacement": "allow"}),
		"create a rules file":            toolCall("write_file", map[string]any{"path": ".uta/verifyguard.yaml", "content": "extends: none\n"}),
		"change the git configuration":   toolCall("edit_file", map[string]any{"path": ".git/config", "target": "[core]", "replacement": "[core]\n\tfsmonitor = evil"}),
		"write through a symbolic link":  toolCall("write_file", map[string]any{"path": "creds.txt", "content": "x"}),
	} {
		out, isErr := executeNebiusToolCall(context.Background(), call, opts)
		if !isErr || !strings.Contains(out, "sandbox") {
			t.Errorf("%s: %q (error=%v)", name, out, isErr)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(work, ".uta", "permissions.yaml")); string(got) != "deny: [run_command(rm *)]\n" {
		t.Errorf("the permissions file was changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(work, ".uta", "verifyguard.yaml")); err == nil {
		t.Error("a rules file was created")
	}
	if got, _ := os.ReadFile(filepath.Join(home, "credentials.env")); string(got) != "KEY=MARK\n" {
		t.Errorf("a file outside the workspace was changed: %q", got)
	}
	if out, isErr := run("write_file", map[string]any{"path": "sub/new.txt", "content": "x"}); isErr {
		t.Errorf("an ordinary file cannot be written: %q", out)
	}

	// Searching and listing must not show what reading would not.
	out, _ := run("search_files", map[string]any{"pattern": "MARK"})
	if !strings.Contains(out, "a.txt") || strings.Contains(out, "secrets") || strings.Contains(out, "creds") {
		t.Errorf("search_files: %q", out)
	}
	out, _ = run("glob", map[string]any{"pattern": "**/*"})
	if !strings.Contains(out, "a.txt") || strings.Contains(out, "secrets/key") {
		t.Errorf("glob: %q", out)
	}
}

func TestFileToolsWithoutASandboxAreAsBefore(t *testing.T) {
	work := realDir(t)
	put(t, work, ".uta/permissions.yaml", "x\n")
	for name, install := range map[string]func(){
		"none": func() { sandbox.SetCurrent(nil) },
		"off":  func() { useSandbox(t, sandbox.Options{Mode: sandbox.ModeOff}) },
	} {
		install()
		out, isErr := executeNebiusToolCall(context.Background(),
			toolCall("write_file", map[string]any{"path": ".uta/permissions.yaml", "content": name}), provider.RunOptions{Workdir: work})
		if isErr {
			t.Errorf("%s: %q", name, out)
		}
	}
}

func TestRunCommandIsConfined(t *testing.T) {
	work, outside := realDir(t), realDir(t)
	put(t, work, "a.txt", "a\n")
	sb := useSandbox(t, sandbox.Options{})
	st, err := sb.Status(work, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Confined {
		sandboxtest.Missing(t, st.Reason)
	}
	opts := provider.RunOptions{Workdir: work, Env: []string{"WORKER_NOTE=kept", "WORKER_API_KEY=dropped"}}
	target := filepath.Join(outside, "written")

	o := executeNebiusTool(context.Background(), toolCall("run_command", map[string]any{"command": "echo x > " + filepath.ToSlash(target)}), opts)
	if !o.IsErr || !strings.Contains(o.Output, "[uta sandbox]") {
		t.Errorf("a write outside the workspace: %q (error=%v)", o.Output, o.IsErr)
	}
	if _, err := os.Stat(target); err == nil {
		t.Error("the file was written")
	}
	if o.Sandbox != st.Backend {
		t.Errorf("recorded as %q, want %q", o.Sandbox, st.Backend)
	}

	o = executeNebiusTool(context.Background(), toolCall("run_command", map[string]any{
		"command": `echo made > made.txt && echo "${WORKER_NOTE:-none} ${WORKER_API_KEY:-none}"`}), opts)
	if o.IsErr || strings.TrimSpace(o.Output) != "kept none" {
		t.Errorf("a command in the workspace: %q (error=%v)", o.Output, o.IsErr)
	}
	if _, err := os.Stat(filepath.Join(work, "made.txt")); err != nil {
		t.Error("the workspace is not writable")
	}

	// An ordinary failure is not blamed on the sandbox.
	o = executeNebiusTool(context.Background(), toolCall("run_command", map[string]any{"command": "echo boom; exit 3"}), opts)
	if !o.IsErr || strings.Contains(o.Output, "[uta sandbox]") {
		t.Errorf("an ordinary failure: %q", o.Output)
	}

	// The model is told.
	var described bool
	for _, tool := range nebiusToolsFor(provider.RunOptions{Workdir: work, PreApproveTools: []string{"*"}}) {
		if tool.Function.Name == "run_command" {
			described = strings.Contains(tool.Function.Description, "sandbox")
		}
	}
	if !described {
		t.Error("the description of run_command does not mention the sandbox")
	}
	for _, tool := range DefaultNebiusTools() {
		if tool.Function.Name == "run_command" && strings.Contains(tool.Function.Description, "sandbox") {
			t.Error("the shared tool definitions were changed")
		}
	}
}

func TestRunCommandWithTheSandboxOff(t *testing.T) {
	work, outside := realDir(t), realDir(t)
	useSandbox(t, sandbox.Options{Mode: sandbox.ModeOff})
	target := filepath.Join(outside, "written")
	// Named from the working directory, with forward slashes: sh on Windows
	// takes the backslashes of a Windows path for its own.
	fromWork, err := filepath.Rel(work, target)
	if err != nil {
		t.Fatal(err)
	}
	o := executeNebiusTool(context.Background(), toolCall("run_command", map[string]any{"command": "echo x > " + filepath.ToSlash(fromWork)}), provider.RunOptions{Workdir: work})
	if o.IsErr || o.Sandbox != "" {
		t.Errorf("%q (error=%v, recorded as %q)", o.Output, o.IsErr, o.Sandbox)
	}
	if _, err := os.Stat(target); err != nil {
		entries, _ := os.ReadDir(outside)
		t.Errorf("with the sandbox off the command must run as before: %v\n  the command printed: %q\n  the directory holds %d entries", err, o.Output, len(entries))
	}
}

// Giving a model the tools of a working directory is the moment it becomes
// able to read the directory, so that is when uta says which files in it
// look like secrets.
func TestToolsForAModelNameSecretFiles(t *testing.T) {
	work := realDir(t)
	put(t, work, ".envrc", "export DEPLOY=1\n")
	put(t, work, "main.go", "package main\n")
	var warnings []string
	useSandbox(t, sandbox.Options{Warn: func(m string) { warnings = append(warnings, m) }})

	opts := provider.RunOptions{Workdir: work, Env: []string{OptAgentic + "=1"}}
	for range 3 {
		if len(withSandboxNote(DefaultNebiusTools(), opts)) == 0 {
			t.Fatal("no tools")
		}
	}
	var said []string
	for _, w := range warnings {
		if strings.Contains(w, "looks like a secret") {
			said = append(said, w)
		}
	}
	if len(said) != 1 || !strings.Contains(said[0], ".envrc") {
		t.Errorf("want one warning that names .envrc, got %q", warnings)
	}
}
