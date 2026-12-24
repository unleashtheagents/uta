# uta serve --web — Real-Time SSE Web Mission Control

`uta serve --web` launches `uta`'s self-contained, zero-build browser control
plane (`http://127.0.0.1:8080`), backed by real-time Server-Sent Events (SSE),
an interactive DAG & cryptographic ledger inspector with **live mid-flight
operator steering** and **time-travel DAG node forking**, a browser mission
launcher, a live Human-in-the-Loop (HITL) approval inbox, plus co-hosted
**Streamable HTTP MCP** (`/mcp`) and **A2A Agent Card** discovery
(`/.well-known/agent-card.json`).

## Quick start

```sh
# Launch Web Mission Control, seed a zero-key demo trajectory if empty, and open browser
uta serve --web --open --demo

# Launch on a custom port without opening a browser tab
uta serve --web --port 9090
```

## Capabilities

1. **Live SSE Trajectory Stream (`GET /api/events/stream`)** — pushes redacted
   `trajectory` events (`goal_received`, `plan_proposed`, `subtask_started`,
   `subtask_tool_call`, `gate_passed`, `sentinel_alert`, `run_completed`, etc.)
   in real time with 15-second keepalive heartbeats, triggering instant UI
   refreshes alongside periodic state sync.
2. **Interactive Session, Visual DAG & SHA-256 Ledger Inspector (`GET /api/sessions/detail?session=<id>`)** —
   click any session row to inspect its subtask dependency DAG, per-subtask
   worker assignments, token/USD metadata, touched files (from checkpoints),
   synthesized final answer, event timeline, and live **cryptographic SHA-256
   hash-chain verification** (`status`, `head` hash, `events` count,
   `principal`, and `surface`).
3. **Browser Mission Launcher (`POST /api/run`)** — start new orchestrated DAG
   runs or low-latency `--direct` turns right from the header bar, choosing any
   detected provider (`auto`, `nebius`, `claude`, `agy`, `codex`, `ollama`, …)
   and any MissionProfile mode (`default`, `dev`, `ops`, `audit`, `research`).
   Protected by same-origin localhost verification (`Sec-Fetch-Site` +
   `Origin` checks) and governed by `Sentinel`, `ToolGate`, `Usage` spend caps,
   and async `HITL`.
4. **Live HITL Approval & Choice Inbox (`GET /api/hitl/pending`, `POST /api/hitl/action`)** —
   surfaces pending human-approval gates and `.steer` `gate choose` prompts at
   the top of Mission Control so operators can **Approve**, pick a named
   **Option**, or **Deny with Steering Reason** in one click.
5. **Live Mid-Flight Operator Steering (`POST /api/sessions/steer`)** — inside
   the Session DAG Inspector (`#session-inspector`), the **Live Director Steer**
   bar (`input#steer-note`, **Send Guidance**, and **Pause Next Wave**) lets
   operators steer an active multi-wave DAG run without aborting in-flight
   workers. Posting `{"session_id": "<id-or-prefix>", "note": "<guidance>",
   "pause_after_wave": false}` resolves the session (`404` if unknown, `403` on
   cross-origin requests), writes to the SQLite Whiteboard steering mailbox
   (`steer:notes:<id>` / `steer:pause:<id>`), broadcasts a live SSE
   `operator_steer` event, and returns `200 OK` `{"ok": true, "session_id":
   "<resolvedID>"}`. At the next inter-wave barrier, `Supervisor.runDAG` records
   new notes in the SHA-256 trajectory and injects `## Live Operator Steering`
   into downstream wave workers and final synthesis — or halts cleanly after the
   current wave when `pause_after_wave: true` so `uta run --resume-session <id>`
   picks right back up with zero wasted tokens. Advertised under
   `endpoints.steer` in `/.well-known/agent-card.json`.
6. **Time-Travel DAG Node Forking (`POST /api/sessions/fork`)** — every
   completed subtask node in the visual DAG inspector exposes a **⑂ Fork from
   here** button. Clicking it preserves all completed outcomes up through the
   selected `through_spec_id` (+ transitive `needs` ancestors, reloading full
   content-addressed `result_ref` blobs from SQLite as `PriorOutcomes` so
   upstream tokens are never re-spent while leaving the parent session's SHA-256
   ledger 100% immutable) and launches a forked child session
   (`ResumedFromSession`) with an optional revised goal, mode, or `@worker`
   specialist. Supports `"dry_run": true` (`200 OK` zero-provider preview
   returning `parent_session_id`, `through_spec_id`, `preserved_subtasks`,
   `rerun_goal`, and `worker`) and `"dry_run": false` (`202 Accepted` async
   governed run with `Sentinel`, `ToolGate`, and live SSE streaming), protected
   by localhost same-origin CSRF checks and advertised under `endpoints.fork` in
   `/.well-known/agent-card.json`.
7. **Mode, Provider, Skill & Nebius Telemetry** — data-driven cards for all
   embedded and custom MissionProfiles (`/api/modes`), cached provider health
   and capabilities (`/api/providers`), discovered `AGENTS.md` / `SKILL.md`
   customizations (`/api/skills`), and Nebius × NVIDIA Nemotron tier routing
   (`/api/nebius`).

## HTTP Endpoint Reference

| Method & Path | Purpose |
|---|---|
| `GET /` | Embedded Single-Page Web Mission Control UI |
| `GET /api/events/stream` | Real-time SSE stream (`event: trajectory`) with secret redaction |
| `GET /api/dash` | Full multi-mode dashboard snapshot (`?mode=<name>` filters a single mode pane) |
| `GET /api/sessions` | Recent orchestration sessions from SQLite (secret-scrubbed) |
| `GET /api/sessions/detail?session=<id>` | Subtask DAG, final answer, touched files, events, and SHA-256 ledger verification |
| `POST /api/run` | Launch an asynchronous `uta` run (`{goal, worker, mode, direct}`; localhost same-origin enforced) |
| `POST /api/sessions/steer` | Post a live mid-flight steering note and/or `pause_after_wave` signal to a session (`{session_id, note, pause_after_wave}` → `{ok, session_id}`; localhost same-origin enforced) |
| `POST /api/sessions/fork` | Time-travel fork from a completed DAG node (`{session_id, through_spec_id, goal, worker, mode, dry_run}`; localhost same-origin enforced) |
| `GET /api/hitl/pending` | List pending HITL tool approvals and `.steer` `gate human` / `gate choose` requests |
| `POST /api/hitl/action` | Approve, select an option, or deny a pending HITL request (`{session_id, action_id, deny, reason, option}`) |
| `GET /api/modes` | Installed & embedded MissionProfiles (`default`, `dev`, `ops`, `audit`, `research`, custom) |
| `GET /api/providers` | Detected agent CLIs and HTTP model endpoints (30s TTL cache) |
| `GET /api/nebius` | Nebius Token Factory × NVIDIA Nemotron 5-tier catalog & routing status |
| `GET /api/skills` | Discovered workspace rules (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`) and `SKILL.md` skills |
| `GET /api/replay?session=<id>` | Chronological replay event stream for a recorded session |
| `POST /mcp` | Co-hosted **Streamable HTTP MCP** endpoint (JSON-RPC 2.0; also standalone via `uta serve --mcp-http`) |
| `GET /.well-known/agent-card.json` | **A2A (Agent-to-Agent) Agent Card** discovery document (aliased at `GET /api/a2a/card`) |
