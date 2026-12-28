# Agent Client Protocol (ACP) — Upstream IDE Server & Downstream `kind: acp` Client Driver

`uta` implements the [Agent Client Protocol](https://agentclientprotocol.com)
(JSON-RPC 2.0 over newline-delimited stdin/stdout, protocol `v1`) in **both
directions**:

1. **Upstream ACP IDE Server (`uta serve --acp`)** — turns `uta` into a native
   multi-agent AI Director backend inside **Zed**, **JetBrains IDEs**,
   **Neovim**, and any ACP-compatible editor.
2. **Downstream `kind: acp` Client Driver (`~/.uta/providers/<name>.yaml`)** —
   lets `uta`'s Supervisor spawn and orchestrate **any external ACP-compliant
   coding agent CLI** (such as Zed ACP agents, Claude Code ACP, Gemini CLI
   `--experimental-acp`, Goose, OpenCode, or another `uta serve --acp`
   instance) while bridging its bidirectional `session/request_permission`
   callbacks straight onto `uta`'s pre-execution `ToolGate` and OS sandbox.

---

## Part 1: Upstream ACP IDE Server (`uta serve --acp`)

Unlike a single-vendor ACP adapter, `uta serve --acp` brings `uta`'s
planner/fan-out supervisor, `@agent` cross-vendor routing, `MissionProfile`
modes, `.uta/permissions.yaml` tool gates, automatic secret redaction,
checkpoint file diffs, and tamper-evident SQLite trajectory ledger (stamped
per-session with `surface = "acp"`) directly into your IDE's agent panel.

### Quick setup

Print a ready-to-paste editor configuration snippet:

```sh
uta serve --print-acp-config zed
uta serve --print-acp-config jetbrains
uta serve --print-acp-config neovim
```

(`uta serve --print-mcp-config zed` also prints the Zed `agent_servers` ACP
block.)

#### Zed (`~/.config/zed/settings.json`)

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

#### JetBrains IDEs (`~/.jetbrains/acp.json`)

```json
{
  "default_mcp_settings": {
    "use_idea_mcp": true,
    "use_custom_mcp": true
  },
  "agent_servers": {
    "uta": {
      "command": "uta",
      "args": ["serve", "--acp"]
    }
  }
}
```

#### Neovim (CodeCompanion / ACP adapter)

```json
{
  "acp": {
    "adapters": {
      "uta": {
        "command": "uta",
        "args": ["serve", "--acp"]
      }
    }
  }
}
```

### CLI flags

```sh
uta serve --acp [--worker <name>] [--direct] [--pre-approve <tool1,tool2>]
```

| Flag | Default | Description |
|---|---|---|
| `--acp` | `false` | Launch the ACP JSON-RPC 2.0 server over stdin/stdout |
| `--worker <name>` | auto-detected | Default worker provider for new ACP sessions |
| `--direct` | `false` | Start sessions in single-worker direct streaming mode (`/direct` toggles at runtime) |
| `--pre-approve <tools>` | none | Comma-separated tool names pre-approved without prompting IDE permission modals |
| `--print-acp-config <editor>` | — | Print config JSON for `zed`, `jetbrains`, or `neovim` and exit |

### Server protocol surface

#### Handshake & session lifecycle

- **`initialize`** — negotiates `protocolVersion: 1` and advertises
  `loadSession: true`, `promptCapabilities` (`embeddedContext: true`), and
  `agentInfo` (`name: "uta"`).
- **`session/new`** — creates a persistent SQLite session stamped with
  per-session `surface = "acp"`, binding `cwd` (defaulting to the detected
  project root).
- **`session/load`** — attaches to an existing `uta` session (full UUID or
  short prefix) and replays historical user prompts, tool call statuses, and
  assistant syntheses as `session/update` notifications so editor panels
  rehydrate context across IDE restarts.
- **`session/set_mode`** — switches the active `MissionProfile` (`default`,
  `dev`, `ops`, `audit`, `research`, or custom project profiles).

#### Streaming turns & cancellation (`session/prompt`, `session/cancel`)

During `session/prompt`, `uta` subscribes to the live trajectory bus and
streams real-time `session/update` notifications (all scrubbed through
`internal/redact`):

- **`plan`** — emitted as `plan_proposed`, `subtask_started`, `subtask_completed`, and `subtask_failed` events advance each subtask (`pending` → `in_progress` → `completed`).
- **`agent_thought_chunk`** — reasoning and planner progress updates.
- **`tool_call`** & **`tool_call_update`** — live tool invocations (`read`, `edit`, `execute`, `search`, `fetch`) enriched with file locations (`locations`) and unified file diffs (`type: "diff"`) computed from pre-tool file checkpoints when an edit modifies workspace files.
- **`agent_message_chunk`** — incremental and synthesized assistant text.

Sending **`session/cancel`** cancels the active session turn's `context.Context`
immediately; the in-flight `session/prompt` resolves cleanly with
`stopReason: "cancelled"`.

#### Native IDE permissions (`session/request_permission`)

Mutating tool calls (`ToolGate`) and `hitl.Approver` gates issue bidirectional
`session/request_permission` JSON-RPC calls from `uta` to the IDE client:

- **`allow_once`** — permits the current tool invocation (recording a file checkpoint before mutation).
- **`allow_always`** — caches approval for the session and persists an `allow` rule to `<workdir>/.uta/permissions.yaml`.
- **`reject_once`** — denies the tool call cleanly so the worker can adjust course.
- Multi-option HITL gates (`gate choose`) map each declared option to a selectable permission button in the IDE modal.

### Inline slash directives & `@agent` routing

Inside any ACP editor chat, you can steer `uta` without restarting the server:

| Directive | Behavior |
|---|---|
| `/worker` | Show the active default worker and detected providers |
| `/worker <name\|auto>` | Switch the session's default worker (e.g. `/worker gemini`, `/worker claude`) |
| `/mode` | Show the active `MissionProfile` and available profiles |
| `/mode <name\|off>` | Activate a `MissionProfile` (e.g. `/mode audit`, `/mode dev`) or clear with `/mode off` |
| `/direct [on\|off]` | Toggle direct single-worker execution vs multi-agent supervisor orchestration |
| `@<worker> <prompt>` | Route a single turn directly to `<worker>` (e.g. `@gemini summarize internal/engine/`) |

---

## Part 2: Downstream `kind: acp` Client Driver

`uta` can also act as an **ACP client** (`internal/acp/client.go`,
`internal/provider/declarative/acp.go`), letting any external ACP stdio agent
plug straight into `uta run`, `uta shell`, `uta pr`, `uta issue run`, `.steer`
missions, and heterogeneous DAG waves as a first-class provider.

### Registering a `kind: acp` provider

Drop a YAML descriptor in `~/.uta/providers/<name>.yaml` (or
`<project>/.uta/providers/<name>.yaml`):

```yaml
# ~/.uta/providers/my-acp-agent.yaml
name: my-acp-agent
kind: acp
notes: External ACP coding agent
binary: my-acp-agent
args: ["--acp"]
mode: dev                    # optional default ACP mode passed on session setup
env:
  MY_AGENT_LOG: "warn"
detect:
  args: ["--version"]        # optional; if omitted, best-effort --version probe (2s timeout)
  version_regex: '(\d+\.\d+(?:\.\d+)?)'
invocation:
  mcp_config_argv: ["--mcp-config", "{{mcp_config}}"] # optional: only passed when MCP config is materialized
capabilities:
  - code_edit
```

Descriptor fields for `kind: acp`:

| Field | Required | Behavior |
|---|---|---|
| `name` | yes | Provider name used in `--worker <name>`, `@<name>`, and `uta providers` |
| `kind` | yes | Must be `acp` |
| `binary` | yes | Executable name resolved via `PATH` |
| `args` | no | Subprocess argv passed to the ACP agent (supports `{{session_id}}`, `{{workdir}}`, `{{mcp_config}}`) |
| `env` | no | Extra `KEY: VALUE` environment pairs merged before per-run `opts.Env` |
| `mode` | no | Optional default ACP mode ID sent to the agent |
| `detect.args` / `detect.version_regex` | no | Version probe arguments and capture regex (if omitted, `Detect` checks `LookPath` and runs a non-blocking 2s `--version` probe so pure stdio agents never hang) |
| `invocation.mcp_config_argv` | no | Extra argv appended only when `uta` materializes an MCP config file (automatically advertises `CapMCP`) |
| `capabilities` | no | Additional capability tags (`CapResume`, `CapStreamJSON`, and `CapToolPreApprove` are advertised automatically) |

### How `kind: acp` runs under `uta` governance

1. **OS Sandboxing (`sandbox.Current().Provider`)** — the external ACP binary
   launches inside `uta`'s active OS sandbox (macOS Seatbelt / Linux
   `bubblewrap`), inheriting `Workdir`, filtered env, and timeout.
2. **ACP Handshake & Turn (`acp.Client.RunTurn`)** — drives:
   - `initialize` (`protocolVersion: 1`, advertising `uta` client info)
   - `session/new` (or `session/load` on `uta resume` when a prior session ID is present)
   - `session/prompt`, streaming `session/update` notifications back into `uta`'s `provider.Event` / trajectory bus.
3. **Pre-Execution Permission Bridging (`session/request_permission` → `ToolGate`)** —
   whenever the child ACP agent requests permission for a tool invocation, `uta`
   evaluates the request synchronously against `DeniedTools`, `AllowedTools`,
   `PreApproveTools`, and `opts.ToolGate` (`.uta/permissions.yaml` +
   `MissionProfile` + HITL), answering the child agent with allow/reject before
   the tool executes.
4. **Clean Teardown & Error Classification** — closes stdin after `end_turn` so
   stdio daemons exit cleanly (with a 2-second fallback kill) and maps stderr
   auth/rate-limit/timeout failures onto `provider.ErrAuth`, `provider.ErrQuota`,
   and `provider.ErrTimeout`.

Verify and run your registered ACP agent just like any built-in provider:

```sh
uta providers
uta run -g "add unit tests for internal/paths" --worker my-acp-agent --auto-isolate
```

---

## Ledger & Web Control Plane Interoperability

Every upstream ACP server session is sealed per-session in SQLite with
`surface = "acp"` (never overwritten by concurrent CLI, MCP, or Web sessions):

- Verify integrity from the CLI: `uta ledger verify latest`
- Inspect live DAGs, waterfalls, checkpoints, or fork a session in the browser: `uta serve --web`
- Resume an ACP session from the terminal: `uta run --resume-session <id> -g "..."`

## See also

- [`docs/mcp-server.md`](mcp-server.md) — MCP `2025-11-25` server (`uta serve --mcp` & `--mcp-http`).
- [`docs/web-dashboard.md`](web-dashboard.md) — 10-view embedded Web Control Plane (`uta serve --web`).
- [`docs/openai-providers.md`](openai-providers.md) — Declarative `kind: openai`, `kind: cli`, and `kind: acp` provider descriptors.
- [`internal/acp/`](../internal/acp/) — ACP protocol types, upstream IDE server, permission bridge, and downstream client driver.
- [`internal/provider/declarative/acp.go`](../internal/provider/declarative/acp.go) — `kind: acp` provider adapter.
- [`internal/cli/serve_acp.go`](../internal/cli/serve_acp.go) — CLI wiring and editor config snippets.
