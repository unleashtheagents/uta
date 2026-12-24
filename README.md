# uta — unleash the agents

[![ci](https://github.com/unleashtheagents/uta/actions/workflows/ci.yml/badge.svg)](https://github.com/unleashtheagents/uta/actions/workflows/ci.yml) [![release](https://github.com/unleashtheagents/uta/actions/workflows/release.yml/badge.svg)](https://github.com/unleashtheagents/uta/actions/workflows/release.yml) [![install channels](https://github.com/unleashtheagents/uta/actions/workflows/install-channels.yml/badge.svg)](https://github.com/unleashtheagents/uta/actions/workflows/install-channels.yml)

**The AI Director & Multi-Agent Coordinator.** A pure-Go (`CGO_ENABLED=0`) single binary that sits above your coding-agent CLIs and cloud/local model endpoints — decomposing engineering goals into repo-aware DAGs, casting subtasks across heterogeneous specialist agents (`claude`, `agy`, `codex`, `gemini`, **Nebius Token Factory × NVIDIA Nemotron**, OpenAI, Anthropic, OpenRouter, Groq, local Ollama/LM Studio, and declarative `kind: acp` agents), isolating parallel edits in zero-collision git worktrees, enforcing pre-execution safety and anti-tamper verification gates, steering active waves live mid-flight, and sealing every trajectory into a SHA-256 hash-chained SQLite ledger.

## Start in 10 Seconds

Install the single binary, drop into any repo, and talk to `uta` in plain English — zero flags to memorize, and zero API keys needed to try the offline tour:

```sh
# 1. Install (Homebrew, curl, or Go)
brew install unleashtheagents/tap/uta

# 2. See tailored missions for THIS repo (or run a 15s zero-key offline tour)
uta quickstart                         # detects repo stack, test gate & installed agents -> 3 tailored missions
uta demo                               # zero API keys & zero CLIs required: DAG + worktrees + Sentinel + ledger

# 3. Just type your goal — uta auto-routes fast <2s answers vs. multi-agent isolated DAGs
uta "explain @README.md and summarize the architecture"
uta "explain and audit this repo for concurrency and security risks"
uta "add unit tests for uncovered edge cases in internal/paths" -y

# 4. Or apply one of 6 battle-tested multi-agent recipes (pr-review, bug-hunt, test-gen, security-audit, refactor-safe, council-adr)
uta templates list
uta templates apply pr-review -o pr-review.yaml && uta run -f pr-review.yaml -y
```

Full 10-second onboarding & recipes playbook: [`docs/quickstart-and-templates.md`](docs/quickstart-and-templates.md).

## Why uta vs. just using a single agent CLI?

A single coding CLI (`claude`, `agy`, `codex`, `gemini`) excels at one prompt in one directory on one vendor. `uta` is the **AI Director control plane** above them:

- **10-second zero-flag entry, `uta quickstart`, 6 built-in recipes & zero-key `uta demo`.** Pass any natural-language goal directly (`uta "explain and audit this repo"`): short single-step questions dispatch as `<2s` Direct turns, while multi-step or mutating goals automatically unleash Repo-Aware DAG planning, heterogeneous specialists, and isolated git worktrees (while preserving Cobra typo suggestions on single-word typos like `uta doctr`). Run `uta quickstart` for 3 missions tailored to your repo's stack and test gate, `uta templates` for 6 ready-to-run `uta.yaml` / `.steer` coordinator recipes, or `uta demo` right after install with zero API keys. Five MissionProfiles (`default`, `dev`, `ops`, `audit`, `research`) ship compiled into the binary (`uta mode list`, `--mode dev`). See [`docs/quickstart-and-templates.md`](docs/quickstart-and-templates.md).
- **Repo-aware DAG planning, Director Plan Studio, live mid-flight steering & dynamic `UTA_REPLAN:`.** Grant the planner read-only scout exploration (`--scout`), route subtasks across your installed specialist roster (`--heterogeneous`), and pause in **Director Plan Studio** (`--plan`, or `/studio` in `uta shell`) to inspect execution waves, reassign `@worker` agents, attach or clear test gates, edit prompts, or append/drop subtasks before spending worker tokens. Once running, steer downstream waves live without aborting active workers via `/steer <note>` (`/steer pause`) in `uta shell` or **`POST /api/sessions/steer`** in Web Mission Control, while workers themselves can request bounded, acyclicity-checked mid-wave DAG expansion (`UTA_REPLAN:`). Enforce hard run ceilings with `--budget-usd` and `--budget-tokens`, and recover or resume paused DAGs without re-paying completed nodes via `uta run --resume-session <id>`.
- **Zero-config universal providers, downstream `kind: acp` & portable handoff.** Built-in drivers for **Claude Code (`claude`)**, **Google Antigravity (`agy`)**, **OpenAI Codex (`codex`)**, **Gemini CLI (`gemini`)**, and **Nebius Token Factory (`nebius`)**, automatic zero-config detection of `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `OPENROUTER_API_KEY`, `GROQ_API_KEY`, and local **Ollama** (`OLLAMA_HOST` / `UTA_OLLAMA_MODEL` / `UTA_DETECT_LOCAL=1`) or **LM Studio** (`LMSTUDIO_HOST` / `UTA_LMSTUDIO_MODEL`), plus declarative **`kind: acp`** YAML descriptors that drive any ACP JSON-RPC 2.0 agent CLI with pre-execution `session/request_permission` bridging onto `uta`'s `ToolGate`. HTTP chat transcripts persist on disk, and `uta resume` constructs a **Portable Session Briefing Envelope** so you can start a multi-subtask DAG on `claude` and follow up seamlessly on `agy`, `codex`, or `nebius`. See [`docs/openai-providers.md`](docs/openai-providers.md).
- **Smart auto-isolation, CoW dependency cloning, AI Merge Referee & universal `uta undo`.** With `--isolate` or `--auto-isolate` (`UTA_ISOLATION=auto`), parallel waves execute in private git worktrees with zero-copy dependency hydration (`node_modules`, `.venv`, `venv`, `vendor` + `.worktreeinclude` — or opt-in APFS `cp -cR` / Linux Btrfs/XFS `--reflink=always` Copy-on-Write clones via `UTA_ISOLATION_COW=1`) and per-worker port namespacing (`UTA_WORKER_PORT_BASE`). Overlapping parallel edits can be reconciled automatically via `--on-conflict referee` (AI Merge Referee + gate verification), and `uta undo` rolls back file mutations across **every** provider (both HTTP tool loops and external CLIs like `claude`/`codex`/`agy`). See [`docs/isolation.md`](docs/isolation.md).
- **Pre-execution governance, Claude `PreToolUse` hooks, OS sandboxing, `uta issue run` & OWASP ASI01 shield.** Every entry point enforces unified capability gates (`.uta/permissions.yaml`, MissionProfiles, synchronous Claude Code `--settings` `PreToolUse` policy hooks + `--disallowedTools`, and ACP `session/request_permission` interception), user spend caps (`uta limits`), OS-level sandboxing (Seatbelt on macOS, `bubblewrap` on Linux — [`docs/sandbox.md`](docs/sandbox.md)), anti-tamper verify guards that reject weakened or deleted tests ([`docs/verify-guard.md`](docs/verify-guard.md)), OWASP ASI01 cryptographic nonce fencing & prompt-injection scanning across untrusted web outputs and **`uta issue run`** GitHub Issue-to-PR pipelines ([`docs/optimize-and-issues.md`](docs/optimize-and-issues.md)), and `uta pr watch` autonomous CI repair ([`docs/pr-watch.md`](docs/pr-watch.md)).
- **Tamper-evident SHA-256 ledger.** Every recorded event chains the SHA-256 digest of its predecessor back to the principal and surface that started the run. `uta ledger verify` detects any edited, deleted, or inserted event. See [`docs/ledger.md`](docs/ledger.md).
- **Three-protocol control plane (Web SSE + Live Steer + Time-Travel Forking + ACP + MCP + A2A).** Launch `uta serve --web --open --demo` for real-time SSE Mission Control (visual DAG & SHA-256 ledger inspector, **Live Director Steer** via `POST /api/sessions/steer`, **⑂ Fork from here** time-travel DAG node forking via `POST /api/sessions/fork`, browser goal launcher, live HITL inbox), `uta serve --acp` to drive `uta` natively as an AI Director inside **Zed, JetBrains, Neovim, and VS Code**, `uta serve --mcp` / `uta serve --mcp-http` (`/mcp`) for stdio and Streamable HTTP MCP, and `/.well-known/agent-card.json` for A2A discovery. See [`docs/web-dashboard.md`](docs/web-dashboard.md) and [`docs/mcp-server.md`](docs/mcp-server.md).
- **Compounding intelligence, active blackboards, GEPA `uta optimize` & `.steer`.** Author statically checked agent programs in `.steer` with linear budgets, dynamic `par for x in expr` map-reduce fan-out, `dedupe` / `split_lines` / `recall_memory` combinators, and a built-in LSP (`uta mission lsp`) serving live SQLite `p50`/`p95` token, USD, and latency hover telemetry. Parallel workers coordinate discoveries mid-wave through `whiteboard_write` / `whiteboard_read` / `memory_recall` tools ([`docs/memory-rag.md`](docs/memory-rag.md)), convene N-agent adversarial reviews (`uta discuss --council`), consolidate facts (`uta memory dream`), distill passing runs into portable `.agents/skills/<slug>/SKILL.md` playbooks (`uta skills crystallize`), export redacted regression suites (`uta eval export`), and evolve `MissionProfile` guardrails along the cost-pass-rate Pareto frontier via **`uta optimize`** ([`docs/optimize-and-issues.md`](docs/optimize-and-issues.md)).

## Install

```sh
# Homebrew (macOS / Linux)
brew install unleashtheagents/tap/uta

# curl | sh
curl -fsSL https://unleashtheagents.ai/install.sh | sh

# Go toolchain
go install github.com/unleashtheagents/uta/cmd/uta@latest
```

## First run (0 to 60 seconds)

```sh
uta quickstart --non-interactive       # inspect repo stack, verify gate, ready agents & 3 tailored starter missions
uta demo                               # 15-second zero-key AI Director tour: DAG plan, worktrees, Sentinel block, real SQLite ledger
uta serve --web --open --demo          # explore live SSE Web Mission Control, visual DAG, live steer & SHA-256 ledger inspector
uta setup                              # optional 1-minute wizard: Nebius Token Factory key, daily USD cap, optional Tavily key
uta                                    # in a terminal: opens the interactive AI Director shell (/steer, /studio, Tab completion)
uta "summarize this repo in 5 bullets" # zero-flag natural-language entry (auto-selects best provider + live cost footer)
```

Every priced run ends with an exact sub-cent usage footer such as `[uta] nebius: ultra 2 calls $0.0015 · super 1 call $0.0008 · saved 45% vs all-Ultra`.

## 60-second AI Director tour

```sh
# Onboarding, quickstart, recipes, modes & zero-config providers
uta quickstart                                        # 1-screen repo stack + ready agents + interactive [1/2/3/d] launcher
uta templates list                                    # 6 built-in recipes: pr-review, bug-hunt, test-gen, security-audit, refactor-safe, council-adr
uta templates show pr-review                          # preview rendered DAG workflow bound to your detected default agent & test gate
uta hello                                             # environment snapshot + guided next commands
uta demo --instant                                    # zero-key offline multi-agent DAG replay
uta doctor                                            # verify git, sandbox, ledger, and detected agents
uta mode list                                         # 5 built-in MissionProfiles: default, dev, ops, audit, research
uta providers                                         # list detected CLIs (claude, agy, codex, gemini), ACP agents & API endpoints
uta providers add ollama --model llama3.3             # register local Ollama or any OpenAI-compatible endpoint

# Zero-flag natural-language goals, Plan Studio, isolation & recovery
uta "explain and audit this repo"                     # zero-flag NL entry: auto-routes <2s direct vs. repo-aware multi-agent DAG
uta run -g "summarize this repo in 5 bullets"         # explicit run subcommand (worker auto-selected)
uta run -g "harden HTTP auth and add tests" --plan --scout --heterogeneous
uta run -g "build pipeline" --strategy dag --budget-usd 0.50 --budget-tokens 200000 -y
uta run -g "add tests for every package" --auto-isolate --on-conflict referee --verify 'go test ./...'
UTA_ISOLATION_COW=1 uta run -g "upgrade dependencies and run tests" --isolate --verify 'go test ./...'
uta run --resume-session 1a2b3c4d                     # resume crashed or wave-paused DAGs without re-running completed subtasks
uta resume latest -g "now cross-check edge cases" --worker agy   # portable cross-provider session handoff
uta undo --diff                                       # preview net workspace edits across CLI or HTTP agents; `uta undo` reverts

# PR automation, GitHub Issue-to-PR, CI watch & interactive shell (with live /steer)
uta pr -g "add rate limiting" --verify 'go test ./...'
uta issue run 42 --verify 'go test ./...' --dry-run   # OWASP ASI01 nonce-fenced GitHub Issue-to-PR preview
uta issue run 42 --worker claude --verify 'go test ./...' --draft
uta pr watch --verify 'go test ./...'                 # watch GitHub CI; feed failed logs to worker, repair, push
uta shell                                             # interactive shell: Tab completion, /steer, /studio, /direct, @agent, @file

# Control plane: SSE Web Mission Control, ACP IDE server, HTTP MCP & ledger
uta serve --web --open --demo --port 8080             # real-time SSE Web Mission Control + /mcp + /.well-known/agent-card.json
uta serve --acp                                       # Agent Client Protocol server for Zed, JetBrains, Neovim & VS Code
uta serve --mcp-http --port 8080                      # standalone Streamable HTTP MCP server at http://127.0.0.1:8080/mcp
uta sessions                                          # list recorded runs
uta trajectory latest                                 # full chronological event timeline (also --format otlp)
uta ledger verify latest                              # verify cryptographic SHA-256 event hash chain

# Adversarial councils, compounding memory, GEPA optimize, skills & .steer
uta discuss -t "monolith or microservices for this repo?" --council
uta recall "rate limiter design" --k 5                # hybrid BM25 + sqlite-vec KNN recall (Gemini/OpenAI/Nebius/Ollama embeddings)
uta memory dream                                      # consolidate & deduplicate institutional-memory facts
uta skills list                                       # discover AGENTS.md, CLAUDE.md, GEMINI.md & SKILL.md playbooks
uta skills crystallize latest                         # distill a passing session into .agents/skills/<slug>/SKILL.md
uta eval export latest -o regression.yaml             # export secret-redacted regression eval case from a real session
uta optimize --mode dev --limit 20 --dry-run          # GEPA reflective trajectory analysis & Pareto profile patch preview
uta optimize --mode dev -f regression.yaml --apply    # score against eval suite & apply winning .uta/profiles/dev.yaml
uta mission check examples/hello.steer                # static type, policy & linear budget check (zero tokens)
uta mission run examples/fanout.steer --isolate       # execute .steer par-for branches in isolated git worktrees
uta mission test examples/nebius-nemotron.steer --script examples/nebius-nemotron.journal.yaml
uta mission fmt examples/hello.steer                  # canonical .steer formatter
uta mission lsp                                       # stdio LSP: diagnostics, formatting & SQLite p50/p95 cost hovers
```

### Nebius Token Factory × NVIDIA Nemotron Coordinator (`nebius` provider & `uta nebius`)

`uta` ships a built-in `nebius` provider that talks directly to **Nebius Token Factory** (`https://api.tokenfactory.nebius.com/v1`) and treats the five **NVIDIA Nemotron** tiers as one coordinated team alongside your local CLI agents (`claude`, `agy`, `codex`, `gemini`):

| Alias | Model ID on Nebius Token Factory | Architecture & Active Params | Context | Role in `uta` |
|---|---|---|---|---|
| `ultra` | `nvidia/Nemotron-3-Ultra-550b-a55b` | Hybrid Mamba-2 + Transformer MoE (550B / 55B active) | 1M | **Planner, synthesizer, judge (the 10% tier)** — repo-map scout DAG decomposition, final synthesis, Merge Referee, `judge … require k of n` verifiers |
| `super` | `nvidia/nemotron-3-super-120b-a12b` | Hybrid Mamba-2 + Transformer MoE (120B / 12B active) | 1M | **Worker swarm (the 90% tier)** — parallel coding subtasks with the agentic tool loop |
| `nano` | `nvidia/NVIDIA-Nemotron-3-Nano-30B-A3B` | Hybrid Mamba-2 + Transformer MoE (30B / 3B active) | 1M | **Compaction tier** — `--compact-over N` / inter-wave DAG & chat history compaction before Ultra synthesizes |
| `lightning` | `nvidia/Nemotron-3_5-Lightning` | Latent Mamba-Attention (30B / 3.5B active) | 256K | **Sentinel** — PASS/FAIL verdict on every `write_file`, `edit_file`, `run_command` before it executes (~200–300 ms) |
| `vl` | `nvidia/Nemotron-3.5-Super-VL` | Multimodal Vision-Language MoE (120B / 12B + ViT) | 512K | **Multimodal analyst** — architecture diagrams and UI screenshots (`uta nebius see`, `/image`) |

#### What the coordinator actually does

1. **Role-tier routing, executed by the engine.** Every provider call carries its orchestration role (planner, worker, synthesis, judge, compact, sentinel). With `--worker nebius` the Supervisor plans and synthesizes on **Nemotron 3 Ultra**, fans subtasks out to **Nemotron 3 Super**, compacts oversized intermediate wave outputs with **Nemotron 3 Nano**, and judges with Ultra — without any `[model:…]` tags in prompts. `NEBIUS_MODEL=<tier>` or an inline `[model:ultra]` pins a model; `UTA_NEBIUS_ROUTING=0` turns routing off.
2. **Agentic tool loop, active blackboard + scout planning on a real repository.** Nemotron workers get twelve built-in tools: `read_file`, `list_dir`, `search_files` (regex), `glob` (`**/*.go`), `tavily_search`, `tavily_extract` (OWASP ASI01 nonce-fenced), `whiteboard_write`, `whiteboard_read`, `memory_recall`, `write_file`, `edit_file` (unique-match replace), and `run_command` — plus mid-wave `UTA_REPLAN:` dynamic DAG expansion when a subtask uncovers downstream work. With `--scout`, `RolePlanner` also gets bounded read-only exploration tools (`read_file`, `list_dir`, `search_files`, `glob`) on top of an automatic structural Repo Map before proposing the DAG.
3. **Nemotron Lightning sentinel, tiered by blast radius.** Before any tool call that can change the workspace or run code, **Nemotron 3.5 Lightning** returns a PASS/FAIL verdict (reasoning off, temperature 0, 8 tokens, ~200 ms). A FAIL hard-blocks `run_command` — the agent sees the refusal as its tool result and a `sentinel_alert` lands in the trajectory, `uta dash`, and Web Mission Control. On path-confined `write_file` and `edit_file` (reversible in one `uta undo`), a FAIL warns unless `UTA_NEBIUS_SENTINEL_STRICT=1` is set (`UTA_NEBIUS_SENTINEL=0` disables).
4. **Per-tier reasoning policy.** Nemotron 3 thinks by default; `uta` sets `reasoning_effort` per tier (Ultra high, Super medium, Nano low, Lightning none), keeps `reasoning_content` out of answers (recorded as a `reasoning` event), strips leaked `<think>` blocks, and reports reasoning and prompt-cache tokens per turn.
5. **Exact sub-cent dollar budgets and counterfactual cost reports.** Built-in Nemotron list prices and exact floating/sub-cent accounting make `budget … $1` in `.steer` and `--budget-usd 0.50` in `uta run` enforce accurately. `uta nebius cost <session-id>` folds a run into tokens and USD per tier/role against an all-Ultra counterfactual.
6. **Persistent HTTP chat sessions & portable resume.** Multi-turn chat histories persist on disk under `<state>/chat_sessions`, so `uta resume <id>` continues seamlessly across separate CLI invocations or hands off to another agent (`--worker claude`, `--worker agy`, `--worker codex`) with a full Session Briefing Envelope.
7. **Keys and spend caps as first-class config.** `uta auth set nebius` stores the key in `~/.uta/credentials.env` (0600, outside every repo, prompted without echo). `uta limits set nebius --daily-usd 5 --monthly-usd 50` caps spend across every project on the machine.
8. **Tavily grounding + OWASP ASI01 untrusted-input fencing.** `uta nebius search` and `tavily_search` / `tavily_extract` call Tavily live, persist citations to `.uta/context/RESEARCH_DATABASE.md`, and wrap external web content in cryptographic nonce boundary tags with prompt-injection scanning before returning it into the agent loop.
9. **Default rules, progressive skills & `@file` context.** `AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.uta/rules/*.md`, `.agents/rules/*.md`, and progressive `SKILL.md` summaries are discovered and injected automatically by default (`UTA_NEBIUS_INJECT_RULES=0` disables); `@path/to/file` and `@dir/` mentions attach file contents or directory listings across both `uta run` and `uta shell`.
10. **Unified permissions, `-y`, prompts and hooks.** `.uta/permissions.yaml` (per repo) and `~/.uta/permissions.yaml` (global) hold `allow` / `ask` / `deny` patterns (`run_command(go test *)`, `write_file(.env*)`) normalized across HTTP and CLI providers. Passing `-y` / `--yes` auto-approves interactive `ask` prompts for CI/scripts while explicit `deny` rules, Sentinel blocks, and the OS sandbox ([`docs/sandbox.md`](docs/sandbox.md)) remain enforced.
11. **Universal checkpoints and `uta undo`.** Every `write_file` / `edit_file`, isolated worktree integration, and in-place CLI provider run (`claude`, `agy`, `codex`, `gemini`) snapshots touched files into the content-addressed blob store (preserving executable file modes). `uta undo [session]` restores every touched file; `uta undo --diff` prints the colored unified diff; in the shell: `/diff` and `/rewind`.
12. **Vision, MCP tools & vector embeddings.** `uta nebius see shot.png "what is broken?"` and `/image` invoke **Nemotron 3.5 Super-VL**; `.mcp.json` servers are exposed to Nemotron as `mcp__<server>__<tool>` through the permissions gate and clean shutdown lifecycle; and `NEBIUS_API_KEY` automatically powers `/v1/embeddings` (`BAAI/bge-en-icl`) for `uta recall` hybrid RAG when Gemini/OpenAI embedding keys are unset.

```sh
uta auth set nebius                                   # store the Token Factory key (prompted, no echo)
uta auth set tavily                                   # optional: live web grounding
uta limits set nebius --daily-usd 5 --monthly-usd 50  # cap what the key may spend
uta nebius demo                                       # live 90-second Nebius Token Factory × Nemotron showcase
uta nebius status                                     # endpoint, auth, routing rule, tiers, skills
uta nebius ping                                       # live connectivity against /v1/models
uta nebius models                                     # the five Nemotron tiers and aliases
uta nebius route "design a 90/10 multi-agent router with Nemotron"
uta nebius search "NVIDIA Nemotron 3 Mamba-2 MoE benchmarks"

uta run -g "audit @internal/provider/builtin/nebius.go" --worker nebius
uta run -g "add table tests for internal/paths and run go test ./..." --worker nebius --plan
uta permissions init                                  # starter .uta/permissions.yaml: allow go test, deny rm -rf, hooks
uta permissions allow 'run_command(go test *)'        # pre-allow safe test commands
uta sandbox show                                      # test OS sandbox rules and flag secret-shaped files
uta sandbox exec -- go test ./...                     # run a command inside the exact agent OS sandbox
uta sandbox why .git/hooks/pre-commit                 # explain which sandbox rule governs a path
uta sandbox show --provider claude                    # inspect confinement for external CLI providers
uta undo --diff                                       # inspect net file diff from latest run; `uta undo` reverts
uta workspaces                                        # list kept isolated worktrees; `uta workspaces clean` removes them
uta nebius see shot.png "what is broken in this UI?"  # Nemotron Super-VL multimodal analysis
uta nebius extract https://docs.nebius.com            # Tavily Extract with OWASP ASI01 nonce fencing
uta run --direct -g "fix the failing test in pkg/x" --worker nebius
uta shell --direct                                    # claude/agy-style direct REPL on Nemotron; `/fanout` or `/studio` for DAGs
uta nebius cost latest                                # tokens and exact USD per tier/role vs all-Ultra
uta run -f examples/workflows/wordlab.yaml -y         # parallel Nemotron Super workers + go test gates
uta run -g "refactor internal/store" --worker nebius --compact-over 6000 -y
uta mission run examples/nebius-nemotron.steer        # steer mission on Nebius
uta bench                                             # side-by-side provider latency, throughput & cost benchmark
```

> **Nebius × NVIDIA Global AI Hackathon Updates:** Built the native `nebius` Token Factory coordinator across all 5 Nemotron tiers (Ultra, Super, Nano, Lightning, Super-VL) with engine-executed 90/10 role routing, repo-map scout planning, the agentic tool loop, `.uta/permissions.yaml` + hooks, universal `uta undo`, Super-VL vision, `.mcp.json` tool bridging, Nano compaction, Lightning ~200 ms pre-execution sentinel, Nebius `/v1/embeddings` hybrid memory RAG, and counterfactual cost reporting. See [`docs/DEVPOST-NEBIUS-HACKATHON.md`](docs/DEVPOST-NEBIUS-HACKATHON.md).

## Interactive `uta shell`, Plan Studio, Live `/steer` & Multi-Lane Progress

`uta shell` (or bare `uta` in a terminal) is a persistent AI Director REPL with **Tab completion** (`/commands`, `@agents`, `@files`, modes), **bracketed multi-line paste**, **code-safe Markdown wrapping with TTY ANSI styling**, transparent route indicators (`[uta] route: direct turn` vs `[uta] route: director dag`), `/studio` (interactive Director Plan Studio), **`/steer <note>` & `/steer pause` (live mid-flight DAG wave steering)**, `/direct` & `/fanout`, `@<agent>` single-turn routing, `@<file>` context attachment, `/diff`, `/rewind`, `/image`, `/skills`, and `/mission`. See [`docs/shell.md`](docs/shell.md).

Sample interactive Plan Studio & multi-lane parallel execution:

```text
$ uta run -g "add token-bucket rate limiting and race tests" --plan --auto-isolate
  ┌─ Director Plan Studio (3 subtask(s)) ─────────────────────────────
  │ Wave 1
  │ [s1] @agy      Map HTTP middleware & extract Limiter contract
  │ Wave 2
  │ [s2] @claude   Implement sharded 429 middleware  (needs: s1)
  │      files: internal/ratelimit/limiter.go, internal/http/middleware.go
  │      gate:  go test ./internal/http/...
  │ [s3] @nebius   Author 14 table + race boundary tests  (needs: s1)
  │      files: internal/ratelimit/limiter_test.go
  │      gate:  go test -race ./internal/ratelimit/...
  └─────────────────────────────────────────────────────────────────────
  [Enter/y] unleash  [w id=agent] worker  [g id=cmd] gate  [e id] edit  [a title] add  [x id] drop  [n] cancel > y

[uta] ✓ [s1] @agy     Map HTTP middleware & extract Limiter contract (1.4s)
[uta] ⚙ [s2] @claude  edit_file internal/ratelimit/limiter.go (+84/-0)
[uta] ⚙ [s3] @nebius  run_command go test -race ./internal/ratelimit/...
[uta] ✓ [s2] @claude  gate PASS → worktree merged (3.8s)
[uta] ✓ [s3] @nebius  gate PASS → worktree merged (2.9s)
[uta] synthesize ── ultra ✓ (0.9s)

[uta] session 4f6c1b2a status=completed subtasks=3 duration=6s tokens=11,420 cost=$0.0058
```

Run `uta dash` for the terminal multi-mode dashboard, or `uta serve --web --open` for the browser control plane.

## Zero-Config Endpoints (`kind: openai`) & Downstream ACP Agents (`kind: acp`)

If `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `OPENROUTER_API_KEY`, `GROQ_API_KEY`, `OLLAMA_HOST` / `UTA_OLLAMA_MODEL` (`UTA_DETECT_LOCAL=1`), or `LMSTUDIO_HOST` / `UTA_LMSTUDIO_MODEL` is set in your environment, `uta` auto-registers the provider out of the box with role-tier routing and token pricing. You can also persist or customize any OpenAI-compatible endpoint with `uta providers add`, or register any **Agent Client Protocol (`kind: acp`)** coding agent CLI under `~/.uta/providers/<name>.yaml` (bridging its `session/request_permission` callbacks directly onto `uta`'s pre-execution `ToolGate`):

```sh
uta providers add ollama --model qwen2.5-coder:32b    # presets: openai, openrouter, groq, nvidia, ollama, lmstudio, vllm
uta providers add work --base-url https://llm.example.com/v1 --model vendor/coder-large --planner-model vendor/reasoner
uta auth set work                                     # API key stored in ~/.uta/credentials.env (0600)
uta run -g "add tests for internal/parse" --worker ollama --auto-isolate -y
```

```yaml
# ~/.uta/providers/my-acp-agent.yaml — drive any ACP JSON-RPC 2.0 agent with pre-execution ToolGate governance
name: my-acp-agent
kind: acp
binary: my-acp-agent
args: ["--acp"]
```

Full reference: [`docs/openai-providers.md`](docs/openai-providers.md) and [`docs/model-selection.md`](docs/model-selection.md).

## Built-In Coordinator Recipes (`uta templates`), Workflows (`uta.yaml`) & `.steer`

```sh
uta templates list                                    # 6 embedded recipes: pr-review, bug-hunt, test-gen, security-audit, refactor-safe, council-adr
uta templates apply bug-hunt -o bug-hunt.yaml --overwrite && uta run -f bug-hunt.yaml -y
uta templates apply council-adr -o council-adr.steer --overwrite && uta mission run council-adr.steer
uta init --workflow                                   # writes a starter uta.yaml bound to your detected default worker
uta run -f uta.yaml -y                                # run declarative DAG workflow
```

For typed, budget-linear multi-agent programs with dynamic `par for x in expr` map-reduce fan-out, `judge … require k of n` verification, `gate choose` + `if/else`, and zero-token golden-journal tests (`uta mission test`), see [`docs/quickstart-and-templates.md`](docs/quickstart-and-templates.md) and [`docs/steer.md`](docs/steer.md).

## Protocol Integrations: IDE ACP, Stdio/HTTP MCP & A2A

`uta` speaks all three standard agent protocols from a single binary:

```sh
# 1. Agent Client Protocol (ACP) — native AI Director in Zed, JetBrains, Neovim & VS Code
uta serve --print-mcp-config zed

# 2. Model Context Protocol (MCP) — stdio for Claude Code / Cursor, or Streamable HTTP on /mcp
uta serve --print-mcp-config claude-code > .mcp.json
uta serve --print-mcp-config cursor      > ~/.cursor/mcp.json
uta serve --mcp-http --port 8080

# 3. Web Mission Control (SSE) + HTTP MCP (/mcp) + A2A Agent Card (/.well-known/agent-card.json)
uta serve --web --open --port 8080
```

Full guides: [`docs/mcp-server.md`](docs/mcp-server.md) and [`docs/web-dashboard.md`](docs/web-dashboard.md).

## Layout

```text
cmd/uta/                  # thin entrypoint
internal/cli/             # cobra commands (`quickstart`, `templates`, NL root intent router, `run`, `optimize`, `issue`, `mission`, …), Plan Studio, multi-lane TUI, SSE web server
internal/templates/       # 6 embedded multi-agent coordinator recipes (`pr-review`, `bug-hunt`, `test-gen`, `security-audit`, `refactor-safe`, `council-adr`) in YAML & .steer
internal/engine/          # supervisor — repo-map scout planner, fanout/dag/race + live operator steering + dynamic `UTA_REPLAN:`, auto-isolation & CoW hydration, Merge Referee, steer walk
internal/optimize/        # GEPA-inspired reflective trajectory signal mining, Pareto frontier scoring & MissionProfile patcher (`uta optimize`)
internal/steer/           # steer language lexer, parser, static checker, dynamic par-for & builtin combinators, formatter, JSON schema
internal/lsp/             # stdio Language Server Protocol server for *.steer with SQLite p50/p95 hover telemetry (`uta mission lsp`)
internal/acp/             # Agent Client Protocol (ACP JSON-RPC 2.0) IDE server (`uta serve --acp`) & downstream subprocess client (`kind: acp`)
internal/mcp/             # Model Context Protocol server (stdio + Streamable HTTP `/mcp`) & client bridge
internal/provider/        # AgentProvider interface + registry
  builtin/                #   claude.go (+ PreToolUse policy hook), agy.go, codex.go, gemini.go, nebius.go, OpenAI-compatible agent loop, blackboard tools & presets.go
  declarative/            #   YAML descriptors: agent CLIs (kind: cli), ACP stdio agents (kind: acp), and model endpoints (kind: openai)
internal/profile/         # embedded MissionProfiles (default, dev, ops, audit, research) + user/project overrides
internal/policy/          # permissions rules + OWASP ASI01 untrusted-input cryptographic nonce fencing & injection detection
internal/memory/          # hybrid FTS5/BM25 + sqlite-vec KNN recall, Gemini/OpenAI/Nebius/Ollama embedders, `uta memory dream`
internal/whiteboard/      # SQLite-backed inter-agent shared blackboard (`whiteboard_write`/`whiteboard_read` & MCP `uta_whiteboard_*`)
internal/skills/          # cross-ecosystem AGENTS.md / CLAUDE.md / GEMINI.md / SKILL.md discovery & `uta skills crystallize`
internal/workspace/       # per-subtask git worktrees: private-index snapshot, 3-way merge back, cleanup
internal/trajectory/      # fan-out event bus + SQLite recorder + OTLP GenAI exporter
internal/store/           # pure-Go WAL SQLite + sqlite-vec + content-addressed SHA-256 blobs
internal/ledger/          # SHA-256 hash chain over every session's events + tamper verification (docs/ledger.md)
internal/verifyguard/     # anti-tamper guard keeping repair turns from weakening tests, lint, or CI config (docs/verify-guard.md)
internal/sandbox/         # macOS Seatbelt + Linux bubblewrap command confinement, path rules & secret-env filtering (docs/sandbox.md)
internal/sentinel/        # live trajectory anomaly, loop, error-rate & wall-clock watchdog
internal/shadow/          # git-initialized sandbox profile replay & billed-token drift evaluation
internal/ghpr/            # GitHub PR & CI check inspection through gh (`uta pr`, `uta pr watch`)
```

## License

MIT — see `LICENSE`.
