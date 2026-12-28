package cli

import (
	"strings"
	"testing"
)

func TestClassifyGoalIntent(t *testing.T) {
	cases := []struct {
		name      string
		goal      string
		providers int
		direct    bool
		isolate   bool
		hetero    bool
	}{
		{
			name:      "short repo explanation goes direct",
			goal:      "explain this repo",
			providers: 3,
			direct:    true,
			isolate:   false,
			hetero:    false,
		},
		{
			name:      "short file ref explanation goes direct",
			goal:      "explain @README.md",
			providers: 2,
			direct:    true,
			isolate:   false,
			hetero:    false,
		},
		{
			name:      "short architecture explanation goes direct",
			goal:      "explain the architecture of this repo",
			providers: 2,
			direct:    true,
			isolate:   false,
			hetero:    false,
		},
		{
			name:      "pure read-only question mentioning build noun stays direct",
			goal:      "how does the build work?",
			providers: 2,
			direct:    true,
			isolate:   false,
			hetero:    false,
		},
		{
			name:      "substring address does not falsely trigger add verb",
			goal:      "what is the server bind address?",
			providers: 2,
			direct:    true,
			isolate:   false,
			hetero:    false,
		},
		{
			name:      "explain and audit routes to DAG without worktree isolation",
			goal:      "explain and audit this repo",
			providers: 3,
			direct:    false,
			isolate:   false,
			hetero:    true,
		},
		{
			name:      "security audit with single provider disables heterogeneous",
			goal:      "audit all packages for security vulnerabilities",
			providers: 1,
			direct:    false,
			isolate:   false,
			hetero:    false,
		},
		{
			name:      "add unit tests enables DAG, auto-isolate, and heterogeneous",
			goal:      "add unit tests for internal/paths",
			providers: 2,
			direct:    false,
			isolate:   true,
			hetero:    true,
		},
		{
			name:      "implement and write with 1 provider enables auto-isolate only",
			goal:      "implement rate limiting and write regression tests",
			providers: 1,
			direct:    false,
			isolate:   true,
			hetero:    false,
		},
		{
			name:      "refactor and fix enables DAG, auto-isolate, and heterogeneous",
			goal:      "refactor internal/cli and fix race conditions",
			providers: 4,
			direct:    false,
			isolate:   true,
			hetero:    true,
		},
		{
			name:      "migrate enables DAG and auto-isolate",
			goal:      "migrate workflow loader to version 2",
			providers: 2,
			direct:    false,
			isolate:   true,
			hetero:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyGoalIntent(tc.goal, tc.providers)
			if got.Direct != tc.direct {
				t.Errorf("ClassifyGoalIntent(%q, %d).Direct = %v, want %v (reason: %s)",
					tc.goal, tc.providers, got.Direct, tc.direct, got.Reason)
			}
			if got.AutoIsolate != tc.isolate {
				t.Errorf("ClassifyGoalIntent(%q, %d).AutoIsolate = %v, want %v (reason: %s)",
					tc.goal, tc.providers, got.AutoIsolate, tc.isolate, got.Reason)
			}
			if got.Heterogeneous != tc.hetero {
				t.Errorf("ClassifyGoalIntent(%q, %d).Heterogeneous = %v, want %v (reason: %s)",
					tc.goal, tc.providers, got.Heterogeneous, tc.hetero, got.Reason)
			}
			if got.Reason == "" {
				t.Errorf("ClassifyGoalIntent(%q, %d).Reason is empty", tc.goal, tc.providers)
			}
		})
	}
}

func TestLooksLikeNaturalLanguageGoal(t *testing.T) {
	known := []string{
		"run", "doctor", "sessions", "workspaces", "workspace", "ws",
		"pr", "demo", "serve", "quickstart", "qs", "start",
		"templates", "template", "recipes", "mode", "ctx", "resume",
		"replay", "shadow", "init", "help", "completion",
	}

	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"empty args", nil, false},
		{"blank single arg", []string{"   "}, false},
		{"flag arg", []string{"--help"}, false},
		{"short flag with words", []string{"-g", "explain this repo"}, false},
		{"known single subcommand", []string{"doctor"}, false},
		{"known subcommand with args", []string{"run", "explain", "this"}, false},
		{"known alias with args", []string{"recipes", "show", "pr-review"}, false},
		{"single-word typo doctr must stay Cobra unknown command", []string{"doctr"}, false},
		{"single-word typo sessons must stay Cobra unknown command", []string{"sessons"}, false},
		{"single-word hyphenated unknown cmd", []string{"nonexistent-cmd"}, false},
		// Multi-word subcommand typos & aliases must NOT silently launch LLM agents.
		{"multi-word typo sesions list", []string{"sesions", "list"}, false},
		{"multi-word typo sessinos list", []string{"sessinos", "list"}, false},
		{"multi-word alias worktrees list", []string{"worktrees", "list"}, false},
		{"multi-word typo workspces list", []string{"workspces", "list"}, false},
		{"multi-word typo prr 123", []string{"prr", "123"}, false},
		{"multi-word typo demoo fast", []string{"demoo", "fast"}, false},
		{"multi-word alias mcp start", []string{"mcp", "start"}, false},
		{"multi-word alias web open", []string{"web", "open"}, false},
		{"multi-word typo runs now", []string{"runs", "now"}, false},
		// Genuine natural-language goals must still route cleanly.
		{"single quoted multi-word goal", []string{"add unit tests for internal/paths"}, true},
		{"single quoted fix goal", []string{"fix auth retry bug"}, true},
		{"single quoted two-word goal", []string{"explain @README.md"}, true},
		{"unquoted fix goal does not collide with ctx", []string{"fix", "auth", "retry", "bug"}, true},
		{"unquoted explain goal", []string{"explain", "how", "ledger", "works"}, true},
		{"unquoted add unit tests goal", []string{"add", "unit", "tests", "for", "parser"}, true},
		{"unquoted rename goal does not collide with resume", []string{"rename", "foo", "to", "bar"}, true},
		{"unquoted replace goal does not collide with replay", []string{"replace", "old", "with", "new"}, true},
		{"unquoted show goal does not collide with shadow", []string{"show", "how", "auth", "works"}, true},
		{"unquoted edit goal does not collide with init", []string{"edit", "main.go", "to", "log", "errors"}, true},
		{"unquoted make goal does not collide with mode", []string{"make", "tests", "pass"}, true},
		{"unquoted multi-arg goal", []string{"explain", "the", "architecture", "of", "this", "repo"}, true},
		{"unquoted two-arg file ref goal", []string{"explain", "@README.md"}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := LooksLikeNaturalLanguageGoal(tc.args, known); got != tc.want {
				t.Errorf("LooksLikeNaturalLanguageGoal(%q) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

func TestRootCmd_MultiWordSubcommandTyposRejectedWithSuggestions(t *testing.T) {
	utaHome, _ := setupIsolatedCLIEnv(t)
	// Install a fake provider so if any typo accidentally routed to an LLM agent,
	// it would succeed instead of failing with unknown command.
	installFakeCLIProvider(t, utaHome, "guardmock", "#!/bin/sh\necho 'UNEXPECTED_AGENT_RUN'\n")

	typos := []struct {
		name    string
		args    []string
		wantCmd string
		suggest string
	}{
		{"sesions list", []string{"sesions", "list"}, "sesions", "sessions"},
		{"worktrees list", []string{"worktrees", "list"}, "worktrees", "workspaces"},
		{"prr 123", []string{"prr", "123"}, "prr", "pr"},
		{"demoo fast", []string{"demoo", "fast"}, "demoo", "demo"},
		{"mcp start", []string{"mcp", "start"}, "mcp", "serve"},
		{"web open", []string{"web", "open"}, "web", "serve"},
		{"workspces list", []string{"workspces", "list"}, "workspces", "workspaces"},
	}

	for _, tc := range typos {
		t.Run(tc.name, func(t *testing.T) {
			stdout, _, err := execRootCmd(t, "", tc.args...)
			if err == nil {
				t.Fatalf("uta %v: expected unknown command error, got nil (stdout=%q)", tc.args, stdout)
			}
			if strings.Contains(stdout, "UNEXPECTED_AGENT_RUN") {
				t.Fatalf("uta %v silently launched an LLM agent!", tc.args)
			}
			msg := err.Error()
			if !strings.Contains(msg, `unknown command "`+tc.wantCmd+`" for "uta"`) {
				t.Errorf("error = %q, want unknown command message for %q", msg, tc.wantCmd)
			}
			if !strings.Contains(msg, "Did you mean") || !strings.Contains(msg, tc.suggest) {
				t.Errorf("error = %q, want Did you mean suggestion %q", msg, tc.suggest)
			}
		})
	}

	// Verify genuine NL goals still execute cleanly against the mock provider.
	for _, args := range [][]string{
		{"fix auth retry bug"},
		{"explain", "how", "ledger", "works"},
		{"add", "unit", "tests", "for", "parser"},
	} {
		stdout, stderr, err := execRootCmd(t, "", append(args, "--direct")...)
		if err != nil {
			t.Fatalf("genuine NL goal %v failed: %v\nstderr:\n%s", args, err, stderr)
		}
		if !strings.Contains(stdout, "UNEXPECTED_AGENT_RUN") {
			t.Errorf("genuine NL goal %v did not reach provider: stdout=%q", args, stdout)
		}
	}
}
