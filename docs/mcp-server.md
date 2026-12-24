# Protocol Server Guide: MCP (stdio & HTTP), ACP IDE Director & A2A

`uta serve` exposes the orchestrator over the modern three-protocol agent
interoperability stack from a single pure-Go binary:

1. **MCP (Model Context Protocol)** — **stdio** (`uta serve --mcp`) and
   **Streamable HTTP** (`uta serve --mcp-http` or `uta serve --web` at
   `http://127.0.0.1:8080/mcp`) so external agents (Claude Code, Cursor,
   Windsurf, custom MCP clients) can invoke `uta`'s DAG supervisor, `.steer`
   compiler/runtime, Reflector auditor, backlog, and whiteboard.
2. **ACP (Agent Client Protocol)** — **JSON-RPC 2.0 over stdio**
   (`uta serve --acp`) so ACP-native editors (**Zed, JetBrains, Neovim,
   VS Code**) can drive `uta` directly as an **AI Director**, receiving live
   DAG plan checklists (`session/update`), subtask/tool call telemetry, and
   streamed answers.
3. **A2A (Agent-to-Agent Discovery)** — `GET /.well-known/agent-card.json` (and
   `GET /api/a2a/card`) served by `uta serve --web` / `--mcp-http`, publishing
   `uta`'s protocol capabilities, active MissionProfile modes, and endpoints.

---

## 1. ACP IDE Server (`uta serve --acp`)

Speak the **Agent Client Protocol** (`protocolVersion: 1`) over stdin/stdout so
your editor treats `uta`'s multi-agent supervisor as a native coding agent:

```sh
# Print a ready-to-paste Zed agent_servers configuration block:
uta serve --print-mcp-config zed
```

Paste into Zed's `settings.json`:

```json
{
  "agent_servers": {
    "uta": {
      "command": "uta",
      "args": ["serve", "--acp"]
    }
  }
}
```

### What ACP streams into your IDE

- **`initialize` / `session/new` / `session/set_mode`** — negotiates
  capabilities, sets the workspace `cwd`, and lets the editor select a
  MissionProfile mode (`default`, `dev`, `ops`, `audit`, `research`).
- **`session/prompt`** — runs the first turn through `uta`'s Supervisor (with
  `Sentinel`, `ToolGate`, `Usage` spend caps, `Memory`, and `Whiteboard`) and
  automatically threads follow-up prompts in the same ACP session through
  `Supervisor.Resume` (preserving context across multi-turn IDE chats).
- **`session/update` notifications** — translates `trajectory.Bus` events live
  into ACP `plan` entries (pending → in_progress → completed/failed per
  subtask), `tool_call` / `tool_call_update` cards, and `agent_message_chunk`
  text deltas.
- **`session/cancel`** — cancels an in-flight multi-agent turn cleanly without
  dropping the IDE session.

---

## 2. MCP Server — Stdio (`--mcp`) & Streamable HTTP (`--mcp-http`)

### Launch modes

```sh
# Stdio transport (spawned on demand by Claude Code, Cursor, etc.)
uta serve --mcp

# Standalone Streamable HTTP MCP transport on http://127.0.0.1:8080/mcp
uta serve --mcp-http --port 8080

# Co-hosted with SSE Web Mission Control + A2A Agent Card
uta serve --web --port 8080

# Emit ready-to-paste client configs (claude-code | cursor | zed | generic)
uta serve --print-mcp-config claude-code > .mcp.json
uta serve --print-mcp-config cursor      > ~/.cursor/mcp.json
```

Protocol version advertised: `2024-11-05` (with Streamable HTTP `POST /mcp`
JSON-RPC 2.0 request/batch/notification handling and localhost DNS-rebinding /
cross-origin protection).

### MCP Tool Catalog (14 tools)

| Tool | Mutates? | Use it to |
|---|---|---|
| `uta_providers_list`    | no  | inspect detected agent CLIs and HTTP model endpoints with capabilities |
| `uta_ideas_list`        | no  | scan the project's improvement backlog (severity-sorted) |
| `uta_ideas_add`         | yes | push a new idea to the backlog |
| `uta_ideas_show`        | no  | fetch one idea by id |
| `uta_sessions_list`     | no  | list recent orchestration runs (secret-scrubbed) |
| `uta_trajectory_get`    | no  | replay the full redacted event timeline for one session |
| `uta_audit`             | yes | run one Reflector audit pass over a directory (audit-only, no auto-fix) |
| `uta_run`               | yes | execute an orchestrated goal through the Supervisor (governed by `ToolGate`, `Sentinel`, `Usage`, and async `HITL`) |
| `uta_mission_check`     | no  | parse + static-check inline `.steer` source (including `policy P` & capability raises; zero spend) |
| `uta_mission_run`       | yes | execute an inline `.steer` program bounded by its mandatory linear budget (supports `resume_session`) |
| `uta_improve_pick`      | no  | inspect the next actionable idea the improve loop would pick |
| `uta_whiteboard_set`    | yes | post a structured JSON note to the inter-agent whiteboard |
| `uta_whiteboard_get`    | no  | read the latest note for one key on the whiteboard |
| `uta_whiteboard_list`   | no  | list the latest note per distinct key on the whiteboard |

### Wire into Claude Code (`.mcp.json`) or Cursor (`~/.cursor/mcp.json`)

```json
{
  "mcpServers": {
    "uta": {
      "command": "uta",
      "args": ["serve", "--mcp"]
    }
  }
}
```

Ready-to-copy configs also live under [`examples/mcp/`](../examples/mcp/).

---

## 3. A2A Agent Card Discovery (`/.well-known/agent-card.json`)

Whenever `uta serve --web` or `uta serve --mcp-http` is running, `uta` serves
an A2A Agent Card at `http://127.0.0.1:<port>/.well-known/agent-card.json` (and
`/api/a2a/card`) advertising:

- Agent identity, version, and streaming/state-history capabilities.
- All available skills, dynamically populated from `dag-orchestration` plus
  every loaded MissionProfile (`default`, `dev`, `ops`, `audit`, `research`,
  and custom project profiles).
- Endpoint URLs for `mcp_streamable_http` (`/mcp`), `sse_events`
  (`/api/events/stream`), and `run` (`/api/run`).

---

## Governance & Safety Posture

- **Project & Git scoping**: Launched inside a `.uta/project.yaml` project (or
  git workspace), session history, ideas, and whiteboard notes scope cleanly to
  that workspace; every session created through MCP, ACP, or Web records its
  cryptographic principal and surface (`mcp`, `acp`, `web`) at the root of its
  SHA-256 ledger chain.
- **Full pre-execution governance**: `uta_run`, `uta_mission_run`, and ACP
  `session/prompt` runs wire `ToolGate` (`.uta/permissions.yaml`), `Sentinel`
  anomaly/wall-clock watchdogs, user-level `Usage` spend caps (`uta limits`),
  OS sandboxing (`Seatbelt` / `bubblewrap`), and non-blocking async `HITL`
  gates (`uta hitl approve <session>` or Web Mission Control's HITL inbox).
- **Redacted outputs & localhost boundary**: `uta_sessions_list` and
  `uta_trajectory_get` scrub secret-shaped tokens before returning payloads to
  calling agents, and HTTP endpoints (`/mcp`, `/api/run`, `/api/hitl/action`)
  enforce localhost `Host` / `Origin` checks against cross-site or DNS-rebinding
  requests.

## See also

- [`internal/acp/`](../internal/acp/) — Agent Client Protocol stdio server.
- [`internal/mcp/`](../internal/mcp/) — MCP stdio + Streamable HTTP implementation.
- [`internal/cli/serve.go`](../internal/cli/serve.go) & [`internal/cli/serve_web.go`](../internal/cli/serve_web.go) — server flags, tool registration, and HTTP routes.
- [`docs/web-dashboard.md`](web-dashboard.md) — SSE Web Mission Control reference.
