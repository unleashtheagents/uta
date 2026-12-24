package cli

import "testing"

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
	known := []string{"run", "doctor", "sessions", "quickstart", "templates", "template", "recipes", "help", "completion"}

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
		{"single quoted multi-word goal", []string{"add unit tests for internal/paths"}, true},
		{"single quoted two-word goal", []string{"explain @README.md"}, true},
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
