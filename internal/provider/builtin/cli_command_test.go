package builtin

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/sandbox"
)

// Without a sandbox, and for a provider the rules say nothing about, the
// command is the one uta ran before the sandbox existed.
func TestCLICommandAsBefore(t *testing.T) {
	work := realDir(t)
	sandbox.SetCurrent(nil)
	ctx := context.Background()

	c, err := cliCommand(ctx, "claude", "/bin/echo", []string{"-p", "x"}, provider.RunOptions{Workdir: work, Env: []string{"B=2", "A=3"}}, "A=1")
	if err != nil {
		t.Fatal(err)
	}
	if c.Path != "/bin/echo" || strings.Join(c.Args, " ") != "/bin/echo -p x" || c.Dir != work || c.Label() != "" {
		t.Errorf("path=%s args=%v dir=%s label=%q", c.Path, c.Args, c.Dir, c.Label())
	}
	// The provider's own variables come first, so the caller's decide.
	n := len(c.Env)
	if n < 3 || strings.Join(c.Env[n-3:], " ") != "A=1 B=2 A=3" {
		t.Errorf("the environment ends with %v", c.Env[max(0, n-3):])
	}
	// Nothing to add: the environment of this process, as it is.
	c, err = cliCommand(ctx, "claude", "/bin/echo", nil, provider.RunOptions{})
	if err != nil || c.Env != nil || c.Dir != "" {
		t.Errorf("env=%v dir=%q err=%v", c.Env, c.Dir, err)
	}

	useSandbox(t, sandbox.Options{})
	c, err = cliCommand(ctx, "no-such-provider", "/bin/echo", nil, provider.RunOptions{Workdir: work, Env: []string{"B=2"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if c.Path != "/bin/echo" || c.Confined != "" || c.Label() != "unconfined" {
		t.Errorf("a provider without a section: path=%s confined=%q label=%q", c.Path, c.Confined, c.Label())
	}
}

// With a section for the provider, its CLI is confined, and the record of
// the run says by what.
func TestCLICommandIsConfinedByItsSection(t *testing.T) {
	t.Setenv("UTA_TRUST_REPO", "1")
	work := realDir(t)
	put(t, work, ".uta/sandbox.yaml", "providers:\n  mycli:\n    env: {keep: [MYCLI_API_KEY]}\n")
	t.Setenv("MYCLI_API_KEY", "k")
	t.Setenv("OTHER_API_KEY", "o")
	sb := useSandbox(t, sandbox.Options{})
	st, err := sb.StatusFor("mycli", work, nil)
	if err != nil || st.NoRules {
		t.Fatalf("status = %+v, %v", st, err)
	}

	c, err := cliCommand(context.Background(), "mycli", "/bin/echo", []string{"hi"}, provider.RunOptions{Workdir: work})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	env := strings.Join(c.Env, "\n")
	if !strings.Contains(env, "MYCLI_API_KEY=k") || strings.Contains(env, "OTHER_API_KEY") {
		t.Errorf("the CLI keeps its own key and no other: has own=%v has other=%v", strings.Contains(env, "MYCLI_API_KEY=k"), strings.Contains(env, "OTHER_API_KEY"))
	}
	want := "unconfined" // the system has nothing to confine with
	if st.Confined {
		want = st.Backend
	}
	if c.Label() != want {
		t.Errorf("label = %q, want %q", c.Label(), want)
	}
	if st.Confined && filepath.Base(c.Path) == "echo" {
		t.Errorf("the command is not wrapped: %s", c.Path)
	}

	// Required, and the provider has no section: refused, by name.
	strict := useSandbox(t, sandbox.Options{Mode: sandbox.ModeRequire})
	_ = strict
	if _, err := cliCommand(context.Background(), "other", "/bin/echo", nil, provider.RunOptions{Workdir: work}); err == nil || !strings.Contains(err.Error(), "other:") || !strings.Contains(err.Error(), "required") {
		t.Errorf("require must refuse a provider without a section, got %v", err)
	}
}
