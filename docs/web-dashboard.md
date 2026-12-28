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

# Custom port with optional Bearer token protection for /api/* and /mcp
UTA_WEB_TOKEN="$(openssl rand -hex 24)" uta serve --web --port 9090
```

When launched inside a project directory (`.uta/project.yaml` or git root), the
control plane automatically scopes sessions, memory, whiteboard, ideas,
worktrees, and PRs to that workspace.

> For standalone MCP transports (`--mcp`, `--mcp-http` defaulting to port
> `8081`) or the upstream ACP IDE server (`--acp`), see
> [`docs/mcp-server.md`](mcp-server.md) and [`docs/acp.md`](acp.md).

---

## Architecture, Theme & Desktop Alerts

- **Zero-build single-binary embed:** All HTML, CSS, SVG, fonts (`Fraunces`,
  `Geist`, `IBM Plex Mono`), and ES modules live under `internal/web/assets/` and
  run completely offline.
- **Design system:** Dark obsidian canvas by default (`#08080b` canvas,
  `#0d0d12` / `#14141b` / `#1c1c26` surfaces, `#7c5cff` accent violet, `#5cffa8`
  mint, `#ffb547` amber warn, `#ff7a59` coral alert, `#38bdf8` info) with a
  **Light / Dark theme toggle** persisted in `localStorage`.
- **Live SSE streaming:** Subscribes to `GET /api/events/stream` with
  `Last-Event-ID` resumption, exponential backoff, and polling fallback
  alongside active-run tracking (`GET /api/runs/active`).
- **Opt-in desktop notifications:** Click the header bell icon (persisted under
  `localStorage` key `uta_notifications` via the browser `Notification` API) to
  opt into native desktop alerts whenever a new HITL approval request arrives or
  a broken SHA-256 ledger chain is detected.

---

## The 10 Views

Hash-routed persistent shell with a collapsible `01`–`10` left navigation rail,
top **`[+ New Run]`** modal (supporting both orchestrated runs and live `.steer`
static checks), and `Cmd+K` / `Ctrl+K` fuzzy command palette:

| # | Route | View | Key Capabilities |
|---|---|---|---|
| `01` | `#/overview` | **Overview** | Real `sessions_total` and Sentinel alert KPIs, active threads, 24h cost SVG sparkline, recent retrospectives, and quick jumps. |
| `02` | `#/sessions` / `#/sessions/<id>` | **Sessions & Mission Inspector** | Filterable session list with ledger and `live` badges, **Cancel Run** for active runs, **Compare Runs**, **Export Snapshot** (offline `.html` Audit Snapshot), **Live Director Steer** bar (`POST /api/sessions/steer`), **Fork Drawer** (`POST /api/sessions/fork` with `dry_run` preview & `execute`), plus tabs: **DAG** (SVG topological graph), **Waterfall**, **Transcript**, **Replay** scrubber, **Checkpoints**, and **Compare**. |
| `03` | `#/approvals` | **Approvals (HITL)** | Live pending queue (`/api/hitl/pending` + SSE), severity badge, deadline countdown, formatted `detail` preview, `gate choose` radio options, optional deny reason, `A`/`D` keyboard triage, and recent decisions. |
| `04` | `#/cost` | **Cost & Budgets** | `24h` / `7d` / `30d` window selector, stacked SVG bars by mode and provider, top spending sessions table, provider budget cap meters, and **30d burn projection alerts**. |
| `05` | `#/memory` | **Memory & Whiteboard** | Bi-temporal institutional facts with Active / Historical / `As-Of` filters and search, inline Supersede modal + Forget action; Whiteboard key table with live JSON editor. |
| `06` | `#/ledger` | **Ledger & Sentinel** | Hash-chain verification table sorting `broken`/`warning` sessions first, expandable `problems[]` drill-down, principal / per-session surface / Ed25519 signature details, and Sentinel alerts. |
| `07` | `#/modes` | **Modes & Ideas** | Dynamic trait-dispatched MissionProfile panes rendered from `/api/dash` plus the project Ideas backlog. |
| `08` | `#/providers` | **Providers & Skills** | Detected CLI, `kind: openai`, and `kind: acp` provider cards, Nebius × Nemotron 5-tier routing map, and discovered `AGENTS.md` / `SKILL.md` / hooks catalog. |
| `09` | `#/protocols` | **Protocols (MCP / ACP / A2A)** | **Interactive MCP Tool Tester** (`POST /api/mcp/invoke` with `confirm: true` guard), **Interactive MCP Resource Reader** (`GET /api/mcp/resource`), MCP schema browser, copyable Zed / JetBrains / Neovim ACP config snippets, A2A Agent Card viewer, and **Interactive A2A JSON-RPC Tester** (`POST /api/a2a/rpc`). |
| `10` | `#/worktrees` | **Worktrees & PRs** | Isolated worktree cards (branch, head, clean/dirty, file/± stats), client-side **Unified / Split** diff viewer, **Integrate** & **Discard** confirm drawers, plus GitHub PR list, thread viewer, and reply composer. |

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

### 5. Co-Hosted `/mcp`, A2A JSON-RPC (`POST /api/a2a/rpc`), AG-UI SSE & HITL Callback

- **Co-hosted Streamable HTTP MCP (`/mcp`)**: `uta serve --web` mounts the full
  MCP `2025-11-25` Streamable HTTP handler on `/mcp` (plus RFC 9728
  `GET /.well-known/oauth-protected-resource` when `UTA_WEB_TOKEN` is set).
  Sessions started through `/mcp` seal `surface = "mcp"`, while Web UI launches
  seal `surface = "web"` concurrently with zero interference (R5 per-session
  surface sealing).
- **A2A Agent Card & JSON-RPC 2.0 (`POST /api/a2a/rpc`)**:
  `GET /.well-known/agent-card.json` (and `GET /api/a2a/card`) publishes `uta`'s
  skills and MCP/ACP/AG-UI extension endpoints. `POST /api/a2a/rpc` implements
  `message/send`, `tasks/get`, and `tasks/cancel`, requiring `"confirm": true`
  before executing mutating tools (`uta_run`, `uta_mission_run`, `uta_audit`,
  `uta_ideas_add`, `uta_whiteboard_set`). The **Interactive A2A JSON-RPC
  Tester** in `#/protocols` lets operators construct, send, poll, and cancel
  A2A tasks right in the browser.
- **AG-UI Compatible SSE (`GET /api/ag-ui/stream`)**: streams redacted
  trajectory events translated into AG-UI envelopes (`RUN_STARTED`,
  `TOOL_CALL_START`, `TOOL_CALL_END`, `TEXT_MESSAGE_CONTENT`, `RUN_FINISHED`,
  `RUN_ERROR`, `STATE_DELTA`), honoring `?session=<id>`, `?after_id=<n>`, and
  `Last-Event-ID`.
- **HMAC-Signed HITL Callback (`POST /api/hitl/callback`)**: accepts
  `{"token": "<signed-token>"}` links emitted by `uta hitl notify --callback-base`,
  verifying the HMAC-SHA256 signature against `UTA_HITL_WEBHOOK_SECRET` (min 16
  bytes), enforcing one-time nonce replay protection (`hitl.NonceCache`), and
  resolving the pending approval or denial (`401` on invalid/expired token,
  `404` if no longer pending, `409` on replayed nonce, `503` when
  `UTA_HITL_WEBHOOK_SECRET` is unset).

---

## HTTP Endpoint Reference

| Method & Path | Purpose |
|---|---|
| `GET /` | Embedded 10-view SPA control plane |
| `GET /api/dash` | Multi-mode dashboard snapshot (`?mode=<name>` optional), threads, retrospectives, KPIs |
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
| `GET /api/hitl/pending` | Pending HITL tool approvals and `.steer` `gate human` / `gate choose` prompts |
| `POST /api/hitl/action` | Approve, choose an option, or deny a pending HITL action |
| `POST /api/hitl/callback` | Verify and apply an HMAC-signed HITL webhook callback token (`UTA_HITL_WEBHOOK_SECRET`) |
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
| `POST /api/worktrees/{id}/integrate` | Integrate a worktree back into workspace |
| `POST /api/worktrees/{id}/discard` | Discard a worktree |
| `GET /api/prs` / `GET /api/prs/{num}` / `POST /api/prs/{num}/reply` | GitHub PR inspection and review thread replies via `gh` |
| `GET /api/mcp/schema` | Live MCP tools, resources, templates, and prompts schema |
| `POST /api/mcp/invoke` | Interactive MCP tool invocation (`confirm: true` required for mutating tools) |
| `GET /api/mcp/resource?uri=<uri>` | Interactive MCP resource reader (redacted) |
| `GET /api/acp/config` | Copyable ACP snippets (`zed`, `jetbrains`, `neovim`) |
| `GET /.well-known/agent-card.json` / `GET /api/a2a/card` | A2A Agent Card discovery document |
| `POST /api/a2a/rpc` | A2A JSON-RPC 2.0 (`message/send`, `tasks/get`, `tasks/cancel`) |
| `POST /mcp`, `GET /mcp`, `DELETE /mcp` | Co-hosted MCP `2025-11-25` Streamable HTTP endpoint |
| `GET /.well-known/oauth-protected-resource` | RFC 9728 OAuth Protected Resource Metadata (when `UTA_WEB_TOKEN` is set) |

---

## Security Posture

1. **Strict loopback bind & DNS-rebinding guard:** Listens on `127.0.0.1:<port>`
   and rejects any request whose `Host` header is not `127.0.0.1`, `localhost`,
   or `::1` (`isLocalhostHost` → `403 Forbidden`).
2. **Same-origin CSRF enforcement:** Every mutating API route (`POST`, `PUT`,
   `DELETE`) enforces `isSameOriginLocalRequest` (`Sec-Fetch-Site` + loopback
   `Origin`) and caps JSON request bodies at 1 MiB (`http.MaxBytesReader`).
3. **Optional Bearer token (`UTA_WEB_TOKEN`):** When set, all `/api/*` routes
   (except `/api/hitl/callback`, which verifies its own HMAC-SHA256 token) and
   co-hosted `/mcp` enforce constant-time Bearer verification (with cookie
   support for browser `EventSource` SSE connections so tokens never appear in
   URL query strings).
4. **Strict CSP & XSS-safe DOM:** Serves
   `Content-Security-Policy: default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'`,
   `X-Content-Type-Options: nosniff`, and `Referrer-Policy: no-referrer`. Dynamic
   UI elements are built via `document.createElement` / `textContent` with zero
   inline `<script>` tags or `onclick=` attributes.
5. **Egress secret redaction:** All serialized trajectory events, spans,
   checkpoints, diffs, PR threads, memory facts, whiteboard entries, MCP
   outputs, A2A responses, and AG-UI SSE envelopes pass through `internal/redact`.

---

## Keyboard Shortcuts

| Shortcut | Action |
|---|---|
| `Cmd+K` / `Ctrl+K` | Open fuzzy Command Palette (views, sessions, New Run, `.steer` Check, theme toggle) |
| `N` | Open **New Run / `.steer` Check** modal |
| `/` | Focus search/filter input in the active view |
| `G` then `O/S/A/C/M/L/D/P/I/W` | Jump to Overview, Sessions, Approvals, Cost, Memory, Ledger, Modes, Providers, Protocols, or Worktrees |
| `J` / `K` | Move selection down / up |
| `A` / `D` | Approve / focus Deny reason (in Approvals view) |
| `F` | Toggle live follow in Transcript |
| `Space` / `←` / `→` | Play/pause and step Replay scrubber |
| `Esc` / `?` | Close active modal or drawer / toggle shortcut cheat sheet |
