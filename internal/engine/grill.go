package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/unleashtheagents/uta/internal/provider"
)

const (
	// DefaultGrillQuestions is the default number of clarifying questions
	// generated during a pre-flight requirements interview.
	DefaultGrillQuestions = 4
	// MinGrillQuestions and MaxGrillQuestions bound GrillRequest.MaxQuestions.
	MinGrillQuestions = 1
	MaxGrillQuestions = 7

	defaultGrillContextBudgetTokens = 4000
	defaultGrillTimeout             = 3 * time.Minute
	defaultGrillMaxSubtasks         = 6
	maxPlanSlugLen                  = 64
)

// ErrInvalidPlanSlug is returned when a plan artifact slug is empty, malformed,
// or attempts directory traversal (e.g. "../", "/", "\").
var ErrInvalidPlanSlug = errors.New("invalid plan slug")

// ErrPlanArtifactUnparseable is returned when a Markdown plan artifact cannot
// be parsed into a usable PlanArtifact.
var ErrPlanArtifactUnparseable = errors.New("plan artifact unparseable")

// GrillRequest configures an adversarial pre-flight requirements interview
// and subsequent plan artifact synthesis. Both phases inspect RepoDir strictly
// read-only via BuildRepoMap.
type GrillRequest struct {
	Goal                string
	RepoDir             string
	PlannerWorker       string
	MaxQuestions        int                // default 4, clamped to 1..7
	ContextBudgetTokens int                // optional token budget for repo map context (default 4000)
	Timeout             time.Duration      // optional per-call planner timeout (default 3m)
	Env                 []string           // optional env vars forwarded to the planner provider
	MaxSubtasks         int                // optional subtask cap for SynthesizePlanArtifact (default 6)
	Specialists         []WorkerSpecialist // optional specialist roster for heterogeneous casting
}

// GrillQuestion is one high-signal clarifying question generated before plan
// execution. Recommended is always placed first in Options.
type GrillQuestion struct {
	ID          string   `json:"id"`
	Question    string   `json:"question"`
	Rationale   string   `json:"rationale,omitempty"`
	Recommended string   `json:"recommended"`
	Options     []string `json:"options"`
}

// GrillAnswer records the operator's answer to a GrillQuestion.
type GrillAnswer struct {
	QuestionID  string `json:"question_id"`
	Question    string `json:"question"`
	Answer      string `json:"answer"`
	UsedDefault bool   `json:"used_default,omitempty"`
}

// PlanArtifact is a versionable, human-reviewable specification and DAG plan
// saved under .uta/plans/<slug>.md and executable via `uta run --plan-file`.
type PlanArtifact struct {
	Slug               string        `json:"slug"`
	Goal               string        `json:"goal"`
	CreatedAt          time.Time     `json:"created_at"`
	RepoDir            string        `json:"repo_dir,omitempty"`
	PlannerWorker      string        `json:"planner_worker,omitempty"`
	Summary            string        `json:"summary,omitempty"`
	Questions          []GrillAnswer `json:"questions,omitempty"`
	Constraints        []string      `json:"constraints,omitempty"`
	AcceptanceCriteria []string      `json:"acceptance_criteria,omitempty"`
	Subtasks           []SubtaskSpec `json:"subtasks"`
	VerifyCommands     []string      `json:"verify_commands,omitempty"`
}

// PlanArtifactSummary describes one saved .uta/plans/*.md artifact for listings.
type PlanArtifactSummary struct {
	Slug         string    `json:"slug"`
	Goal         string    `json:"goal"`
	Summary      string    `json:"summary,omitempty"`
	Path         string    `json:"path"`
	SubtaskCount int       `json:"subtask_count"`
	CreatedAt    time.Time `json:"created_at"`
}

// grillReadOnlyDeniedTools blocks every mutating or shell-execution tool while
// running pre-flight interview and plan synthesis calls.
var grillReadOnlyDeniedTools = []string{
	"Write", "Edit", "MultiEdit", "NotebookEdit", "Bash",
	"write_file", "edit_file", "delete_file", "run_command", "apply_patch",
}

// readOnlyGrillToolGate is a defensive ToolGate attached to grill planner calls
// so native-tool providers can never mutate the repository during interviewing.
type readOnlyGrillToolGate struct{}

func (readOnlyGrillToolGate) Check(_ context.Context, req provider.ToolRequest) (provider.ToolDecision, error) {
	switch strings.ToLower(strings.TrimSpace(req.Tool)) {
	case "read_file", "list_dir", "search_files", "glob", "read", "grep", "ls":
		return provider.ToolDecision{Allow: true, Reason: "read-only pre-flight inspection", Source: "policy"}, nil
	default:
		return provider.ToolDecision{
			Allow:  false,
			Reason: "pre-flight interview is strictly read-only; mutations are forbidden",
			Source: "policy",
		}, nil
	}
}

func (readOnlyGrillToolGate) After(_ context.Context, _ provider.ToolRequest, _ string, _ bool) string {
	return ""
}

func normalizeGrillMaxQuestions(n int) int {
	if n <= 0 {
		return DefaultGrillQuestions
	}
	if n < MinGrillQuestions {
		return MinGrillQuestions
	}
	if n > MaxGrillQuestions {
		return MaxGrillQuestions
	}
	return n
}

func buildGrillRepoMap(repoDir string, contextBudgetTokens int) (RepoMap, string) {
	budgetTokens := contextBudgetTokens
	if budgetTokens <= 0 {
		budgetTokens = defaultGrillContextBudgetTokens
	}
	maxEntries := 100
	if budgetTokens < 1000 {
		maxEntries = 40
	} else if budgetTokens < 2000 {
		maxEntries = 70
	}
	rm := BuildRepoMap(repoDir, maxEntries)
	rendered := rm.Render()
	// Approximate 4 chars per token; keep repo context inside budget.
	maxChars := budgetTokens * 4
	if maxChars > 0 && len(rendered) > maxChars {
		rendered = TruncateWithMarker(rendered, maxChars, "\n... [repo map truncated to context budget]\n")
	}
	return rm, rendered
}

func (s *Supervisor) resolveGrillPlanner(req GrillRequest) (provider.AgentProvider, error) {
	if s == nil || s.deps.Registry == nil {
		return nil, errors.New("supervisor registry is not configured")
	}
	if strings.TrimSpace(req.Goal) == "" {
		return nil, errors.New("goal is empty")
	}
	worker := strings.TrimSpace(req.PlannerWorker)
	if worker == "" {
		return nil, errors.New("planner worker is required")
	}
	prov, ok := s.deps.Registry.Get(worker)
	if !ok {
		return nil, fmt.Errorf("planner worker %q not registered", worker)
	}
	return prov, nil
}

// invokeGrillPlanner executes a single read-only planner call without touching
// the repository or creating an orchestration session.
func (s *Supervisor) invokeGrillPlanner(ctx context.Context, prov provider.AgentProvider, req GrillRequest, prompt string) (provider.RunResult, error) {
	if s.deps.Usage != nil {
		if err := s.deps.Usage.BeforeCall(ctx, prov.Name()); err != nil {
			return provider.RunResult{}, err
		}
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultGrillTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	opts := provider.RunOptions{
		Workdir:     req.RepoDir,
		Env:         append([]string(nil), req.Env...),
		Timeout:     timeout,
		DeniedTools: append([]string(nil), grillReadOnlyDeniedTools...),
		ToolGate:    readOnlyGrillToolGate{},
		Role:        provider.RolePlanner,
	}

	events := make(chan provider.Event, 64)
	drainDone := make(chan struct{})
	go func() {
		for range events {
		}
		close(drainDone)
	}()

	res, err := prov.RunHeadless(callCtx, prompt, opts, events)
	close(events)
	<-drainDone

	if s.deps.Usage != nil && (res.TokensIn > 0 || res.TokensOut > 0 || res.ApproxUSDCents > 0 || res.ExactUSD > 0) {
		s.deps.Usage.AfterCall(ctx, UsageRecord{
			Ts:        time.Now(),
			Provider:  prov.Name(),
			Role:      provider.RolePlanner,
			TokensIn:  res.TokensIn,
			TokensOut: res.TokensOut,
			USDCents:  res.ApproxUSDCents,
			USD:       res.ExactUSD,
			Err:       err,
		})
	}
	return res, err
}

const grillQuestionsPromptTmpl = `You are the adversarial pre-flight requirements interviewer for uta, an agent orchestrator.

Your job: before any worker tokens or git worktrees are spent, read the repository map and goal below and produce between 1 and %d sharp, codebase-grounded clarifying questions that resolve genuine ambiguities, hidden edge cases, scope boundaries, compatibility constraints, or verification expectations.

Strict rules:
1. Do NOT modify any files or run commands — this phase is strictly read-only.
2. Ground your questions in real packages, files, or test commands from the repository map when applicable.
3. Avoid trivial questions whose answer is already obvious from the goal or codebase.
4. For each question, choose a pragmatic default in "recommended" and put that EXACT string FIRST in "options" (2 to 4 concrete options total).
5. Respond with ONLY a single JSON object, no prose, no markdown fences.

Required JSON shape:
{
  "questions": [
    {
      "id": "q1",
      "question": "<concise clarifying question>",
      "rationale": "<why this decision materially affects the implementation plan>",
      "recommended": "<best default choice>",
      "options": [
        "<best default choice>",
        "<concrete alternative 2>",
        "<concrete alternative 3>"
      ]
    }
  ]
}

Goal:
%s`

// RenderGrillQuestionsPrompt renders the read-only interview prompt sent to the
// planner provider.
func RenderGrillQuestionsPrompt(goal string, maxQuestions int, repoMapBlock string) string {
	maxQuestions = normalizeGrillMaxQuestions(maxQuestions)
	return repoMapBlock + fmt.Sprintf(grillQuestionsPromptTmpl, maxQuestions, strings.TrimSpace(goal))
}

// GenerateGrillQuestions inspects req.RepoDir strictly read-only via BuildRepoMap
// and prompts the planner model for 1..7 (default 4) codebase-grounded
// clarifying questions with a recommended default option first. If the planner
// returns unparseable text, it falls back cleanly to repo-grounded questions.
func (s *Supervisor) GenerateGrillQuestions(ctx context.Context, req GrillRequest) ([]GrillQuestion, error) {
	prov, err := s.resolveGrillPlanner(req)
	if err != nil {
		return nil, err
	}
	maxQ := normalizeGrillMaxQuestions(req.MaxQuestions)
	repoMap, repoBlock := buildGrillRepoMap(req.RepoDir, req.ContextBudgetTokens)
	prompt := RenderGrillQuestionsPrompt(req.Goal, maxQ, repoBlock)

	res, err := s.invokeGrillPlanner(ctx, prov, req, prompt)
	if err != nil {
		return nil, fmt.Errorf("grill questions planner call: %w", err)
	}

	questions, parseErr := ParseGrillQuestions(res.FinalText, maxQ)
	if parseErr != nil || len(questions) == 0 {
		return FallbackGrillQuestions(req.Goal, repoMap, maxQ), nil
	}
	return questions, nil
}

// ParseGrillQuestions strictly extracts and normalizes GrillQuestion items from
// a planner response. It tolerates surrounding prose/fences while enforcing a
// valid questions payload and ensuring Recommended is always Options[0].
func ParseGrillQuestions(text string, maxQuestions int) ([]GrillQuestion, error) {
	maxQuestions = normalizeGrillMaxQuestions(maxQuestions)
	cleaned := stripMarkdownCodeFence(text)

	type questionPayload struct {
		Questions []GrillQuestion `json:"questions"`
	}

	var parsed []GrillQuestion
	if candidate, ok := findJSONObjectByKey(cleaned, "questions"); ok {
		var payload questionPayload
		if err := json.Unmarshal([]byte(candidate), &payload); err == nil {
			parsed = payload.Questions
		}
	}
	if len(parsed) == 0 {
		if candidate := extractJSONObject(cleaned); candidate != "" {
			var payload questionPayload
			if err := json.Unmarshal([]byte(candidate), &payload); err == nil {
				parsed = payload.Questions
			}
		}
	}
	if len(parsed) == 0 {
		// Also accept a raw JSON array of question objects.
		trimmed := strings.TrimSpace(cleaned)
		if start, end := strings.Index(trimmed, "["), strings.LastIndex(trimmed, "]"); start >= 0 && end > start {
			var arr []GrillQuestion
			if err := json.Unmarshal([]byte(trimmed[start:end+1]), &arr); err == nil {
				parsed = arr
			}
		}
	}
	if len(parsed) == 0 {
		return nil, errors.New("no valid grill questions JSON found")
	}

	out := make([]GrillQuestion, 0, min(len(parsed), maxQuestions))
	seenIDs := make(map[string]bool, len(parsed))
	for _, raw := range parsed {
		qText := strings.TrimSpace(raw.Question)
		if qText == "" {
			continue
		}
		id := strings.TrimSpace(raw.ID)
		if id == "" || !isValidSubtaskID(id) || seenIDs[strings.ToLower(id)] {
			id = fmt.Sprintf("q%d", len(out)+1)
		}
		seenIDs[strings.ToLower(id)] = true

		rec, opts := normalizeGrillOptions(raw.Recommended, raw.Options)
		out = append(out, GrillQuestion{
			ID:          id,
			Question:    qText,
			Rationale:   strings.TrimSpace(raw.Rationale),
			Recommended: rec,
			Options:     opts,
		})
		if len(out) >= maxQuestions {
			break
		}
	}
	if len(out) == 0 {
		return nil, errors.New("parsed grill questions contained no usable questions")
	}
	return out, nil
}

func normalizeGrillOptions(recommended string, rawOptions []string) (string, []string) {
	rec := strings.TrimSpace(recommended)
	var clean []string
	seen := map[string]bool{}
	for _, opt := range rawOptions {
		o := strings.TrimSpace(opt)
		if o == "" {
			continue
		}
		low := strings.ToLower(o)
		if seen[low] {
			continue
		}
		seen[low] = true
		clean = append(clean, o)
	}
	if rec == "" && len(clean) > 0 {
		rec = clean[0]
	}
	if rec == "" {
		rec = "Follow existing repository conventions"
	}
	// Ensure Recommended is always Options[0] without duplicates.
	opts := make([]string, 0, len(clean)+1)
	opts = append(opts, rec)
	recLow := strings.ToLower(rec)
	for _, o := range clean {
		if strings.ToLower(o) == recLow {
			continue
		}
		opts = append(opts, o)
	}
	if len(opts) == 1 {
		opts = append(opts, "Keep scope minimal and defer follow-up work")
	}
	return rec, opts
}

// FallbackGrillQuestions generates deterministic, codebase-grounded clarifying
// questions when a planner returns malformed or empty JSON.
func FallbackGrillQuestions(goal string, repoMap RepoMap, maxQuestions int) []GrillQuestion {
	maxQuestions = normalizeGrillMaxQuestions(maxQuestions)

	verifyHint := "existing test suite"
	if strings.TrimSpace(repoMap.VerifyCmd) != "" {
		verifyHint = fmt.Sprintf("`%s`", strings.TrimSpace(repoMap.VerifyCmd))
	}
	scopeHint := "targeted files directly related to the goal"
	if len(repoMap.Tree) > 0 {
		var topDirs []string
		for _, entry := range repoMap.Tree {
			if strings.HasSuffix(entry, "/") && !strings.Contains(strings.TrimSuffix(entry, "/"), "/") {
				topDirs = append(topDirs, entry)
				if len(topDirs) == 3 {
					break
				}
			}
		}
		if len(topDirs) > 0 {
			scopeHint = fmt.Sprintf("targeted packages (e.g. %s)", strings.Join(topDirs, ", "))
		}
	}

	pool := []GrillQuestion{
		{
			ID:          "q1",
			Question:    fmt.Sprintf("What scope should we target for %q?", TruncateWithMarker(strings.TrimSpace(goal), 72, "...")),
			Rationale:   "Constraining blast radius up front prevents unintended cross-package refactors.",
			Recommended: fmt.Sprintf("Minimal diff limited to %s", scopeHint),
			Options: []string{
				fmt.Sprintf("Minimal diff limited to %s", scopeHint),
				"Include adjacent cleanup and refactoring in touched packages",
				"Design a broader architectural redesign across the repository",
			},
		},
		{
			ID:          "q2",
			Question:    "How strict are backwards-compatibility requirements for existing APIs, flags, and persisted data?",
			Rationale:   "Determines whether we preserve existing interfaces or can introduce breaking changes.",
			Recommended: "Preserve full backwards compatibility with existing callers and tests",
			Options: []string{
				"Preserve full backwards compatibility with existing callers and tests",
				"Keep external CLI/API stable; internal refactors allowed",
				"Breaking changes are acceptable if documented",
			},
		},
		{
			ID:          "q3",
			Question:    fmt.Sprintf("What verification bar must pass before the work is considered complete (detected: %s)?", verifyHint),
			Rationale:   "Verification gates catch regressions automatically before merge.",
			Recommended: fmt.Sprintf("New unit tests plus %s passing cleanly", verifyHint),
			Options: []string{
				fmt.Sprintf("New unit tests plus %s passing cleanly", verifyHint),
				fmt.Sprintf("Only run %s without adding new tests", verifyHint),
				"Full race-checked integration tests plus lint/vet checks",
			},
		},
		{
			ID:          "q4",
			Question:    "How should subtasks handle edge cases and error states?",
			Rationale:   "Clarifies whether to fail fast with explicit errors or degrade gracefully.",
			Recommended: "Fail closed with actionable errors on invalid input and guard edge cases with tests",
			Options: []string{
				"Fail closed with actionable errors on invalid input and guard edge cases with tests",
				"Best-effort fallback with warnings logged to stderr",
				"Minimal happy-path prototype first",
			},
		},
		{
			ID:          "q5",
			Question:    "Should parallel subtasks isolate file edits across disjoint files/worktrees?",
			Rationale:   "Disjoint file ownership eliminates merge conflicts during parallel fan-out.",
			Recommended: "Assign disjoint file ownership per subtask with DAG dependencies where shared",
			Options: []string{
				"Assign disjoint file ownership per subtask with DAG dependencies where shared",
				"Run subtasks sequentially in a single linear pipeline",
				"Prefer maximum parallelism even across overlapping areas",
			},
		},
	}

	if maxQuestions > len(pool) {
		maxQuestions = len(pool)
	}
	return pool[:maxQuestions]
}

const synthPlanArtifactPromptTmpl = `You are the AI Director planning architect for uta, an agent orchestrator.

Using the repository map, goal, and pre-flight interview clarifications below, synthesize a concrete, actionable, versionable implementation plan and DAG of up to %d subtasks.

Strict rules:
1. Do NOT modify any files or run commands — this phase is strictly read-only.
2. Honor every user clarification answer below as a binding requirement.
3. Assign disjoint "files_touched" across parallel subtasks in the same wave so concurrent workers never edit the same file.
4. Use "needs" for real sequential dependencies and attach deterministic verification "gate" commands where appropriate.
5. Choose a short, lowercase kebab-case "slug" (only a-z, 0-9, hyphens; no slashes or dots).
6. Respond with ONLY a single JSON object, no prose, no markdown fences.

Required JSON shape:
{
  "slug": "short-kebab-slug",
  "summary": "<2-3 sentence architectural summary>",
  "constraints": ["<explicit constraint 1>", "<explicit constraint 2>"],
  "acceptance_criteria": ["<observable acceptance criterion 1>", "<criterion 2>"],
  "verify_commands": ["go test ./..."],
  "subtasks": [
    {
      "id": "s1",
      "title": "<short label>",
      "prompt": "<self-contained implementation instructions naming exact packages/files>",
      "worker": "",
      "needs": [],
      "files_touched": ["path/to/file.go"],
      "gate": {"cmd": "go test ./...", "retry_producer": true, "max_retries": 2}
    }
  ]
}

Goal:
%s
%s`

// RenderSynthesizePlanArtifactPrompt builds the prompt for SynthesizePlanArtifact.
func RenderSynthesizePlanArtifactPrompt(goal string, answers []GrillAnswer, maxSubtasks int, repoMapBlock string, specialists []WorkerSpecialist) string {
	if maxSubtasks <= 0 {
		maxSubtasks = defaultGrillMaxSubtasks
	}
	var prefix strings.Builder
	if repoMapBlock != "" {
		prefix.WriteString(repoMapBlock)
	}
	if len(specialists) >= 2 {
		prefix.WriteString("## Available Specialist Worker Agents\n")
		prefix.WriteString("You may optionally set `\"worker\": \"<name>\"` on any subtask to route it to the best specialist:\n")
		for _, sp := range specialists {
			fmt.Fprintf(&prefix, "- `%s`: %s\n", sp.Name, sp.Strengths)
		}
		prefix.WriteString("\n")
	}

	var qa strings.Builder
	if len(answers) > 0 {
		qa.WriteString("\nClarifications from Pre-Flight Interview:\n")
		for i, a := range answers {
			qid := strings.TrimSpace(a.QuestionID)
			if qid == "" {
				qid = fmt.Sprintf("q%d", i+1)
			}
			defTag := ""
			if a.UsedDefault {
				defTag = " (accepted recommended default)"
			}
			fmt.Fprintf(&qa, "- [%s] %s\n  Answer: %s%s\n", qid, strings.TrimSpace(a.Question), strings.TrimSpace(a.Answer), defTag)
		}
	}

	return prefix.String() + fmt.Sprintf(synthPlanArtifactPromptTmpl, maxSubtasks, strings.TrimSpace(goal), qa.String())
}

type synthPlanArtifactJSON struct {
	Slug               string        `json:"slug"`
	Summary            string        `json:"summary"`
	Constraints        []string      `json:"constraints"`
	AcceptanceCriteria []string      `json:"acceptance_criteria"`
	VerifyCommands     []string      `json:"verify_commands"`
	Subtasks           []SubtaskSpec `json:"subtasks"`
}

// SynthesizePlanArtifact prompts the planner read-only with the goal, repo map,
// and collected interview answers, producing a structured PlanArtifact ready to
// review in Plan Studio, commit under .uta/plans/<slug>.md, and run via
// `uta run --plan-file`.
func (s *Supervisor) SynthesizePlanArtifact(ctx context.Context, req GrillRequest, answers []GrillAnswer) (*PlanArtifact, error) {
	prov, err := s.resolveGrillPlanner(req)
	if err != nil {
		return nil, err
	}
	repoMap, repoBlock := buildGrillRepoMap(req.RepoDir, req.ContextBudgetTokens)
	maxSubtasks := req.MaxSubtasks
	if maxSubtasks <= 0 {
		maxSubtasks = defaultGrillMaxSubtasks
	}
	prompt := RenderSynthesizePlanArtifactPrompt(req.Goal, answers, maxSubtasks, repoBlock, req.Specialists)

	res, err := s.invokeGrillPlanner(ctx, prov, req, prompt)
	if err != nil {
		return nil, fmt.Errorf("synthesize plan artifact planner call: %w", err)
	}

	artifact := parseSynthesizedPlanArtifact(res.FinalText, req, answers, repoMap, s.deps.Registry)
	return artifact, nil
}

func parseSynthesizedPlanArtifact(text string, req GrillRequest, answers []GrillAnswer, repoMap RepoMap, reg *provider.Registry) *PlanArtifact {
	now := time.Now().UTC().Truncate(time.Second)
	cleaned := stripMarkdownCodeFence(text)

	var raw synthPlanArtifactJSON
	var parsed bool
	for _, key := range []string{"subtasks", "slug", "summary"} {
		if cand, ok := findJSONObjectByKey(cleaned, key); ok {
			if err := json.Unmarshal([]byte(cand), &raw); err == nil && len(raw.Subtasks) > 0 {
				parsed = true
				break
			}
		}
	}
	if !parsed {
		if cand := extractJSONObject(cleaned); cand != "" {
			if err := json.Unmarshal([]byte(cand), &raw); err == nil && len(raw.Subtasks) > 0 {
				parsed = true
			}
		}
	}

	slug := ""
	if s, err := SanitizePlanSlug(raw.Slug); err == nil {
		slug = s
	}
	if slug == "" {
		slug = SlugifyGoal(req.Goal)
	}

	clonedAnswers := cloneGrillAnswers(answers)
	verifyCmds := dedupeTrimStrings(raw.VerifyCommands)
	if len(verifyCmds) == 0 && strings.TrimSpace(repoMap.VerifyCmd) != "" {
		verifyCmds = []string{strings.TrimSpace(repoMap.VerifyCmd)}
	}

	if !parsed {
		return fallbackPlanArtifact(slug, now, req, clonedAnswers, verifyCmds)
	}

	subtasks := sanitizeSynthesizedSubtasks(raw.Subtasks, req.Specialists, reg)
	if len(subtasks) == 0 {
		return fallbackPlanArtifact(slug, now, req, clonedAnswers, verifyCmds)
	}

	summary := strings.TrimSpace(raw.Summary)
	if summary == "" {
		summary = fmt.Sprintf("Execution plan for %q decomposed into %d subtask(s).", strings.TrimSpace(req.Goal), len(subtasks))
	}

	return &PlanArtifact{
		Slug:               slug,
		Goal:               strings.TrimSpace(req.Goal),
		CreatedAt:          now,
		RepoDir:            req.RepoDir,
		PlannerWorker:      strings.TrimSpace(req.PlannerWorker),
		Summary:            summary,
		Questions:          clonedAnswers,
		Constraints:        dedupeTrimStrings(raw.Constraints),
		AcceptanceCriteria: dedupeTrimStrings(raw.AcceptanceCriteria),
		Subtasks:           subtasks,
		VerifyCommands:     verifyCmds,
	}
}

func fallbackPlanArtifact(slug string, now time.Time, req GrillRequest, answers []GrillAnswer, verifyCmds []string) *PlanArtifact {
	var promptBuilder strings.Builder
	promptBuilder.WriteString(strings.TrimSpace(req.Goal))
	if len(answers) > 0 {
		promptBuilder.WriteString("\n\nRequirements clarified during pre-flight interview:\n")
		for _, a := range answers {
			fmt.Fprintf(&promptBuilder, "- %s -> %s\n", strings.TrimSpace(a.Question), strings.TrimSpace(a.Answer))
		}
	}
	var gate *Gate
	if len(verifyCmds) > 0 {
		gate = &Gate{
			Cmd:           verifyCmds[0],
			RetryProducer: true,
			MaxRetries:    2,
		}
	}
	var constraints []string
	for _, a := range answers {
		if ans := strings.TrimSpace(a.Answer); ans != "" {
			constraints = append(constraints, fmt.Sprintf("%s: %s", strings.TrimSpace(a.QuestionID), ans))
		}
	}
	var criteria []string
	if len(verifyCmds) > 0 {
		criteria = append(criteria, fmt.Sprintf("`%s` passes cleanly", verifyCmds[0]))
	}
	return &PlanArtifact{
		Slug:               slug,
		Goal:               strings.TrimSpace(req.Goal),
		CreatedAt:          now,
		RepoDir:            req.RepoDir,
		PlannerWorker:      strings.TrimSpace(req.PlannerWorker),
		Summary:            fmt.Sprintf("Single-subtask fallback plan for %q incorporating %d clarification(s).", strings.TrimSpace(req.Goal), len(answers)),
		Questions:          answers,
		Constraints:        constraints,
		AcceptanceCriteria: criteria,
		Subtasks: []SubtaskSpec{
			{
				ID:     "s1",
				Title:  TruncateWithMarker(strings.TrimSpace(req.Goal), 60, "..."),
				Prompt: strings.TrimSpace(promptBuilder.String()),
				Gate:   gate,
			},
		},
		VerifyCommands: verifyCmds,
	}
}

func sanitizeSynthesizedSubtasks(raw []SubtaskSpec, specialists []WorkerSpecialist, reg *provider.Registry) []SubtaskSpec {
	allowedSpecialists := map[string]bool{}
	for _, sp := range specialists {
		allowedSpecialists[strings.TrimSpace(sp.Name)] = true
	}

	out := make([]SubtaskSpec, 0, len(raw))
	seen := map[string]bool{}
	for _, st := range raw {
		prompt := strings.TrimSpace(st.Prompt)
		title := strings.TrimSpace(st.Title)
		if prompt == "" {
			if title == "" {
				continue
			}
			prompt = title
		}
		id := strings.TrimSpace(st.ID)
		if id == "" || !isValidSubtaskID(id) || seen[strings.ToLower(id)] {
			id = fmt.Sprintf("s%d", len(out)+1)
		}
		seen[strings.ToLower(id)] = true
		if title == "" {
			title = id
		}

		worker := strings.TrimSpace(st.Worker)
		if worker != "" {
			if len(allowedSpecialists) > 0 && !allowedSpecialists[worker] {
				worker = ""
			} else if reg != nil {
				if _, ok := reg.Get(worker); !ok {
					worker = ""
				}
			}
		}

		var gate *Gate
		if st.Gate != nil && strings.TrimSpace(st.Gate.Cmd) != "" {
			g := *st.Gate
			g.Cmd = strings.TrimSpace(g.Cmd)
			if len(st.Gate.Args) > 0 {
				g.Args = append([]string(nil), st.Gate.Args...)
			}
			gate = &g
		}

		out = append(out, SubtaskSpec{
			ID:           id,
			Title:        title,
			Prompt:       prompt,
			Worker:       worker,
			Needs:        dedupeTrimStrings(st.Needs),
			FilesTouched: dedupeTrimStrings(st.FilesTouched),
			Gate:         gate,
			Timeout:      st.Timeout,
			Isolation:    strings.TrimSpace(st.Isolation),
		})
	}

	// Prune dangling dependency references (e.g. self-refs or nonexistent IDs).
	validIDs := map[string]string{}
	for _, st := range out {
		validIDs[strings.ToLower(st.ID)] = st.ID
	}
	for i := range out {
		if len(out[i].Needs) == 0 {
			continue
		}
		var kept []string
		for _, dep := range out[i].Needs {
			if canon, ok := validIDs[strings.ToLower(dep)]; ok && !strings.EqualFold(canon, out[i].ID) {
				kept = append(kept, canon)
			}
		}
		out[i].Needs = kept
	}
	return out
}

// ---------------------------------------------------------------------------
// Slug Sanitization & Path-Safe Persistence (.uta/plans/<slug>.md)
// ---------------------------------------------------------------------------

var validPlanSlugRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9_-]{0,63})$`)

// SlugifyGoal converts an arbitrary natural-language goal into a guaranteed
// path-safe lowercase kebab-case slug.
func SlugifyGoal(goal string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(goal)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		case unicode.IsSpace(r) || r == '-' || r == '_' || r == '/' || r == '\\' || r == '.' || r == ':':
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
		if b.Len() >= maxPlanSlugLen {
			break
		}
	}
	slug := strings.Trim(b.String(), "-_")
	if len(slug) > maxPlanSlugLen {
		slug = strings.Trim(slug[:maxPlanSlugLen], "-_")
	}
	if slug == "" {
		return "plan"
	}
	return slug
}

// SanitizePlanSlug validates and normalizes an explicit plan slug while
// strictly rejecting path traversal, path separators, hidden dot-prefixes, and
// null bytes so "../" escapes are impossible.
func SanitizePlanSlug(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: slug is empty", ErrInvalidPlanSlug)
	}
	// Strictly reject path traversal, separators, leading dots, colons, or NULs.
	if strings.Contains(trimmed, "..") ||
		strings.ContainsAny(trimmed, `/\:`+"\x00") ||
		strings.HasPrefix(trimmed, ".") {
		return "", fmt.Errorf("%w: %q contains disallowed path characters", ErrInvalidPlanSlug, raw)
	}

	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(trimmed) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case r == '_':
			if b.Len() > 0 {
				b.WriteRune('_')
				prevDash = false
			}
		case r == '-' || unicode.IsSpace(r):
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		default:
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
		if b.Len() >= maxPlanSlugLen {
			break
		}
	}
	slug := strings.Trim(b.String(), "-_")
	if slug == "" || !validPlanSlugRE.MatchString(slug) {
		return "", fmt.Errorf("%w: %q", ErrInvalidPlanSlug, raw)
	}
	return slug, nil
}

// PlansDir returns the canonical <repoDir>/.uta/plans directory path.
func PlansDir(repoDir string) (string, error) {
	if strings.TrimSpace(repoDir) == "" {
		return "", errors.New("repoDir is empty")
	}
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return "", fmt.Errorf("resolve repoDir: %w", err)
	}
	return filepath.Join(absRepo, ".uta", "plans"), nil
}

// ResolvePlanArtifactPath resolves <repoDir>/.uta/plans/<slug>.md after
// validating slug and confirming containment within .uta/plans.
func ResolvePlanArtifactPath(repoDir, slug string) (string, string, error) {
	cleanSlug, err := SanitizePlanSlug(slug)
	if err != nil {
		return "", "", err
	}
	plansDir, err := PlansDir(repoDir)
	if err != nil {
		return "", "", err
	}
	target := filepath.Join(plansDir, cleanSlug+".md")
	rel, err := filepath.Rel(plansDir, target)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) ||
		filepath.IsAbs(rel) || strings.ContainsAny(rel, `/\`) {
		return "", "", fmt.Errorf("%w: %q escapes plans directory", ErrInvalidPlanSlug, slug)
	}
	return target, cleanSlug, nil
}

// SavePlanArtifact renders artifact to Markdown and writes it atomically to
// <repoDir>/.uta/plans/<slug>.md. If artifact.Slug is empty, a safe slug is
// derived from artifact.Goal; explicit slugs with traversal characters are
// rejected with ErrInvalidPlanSlug.
func SavePlanArtifact(repoDir string, artifact *PlanArtifact) (string, error) {
	if artifact == nil {
		return "", errors.New("plan artifact is nil")
	}
	slug := strings.TrimSpace(artifact.Slug)
	if slug == "" {
		slug = SlugifyGoal(artifact.Goal)
	}
	target, cleanSlug, err := ResolvePlanArtifactPath(repoDir, slug)
	if err != nil {
		return "", err
	}
	artifact.Slug = cleanSlug
	if artifact.CreatedAt.IsZero() {
		artifact.CreatedAt = time.Now().UTC().Truncate(time.Second)
	}
	if strings.TrimSpace(artifact.RepoDir) == "" {
		if abs, aerr := filepath.Abs(repoDir); aerr == nil {
			artifact.RepoDir = abs
		}
	}
	return SavePlanArtifactToPath(target, artifact)
}

// SavePlanArtifactToPath writes artifact's Markdown representation atomically
// to an explicit filesystem path (used by `--out`).
func SavePlanArtifactToPath(path string, artifact *PlanArtifact) (string, error) {
	if artifact == nil {
		return "", errors.New("plan artifact is nil")
	}
	if strings.TrimSpace(path) == "" {
		return "", errors.New("output path is empty")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve output path: %w", err)
	}
	if strings.TrimSpace(artifact.Slug) == "" {
		base := strings.TrimSuffix(filepath.Base(absPath), filepath.Ext(absPath))
		if clean, serr := SanitizePlanSlug(base); serr == nil {
			artifact.Slug = clean
		} else {
			artifact.Slug = SlugifyGoal(artifact.Goal)
		}
	} else {
		clean, serr := SanitizePlanSlug(artifact.Slug)
		if serr != nil {
			return "", serr
		}
		artifact.Slug = clean
	}
	if artifact.CreatedAt.IsZero() {
		artifact.CreatedAt = time.Now().UTC().Truncate(time.Second)
	}

	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create plans directory: %w", err)
	}

	rendered := RenderPlanArtifactMarkdown(artifact)
	tmp, err := os.CreateTemp(dir, ".plan-*.md.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp plan file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(rendered); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("write temp plan file: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("chmod temp plan file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("close temp plan file: %w", err)
	}
	if err := os.Rename(tmpPath, absPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("commit plan artifact: %w", err)
	}
	return absPath, nil
}

// LoadPlanArtifact reads and parses a Markdown plan artifact from disk.
func LoadPlanArtifact(path string) (*PlanArtifact, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	art, err := ParsePlanArtifactMarkdown(string(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return art, nil
}

// LoadPlanArtifactBySlug safely resolves <repoDir>/.uta/plans/<slug>.md (rejecting
// path traversal) and loads the parsed PlanArtifact.
func LoadPlanArtifactBySlug(repoDir, slug string) (*PlanArtifact, string, error) {
	// Tolerate a bare "<slug>.md" filename without path separators.
	candidate := strings.TrimSpace(slug)
	if strings.HasSuffix(strings.ToLower(candidate), ".md") &&
		!strings.Contains(candidate, "..") &&
		!strings.ContainsAny(candidate, `/\`) {
		candidate = candidate[:len(candidate)-3]
	}
	target, _, err := ResolvePlanArtifactPath(repoDir, candidate)
	if err != nil {
		return nil, "", err
	}
	art, err := LoadPlanArtifact(target)
	if err != nil {
		return nil, "", err
	}
	return art, target, nil
}

// ListPlanArtifacts discovers and parses all saved .uta/plans/*.md files under
// repoDir, ordered newest-first (tie-broken alphabetically by slug).
func ListPlanArtifacts(repoDir string) ([]PlanArtifactSummary, error) {
	plansDir, err := PlansDir(repoDir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(plansDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []PlanArtifactSummary
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".md") {
			continue
		}
		fullPath := filepath.Join(plansDir, entry.Name())
		art, perr := LoadPlanArtifact(fullPath)
		if perr != nil {
			continue
		}
		slug := art.Slug
		if slug == "" {
			slug = strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		}
		created := art.CreatedAt
		if created.IsZero() {
			if info, serr := entry.Info(); serr == nil {
				created = info.ModTime().UTC()
			}
		}
		out = append(out, PlanArtifactSummary{
			Slug:         slug,
			Goal:         art.Goal,
			Summary:      art.Summary,
			Path:         fullPath,
			SubtaskCount: len(art.Subtasks),
			CreatedAt:    created,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Slug < out[j].Slug
	})
	return out, nil
}

// ---------------------------------------------------------------------------
// Markdown Rendering & Lossless Round-Trip Parsing
// ---------------------------------------------------------------------------

type planFrontmatter struct {
	Slug          string `yaml:"slug"`
	Goal          string `yaml:"goal"`
	CreatedAt     string `yaml:"created_at,omitempty"`
	RepoDir       string `yaml:"repo_dir,omitempty"`
	PlannerWorker string `yaml:"planner_worker,omitempty"`
	Summary       string `yaml:"summary,omitempty"`
}

// RenderPlanArtifactMarkdown serializes artifact to a versionable Markdown
// document with YAML frontmatter and structured sections that round-trip cleanly
// through ParsePlanArtifactMarkdown.
func RenderPlanArtifactMarkdown(artifact *PlanArtifact) string {
	if artifact == nil {
		return ""
	}
	fm := planFrontmatter{
		Slug:          strings.TrimSpace(artifact.Slug),
		Goal:          strings.TrimSpace(artifact.Goal),
		RepoDir:       strings.TrimSpace(artifact.RepoDir),
		PlannerWorker: strings.TrimSpace(artifact.PlannerWorker),
		Summary:       strings.TrimSpace(artifact.Summary),
	}
	if !artifact.CreatedAt.IsZero() {
		fm.CreatedAt = artifact.CreatedAt.UTC().Format(time.RFC3339)
	}
	fmBytes, _ := yaml.Marshal(fm)

	var b strings.Builder
	b.WriteString("---\n")
	b.Write(fmBytes)
	b.WriteString("---\n\n")

	title := fm.Slug
	if title == "" {
		title = "plan"
	}
	fmt.Fprintf(&b, "# Plan: %s\n\n", title)

	// ## Goal
	b.WriteString("## Goal\n\n")
	if fm.Goal != "" {
		b.WriteString(fm.Goal)
		b.WriteString("\n\n")
	}
	if fm.Summary != "" {
		b.WriteString("### Summary\n\n")
		b.WriteString(fm.Summary)
		b.WriteString("\n\n")
	}

	// ## Clarifications
	b.WriteString("## Clarifications\n\n")
	if len(artifact.Questions) == 0 {
		b.WriteString("_None._\n\n")
	} else {
		for i, q := range artifact.Questions {
			qid := strings.TrimSpace(q.QuestionID)
			if qid == "" {
				qid = fmt.Sprintf("q%d", i+1)
			}
			fmt.Fprintf(&b, "### %s: %s\n", qid, singleLineHeading(q.Question))
			ans := strings.ReplaceAll(strings.TrimSpace(q.Answer), "\r\n", "\n")
			if strings.Contains(ans, "\n") {
				fence := codeFenceFor(ans)
				fmt.Fprintf(&b, "- **Default Used:** %t\n\n", q.UsedDefault)
				fmt.Fprintf(&b, "%sanswer\n%s\n%s\n\n", fence, ans, fence)
			} else {
				fmt.Fprintf(&b, "- **Answer:** %s\n", ans)
				fmt.Fprintf(&b, "- **Default Used:** %t\n\n", q.UsedDefault)
			}
		}
	}

	// ## Constraints
	b.WriteString("## Constraints\n\n")
	if len(artifact.Constraints) == 0 {
		b.WriteString("_None._\n\n")
	} else {
		for _, c := range artifact.Constraints {
			if t := strings.TrimSpace(c); t != "" {
				fmt.Fprintf(&b, "- %s\n", t)
			}
		}
		b.WriteString("\n")
	}

	// ## Acceptance Criteria
	b.WriteString("## Acceptance Criteria\n\n")
	if len(artifact.AcceptanceCriteria) == 0 {
		b.WriteString("_None._\n\n")
	} else {
		for _, ac := range artifact.AcceptanceCriteria {
			if t := strings.TrimSpace(ac); t != "" {
				fmt.Fprintf(&b, "- %s\n", t)
			}
		}
		b.WriteString("\n")
	}

	// ## Subtasks
	b.WriteString("## Subtasks\n\n")
	for i, st := range artifact.Subtasks {
		id := strings.TrimSpace(st.ID)
		if id == "" {
			id = fmt.Sprintf("s%d", i+1)
		}
		stTitle := strings.TrimSpace(st.Title)
		if stTitle == "" {
			stTitle = id
		}
		fmt.Fprintf(&b, "### %s: %s\n", id, singleLineHeading(stTitle))
		if w := strings.TrimSpace(st.Worker); w != "" {
			fmt.Fprintf(&b, "- **Worker:** %s\n", w)
		}
		if len(st.Needs) > 0 {
			fmt.Fprintf(&b, "- **Needs:** %s\n", formatCodeCSV(st.Needs))
		}
		if len(st.FilesTouched) > 0 {
			fmt.Fprintf(&b, "- **Files:** %s\n", formatCodeCSV(st.FilesTouched))
		}
		if st.Gate != nil && strings.TrimSpace(st.Gate.Cmd) != "" {
			fmt.Fprintf(&b, "- **Gate:** %s\n", formatGateLine(st.Gate))
			if len(st.Gate.Args) > 0 {
				argsJSON, _ := json.Marshal(st.Gate.Args)
				fmt.Fprintf(&b, "- **Gate Args:** `%s`\n", string(argsJSON))
			}
		}
		if st.Timeout > 0 {
			fmt.Fprintf(&b, "- **Timeout:** %s\n", st.Timeout.String())
		}
		if iso := strings.TrimSpace(st.Isolation); iso != "" {
			fmt.Fprintf(&b, "- **Isolation:** %s\n", iso)
		}
		prompt := strings.ReplaceAll(strings.TrimSpace(st.Prompt), "\r\n", "\n")
		fence := codeFenceFor(prompt)
		fmt.Fprintf(&b, "\n%sprompt\n%s\n%s\n\n", fence, prompt, fence)
	}

	// ## Verification
	b.WriteString("## Verification\n\n")
	if len(artifact.VerifyCommands) == 0 {
		b.WriteString("_None._\n")
	} else {
		for _, vc := range artifact.VerifyCommands {
			if t := strings.TrimSpace(vc); t != "" {
				fmt.Fprintf(&b, "- `%s`\n", t)
			}
		}
	}

	return b.String()
}

// ParsePlanArtifactMarkdown parses a Markdown plan artifact (with optional YAML
// frontmatter and structured sections) back into a *PlanArtifact.
func ParsePlanArtifactMarkdown(raw string) (*PlanArtifact, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	fmText, body := splitYAMLFrontmatter(normalized)

	var fm planFrontmatter
	if strings.TrimSpace(fmText) != "" {
		if err := yaml.Unmarshal([]byte(fmText), &fm); err != nil {
			return nil, fmt.Errorf("%w: invalid YAML frontmatter: %v", ErrPlanArtifactUnparseable, err)
		}
	}

	art := &PlanArtifact{
		Slug:          strings.TrimSpace(fm.Slug),
		Goal:          strings.TrimSpace(fm.Goal),
		RepoDir:       strings.TrimSpace(fm.RepoDir),
		PlannerWorker: strings.TrimSpace(fm.PlannerWorker),
		Summary:       strings.TrimSpace(fm.Summary),
	}
	if strings.TrimSpace(fm.CreatedAt) != "" {
		if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(fm.CreatedAt)); err == nil {
			art.CreatedAt = ts.UTC()
		}
	}

	sections := splitMarkdownSections(body, "## ")
	if goalSec, ok := sections["goal"]; ok {
		goalPart, summaryPart := parseGoalSection(goalSec)
		if goalPart != "" {
			art.Goal = goalPart
		}
		if summaryPart != "" {
			art.Summary = summaryPart
		}
	}
	if clarSec, ok := sections["clarifications"]; ok {
		art.Questions = parseClarificationsSection(clarSec)
	}
	if consSec, ok := sections["constraints"]; ok {
		art.Constraints = parseBulletList(consSec, false)
	}
	if acSec, ok := sections["acceptance criteria"]; ok {
		art.AcceptanceCriteria = parseBulletList(acSec, false)
	}
	if subSec, ok := sections["subtasks"]; ok {
		subtasks, err := parseSubtasksSection(subSec)
		if err != nil {
			return nil, err
		}
		art.Subtasks = subtasks
	}
	if verSec, ok := sections["verification"]; ok {
		art.VerifyCommands = parseBulletList(verSec, true)
	}

	if art.Goal == "" && len(art.Subtasks) == 0 {
		return nil, fmt.Errorf("%w: missing both goal and subtasks", ErrPlanArtifactUnparseable)
	}
	if art.Slug != "" {
		cleanSlug, err := SanitizePlanSlug(art.Slug)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrPlanArtifactUnparseable, err)
		}
		art.Slug = cleanSlug
	} else if art.Goal != "" {
		art.Slug = SlugifyGoal(art.Goal)
	}
	return art, nil
}

// PlanArtifactToRunGoal formats a reviewed PlanArtifact into a rich execution
// goal string suitable for RunRequest.Goal (used by `uta run --plan-file`).
func PlanArtifactToRunGoal(artifact *PlanArtifact) string {
	if artifact == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(artifact.Goal))
	if s := strings.TrimSpace(artifact.Summary); s != "" {
		b.WriteString("\n\nSummary:\n")
		b.WriteString(s)
	}
	if len(artifact.Questions) > 0 {
		b.WriteString("\n\nClarifications:\n")
		for i, q := range artifact.Questions {
			qid := strings.TrimSpace(q.QuestionID)
			if qid == "" {
				qid = fmt.Sprintf("q%d", i+1)
			}
			fmt.Fprintf(&b, "- [%s] %s -> %s\n", qid, strings.TrimSpace(q.Question), strings.TrimSpace(q.Answer))
		}
	}
	if len(artifact.Constraints) > 0 {
		b.WriteString("\n\nConstraints:\n")
		for _, c := range artifact.Constraints {
			if t := strings.TrimSpace(c); t != "" {
				fmt.Fprintf(&b, "- %s\n", t)
			}
		}
	}
	if len(artifact.AcceptanceCriteria) > 0 {
		b.WriteString("\n\nAcceptance Criteria:\n")
		for _, ac := range artifact.AcceptanceCriteria {
			if t := strings.TrimSpace(ac); t != "" {
				fmt.Fprintf(&b, "- %s\n", t)
			}
		}
	}
	if len(artifact.VerifyCommands) > 0 {
		b.WriteString("\n\nVerification Commands:\n")
		for _, vc := range artifact.VerifyCommands {
			if t := strings.TrimSpace(vc); t != "" {
				fmt.Fprintf(&b, "- %s\n", t)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// PlanArtifactToPlan converts a PlanArtifact's subtasks into a cloned engine.Plan
// ready for Director Plan Studio or Supervisor.Run.
func PlanArtifactToPlan(artifact *PlanArtifact) Plan {
	if artifact == nil || len(artifact.Subtasks) == 0 {
		return Plan{}
	}
	return Plan{Subtasks: CloneSubtaskSpecs(artifact.Subtasks)}
}

// CloneSubtaskSpecs returns a deep copy of subtasks so interactive editing in
// Plan Studio never aliases slices or Gate pointers.
func CloneSubtaskSpecs(in []SubtaskSpec) []SubtaskSpec {
	if len(in) == 0 {
		return nil
	}
	out := make([]SubtaskSpec, len(in))
	for i, st := range in {
		cp := st
		if len(st.Needs) > 0 {
			cp.Needs = append([]string(nil), st.Needs...)
		}
		if len(st.FilesTouched) > 0 {
			cp.FilesTouched = append([]string(nil), st.FilesTouched...)
		}
		if len(st.PriorNeeds) > 0 {
			cp.PriorNeeds = append([]string(nil), st.PriorNeeds...)
		}
		if st.Gate != nil {
			g := *st.Gate
			if len(st.Gate.Args) > 0 {
				g.Args = append([]string(nil), st.Gate.Args...)
			}
			cp.Gate = &g
		}
		out[i] = cp
	}
	return out
}

// ---------------------------------------------------------------------------
// Markdown Parsing Helpers
// ---------------------------------------------------------------------------

func splitYAMLFrontmatter(s string) (frontmatter, body string) {
	if !strings.HasPrefix(s, "---\n") {
		return "", s
	}
	rest := s[4:]
	lines := strings.Split(rest, "\n")
	for i, ln := range lines {
		if strings.TrimSpace(ln) == "---" {
			return strings.Join(lines[:i], "\n"), strings.Join(lines[i+1:], "\n")
		}
	}
	return "", s
}

// splitMarkdownSections partitions Markdown by top-level heading prefix
// (e.g. "## ") while ignoring headings inside fenced code blocks.
func splitMarkdownSections(body, headingPrefix string) map[string]string {
	out := map[string]string{}
	lines := strings.Split(body, "\n")
	var currentKey string
	var currentLines []string
	fenceLen := 0

	flush := func() {
		if currentKey != "" {
			out[currentKey] = strings.TrimSpace(strings.Join(currentLines, "\n"))
		}
		currentLines = nil
	}

	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if nextFence, toggled := updateFenceState(trimmed, fenceLen); toggled {
			fenceLen = nextFence
			if currentKey != "" {
				currentLines = append(currentLines, ln)
			}
			continue
		}
		if fenceLen == 0 && strings.HasPrefix(ln, headingPrefix) {
			flush()
			currentKey = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(ln, headingPrefix)))
			continue
		}
		if currentKey != "" {
			currentLines = append(currentLines, ln)
		}
	}
	flush()
	return out
}

type markdownSubsection struct {
	heading string
	body    string
}

func splitMarkdownSubsections(section, prefix string) []markdownSubsection {
	lines := strings.Split(section, "\n")
	var out []markdownSubsection
	var currentHeading string
	var currentLines []string
	fenceLen := 0

	flush := func() {
		if currentHeading != "" {
			out = append(out, markdownSubsection{
				heading: currentHeading,
				body:    strings.TrimSpace(strings.Join(currentLines, "\n")),
			})
		}
		currentLines = nil
	}

	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if nextFence, toggled := updateFenceState(trimmed, fenceLen); toggled {
			fenceLen = nextFence
			if currentHeading != "" {
				currentLines = append(currentLines, ln)
			}
			continue
		}
		if fenceLen == 0 && strings.HasPrefix(ln, prefix) {
			flush()
			currentHeading = strings.TrimSpace(strings.TrimPrefix(ln, prefix))
			continue
		}
		if currentHeading != "" {
			currentLines = append(currentLines, ln)
		}
	}
	flush()
	return out
}

func updateFenceState(trimmedLine string, currentFenceLen int) (int, bool) {
	ticks := countLeadingBackticks(trimmedLine)
	if ticks < 3 {
		return currentFenceLen, false
	}
	if currentFenceLen == 0 {
		return ticks, true
	}
	// Closing fence must have at least currentFenceLen backticks and nothing else.
	if ticks >= currentFenceLen && strings.TrimSpace(trimmedLine[ticks:]) == "" {
		return 0, true
	}
	return currentFenceLen, false
}

func countLeadingBackticks(s string) int {
	n := 0
	for n < len(s) && s[n] == '`' {
		n++
	}
	return n
}

func codeFenceFor(content string) string {
	maxRun := 0
	cur := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	n := 3
	if maxRun >= n {
		n = maxRun + 1
	}
	return strings.Repeat("`", n)
}

func parseGoalSection(sec string) (goal, summary string) {
	lines := strings.Split(sec, "\n")
	var goalLines []string
	var sumLines []string
	inSummary := false
	for _, ln := range lines {
		if strings.EqualFold(strings.TrimSpace(ln), "### summary") {
			inSummary = true
			continue
		}
		if inSummary {
			sumLines = append(sumLines, ln)
		} else {
			goalLines = append(goalLines, ln)
		}
	}
	return strings.TrimSpace(strings.Join(goalLines, "\n")), strings.TrimSpace(strings.Join(sumLines, "\n"))
}

func parseClarificationsSection(sec string) []GrillAnswer {
	if isPlaceholderNone(sec) {
		return nil
	}
	subs := splitMarkdownSubsections(sec, "### ")
	var out []GrillAnswer
	for i, sub := range subs {
		qid, qText := splitIDAndTitle(sub.heading, fmt.Sprintf("q%d", i+1))
		ans := GrillAnswer{
			QuestionID: qid,
			Question:   qText,
		}
		lines := strings.Split(sub.body, "\n")
		fenceLen := 0
		var fencedLines []string
		inAnswerFence := false
		for _, ln := range lines {
			trimmed := strings.TrimSpace(ln)
			if fenceLen == 0 {
				ticks := countLeadingBackticks(trimmed)
				if ticks >= 3 {
					fenceLen = ticks
					info := strings.ToLower(strings.TrimSpace(trimmed[ticks:]))
					inAnswerFence = info == "answer" || info == ""
					fencedLines = nil
					continue
				}
			} else {
				ticks := countLeadingBackticks(trimmed)
				if ticks >= fenceLen && strings.TrimSpace(trimmed[ticks:]) == "" {
					if inAnswerFence {
						ans.Answer = strings.Join(fencedLines, "\n")
					}
					fenceLen = 0
					inAnswerFence = false
					fencedLines = nil
					continue
				}
				if inAnswerFence {
					fencedLines = append(fencedLines, ln)
				}
				continue
			}

			if val, ok := cutBoldMeta(trimmed, "Answer"); ok {
				ans.Answer = val
			} else if val, ok := cutBoldMeta(trimmed, "Default Used"); ok {
				ans.UsedDefault = strings.EqualFold(val, "true") || strings.EqualFold(val, "yes")
			}
		}
		out = append(out, ans)
	}
	return out
}

func parseSubtasksSection(sec string) ([]SubtaskSpec, error) {
	subs := splitMarkdownSubsections(sec, "### ")
	if len(subs) == 0 {
		return nil, nil
	}
	out := make([]SubtaskSpec, 0, len(subs))
	for i, sub := range subs {
		id, title := splitIDAndTitle(sub.heading, fmt.Sprintf("s%d", i+1))
		if !isValidSubtaskID(id) {
			return nil, fmt.Errorf("%w: invalid subtask id %q", ErrPlanArtifactUnparseable, id)
		}
		st := SubtaskSpec{
			ID:    id,
			Title: title,
		}
		lines := strings.Split(sub.body, "\n")
		fenceLen := 0
		var fencedPrompt []string
		var fallbackPrompt []string
		hasFencedPrompt := false

		for _, ln := range lines {
			trimmed := strings.TrimSpace(ln)
			if fenceLen == 0 {
				ticks := countLeadingBackticks(trimmed)
				if ticks >= 3 {
					fenceLen = ticks
					fencedPrompt = nil
					continue
				}
			} else {
				ticks := countLeadingBackticks(trimmed)
				if ticks >= fenceLen && strings.TrimSpace(trimmed[ticks:]) == "" {
					st.Prompt = strings.Join(fencedPrompt, "\n")
					hasFencedPrompt = true
					fenceLen = 0
					fencedPrompt = nil
					continue
				}
				fencedPrompt = append(fencedPrompt, ln)
				continue
			}

			if val, ok := cutBoldMeta(trimmed, "Worker"); ok {
				st.Worker = val
				continue
			}
			if val, ok := cutBoldMeta(trimmed, "Needs"); ok {
				st.Needs = parseCodeCSV(val)
				continue
			}
			if val, ok := cutBoldMeta(trimmed, "Files"); ok {
				st.FilesTouched = parseCodeCSV(val)
				continue
			}
			if val, ok := cutBoldMeta(trimmed, "Gate"); ok {
				st.Gate = parseGateLine(val)
				continue
			}
			if val, ok := cutBoldMeta(trimmed, "Gate Args"); ok {
				rawArgs := strings.Trim(val, "`")
				var parsedArgs []string
				if err := json.Unmarshal([]byte(rawArgs), &parsedArgs); err == nil && len(parsedArgs) > 0 {
					if st.Gate == nil {
						st.Gate = &Gate{}
					}
					st.Gate.Args = parsedArgs
				}
				continue
			}
			if val, ok := cutBoldMeta(trimmed, "Timeout"); ok {
				if d, err := time.ParseDuration(val); err == nil {
					st.Timeout = d
				}
				continue
			}
			if val, ok := cutBoldMeta(trimmed, "Isolation"); ok {
				st.Isolation = val
				continue
			}
			if !hasFencedPrompt && trimmed != "" {
				fallbackPrompt = append(fallbackPrompt, ln)
			}
		}
		if !hasFencedPrompt && len(fallbackPrompt) > 0 {
			st.Prompt = strings.TrimSpace(strings.Join(fallbackPrompt, "\n"))
		}
		if strings.TrimSpace(st.Prompt) == "" {
			st.Prompt = st.Title
		}
		out = append(out, st)
	}
	return out, nil
}

func parseBulletList(sec string, stripCodeTicks bool) []string {
	if isPlaceholderNone(sec) {
		return nil
	}
	var out []string
	for _, ln := range strings.Split(sec, "\n") {
		trimmed := strings.TrimSpace(ln)
		if !strings.HasPrefix(trimmed, "- ") && !strings.HasPrefix(trimmed, "* ") {
			continue
		}
		item := strings.TrimSpace(trimmed[2:])
		if stripCodeTicks && len(item) >= 2 && strings.HasPrefix(item, "`") && strings.HasSuffix(item, "`") {
			item = item[1 : len(item)-1]
		}
		if item != "" && !isPlaceholderNone(item) {
			out = append(out, item)
		}
	}
	return out
}

func isPlaceholderNone(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	return low == "" || low == "_none._" || low == "_none_" || low == "none"
}

func splitIDAndTitle(heading, fallbackID string) (string, string) {
	if id, title, ok := strings.Cut(heading, ":"); ok {
		id = strings.TrimSpace(id)
		title = strings.TrimSpace(title)
		if id != "" {
			if title == "" {
				title = id
			}
			return id, title
		}
	}
	h := strings.TrimSpace(heading)
	if h == "" {
		return fallbackID, fallbackID
	}
	if isValidSubtaskID(h) {
		return h, h
	}
	return fallbackID, h
}

func cutBoldMeta(trimmed, label string) (string, bool) {
	prefixes := []string{
		"- **" + label + ":**",
		"* **" + label + ":**",
		"**" + label + ":**",
	}
	for _, p := range prefixes {
		if len(trimmed) >= len(p) && strings.EqualFold(trimmed[:len(p)], p) {
			return strings.TrimSpace(trimmed[len(p):]), true
		}
	}
	return "", false
}

func formatCodeCSV(items []string) string {
	parts := make([]string, 0, len(items))
	for _, it := range items {
		if t := strings.TrimSpace(it); t != "" {
			parts = append(parts, "`"+t+"`")
		}
	}
	return strings.Join(parts, ", ")
}

func parseCodeCSV(raw string) []string {
	if isPlaceholderNone(raw) {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		p = strings.Trim(p, "`")
		p = strings.TrimSpace(p)
		if p != "" && !isPlaceholderNone(p) {
			out = append(out, p)
		}
	}
	return out
}

func formatGateLine(g *Gate) string {
	var meta []string
	if g.RetryProducer {
		meta = append(meta, "retry_producer=true")
	}
	if g.MaxRetries > 0 {
		meta = append(meta, fmt.Sprintf("max_retries=%d", g.MaxRetries))
	}
	if g.Timeout > 0 {
		meta = append(meta, "timeout="+g.Timeout.String())
	}
	if len(meta) == 0 {
		return "`" + strings.TrimSpace(g.Cmd) + "`"
	}
	return fmt.Sprintf("`%s` (%s)", strings.TrimSpace(g.Cmd), strings.Join(meta, ", "))
}

func parseGateLine(val string) *Gate {
	val = strings.TrimSpace(val)
	if val == "" || isPlaceholderNone(val) {
		return nil
	}
	var cmdStr, metaStr string
	if strings.HasPrefix(val, "`") {
		if end := strings.Index(val[1:], "`"); end >= 0 {
			cmdStr = strings.TrimSpace(val[1 : end+1])
			metaStr = strings.TrimSpace(val[end+2:])
		}
	}
	if cmdStr == "" {
		if idx := strings.LastIndex(val, " ("); idx > 0 && strings.HasSuffix(val, ")") {
			cmdStr = strings.TrimSpace(val[:idx])
			metaStr = strings.TrimSpace(val[idx+1:])
		} else {
			cmdStr = strings.Trim(val, "`")
		}
	}
	if cmdStr == "" {
		return nil
	}
	g := &Gate{Cmd: cmdStr}
	metaStr = strings.TrimSpace(metaStr)
	if strings.HasPrefix(metaStr, "(") && strings.HasSuffix(metaStr, ")") {
		inner := metaStr[1 : len(metaStr)-1]
		for _, kv := range strings.Split(inner, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
			if !ok {
				continue
			}
			k = strings.ToLower(strings.TrimSpace(k))
			v = strings.TrimSpace(v)
			switch k {
			case "retry_producer":
				g.RetryProducer = strings.EqualFold(v, "true") || v == "1"
			case "max_retries":
				if n, err := strconv.Atoi(v); err == nil && n >= 0 {
					g.MaxRetries = n
				}
			case "timeout":
				if d, err := time.ParseDuration(v); err == nil && d > 0 {
					g.Timeout = d
				}
			}
		}
	}
	return g
}

func singleLineHeading(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func stripMarkdownCodeFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return s
	}
	if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 {
		body := trimmed[nl+1:]
		if end := strings.LastIndex(body, "```"); end >= 0 {
			return strings.TrimSpace(body[:end])
		}
	}
	return s
}

func dedupeTrimStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

func cloneGrillAnswers(in []GrillAnswer) []GrillAnswer {
	if len(in) == 0 {
		return nil
	}
	out := make([]GrillAnswer, len(in))
	copy(out, in)
	return out
}
