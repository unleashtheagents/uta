# Start in 10 Seconds: Quickstart, Natural-Language Goals, Recipes & Live Steering

`uta` is designed so you never have to choose between **zero-ceremony speed** and **full multi-agent coordination**. You can start in 10 seconds with zero flags — or zero API keys — and scale seamlessly up to repo-aware heterogeneous DAGs, isolated git worktrees, battle-tested workflow recipes, and live mid-flight operator steering.

---

## 1. Zero-Flag Natural-Language Entry (`uta "<goal>"`)

Pass any multi-word goal directly to `uta` — no subcommand or `-g` flag required:

```sh
# Fast <2s single-worker Direct turn (short question / single-file explanation)
uta "explain @README.md and summarize the package layout"

# Unquoted multi-word natural-language goal works too
uta explain how workspace isolation works

# Multi-step analysis -> Repo-Aware DAG Director (+ heterogeneous specialists when 2+ agents are installed)
uta "explain and audit this repo for concurrency and security risks"

# Mutating engineering goal -> Repo-Aware DAG + Auto-Isolated Git Worktrees
uta "add unit tests for uncovered edge cases in internal/paths" -y
```

### How the zero-latency intent router decides

`ClassifyGoalIntent` classifies your goal locally in microseconds (zero extra LLM pre-calls) and prints a transparent routing line so you always know what the coordinator chose:

| Goal Shape | Route Selected | Coordinator Behavior |
|---|---|---|
| Short single-step question or focused read (`what`, `why`, `how`, `explain @README.md`) | `[uta] route: direct turn` | Skips planner and synthesis overhead for an instant (`<2s`) single-worker turn with full tools and memory. |
| Multi-step analysis, audit, review, or repo-wide investigation | `[uta] route: director dag` | Builds a structural Repo Map, decomposes a dependency DAG, and routes across heterogeneous specialists (`claude`, `agy`, `codex`, `nebius`, `gemini`, …) when 2+ providers are available. |
| Multi-step mutating engineering task (`implement`, `refactor`, `fix`, `add`, `migrate`, `write`, …) | `[uta] route: director dag` + `auto-isolate` | Runs parallel mutating waves inside isolated git worktrees with hydrated dependencies and verification gates before merging back. |

### Optional flags & typo safety

- **Optional overrides on bare goals:** `-y` / `--yes` (auto-approve interactive `ask` tool prompts), `--worker <provider>`, `--direct` (force single-worker mode), `--plan` (pause in interactive **Director Plan Studio** before running), `--print-jsonl`, and `--mode <profile>` (`default`, `dev`, `ops`, `audit`, `research`).
- **Full governance parity:** Bare `uta "<goal>"` runs through the exact same `.uta/permissions.yaml` `ToolGate`, `Sentinel`, `uta limits` spend caps, OS `sandbox` (Seatbelt / `bubblewrap`), universal `uta undo` checkpoints, and SHA-256 hash-chained ledger as `uta run -g "<goal>"`.
- **Single-word CLI typo protection:** Single unknown tokens (`uta doctr`, `uta sessons`) are **never** sent to an LLM — Cobra rejects them immediately with `unknown command` and `Did you mean this?` suggestions.

---

## 2. Repo-Tailored Onboarding (`uta quickstart`) & Zero-Key Tour (`uta demo`)

### `uta quickstart` (aliases: `qs`, `start`)

Run `uta quickstart` inside any repository for a 1-screen coordinator readiness report and **3 starter missions tailored to your exact directory**:

```sh
# Inspect repo stack, test gate, and detected agents; pick [1/2/3/d] interactively in a TTY
uta quickstart

# Print the tailored 1-screen report and exit 0 (ideal for docs, scripts, and CI)
uta quickstart --non-interactive

# Launch starter mission 1 (or the zero-key demo) immediately
uta quickstart --run 1
uta quickstart --run demo

# Emit machine-readable JSON (workdir, languages, verify_cmd, available_providers, missions)
uta quickstart --json
```

`uta quickstart` runs `BuildRepoMap` and provider auto-detection in milliseconds to surface:
1. **Repository Stack & Verification Gate** — detected languages, indexed paths, and auto-detected test command (`go test ./...`, `npm test`, `pytest`, `cargo test`, etc.).
2. **Agent Coordinator Roster** — all ready CLI and API agents (`claude`, `agy`, `codex`, `gemini`, `nebius`, `openai`, `anthropic`, `ollama`, …), whether heterogeneous specialist routing is active (`2+` providers), or zero-key `uta demo` fallback when `0` providers are configured.
3. **Three Repo-Tailored Missions**:
   - **`[1]` Instant Architecture Brief** (`direct · <2s zero-overhead`)
   - **`[2]` Parallel Bug & Security Audit** (`director dag · heterogeneous specialists`)
   - **`[3]` Isolated Worktree Test Expansion** (`director dag · auto-isolated worktrees · gate: <verify_cmd>`)

### `uta demo` — Zero-Key 15-Second Offline Tour

Even on a fresh machine with **zero API keys and zero external CLIs installed**, you can experience `uta` end to end:

```sh
uta demo                          # 15s offline multi-agent DAG replay + real SHA-256 SQLite session
uta demo --instant                # instant zero-delay replay
uta serve --web --open --demo     # inspect the visual DAG, ledger & time-travel fork UI in your browser
```

---

## 3. Built-In Multi-Agent Coordinator Recipes (`uta templates`)

`uta` embeds **6 production-tested multi-agent recipes** (command aliases: `uta template`, `uta recipes`, `uta recipe`). Every recipe ships **both** a `version: 2` `uta.yaml` DAG workflow (with worktree isolation and verification gates) **and** a statically typed `.steer` mission program — automatically binding your detected default worker and repository test command when rendered.

```sh
# List all 6 built-in coordinator recipes (also `uta templates` or `uta templates list --json`)
uta templates list

# Inspect a rendered recipe (YAML workflow by default, or --format steer)
uta templates show pr-review
uta templates show council-adr --format steer

# Materialize into your workspace and run immediately
uta templates apply pr-review -o pr-review.yaml && uta run -f pr-review.yaml -y
uta templates apply security-audit -o security-audit.yaml && uta --mode audit run -f security-audit.yaml -y
uta templates apply council-adr -o council-adr.steer && uta mission run council-adr.steer
```

### Recipe catalog

| Recipe | Category | What It Coordinates | Recommended 1-Line Run |
|---|---|---|---|
| `pr-review` | `review` | Fans out 3 parallel review lenses (correctness, security, test coverage) over your git diff, runs verification checks, and synthesizes an actionable `file:line` ship/block verdict. | `uta templates apply pr-review -o pr-review.yaml && uta run -f pr-review.yaml -y` |
| `bug-hunt` | `debug` | Triangulates root causes, locks in a failing-then-passing regression test, and applies the minimal fix inside an isolated git worktree gated on your test suite. | `uta templates apply bug-hunt -o bug-hunt.yaml && uta run -f bug-hunt.yaml -y` |
| `test-gen` | `testing` | Maps uncovered edge cases and fans out parallel isolated-worktree workers (with `on_conflict: referee`) to write table-driven tests gated on passing execution. | `uta templates apply test-gen -o test-gen.yaml && uta run -f test-gen.yaml -y` |
| `security-audit` | `security` | Coordinates parallel attack-surface, OWASP injection/execution, and auth/secret boundary auditors with exploitability filtering (pairs with `--mode audit`). | `uta templates apply security-audit -o security-audit.yaml && uta --mode audit run -f security-audit.yaml -y` |
| `refactor-safe` | `refactor` | Pins behavioral invariants first, executes modular refactoring across isolated git worktrees with AI Merge Referee reconciliation, and gates every wave on tests. | `uta templates apply refactor-safe -o refactor-safe.yaml && uta run -f refactor-safe.yaml -y` |
| `council-adr` | `architecture` | Convenes competing pragmatic vs. modular architecture advocates plus an adversarial red-team critic to synthesize a decision-ready Markdown ADR. | `uta templates apply council-adr -o council-adr.yaml && uta run -f council-adr.yaml -y` |

### `uta templates` flags

- **`uta templates list [--json]`** — tabular or JSON catalog of all 6 embedded recipes.
- **`uta templates show <name> [--worker <provider>] [--format yaml|steer] [--json]`** — previews the rendered workflow or `.steer` source (`uta templates show council-adr.steer` auto-selects `steer` format).
- **`uta templates apply <name> [-o <path>] [--worker <provider>] [--overwrite] [--format yaml|steer]`** — writes the rendered file safely (refusing to clobber an existing file unless `--overwrite` is passed; `-o <file>.steer` auto-selects `.steer` format).

---

## 4. Live Mid-Flight Operator Steering (`/steer` & `POST /api/sessions/steer`)

When a multi-wave DAG is mid-flight, you should never have to hit `Ctrl-C` and throw away active parallel worktrees just to refine an architectural constraint. `uta` includes a **cross-process SQLite Whiteboard steering mailbox** (`steer:notes:<sessionID>` and `steer:pause:<sessionID>`) that lets you nudge or cleanly pause a running DAG between waves from `uta shell`, a second terminal, or **Web Mission Control**.

### How wave-boundary steering works

1. **Zero disruption to in-flight workers** — active Wave $k$ workers finish their current subtask and verification gate cleanly without mid-tool interruption.
2. **Inter-wave drain & trajectory audit** — at the barrier right after Wave $k$ finishes (and before Wave $k+1$ or final synthesis dispatches), the Supervisor drains newly posted notes, records each once in the SHA-256 trajectory ledger (`{"type":"operator_steer","note":"..."}`), and injects a cumulative `## Live Operator Steering` directive block into every downstream wave prompt and final synthesis.
3. **Clean pause-after-wave & lossless resume** — if a pause signal is posted, `uta` finishes the current wave, preserves 100% of completed `result_ref` outcomes in SQLite, and halts cleanly so you can inspect diffs and resume later with `uta run --resume-session <id>` at zero wasted token cost.

### Steering from `uta shell`

Open `uta shell` (in the same session or in a second terminal attached via `/use <session-id>`):

```text
uta> /steer Use internal/paths helpers instead of os.UserHomeDir and keep public signatures intact
uta> /steer pause
```

- `/steer <note>` appends a live guidance note to the active or most-recent session.
- `/steer pause` signals the active DAG run to pause cleanly as soon as its current wave completes (resume anytime via `uta run --resume-session <id>`).

### Steering from Web Mission Control (`uta serve --web`)

In `uta serve --web --open`, click any active or paused session to open the **Session DAG Inspector**:
- Type guidance into the **Live Director Steer** bar and click **Send Guidance**, or click **Pause Next Wave**.
- Programmatic / localhost HTTP clients can call **`POST /api/sessions/steer`** directly (protected by same-origin localhost CSRF checks and advertised under `endpoints.steer` in `/.well-known/agent-card.json`):

```sh
curl -sS -X POST http://127.0.0.1:8080/api/sessions/steer \
  -H 'Content-Type: application/json' \
  -H 'Origin: http://127.0.0.1:8080' \
  -d '{"session_id":"latest","note":"Prefer table-driven tests and do not add external dependencies","pause_after_wave":false}'
```

See [`shell.md`](shell.md) and [`web-dashboard.md`](web-dashboard.md) for full interactive shell and HTTP control-plane details.
