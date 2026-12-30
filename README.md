# uta — unleash the agents

[![ci](https://github.com/unleashtheagents/uta/actions/workflows/ci.yml/badge.svg)](https://github.com/unleashtheagents/uta/actions/workflows/ci.yml) [![release](https://github.com/unleashtheagents/uta/actions/workflows/release.yml/badge.svg)](https://github.com/unleashtheagents/uta/actions/workflows/release.yml) [![install channels](https://github.com/unleashtheagents/uta/actions/workflows/install-channels.yml/badge.svg)](https://github.com/unleashtheagents/uta/actions/workflows/install-channels.yml)

**The AI Director & Multi-Agent Coordinator.** A pure-Go (`CGO_ENABLED=0`) single binary that sits above your coding-agent CLIs and cloud/local model endpoints — decomposing engineering goals into repo-aware DAGs, casting subtasks across heterogeneous specialist agents (`claude`, `agy`, `codex`, `gemini`, **Nebius Token Factory × NVIDIA Nemotron**, OpenAI, Anthropic, OpenRouter, Groq, local Ollama/LM Studio, and declarative `kind: acp` agents), isolating parallel edits in zero-collision git worktrees, enforcing pre-execution safety and anti-tamper verification gates, steering active waves live mid-flight, and sealing every trajectory into a SHA-256 hash-chained, Ed25519-signable SQLite ledger.

## Start in 10 Seconds

Install the single binary, drop into any repo, and talk to `uta` in plain English — zero flags to memorize, and zero API keys needed to try the offline tour:

```sh
# 1. Install (Homebrew, curl, or Go)
brew install unleashtheagents/tap/uta

# 2. See tailored missions for THIS repo (or run an isolated zero-key offline tour)
uta quickstart                         # detects repo stack, test gate & installed agents -> 3 tailored missions
uta demo                               # zero API keys & zero CLIs: isolated temp DB (~/.uta untouched)
uta demo --web --open                  # explore the 11-view embedded Web Control Plane with seeded offline data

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

- **10-second zero-flag entry, `uta quickstart`, 6 built-in recipes & zero-key `uta demo`.** Pass any natural-language goal directly (`uta "explain and audit this repo"`): short single-step questions dispatch as `<2s` Direct turns, while multi-step or mutating goals automatically unleash Repo-Aware DAG planning, heterogeneous specialists, and isolated git worktrees (while preserving Cobra typo suggestions on single-word typos like `uta doctr`). Run `uta quickstart` for 3 repo-tailored missions, `uta templates` for 6 ready-to-run `uta.yaml` / `.steer` coordinator recipes, or `uta demo` (`--web --open`, `--fast`/`--instant`, `--json`, or `--record` to persist into `~/.uta`). Five MissionProfiles (`default`, `dev`, `ops`, `audit`, `research`) ship compiled into the binary (`uta mode list`, `--mode dev`). See [`docs/quickstart-and-templates.md`](docs/quickstart-and-templates.md).
- **Pre-flight requirements interviews (`uta plan --interview` / `/grill`), Repo-aware DAG planning, Director Plan Studio, live mid-flight steering & dynamic `UTA_REPLAN:`.** Sharpen ambiguous goals strictly read-only with `uta plan -g "..." --interview` (or `/grill` in `uta shell`) to generate versionable `.uta/plans/<slug>.md` artifacts runnable via `uta run --plan-file` ([`docs/race-and-plan.md`](docs/race-and-plan.md)). Grant the planner read-only scout exploration (`--scout`), route subtasks across your installed specialist roster (`--heterogeneous`), and pause in **Director Plan Studio** (`--plan`, `/studio` in `uta shell`, or Web Plan Studio) to inspect execution waves, reassign `@worker` agents, attach or clear test gates, edit prompts, or append/drop subtasks before spending worker tokens. Once running, steer downstream waves live without aborting active workers via `/steer <note>` (`/steer pause`) in `uta shell` or **`POST /api/sessions/steer`** in the Web Control Plane, while workers themselves can request bounded, acyclicity-checked mid-wave DAG expansion (`UTA_REPLAN:`). Enforce hard run ceilings with `--budget-usd` and `--budget-tokens`, and resume paused DAGs without re-paying completed nodes via `uta run --resume-session <id>`.
- **Cross-vendor Best-of-N tournaments (`uta race`) & mid-turn cross-vendor peer mailbox (`--peer-mailbox`).** Pit 2+ competing providers (`--workers claude,codex,gemini` or `claude,claude`) against the same goal in isolated CoW worktrees with sandboxed `--verify`, `verifyguard` anti-tamper disqualification, cross-vendor `--judge` ranking, atomic `uta race pick`, and the Web side-by-side diff picker ([`docs/race-and-plan.md`](docs/race-and-plan.md)). For collaborative parallel waves, `--peer-mailbox` spins up an ephemeral loopback Streamable HTTP MCP server (`uta_board` exposing `board_post`, `board_read`, `board_wait`, `task_claim` over SQLite `0015`) — including a native OpenAI Codex CLI `CapMCP` bridge — so Claude, Codex, Gemini, and HTTP workers coordinate mid-turn without waiting for wave barriers ([`docs/hooks-and-swarm.md`](docs/hooks-and-swarm.md)).
- **Zero-config universal providers, Local Privacy Shield, resilient fallback chains, bidirectional ACP (`uta serve --acp` + `kind: acp`) & portable handoff.** Built-in drivers for **Claude Code (`claude`)**, **Google Antigravity (`agy`)**, **OpenAI Codex (`codex`)**, **Gemini CLI (`gemini`)**, and **Nebius Token Factory (`nebius`)**, automatic zero-config detection of `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `OPENROUTER_API_KEY`, `GROQ_API_KEY`, and local **Ollama** (`OLLAMA_HOST` / `UTA_OLLAMA_MODEL` / `UTA_DETECT_LOCAL=1`) or **LM Studio** (`LMSTUDIO_HOST` / `UTA_LMSTUDIO_MODEL`), plus declarative **`kind: acp`** YAML descriptors that drive any external ACP JSON-RPC 2.0 agent CLI with pre-execution `session/request_permission` bridging onto `uta`'s `ToolGate`. Protect sensitive codebases before calling cloud models with **Local Privacy Shield** (`uta privacy setup|models|status|test`, `uta run --privacy-shield deterministic|hybrid`): 2-stage span-only anonymization (Stage 1 one-way secrets + Luhn/SSA PII + internal hosts/RFC1918 IPs + `.uta/privacy.yaml` custom terms; Stage 2 SHA-256-pinned Hugging Face local SLM JSON-schema span extraction via Ollama or managed `llama-server`), salted per-session prompt-cache-stable placeholders (`__UTA_<4HEX>_TYPE_N__`), streaming SSE & JSON-aware tool-argument restoration, a loopback reverse proxy for API-key CLIs (`claude`, `codex`, `gemini`), and explicit fail-closed refusal on OAuth/proprietary CLIs ([`docs/privacy-shield.md`](docs/privacy-shield.md)). Resilient ordered failover chains with per-provider circuit breakers (`--fallback`, `UTA_FALLBACK_WORKERS`, `fallback.chains`), prompt-cache-aware USD billing, OpenRouter Zero Data Retention (`UTA_ZDR=1`), and opt-in PII redaction (`UTA_REDACT_PII=1`) protect production runs. HTTP chat transcripts persist on disk, and `uta resume` constructs a **Portable Session Briefing Envelope** across providers. See [`docs/openai-providers.md`](docs/openai-providers.md) and [`docs/acp.md`](docs/acp.md).
- **Smart auto-isolation, `.worktreeinclude` + CoW dependency cloning, AI Merge Referee & universal `uta undo`.** With `--isolate` or `--auto-isolate` (`UTA_ISOLATION=auto`), parallel waves execute in private git worktrees with zero-copy dependency hydration (`node_modules`, `.venv`, `venv`, `vendor` + `.worktreeinclude` — or opt-in APFS `cp -cR` / Linux Btrfs/XFS `--reflink=always` Copy-on-Write clones via `UTA_ISOLATION_COW=1`) and per-worker port namespacing (`UTA_WORKER_PORT_BASE`). Overlapping parallel edits reconcile automatically via `--on-conflict referee` (AI Merge Referee + gate verification), and `uta undo` rolls back file mutations across **every** provider. See [`docs/isolation.md`](docs/isolation.md).
- **Pre-execution governance, universal lifecycle hooks (`uta hooks`), `--goal-loop`, OS sandboxing, OWASP ASI01 shield & PR/Issue automation.** Every entry point enforces unified capability gates (`.uta/permissions.yaml`, MissionProfiles, **universal lifecycle hooks** across `~/.uta/hooks.json` and trust-gated `.uta/hooks.json` / `.agents/hooks.json` / `.claude/settings.json` with SSRF/DNS-rebinding defense, composable blocking + parallel tripwire middleware, and trusted Claude `PreToolUse` projection via `uta hooks list|test|validate` — [`docs/hooks-and-swarm.md`](docs/hooks-and-swarm.md), plus hardened fail-closed Claude `PreToolUse` policy hooks, `--disallowedTools`, and ACP `session/request_permission` interception), evidence-enforced completion loops (`--goal-loop`, `--goal-max-iterations`), user spend caps (`uta limits`), OS-level sandboxing with full macOS Seatbelt + Linux `bubblewrap` parity across `claude`, `agy`, `codex`, and `gemini` plus `keychain_unless_env` tightening ([`docs/sandbox.md`](docs/sandbox.md)), anti-tamper verify guards ([`docs/verify-guard.md`](docs/verify-guard.md)), OWASP ASI01 cryptographic nonce fencing & prompt-injection scanning across web tools and **`uta issue run`** ([`docs/optimize-and-issues.md`](docs/optimize-and-issues.md)), stacked PRs with per-wave crash recovery (`uta pr --stack`, `uta pr stack status|sync|resume`), PR review sync (`uta pr sync`), autonomous CI + review repair (`uta pr watch --mode --reviews --reply-reviews`, [`docs/pr-watch.md`](docs/pr-watch.md)), and concurrent HMAC-signed HITL webhooks (`uta hitl notify` / `uta hitl verify-callback`, `UTA_HITL_CALLBACK_TTL`).
- **Tamper-evident SHA-256 ledger, Ed25519 signatures, compliance packs & live OTel/OpenInference streaming.** Every recorded event chains the SHA-256 digest of its predecessor back to the principal and **per-session `Surface` (R5)** (`cli`, `shell`, `mcp`, `acp`, `web`, `ci`). Verify chains with `uta ledger verify`, sign heads with Ed25519 (`uta ledger keygen` / `sign`), export signed EU AI Act / NIST AI 600-1 / SOC 2 evidence bundles (`uta ledger pack` / `verify-pack` — [`docs/ledger.md`](docs/ledger.md)), and stream or push hierarchical GenAI + OpenInference (`AGENT`/`LLM`/`TOOL`) OTLP traces directly to Langfuse, Braintrust, Arize/Phoenix, or generic collectors via `UTA_OTEL_PRESET` or `uta trajectory <id> --otel-preset <langfuse|braintrust|arize|otlp>` ([`docs/otel-export.md`](docs/otel-export.md)).
- **Pluggable cloud/VM runners (`--runner`), `uta teleport` continuity & detached crash-proof `uta daemon` / `uta attach`.** Execute inside local OS sandboxes (`local`), local hardware microVMs (`docker-sbx` across macOS Virtualization.framework, Linux KVM, and Windows Hyper-V with private Docker-in-Docker), Fly.io Sprites (`sprites` with CoW checkpoints and `*.sprites.app` tunnels), E2B Firecracker BYOC (`e2b`), or remote SSH hosts (`ssh`) with uniform secret-env scrubbing and SSRF defenses. Move redacted, SHA-256-checksummed, zip-slip-hardened sessions and git patches across machines with `uta teleport export|import|runners`, and keep long-running commands alive across terminal disconnects with `uta daemon` (256 KiB ring-buffer scrollback, macOS idle-sleep guard, ledger-sealed secret-redacted keystroke auditing) and `uta attach <host-id>` (`Ctrl+]` detach). See [`docs/cloud-and-daemon.md`](docs/cloud-and-daemon.md).
- **Multi-tracker adapters (`--tracker`), trust-gated `uta automations` (`CRON_TZ`), `.uta/workspace.yaml` dev servers & pure-Go CDP `uta browser check`.** Resolve issues across **GitHub**, **GitLab**, **Linear**, and **Jira** (plus inbound **Slack** HMAC-SHA256 + 5m replay verification) with OWASP ASI01 prompt-injection fencing (`uta issue run --tracker ...`). Schedule recurring 5-field `CRON_TZ` jobs and labeled-issue pollers in trust-gated `.uta/automations.yaml` feeding a persistent `<stateDir>/automations/queue.json` review queue (`uta automations list|validate|run|queue|watch`). Define content-hashed `.uta/workspace.yaml` `setup`/`run`/`teardown`/`ports` lifecycles managed by `DevServerManager` with automatic cleanup on worktree Discard/Integrate, and gate live UI previews with zero-dependency headless Chrome CDP assertions (`uta browser check <url>`). See [`docs/automations-and-preview.md`](docs/automations-and-preview.md).
- **11-view embedded Web Control Plane + Mobile PWA & QR Pairing + MCP `2025-11-25` + ACP + A2A + AG-UI.** Launch `uta serve --web --open --demo` (or `uta serve --web --pair` for an installable Mobile PWA with pure-Go terminal QR pairing over `POST /api/pair/exchange`) for the zero-build 11-view browser cockpit featuring **`#/board` Kanban & Automation Review Queue** (`GET /api/board`, `/api/automations/queue`), **Worktree Preview Reverse-Proxy** (`/preview/{id}/`, loopback SSRF-locked, Visual DOM Review → ASI01 `POST /api/worktrees/{id}/review`, 1-click VS Code/Cursor/Zed deep-links), **Web Terminal VT drawer** (`T`, `GET /api/daemon/hosts`, SSE stream, audited stdin), **Web Plan Studio** (`review_plan`, `awaiting_plan_approval`, `GET/POST /api/runs/{id}/plan`, OWASP ASI01-fenced inline plan comments), Live Director Steer (`POST /api/sessions/steer`), **counterfactual `state_patches` Fork** & **node breakpoints** (`pause_before`, `GET/POST /api/runs/{id}/breakpoint`), **Races (Best-of-N) side-by-side diff picker** (`GET /api/races`, `POST /api/races/{id}/pick`), offline `.html` Audit Snapshot export, opt-in desktop alerts, 30-day burn projection alerts, co-hosted Streamable HTTP MCP (`/mcp`), A2A Agent Card (`securitySchemes`) & interactive JSON-RPC/SSE tester (`POST /api/a2a/rpc` with `message/stream`, `tasks/resubscribe`, resumable `input-required`, and SQLite `a2a_tasks` persistence), AG-UI SSE (`GET /api/ag-ui/stream`), and concurrent HMAC HITL callbacks with durable `suspended_runs` auto-resume (`POST /api/hitl/callback`). Speak **MCP `2025-11-25`** (14 tools with `ToolAnnotations`, SEP-1686 async `tasks/{get,result,list,cancel}`, 5 resources/templates, prompts, Form + URL `elicitation/create`, `MCP-Protocol-Version`, RFC 9728 `/.well-known/oauth-protected-resource`, `isLocalhostHost` DNS-rebinding guard) over stdio or HTTP, and **ACP** over stdio for Zed, JetBrains, and Neovim. See [`docs/web-dashboard.md`](docs/web-dashboard.md), [`docs/mcp-server.md`](docs/mcp-server.md), and [`docs/acp.md`](docs/acp.md).
- **Bi-temporal memory, universal embeddings, CI-grade evals, GEPA `uta optimize` & `steer` v1 + full LSP.** Store bi-temporal institutional facts (`uta memory list|add|supersede|forget|dream`) indexed by FTS5/BM25 (with external-content delete/reindex consistency) + `sqlite-vec` KNN powered by Gemini, OpenAI, Nebius, or Ollama embeddings (`embed.go` — [`docs/memory.md`](docs/memory.md)), coordinate parallel workers via `whiteboard_write`/`whiteboard_read`/`memory_recall` ([`docs/memory-rag.md`](docs/memory-rag.md)), convene N-agent councils (`uta discuss --council`), distill passing runs into `SKILL.md` playbooks (`uta skills crystallize`), run CI-grade regression evals (`uta eval --trials --baseline --max-cost-delta --format markdown`, `judge:` rubrics, sandboxed `gate:`, and `uta eval export` — [`docs/eval.md`](docs/eval.md)), evolve `MissionProfile` guardrails along the Pareto frontier (`uta optimize`), and author statically checked `steer` v1 missions (`context load`, bounded unjudged `recall`, dynamic `par for`, `dedupe`/`split_lines`/`recall_memory`, `@k`/`@{Lens}` verification refinements) backed by a full stdio LSP (`uta mission lsp` — [`docs/steer.md`](docs/steer.md)).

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
uta demo                               # offline tour (zero keys, zero network, isolated temp DB, ~/.uta untouched)
uta demo --web --open                  # explore the 11-view Web Control Plane populated with offline demo data
uta demo --instant --json              # zero-delay structured JSON tour for scripts & CI
uta demo --record --fast               # opt-in: persist a hash-chained demo trajectory into your local ~/.uta store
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
uta demo --instant                                    # zero-key offline multi-agent DAG tour
uta doctor                                            # verify git, sandbox, ledger, and detected agents
uta mode list                                         # 5 built-in MissionProfiles: default, dev, ops, audit, research
uta providers                                         # list detected CLIs (claude, agy, codex, gemini), kind:acp agents & API endpoints
uta providers add ollama --model llama3.3             # register local Ollama or any OpenAI-compatible endpoint
uta privacy models                                    # list SHA-256-pinned Apache-2.0 / MIT Hugging Face local privacy SLMs
uta privacy setup --model osmosis-0.6b --yes          # download, SHA-256-verify & configure local Ollama/llama-server shield
uta privacy status                                    # inspect .uta/privacy.yaml, local runtimes & verified cached models
uta privacy test --mode deterministic                 # 100% local dry-run anonymize -> restore check (zero cloud calls)
uta run -g "audit auth service" --privacy-shield hybrid -y  # reversible local anonymization with salted session vault

# Zero-flag natural-language goals, pre-flight interviews, Best-of-N races, hooks, peer mailbox & recovery
uta "explain and audit this repo"                     # zero-flag NL entry: auto-routes <2s direct vs. repo-aware multi-agent DAG
uta plan -g "add OAuth2 PKCE login" --interview       # read-only pre-flight Q&A -> .uta/plans/<slug>.md (or /grill in uta shell)
uta plan list                                         # list saved .uta/plans/*.md artifacts (`uta plan show <slug>` inspects one)
uta run --plan-file .uta/plans/add-oauth2-pkce-login.md -y
uta race -g "fix rate limiter race" --workers claude,codex,gemini --verify 'go test -race ./...' --judge claude
uta race list                                         # inspect recorded tournaments (`uta race show <id> --diff`, `uta race pick <id> <cand>`)
uta hooks list                                        # inspect ~/.uta/hooks.json & trust-gated repo hooks (`test`, `validate`)
uta hooks test PreToolUse --tool bash --input-json '{"command":"go test ./..."}' --dry-run
uta hooks validate                                    # validate hook JSON syntax & schemas across user/repo files
uta run -g "summarize this repo in 5 bullets"         # explicit run subcommand (worker auto-selected)
uta run -g "harden HTTP auth and add tests" --plan --scout --heterogeneous
uta run -g "harden webhook auth" --verify 'go test ./...' --goal-loop --goal-max-iterations 3 -y
uta run -g "build API + client + tests" --heterogeneous --auto-isolate --peer-mailbox -y
uta run -g "build pipeline" --strategy dag --budget-usd 0.50 --budget-tokens 200000 -y
uta run -g "audit auth middleware" --worker claude --fallback openrouter,nebius -y
uta run -g "add tests for every package" --auto-isolate --on-conflict referee --verify 'go test ./...'
UTA_ISOLATION_COW=1 uta run -g "upgrade dependencies and run tests" --isolate --verify 'go test ./...'
uta run --resume-session 1a2b3c4d                     # resume crashed or wave-paused DAGs without re-running completed subtasks
uta resume latest -g "now cross-check edge cases" --worker agy   # portable cross-provider session handoff
uta undo --diff                                       # preview net workspace edits across CLI or HTTP agents; `uta undo` reverts

# PR automation, stacked PRs, review sync, GitHub Issue-to-PR, CI watch & interactive shell
uta pr -g "add rate limiting" --verify 'go test ./...'
uta pr --stack -f examples/workflows/wordlab.yaml --verify 'go test ./...'
uta pr stack status                                   # inspect wave branches, sync state & stacked PRs
uta pr stack sync --dry-run                           # preview cascading git rebase --onto across stack waves
uta pr stack resume <stack-id>                        # resume an interrupted PR stack from the first incomplete wave
uta pr sync --verify 'go test ./...' --reply          # resolve PR review threads, verify, push & reply
uta pr watch --mode dev --reviews --reply-reviews --verify 'go test ./...'
uta issue run 42 --verify 'go test ./...' --dry-run   # OWASP ASI01 nonce-fenced GitHub Issue-to-PR preview
uta issue run 42 --worker claude --verify 'go test ./...' --draft
uta issue run ENG-123 --tracker linear --verify 'go test ./...' --dry-run   # multi-tracker: github|gitlab|linear|jira
uta shell                                             # interactive shell: Tab completion, /steer, /studio, /direct, @agent, @file

# Cloud/microVM runners, session teleport, detached daemon, CRON_TZ automations & headless CDP browser check
uta teleport runners                                  # probe local, docker-sbx, sprites, e2b & ssh runner capabilities
uta run -g "run full race suite" --runner docker-sbx -y
uta teleport export latest -o handoff.tar.gz          # secret-redacted, SHA-256-checksummed session + git patch bundle
uta teleport import handoff.tar.gz --apply-patch      # zip-slip hardened import + atomic git apply
uta daemon start                                      # start detached crash-proof background daemon (256 KiB ring buffer)
uta daemon spawn --name build -- go test -race ./...  # spawn detached ring-buffered session host
uta daemon ps                                         # list daemon session hosts (`uta attach <host-id>`, Ctrl+] detach)
uta attach <host-id>                                  # live SSE stream + ledger-sealed keystroke input
uta automations list                                  # inspect user + trust-gated .uta/automations.yaml CRON_TZ rules
uta automations validate                              # validate cron expressions, trackers & action schemas
uta automations watch --once --dry-run                # evaluate one CRON_TZ / tracker tick
uta automations queue                                 # inspect <stateDir>/automations/queue.json (synced with #/board)
uta browser check http://127.0.0.1:3000 --assert-selector "#app" --fail-on-console --fail-on-network

# Control plane: 11-view Web UI + PWA/QR pairing, ACP IDE server, MCP 2025-11-25, HITL webhooks, OTel presets & Ed25519 ledger
uta serve --web --open --demo --port 8080             # 11-view Web Control Plane + #/board + /preview/{id}/ + /mcp + A2A + AG-UI
uta serve --web --pair --port 8080                    # installable Mobile PWA with single-use terminal QR pairing
uta serve --acp                                       # Agent Client Protocol server for Zed, JetBrains & Neovim
uta serve --print-acp-config zed                      # print ready-to-paste ACP editor config (zed|jetbrains|neovim)
uta serve --mcp-http --port 8081                      # standalone MCP 2025-11-25 Streamable HTTP at http://127.0.0.1:8081/mcp
uta hitl notify --url https://hooks.example.com/uta --format slack --dry-run
uta hitl verify-callback --token <signed-token> --apply
uta sessions                                          # list recorded runs
uta trajectory latest                                 # full chronological event timeline
uta trajectory latest --otel-preset langfuse          # push OTLP GenAI trace (langfuse|braintrust|arize|otlp)
uta ledger verify latest                              # verify cryptographic SHA-256 event hash chain
uta ledger keygen                                     # generate Ed25519 signing key pair (~/.uta/signing.{key,pub})
uta ledger sign latest                                # sign session head commitment with Ed25519
uta ledger pack latest --framework eu-ai-act -o evidence.zip --sign
uta ledger verify-pack evidence.zip                   # verify pack hashes, chain & Ed25519 signature offline

# Adversarial councils, bi-temporal memory, GEPA optimize, skills, evals & steer v1
uta discuss -t "monolith or microservices for this repo?" --council
uta recall "rate limiter design" --k 5                # hybrid BM25 + sqlite-vec KNN recall (Gemini/OpenAI/Nebius/Ollama embeddings)
uta memory list --mode dev --since 30d                # inspect bi-temporal active facts (--as-of / --all for history)
uta memory dream --since 7d --dry-run                 # sleep-time fact deduplication, supersession & gate-recovery distillation
uta skills list                                       # discover AGENTS.md, CLAUDE.md, GEMINI.md & SKILL.md playbooks
uta skills crystallize --from-session latest --dry-run
uta eval export latest -o regression.yaml             # export secret-redacted regression eval case from a real session
uta eval -f regression.yaml --trials 3 --baseline baseline.json --max-cost-delta 15 --format markdown
uta optimize --mode dev --limit 20 --dry-run          # GEPA reflective trajectory analysis & Pareto profile patch preview
uta optimize --mode dev -f regression.yaml --apply    # score against eval suite & apply winning .uta/profiles/dev.yaml
uta mission check examples/release-v1.steer           # static type, @k/@{Lens} refinement, policy & linear budget check
uta mission run examples/fanout.steer --isolate       # execute .steer par-for branches in isolated git worktrees
uta mission test examples/nebius-nemotron.steer --script examples/nebius-nemotron.journal.yaml
uta mission fmt examples/hello.steer                  # canonical .steer formatter
uta mission lsp                                       # stdio LSP: diagnostics, formatting, hover (SQLite p50/p95), definition, completion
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
3. **Nemotron Lightning sentinel, tiered by blast radius.** Before any tool call that can change the workspace or run code, **Nemotron 3.5 Lightning** returns a PASS/FAIL verdict (reasoning off, temperature 0, 8 tokens, ~200 ms). A FAIL hard-blocks `run_command` — the agent sees the refusal as its tool result and a `sentinel_alert` lands in the trajectory, `uta dash`, and the Web Control Plane. On path-confined `write_file` and `edit_file` (reversible in one `uta undo`), a FAIL warns unless `UTA_NEBIUS_SENTINEL_STRICT=1` is set (`UTA_NEBIUS_SENTINEL=0` disables).
4. **Per-tier reasoning policy.** Nemotron 3 thinks by default; `uta` sets `reasoning_effort` per tier (Ultra high, Super medium, Nano low, Lightning none), keeps `reasoning_content` out of answers (recorded as a `reasoning` event), strips leaked `<think>` blocks, and reports reasoning and prompt-cache tokens per turn.
5. **Exact sub-cent dollar budgets and counterfactual cost reports.** Built-in Nemotron list prices and exact floating/sub-cent accounting make `budget … $1` in `.steer` and `--budget-usd 0.50` in `uta run` enforce accurately. `uta nebius cost <session-id>` folds a run into tokens and USD per tier/role against an all-Ultra counterfactual.
6. **Persistent HTTP chat sessions & portable resume.** Multi-turn chat histories persist on disk under `<state>/chat_sessions`, so `uta resume <id>` continues seamlessly across separate CLI invocations or hands off to another agent (`--worker claude`, `--worker agy`, `--worker codex`) with a full Session Briefing Envelope.
7. **Keys and spend caps as first-class config.** `uta auth set nebius` stores the key in `~/.uta/credentials.env` (0600, outside every repo, prompted without echo). `uta limits set nebius --daily-usd 5 --monthly-usd 50` caps spend across every project on the machine.
8. **Tavily grounding + OWASP ASI01 untrusted-input fencing.** `uta nebius search` and `tavily_search` / `tavily_extract` call Tavily live, persist citations to `.uta/context/RESEARCH_DATABASE.md`, and wrap external web content in cryptographic nonce boundary tags with prompt-injection scanning before returning it into the agent loop.
9. **Default rules, progressive skills & `@file` context.** `AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.uta/rules/*.md`, `.agents/rules/*.md`, and progressive `SKILL.md` summaries are discovered and injected automatically by default (`UTA_NEBIUS_INJECT_RULES=0` disables); `@path/to/file` and `@dir/` mentions attach file contents or directory listings across both `uta run` and `uta shell`.
10. **Unified permissions, `-y`, prompts and hooks.** `.uta/permissions.yaml` (per repo) and `~/.uta/permissions.yaml` (global) hold `allow` / `ask` / `deny` patterns (`run_command(go test *)`, `write_file(.env*)`) normalized across HTTP and CLI providers. Passing `-y` / `--yes` auto-approves interactive `ask` prompts for CI/scripts while explicit `deny` rules, Sentinel blocks, fail-closed Claude `PreToolUse` hooks, and the OS sandbox ([`docs/sandbox.md`](docs/sandbox.md)) remain enforced.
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

> **Nebius × NVIDIA Global AI Hackathon:** See [`docs/DEVPOST-NEBIUS-HACKATHON.md`](docs/DEVPOST-NEBIUS-HACKATHON.md) for the native 5-tier Nemotron coordinator walkthrough.

## Interactive `uta shell`, Plan Studio, Live `/steer` & Multi-Lane Progress

`uta shell` (or bare `uta` in a terminal) is a persistent AI Director REPL with **Tab completion** (`/commands`, `@agents`, `@files`, modes), **bracketed multi-line paste**, **code-safe Markdown wrapping with TTY ANSI styling**, transparent route indicators (`[uta] route: direct turn` vs `[uta] route: director dag`), `/grill <goal>` (read-only pre-flight requirements interview saving `.uta/plans/<slug>.md`), `/studio` (interactive Director Plan Studio), **`/steer <note>` & `/steer pause` (live mid-flight DAG wave steering)**, `/direct` & `/fanout`, `@<agent>` single-turn routing, `@<file>` context attachment, `/diff`, `/rewind`, `/image`, `/skills`, and `/mission`. See [`docs/shell.md`](docs/shell.md) and [`docs/race-and-plan.md`](docs/race-and-plan.md).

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

Run `uta dash` for the terminal multi-mode dashboard, or `uta serve --web --open` for the 11-view browser control plane.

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

Full references: [`docs/openai-providers.md`](docs/openai-providers.md), [`docs/acp.md`](docs/acp.md), and [`docs/model-selection.md`](docs/model-selection.md).

## Built-In Coordinator Recipes (`uta templates`), Workflows (`uta.yaml`) & `steer` v1

```sh
uta templates list                                    # 6 embedded recipes: pr-review, bug-hunt, test-gen, security-audit, refactor-safe, council-adr
uta templates apply bug-hunt -o bug-hunt.yaml --overwrite && uta run -f bug-hunt.yaml -y
uta templates apply council-adr -o council-adr.steer --overwrite && uta mission run council-adr.steer
uta init --workflow                                   # writes a starter uta.yaml bound to your detected default worker
uta run -f uta.yaml -y                                # run declarative DAG workflow
```

For statically checked, budget-linear multi-agent programs with `context load`, bounded `recall`, dynamic `par for x in expr`, `dedupe` / `split_lines` / `recall_memory`, `judge … require k of n` (`@k` / `@{Lens}` refinements), `gate choose` + `if/else`, zero-token golden-journal tests (`uta mission test`), and full LSP (`uta mission lsp`), see [`docs/quickstart-and-templates.md`](docs/quickstart-and-templates.md) and [`docs/steer.md`](docs/steer.md).

## Protocol Integrations: 11-View Web Control Plane, Mobile PWA, MCP `2025-11-25`, ACP & A2A

`uta` speaks all four standard agent/UI protocols from a single binary:

```sh
# 1. Agent Client Protocol (ACP) — native AI Director in Zed, JetBrains & Neovim
uta serve --print-acp-config zed
uta serve --print-acp-config jetbrains
uta serve --print-acp-config neovim

# 2. Model Context Protocol (MCP 2025-11-25) — stdio or Streamable HTTP on /mcp (port 8081)
uta serve --print-mcp-config claude-code > .mcp.json
uta serve --print-mcp-config cursor      > ~/.cursor/mcp.json
uta serve --mcp-http --port 8081

# 3. 11-View Web Control Plane + #/board Kanban + /preview/{id}/ + Mobile PWA QR pairing + /mcp + A2A + AG-UI
uta serve --web --open --port 8080
uta serve --web --pair --port 8080
```

Full guides: [`docs/privacy-shield.md`](docs/privacy-shield.md), [`docs/web-dashboard.md`](docs/web-dashboard.md), [`docs/cloud-and-daemon.md`](docs/cloud-and-daemon.md), [`docs/automations-and-preview.md`](docs/automations-and-preview.md), [`docs/race-and-plan.md`](docs/race-and-plan.md), [`docs/hooks-and-swarm.md`](docs/hooks-and-swarm.md), [`docs/mcp-server.md`](docs/mcp-server.md), [`docs/acp.md`](docs/acp.md), [`docs/otel-export.md`](docs/otel-export.md), and [`STATUS-AGENTIC-OS.md`](STATUS-AGENTIC-OS.md).

## Layout

```text
cmd/uta/                  # thin entrypoint
internal/cli/             # cobra commands (`quickstart`, `templates`, `demo`, `run`, `privacy`, `race`, `plan`, `hooks`, `teleport`, `daemon`, `attach`, `automations`, `browser`, `optimize`, `issue`, `pr`, `hitl`, `ledger`, `memory`, `eval`, `skills`, `mission`, `serve`), Plan Studio, multi-lane TUI
internal/privacy/         # Local Privacy Shield: 2-stage deterministic + local SLM span extractor, salted reversible session vault, streaming SSE holdback & JSON tool-arg restoration, SHA-256-pinned HF downloader, Ollama/`llama-server` manager & loopback multi-vendor CLI reverse proxy (`docs/privacy-shield.md`)
internal/web/             # standalone 11-view embedded web cockpit + Mobile PWA/QR pairing (`#/board` Kanban & automation queue, `/preview/{id}/` reverse proxy, Web Terminal VT drawer, Web Plan Studio, counterfactual fork & breakpoints, Races diff picker, Local Privacy Shield panel & dry-run tester, /mcp, A2A, AG-UI)
internal/daemon/          # crash-proof local control daemon, detached session hosts, 256 KiB ring-buffer SSE fan-out, macOS caffeinate sleep guard & ledger-sealed keystroke auditing
internal/trackers/        # multi-tracker adapters (GitHub, GitLab, Linear, Jira + ADF, inbound Slack HMAC-SHA256 + 5m replay defense) with OWASP ASI01 fencing
internal/automations/     # trust-gated `.uta/automations.yaml`, pure-Go 5-field `CRON_TZ` scheduler & atomic `<stateDir>/automations/queue.json` review queue
internal/browser/         # zero-dependency pure-Go loopback RFC 6455 WebSocket & headless Chrome CDP verification gate (`uta browser check`)
internal/templates/       # 6 embedded multi-agent coordinator recipes (`pr-review`, `bug-hunt`, `test-gen`, `security-audit`, `refactor-safe`, `council-adr`) in YAML & .steer
internal/engine/          # supervisor — repo-map scout planner, pre-flight grill/plan artifacts, cross-vendor Best-of-N race, goal-loop Stop gate, ephemeral uta_board peer mailbox, state patches & node breakpoints, live steering & UTA_REPLAN:, auto-isolation & CoW hydration, Merge Referee, `teleport` bundles, steer v1 walk
internal/hooks/           # universal runtime lifecycle hooks (~/.uta/hooks.json + trust-gated repo hooks), SSRF/DNS-rebinding guard, Claude PreToolUse compiler, composable blocking & parallel tripwire middleware
internal/optimize/        # GEPA-inspired reflective trajectory signal mining, Pareto frontier scoring & MissionProfile patcher (`uta optimize`)
internal/steer/           # steer v1 language lexer, parser, static checker (`context load`, `recall`, `@k`/`@{Lens}`, dynamic `par for`, combinators), formatter, JSON schema, AST inspector
internal/lsp/             # stdio Language Server Protocol server for *.steer (`uta mission lsp`: diagnostics, formatting, hover + SQLite p50/p95 telemetry, definition, completion)
internal/acp/             # Agent Client Protocol (ACP JSON-RPC 2.0) upstream IDE server (`uta serve --acp`, diffs, permissions) & downstream subprocess client (`kind: acp`)
internal/mcp/             # Model Context Protocol 2025-11-25 server (stdio + Streamable HTTP `/mcp`, Form+URL elicitation, resources, prompts, RFC 9728, DNS-rebinding guard) & client bridge
internal/hitl/            # interactive/async HITL gates, redacted webhooks (`webhook|slack|discord|ntfy`), HMAC-SHA256 callbacks & NonceCache replay protection
internal/provider/        # AgentProvider interface + registry
  builtin/                #   claude.go (+ fail-closed PreToolUse policy hook), agy.go, codex.go, gemini.go, nebius.go, OpenAI-compatible agent loop, blackboard tools & presets.go
  declarative/            #   YAML descriptors: agent CLIs (kind: cli), ACP stdio agents (kind: acp), and model endpoints (kind: openai)
internal/profile/         # embedded MissionProfiles (default, dev, ops, audit, research) + user/project overrides
internal/policy/          # permissions rules + OWASP ASI01 untrusted-input cryptographic nonce fencing & injection detection
internal/memory/          # bi-temporal facts, hybrid FTS5/BM25 (external-content delete/reindex safe) + sqlite-vec KNN recall, universal embedders (`embed.go`), `uta memory dream`
internal/whiteboard/      # SQLite-backed inter-agent shared blackboard, live steering mailbox & cross-vendor peer mailbox (`0015`)
internal/skills/          # cross-ecosystem AGENTS.md / CLAUDE.md / GEMINI.md / SKILL.md discovery & `uta skills crystallize`
internal/eval/            # CI-grade eval runner (`--trials` pass@k/pass^k, `--baseline`, `--max-cost-delta`, `judge:` rubrics, sandboxed `gate:`) & `uta eval export`
internal/workspace/       # per-subtask git worktrees (private-index snapshot, .worktreeinclude + CoW hydration, 3-way merge), content-hashed `.uta/workspace.yaml` lifecycle & `DevServerManager`
internal/trajectory/      # fan-out event bus + SQLite recorder
internal/otel/            # OTLP/JSON GenAI + OpenInference child spans, presets (`langfuse`, `braintrust`, `arize`, `otlp`) & live async `StreamExporter`
internal/store/           # pure-Go WAL SQLite + sqlite-vec + content-addressed SHA-256 blobs + per-session Surface
internal/ledger/          # SHA-256 hash chain, detached Ed25519 signing (`keygen`/`sign`), & EU AI Act / NIST AI 600-1 / SOC 2 compliance packs (`docs/ledger.md`)
internal/verifyguard/     # anti-tamper guard keeping repair turns from weakening tests, lint, or CI config (`docs/verify-guard.md`)
internal/sandbox/         # macOS Seatbelt + Linux bubblewrap confinement, path rules, secret-env filtering & pluggable `Runner` backends (`local`, `docker-sbx`, `sprites`, `e2b`, `ssh` — `docs/sandbox.md`, `docs/cloud-and-daemon.md`)
internal/sentinel/        # live trajectory anomaly, loop, error-rate & wall-clock watchdog
internal/shadow/          # git-initialized sandbox profile replay & billed-token drift evaluation
internal/ghpr/            # GitHub PR creation, stacked PR chains (`pr --stack` / `pr stack`), review thread sync (`pr sync`) & CI watch (`pr watch`)
```

## License

MIT — see `LICENSE`.
