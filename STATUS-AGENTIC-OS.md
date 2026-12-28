# Agentic OS & AI Director Roadmap — Status

**As of 2026-12-28 (`main` — Wave 2 AI Director + P0/P1 Security & Reliability Hardening).** Authoritative current status of the 20-item Agentic OS Mission Profiles roadmap plus the Wave 1 and Wave 2 **AI Director & Self-Improving Coordinator** pillars and subsequent security, reliability, and Windows CI hardening. (For the historical May 2026 baseline audit snapshot, see [`AUDIT-AGENTIC-OS.md`](AUDIT-AGENTIC-OS.md).)

| Milestone Tier | Count |
|---|---|
| ✅ Fully complete (10/10) | 19 |
| 🟢 Substantive & production-wired (9/10) | 1 |
| 🟡 Partial (<8/10) | 0 |
| ❌ Failed audit | 0 |
| **Total (Original 20-Item Agentic OS Matrix)** | **20** |

> **Post-Wave-2 Hardening Applied on `main`:**
> - **Security & Control Plane:** Web Mission Control bearer-token auth + strict local `Host`/`Origin`/CSRF/CSP/DOM-XSS hardening; HTTP MCP `Host`/`Sec-Fetch-Site`/client-scoped cancellation; sandbox write-denies on `.mcp.json`/`.claude/settings*.json`/`.agents/hooks.json`, Seatbelt quoting, SSRF/IMDS proxy dialer blocking, `bwrap --unshare-uts --cap-drop ALL --size`, ambient secret scrubbing across uncovered CLIs & MCP children, workspace symlink traversal validation, `uta import` atomic rollback & path containment, and ledger `Pos <= 0` / redaction forgery fixes.
> - **Governance & Policy:** Pre-execution `capability.Gate` enforcement in `scopedToolGate`, multiline/tab glob & `fs.*` path-only matching, `UTA_REPLAN:` gate-stripping & isolation/worker pinning, `verifyguard` fail-closed & NUL/symlink/skip-pattern hardening, `codex --full-auto` scoping, and sentinel screening on `mcp__*` with head/tail argument preservation.
> - **Reliability & Wave 2 Repair:** Truncated undo snapshot safety, per-block mission `par for`/`judge` semaphores, FTS5/vec0 cleanup in `Dream`/`Reindex`, blob GC protection for checkpoints/`result_ref`, optimistic-concurrency AI Merge Referee, sub-cent micro-USD budget precision + sentinel/compaction billing, `UTA_DIRECTOR_HINTS` runtime injection, honest unmeasured offline `uta optimize` metrics, ACP tool-call normalization, OTel secret redaction, non-root `bubblewrap` Docker image, and full Windows CI parity.

---

## 1. Original 20-Item Agentic OS Matrix (Updated through Wave 2)

| # | Title | Score | Verdict & Shipped Upgrades on `next` |
|---|---|---|---|
| 1 | MissionProfile schema + loader | 10/10 | ✅ **Embedded builtins**: `default`, `dev`, `ops`, `audit`, and `research` compiled directly into the binary (`internal/profile/embedded.go`), overridable via `~/.uta/profiles/` or `.uta/profiles/` (and evolved automatically via `uta optimize`). |
| 2 | Wire `--mode` flag + dev profile | 10/10 | ✅ `ApplyProfile*`, `ToolGate`, `UsageHook`, and `Sentinel` unified across `run`, `issue`, `resume`, `mission`, `shell`, `pr`, `verify`, `discuss`, `audit`, `improve`, and `serve`. |
| 3 | MCP client + server bridge | 9/10 | 🟢 Bidirectional stdio MCP + **Streamable HTTP MCP (`/mcp`)** + native `.mcp.json` tool bridging on `nebius` & `kind: openai` with clean `CloseMCP()` shutdown. |
| 4 | Publishing MCP + `ORG_STATE.md` | 10/10 | ✅ Embedded `ops` profile ships out-of-the-box with `hitl_triggers` on pushes and deploys (`Bash(* push *)`, `run_command(* deploy *)`) and `memory.consolidate: true`. |
| 5 | Audit mode kernel + Slither/Aderyn | 10/10 | ✅ Embedded `audit` profile ships built-in (`trail-of-bits`, `openzeppelin-style`, `formal-verification` personas + `slither`/`aderyn` allowlists) alongside `uta audit` SARIF/JSON reporting. |
| 6 | Context switching: threads + `state.json` | 10/10 | ✅ Thread continuity wired across `run`, `resume`, `mission`, and `shell`, plus `.git` workspace root discovery. |
| 7 | Capability gates & Sentinel | 10/10 | ✅ Canonical cross-provider tool alias matching (`internal/engine/capability/gate.go`), Claude `--disallowedTools` enforcement, OWASP ASI01 nonce fencing + prompt-injection scanning (`internal/policy/fence.go`) across web tools and `uta issue run`, OS Seatbelt/`bubblewrap` sandbox, and all 3 Sentinel bugs fixed. |
| 8 | Research mode + Tavily/WebFetch | 10/10 | ✅ Embedded `research` profile + live Tavily search/extract with citation persistence in `RESEARCH_DATABASE.md` and OWASP ASI01 untrusted-input fencing. |
| 9 | Multi-agent handoff: dev → audit → human | 10/10 | ✅ Chained profile handoffs + **Portable Cross-Provider Session Briefing Envelope** across `claude`, `agy`, `codex`, `gemini`, and `nebius`. |
| 10 | `uta mode list` + `uta dash` (mode-aware) | 10/10 | ✅ Generic-first dynamic mode pane rendering across all embedded and custom profiles in both `uta dash` and `uta serve --web` (`/api/dash`, `/api/modes`). |
| 11 | Cross-mode memory + InstitutionalMemory | 10/10 | ✅ Hybrid FTS5/BM25 + `sqlite-vec` KNN recall with **Gemini, OpenAI, Nebius (`/v1/embeddings`), and Ollama** embedders, `--direct` & `.steer` `recall_memory` injection, active worker `memory_recall` tool, and **`uta memory dream`** offline deduplication/consolidation. |
| 12 | Automated retrospectives & skill distillation | 10/10 | ✅ Per-mode retrospectives + **`uta skills crystallize`** playbooks + **`uta optimize`** GEPA reflective Pareto profile evolution over recorded failure signals and `uta eval` suites. |
| 13 | Vibe steering per mode | 10/10 | ✅ Per-mode vibe prompt steering + default `AGENTS.md` / `CLAUDE.md` / `GEMINI.md` / `SKILL.md` injection across HTTP providers. |
| 14 | Token + dollar budget hard caps | 10/10 | ✅ Exact sub-cent USD accounting, `--budget-usd` and `--budget-tokens` on `uta run`, linear `.steer` budgets, and global `uta limits` (`UsageHook`) enforced across `run`, `issue`, `shell`, `resume`, `mission`, `pr`, `verify`, and `serve`. |
| 15 | Shadow sandbox & regression evals | 10/10 | ✅ `uta shadow` initializes a baseline `.git` repo inside sandbox workdirs (supporting `--isolate`), tracks real billed SQLite tokens, and pairs with **`uta eval export`** and **`uta optimize -f evals.yaml`**. |
| 16 | Human-in-the-loop signature gates | 10/10 | ✅ TTY echo restoration fixed (`internal/hitl/echo_*.go`), `.steer` `gate human` + bound `gate choose`, OWASP ASI01 `-y` refusal on prompt-injected GitHub issues, and live interactive approval/denial inbox in `uta serve --web` (`/api/hitl/pending`, `/api/hitl/action`). |
| 17 | Latency & counterfactual cost profiling | 10/10 | ✅ `uta perf`, `uta bench`, per-lane elapsed durations in `progress.go`, exact sub-cent session footers, `uta nebius cost` 90/10 counterfactual savings reports, and **live SQLite `p50`/`p95` token/USD/latency `textDocument/hover` telemetry in `uta mission lsp`**. |
| 18 | Inter-agent whiteboard | 10/10 | ✅ Injected into planners and `--direct` worker turns, exposed via stdio & Streamable HTTP MCP (`uta_whiteboard_set|get|list`), and wired directly into parallel HTTP worker loops via **`whiteboard_write`**, **`whiteboard_read`**, and **`memory_recall`** built-in tools. |
| 19 | Mode-specific dashboards & SSE Web Control Plane | 10/10 | ✅ Real-time SSE Web Mission Control (`uta serve --web --open --demo`) with live `/api/events/stream`, clickable visual DAG + SHA-256 ledger inspector, **Time-Travel DAG Node Forking (`POST /api/sessions/fork`, "⑂ Fork from here")**, browser goal launcher, and live HITL queue. |
| 20 | Self-audit, CI truth check & tamper-evident ledger | 10/10 | ✅ SHA-256 hash-chained ledger (`uta ledger verify`), anti-tamper `verifyguard`, `uta pr watch`, `uta issue run`, and `TestREADME_CLITruthCheck` verifying every documented CLI command and flag against Cobra. |

---

## 2. Wave 1 & Wave 2 AI Director Pillars Shipped on `next`

Beyond the original 20-item MissionProfile matrix, `next` ships fourteen cohesive AI Director & self-improving coordinator capabilities across Wave 1 and Wave 2:

1. **Zero-Key Onboarding & Embedded Modes:** `uta demo` (`--instant`, `--json`, `--no-record`), `uta serve --web --open --demo`, `runtime/debug.ReadBuildInfo()` version resolution, `.git` root workspace auto-scoping, and 5 embedded MissionProfiles.
2. **Director Plan Studio & Live Multi-Lane TUI:** `uta run --plan` (and `/studio` in `uta shell`) with wave grouping, worker reassignment (`w`), gate attachment (`g`), subtask editing (`e`), subtask addition (`a`), and pruning (`x`); multi-lane live progress with elapsed durations; Tab completion & bracketed paste in `uta shell`; and code-safe TTY ANSI Markdown wrapping.
3. **Real-Time SSE Web Mission Control & Time-Travel DAG Forking (Wave 1 + Wave 2):** `/api/events/stream` SSE push, `/api/sessions/detail` DAG + SHA-256 ledger inspector, **`POST /api/sessions/fork` ("⑂ Fork from here" preserving upstream `result_ref` outcomes)**, `/api/run` launcher, and live `/api/hitl/*` approval queue ([`docs/web-dashboard.md`](docs/web-dashboard.md)).
4. **Universal Zero-Config Providers & Portable Resume:** Built-in `codex` CLI driver (`codex exec --json`), zero-config `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `OPENROUTER_API_KEY`, `GROQ_API_KEY`, and local Ollama / LM Studio auto-detection, on-disk HTTP chat session persistence, and cross-provider Portable Session Briefing Envelopes on `uta resume`.
5. **Three-Protocol Interoperability Stack:** `uta serve --acp` (Agent Client Protocol JSON-RPC 2.0 stdio server for Zed, JetBrains, Neovim & VS Code), `uta serve --mcp` + `uta serve --mcp-http` (`/mcp`), and A2A Agent Card discovery (`/.well-known/agent-card.json`).
6. **Repo-Aware Heterogeneous DAG Director & Mid-Wave `UTA_REPLAN:` (Wave 1 + Wave 2):** Automatic structural Repo Map (`internal/engine/repomap.go`), `--scout` read-only planner exploration tools, `--heterogeneous` specialist casting across installed providers, **worker-initiated `UTA_REPLAN:` dynamic acyclicity-checked wave expansion** (`internal/engine/dag.go`), inter-wave compaction, and full-fidelity DAG topology crash recovery (`--resume-session`).
7. **Auto-Worktree Isolation, AI Merge Referee & Universal `uta undo`:** `--auto-isolate` (`UTA_ISOLATION=auto`), zero-copy dependency symlink hydration (`node_modules`, `.venv`, `venv`, `vendor`) + `.worktreeinclude`, `UTA_WORKER_PORT_BASE` port namespacing, `--on-conflict referee`, and universal `uta undo` across both HTTP and CLI providers.
8. **Unified Pre-Execution Governance, `uta issue run` & OWASP ASI01 Shield (Wave 1 + Wave 2):** OS sandboxing (`Seatbelt` / `bubblewrap`), unified `ToolGate` + `UsageHook` + `Sentinel` across entry points, Claude `--disallowedTools` forwarding, and **`uta issue run <number|url>`** autonomous GitHub Issue-to-PR pipeline with cryptographic nonce fencing (`policy.FenceUntrusted`) and prompt-injection detection (`policy.DetectPromptInjection` refusing `-y` auto-approve on flagged issues — [`docs/optimize-and-issues.md`](docs/optimize-and-issues.md)).
9. **Dynamic `.steer`, N-Agent Councils & Historical LSP Telemetry (Wave 1 + Wave 2):** Dynamic `par for x in expr` over upstream structured JSON outputs, built-in `dedupe`, `split_lines`, and `recall_memory` combinators, **`uta mission lsp` `textDocument/hover` live SQLite `p50`/`p95` token, USD & latency percentiles** ([`docs/steer.md`](docs/steer.md)), and `uta discuss --council` (`<provider>[:<model>][@<persona>]` for 2..N seats).
10. **Active Worker Blackboard, Skill Crystallization & GEPA Optimizer (Wave 1 + Wave 2):** OpenAI & Nebius `/v1/embeddings` in `internal/memory/embed.go`, **active worker `whiteboard_write` / `whiteboard_read` / `memory_recall` blackboard tools** ([`docs/memory-rag.md`](docs/memory-rag.md)), `uta memory dream`, `uta skills crystallize`, `uta eval export`, and **`uta optimize`** GEPA-inspired reflective Pareto trajectory & `MissionProfile` evolution (`internal/optimize`, [`docs/optimize-and-issues.md`](docs/optimize-and-issues.md)).

---

## 3. Remaining Wave 3 Stretch Roadmap

| Stretch Item | Scope |
|---|---|
| **Release `v0.18.0` (`next` → `main`) & Channel Sync** | Merge `next` to `main`, cut `v0.18.0` binaries, and update `unleashtheagents/homebrew-tap` and `unleashtheagents.ai`. |
| **Downstream `kind: acp` Subprocess Client Driver** | Drive ACP-speaking external agent CLIs via bidirectional JSON-RPC (`session/request_permission`) in addition to stdio flags & OS sandboxing. |
| **TTY Mid-Flight Broadcast Keystrokes & Shell Intent Classifier** | Live `[s]` / `[p]` mid-wave operator broadcast keystrokes in TTY runs and automatic single-turn vs. DAG intent routing in `uta shell`. |
