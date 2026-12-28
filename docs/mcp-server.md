# `uta` as an MCP Server (MCP `2025-11-25`)

`uta serve --mcp` (stdio) and `uta serve --mcp-http` (Streamable HTTP) expose
`uta` to any [Model Context Protocol](https://modelcontextprotocol.io) host
(Claude Code, Cursor, Windsurf, custom MCP clients). Co-hosted Streamable HTTP
MCP is also served automatically at `/mcp` whenever `uta serve --web` is
running.

- **Protocol version**: **`2025-11-25`** — negotiates cleanly with `2025-06-18`,
  `2025-03-26`, and `2024-11-05` clients.
- **Transports**:
  - `uta serve --mcp` — newline-delimited JSON-RPC 2.0 over stdin/stdout.
  - `uta serve --mcp-http [--port 8081]` — standalone MCP `2025-11-25`
    Streamable HTTP (`POST /mcp`, `GET /mcp` SSE or server metadata, `DELETE /mcp`)
    bound strictly to `127.0.0.1`.
  - `uta serve --web [--port 8080]` — co-hosts the same `/mcp` Streamable HTTP
    handler alongside the 10-view Web Control Plane and A2A endpoints.
- **Capabilities advertised**: `tools` (with MCP `2025-11-25` **`ToolAnnotations`**
  and optional `ToolIcon`), `resources` (static + URI templates), `prompts`,
  **SEP-1686 `tasks`** (`list`, `cancel`, `requests.tools.call`), and
  bidirectional **`elicitation/create`** (both **Form mode** and MCP
  `2025-11-25` **URL mode**).
- **Per-session audit surface (R5)**: sessions created by MCP tools stamp
  `surface = "mcp"` per session in the SHA-256 ledger — even when co-hosted
  inside `uta serve --web` concurrently with browser sessions (`surface = "web"`).

---

## Tool Catalog (14 Tools) & MCP `2025-11-25` `ToolAnnotations`

Every registered built-in `uta_*` tool carries canonical MCP `2025-11-25`
`annotations` (`title`, `readOnlyHint`, `destructiveHint`, `idempotentHint`,
`openWorldHint`, applied automatically via `mcp.DefaultToolAnnotations` when
`Tool.Annotations` is nil) plus optional `icons` (`ToolIcon`: `src`,
`mimeType`, `sizes`). Both external MCP hosts and `uta`'s embedded Web Control
Plane (`/api/mcp/invoke` and A2A `POST /api/a2a/rpc`) read `tool.Annotations`
dynamically to distinguish read-only queries from side-effecting calls
requiring explicit confirmation.

| Tool | `readOnlyHint` | `destructiveHint` | `openWorldHint` | Purpose |
|---|---|---|---|---|
| `uta_providers_list` | `true` | `false` | `false` | List detected agent CLIs, `kind: openai`, and `kind: acp` providers with capabilities and versions |
| `uta_ideas_list` | `true` | `false` | `false` | Scan the project's improvement backlog (severity-sorted) |
| `uta_ideas_add` | `false` | `false` | `false` | Push a new idea to the backlog |
| `uta_ideas_show` | `true` | `false` | `false` | Fetch one idea by ID |
| `uta_sessions_list` | `true` | `false` | `false` | List recent orchestration runs (secret-scrubbed) |
| `uta_trajectory_get` | `true` | `false` | `false` | Replay the full redacted event timeline for one session |
| `uta_audit` | `false` | `false` | `true` | Run one Reflector audit pass over a directory (audit-only, no auto-fix) |
| `uta_run` | `false` | `true` | `true` | Execute an orchestrated goal through the Supervisor (governed by `ToolGate`, `Sentinel`, `Usage`, and HITL/elicitation) |
| `uta_mission_check` | `true` | `false` | `false` | Parse + static-check inline `.steer` source (`policy`, refinements, budgets; zero spend) |
| `uta_mission_run` | `false` | `true` | `true` | Execute inline `.steer` source bounded by its linear budget (supports `resume_session`) |
| `uta_improve_pick` | `true` | `false` | `false` | Inspect the next actionable idea the improve loop would select |
| `uta_whiteboard_set` | `false` | `false` | `false` | Post a structured JSON note to the inter-agent whiteboard |
| `uta_whiteboard_get` | `true` | `false` | `false` | Read the latest note for one key on the whiteboard |
| `uta_whiteboard_list` | `true` | `false` | `false` | List the latest note per distinct key on the whiteboard |

Read-only built-in tools also set `idempotentHint: true`; mutating tools set
`idempotentHint: false`.

---

## Async Tasks (SEP-1686: `tools/call` + `tasks/*`)

Long-running tools such as `uta_run`, `uta_mission_run`, and `uta_audit` can
execute asynchronously using **MCP SEP-1686** (`io.modelcontextprotocol/tasks`),
advertised in `initialize` under `capabilities.tasks` (`list`, `cancel`,
`requests.tools.call`):

```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "tools/call",
  "params": {
    "name": "uta_run",
    "arguments": {"goal": "add unit tests for internal/paths"},
    "task": {"ttl": 300000}
  }
}
```

Supplying `params.task` returns a `CreateTaskResult` immediately
(`{"task": {"taskId": "...", "status": "working", "createdAt": "...", "lastUpdatedAt": "...", "ttl": 300000, "pollInterval": 500}}`)
and runs the tool handler in a detached background context so execution
outlives individual Streamable HTTP `POST /mcp` requests.

| Method | Params | Behavior |
|---|---|---|
| `tasks/get` | `{"taskId": "<id>"}` | Return current task descriptor (`working`, `input_required`, `completed`, `failed`, `cancelled`) and timestamps. |
| `tasks/result` | `{"taskId": "<id>"}` | Block until the task reaches a terminal state (dispatched concurrently over stdio so polling/cancellation stays responsive) and return its `ToolResult` tagged with `_meta["io.modelcontextprotocol/related-task"]`. |
| `tasks/list` | `{"cursor"?: "<opaque>"}` | Return a cursor-paginated page of tracked tasks (`tasks`, `nextCursor`; default page size `50`). |
| `tasks/cancel` | `{"taskId": "<id>"}` | Cancel an active (`working` / `input_required`) task, abort its handler context, and transition it to `cancelled`. |

Lifecycle bounds (configurable via `Server.ConfigureTasks`): default TTL
**5 minutes** (capped at **1 hour**), bounded capacity of **256 tasks**
(evicting oldest terminal tasks first so active tasks are preserved),
**500 ms** default `pollInterval`, and automatic panic recovery.

---

## Resources (`resources/list`, `resources/templates/list`, `resources/read`)

Every MCP resource payload is scrubbed through `internal/redact` before leaving
the server so credentials never leak into host context windows.

| URI / URI Template | MIME Type | Contents |
|---|---|---|
| `uta://sessions` | `application/json` | Up to 50 recent sessions in active project/global scope |
| `uta://memory/facts` | `application/json` | Active bi-temporal institutional memory facts (`valid_until IS NULL`) |
| `uta://sessions/{id}/trajectory` | `application/json` | Full trajectory event log for session `{id}` (full UUID or short prefix) |
| `uta://whiteboard/{key}` | `application/json` | Latest entry for `{key}` on the inter-agent whiteboard |
| `uta://context/{name}` | `text/markdown`, `application/json`, `application/yaml`, `text/plain` | Shared context file stored under `.uta/context/{name}` (path-traversal guarded) |

---

## Prompts (`prompts/list`, `prompts/get`)

`uta` dynamically exposes reusable MCP prompt templates discovered from the
active project and global `~/.uta/` home:

- **`mode:<profile>`** (arguments: `goal` required) — frames a goal for
  execution under any embedded or custom `MissionProfile` (`default`, `dev`,
  `ops`, `audit`, `research`, or project overrides in `.uta/profiles/`),
  including allowed/denied tools and active vibe guidance.
- **`steer:<mission>`** (arguments: `worker` optional) — discovers `.steer`
  mission files in the workspace and renders a ready-to-run prompt wrapping the
  redacted `.steer` source for `uta_mission_check` / `uta_mission_run`.

---

## Interactive HITL Elicitation (`elicitation/create` — Form & URL Modes)

`uta`'s MCP server (`internal/mcp/elicitation.go`) parses both Form and URL
elicitation capabilities advertised by clients during `initialize`:

- **Form Mode (`mode: "form"`)** — active whenever a client advertises
  `capabilities.elicitation: {}` (backward-compatible) or
  `capabilities.elicitation.form: {}`. When `uta_run` or `uta_mission_run` hits
  an approval or choice gate:
  - `gate human "..."` sends a Form-mode `elicitation/create` schema requesting
    `{ "approved": boolean, "reason"?: string }`.
  - `gate choose "..." of ["canary", "abort"]` requests `{ "option": string }`
    constrained by a JSON Schema `enum` of the declared options.
- **URL Mode (`mode: "url"`, MCP `2025-11-25`)** — active whenever a client
  advertises `capabilities.elicitation.url: {}`. `Server.ElicitURL` sends a
  URL-mode `elicitation/create` request carrying `mode: "url"`, `url`, and
  `elicitationId` (omitting `requestedSchema`), validating that `url` uses an
  `http` or `https` scheme with a non-empty host and non-empty `elicitationId`.
- **Async fallback:** If a client does not advertise elicitation, gated runs
  suspend cleanly with `status: "awaiting_signature"` so an operator can resolve
  the gate out-of-band via `uta hitl approve <session>`, signed webhook callback
  (`POST /api/hitl/callback`), or Web Control Plane (`#/approvals`), then resume
  via `resume_session`.

---

## Streamable HTTP Transport (`--mcp-http` & Co-Hosted `/mcp`)

```sh
# Standalone Streamable HTTP MCP server on http://127.0.0.1:8081/mcp
uta serve --mcp-http

# Custom port with Bearer authentication + RFC 9728 metadata
UTA_MCP_TOKEN="$(openssl rand -hex 24)" uta serve --mcp-http --port 8081

# Or co-hosted at http://127.0.0.1:8080/mcp alongside the 10-view Web Control Plane
uta serve --web --port 8080
```

### Wire semantics & HTTP security (`internal/mcp/http.go`)

- **`POST /mcp`** — accepts a single JSON-RPC 2.0 request/notification/response
  or a JSON batch array; `initialize` assigns a `Mcp-Session-Id` header echoed
  on subsequent calls; notifications return `202 Accepted`.
- **`GET /mcp`** — opens a Server-Sent Events stream (`Accept: text/event-stream`)
  for server-initiated requests (such as `elicitation/create`) when paired with
  `Mcp-Session-Id`, or returns server capability metadata JSON otherwise.
- **`DELETE /mcp`** — tears down the active `Mcp-Session-Id` and returns `204 No Content`.
- **`MCP-Protocol-Version` header** — every request declaring
  `MCP-Protocol-Version` is validated against the supported protocol set
  (`2025-11-25`, `2025-06-18`, `2025-03-26`, `2024-11-05`); unsupported versions
  return `400 Bad Request`, and valid responses echo the session's negotiated
  `MCP-Protocol-Version`.
- **RFC 9728 OAuth Protected Resource Metadata (`/.well-known/oauth-protected-resource`)** —
  when Bearer auth is enabled (`UTA_MCP_TOKEN` on `--mcp-http`, or
  `UTA_WEB_TOKEN` when co-hosted on `--web`), `GET /.well-known/oauth-protected-resource`
  returns `{"resource": "<base>/mcp", "bearer_methods_supported": ["header"]}`
  (returning `404` when no token is configured). Unauthenticated requests to
  `/mcp` return `401 Unauthorized` with
  `WWW-Authenticate: Bearer resource_metadata="<base>/.well-known/oauth-protected-resource"`.
- **DNS-rebinding & CSRF guard (`isLocalhostHost` + `isLocalhostOrigin`)** —
  binds strictly to `127.0.0.1` and validates both `Host` and `Origin` (plus
  `Sec-Fetch-Site`) against loopback addresses (`127.0.0.1`, `localhost`, `::1`),
  rejecting non-loopback `Host` or cross-site `Origin` headers with `403 Forbidden`.

---

## Client Configuration Snippets

Print ready-to-paste configs directly from the CLI:

```sh
uta serve --print-mcp-config claude-code > .mcp.json
uta serve --print-mcp-config cursor      > ~/.cursor/mcp.json
uta serve --print-mcp-config generic
```

For Claude Code (`.mcp.json`) or Cursor (`~/.cursor/mcp.json`):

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

Ready-to-copy templates also live under [`examples/mcp/`](../examples/mcp/).
Startup stderr prints the active protocol version, tool/resource counts, and
project scope:

```text
uta MCP server ready · proto=2025-11-25 · tools=14 · resources=5 · project=myrepo (/abs/path)
```

---

## Governance & Troubleshooting

- **Full pre-execution governance:** `uta_run` and `uta_mission_run` run under
  `ToolGate` (`.uta/permissions.yaml`), `Sentinel`, `Usage` spend caps
  (`uta limits`), OS sandboxing (`Seatbelt` / `bubblewrap`), and HITL /
  elicitation gates.
- **`uta_audit` is audit-only:** runs one Reflector pass with zero automatic
  code edits; use `uta improve` or `uta audit` at the terminal to apply fixes.

| Symptom | Likely Cause |
|---|---|
| `400 Bad Request` on `/mcp` | Unsupported `MCP-Protocol-Version` header value |
| `401 Unauthorized` on `/mcp` | `UTA_MCP_TOKEN` (or `UTA_WEB_TOKEN`) is set; pass `Authorization: Bearer <token>` (metadata at `/.well-known/oauth-protected-resource`) |
| `403 Forbidden` on `/mcp` | Non-loopback `Host` or foreign `Origin` blocked by `isLocalhostHost` / `isLocalhostOrigin` DNS-rebinding guard |
| Client doesn't list `uta_*` tools | `uta` not on `PATH` in the host client's launch environment |

## See also

- [`docs/acp.md`](acp.md) — Upstream ACP IDE server (`uta serve --acp`) and downstream `kind: acp` client driver.
- [`docs/web-dashboard.md`](web-dashboard.md) — 10-view embedded Web Control Plane, co-hosted `/mcp`, A2A JSON-RPC, and AG-UI SSE.
- [`internal/mcp/`](../internal/mcp/) — MCP `2025-11-25` server, resources, prompts, Form+URL elicitation, and Streamable HTTP implementation.
- [`internal/cli/serve.go`](../internal/cli/serve.go) — Tool, resource, prompt registration, and CLI flags.
