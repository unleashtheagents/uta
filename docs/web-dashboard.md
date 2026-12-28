# `uta serve --web` — 10-View Embedded Local Control Plane

`uta serve --web` launches `uta`'s self-contained, zero-build, loopback-bound
HTTP Control Plane (`http://127.0.0.1:8080`) compiled directly into the single
Go binary via `//go:embed` (`internal/web/assets/`). It ships zero npm runtime
dependencies and zero external CDN requests, streams live telemetry over
Server-Sent Events (SSE) with `Last-Event-ID` reconnection and polling fallback,
and co-hosts **Streamable HTTP MCP (`2025-11-25`)** on `/mcp`, **A2A Discovery
& JSON-RPC 2.0** on `/.well-known/agent-card.json` and `/api/a2a/rpc`,
**AG-UI SSE** on `/api/ag-ui/stream`, and **HMAC-signed HITL webhook callbacks**
on `/api/hitl/callback`.

## Quick Start

```sh
# Launch on default address (http://127.0.0.1:8080) and open in browser
uta serve --web --open

# Explore an isolated, zero-key offline demo DB (~/.uta untouched)
uta serve --web --open --demo
# (equivalent: uta demo --web --open)

# Custom port with optional Bearer token protection for /api/*, /.well-known/agent-card.json, and /mcp
UTA_WEB_TOKEN="$(openssl rand -hex 24)" uta serve --web --port 9090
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
    `/api/runs/*`, and `/api/missions/check`.
  - `worktrees.go`, `search.go`, `prs.go` — git worktrees + inline diff review
    re-prompts, unified `GET /api/search`, and GitHub PR inspection/replies.
  - `governance.go` & `protocols.go` — dashboard snapshot, providers, HITL
    queue/callbacks, cost, bi-temporal memory, whiteboard, ideas, skills,
    co-hosted `/mcp`, interactive MCP tester, ACP snippets, and A2A JSON-RPC.
  - `internal/web/assets/` (`embed.go` exporting `var Assets embed.FS`) — all
    HTML, CSS, SVG, fonts (`Fraunces`, `Geist`, `IBM Plex Mono`), and ES
    modules (`js/` + `js/views/`) compiled into the single binary to run
    completely offline.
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

## The 10 Views

Hash-routed persistent shell with a collapsible `01`–`10` left navigation rail,
top **`[+ New Run]`** modal (supporting both orchestrated runs and live `.steer`
static checks), and `Cmd+K` / `Ctrl+K` focus-trapped command palette backed by
unified backend search (`GET /api/search`):

| # | Route | View | Key Capabilities |
|---|---|---|---|
| `01` | `#/overview` | **Overview** | Real `sessions_total` and Sentinel alert KPIs, active threads, 24h cost SVG sparkline, recent retrospectives, and quick jumps. |
| `02` | `#/sessions` / `#/sessions/<id>` | **Sessions & Mission Inspector** | Filterable session list with ledger and `live` badges, **Cancel Run** for active runs, **Compare Runs**, **Export Snapshot** (offline `.html` Audit Snapshot), **Live Director Steer** bar for active sessions (`POST /api/sessions/steer`), **Fork Drawer** (`POST /api/sessions/fork` with `dry_run` preview & `execute`), plus tabs: **DAG** (live-patched SVG topological graph), **Waterfall**, **Transcript** (incremental O(1) SSE append), **Replay** scrubber, **Checkpoints**, and **Compare**. |
| `03` | `#/approvals` | **Approvals (HITL)** | Live concurrent pending queue (`/api/hitl/pending` + SSE; per-action pending files so sibling approvals never clobber each other), severity badge, deadline countdown, formatted `detail` preview, `gate choose` radio options, optional deny reason, `A`/`D` keyboard triage, durable `suspended_runs` auto-resume on approval, and recent decisions. |
| `04` | `#/cost` | **Cost & Budgets** | `24h` / `7d` / `30d` window selector, stacked SVG bars by mode and provider, top spending sessions table, provider budget cap meters, and **30d burn projection alerts**. |
| `05` | `#/memory` | **Memory & Whiteboard** | Bi-temporal institutional facts with Active / Historical / `As-Of` filters and search, inline Supersede modal + Forget action; Whiteboard key table with live JSON editor. |
| `06` | `#/ledger` | **Ledger & Sentinel** | Hash-chain verification table sorting `broken`/`warning` sessions first, expandable `problems[]` drill-down, principal / per-session surface / Ed25519 signature details, and Sentinel alerts. |
| `07` | `#/modes` | **Modes & Ideas** | Dynamic trait-dispatched MissionProfile panes rendered from `/api/dash` plus the project Ideas backlog. |
| `08` | `#/providers` | **Providers & Skills** | Detected CLI, `kind: openai`, and `kind: acp` provider cards, Nebius × Nemotron 5-tier routing map, and discovered `AGENTS.md` / `SKILL.md` / hooks catalog. |
| `09` | `#/protocols` | **Protocols (MCP / ACP / A2A)** | **Interactive MCP Tool Tester** (`POST /api/mcp/invoke` using MCP `ToolAnnotations` for `confirm: true` guards), **Interactive MCP Resource Reader** (`GET /api/mcp/resource`), MCP schema & SEP-1686 async `tasks/*` browser, copyable Zed / JetBrains / Neovim ACP config snippets, A2A Agent Card viewer (including `securitySchemes` when `UTA_WEB_TOKEN` is set), and **Interactive A2A JSON-RPC Tester** (`POST /api/a2a/rpc` with `message/send`, `message/stream` SSE, `tasks/get`, `tasks/resubscribe`, `tasks/cancel`). |
| `10` | `#/worktrees` | **Worktrees & PRs** | Isolated worktree cards (branch, head, clean/dirty, file/± stats), client-side **Unified / Split** diff viewer with **inline diff line comments → Re-prompt Worker** (`POST /api/worktrees/{id}/review`), **Integrate** & **Discard** confirm drawers, plus GitHub PR list, thread viewer, and reply composer. |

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

### 2. Counterfactual DAG Session Fork (`POST /api/sessions/fork` & `planSessionFork`)

Every session's **Fork Drawer** uses `planSessionFork` to compute the exact
transitive closure of upstream dependencies (`needs` edges from both subtask
metadata and `plan_proposed` events) up through a chosen `through_spec_id` (or
`subtask_id`), reloading full content-addressed `result_ref` blobs from SQLite
as `PriorOutcomes` so upstream tokens are never re-spent while leaving the
parent session's SHA-256 ledger immutable:

```json
POST /api/sessions/fork
{
  "session_id": "<parent-id>",
  "through_spec_id": "s1",
  "goal": "Revised goal for downstream waves",
  "worker": "claude",
  "mode": "dev",
  "dry_run": true,
  "execute": false
}
```

- **`"dry_run": true`** returns `200 OK` with zero database writes and zero
  provider calls, previewing `parent_session_id`, `through_spec_id`,
  `preserved_subtasks`, `rerun_subtasks`, `recovered_subtasks`, `rerun_goal`,
  `worker`, and `was_dag`.
- **`"execute": true`** launches an asynchronous governed child run
  (`Surface: "web"`, full `ApplyProfile` → MCP → HITL → `ToolGate` → `Sentinel`
  preamble, registered in `/api/runs/active` for live cancellation and SSE
  streaming).
- **`"execute": false` (with `"dry_run": false`)** persists a prepared forked
  child session and returns a copyable CLI `resume_cmd`.

### 3. Offline `.html` Audit Snapshot Export (`internal/web/assets/js/snapshot.js`)

In `#/sessions/<id>`, clicking **Export Snapshot** compiles the session's
summary, topological SVG DAG, subtask waterfall, token/USD totals, and SHA-256
ledger verification status into a single self-contained, dark-styled `.html`
file suitable for attaching to tickets, compliance reviews, or incident
postmortems. Generated HTML is strictly HTML-escaped and contains **zero
`<script>` tags, zero inline event handlers, and zero inline `style`
attributes**.

### 4. 30-Day Burn Projection Alerts (`#/cost`)

In **Cost & Budgets**, provider monthly caps are evaluated against both current
utilization and a 24h→30d extrapolated run rate (`day_usd_cents * 30`):

- **Warning (`warn`)**: utilization reaches `≥ 70%`, or 30-day projected burn
  exceeds the monthly cap with more than 7 days remaining.
- **Critical (`hot`)**: utilization reaches `≥ 90%`, or 30-day projected burn
  exceeds the monthly cap with `≤ 7` days to cap exhaustion (showing estimated
  `~Nd to cap`).

### 5. Co-Hosted `/mcp`, A2A Streaming & Persistence (`POST /api/a2a/rpc`), AG-UI SSE & Durable HITL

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

### 6. Inline Diff Line Comments → Re-Prompt Worktree Worker (`POST /api/worktrees/{id}/review`)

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

### 7. Unified `⌘K` Search (`GET /api/search?q=<query>&limit=20`)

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

---

## HTTP Endpoint Reference

| Method & Path | Purpose |
|---|---|
| `GET /` | Embedded 10-view SPA control plane |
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
| `POST /api/sessions/fork` | Counterfactual DAG fork (`{session_id, through_spec_id\|subtask_id, goal, worker, mode, dry_run, execute}`) |
| `GET /api/runs/active` | Currently running browser-launched sessions |
| `POST /api/runs` | Launch an asynchronous governed run or direct turn |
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
| `GET /api/nebius` | Nebius Token Factory × NVIDIA Nemotron 5-tier routing & catalog |
| `GET /api/skills` | Discovered workspace rules (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`), `SKILL.md` skills & hooks |
| `GET /api/worktrees` | Active/kept git worktrees and status |
| `GET /api/worktrees/{id}/diff` | Redacted worktree diff |
| `POST /api/worktrees/{id}/review` | Dispatch inline diff line comments (`{comments, worker?, mode?, goal?}`) to re-prompt a governed worker in that worktree |
| `POST /api/worktrees/{id}/integrate` | Integrate a worktree back into workspace |
| `POST /api/worktrees/{id}/discard` | Discard a worktree |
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

1. **Strict loopback bind & DNS-rebinding guard:** Listens on `127.0.0.1:<port>`
   and rejects any request whose `Host` header is not `127.0.0.1`, `localhost`,
   or `::1` (`IsLocalhostHost` → `403 Forbidden`).
2. **Host + port same-origin CSRF enforcement:** Every mutating API route
   (`POST`, `PUT`, `DELETE`) enforces `IsSameOriginLocalRequest`, checking
   `Sec-Fetch-Site` (`same-origin` or `none`) **and exact host + port equality**
   between `Origin` (on loopback `127.0.0.1` / `localhost` / `::1`) and `Host`
   (resolving default HTTP `80` / HTTPS `443` ports when omitted). This blocks
   both external cross-origin requests and **cross-port localhost CSRF** from
   other local servers. JSON mutation bodies are capped at 1 MiB
   (`http.MaxBytesReader`).
3. **Optional Bearer token (`UTA_WEB_TOKEN`):** When set, `WrapMiddleware`
   enforces constant-time Bearer verification (via `Authorization: Bearer` or
   the `uta_web_token` cookie for browser `EventSource` SSE connections so
   tokens never appear in URL query strings) on **all `/api/*` routes** (except
   `/api/hitl/callback`, which validates its own HMAC-SHA256 token against
   `UTA_HITL_WEBHOOK_SECRET` with persistent SQLite replay protection in
   `hitl_nonces`), **`/.well-known/agent-card.json`**, and co-hosted **`/mcp`**
   (with RFC 9728 `/.well-known/oauth-protected-resource` metadata; falling back
   to `UTA_MCP_TOKEN` for `/mcp` if `UTA_WEB_TOKEN` is unset). The static SPA
   shell (`/`) stays accessible so the browser UI can prompt for a token on
   `401` and reconnect SSE immediately.
4. **Strict CSP & XSS-safe DOM:** Serves
   `Content-Security-Policy: default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'`,
   `X-Content-Type-Options: nosniff`, and `Referrer-Policy: no-referrer`. Dynamic
   UI elements are built via `document.createElement` / `textContent` with zero
   inline `<script>` tags or `onclick=` attributes.
5. **Egress secret & opt-in PII redaction + OWASP ASI01 fencing:** All serialized
   trajectory events, spans, checkpoints, diffs, search results (`/api/search`),
   PR threads, memory facts, whiteboard entries, MCP outputs, A2A responses,
   error payloads (`writeJSONError`), and AG-UI SSE envelopes pass through
   `internal/redact` (and additionally scrub validated PII when `UTA_REDACT_PII=1`
   is set). Untrusted inline review comments submitted to
   `POST /api/worktrees/{id}/review` are both redacted and wrapped via
   `policy.FenceUntrusted`.

---

## Keyboard Shortcuts

| Shortcut | Action |
|---|---|
| `Cmd+K` / `Ctrl+K` | Open focus-trapped Command Palette (instant view/action filter + debounced `GET /api/search` across sessions, memory, events, ideas, and worktrees) |
| `N` | Open **New Run / `.steer` Check** modal |
| `/` | Focus search/filter input in the active view |
| `G` then `O/S/A/C/M/L/D/P/I/W` | Jump to Overview, Sessions, Approvals, Cost, Memory, Ledger, Modes, Providers, Protocols, or Worktrees |
| `J` / `K` | Move selection down / up |
| `A` / `D` | Approve / focus Deny reason (in Approvals view) |
| `F` | Toggle live follow in Transcript |
| `Space` / `←` / `→` | Play/pause and step Replay scrubber |
| `Esc` / `?` | Close active modal or drawer / toggle shortcut cheat sheet |
