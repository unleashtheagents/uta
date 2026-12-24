// Package templates embeds ready-to-run multi-agent coordinator recipes
// (both uta.yaml DAG workflows with verification gates & isolation and .steer
// typed mission programs) so users can launch battle-tested patterns in one
// command via `uta templates`.
package templates

import (
	"fmt"
	"strconv"
	"strings"
)

// Format selects which representation of a built-in recipe to render.
type Format string

const (
	// FormatYAML renders a `version: 2` `uta.yaml` DAG workflow.
	FormatYAML Format = "yaml"
	// FormatSteer renders a `.steer` mission program.
	FormatSteer Format = "steer"
)

// ParseFormat normalizes a user-supplied format name ("yaml", "yml",
// "workflow", or "steer"). Empty string defaults to FormatYAML.
func ParseFormat(raw string) (Format, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "yaml", "yml", "workflow":
		return FormatYAML, nil
	case "steer", ".steer", "mission":
		return FormatSteer, nil
	default:
		return "", fmt.Errorf("unknown template format %q (expected 'yaml' or 'steer')", raw)
	}
}

// RenderOptions parameterizes a recipe for the current workspace and detected
// agent roster.
type RenderOptions struct {
	// Worker is the detected or user-requested default provider (falls back to
	// "claude" in YAML workflows when empty).
	Worker string
	// VerifyCmd is the detected repository build/test gate command (e.g.
	// "go test ./...", "npm test", "pytest -q"). Falls back to "true" when no
	// repository test toolchain is detected.
	VerifyCmd string
}

// Recipe describes one embedded multi-agent coordinator recipe.
type Recipe struct {
	Name            string   `json:"name"`
	Title           string   `json:"title"`
	Category        string   `json:"category"`
	Description     string   `json:"description"`
	Highlights      []string `json:"highlights"`
	DefaultFile     string   `json:"default_file"`
	SteerFile       string   `json:"steer_file"`
	RecommendedMode string   `json:"recommended_mode,omitempty"`
	OneLineCommand  string   `json:"one_line_command"`

	workflowFn func(worker, verifyCmd string, verifyAuto bool) string
	steerFn    func(workerClause, verifyHint string) string
}

// OneLineInvocation returns the copy-pasteable command to execute a rendered
// file on disk.
func (r Recipe) OneLineInvocation(path string, format Format) string {
	target := strings.TrimSpace(path)
	if format == FormatSteer {
		if target == "" {
			target = r.SteerFile
		}
		if r.RecommendedMode != "" {
			return fmt.Sprintf("uta --mode %s mission run %s", r.RecommendedMode, target)
		}
		return fmt.Sprintf("uta mission run %s", target)
	}
	if target == "" {
		target = r.DefaultFile
	}
	if r.RecommendedMode != "" {
		return fmt.Sprintf("uta --mode %s run -f %s -y", r.RecommendedMode, target)
	}
	return fmt.Sprintf("uta run -f %s -y", target)
}

// Render renders the recipe in the requested format.
func (r Recipe) Render(format Format, opts RenderOptions) (string, error) {
	switch format {
	case "", FormatYAML:
		return r.RenderWorkflow(opts), nil
	case FormatSteer:
		return r.RenderSteer(opts), nil
	default:
		return "", fmt.Errorf("unsupported template format %q", format)
	}
}

// RenderWorkflow renders the `uta.yaml` DAG workflow substituting the user's
// detected default worker and repository verification command.
func (r Recipe) RenderWorkflow(opts RenderOptions) string {
	worker := strings.TrimSpace(opts.Worker)
	if worker == "" {
		worker = "claude"
	}
	verifyCmd := strings.TrimSpace(opts.VerifyCmd)
	verifyAuto := verifyCmd != ""
	if !verifyAuto {
		verifyCmd = "true"
	}
	return r.workflowFn(yamlQuote(worker), yamlQuote(verifyCmd), verifyAuto)
}

// RenderSteer renders the `.steer` mission template substituting the user's
// detected default worker when it is a valid steer identifier.
func (r Recipe) RenderSteer(opts RenderOptions) string {
	worker := strings.TrimSpace(opts.Worker)
	workerClause := "  worker any(nebius, claude, agy, codex, gemini)\n"
	if worker != "" {
		if isValidSteerIdent(worker) {
			workerClause = "  worker " + worker + "\n"
		} else {
			// Hyphenated custom provider names bind via `uta mission run --worker <name>`.
			workerClause = ""
		}
	}
	verifyHint := strings.TrimSpace(opts.VerifyCmd)
	if verifyHint == "" {
		verifyHint = "the repository test suite"
	}
	return r.steerFn(workerClause, verifyHint)
}

func yamlQuote(s string) string {
	return strconv.Quote(s)
}

func verifyGateComment(auto bool) string {
	if auto {
		return "# auto-detected repository verification gate"
	}
	return "# customize to your repo's test gate (e.g. \"go test ./...\", \"npm test\", \"pytest -q\")"
}

func isValidSteerIdent(s string) bool {
	if s == "" || s == "any" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isNum := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isNum {
			return false
		}
	}
	return true
}

var builtinRecipes = []Recipe{
	{
		Name:           "pr-review",
		Title:          "Multi-Lens Adversarial PR Review",
		Category:       "review",
		Description:    "Fan out parallel correctness, security, and test-coverage reviewers over your git diff and synthesize a ship/block verdict.",
		Highlights:     []string{"3 parallel specialist lenses", "verification gate check", "actionable file:line verdict"},
		DefaultFile:    "uta.yaml",
		SteerFile:      "pr-review.steer",
		OneLineCommand: "uta templates apply pr-review -o pr-review.yaml && uta run -f pr-review.yaml -y",
		workflowFn: func(worker, verifyCmd string, verifyAuto bool) string {
			return fmt.Sprintf(`# Recipe: pr-review — Multi-Lens Adversarial PR Review
# Run:    uta run -f uta.yaml -y
version: 2
strategy: dag

goal: |
  Perform a rigorous multi-agent pull request review of the current working
  tree and recent git diff across correctness, security, and verification
  coverage, then produce an actionable APPROVE or REQUEST_CHANGES report.

defaults:
  worker: %s
  planner: %s
  max_parallel: 3
  subtask_timeout: 10m
  timeout: 30m
  isolation:
    mode: auto
    keep: on_failure

synthesis:
  worker: %s
  mode: merge
  compact_over: 6000

subtasks:
  - id: diff-scope
    title: Map git diff scope and blast radius
    isolation: none
    prompt: |
      Inspect 'git status --short' and 'git diff HEAD' (or 'git log -n 3 --stat'
      if the working tree is clean). Summarize every modified package, exported
      API change, and high-risk call path for downstream specialist reviewers.

  - id: correctness-lens
    title: Review logic, concurrency, and error handling
    needs: [diff-scope]
    isolation: none
    prompt: |
      Review the changed files strictly for logic bugs, race conditions, nil/edge
      panics, resource leaks, and broken invariants. Cite exact file:line
      locations and distinguish confirmed defects from style suggestions.

  - id: security-lens
    title: Review trust boundaries, authz, and injection risks
    needs: [diff-scope]
    isolation: none
    prompt: |
      Audit the changed code paths for command/SQL/path injection, secret
      exposure, missing authorization or origin checks, and unsafe defaults.
      Cite exact file:line evidence for every finding.

  - id: verification-lens
    title: Audit test coverage and run verification gate
    needs: [diff-scope]
    isolation: none
    gate:
      cmd: %s %s
      timeout: 10m
      retry_producer: false
    prompt: |
      Verify whether modified branches and failure paths are covered by unit or
      integration tests. List any high-risk untested edge cases with concrete
      test scenarios to add.

  - id: final-verdict
    title: Cross-check findings and issue PR verdict
    needs: [correctness-lens, security-lens, verification-lens]
    isolation: none
    prompt: |
      Cross-check all upstream review lenses, drop unsubstantiated claims, and
      produce a concise PR verdict (APPROVE or REQUEST_CHANGES) ordered by
      severity (BLOCKER, HIGH, MEDIUM, NIT) with minimal patch guidance.

budget:
  max_wall_seconds: 1800
`, worker, worker, worker, verifyCmd, verifyGateComment(verifyAuto))
		},
		steerFn: func(workerClause, verifyHint string) string {
			return fmt.Sprintf(`#!/usr/bin/env -S uta mission run
// Recipe: pr-review — Multi-Lens Adversarial PR Review (.steer mission)

agent fn review_lens(lens: Text) -> Text
%s  costs <= 60k tokens
  prompt """
  Inspect the current git diff and review modified files through the ${lens} lens.
  Verify behavioral claims against %s and cite exact file:line evidence.
  """

agent fn draft_verdict(findings: Text) -> Text
%s  costs <= 50k tokens
  prompt """
  Consolidate these parallel review findings into a prioritized PR verdict
  (APPROVE or REQUEST_CHANGES) with severity tags and concrete fixes:

  ${findings}
  """

agent fn refute_review(check: Text, verdict: Text) -> Text
%s  costs <= 40k tokens
  prompt """
  Challenge this PR review verdict under the ${check} criterion. Reject vague or
  unsubstantiated blockers:

  ${verdict}

  End your reply with a single verdict line: STANDS or REFUTED.
  """

mission pr_review {
  budget 350k tokens, $2, 15min

  let raw = par for lens in ["correctness and concurrency", "security and trust boundaries", "test coverage"] {
    review_lens(lens)
  }
  let draft = draft_verdict(raw)
  let verified = judge draft
    by refute_review("evidence accuracy"), refute_review("actionability")
    require 2 of 2
  emit verified
}
`, workerClause, verifyHint, workerClause, workerClause)
		},
	},
	{
		Name:           "bug-hunt",
		Title:          "Reproduce-First Bug Hunt & Verified Fix",
		Category:       "debug",
		Description:    "Triangulate root causes, lock in a regression test, implement the minimal fix in an isolated git worktree, and gate on tests.",
		Highlights:     []string{"reproduce-before-fix discipline", "worktree isolation", "auto-retry test verification gate"},
		DefaultFile:    "uta.yaml",
		SteerFile:      "bug-hunt.steer",
		OneLineCommand: "uta templates apply bug-hunt -o bug-hunt.yaml && uta run -f bug-hunt.yaml -y",
		workflowFn: func(worker, verifyCmd string, verifyAuto bool) string {
			return fmt.Sprintf(`# Recipe: bug-hunt — Reproduce-First Bug Hunt & Verified Fix
# Run:    uta run -f uta.yaml -y
version: 2
strategy: dag

goal: |
  Hunt down high-impact defects in this repository, lock the root cause with a
  deterministic regression test, implement the minimal fix inside an isolated
  worktree, and pass the repository test gate before merging back.

defaults:
  worker: %s
  planner: %s
  max_parallel: 2
  subtask_timeout: 10m
  timeout: 30m
  isolation:
    mode: worktree
    on_conflict: referee
    keep: on_failure

synthesis:
  worker: %s
  mode: merge

subtasks:
  - id: triage-hypotheses
    title: Scan failure surfaces and isolate root cause
    isolation: none
    prompt: |
      Inspect error paths, concurrency boundaries, recent git commits, and
      existing tests to identify the highest-confidence bug or fragile invariant.
      Document the exact trigger condition, affected files, and expected behavior.

  - id: regression-test
    title: Author deterministic regression test
    needs: [triage-hypotheses]
    isolation: worktree
    prompt: |
      Write or extend a focused unit/integration test that exercises the bug
      trigger identified in triage-hypotheses so regressions cannot slip back in.
      Keep test fixtures self-contained and fast.

  - id: verified-fix
    title: Apply minimal root-cause fix and pass verification gate
    needs: [regression-test]
    isolation: worktree
    gate:
      cmd: %s %s
      timeout: 10m
      retry_producer: true
      max_retries: 2
    prompt: |
      Implement the smallest, cleanest root-cause fix that satisfies the new
      regression test and preserves all existing behavior. Run the test suite
      and ensure zero regressions.

budget:
  max_wall_seconds: 1800
`, worker, worker, worker, verifyCmd, verifyGateComment(verifyAuto))
		},
		steerFn: func(workerClause, verifyHint string) string {
			return fmt.Sprintf(`#!/usr/bin/env -S uta mission run
// Recipe: bug-hunt — Multi-Surface Bug Discovery & Triage (.steer mission)

agent fn hunt_surface(surface: Text) -> Text
%s  costs <= 60k tokens
  prompt """
  Inspect the repository for real defects along the ${surface} surface.
  Report concrete reproducer steps, file:line root cause, and how to verify with %s.
  """

agent fn rank_bugs(candidates: Text) -> Text
%s  costs <= 50k tokens
  prompt """
  Deduplicate and rank these bug candidates by user impact and reproducibility,
  providing a minimal fix plan for each confirmed bug:

  ${candidates}
  """

mission bug_hunt {
  budget 300k tokens, $2, 15min

  let findings = par for surface in ["error handling and nil boundaries", "concurrency and state lifecycle", "input parsing and edge cases"] {
    hunt_surface(surface)
  }
  let report = rank_bugs(findings)
  emit report
}
`, workerClause, verifyHint, workerClause)
		},
	},
	{
		Name:           "test-gen",
		Title:          "Parallel Worktree Unit & Edge-Case Test Generator",
		Category:       "testing",
		Description:    "Map untested code paths and fan out isolated git-worktree workers to author table-driven and edge-case tests gated by your test suite.",
		Highlights:     []string{"parallel isolated worktrees", "AI Merge Referee on overlap", "gate-enforced passing tests"},
		DefaultFile:    "uta.yaml",
		SteerFile:      "test-gen.steer",
		OneLineCommand: "uta templates apply test-gen -o test-gen.yaml && uta run -f test-gen.yaml -y",
		workflowFn: func(worker, verifyCmd string, verifyAuto bool) string {
			return fmt.Sprintf(`# Recipe: test-gen — Parallel Worktree Unit & Edge-Case Test Generator
# Run:    uta run -f uta.yaml -y
version: 2
strategy: dag

goal: |
  Expand automated test coverage across under-tested code paths using parallel
  isolated git worktrees, ensuring every generated test file compiles and passes
  the verification gate before merging into the workspace.

defaults:
  worker: %s
  planner: %s
  max_parallel: 3
  subtask_timeout: 10m
  timeout: 30m
  isolation:
    mode: worktree
    on_conflict: referee
    keep: on_failure

synthesis:
  worker: %s
  mode: merge

subtasks:
  - id: coverage-map
    title: Partition untested packages into disjoint targets
    isolation: none
    prompt: |
      Inspect the repository layout and existing *_test files. Select two
      disjoint modules/packages (Group A: core domain/config logic; Group B:
      CLI/API/boundary error paths) with thin coverage so parallel workers edit
      non-overlapping test files.

  - id: core-table-tests
    title: Generate table-driven unit tests (Group A)
    needs: [coverage-map]
    isolation: worktree
    gate:
      cmd: %s %s
      timeout: 10m
      retry_producer: true
      max_retries: 2
    prompt: |
      Author idiomatic table-driven unit tests for the Group A core packages
      identified in coverage-map. Cover happy paths, empty inputs, and boundary
      values without modifying production behavior.

  - id: boundary-edge-tests
    title: Generate error-path and concurrency tests (Group B)
    needs: [coverage-map]
    isolation: worktree
    gate:
      cmd: %s %s
      timeout: 10m
      retry_producer: true
      max_retries: 2
    prompt: |
      Author focused edge-case, error-return, and cancellation/concurrency tests
      for the Group B packages identified in coverage-map. Ensure tests are
      deterministic and fast.

budget:
  max_wall_seconds: 1800
`, worker, worker, worker, verifyCmd, verifyGateComment(verifyAuto), verifyCmd, verifyGateComment(verifyAuto))
		},
		steerFn: func(workerClause, verifyHint string) string {
			return fmt.Sprintf(`#!/usr/bin/env -S uta mission run
// Recipe: test-gen — Coverage Gap Analysis & Test Plan (.steer mission)

agent fn map_gaps(focus: Text) -> Text
%s  costs <= 60k tokens
  prompt """
  Analyze the repository for untested functions and edge cases in ${focus}.
  Propose concrete table-driven tests verified via %s.
  """

agent fn compile_suite_plan(plans: Text) -> Text
%s  costs <= 50k tokens
  prompt """
  Merge these parallel test specifications into a disjoint, file-by-file test
  generation plan with exact test cases and assertions:

  ${plans}
  """

mission test_gen {
  budget 260k tokens, $2, 15min

  let raw = par for focus in ["core domain and parsing logic", "CLI, I/O, and error recovery"] {
    map_gaps(focus)
  }
  let plan = compile_suite_plan(raw)
  emit plan
}
`, workerClause, verifyHint, workerClause)
		},
	},
	{
		Name:            "security-audit",
		Title:           "Defense-in-Depth Security & Supply-Chain Audit",
		Category:        "security",
		Description:     "Coordinate parallel attack-surface, injection/execution, and auth/secret auditors, filtering false positives with exploitability checks.",
		Highlights:      []string{"OWASP + agentic boundary audit", "exploitability refutation", "compatible with --mode audit"},
		DefaultFile:     "uta.yaml",
		SteerFile:       "security-audit.steer",
		RecommendedMode: "audit",
		OneLineCommand:  "uta templates apply security-audit -o security-audit.yaml && uta --mode audit run -f security-audit.yaml -y",
		workflowFn: func(worker, verifyCmd string, verifyAuto bool) string {
			return fmt.Sprintf(`# Recipe: security-audit — Defense-in-Depth Security & Supply-Chain Audit
# Run:    uta --mode audit run -f uta.yaml -y
version: 2
strategy: dag

goal: |
  Conduct a defense-in-depth security audit of this repository covering external
  attack surfaces, command/path/query injection, authentication & secret
  hygiene, and dependency/configuration risks, producing verified findings with
  remediation guidance.

defaults:
  worker: %s
  planner: %s
  max_parallel: 3
  subtask_timeout: 10m
  timeout: 30m
  isolation:
    mode: auto
    keep: on_failure

synthesis:
  worker: %s
  mode: merge
  compact_over: 6000

subtasks:
  - id: attack-surface
    title: Enumerate untrusted inputs and privilege boundaries
    isolation: none
    prompt: |
      Map every untrusted input vector and privilege boundary in the repository:
      HTTP/RPC endpoints, CLI flags, config/YAML loaders, filesystem writes,
      subprocess execution, and external network calls.

  - id: exec-and-injection
    title: Audit subprocess, path traversal, and injection boundaries
    needs: [attack-surface]
    isolation: none
    prompt: |
      Audit all command execution, file path resolution, template rendering, and
      query/deserialization sites mapped in attack-surface for shell injection,
      path traversal, SSRF, or symlink escapes. Provide concrete proof-of-concept
      data flows for each finding.

  - id: auth-and-secrets
    title: Audit authz, CSRF/CORS, credentials, and secret redaction
    needs: [attack-surface]
    isolation: none
    prompt: |
      Audit authentication, origin/CSRF validation, file permissions (0600/0700),
      token storage, and log/error redaction. Flag hardcoded secrets or overly
      permissive defaults with file:line references.

  - id: triage-report
    title: Filter false positives and rank verified vulnerabilities
    needs: [exec-and-injection, auth-and-secrets]
    isolation: none
    gate:
      cmd: %s %s
      timeout: 10m
      retry_producer: false
    prompt: |
      Adversarially verify every candidate finding from upstream auditors.
      Discard speculative noise, classify confirmed issues by severity
      (CRITICAL, HIGH, MEDIUM, LOW), and provide minimal remediation diffs.

budget:
  max_wall_seconds: 1800
`, worker, worker, worker, verifyCmd, verifyGateComment(verifyAuto))
		},
		steerFn: func(workerClause, verifyHint string) string {
			return fmt.Sprintf(`#!/usr/bin/env -S uta mission run
// Recipe: security-audit — Adversarial Security Audit with Judge Refutation (.steer mission)

agent fn audit_domain(domain: Text) -> Text
%s  costs <= 60k tokens
  prompt """
  Audit the repository for concrete vulnerabilities in ${domain}.
  Cite exact file:line locations, untrusted input flow, and verification steps (%s).
  """

agent fn synthesize_advisory(raw: Text) -> Text
%s  costs <= 50k tokens
  prompt """
  Combine these security findings into a severity-ranked security advisory with
  concrete remediation patches:

  ${raw}
  """

agent fn refute_finding(lens: Text, advisory: Text) -> Text
%s  costs <= 40k tokens
  prompt """
  Scrutinize this security advisory through the ${lens} lens and reject
  theoretical claims that lack a reachable untrusted data flow:

  ${advisory}

  End your reply with a single verdict line: STANDS or REFUTED.
  """

mission security_audit {
  budget 380k tokens, $2, 15min

  let findings = par for domain in ["command execution and path traversal", "authentication, CSRF, and secret storage", "dependencies and unsafe defaults"] {
    audit_domain(domain)
  }
  let advisory = synthesize_advisory(findings)
  let verified = judge advisory
    by refute_finding("reachability"), refute_finding("remediation soundness")
    require 2 of 2
  emit verified
}
`, workerClause, verifyHint, workerClause, workerClause)
		},
	},
	{
		Name:           "refactor-safe",
		Title:          "Behavior-Preserving Isolated Refactor",
		Category:       "refactor",
		Description:    "Pin behavioral invariants first, execute modular refactoring in isolated git worktrees with AI Merge Referee, and gate every wave on tests.",
		Highlights:     []string{"baseline invariant check", "isolated git worktrees + referee merge", "gate-guarded zero-regression steps"},
		DefaultFile:    "uta.yaml",
		SteerFile:      "refactor-safe.steer",
		OneLineCommand: "uta templates apply refactor-safe -o refactor-safe.yaml && uta run -f refactor-safe.yaml -y",
		workflowFn: func(worker, verifyCmd string, verifyAuto bool) string {
			return fmt.Sprintf(`# Recipe: refactor-safe — Behavior-Preserving Isolated Refactor
# Run:    uta run -f uta.yaml -y
version: 2
strategy: dag

goal: |
  Execute a clean, behavior-preserving structural refactor across high-coupling
  modules using isolated git worktrees and strict test gates so public contracts
  and existing tests stay 100%% green at every wave.

defaults:
  worker: %s
  planner: %s
  max_parallel: 2
  subtask_timeout: 10m
  timeout: 30m
  isolation:
    mode: worktree
    on_conflict: referee
    conflict_retries: 2
    keep: on_failure

synthesis:
  worker: %s
  mode: merge

subtasks:
  - id: lock-invariants
    title: Verify baseline tests and map public API invariants
    isolation: none
    gate:
      cmd: %s %s
      timeout: 10m
      retry_producer: false
    prompt: |
      Identify the highest-friction duplication or coupling hotspot in the
      codebase and list every exported type, function signature, and CLI/API
      contract that MUST remain backward-compatible during refactoring.

  - id: structural-refactor
    title: Extract clean boundaries in isolated worktree
    needs: [lock-invariants]
    isolation: worktree
    gate:
      cmd: %s %s
      timeout: 10m
      retry_producer: true
      max_retries: 2
    prompt: |
      Perform the targeted refactoring identified in lock-invariants: simplify
      control flow, extract cohesive helpers, and eliminate duplication without
      altering observable behavior or weakening any existing tests.

  - id: polish-and-verify
    title: Update call sites, prune dead code, and re-verify
    needs: [structural-refactor]
    isolation: worktree
    gate:
      cmd: %s %s
      timeout: 10m
      retry_producer: true
      max_retries: 2
    prompt: |
      Clean up any remaining dead helpers or stale comments introduced during
      structural-refactor and confirm the full verification suite passes cleanly.

budget:
  max_wall_seconds: 1800
`, worker, worker, worker, verifyCmd, verifyGateComment(verifyAuto), verifyCmd, verifyGateComment(verifyAuto), verifyCmd, verifyGateComment(verifyAuto))
		},
		steerFn: func(workerClause, verifyHint string) string {
			return fmt.Sprintf(`#!/usr/bin/env -S uta mission run
// Recipe: refactor-safe — Invariant-Guarded Refactor Blueprint (.steer mission)

agent fn design_refactor(target: Text) -> Text
%s  costs <= 60k tokens
  prompt """
  Inspect ${target} and design a behavior-preserving refactoring plan that keeps
  exported contracts intact and passes %s at every step.
  """

agent fn check_invariants(lens: Text, plan: Text) -> Text
%s  costs <= 40k tokens
  prompt """
  Verify that this refactoring plan preserves backward compatibility under the
  ${lens} check:

  ${plan}

  End your reply with a single verdict line: STANDS or REFUTED.
  """

mission refactor_safe {
  budget 260k tokens, $2, 15min

  let plan = design_refactor("the highest-coupling modules in the current repository")
  let safe_plan = judge plan
    by check_invariants("public API compatibility"), check_invariants("incremental testability")
    require 2 of 2
  emit safe_plan
}
`, workerClause, verifyHint, workerClause)
		},
	},
	{
		Name:           "council-adr",
		Title:          "Multi-Agent Architecture Council & ADR Generator",
		Category:       "architecture",
		Description:    "Convene competing pragmatic vs. modular architecture advocates and a red-team critic to synthesize a decision-ready ADR.",
		Highlights:     []string{"competing design advocates", "adversarial red-team stress test", "decision-ready Markdown ADR"},
		DefaultFile:    "uta.yaml",
		SteerFile:      "council-adr.steer",
		OneLineCommand: "uta templates apply council-adr -o council-adr.yaml && uta run -f council-adr.yaml -y",
		workflowFn: func(worker, verifyCmd string, verifyAuto bool) string {
			return fmt.Sprintf(`# Recipe: council-adr — Multi-Agent Architecture Council & ADR Generator
# Run:    uta run -f uta.yaml -y
version: 2
strategy: dag

goal: |
  Convene an adversarial multi-agent architecture council to evaluate the next
  major evolution of this codebase, stress-test competing designs, and produce a
  decision-ready Architecture Decision Record (ADR).

defaults:
  worker: %s
  planner: %s
  max_parallel: 3
  subtask_timeout: 10m
  timeout: 30m
  isolation:
    mode: auto
    keep: on_failure

synthesis:
  worker: %s
  mode: merge
  compact_over: 6000

subtasks:
  - id: system-context
    title: Map current architecture, constraints, and bottlenecks
    isolation: none
    prompt: |
      Analyze the repository's package structure, data flow, extension points,
      and operational constraints. Identify the single most consequential
      architectural trade-off facing maintainers right now.

  - id: advocate-evolutionary
    title: Advocate pragmatic incremental architecture
    needs: [system-context]
    isolation: none
    prompt: |
      Argue the strongest case for an incremental, minimal-blast-radius design
      addressing the trade-off in system-context. Specify concrete interfaces,
      migration steps, and why complexity stays low.

  - id: advocate-modular
    title: Advocate clean modular target architecture
    needs: [system-context]
    isolation: none
    prompt: |
      Argue the strongest case for a clean-boundary modular architecture
      addressing the trade-off in system-context. Detail long-term extensibility,
      performance headroom, and invariant guarantees.

  - id: red-team-adr
    title: Red-team both proposals and draft final ADR
    needs: [advocate-evolutionary, advocate-modular]
    isolation: none
    gate:
      cmd: %s %s
      timeout: 5m
      retry_producer: false
    prompt: |
      Attack both proposals for hidden failure modes, migration hazards, and
      operational cost. Synthesize a crisp Architecture Decision Record (Context,
      Options Considered, Trade-Off Matrix, Decision, Consequences, Rollout Plan).

budget:
  max_wall_seconds: 1800
`, worker, worker, worker, verifyCmd, verifyGateComment(verifyAuto))
		},
		steerFn: func(workerClause, verifyHint string) string {
			return fmt.Sprintf(`#!/usr/bin/env -S uta mission run
// Recipe: council-adr — Adversarial Architecture Council & ADR (.steer mission)

agent fn argue_stance(stance: Text) -> Text
%s  costs <= 60k tokens
  prompt """
  Inspect the repository architecture (verified via %s) and argue the strongest
  technical proposal from the ${stance} perspective, naming concrete packages
  and interfaces.
  """

agent fn write_adr(debate: Text) -> Text
%s  costs <= 60k tokens
  prompt """
  Synthesize this multi-perspective architectural debate into a formal
  Architecture Decision Record (Context, Options, Trade-Offs, Decision,
  Consequences):

  ${debate}
  """

agent fn critique_adr(criterion: Text, adr: Text) -> Text
%s  costs <= 40k tokens
  prompt """
  Stress-test this ADR against ${criterion}. Reject hand-wavy designs that ignore
  real codebase constraints:

  ${adr}

  End your reply with a single verdict line: STANDS or REFUTED.
  """

mission council_adr {
  budget 380k tokens, $2, 15min

  let proposals = par for stance in ["pragmatic incremental evolution", "clean modular decoupling", "operational simplicity and failure recovery"] {
    argue_stance(stance)
  }
  let adr = write_adr(proposals)
  let ratified = judge adr
    by critique_adr("migration safety"), critique_adr("architectural clarity")
    require 2 of 2
  emit ratified
}
`, workerClause, verifyHint, workerClause, workerClause)
		},
	},
}

// All returns a copy of all 6 built-in multi-agent coordinator recipes.
func All() []Recipe {
	out := make([]Recipe, len(builtinRecipes))
	copy(out, builtinRecipes)
	return out
}

// Names returns the canonical names of all built-in recipes in display order.
func Names() []string {
	out := make([]string, len(builtinRecipes))
	for i, r := range builtinRecipes {
		out[i] = r.Name
	}
	return out
}

// Lookup finds a built-in recipe by case-insensitive name.
func Lookup(name string) (Recipe, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	for _, r := range builtinRecipes {
		if r.Name == key {
			return r, true
		}
	}
	return Recipe{}, false
}
