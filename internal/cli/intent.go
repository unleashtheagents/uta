package cli

import (
	"strings"
	"unicode"
)

// GoalIntent captures how a zero-flag natural-language goal (`uta "<goal>"`)
// should be routed through the coordinator:
//   - Direct: short single-step questions/explanations skip planner + synthesis
//     for a <2s single-worker response.
//   - AutoIsolate: mutating multi-step goals automatically isolate parallel
//     waves in git worktrees so changes merge back only after passing checks.
//   - Heterogeneous: multi-step goals route subtasks across specialist agent
//     providers whenever 2+ providers are available.
type GoalIntent struct {
	Direct        bool   `json:"direct"`
	AutoIsolate   bool   `json:"auto_isolate"`
	Heterogeneous bool   `json:"heterogeneous"`
	Reason        string `json:"reason"`
}

var mutatingIntentVerbs = map[string]bool{
	"add":          true,
	"adding":       true,
	"build":        true,
	"building":     true,
	"convert":      true,
	"converting":   true,
	"create":       true,
	"creating":     true,
	"delete":       true,
	"deleting":     true,
	"edit":         true,
	"editing":      true,
	"extract":      true,
	"extracting":   true,
	"fix":          true,
	"fixes":        true,
	"fixing":       true,
	"generate":     true,
	"generating":   true,
	"harden":       true,
	"hardening":    true,
	"implement":    true,
	"implementing": true,
	"migrate":      true,
	"migrating":    true,
	"modify":       true,
	"modifying":    true,
	"patch":        true,
	"patching":     true,
	"port":         true,
	"porting":      true,
	"refactor":     true,
	"refactoring":  true,
	"remove":       true,
	"removing":     true,
	"rename":       true,
	"renaming":     true,
	"replace":      true,
	"replacing":    true,
	"rewrite":      true,
	"rewriting":    true,
	"scaffold":     true,
	"scaffolding":  true,
	"update":       true,
	"updating":     true,
	"upgrade":      true,
	"upgrading":    true,
	"wire":         true,
	"wiring":       true,
	"write":        true,
	"writing":      true,
}

var multiStepIntentWords = map[string]bool{
	"across":          true,
	"audit":           true,
	"auditing":        true,
	"benchmark":       true,
	"benchmarks":      true,
	"codebase":        true,
	"comprehensive":   true,
	"council":         true,
	"dag":             true,
	"diagnose":        true,
	"e2e":             true,
	"entire":          true,
	"every":           true,
	"fanout":          true,
	"hunt":            true,
	"investigate":     true,
	"multi":           true,
	"orchestrate":     true,
	"parallel":        true,
	"review":          true,
	"scan":            true,
	"security":        true,
	"subtask":         true,
	"subtasks":        true,
	"vulnerabilities": true,
	"vulnerability":   true,
	"whole":           true,
}

var multiStepIntentPhrases = []string{
	"all files",
	"all modules",
	"all packages",
	"all tests",
	"and then",
	"bug hunt",
	"end-to-end",
	"fan-out",
	"multi-agent",
	"multi-file",
	"multi-step",
	"pr review",
	"pull request",
	"race condition",
	"race conditions",
	"regression test",
	"regression tests",
	"step by step",
	"table test",
	"table tests",
	"test coverage",
	"test suite",
	"tests for",
	"unit test",
	"unit tests",
}

var pureQuestionPrefixes = []string{
	"what ",
	"why ",
	"how ",
	"where ",
	"when ",
	"which ",
	"who ",
}

// ClassifyGoalIntent analyzes a natural-language goal and decides whether to
// dispatch a zero-overhead single-step Direct turn (<2s) or unleash the full
// Repo-Aware DAG Director (with AutoIsolate for mutating tasks and
// Heterogeneous specialist routing when 2+ providers are available).
func ClassifyGoalIntent(goal string, availableProviders int) GoalIntent {
	trimmed := strings.TrimSpace(goal)
	if trimmed == "" {
		return GoalIntent{
			Direct: true,
			Reason: "empty goal defaults to direct turn",
		}
	}

	low := strings.ToLower(trimmed)
	words := tokenizeIntentWords(low)
	hasNewline := strings.Contains(trimmed, "\n")

	isPureReadQuestion := false
	if strings.HasSuffix(trimmed, "?") && !hasNewline && len(words) <= 14 {
		for _, pfx := range pureQuestionPrefixes {
			if strings.HasPrefix(low, pfx) && !containsConjoinedAction(low) {
				isPureReadQuestion = true
				break
			}
		}
	}

	hasMutation := false
	if !isPureReadQuestion {
		for _, w := range words {
			if mutatingIntentVerbs[w] {
				hasMutation = true
				break
			}
		}
	}

	hasMultiStep := hasNewline || len(words) > 14
	if !hasMultiStep && !isPureReadQuestion {
		for _, w := range words {
			if multiStepIntentWords[w] {
				hasMultiStep = true
				break
			}
		}
	}
	if !hasMultiStep && !isPureReadQuestion {
		for _, phrase := range multiStepIntentPhrases {
			if strings.Contains(low, phrase) {
				hasMultiStep = true
				break
			}
		}
	}

	if !hasMutation && !hasMultiStep {
		return GoalIntent{
			Direct:        true,
			AutoIsolate:   false,
			Heterogeneous: false,
			Reason:        "short single-step question/explanation -> <2s direct worker turn",
		}
	}

	hetero := availableProviders >= 2
	switch {
	case hasMutation && hetero:
		return GoalIntent{
			Direct:        false,
			AutoIsolate:   true,
			Heterogeneous: true,
			Reason:        "mutating engineering goal -> repo-aware DAG + auto-isolated worktrees + heterogeneous specialists",
		}
	case hasMutation:
		return GoalIntent{
			Direct:        false,
			AutoIsolate:   true,
			Heterogeneous: false,
			Reason:        "mutating engineering goal -> repo-aware DAG + auto-isolated worktrees",
		}
	case hetero:
		return GoalIntent{
			Direct:        false,
			AutoIsolate:   false,
			Heterogeneous: true,
			Reason:        "multi-step repo analysis/audit goal -> repo-aware DAG + heterogeneous specialists",
		}
	default:
		return GoalIntent{
			Direct:        false,
			AutoIsolate:   false,
			Heterogeneous: false,
			Reason:        "multi-step repo analysis/audit goal -> repo-aware DAG",
		}
	}
}

func containsConjoinedAction(low string) bool {
	idx := strings.Index(low, " and ")
	if idx < 0 {
		return false
	}
	after := tokenizeIntentWords(low[idx+5:])
	if len(after) == 0 {
		return false
	}
	return mutatingIntentVerbs[after[0]] || multiStepIntentWords[after[0]]
}

func tokenizeIntentWords(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
}

// LooksLikeNaturalLanguageGoal reports whether CLI positional arguments passed
// to the root `uta` command represent a multi-word natural-language goal (e.g.
// `uta "add unit tests for internal/paths"` or `uta explain @README.md`) rather
// than a known subcommand, flag, or single-word subcommand typo (`uta doctr`).
func LooksLikeNaturalLanguageGoal(args []string, knownSubcommands []string) bool {
	if len(args) == 0 {
		return false
	}
	first := strings.TrimSpace(args[0])
	if first == "" || strings.HasPrefix(first, "-") {
		return false
	}
	for _, sub := range knownSubcommands {
		if first == strings.TrimSpace(sub) {
			return false
		}
	}
	if len(args) == 1 {
		return len(strings.Fields(first)) >= 2
	}
	totalWords := 0
	for _, a := range args {
		totalWords += len(strings.Fields(a))
	}
	return totalWords >= 2
}
