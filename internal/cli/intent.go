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

// commonSubcommandAliases maps frequent CLI aliases and high-signal typos
// (including edit distance > 2, such as `worktrees` -> `workspaces` or
// `mcp`/`web` -> `serve`) to their canonical registered root subcommand.
// Entries only take effect when the target exists in knownSubcommands.
var commonSubcommandAliases = map[string]string{
	"worktrees":  "workspaces",
	"worktree":   "workspaces",
	"wt":         "workspaces",
	"sesions":    "sessions",
	"sessons":    "sessions",
	"session":    "sessions",
	"prr":        "pr",
	"prs":        "pr",
	"demoo":      "demo",
	"mcp":        "serve",
	"web":        "serve",
	"server":     "serve",
	"provider":   "providers",
	"skill":      "skills",
	"limit":      "limits",
	"permission": "permissions",
	"perms":      "permissions",
	"perm":       "permissions",
	"idea":       "ideas",
	"threads":    "thread",
	"modes":      "mode",
	"vibes":      "vibe",
	"issues":     "issue",
	"missions":   "mission",
	"projects":   "project",
	"dashboard":  "dash",
}

// naturalLanguageStarterWords lists common English words that frequently
// start unquoted natural-language goals (`uta explain ...`, `uta show ...`,
// `uta fix ...`, `uta rename ...`) and must never be misclassified as fuzzy
// typos of short CLI subcommands.
var naturalLanguageStarterWords = map[string]bool{
	"analyze": true, "are": true, "auto": true, "bash": true, "both": true,
	"can": true, "check": true, "clean": true, "close": true, "code": true,
	"compare": true, "configure": true, "could": true, "data": true,
	"debug": true, "deploy": true, "describe": true, "diagnose": true,
	"do": true, "document": true, "does": true, "dump": true, "even": true,
	"ever": true, "explain": true, "fast": true, "file": true, "find": true,
	"give": true, "hash": true, "head": true, "how": true, "hunt": true,
	"inspect": true, "install": true, "into": true, "investigate": true,
	"is": true, "keep": true, "last": true, "line": true, "list": true,
	"live": true, "make": true, "measure": true, "merge": true, "more": true,
	"move": true, "need": true, "node": true, "open": true, "parse": true,
	"pass": true, "path": true, "please": true, "print": true, "profile": true,
	"pull": true, "push": true, "read": true, "real": true, "report": true,
	"review": true, "save": true, "scan": true, "search": true, "send": true,
	"share": true, "short": true, "should": true, "show": true, "solve": true,
	"sort": true, "split": true, "state": true, "step": true, "stop": true,
	"summarize": true, "sync": true, "task": true, "tell": true, "test": true,
	"time": true, "trace": true, "unit": true, "validate": true, "verify": true,
	"view": true, "was": true, "were": true, "what": true, "when": true,
	"where": true, "which": true, "who": true, "why": true, "will": true,
	"with": true, "would": true,
}

// SuggestSubcommandTypo checks whether token looks like a mistyped or aliased
// root subcommand (via commonSubcommandAliases or length-aware
// Damerau-Levenshtein distance <= 2 against knownSubcommands) rather than an
// ordinary natural-language opening word.
func SuggestSubcommandTypo(token string, knownSubcommands []string) (string, bool) {
	tok := strings.ToLower(strings.TrimSpace(token))
	if tok == "" || strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "@") ||
		strings.HasPrefix(tok, ".") || strings.ContainsAny(tok, " \t\n/") {
		return "", false
	}

	knownSet := make(map[string]bool, len(knownSubcommands))
	candidates := make([]string, 0, len(knownSubcommands))
	for _, raw := range knownSubcommands {
		sub := strings.ToLower(strings.TrimSpace(raw))
		if sub == "" || strings.HasPrefix(sub, "__") || knownSet[sub] {
			continue
		}
		knownSet[sub] = true
		candidates = append(candidates, sub)
	}
	if knownSet[tok] {
		return "", false
	}
	if target, ok := commonSubcommandAliases[tok]; ok && knownSet[target] {
		return target, true
	}
	if len(tok) < 2 || mutatingIntentVerbs[tok] || naturalLanguageStarterWords[tok] {
		return "", false
	}

	best := ""
	bestDist := 3
	for _, sub := range candidates {
		maxDist := 2
		if len(sub) <= 4 {
			maxDist = 1
		}
		if len(sub) <= 2 && len(tok) == 2 {
			// For 2-letter subcommands (`pr`, `ws`, `qs`), only treat a 2-letter
			// token as a typo when it is an exact transposition (e.g. `rp` -> `pr`),
			// avoiding false positives on common 2-letter words like `or`/`as`/`us`.
			if tok[0] != sub[1] || tok[1] != sub[0] {
				continue
			}
		}
		d := damerauLevenshtein(tok, sub)
		if d == 0 || d > maxDist {
			continue
		}
		if betterTypoCandidate(tok, sub, d, best, bestDist) {
			best = sub
			bestDist = d
		}
	}
	return best, best != ""
}

func betterTypoCandidate(tok, cand string, dist int, best string, bestDist int) bool {
	if best == "" || dist < bestDist {
		return true
	}
	if dist > bestDist {
		return false
	}
	candSamePrefix := len(tok) > 0 && len(cand) > 0 && tok[0] == cand[0]
	bestSamePrefix := len(tok) > 0 && len(best) > 0 && tok[0] == best[0]
	if candSamePrefix != bestSamePrefix {
		return candSamePrefix
	}
	candLenDiff := len(cand) - len(tok)
	if candLenDiff < 0 {
		candLenDiff = -candLenDiff
	}
	bestLenDiff := len(best) - len(tok)
	if bestLenDiff < 0 {
		bestLenDiff = -bestLenDiff
	}
	if candLenDiff != bestLenDiff {
		return candLenDiff < bestLenDiff
	}
	return cand < best
}

// damerauLevenshtein computes the optimal string alignment distance between a
// and b (insertions, deletions, substitutions, and adjacent transpositions
// each cost 1).
func damerauLevenshtein(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	d := make([][]int, la+1)
	for i := range d {
		d[i] = make([]int, lb+1)
		d[i][0] = i
	}
	for j := 0; j <= lb; j++ {
		d[0][j] = j
	}
	for i := 1; i <= la; i++ {
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			v := d[i-1][j] + 1 // deletion
			if ins := d[i][j-1] + 1; ins < v {
				v = ins
			}
			if sub := d[i-1][j-1] + cost; sub < v {
				v = sub
			}
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				if tr := d[i-2][j-2] + 1; tr < v {
					v = tr
				}
			}
			d[i][j] = v
		}
	}
	return d[la][lb]
}

// LooksLikeNaturalLanguageGoal reports whether CLI positional arguments passed
// to the root `uta` command represent a multi-word natural-language goal (e.g.
// `uta "add unit tests for internal/paths"` or `uta explain @README.md`) rather
// than a known subcommand, flag, single-word typo (`uta doctr`), or probable
// multi-word subcommand typo (`uta sesions list`, `uta worktrees list`,
// `uta prr 123`).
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
	if _, isTypo := SuggestSubcommandTypo(first, knownSubcommands); isTypo {
		return false
	}
	totalWords := 0
	for _, a := range args {
		totalWords += len(strings.Fields(a))
	}
	return totalWords >= 2
}
