# Cross-Vendor Best-of-N Tournaments (`uta race`) & Pre-Flight Planning (`uta plan` / `/grill`)

`uta` pairs two high-leverage workflows that improve solution quality before
changes touch your working tree:

1. **`uta race`** — pit 2+ competing providers or models against the exact same
   goal in isolated git worktrees, verify every candidate inside the OS sandbox
   with **`verifyguard`** anti-tamper disqualification, optionally rank clean
   survivors with a cross-vendor **`--judge`**, and atomically integrate your
   chosen winner.
2. **`uta plan --interview` & `uta shell` `/grill`** — run a strictly read-only
   pre-flight requirements interview grounded in your repository map, capture
   decisions and a subtask DAG in a versionable **`.uta/plans/<slug>.md`**
   artifact, refine it in Director Plan Studio if desired, and execute it with
   `uta run --plan-file`.

---

## 1. Cross-Vendor Best-of-N Tournaments (`uta race`)

When a bug fix, refactor, or performance optimization has multiple viable
designs, guessing a single vendor upfront leaves quality on the table.
`uta race` runs N candidates concurrently in isolated worktrees, scores them
against real tests and an optional cross-vendor judge, and lets you inspect
diffs side-by-side before merging a single line.

### Quick Start

```sh
# Race Claude, Codex, and Gemini concurrently with test verification and judge scoring
uta race -g "Fix rate limiter race condition" --workers claude,codex,gemini --verify 'go test -race ./...' --judge claude

# Race two instances of the same provider (auto-disambiguated as claude-1, claude-2) and auto-integrate the winner
uta race -g "Optimize SQL query latency" --workers claude,claude --verify 'go test ./...' --pick

# Pin specific provider:model pairs with a custom rubric
uta race -g "Refactor auth token parser" --workers claude,codex,nebius:ultra --verify 'go test ./...' --judge claude --rubric "Minimal diff, zero new dependencies, strict boundary tests"

# List, inspect diffs, pick a winner, and clean up worktrees
uta race list
uta race list --json
uta race show <race-id> --diff
uta race pick <race-id> <candidate-id>
uta race clean <race-id>
```

### How a Race Executes

```text
base repo ──▶ private-index snapshot ──▶ N isolated git worktrees (CoW / symlink dep hydration)
                                                  │
                                    concurrent worker execution
                                                  │
                                    temp-index diff vs base HEAD (256 KiB cap)
                                                  │
                                    sandboxed --verify + verifyguard anti-tamper audit
                                                  │
                                    optional --judge (0.0–1.0 JSON) + deterministic ranking
                                                  │
                          <stateDir>/races/<race-id>.json  ──▶  uta race pick / Web Races tab
```

1. **Isolated CoW Worktrees (`internal/workspace`).** Each candidate runs in its
   own git worktree created from a non-destructive private-index snapshot of
   your working directory (leaving your real `HEAD`, index, and branches
   untouched). Dependencies (`node_modules`, `.venv`, `venv`, `vendor`) are
   hydrated automatically (supporting APFS `clonefile` / Linux Btrfs & XFS
   `--reflink=always` Copy-on-Write clones via `UTA_ISOLATION_COW=1` and
   `.worktreeinclude` bootstrap files). Duplicate worker entries such as
   `--workers claude,claude` are automatically labeled `claude-1`, `claude-2`;
   `provider:model` specs (for example `nebius:ultra`) are also supported.
2. **Non-Destructive Diff Capture.** Each candidate's diff (`diff_stat`,
   `diff_unified`, `changed_files`) is captured against the base snapshot using
   a temporary git index, capped at `256 KiB` (`MaxRaceDiffBytes`) per
   candidate so persisted race records stay compact and fast to render.
3. **Sandboxed `--verify` + `verifyguard` Anti-Tamper Disqualification.** When
   `--verify` is set, `uta` snapshots protected test, lint, and CI files via
   [`verifyguard`](verify-guard.md) before running candidates, executes
   `--verify` inside `sandbox.Current()`, and audits every candidate worktree.
   Any candidate that weakens or deletes tests, adds lint suppressions, or
   modifies frozen CI config is marked `verify_tampered: true`,
   `verify_passed: false`, and `status: "tampered"` (`TAMPERED` in CLI and Web
   UI). Tampered candidates are **strictly disqualified** from recommendation —
   even if a judge scored them higher — and `uta race pick` /
   `POST /api/races/{id}/pick` refuse to integrate them.
4. **Cross-Vendor Judge Ranking & Deterministic Tie-Breaking.** When `--judge`
   is specified, `uta` invokes that provider with `provider.RoleJudge` (and
   optional `--rubric`) to score every candidate on a `0.0`–`1.0` scale with a
   concise rationale. Winner selection enforces a strict preference order:
   1. Clean, error-free, non-tampered candidates that passed `--verify` (when
      configured). Failed or tampered candidates are never recommended.
   2. Higher judge score (breaking ties in favor of the judge's explicit
      `recommended_id` when `--judge` ran).
   3. Deterministic fallback when no judge ran or scores tie: fewer changed diff
      lines → fewer changed files → lower USD cost → lower latency → original
      worker order.
5. **Atomic Persistence & Integration.** Every tournament persists atomically to
   `<stateDir>/races/<race-id>.json` (with path-confined `race-id` validation
   rejecting traversal). By default (without `--pick`), candidate worktrees stay
   on disk so you can immediately run `uta race show <race-id> --diff` and
   `uta race pick <race-id> <candidate-id>` (or omit `<candidate-id>` to pick
   the recommended winner). `IntegrateRaceWinner` merges the winner into your
   repo atomically via `workspace.Integrate`, updates `picked_id` and `status`
   (`integrated`), and cleans up losing worktrees unless `--keep-worktrees` is
   passed.
6. **Web Control Plane Diff Picker.** All recorded tournaments appear in the
   **Races (Best-of-N)** sub-tab under `#/worktrees` (`GET /api/races`,
   `GET /api/races/{id}`, `POST /api/races/{id}/pick`) with Unified/Split diff
   comparison, `TAMPERED` alerts, and 1-click **Pick & Integrate**. See
   [`docs/web-dashboard.md`](web-dashboard.md).

### `uta race` CLI Reference

| Command | Flags & Notes |
|---|---|
| `uta race` | `-g`/`--goal <text>` (required), `--workers <csv>` (2+ workers; defaults to up to 3 detected providers), `--verify <cmd>`, `--judge <provider[:model]>`, `--rubric <text>`, `--pick` (auto-integrate recommended winner), `--keep-worktrees` (retain worktrees after `--pick`, or pass `--keep-worktrees=false` to clean immediately), `--timeout <dur>` (default `15m`), `--workdir <dir>`, `--pre-approve <csv>`, `--json`, plus global `--mode <profile>`. |
| `uta race list` | `--json`. Lists persisted tournaments newest-first (`RACE ID`, `STATUS`, `CANDIDATES`, `RECOMMENDED`, `PICKED`, `CREATED`, `GOAL`). |
| `uta race show <race-id>` | `--diff` (include per-candidate `diff_stat`, unified diff, and failed verify output), `--json`. |
| `uta race pick <race-id> [<candidate-id>]` | `--keep-worktrees`, `--json`. Integrates `<candidate-id>` (or `recommended_id` if omitted) atomically; refuses tampered candidates. |
| `uta race clean <race-id>` | `--json`. Removes all remaining worktrees for `<race-id>` and updates its status to `cleaned`. |

---

## 2. Pre-Flight Requirements Interview & Plan Artifacts (`uta plan` / `/grill`)

Ambiguous goals waste tokens when workers make conflicting architectural
assumptions across parallel subtasks. `uta plan --interview` (and `/grill` in
`uta shell`) inspects your repository **strictly read-only**, asks 1–7 targeted
codebase-grounded clarifying questions with recommended defaults, synthesizes a
reviewable Markdown plan & DAG artifact at `.uta/plans/<slug>.md`, and lets you
review, version-control, and execute it cleanly via `uta run --plan-file`.

### Quick Start

```sh
# Interactive pre-flight interview -> optional Director Plan Studio -> .uta/plans/<slug>.md
uta plan -g "Add OAuth2 PKCE login" --interview

# Open Director Plan Studio directly before saving
uta plan -g "Refactor webhook retry queue" --interview --studio

# Non-interactive CI / script mode accepting all recommended defaults
uta plan -g "Add Redis rate limiter" --interview --accept-defaults --json

# Cap clarifying questions and target a specific planner worker
uta plan -g "Migrate sessions table to WAL snapshots" --interview --worker claude --max-questions 5

# List, inspect, and execute saved plan artifacts
uta plan list
uta plan show add-oauth2-pkce-login
uta run --plan-file .uta/plans/add-oauth2-pkce-login.md
```

### Strictly Read-Only Pre-Flight Guarantee

Both question generation (`GenerateGrillQuestions`) and artifact synthesis
(`SynthesizePlanArtifact`) inspect the repository strictly read-only:

- Repository context is built with `BuildRepoMap` bounded by `--context-budget`
  (default `4000` tokens).
- Planner invocations run with `provider.RolePlanner`, explicit mutating-tool
  denylist (`Write`, `Edit`, `MultiEdit`, `NotebookEdit`, `Bash`, `write_file`,
  `edit_file`, `delete_file`, `run_command`, `apply_patch`), and a defensive
  read-only `ToolGate` allowing only read/search inspection tools.

### Interactive Q&A & Plan Studio Editing

- Questions are presented one at a time with rationale and concrete options.
- Option **`[1]`** is always marked **`(Recommended)`** — press `Enter` to
  accept it, type a choice number, or type custom free-form requirements.
- Passing **`--accept-defaults`** selects option `[1]` for every question
  non-interactively and skips the interactive Plan Studio prompt.
- Passing **`--studio`** (or answering `y` at the post-synthesis prompt) opens
  **Director Plan Studio**, where you can reassign workers (`w id=agent`),
  attach/clear test gates (`g id=cmd`), edit (`e id`), add (`a title`), drop
  (`x id`), or save under a custom slug (`s [slug]` / `save [slug]`) before
  writing the artifact.

### Plan Artifact Format (`.uta/plans/<slug>.md`)

Plans are saved as clean, Git-friendly Markdown documents with YAML frontmatter
that round-trip losslessly through `RenderPlanArtifactMarkdown` and
`ParsePlanArtifactMarkdown`. Slugs are strictly sanitized (`SanitizePlanSlug`)
and reject path traversal (`../`, `/`, `\`, hidden files, or NUL bytes).

````markdown
---
slug: add-oauth2-pkce-login
goal: Add OAuth2 PKCE login
created_at: 2026-12-29T20:00:00Z
planner_worker: claude
summary: Implement OAuth2 PKCE authorization flow with state/verifier validation and unit tests.
---

# Plan: add-oauth2-pkce-login

## Goal

Add OAuth2 PKCE login

### Summary

Implement OAuth2 PKCE authorization flow with state/verifier validation and unit tests.

## Clarifications

### q1: Where should PKCE code verifiers be persisted across redirects?
- **Answer:** Signed HttpOnly cookie with 10m TTL
- **Default Used:** true

## Constraints

- Keep existing session cookie format backward-compatible.

## Acceptance Criteria

- PKCE S256 challenge/verifier validation covered by unit tests.

## Subtasks

### s1: Implement PKCE verifier and callback handler
- **Worker:** claude
- **Files:** `internal/auth/pkce.go`, `internal/auth/callback.go`
- **Gate:** `go test ./internal/auth/...`

```prompt
Implement S256 PKCE verifier generation and callback exchange using signed HttpOnly cookies.
```

## Verification

- `go test ./internal/auth/...`
````

Because the artifact is plain Markdown, teams can review it in a pull request,
hand-edit constraints or subtask prompts, and then execute the exact DAG with
(automatically loading the saved goal, subtask DAG, and verification commands
unless `--verify` is explicitly overridden):

```sh
uta run --plan-file .uta/plans/add-oauth2-pkce-login.md
```

### Interactive Shell `/grill` & `/run`

Inside [`uta shell`](shell.md), run `/grill <goal>` (with Tab completion) to
launch the same read-only pre-flight interview, optional Plan Studio pass, and
`.uta/plans/<slug>.md` save flow directly from your REPL session (using your
active shell worker, workdir, and profile environment), then execute the saved
artifact immediately with `/run .uta/plans/<slug>.md`.

### `uta plan` CLI Reference

| Command | Flags & Notes |
|---|---|
| `uta plan [goal]` | `-g`/`--goal <text>`, `--interview` (run pre-flight clarifying Q&A before synthesis), `--worker <provider>`, `--max-questions <1..7>` (default `4`), `--accept-defaults` (non-interactive defaults + skip Plan Studio), `--studio` (open Director Plan Studio directly; `--studio=false` skips prompt), `--out <path>` (override default `.uta/plans/<slug>.md`), `--context-budget <tokens>` (default `4000`), `--timeout <dur>` (default `3m`), `--workdir <dir>`, `--json`. |
| `uta plan list` | `--workdir <dir>`, `--json`. Lists saved `.uta/plans/*.md` artifacts newest-first. |
| `uta plan show <slug>` | `--workdir <dir>`, `--json`. Prints the saved Markdown artifact (or structured JSON with `--json`). |
