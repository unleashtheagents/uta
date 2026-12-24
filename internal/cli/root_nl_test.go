package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRootCmd_SingleWordTyposKeepCobraUnknownCommandSuggestions(t *testing.T) {
	setupIsolatedCLIEnv(t)

	typos := []struct {
		arg     string
		suggest string
	}{
		{"doctr", "doctor"},
		{"sessons", "sessions"},
		{"quickstrt", "quickstart"},
		{"templats", "templates"},
	}

	for _, tc := range typos {
		t.Run(tc.arg, func(t *testing.T) {
			_, _, err := execRootCmd(t, "", tc.arg)
			if err == nil {
				t.Fatalf("uta %s: expected unknown command error, got nil", tc.arg)
			}
			msg := err.Error()
			if !strings.Contains(msg, `unknown command "`+tc.arg+`" for "uta"`) {
				t.Errorf("error = %q, want Cobra unknown command message", msg)
			}
			if !strings.Contains(msg, tc.suggest) {
				t.Errorf("error = %q, want Did you mean suggestion %q", msg, tc.suggest)
			}
		})
	}
}

func TestRootCmd_NaturalLanguageDirectGoalAndFileRefAttachment(t *testing.T) {
	utaHome, workdir := setupIsolatedCLIEnv(t)
	if err := os.WriteFile(filepath.Join(workdir, "README.md"), []byte("MARKER_WAVE3_README_BODY\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	// Echo back whether the attached README content arrived in the prompt.
	script := `#!/bin/sh
case "$*" in
  *MARKER_WAVE3_README_BODY*) echo "DIRECT_OK_WITH_README" ;;
  *) echo "DIRECT_MISSING_README: $*" ;;
esac
`
	installFakeCLIProvider(t, utaHome, "fastmock", script)

	// Unquoted multi-word natural-language goal with @README.md file attachment.
	out, errOut, err := execRootCmd(t, "", "explain", "@README.md")
	if err != nil {
		t.Fatalf("uta explain @README.md failed: %v\nstderr:\n%s", err, errOut)
	}
	if !strings.Contains(out, "DIRECT_OK_WITH_README") {
		t.Errorf("stdout = %q, want DIRECT_OK_WITH_README", out)
	}
	if !strings.Contains(errOut, "direct") {
		t.Errorf("stderr = %q, want direct intent note", errOut)
	}
	if !strings.Contains(errOut, "attached README.md") {
		t.Errorf("stderr = %q, want attached README.md confirmation", errOut)
	}

	// Verify session was persisted in SQLite store with single "direct" subtask.
	app, err := newApp(context.Background())
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer app.Close()
	sessions, err := app.Store.ListSessions(5, 0, "")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessions = (%d, %v), want 1 session", len(sessions), err)
	}
	subs, err := app.Store.SubtaskListBySession(sessions[0].ID, 10, 0)
	if err != nil || len(subs) != 1 || subs[0].SpecID != "direct" {
		t.Errorf("subtasks = %+v (err=%v), want 1 direct subtask", subs, err)
	}
}

func TestRootCmd_NaturalLanguageMultiStepGoalUnleashesHeterogeneousDAG(t *testing.T) {
	utaHome, _ := setupIsolatedCLIEnv(t)

	// Planner returns a 2-subtask DAG assigning alpha + beta, workers answer,
	// synthesizer merges.
	providerScript := `#!/bin/sh
case "$*" in
  *"Return ONLY a JSON object"*|*"subtasks"*)
    cat <<'EOF'
{"strategy":"dag","subtasks":[{"id":"s1","title":"Map target package","prompt":"inspect target","worker":"alpha"},{"id":"s2","title":"Verify edge cases","prompt":"verify target","worker":"beta","needs":["s1"]}]}
EOF
    ;;
  *"inspect target"*)
    echo "ALPHA_SCOUT_DONE"
    ;;
  *"verify target"*)
    echo "BETA_VERIFY_DONE"
    ;;
  *)
    echo "SYNTHESIZED_MULTI_AGENT_RESULT"
    ;;
esac
`
	installFakeCLIProvider(t, utaHome, "alpha", providerScript)
	installFakeCLIProvider(t, utaHome, "beta", providerScript)

	out, errOut, err := execRootCmd(t, "", "explain and audit this repo", "-y")
	if err != nil {
		t.Fatalf("uta \"explain and audit this repo\" failed: %v\nstderr:\n%s", err, errOut)
	}
	if !strings.Contains(errOut, "heterogeneous") {
		t.Errorf("stderr missing heterogeneous intent confirmation:\n%s", errOut)
	}
	if !strings.Contains(out, "SYNTHESIZED_MULTI_AGENT_RESULT") {
		t.Errorf("stdout = %q, want SYNTHESIZED_MULTI_AGENT_RESULT", out)
	}
}

func TestRootCmd_NaturalLanguageZeroProvidersExitsCode3WithDemoTip(t *testing.T) {
	setupIsolatedCLIEnv(t)

	_, errOut, err := execRootCmd(t, "", "explain this repo")
	if err == nil {
		t.Fatal("expected error with 0 providers, got nil")
	}
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 3 {
		t.Errorf("err = %v, want exitError{code: 3}", err)
	}
	if !strings.Contains(errOut, "uta demo") || !strings.Contains(errOut, "uta quickstart") {
		t.Errorf("stderr missing demo/quickstart tip:\n%s", errOut)
	}
}

func TestRootCmd_GroupsIncludeQuickstartAndTemplates(t *testing.T) {
	root := NewRootCmd()
	qs := findCobraSubcommand(root, "quickstart")
	if qs == nil || qs.GroupID != "start" {
		t.Errorf("quickstart command = %v (group=%v), want registered in 'start'", qs, func() string {
			if qs == nil {
				return ""
			}
			return qs.GroupID
		}())
	}
	tp := findCobraSubcommand(root, "templates")
	if tp == nil || tp.GroupID != "workspace" {
		t.Errorf("templates command = %v (group=%v), want registered in 'workspace'", tp, func() string {
			if tp == nil {
				return ""
			}
			return tp.GroupID
		}())
	}
}
