# `uta serve --web` — 11-View Embedded Local Control Plane & Installable Mobile PWA

`uta serve --web` launches `uta`'s self-contained, zero-build, loopback-bound
HTTP Control Plane (`http://127.0.0.1:8080`) compiled directly into the single
Go binary via `//go:embed` (`internal/web/assets/`). It ships zero npm runtime
dependencies and zero external CDN requests, installs as a standalone **Mobile
PWA** (`/manifest.webmanifest`, `/sw.js`) with **pure-Go terminal QR pairing**
(`uta serve --web --pair`), streams live telemetry over Server-Sent Events (SSE)
with `Last-Event-ID` reconnection and polling fallback, proxies per-worktree dev
servers over a loopback SSRF-locked reverse proxy (`/preview/{id}/`), exposes a
CSP-safe **Web Terminal VT drawer** for detached `uta daemon` hosts, and
co-hosts **Streamable HTTP MCP (`2025-11-25`)** on `/mcp`, **A2A Discovery &
JSON-RPC 2.0** on `/.well-known/agent-card.json` and `/api/a2a/rpc`, **AG-UI
SSE** on `/api/ag-ui/stream`, and **HMAC-signed HITL webhook callbacks** on
`/api/hitl/callback`.

## Quick Start

```sh
# Launch on default address (http://127.0.0.1:8080) and open in browser
uta serve --web --open

# Explore an isolated, zero-key offline demo DB (~/.uta untouched)
uta serve --web --open --demo
uta demo --web --open

# Custom port with optional Bearer token protection for /api/*, /.well-known/agent-card.json, and /mcp
UTA_WEB_TOKEN="$(openssl rand -hex 24)" uta serve --web --port 9090

# Enable single-use QR pairing for the Installable Mobile PWA (default 5m invite TTL, auth enforced automatically)
uta serve --web --pair --port 8080
uta serve --web --pair --pair-ttl 10m --pair-url https://devbox.tailnet.ts.net:8080 --port 8080

# Companion CLI workflows surfaced live in the cockpit (Terminal VT drawer, #/board queue, CDP preview check, Local Privacy Shield)
uta daemon start
uta daemon status
uta daemon ps
uta automations list
uta automations queue
uta browser check http://127.0.0.1:8080 --assert-selector "#app-shell" --fail-on-console
uta privacy status
uta privacy models
uta privacy test --mode deterministic
```

When launched inside a project directory (`.uta/project.yaml` or git root), the
control plane automatically scopes sessions, memory, whiteboard, ideas,
worktrees, and PRs to that workspace.

> For standalone MCP transports (`--mcp`, `--mcp-http` defaulting to port
> `8081`) or the upstream ACP IDE server (`--acp`), see
> [`docs/mcp-server.md`](mcp-server.md) and [`docs/acp.md`](acp.md).

---

## Architecture, Asset Delivery, Theme & Desktop Alerts

- **Standalone `internal/web/` package + zero-build `internal/web/assets/` embed:**
  The control plane lives in its own cycle-free Go package (`internal/web/`,
  wired from `internal/cli/serve_web.go` via `web.Deps` with zero `internal/cli`
  imports):
  - `server.go` — `Server`, `NewServer`/`NewHandler`, security middleware,
    `IsLocalhostHost`, host+port `IsSameOriginLocalRequest`, `UTA_WEB_TOKEN`
    Bearer/cookie auth, bounded JSON decoding, redacted responses, and static
    asset serving.
  - `sessions.go` — sessions, waterfall, DAG graph, checkpoints, 512-entry LRU
    `LedgerCache`, `planSessionFork`, and live `/steer`.
  - `sse.go` — `NotifyHub` (capped at 64 concurrent SSE clients),
    `/api/events/stream`, and `/api/ag-ui/stream`.
  - `runs.go` — `ActiveRunRegistry` (capped at 8 concurrent web-launched runs),
    `/api/runs/*` (including `review_plan` and `pause_before`), and
    `/api/missions/check`.
  - `plan_studio.go` — Web Plan Studio (`awaiting_plan_approval`,
    `GET/POST /api/runs/{id}/plan`, OWASP ASI01 inline comment fencing),
    `BreakpointGate` registry (`awaiting_breakpoint`,
    `GET/POST /api/runs/{id}/breakpoint`), and hash-chained `state_patched`
    ledger provenance recording.
  - `races.go` — Best-of-N tournament listing, inspection, and winner
    integration (`GET /api/races`, `GET /api/races/{id}`,
    `POST /api/races/{id}/pick`).
  - `worktrees.go`, `search.go`, `prs.go` — git worktrees + inline diff review
    re-prompts (plus `Deps.OnWorktreeCleanup` hook for automatic dev-server stop
    and `.uta/workspace.yaml` teardown on Discard/Integrate), unified
    `GET /api/search`, and GitHub PR inspection/replies.
  - `board.go` — 4-column `#/board` Kanban aggregator (`GET /api/board`) and
    atomic `<stateDir>/automations/queue.json` review queue endpoints
    (`GET /api/automations/queue`, `POST /api/automations/queue/{id}/action`).
  - `preview.go` — per-worktree `DevServerController` endpoints
    (`GET/POST /api/worktrees/{id}/devserver`) and strictly loopback-only
    SSRF-locked reverse proxy (`GET/POST /preview/{id}/...`).
  - `terminal.go` — detached `DaemonController` endpoints
    (`GET /api/daemon/hosts`, ANSI-stripped redacted SSE stream, audited stdin,
    and host stop).
  - `pwa.go` — `PairManager` single-use QR pairing (`POST /api/pair/exchange`,
    `GET /api/pair/status`), pure-Go ISO/IEC 18004 V1–6 Reed-Solomon terminal
    QR encoder (`RenderTerminalQR`), and static `/manifest.webmanifest` +
    `/sw.js` PWA handlers.
  - `governance.go` & `protocols.go` — dashboard snapshot, providers, HITL
    queue/callbacks, cost, bi-temporal memory, whiteboard, ideas, skills,
    co-hosted `/mcp`, interactive MCP tester, ACP snippets, and A2A JSON-RPC.
  - `privacy.go` — `PrivacyController` host hook (`Deps.Privacy`) and endpoints
    for Local Privacy Shield readiness (`GET /api/privacy/status`), curated
    SHA-256-pinned Hugging Face presets (`GET /api/privacy/models`), interactive
    local dry-run anonymization (`POST /api/privacy/test`), and explicit
    user-triggered model setup (`POST /api/privacy/setup`).
  - `internal/web/assets/` (`embed.go` exporting `var Assets embed.FS`) — all
    HTML, CSS, SVG, fonts (`Fraunces`, `Geist`, `IBM Plex Mono`), PWA manifest
    & service worker (`manifest.webmanifest`, `sw.js`), Web Terminal drawer
    (`js/terminal.js`), and ES modules (`js/` + `js/views/`, including
    `js/views/board.js`) compiled into the single binary to run completely
    offline.
- **`gzip` + `ETag` / `304 Not Modified` asset delivery:** `serveEmbeddedAsset`
  caches every embedded asset in memory (`sync.Map`) with a SHA-256 `ETag`
  (`"<hex>"` uncompressed, weak `W/"<hex>"` when gzipped) and
  `Cache-Control: public, max-age=300`. Compressible text/vector files
  (`.html`, `.js`, `.mjs`, `.css`, `.svg`, `.json`, `.txt`, `.xml`) are
  pre-compressed once with `gzip` and served with `Content-Encoding: gzip` and
  `Vary: Accept-Encoding` when the client accepts gzip (respecting `q=0`),
  while `.woff2` fonts stay uncompressed. Matching `If-None-Match` requests
  return `304 Not Modified` immediately with zero payload.
- **Design system:** Dark obsidian canvas by default (`#08080b` canvas,
  `#0d0d12` / `#14141b` / `#1c1c26` surfaces, `#7c5cff` accent violet, `#5cffa8`
  mint, `#ffb547` amber warn, `#ff7a59` coral alert, `#38bdf8` info) with a
  **Light / Dark theme toggle** persisted in `localStorage` and responsive
  narrow-viewport stacking.
- **Live SSE streaming:** Subscribes to `GET /api/events/stream` with
  `Last-Event-ID` resumption, exponential backoff, polling fallback, immediate
  reconnect after `401` token entry, and active-run tracking
  (`GET /api/runs/active`).
- **Opt-in desktop notifications:** Click the header bell icon (persisted under
  `localStorage` key `uta_notifications` via the browser `Notification` API) to
  opt into native desktop alerts whenever a new HITL approval request arrives or
  a broken SHA-256 ledger chain is detected.

---

## The 11 Views

Hash-routed persistent shell with a collapsible `01`–`11` left navigation rail,
topbar **`>_ Terminal`** button (`T`) opening the detached daemon VT drawer,
top **`[+ New Run]`** modal (supporting orchestrated runs with **Local Privacy
Shield** / `privacy_shield`, **Review Plan in Plan Studio** / `review_plan`, and
optional `pause_before` node breakpoints, plus live `.steer` static checks), and `Cmd+K` / `Ctrl+K` focus-trapped command
palette backed by unified backend search (`GET /api/search`):

| # | Route | View | Key Capabilities |
|---|---|---|---|
| `01` | `#/overview` | **Overview** | Real `sessions_total` and Sentinel alert KPIs, active threads, 24h cost SVG sparkline, recent retrospectives, and quick jumps. |
| `02` | `#/sessions` / `#/sessions/<id>` | **Sessions & Mission Inspector** | Filterable session list with ledger and `live` badges, **Web Plan Studio** (`awaiting_plan_approval` interactive subtask/worker/gate/comment review), **Node Breakpoint** banner (`awaiting_breakpoint` continue/patch/abort), **Cancel Run** for active runs, **Compare Runs**, **Export Snapshot** (offline `.html` Audit Snapshot), **Live Director Steer** bar (`POST /api/sessions/steer`), **Counterfactual Fork Drawer** (`POST /api/sessions/fork` with `dry_run`, `state_patches`, `pause_before`, and `execute`), plus tabs: **DAG** (clickable SVG topological graph with node patch/breakpoint drawer), **Waterfall**, **Transcript** (incremental O(1) SSE append), **Replay** scrubber, **Checkpoints**, and **Compare**. |
| `03` | `#/approvals` | **Approvals (HITL)** | Live concurrent pending queue (`/api/hitl/pending` + SSE; per-action pending files so sibling approvals never clobber each other), severity badge, deadline countdown, formatted `detail` preview, `gate choose` radio options, optional deny reason, `A`/`D` keyboard triage, durable `suspended_runs` auto-resume on approval, and recent decisions. |
| `04` | `#/cost` | **Cost & Budgets** | `24h` / `7d` / `30d` window selector, stacked SVG bars by mode and provider, top spending sessions table, provider budget cap meters, and **30d burn projection alerts**. |
| `05` | `#/memory` | **Memory & Whiteboard** | Bi-temporal institutional facts with Active / Historical / `As-Of` filters and search, inline Supersede modal + Forget action; Whiteboard key table with live JSON editor. |
| `06` | `#/ledger` | **Ledger & Sentinel** | Hash-chain verification table sorting `broken`/`warning` sessions first, expandable `problems[]` drill-down, principal / per-session surface / Ed25519 signature details, and Sentinel alerts. |
| `07` | `#/modes` | **Modes & Ideas** | Dynamic trait-dispatched MissionProfile panes rendered from `/api/dash` plus the project Ideas backlog. |
| `08` | `#/providers` | **Providers & Skills** | Detected CLI, `kind: openai`, and `kind: acp` provider cards, **Local Privacy Shield & Hugging Face Models** card (status badges, 4 curated SHA-256-pinned HF model setup cards with confirmation modal, and side-by-side **Dry-Run Anonymizer Tester**), Nebius × Nemotron 5-tier routing map, and discovered `AGENTS.md` / `SKILL.md` / hooks catalog. |
| `09` | `#/protocols` | **Protocols (MCP / ACP / A2A)** | **Interactive MCP Tool Tester** (`POST /api/mcp/invoke` using MCP `ToolAnnotations` for `confirm: true` guards), **Interactive MCP Resource Reader** (`GET /api/mcp/resource`), MCP schema & SEP-1686 async `tasks/*` browser, copyable Zed / JetBrains / Neovim ACP config snippets, A2A Agent Card viewer (including `securitySchemes` when `UTA_WEB_TOKEN` is set), and **Interactive A2A JSON-RPC Tester** (`POST /api/a2a/rpc` with `message/send`, `message/stream` SSE, `tasks/get`, `tasks/resubscribe`, `tasks/cancel`). |
| `10` | `#/worktrees` | **Worktrees & PRs** | Isolated worktree cards (branch, head, clean/dirty, file/± stats), **1-click IDE deep-links** (`VS Code`, `Cursor`, `Zed`) + **`Copy ACP`**, **Dev Server & Live Preview** panel (`/preview/{id}/` sandboxed iframe, live logs, **Visual DOM Review** → OWASP ASI01 `POST /api/worktrees/{id}/review`), client-side **Unified / Split** diff viewer with inline diff line comments, **Integrate** & **Discard** confirm drawers (auto-stopping dev servers & running trusted `.uta/workspace.yaml` teardown), **Races (Best-of-N)** side-by-side candidate diff picker with `verifyguard` `TAMPERED` alerts and 1-click **Pick & Integrate** (`GET /api/races`, `POST /api/races/{id}/pick`), plus GitHub PR list, thread viewer, and reply composer. |
| `11` | `#/board` | **Mission Board (Kanban & Queue)** | Unified 4-column Kanban board (**Queued**, **In Progress**, **In Review**, **Done**) aggregating `<stateDir>/automations/queue.json`, active/stored sessions, linked worktrees, Best-of-N races, and backlog ideas with kind/search filters, 1-click **Mark Merged** / **Requeue** / **Dismiss** queue actions, and direct jumps to Sessions, Worktrees, Races, and the Daemon Terminal drawer. |

---

## Highlighted Control Plane Features

### 1. Live Director Steer (`POST /api/sessions/steer`)

Inside `#/sessions/<id>`, the **Live Director Steer** bar lets operators guide
an active multi-wave DAG run without aborting in-flight workers:

```json
POST /api/sessions/steer
{
  "session_id": "<id-or-prefix>",
  "note": "Keep public signatures unchanged and add table-driven race tests",
  "pause_after_wave": false
}
```

- Resolves the session (`404` if unknown, `403` on cross-origin requests), writes
  guidance to the SQLite Whiteboard steering mailbox (`steer:notes:<id>` and/or
  `steer:pause:<id>`), broadcasts a live SSE steer event, and returns
  `200 OK {"ok": true, "session_id": "<id>", "note_recorded": true, "pause_after_wave": false}`.
- At the next inter-wave barrier, `Supervisor` records new notes in the SHA-256
  trajectory and injects `## Live Operator Steering` into downstream wave
  prompts and final synthesis — or halts cleanly after the current wave when
  `pause_after_wave: true` so `uta run --resume-session <id>` resumes with zero
  wasted tokens.

### 2. Web Plan Studio (`review_plan`, `awaiting_plan_approval`, `GET/POST /api/runs/{id}/plan`)

Launching a run from the **`[+ New Run]`** modal with **Review plan before
executing** checked — or sending `"review_plan": true` to `POST /api/runs` —
wires `RunRequest.ApprovePlan` to the server's `PlanApprovalHook`:

1. Once the planner proposes a DAG, the session transitions to status
   **`awaiting_plan_approval`**, the active run registry updates, and SSE emits
   a **`plan_pending`** event without busy polling.
2. **`GET /api/runs/{id}/plan`** returns the pending `PendingPlanSnapshot`
   (`session_id`, `status`, `goal`, `default_worker`, `created_at`,
   `subtasks[]` with `id`, `title`, `description`, `prompt`, `worker`, `needs`,
   `files_touched`, `verify_cmd`, `retry_gate`, `isolation`, `comments`, plus
   top-level `comments` and `available_workers`).
3. Inside `#/sessions/<id>`, the interactive **Plan Studio** panel lets
   operators edit subtask descriptions/prompts, reassign workers, attach or
   modify `verify_cmd` gates, adjust `needs` dependencies, add/drop subtasks,
   and attach **inline plan comments** (either plan-wide or anchored to a
   specific `subtask_id`).
4. **`POST /api/runs/{id}/plan`** accepts `{"action": "approve" | "cancel", "subtasks": [...], "comments": [...]}`:
   - Validates DAG structure and acyclicity (`engine.ValidatePlanDAG`),
     subtask count bounds (up to 64), and worker availability.
   - Redacts inline comments (up to 64 comments, 4 KiB each) and wraps them
     with OWASP ASI01 **`policy.FenceUntrusted("plan-studio-review", ...)`**
     before appending them to subtask prompts.
   - Broadcasts SSE **`plan_resolved`** and unblocks execution immediately (or
     cancels cleanly with `ErrPlanCancelled`).

### 3. Counterfactual `state_patches` Fork & Node Breakpoints (`POST /api/sessions/fork`, `GET/POST /api/runs/{id}/breakpoint`)

Every session's **Fork Drawer** (and clickable DAG node drawer in
`#/sessions/<id>`) uses `planSessionFork` to compute the exact transitive
closure of upstream dependencies (`needs` edges from both subtask metadata and
`plan_proposed` events) up through a chosen `through_spec_id` (or
`subtask_id`), reloading full content-addressed `result_ref` blobs from SQLite
as `PriorOutcomes` so upstream tokens are never re-spent while leaving the
parent session's SHA-256 ledger immutable.

Operators can attach **counterfactual `state_patches`** and pre-execution
**node breakpoints (`pause_before`)** to both forks (`POST /api/sessions/fork`)
and fresh runs (`POST /api/runs` for `pause_before`):

```json
POST /api/sessions/fork
{
  "session_id": "<parent-id>",
  "through_spec_id": "s1",
  "goal": "Revised goal for downstream waves",
  "worker": "claude",
  "mode": "dev",
  "state_patches": {
    "subtask_outputs": { "s1": "Corrected upstream analysis output..." },
    "subtask_prompts": { "s2": "Implement rate limiter using token bucket..." },
    "whiteboard_kv":   { "design.choice": "{\"algo\":\"token-bucket\"}" }
  },
  "pause_before": ["s2"],
  "dry_run": true,
  "execute": false
}
```

- **Strict validation bounds (`engine.StatePatches.Validate`):** at most `64`
  entries per map (`subtask_outputs`, `subtask_prompts`, `whiteboard_kv`) and
  at most `64` `pause_before` IDs, `128` bytes max whiteboard key length,
  `512 KiB` max per patched value, and `2 MiB` max aggregate payload size.
- **Preserves DAG structure on counterfactual edits:** supplying
  `state_patches` preserves `through_spec_id` and downstream `RerunSpecs`
  (applying `subtask_prompts` directly to matching specs and `subtask_outputs`
  to preserved `PriorOutcomes`) instead of forcing a full replan.
- **Tamper-evident `state_patched` ledger provenance:** patched outputs and
  prompts are persisted into the content-addressed blob store (`Deps.Blobs`),
  `whiteboard_kv` entries are written with `author_mode = "state_patch"`, and
  a SHA-256 hash-chained **`state_patched`** trajectory event seals every
  `StatePatchRecord` (`kind`, `target`, `original_hash`, `patched_ref`,
  `patched_hash`, `original_len`, `patched_len`, `applied_at`) into the child
  session's ledger while leaving the parent ledger untouched.
- **`"dry_run": true`** returns `200 OK` with zero database writes and zero
  provider calls, previewing `parent_session_id`, `through_spec_id`,
  `preserved_subtasks`, `rerun_subtasks`, `recovered_subtasks`, `rerun_goal`,
  `worker`, `was_dag`, `state_patches`, `patch_records`, and `pause_before`.
- **`"execute": true`** launches an asynchronous governed child run
  (`Surface: "web"`, full `ApplyProfile` → MCP → HITL → `ToolGate` → `Sentinel`
  preamble, registered in `/api/runs/active` for live cancellation and SSE
  streaming).
- **`"execute": false` (with `"dry_run": false`)** persists a prepared forked
  child session and returns a copyable CLI `resume_cmd`.
- **Node Breakpoints (`pause_before`, `awaiting_breakpoint`, `GET/POST /api/runs/{id}/breakpoint`):**
  - Any DAG node ID listed in `pause_before` (or toggled dynamically via the
    DAG view) pauses cleanly via `engine.BreakpointGate` right before execution
    — zero busy polling, serialized across concurrent nodes — transitioning the
    session to **`awaiting_breakpoint`** and broadcasting SSE
    **`breakpoint_hit`**.
  - **`GET /api/runs/{id}/breakpoint`** inspects `active`, `state`,
    `pause_before[]`, and the paused `BreakpointSnapshot` (`spec_id`, `title`,
    `worker`, `prompt`, `needs`, `prior_outcomes`, `paused_at`).
  - **`POST /api/runs/{id}/breakpoint`** accepts:
    - `{"action": "continue", "state_patches": {...}}` — optionally persists
      and records additional `state_patches` (`state_patched` ledger event),
      unblocks the paused node, and emits SSE **`breakpoint_resolved`**.
    - `{"action": "abort", "reason": "..."}` — aborts execution at the
      breakpoint (`ErrBreakpointAborted`).
    - `{"action": "add" | "remove", "spec_id": "s3"}` — adds or removes a node
      breakpoint live while the run is in flight.

### 4. Races (Best-of-N) Side-by-Side Diff Picker (`GET /api/races`, `POST /api/races/{id}/pick`)

Inside `#/worktrees`, the **Races (Best-of-N)** sub-tab reads recorded
cross-vendor tournament artifacts from `<stateDir>/races/*.json` (produced by
[`uta race`](race-and-plan.md)):

- **`GET /api/races`** lists all persisted `RaceRecord` files newest-first
  (path-confined IDs, 8 MiB file safety cap, redacted output);
  **`GET /api/races/{id}`** returns a single tournament record including every
  candidate's `worker`, `model`, `status`, `diff_stat`, `diff_unified`,
  `changed_files`, `verify_passed`, `verify_output`, `verify_tampered`,
  `tamper_details`, `judge_score`, `judge_rationale`, tokens, `cost_usd`, and
  `latency_ms`.
- Compares candidates side-by-side in the browser with Unified/Split diff
  rendering, verification badges, judge scores/rationales, and prominent
  **`TAMPERED`** alerts whenever `verifyguard` caught check/test weakening.
- Clicking **Pick & Integrate** calls **`POST /api/races/{id}/pick`** with
  `{"candidate_id": "<cand>", "cleanup_losers": true}` (default `true`), which
  delegates to `engine.IntegrateRaceWinner` to atomically merge the winning
  worktree into the workspace (refusing tampered candidates with `400` and
  dirty/conflicting trees with `409`) and optionally clean up losing worktrees.

### 5. Offline `.html` Audit Snapshot Export (`internal/web/assets/js/snapshot.js`)

In `#/sessions/<id>`, clicking **Export Snapshot** compiles the session's
summary, topological SVG DAG, subtask waterfall, token/USD totals, and SHA-256
ledger verification status into a single self-contained, dark-styled `.html`
file suitable for attaching to tickets, compliance reviews, or incident
postmortems. Generated HTML is strictly HTML-escaped and contains **zero
`<script>` tags, zero inline event handlers, and zero inline `style`
attributes**.

### 6. 30-Day Burn Projection Alerts (`#/cost`)

In **Cost & Budgets**, provider monthly caps are evaluated against both current
utilization and a 24h→30d extrapolated run rate (`day_usd_cents * 30`):

- **Warning (`warn`)**: utilization reaches `≥ 70%`, or 30-day projected burn
  exceeds the monthly cap with more than 7 days remaining.
- **Critical (`hot`)**: utilization reaches `≥ 90%`, or 30-day projected burn
  exceeds the monthly cap with `≤ 7` days to cap exhaustion (showing estimated
  `~Nd to cap`).

### 7. Co-Hosted `/mcp`, A2A Streaming & Persistence (`POST /api/a2a/rpc`), AG-UI SSE & Durable HITL

- **Co-hosted Streamable HTTP MCP (`/mcp`)**: `uta serve --web` mounts the full
  MCP `2025-11-25` Streamable HTTP handler on `/mcp` (including canonical
  **`ToolAnnotations`**, **SEP-1686 async `tasks/*`** via `params.task` +
  `tasks/{get,result,list,cancel}`, and RFC 9728
  `GET /.well-known/oauth-protected-resource` when `UTA_WEB_TOKEN` is set — see
  [`docs/mcp-server.md`](mcp-server.md)). Both `/api/mcp/invoke` and A2A derive
  mutating/read-only confirmation requirements dynamically from each tool's
  `ToolAnnotations` (`readOnlyHint` / `destructiveHint`). Sessions started
  through `/mcp` seal `surface = "mcp"`, while Web UI launches seal
  `surface = "web"` concurrently with zero interference (R5 per-session surface
  sealing).
- **A2A Agent Card, `securitySchemes`, Streaming SSE & Resumable SQLite Tasks (`POST /api/a2a/rpc`)**:
  - **Discovery (`GET /.well-known/agent-card.json` / `GET /api/a2a/card`):**
    Publishes `uta`'s annotation-tagged skills, `capabilities.streaming: true`,
    MCP/ACP/AG-UI extension endpoints, and — whenever `UTA_WEB_TOKEN` is set —
    OpenAPI-style **`securitySchemes`** (`bearerAuth`: `type: "http"`,
    `scheme: "bearer"`) and `security: [{"bearerAuth": []}]` (omitted cleanly in
    open local mode).
  - **JSON-RPC & SSE methods (`POST /api/a2a/rpc`):**
    - `message/send` — synchronous JSON-RPC task execution.
    - **`message/stream`** — returns `text/event-stream` SSE frames emitting
      JSON-RPC `TaskStatusUpdateEvent` (`kind: "status-update"`, `working` →
      `input-required` / `completed` / `failed` / `canceled`) and
      `TaskArtifactUpdateEvent` (`kind: "artifact-update"`, `lastChunk: true`).
    - `tasks/get` — fetches a task from memory, SQLite `a2a_tasks`, or stored
      session fallback.
    - **`tasks/resubscribe`** — attaches a live SSE stream to an active task,
      replays artifacts + status for terminal or `input-required` tasks, or
      falls back to persisted SQLite session status.
    - `tasks/cancel` — cancels an active `working` or paused `input-required`
      task.
  - **Resumable `input-required` confirmation:** Invoking a mutating tool
    without `"confirm": true` pauses the task in non-terminal
    `input-required` state (cancelable via `tasks/cancel`). Sending a follow-up
    `message/send` or `message/stream` referencing the same `taskId` with
    `"confirmed": true` / `"confirm": true` (or approval text) resumes and
    completes the task; rejection text cancels it.
  - **Durable SQLite persistence (`0014_durability_and_a2a.sql` → `a2a_tasks`):**
    When `Store` is configured, `web.NewServer` automatically persists A2A task
    state through `a2a_tasks` (write-through on state transitions, read-through
    on `tasks/get`, `tasks/resubscribe`, `tasks/cancel`, and `input-required`
    resume), so paused tasks resume cleanly across `uta serve --web` restarts.
- **AG-UI Compatible SSE (`GET /api/ag-ui/stream`)**: streams redacted
  trajectory events translated into AG-UI envelopes (`RUN_STARTED`,
  `TOOL_CALL_START`, `TOOL_CALL_END`, `TEXT_MESSAGE_CONTENT`, `RUN_FINISHED`,
  `RUN_ERROR`, `STATE_DELTA`), honoring `?session=<id>`, `?after_id=<n>`, and
  `Last-Event-ID`.
- **Concurrent HITL, Configurable Callback TTL (`UTA_HITL_CALLBACK_TTL`), Persistent Nonces & Durable `suspended_runs` Auto-Resume:**
  - **Concurrent pending gates:** Pending HITL prompts write per-action
    `<actionID>.pending.json` files enumerated by `hitl.ListPending` and
    resolved by `hitl.ReadPendingAction(sessionDir, actionID)` so concurrent
    approvals in the same session never overwrite or shadow each other.
  - **HMAC-Signed HITL Callback (`POST /api/hitl/callback`) & `UTA_HITL_CALLBACK_TTL`:**
    Accepts `{"token": "<signed-token>"}` links emitted by
    `uta hitl notify --callback-base`, verifying the HMAC-SHA256 signature
    against `UTA_HITL_WEBHOOK_SECRET` (min 16 bytes) and resolving the pending
    approval or denial (`401` on invalid/expired token, `404` if no longer
    pending, `409` on replayed nonce, `503` when `UTA_HITL_WEBHOOK_SECRET` is
    unset). Callback token lifetime defaults to `15m` and can be raised up to
    `7d` for long-running async approvals via **`UTA_HITL_CALLBACK_TTL`**
    (accepting Go durations like `24h` / `168h` or day suffix `7d`). Replay
    protection persists in SQLite (`0013_hitl_nonces.sql` → `hitl_nonces`),
    rejecting replayed nonces across restarts.
  - **Durable zero-process `suspended_runs` auto-resume (`0014_durability_and_a2a.sql`):**
    DAG and Reflector runs configured with `SuspendOnHITL` checkpoint state to
    the SQLite `suspended_runs` table and exit cleanly (`ErrRunSuspended`)
    without holding an idle worker process while waiting on a human. When the
    matching `action_id` is approved or chosen via `POST /api/hitl/action` or
    `POST /api/hitl/callback`, the web server looks up
    `GetSuspendedRunByAction(actionID)` and asynchronously resumes the run
    (`Supervisor.ResumeDAG` / `Supervisor.ResumeReflector`), returning
    `"resumed": true` in the JSON response.

### 8. Inline Diff Line Comments → Re-Prompt Worktree Worker (`POST /api/worktrees/{id}/review`)

Inside `#/worktrees`, both Unified and Split diff viewers let operators attach
inline review comments directly to specific files and diff lines, then click
**Re-prompt Worker** to launch a focused repair run inside that exact worktree:

```json
POST /api/worktrees/{id}/review
{
  "comments": [
    {"file": "internal/web/server.go", "line": 420, "body": "Reject cross-port localhost Origin headers"}
  ],
  "worker": "claude",
  "mode": "dev",
  "goal": "Address inline review comments"
}
```

- Protected by `IsLocalhostHost`, `UTA_WEB_TOKEN`, host+port CSRF
  (`IsSameOriginLocalRequest`), bounded JSON decoding (1 MiB), non-main
  worktree validation (`404` unknown ID, `400` main worktree or empty
  comments), and strict input bounds (up to 50 comments, 4 KiB per comment
  body or optional `goal`, 512-byte relative file paths rejecting absolute
  paths and `..` traversal).
- Redacts comment text via `internal/redact` and wraps inline review comments
  with `policy.FenceUntrusted("worktree-inline-review", ...)` (OWASP ASI01
  prompt-injection fencing).
- Acquires a slot from `ActiveRunRegistry` (sharing the 8-run concurrency
  semaphore; `429` when full), runs an asynchronous governed `Supervisor`
  targeting `wt.Path` (`Surface: "web"`), and returns `200 OK`
  `{"ok": true, "session_id": "<id>", "worktree_id": "<id>", "branch": "<branch>", "status": "running", "comments_count": 1}`
  so the cockpit navigates straight to `#/sessions/<session_id>`.

### 9. Unified `⌘K` Search (`GET /api/search?q=<query>&limit=20`)

`GET /api/search?q=<query>&limit=20` powers the debounced live search inside
the `Cmd+K` / `Ctrl+K` Command Palette (`q` capped at 512 bytes; `limit`
clamped to `1..50`, default `20`; empty `q` returns empty groups with
`total: 0`), searching across five workspace domains in a single redacted
response:

```json
{
  "query": "sandbox",
  "total": 3,
  "groups": {
    "sessions": [{"id": "...", "goal": "...", "status": "...", "mode_name": "...", "worker": "..."}],
    "memory": [{"id": 7, "body": "...", "mode_name": "..."}],
    "events": [{"id": 42, "session_id": "...", "kind": "...", "summary": "..."}],
    "ideas": [{"id": "...", "title": "...", "status": "...", "mode": "..."}],
    "worktrees": [{"id": "...", "branch": "...", "path": "...", "dirty": false}]
  }
}
```

- Protected by `IsLocalhostHost` and `UTA_WEB_TOKEN`, escaping SQLite `LIKE`
  wildcards safely and scrubbing every returned snippet (truncated to 240
  runes) through `internal/redact`.
- Clicking any grouped result (`Sessions`, `Memory`, `Events & Errors`,
  `Ideas`, `Worktrees`) jumps directly to the matching view or session.

### 10. `#/board` Kanban Mission Board & Automation Review Queue (`GET /api/board`, `/api/automations/queue`)

View `11` (`#/board`, shortcut `G` then `B`) unifies every active and queued
engineering task into four columns (**Queued**, **In Progress**, **In Review**,
**Done**):

- **`GET /api/board`** aggregates five card kinds (`queue`, `session`,
  `worktree`, `race`, `idea`) across `<stateDir>/automations/queue.json`,
  active runs and recent SQLite sessions, linked git worktrees, persisted
  Best-of-N races, and improvement backlog ideas, returning sorted columns,
  per-column totals, and `kind_counts`.
- **`GET /api/automations/queue`** reads `<stateDir>/automations/queue.json`
  (matching [`uta automations`](automations-and-preview.md)'s `QueueFile`
  schema, 8 MiB safety cap, optional `?status=` filter, secret-redacted).
- **`POST /api/automations/queue/{id}/action`** accepts
  `{"action": "dismiss" | "requeue" | "mark_merged"}` (same-origin protected),
  atomically rewrites `queue.json` (`0600`), and notifies connected SSE clients
  so all open browser/mobile tabs refresh immediately.

### 11. Worktree Preview Reverse-Proxy, Visual DOM Review & 1-Click IDE Deep-Links

Inside `#/worktrees`, every worktree card now integrates live previewing, visual
feedback, and instant editor handoff:

- **1-click IDE deep-links & `Copy ACP`:** Every worktree card renders direct
  `vscode://file/...`, `cursor://file/...`, and `zed://file/...` deep-links
  (URL-encoded from the worktree's absolute path) plus a **`Copy ACP`** button
  copying a worktree-scoped `uta serve --acp` JSON snippet with `cwd`.
- **Managed Dev Server & Loopback Preview Reverse-Proxy
  (`GET/POST /api/worktrees/{id}/devserver`, `/preview/{id}/...`):**
  - `POST /api/worktrees/{id}/devserver` (`{"action": "start" | "stop"}`) drives
    `Deps.DevServer` (`workspace.DevServerManager`), starting the
    content-hash-trusted `.uta/workspace.yaml` `run.command` on an allocated
    loopback port (`127.0.0.1`) inside `sandbox.Current()` and returning the
    redacted 128 KiB log tail (`GET ?lines=100`, max `500`) and
    `preview_url: "/preview/<id>/"`.
  - **`/preview/{id}/...`** proxies HTTP requests **strictly to
    `127.0.0.1:<port>`** via a custom loopback-only `DialContext` (bypassing
    `HTTP_PROXY`/`HTTPS_PROXY` and rejecting any non-loopback host or invalid
    port with `403` to prevent SSRF). Outbound proxy requests strip
    `Authorization`, `Proxy-Authorization`, `Cookie`, and `X-Forwarded-*` /
    `Forwarded` headers; upstream responses strip `Set-Cookie` and
    `X-Frame-Options`, apply `Content-Security-Policy: frame-ancestors 'self'`,
    and rewrite root-relative or loopback `Location` redirects under
    `/preview/{id}`.
  - Discarding or integrating a worktree invokes `Deps.OnWorktreeCleanup` to
    stop its managed dev server and run trusted `.uta/workspace.yaml` teardown
    automatically.
- **Visual DOM Review → OWASP ASI01 `POST /api/worktrees/{id}/review`:**
  Directly below the sandboxed preview iframe (`sandbox="allow-scripts
  allow-forms allow-popups"`), operators can capture a relative target file,
  CSS selector, rendered element text excerpt, pasted browser console errors,
  and visual review note, dispatching them through the existing OWASP
  ASI01-fenced `POST /api/worktrees/{id}/review` endpoint to re-prompt a worker
  in that exact worktree.

### 12. Web Terminal VT Drawer (`GET /api/daemon/hosts`, SSE Stream & Audited Stdin)

Click **`>_ Terminal`** in the top bar (or press **`T`**, or launch from
`#/board` or `Cmd+K`) to open the CSP-safe **Web Terminal VT Pane** backed by
`Deps.Daemon` (lazily dialing [`uta daemon`](cloud-and-daemon.md)):

- **`GET /api/daemon/hosts`** returns running and recent detached daemon hosts
  (cleanly returning an empty list rather than `500` when `uta daemon` is not
  started).
- **`GET /api/daemon/hosts/{id}/stream`** streams initial scrollback followed by
  live SSE chunks (wired through `daemon.Client.StreamLive` so scrollback is
  never duplicated), stripping ANSI escape sequences (`StripANSI`) and
  redacting secrets before rendering into a `<pre role="log">` viewport with
  Follow, Reconnect, Clear, Copy, and `Send Ctrl-C` controls.
- **`POST /api/daemon/hosts/{id}/input`** forwards up to **64 KiB** of stdin
  attributed to the authenticated web principal (`web:<user>` or
  `web-paired:<user>`), logging every write to `<stateDir>/daemon-audit.jsonl`
  (`0600`, redacted preview) and into the daemon's SHA-256 compliance ledger.
- **`POST /api/daemon/hosts/{id}/stop`** audits and terminates a selected host.

### 13. Installable Mobile PWA & QR Pairing (`uta serve --web --pair`)

`uta serve --web` is an installable Progressive Web App so operators can triage
HITL approvals, monitor `#/board`, inspect diffs, and attach to daemon hosts
from a phone or tablet over LAN or Tailscale:

- **Static PWA assets:** `/manifest.webmanifest` (`application/manifest+json`,
  standalone display, shortcuts to `#/board`, `#/approvals`, and `#/worktrees`)
  and `/sw.js` (`application/javascript`, `Service-Worker-Allowed: /`,
  `Cache-Control: no-cache`), which caches the embedded static shell for
  offline startup, strictly bypasses `/api/*`, `/preview/*`, `/mcp`, and
  `/.well-known/*`, and includes a Web Push notification scaffold.
- **Zero-dependency terminal QR pairing (`uta serve --web --pair`):**
  - Passing `--pair` enables `PairManager` (automatically requiring auth even
    when `UTA_WEB_TOKEN` is unset), generates a **single-use 128-bit pairing
    code** (default TTL `5m`, configurable via `--pair-ttl`), optionally
    registers an explicit LAN/Tailscale base URL host via `--pair-url`, and
    renders a scannable **pure-Go ISO/IEC 18004 V1–6 Byte-mode Reed-Solomon
    QR code** (`RenderTerminalQR`) directly in the terminal alongside the URL
    and expiry.
  - Scanning the QR code opens `/?pair=<code>` on mobile; `app.js`
    automatically exchanges the single-use code via
    **`POST /api/pair/exchange`** (per-IP rate-limited to 10 attempts/min,
    constant-time scan, single-use consumption, max 32 active paired tokens
    with 24h TTL), setting an `HttpOnly`, `SameSite=Strict` `uta_web_token`
    cookie and returning the bearer token with `Cache-Control: no-store`.
  - **`GET /api/pair/status`** reports active redacted token IDs, expiry times,
    and pending invite counts without exposing secret token values.

### 14. Local Privacy Shield, HF Model Setup & Dry-Run Anonymizer Tester (`#/providers`, `[+ New Run]`)

The cockpit exposes first-class controls for `uta`'s **Local Privacy Shield**
(see [`docs/privacy-shield.md`](privacy-shield.md)) wired through
`Deps.Privacy` (`web.PrivacyController`):

- **`New Run` modal (`privacy_shield` selector):** The **`[+ New Run]`** modal
  (`N`) includes a **Local Privacy Shield** selector (`off`, `deterministic`, or
  `hybrid`) automatically initialized from `GET /api/privacy/status`. Submitting
  a run sends `"privacy_shield"` to `POST /api/runs` (validated strictly against
  `"" | "off" | "deterministic" | "hybrid"`, returning `400` on invalid values),
  forwards it onto `engine.RunRequest.PrivacyShield`, records it on
  `web.ActiveRun`, and renders a `shield: <mode>` badge on the launch banner.
- **`#/providers` Local Privacy Shield & Hugging Face Models card:**
  - **Status header (`GET /api/privacy/status`):** Displays active `mode`,
    `ollama_available`, `llama_server_path`, `fail_closed`, `vault_mode`,
    `model_preset`, `runtime`, `custom_terms_count`, `installed_models`, and
    `config_sources` (never exposing raw vaulted values or secrets; degrades
    gracefully to `200` with `available: false` when `Deps.Privacy == nil`).
  - **Curated Hugging Face Models (`GET /api/privacy/models`,
    `POST /api/privacy/setup`):** Renders the 4 curated Apache-2.0 / MIT
    commit-pinned presets (`osmosis-0.6b` default, `qwen3-0.6b`,
    `nuextract-tiny`, `qwen3-1.7b`) with repo ID, pinned commit, filename,
    exact size, license, install status, and copyable verified SHA-256 digest,
    plus a runtime selector (`auto` / `ollama` / `llama-server`). Clicking
    **Download & Verify SHA-256** opens an explicit confirmation modal detailing
    exact bytes, commit SHA, and SPDX license before calling
    `POST /api/privacy/setup` (same-origin CSRF protected, `Cache-Control:
    no-store`, triggers SSE `hub.Notify()`, returns `501` when unwired).
  - **Dry-Run Anonymizer Tester (`POST /api/privacy/test`):** Runs a 100%
    local anonymize → restore round-trip with zero cloud calls across `off`,
    `deterministic`, or `hybrid` mode (plus an **Insert Sample** helper and live
    byte counter), rendering **Outbound Masked Payload** and **Locally Restored
    Output** side-by-side with `round_trip_ok` status, per-category count pills,
    and any drift/degradation warnings. Enforces same-origin CSRF, a 64 KiB
    input cap (`MaxPrivacyTestTextBytes`, `413` if exceeded), mode validation
    (`400`), `Cache-Control: no-store`, secret-only redaction (so round-tripped
    sample PII remains visible to the local operator), and `501` when unwired.

---

## HTTP Endpoint Reference

| Method & Path | Purpose |
|---|---|
| `GET /` | Embedded 11-view SPA control plane |
| `GET /manifest.webmanifest` | PWA Web App Manifest (`application/manifest+json`) |
| `GET /sw.js` | Offline shell PWA Service Worker (`Service-Worker-Allowed: /`, bypasses `/api/*`, `/preview/*`, `/mcp`, `/.well-known/*`) |
| `POST /api/pair/exchange` | Exchange a single-use `--pair` QR code for a 24h paired bearer token + `HttpOnly` cookie (per-IP rate-limited, `Cache-Control: no-store`) |
| `GET /api/pair/status` | Redacted count and metadata of active paired tokens and pending pairing invites |
| `GET /api/board` | 4-column Kanban board (`queued`, `in_progress`, `in_review`, `done`) across automation queue, sessions, worktrees, races, and ideas |
| `GET /api/automations/queue` | List persistent `<stateDir>/automations/queue.json` items (optional `?status=` filter, redacted) |
| `POST /api/automations/queue/{id}/action` | Apply queue action (`dismiss`, `requeue`, `mark_merged`) atomically to `queue.json` |
| `GET /api/dash` | Multi-mode dashboard snapshot (`?mode=<name>` optional), threads, retrospectives, KPIs |
| `GET /api/search?q=<query>&limit=20` | Unified redacted search across `sessions`, `memory`, `events`, `ideas`, and `worktrees` (`limit` `1..50`, default `20`) |
| `GET /api/events/stream` | Real-time SSE stream (`Last-Event-ID` supported, secret-redacted) |
| `GET /api/ag-ui/stream` | AG-UI compatible SSE stream (`?session=<id>`, `?after_id=<n>`, `Last-Event-ID`) |
| `GET /api/sessions` | Recent sessions with status, ledger badges, and per-session surface |
| `GET /api/sessions/waterfall?session=<id>` | Subtask spans, token/USD attribution, and event payloads |
| `GET /api/sessions/graph?session=<id>` | Topological DAG nodes and dependency edges |
| `GET /api/sessions/{id}/checkpoints` | File checkpoints recorded for a session |
| `GET /api/replay?session=<id>` | Chronological replay stream |
| `POST /api/sessions/steer` | Live Director Steer (`{session_id, note, pause_after_wave}`) |
| `POST /api/sessions/fork` | Counterfactual DAG fork (`{session_id, through_spec_id\|subtask_id, goal, worker, mode, state_patches, pause_before, dry_run, execute}`) with hash-chained `state_patched` provenance |
| `GET /api/runs/active` | Currently running browser-launched sessions (including `awaiting_plan_approval` and `awaiting_breakpoint` states) |
| `POST /api/runs` | Launch an asynchronous governed run or direct turn (supports `privacy_shield: "off"\|"deterministic"\|"hybrid"`, `review_plan: bool`, and `pause_before: []string`) |
| `GET /api/runs/{id}/plan` | Fetch pending DAG plan awaiting approval in Web Plan Studio (`awaiting_plan_approval`) |
| `POST /api/runs/{id}/plan` | Approve (with edited subtasks & ASI01-fenced inline comments) or cancel a pending Plan Studio plan |
| `GET /api/runs/{id}/breakpoint` | Inspect active node breakpoint snapshot (`awaiting_breakpoint`) and configured `pause_before` spec IDs |
| `POST /api/runs/{id}/breakpoint` | Control node breakpoints: `continue` (with optional `state_patches`), `abort`, `add`, or `remove` |
| `POST /api/runs/{id}/cancel` | Cancel an active browser-launched run |
| `POST /api/missions/check` | Static-check inline `.steer` source (`steer.Parse` + `Check`) |
| `GET /api/hitl/pending` | Concurrent pending HITL tool approvals and `.steer` `gate human` / `gate choose` prompts (`<actionID>.pending.json`) |
| `POST /api/hitl/action` | Approve, choose an option, or deny a pending HITL action (auto-resumes matching `suspended_runs` row asynchronously with `"resumed": true`) |
| `POST /api/hitl/callback` | Verify and apply an HMAC-signed HITL webhook callback token (`UTA_HITL_WEBHOOK_SECRET`, `UTA_HITL_CALLBACK_TTL` up to `7d`, persistent `hitl_nonces`, auto-resumes matching `suspended_runs` row) |
| `GET /api/cost?window=24h\|7d\|30d` | Spend & token rollups by mode/provider, top sessions, and provider budget status |
| `GET /api/ledger/verify` | SHA-256 ledger & Ed25519 signature verification (`?session=<id>` or all) |
| `GET /api/memory/facts` | Bi-temporal institutional facts (active, historical, `as_of`, search) |
| `POST /api/memory/facts/{id}/supersede` | Atomically supersede an institutional fact |
| `DELETE /api/memory/facts/{id}` | Soft-retire (`forget`) an institutional fact |
| `GET /api/whiteboard` | Latest entries across inter-agent whiteboard keys |
| `PUT /api/whiteboard/{key}` | Update a whiteboard key's JSON value |
| `GET /api/ideas` | Project improvement backlog |
| `GET /api/providers` | Detected CLI, `kind: openai`, and `kind: acp` providers (cached) |
| `GET /api/privacy/status` | Local Privacy Shield active mode, vault mode, fail-closed status, Ollama / `llama-server` availability, installed models, custom term count, and config sources (zero raw values) |
| `GET /api/privacy/models` | Curated SHA-256-pinned Hugging Face GGUF presets (`{available, models, count}`) with install and verification status |
| `POST /api/privacy/test` | 100% local dry-run anonymize → restore round-trip (`{text, mode}`, max 64 KiB, same-origin CSRF, `Cache-Control: no-store`, zero cloud calls) |
| `POST /api/privacy/setup` | Explicit user-triggered SHA-256-verified Hugging Face GGUF download & Ollama/`llama-server` registration (`{model, runtime}`, same-origin CSRF, `Cache-Control: no-store`) |
| `GET /api/nebius` | Nebius Token Factory × NVIDIA Nemotron 5-tier routing & catalog |
| `GET /api/skills` | Discovered workspace rules (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`), `SKILL.md` skills & hooks |
| `GET /api/worktrees` | Active/kept git worktrees and status |
| `GET /api/worktrees/{id}/diff` | Redacted worktree diff |
| `GET /api/worktrees/{id}/devserver` | Inspect per-worktree managed dev-server status, loopback port, `preview_url`, and redacted logs (`?lines=100`, max `500`) |
| `POST /api/worktrees/{id}/devserver` | Start or stop a worktree's `.uta/workspace.yaml` dev server (`{"action": "start" \| "stop"}`) |
| `GET/POST /preview/{id}/...` | Strictly loopback-only (`127.0.0.1:<port>`) SSRF-locked reverse proxy to a running worktree dev server |
| `POST /api/worktrees/{id}/review` | Dispatch inline diff line comments or Visual DOM Review notes (`{comments, worker?, mode?, goal?}`) to re-prompt a governed worker in that worktree |
| `POST /api/worktrees/{id}/integrate` | Integrate a worktree back into workspace (auto-stops dev server & runs trusted `.uta/workspace.yaml` teardown) |
| `POST /api/worktrees/{id}/discard` | Discard a worktree (auto-stops dev server & runs trusted `.uta/workspace.yaml` teardown) |
| `GET /api/daemon/hosts` | List detached `uta daemon` session hosts (returns empty list cleanly if daemon is not running) |
| `GET /api/daemon/hosts/{id}/stream` | ANSI-stripped, secret-redacted SSE stream of scrollback + live output for a detached daemon host |
| `POST /api/daemon/hosts/{id}/input` | Send principal-attributed, audited stdin (max 64 KiB) to a detached daemon host |
| `POST /api/daemon/hosts/{id}/stop` | Audit and stop a detached daemon host |
| `GET /api/races` | List persisted Best-of-N tournament records from `<stateDir>/races/*.json` |
| `GET /api/races/{id}` | Inspect one recorded race tournament and every candidate's diff, verification, tamper status, and judge score |
| `POST /api/races/{id}/pick` | Atomically integrate a clean winning race candidate (`{candidate_id, cleanup_losers}`) and optionally clean up losing worktrees |
| `GET /api/prs` / `GET /api/prs/{num}` / `POST /api/prs/{num}/reply` | GitHub PR inspection and review thread replies via `gh` |
| `GET /api/mcp/schema` | Live MCP tools, resources, templates, and prompts schema |
| `POST /api/mcp/invoke` | Interactive MCP tool invocation (`confirm: true` required for mutating tools) |
| `GET /api/mcp/resource?uri=<uri>` | Interactive MCP resource reader (redacted) |
| `GET /api/acp/config` | Copyable ACP snippets (`zed`, `jetbrains`, `neovim`) |
| `GET /.well-known/agent-card.json` / `GET /api/a2a/card` | A2A Agent Card discovery document (includes `securitySchemes` when `UTA_WEB_TOKEN` is set) |
| `POST /api/a2a/rpc` | A2A JSON-RPC 2.0 (`message/send`, `message/stream` SSE, `tasks/get`, `tasks/resubscribe` SSE, `tasks/cancel`; resumable `input-required` + SQLite `a2a_tasks` persistence) |
| `POST /mcp`, `GET /mcp`, `DELETE /mcp` | Co-hosted MCP `2025-11-25` Streamable HTTP endpoint (`ToolAnnotations` + SEP-1686 async `tasks/*`) |
| `GET /.well-known/oauth-protected-resource` | RFC 9728 OAuth Protected Resource Metadata (when `UTA_WEB_TOKEN` is set) |

---

## Security Posture

1. **Strict loopback bind, DNS-rebinding guard & explicit pairing hosts:**
   Listens on `127.0.0.1:<port>` and rejects any request whose `Host` header is
   not `127.0.0.1`, `localhost`, or `::1` (`IsLocalhostHost` → `403 Forbidden`)
   — unless explicitly registered via `uta serve --web --pair --pair-url <url>`
   on `PairManager` for LAN/Tailscale mobile pairing.
2. **Host + port same-origin CSRF enforcement:** Every mutating API route
   (`POST`, `PUT`, `DELETE`) enforces `IsSameOriginLocalRequest`, checking
   `Sec-Fetch-Site` (`same-origin` or `none`) **and exact host + port equality**
   between `Origin` (on loopback `127.0.0.1` / `localhost` / `::1`, or a
   registered `--pair-url` host) and `Host` (resolving default HTTP `80` /
   HTTPS `443` ports when omitted). This blocks both external cross-origin
   requests and **cross-port localhost CSRF** from other local servers. JSON
   mutation bodies are capped at 1 MiB (`http.MaxBytesReader`).
3. **Optional Bearer token (`UTA_WEB_TOKEN`) & QR Pairing (`--pair`):** When
   `UTA_WEB_TOKEN` is set or `--pair` is enabled (`PairManager.SetRequireAuth`),
   `WrapMiddlewareWithPairing` enforces constant-time verification against
   `UTA_WEB_TOKEN` or active single-use-exchanged paired tokens (via
   `Authorization: Bearer` or the `HttpOnly` `uta_web_token` cookie for browser
   `EventSource` SSE connections so tokens never appear in URL query strings)
   on **all `/api/*` routes** (except `/api/hitl/callback`, which validates its
   own HMAC-SHA256 token against `UTA_HITL_WEBHOOK_SECRET` with persistent
   SQLite replay protection in `hitl_nonces`, and `POST /api/pair/exchange`
   when pairing is enabled, which is per-IP rate-limited and single-use),
   **`/.well-known/agent-card.json`**, and co-hosted **`/mcp`** (with RFC 9728
   `/.well-known/oauth-protected-resource` metadata; falling back to
   `UTA_MCP_TOKEN` for `/mcp` if `UTA_WEB_TOKEN` is unset). The static SPA
   shell (`/`), `/manifest.webmanifest`, and `/sw.js` stay accessible so the
   browser/PWA can prompt for a token or complete `?pair=<code>` auto-exchange
   on boot.
4. **Strict CSP, loopback-locked `/preview/*` & XSS-safe DOM:** Serves
   `Content-Security-Policy: default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-src 'self'; frame-ancestors 'none'`,
   `X-Content-Type-Options: nosniff`, and `Referrer-Policy: no-referrer` on the
   control plane. The `/preview/{id}/...` reverse proxy locks dials strictly to
   `127.0.0.1:<port>` (blocking SSRF and bypassing ambient HTTP proxies), strips
   inbound control-plane credentials and upstream `Set-Cookie` /
   `X-Frame-Options`, and sets `Content-Security-Policy: frame-ancestors 'self'`.
   Dynamic UI elements are built via `document.createElement` / `textContent`
   with zero `innerHTML`, zero inline `<script>` tags, and zero `onclick=`
   attributes.
5. **Egress secret & opt-in PII redaction + OWASP ASI01 fencing:** All serialized
   trajectory events, spans, checkpoints, diffs, race records, search results
   (`/api/search`), PR threads, memory facts, whiteboard entries, MCP outputs,
   A2A responses, error payloads (`writeJSONError`), and AG-UI SSE envelopes
   pass through `internal/redact` (and additionally scrub validated PII when
   `UTA_REDACT_PII=1` is set). Untrusted inline review comments submitted to
   `POST /api/worktrees/{id}/review` and `POST /api/runs/{id}/plan` are both
   redacted and wrapped via `policy.FenceUntrusted`.

---

## Keyboard Shortcuts

| Shortcut | Action |
|---|---|
| `Cmd+K` / `Ctrl+K` | Open focus-trapped Command Palette (instant view/action filter + debounced `GET /api/search` across sessions, memory, events, ideas, and worktrees) |
| `N` | Open **New Run / `.steer` Check** modal |
| `T` | Open **Web Terminal VT Pane** for detached `uta daemon` hosts |
| `/` | Focus search/filter input in the active view |
| `G` then `O/S/A/C/M/L/D/P/I/W/B` | Jump to Overview, Sessions, Approvals, Cost, Memory, Ledger, Modes, Providers, Protocols, Worktrees, or Mission Board (`#/board`) |
| `J` / `K` | Move selection down / up |
| `A` / `D` | Approve / focus Deny reason (in Approvals view) |
| `F` | Toggle live follow in Transcript |
| `Space` / `←` / `→` | Play/pause and step Replay scrubber |
| `Esc` / `?` | Close active modal or drawer / toggle shortcut cheat sheet |
