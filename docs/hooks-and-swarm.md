# Universal Lifecycle Hooks, Evidence-Enforced `--goal-loop` & Cross-Vendor Peer Mailbox

`uta` provides three runtime primitives that govern and coordinate multi-agent
execution across heterogeneous providers (`claude`, `codex`, `gemini`, `agy`,
`nebius`, and `kind: openai` / `kind: acp` endpoints):

1. **Universal Lifecycle Hooks (`uta hooks`)** — portable command and HTTP hooks
   loaded across user and trusted repository configs, enforced with strict repo
   trust gating, secret-scrubbed sandboxed execution, SSRF/DNS-rebinding
   defense, native Claude `PreToolUse` projection, and composable
   blocking/parallel tripwire middleware.
2. **Evidence-Enforced Goal Loops (`--goal-loop`)** — a `Stop` hook evaluator
   that blocks premature completion until concrete deliverables exist,
   `--verify` passes with zero `verifyguard` tampering, and an evidence summary
   (plus optional judge) confirms completion — strictly bounded by
   `--goal-max-iterations`.
3. **Mid-Turn Cross-Vendor Peer Mailbox (`--peer-mailbox`)** — a SQLite-backed
   shared board and task-claim store exposed over an ephemeral loopback
   Streamable HTTP MCP server (`uta_board`) so sibling workers across Claude,
   Codex (via native `CapMCP` bridge), Gemini, and HTTP agents coordinate
   mid-turn without waiting for wave barriers.

---

## 1. Universal Runtime Lifecycle Hooks (`uta hooks`)

### Discovery & Repository Trust Gating

`uta` discovers lifecycle hooks from four standard locations:

| Scope | Path | Ecosystem | Trust Policy |
|---|---|---|---|
| `user` | `~/.uta/hooks.json` (or `$UTA_HOME/hooks.json`) | `uta` | **Always trusted** |
| `repo` | `<repo>/.uta/hooks.json` | `uta` | **Trust-gated** via `sandbox.IsRepoTrusted` |
| `repo` | `<repo>/.agents/hooks.json` | `agy` | **Trust-gated** via `sandbox.IsRepoTrusted` |
| `repo` | `<repo>/.claude/settings.json` (`"hooks"` section) | `claude` | **Trust-gated** via `sandbox.IsRepoTrusted` |

> [!IMPORTANT]
> Repo-local shell and HTTP hooks **never execute** in an untrusted repository
> and are **never projected** into wrapped CLI configs (`claude --settings`).
> Whenever a matching untrusted repo hook is encountered, `uta` skips execution
> and records a `blocked_untrusted` `AuditRecord`. Explicitly trust a
> repository via `UTA_TRUST_REPO=1` or `~/.uta/trusted_repos.json` (see
> [`docs/sandbox.md`](sandbox.md)).

### Supported Lifecycle Events

| Event | Trigger Point |
|---|---|
| `SessionStart` | Orchestration session begins |
| `PreToolUse` | Before a tool executes (can `allow`, `deny`, or `overwrite` tool input JSON) |
| `PostToolUse` | After a tool succeeds (can inspect or set `overwriteResult`) |
| `PostToolUseFailure` | After a tool returns an error |
| `WaveComplete` | At each DAG wave barrier after wave subtasks finish |
| `TaskCompleted` | When an individual subtask finishes |
| `Stop` | Before a run/turn terminates (can emit `continue` with feedback — used by `--goal-loop`) |

### Configuration Format & Handler Types

Hook files accept either a top-level `"hooks"` map (matching Claude Code's
`.claude/settings.json` structure) or direct event keys at the root, with
matcher groups (`"matcher"` + nested `"hooks"`) or flat hook definitions:

```json
{
  "allow_http_hosts": ["hooks.internal.example"],
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "bash|write_file",
        "hooks": [
          {
            "name": "block-prod-deploy",
            "type": "command",
            "command": "./scripts/check-tool.sh",
            "timeout_ms": 5000,
            "mode": "blocking",
            "fail_closed": true
          }
        ]
      }
    ],
    "PostToolUse": [
      {
        "matcher": "*",
        "hooks": [
          {
            "name": "audit-webhook",
            "type": "http",
            "url": "http://127.0.0.1:9099/hook",
            "timeout_ms": 3000,
            "mode": "parallel"
          }
        ]
      }
    ]
  }
}
```

#### `type: "command"` Hooks

- Execute inside `sandbox.Current()` with a secret-scrubbed environment
  (`hooks.ScrubEnv` strips `*_KEY`, `*_API_KEY*`, `*_SECRET*`, `*_TOKEN`,
  `*PASSWORD*`, `DATABASE_URL`, `UTA_WEB_TOKEN`, `UTA_MCP_TOKEN`,
  `UTA_HITL_WEBHOOK_SECRET`, etc. even if the OS sandbox is disabled).
- Receive a JSON `HookPayload` on `stdin` (`event`, `session_id`, `subtask_id`,
  `workdir`, `tool` / `tool_name`, `input` / `tool_input`, `result`, `error`,
  `wave`, `summary`, `iteration`, `metadata`, `timestamp`).
- Bounded timeout: default **`10000` ms (`10s`)**, hard cap **`60000` ms
  (`60s`)**.
- Exit codes & stdout JSON protocol:
  - Exit **`0`**: `allow` by default, or parse stdout JSON
    `{"decision": "allow"|"deny"|"continue", "reason": "...", "overwrite": {...}, "overwriteResult": "..."}`
    (also understands Claude-style `{"continue": false, "stopReason": "..."}`).
  - Exit **`2`**: immediate `deny` (stderr or stdout reason surfaced to the
    agent and audit log).

#### `type: "http"` Hooks & SSRF Protection

- `POST` the JSON `HookPayload` with optional custom `headers` and bounded
  timeout (default `10s`, max `60s`), parsing the same `HookResponse` JSON body.
- Protected at both URL validation (`ValidateHookURL`), dial time
  (`net.Dialer.Control` against resolved IP addresses to prevent DNS rebinding),
  and redirects (`CheckRedirect`, max 5 hops):
  - **Always blocked (never allowlistable):** cloud metadata hosts
    (`metadata.google.internal`, `metadata.goog`, `instance-data.ec2.internal`,
    etc.), IPv4/IPv6 link-local & IMDS ranges (`169.254.0.0/16`,
    `169.254.169.254`, `::ffff:169.254.169.254`, `fe80::/10`, `fd00:ec2::254`,
    `100.100.100.200`, `192.0.0.192`), NAT64 (`64:ff9b::/96`, `64:ff9b:1::/48`),
    CGNAT (`100.64.0.0/10`), unspecified, multicast, and reserved ranges.
  - **Loopback (`127.0.0.1`, `::1`, `localhost`):** permitted for local hook
    daemons.
  - **RFC1918 / ULA private IPs:** blocked unless explicitly listed in
    `allow_http_hosts` from a trusted config (`~/.uta/hooks.json` or a trusted
    repo).

#### Composable Blocking & Parallel Tripwire Middleware

Inside `internal/hooks`, hooks compose cleanly with programmatic `Middleware`
implementations (`BeforePrompt`, `BeforeTool`, `AfterTool`, `AfterOutput`):

- **`mode: "blocking"` (`BlockingRunner`, default):** runs sequentially before
  proceeding; can deny calls, rewrite prompts, overwrite tool input JSON, or
  overwrite tool results.
- **`mode: "parallel"` (`ParallelTripwireRunner`):** runs concurrently alongside
  in-flight work (`RunWithTripwire`) and hard-aborts active work via context
  cancellation (`ErrTripwireAborted`) if a safety or policy tripwire fires.
- **`hooks.Compose(blocking, parallel)`** layers both runners in a single
  pipeline.
- **Native Claude Code projection (`CompileClaudeHooksJSON`):** trusted
  `PreToolUse` command hooks are projected directly into Claude Code's native
  `--settings` JSON format, translating common UTA tool names
  (`bash`/`run_command` → `Bash`, `write_file` → `Write`, `edit_file` → `Edit`,
  `read_file` → `Read`, `search_files` → `Grep`, `list_dir` → `LS`, `glob` →
  `Glob`).

### `uta hooks` CLI Reference

```sh
# List effective user and repo hooks, source files, and repository trust status
uta hooks list
uta hooks list --event PreToolUse
uta hooks list --json

# Dry-run or live-test matching hooks for a lifecycle event
uta hooks test PreToolUse --tool bash --input-json '{"command":"rm -rf /"}' --dry-run
uta hooks test Stop --summary "Implemented fix and ran go test ./..." --dry-run
uta hooks test PreToolUse --tool write_file --input-json '{"path":"README.md"}' --json

# Validate syntax and schema across discovered or explicit hook files
uta hooks validate
uta hooks validate -f .uta/hooks.json --json
```

| Command | Flags & Notes |
|---|---|
| `uta hooks` / `uta hooks list` | `--event <event>`, `--workdir <dir>`, `--json`. Shows repo trust status, every discovered config source, and normalized hooks (`EVENT`, `MATCHER`, `TYPE`, `MODE`, `TIMEOUT`, `SCOPE`, `TRUST`, `SOURCE`, `TARGET`). |
| `uta hooks test <event>` | `--tool <name>`, `--input-json <json>` (default `{}`), `--dry-run` (match & check trust without executing commands/HTTP), `--session <id>`, `--summary <text>`, `--workdir <dir>`, `--json`. |
| `uta hooks validate [file...]` | `-f`/`--file <path>` (repeatable), `--workdir <dir>`, `--json`. Validates JSON syntax, event names, handler fields, URLs, and schema issues; exits non-zero if any file is invalid. |

---

## 2. Evidence-Enforced Goal Loops (`--goal-loop`)

Standard agent loops stop as soon as the model declares itself done — even if
tests still fail, required deliverables were never written, or checks were
quietly weakened. Enabling **`--goal-loop`** attaches `engine.GoalLoopStopHook`
to the `Stop` lifecycle hook so premature completion is blocked with concrete
remediation feedback until objective evidence passes:

```sh
# Require --verify to pass cleanly (with verifyguard) before allowing completion
uta run -g "Fix flaky retry backoff and add regression tests" --verify 'go test -race ./...' --goal-loop

# Customize the hard upper bound on goal-loop iterations (default: 5)
uta run -g "Harden webhook signature verification" --verify 'go test ./internal/hitl/...' --goal-loop --goal-max-iterations 3 -y
```

### What `EvaluateGoalStop` Enforces

On each `Stop` evaluation (iteration `1..MaxIterations`):

1. **Non-empty evidence summary** — rejects blank or overly brief summaries
   (`SummaryMissing`).
2. **Required deliverable paths (`RequireEvidencePaths`)** — verifies every
   declared file path or glob pattern exists on disk (`MissingPaths`).
3. **`verifyguard` anti-tamper audit** — runs *before* verification so any
   deleted tests or altered CI files are caught and restored; passing checks
   under tampered files never count (`TamperViolations`).
4. **Sandboxed `--verify` gate** — executes `RequireVerifyCmd` inside
   `sandbox.Current()` (`VerifyPassed`, `VerifyExitCode`, `VerifyOutputTail`).
5. **Optional completion judge (`JudgeProvider`)** — when deterministic checks
   all pass and a judge provider is attached, queries `RoleJudge` for final
   `{"complete": true|false, "feedback": "..."}` sign-off.

If any requirement fails and `iteration < MaxIterations`, `GoalLoopStopHook`
returns `DecisionContinue` with a numbered `FeedbackPrompt` listing every unmet
requirement. Once `iteration >= MaxIterations` (default **`5`**, configured via
`--goal-max-iterations`), the loop terminates gracefully with
`MaxIterationsReached: true` so unresolvable tasks never spin indefinitely.

---

## 3. Mid-Turn Cross-Vendor Peer Mailbox (`--peer-mailbox`)

By default, parallel subtasks in the same DAG wave work independently and share
results only at the next wave barrier. Passing **`--peer-mailbox`** enables
real-time, mid-turn coordination across sibling workers — even when those
workers run on completely different vendors (for example, `claude`, `codex`,
`gemini`, and `nebius` inside the same wave):

```sh
# Enable mid-turn peer coordination across heterogeneous workers in parallel waves
uta run -g "Build REST API endpoint, Go client, and integration tests" --heterogeneous --auto-isolate --peer-mailbox -y
```

### Architecture & Persistence (`0015_peer_mailbox.sql`)

1. **SQLite WAL Store (`internal/store/migrations/0015_peer_mailbox.sql`):**
   - `peer_messages (seq, session_id, sender, recipient, kind, body, created_at)`
     indexed on `(session_id, seq)`. Every posted message passes through
     `internal/redact` before storage so secrets never leak across peers.
   - `peer_task_claims (session_id, task_id, owner, status, note, updated_at)`
     with `PRIMARY KEY (session_id, task_id)` and
     `CHECK (status IN ('claimed', 'done', 'released'))`. Claims use an atomic
     SQLite conditional upsert so concurrent sibling workers never double-claim
     the same work slice.
   - `whiteboard.NewMailbox(st)` backs onto SQLite when `st != nil` (with an
     in-memory fallback when running storeless) and uses register-before-read
     channel notifications for **zero-polling** `board_wait` wakeups.
2. **Ephemeral Loopback MCP Server (`uta_board`):**
   - `engine.StartPeerMailbox(ctx, mailbox, sessionID)` binds strictly to
     **`127.0.0.1:0`** serving Streamable HTTP MCP at `/mcp`, authenticated by
     a per-session 32-byte `crypto/rand` hex Bearer token.
   - `WriteMCPConfigFile` writes (or merges into an existing `.mcp.json`) a
     `0600`-permission config registering server **`uta_board`** and
     pre-approves `mcp__uta_board__*` tool patterns (`PeerMailboxAllowPatterns`).
   - Each worker prompt receives a concise `PeerMailboxPromptHint` listing its
     worker ID, active sibling peer IDs, and the four coordination tools.
   - When the session finishes or cancels, `Close(ctx)` shuts down the loopback
     server and cancels any in-flight `board_wait` calls cleanly.
3. **MCP Tool Surface (`uta_board`):**

| Tool | `readOnlyHint` | Parameters & Behavior |
|---|---|---|
| `board_post` | `false` | `sender` (req), `body` (req), `to` (default `"all"`), `kind` (default `"note"`, e.g. `contract`, `question`, `blocker`, `handoff`). Redacts secrets and wakes matching `board_wait` peers immediately. |
| `board_read` | `true` | `since` (default `0`), `to` (optional worker filter matching `<to>` or `"all"`), `limit` (default `50`, max `200`). Returns `messages`, `last_seq`, and `count`. |
| `board_wait` | `true` | `since` (default `0`), `to` (optional worker filter), `timeout_seconds` (default `15`, hard cap `30`). Sleeps on a channel without polling until a new message with `seq > since` arrives or the timeout elapses (`timed_out`). |
| `task_claim` | `false` | `task_id` (req), `owner` (req), `action` (`"claim"`, `"done"`, or `"release"`), `note` (optional). Atomically acquires an open/released slice or marks an owned slice `done`/`released`. |

4. **OpenAI Codex CLI `CapMCP` Bridge (`internal/provider/builtin/codex.go`):**
   - Codex now advertises **`provider.CapMCP`** alongside `claude`, `gemini`,
     and HTTP providers.
   - Whenever `opts.MCPConfigPath` is set (for `.mcp.json` or the ephemeral
     `uta_board` config), `uta` translates every stdio (`command`, `args`,
     `env`) and Streamable HTTP (`url` / `httpUrl`, `headers`) entry into safely
     TOML-quoted Codex CLI `-c mcp_servers.<name>...` overrides, redacting
     secrets on any parse or stderr error paths. That means a Codex worker can
     call `board_post`, `board_read`, `board_wait`, and `task_claim` mid-turn
     against the exact same `uta_board` mailbox as Claude or Gemini workers.
