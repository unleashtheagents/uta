# Multi-Tracker Adapters, `CRON_TZ` Automations, Managed Worktree Dev Servers & Headless CDP Browser Verification

`uta` closes the loop from external issue trackers and scheduled background jobs
all the way to live per-worktree dev servers and automated headless Chrome
verification — with fail-closed repository trust and OWASP ASI01 prompt-injection
defenses at every boundary:

1. **Multi-Tracker Adapters (`internal/trackers`, `uta issue run --tracker`)** —
   fetch and resolve issues from **GitHub**, **GitLab**, **Linear**, and **Jira**
   (plus verify inbound **Slack** webhooks/slash commands with HMAC-SHA256 + 5m
   replay defense), scrubbing secrets and wrapping every untrusted ticket in
   OWASP ASI01 cryptographic nonce boundaries.
2. **Trust-Gated `.uta/automations.yaml` & `CRON_TZ` Scheduler (`uta automations`)** —
   schedule recurring 5-field `CRON_TZ` jobs and poll labeled tracker issues into
   a persistent, deduplicated review queue (`<stateDir>/automations/queue.json`)
   shared live with the Web Control Plane `#/board` Kanban view.
3. **Trust-Hashed `.uta/workspace.yaml` & `DevServerManager` (`internal/workspace`)** —
   define per-worktree `setup`, `run`, `teardown`, and `ports` lifecycles gated
   by a fail-closed SHA-256 content-hash trust store, with automatic dev-server
   shutdown and teardown on worktree Discard or Integrate.
4. **Zero-Dependency Headless Chrome CDP Verification (`uta browser check`)** —
   navigate to live preview URLs over a pure-Go RFC 6455 WebSocket CDP client,
   assert DOM selectors and rendered text, fail on console/page/HTTP `>= 400`
   network errors, and capture PNG screenshots.

---

## 1. Multi-Tracker Adapters & OWASP ASI01 Fencing (`internal/trackers`)

All external trackers implement `trackers.Tracker` (`FetchItem`, `ListLabeled`,
`PostComment`), resolved via `trackers.ResolveTracker(name, cfg)`.

### Supported Trackers & Credentials

| Tracker | Aliases | Auth / Endpoint Env Vars | Accepted Issue Refs | Notes |
|---|---|---|---|---|
| `github` | `gh` | `GITHUB_TOKEN`, optional `GITHUB_API_URL` (default `https://api.github.com`) | `owner/repo#42`, GitHub issue URL, or `#42` (with repo) | REST API v3 (filters PRs out of `ListLabeled`). `uta issue run` retains `gh` CLI compatibility when `--tracker` is default/unset. |
| `gitlab` | `gl` | `GITLAB_TOKEN`, optional `GITLAB_URL` (default `https://gitlab.com`) | `group/project#42`, `/-/issues/42` URL, or `#42` (with repo) | REST API v4 (`PRIVATE-TOKEN`), fetches user notes while excluding system notes. |
| `linear` | — | `LINEAR_API_KEY`, optional `LINEAR_API_URL` (default `https://api.linear.app/graphql`) | `ENG-123`, issue UUID, or Linear issue URL | GraphQL API; filters non-completed/non-canceled issues in `ListLabeled`; auto-resolves identifier → UUID on `PostComment`. |
| `jira` | — | `JIRA_BASE_URL`, `JIRA_EMAIL`, `JIRA_API_TOKEN` | `PROJ-123` or `.../browse/PROJ-123` URL | REST API v3 (HTTP Basic); parses Atlassian Document Format (**ADF**) descriptions/comments (`ExtractADFText`) and posts ADF comments (`BuildADFDocument`). |
| `slack` *(inbound)* | — | `SLACK_SIGNING_SECRET` | Slash-command form payload or Events API JSON | Verified via `VerifySlackSignature` / `VerifyAndParseSlackCommand`: constant-time `v0=` **HMAC-SHA256** (`X-Slack-Signature`) + **5-minute replay window** (`X-Slack-Request-Timestamp`). |

### Running `uta issue run` Across Trackers

```sh
# Default GitHub workflow (preserves gh CLI behavior; preview safely with --dry-run)
uta issue run 42 --verify 'go test ./...' --dry-run

# Fetch & OWASP ASI01-fence a Linear, Jira, or GitLab issue
uta issue run ENG-123 --tracker linear --verify 'go test ./...' --dry-run
uta issue run PROJ-456 --tracker jira --verify 'go test ./...' --dry-run
uta issue run acme/api#88 --tracker gitlab --verify 'go test ./...' --dry-run
```

### OWASP ASI01 Prompt-Injection Defense

External issue titles, descriptions, comments, and Slack commands are untrusted
inputs. Before any work item reaches a planner, worker, or automation queue:

1. `trackers.FenceWorkItem(item)` scrubs secret-shaped strings via
   `internal/redact` and wraps the formatted payload inside
   `policy.FenceUntrusted("tracker:<name>", ...)` with a per-call cryptographic
   nonce boundary.
2. `trackers.DetectWorkItemInjection(item)` scans for high-confidence prompt
   injection payloads (`policy.DetectPromptInjection`).
3. For inbound Slack webhooks and slash commands, `ParseSlackCommand` applies
   redaction and `FenceWorkItem` directly onto the returned `WorkItem.Body`
   immediately after constant-time HMAC-SHA256 + 5-minute replay validation.

For full `uta issue run` branch/PR flags and `--allow-suspicious` behavior, see
[`docs/optimize-and-issues.md`](optimize-and-issues.md).

---

## 2. Trust-Gated `.uta/automations.yaml`, `CRON_TZ` Scheduler & Review Queue (`uta automations`)

`uta automations` lets teams declare recurring maintenance jobs and
tracker-driven triage rules in YAML while keeping untrusted repositories
strictly locked down.

### Discovery & Repository Trust Gating

| Scope | Path | Trust Policy |
|---|---|---|
| `user` | `~/.uta/automations.yaml` (or `$UTA_HOME/automations.yaml`) | **Always trusted** |
| `repo` | `<repo>/.uta/automations.yaml` | **Trust-gated** via `sandbox.IsRepoTrusted` |

> [!IMPORTANT]
> Repo-local automations in an untrusted repository are visible in
> `uta automations list` as `blocked (untrusted)`, are skipped on every
> `uta automations watch` tick, and are strictly refused on `uta automations run`
> with `ErrUntrustedAutomation`. Explicitly trust a repository via
> `UTA_TRUST_REPO=1` or `~/.uta/trusted_repos.json` (see
> [`docs/sandbox.md`](sandbox.md)).

### Configuration Schema (`.uta/automations.yaml`)

```yaml
version: 1
automations:
  - name: nightly-memory-dream
    enabled: true
    trigger:
      type: cron
      schedule: "CRON_TZ=America/New_York 0 3 * * 1-5"  # or set `tz: America/New_York` + `schedule: "0 3 * * 1-5"`
    action:
      kind: memory_dream
      worker: nebius

  - name: linear-auto-fix
    enabled: true
    trigger:
      type: tracker
      tracker: linear        # github | gitlab | linear | jira
      repo: ENG              # owner/repo (github), group/project (gitlab), team key (linear), project key (jira)
      label: uta-auto
    action:
      kind: run              # run | race | memory_dream | audit
      worker: claude
      verify_cmd: "go test -race ./..."
      isolate: true
      max_usd: 2.50
      goal_template: |
        Fix {{.Tracker}} issue {{.Ref}} ({{.Title}}).

        {{.Fenced}}

  - name: weekly-security-race
    enabled: true
    trigger:
      type: cron
      schedule: "@weekly"
      tz: UTC
    action:
      kind: race
      workers: [claude, codex]
      verify_cmd: "go test ./..."
      goal_template: "Audit authentication and session handling for regressions"
```

- **Pure-Go `CRON_TZ` 5-field scheduler (`internal/automations/cron.go`):**
  Supports standard 5-field cron syntax (`minute hour dom mon dow`), step/range/list
  operators, month/day-of-week names (`jan`–`dec`, `sun`–`sat`), standard macros
  (`@yearly`, `@annually`, `@monthly`, `@weekly`, `@daily`, `@midnight`,
  `@hourly`), IANA timezones via inline `CRON_TZ=<IANA>` / `TZ=<IANA>` or the
  YAML `tz:` field, and DST-safe next-fire computation.
- **Safe `goal_template` rendering:** Templates receive `Automation`, `Now`,
  `Tracker`, `Ref`, `ID`, `Title`, `URL`, `Author`, `State`, `Labels`, `Repo`,
  and `Fenced` (never raw unfenced issue bodies or comments). Even if a template
  omits `{{.Fenced}}`, `RenderGoalTemplate` appends the OWASP ASI01-fenced block
  automatically for tracker items.
- **Persistent Review Queue (`<stateDir>/automations/queue.json`):** Written
  atomically (`0600` via `paths.WriteFileAtomic`), deduplicated by
  `(automation, source_ref)`, and secret-redacted. Each item tracks `id`,
  `automation`, `source`, `source_ref`, `title`, `goal`, `status`
  (`queued` | `running` | `review` | `merged` | `dismissed` | `failed`),
  `worktree_id`, `session_id`, `verify_passed`, `cost_usd`, `error`,
  `created_at`, and `updated_at` — surfaced directly in the Web Control Plane's
  **`#/board` Mission Board** ([`docs/web-dashboard.md`](web-dashboard.md)).

### CLI Commands

```sh
# List user + repo automations with trust status, triggers, and next CRON_TZ fire time
uta automations list
uta automations list --json

# Validate syntax, cron expressions, tracker fields, and action schemas
uta automations validate
uta automations validate --file .uta/automations.yaml --json

# Preview or execute a named trusted automation on demand
uta automations run nightly-memory-dream --dry-run
uta automations run linear-auto-fix --json

# Inspect the persistent automation review queue (optionally filtered by status)
uta automations queue
uta automations queue --status review --json

# Run a single scheduler/tracker tick (--once) or continuous polling loop
uta automations watch --once --dry-run
uta automations watch --once --json
uta automations watch --interval 30s
```

All `uta automations` subcommands also accept persistent `--workdir <dir>` to
target a specific repository root.

---

## 3. Trust-Hashed `.uta/workspace.yaml` & Managed Per-Worktree `DevServerManager`

Repositories can declare reproducible per-worktree setup, dev-server startup,
named port allocation, and teardown commands in **`.uta/workspace.yaml`**:

```yaml
# <repo>/.uta/workspace.yaml
setup:
  - npm ci --prefer-offline
run:
  command: "npm run dev -- --host 127.0.0.1 --port $PORT"
  port_env: PORT                # env var injected with allocated loopback port (default: PORT)
  default_port: 3000            # preferred starting port if available
  health_path: /healthz         # optional loopback HTTP readiness path polled after launch
  ready_timeout_seconds: 30     # readiness timeout (default: 30s)
ports:
  - PORT
  - API_PORT
  - METRICS_PORT
teardown:
  - rm -rf .tmp-preview-cache
```

### Fail-Closed SHA-256 Content-Hash Trust Store

Because `.uta/workspace.yaml` executes shell commands on your machine, `uta`
enforces **content-hashed approval** (fail-closed) rather than blind
repo-path trust:

- Approvals are stored in `<utaHome>/trusted_workspace_scripts.json` (`0600`)
  recording the exact `(repo_dir, sha256)` pair (`TrustWorkspaceConfig` /
  `UntrustWorkspaceConfig`).
- Before starting a dev server or running teardown, `uta` **re-hashes
  `.uta/workspace.yaml` on disk** and rejects execution with
  `ErrWorkspaceConfigUntrusted` if the file was modified (for example by an
  untrusted PR checkout or TOCTOU edit) or if symlinks escape the repository
  root or target `.git`.
- Setting `UTA_TRUST_REPO=1` explicitly allows execution (and `UTA_TRUST_REPO=0`
  explicitly denies it); missing or corrupt trust stores always fail closed.

### `DevServerManager` & Automatic Teardown

- **Loopback port allocation & env injection:** `DevServerManager.Start`
  allocates a free loopback port (`127.0.0.1`), deterministically assigns
  sequential ports to every name in `ports` via `AllocateWorkspacePorts`, and
  injects `PORT`, `run.port_env`, `UTA_WORKER_PORT_BASE`, `UTA_WORKTREE_ID`,
  `UTA_WORKSPACE`, and `UTA_MAIN_WORKDIR`.
- **Sandboxed, scrubbed, process-group isolated:** Dev servers and teardown
  commands execute through `sandbox.Current()` with `ScrubLifecycleEnv`
  stripping secrets and `GIT_*` overrides, inside their own process group on
  Unix (process tree on Windows) so `Stop(wtID)` cleans up every child process
  cleanly.
- **Manager-owned lifetime & 128 KiB log tail:** Processes outlive individual
  HTTP requests and retain up to **128 KiB** (`DevServerMaxLogBytes`) of
  combined stdout/stderr for inspection via `GET /api/worktrees/{id}/devserver`.
- **Automatic cleanup on Discard / Integrate:** In `uta serve --web`,
  integrating or discarding a worktree automatically stops its managed dev
  server and invokes `workspace.RunTeardown` (bounded to `30s`, fail-closed on
  untrusted hashes), and shutting down `uta serve --web` calls
  `DevServerManager.StopAll()`.

---

## 4. Pure-Go Headless Chrome CDP Verification Gate (`uta browser check`)

`uta browser check` is a zero-dependency headless Chrome DevTools Protocol
(CDP) verification gate built on a pure-Go loopback RFC 6455 WebSocket client
(`internal/browser/ws.go`, `cdp.go`) — no Playwright, Puppeteer, or Node
runtime required.

### Quick Start

```sh
# Verify a live preview renders cleanly with zero console or HTTP >= 400 errors
uta browser check http://127.0.0.1:3000 \
  --assert-selector "#app" \
  --assert-text "Dashboard" \
  --fail-on-console \
  --fail-on-network

# Capture a PNG screenshot and emit structured JSON for CI or verify gates
uta browser check http://127.0.0.1:3000 --screenshot preview.png --timeout 20s --json

# Attach to an existing loopback Chrome CDP WebSocket or explicit binary path
uta browser check http://127.0.0.1:3000 --chrome /usr/bin/chromium --timeout 30s
uta browser check http://127.0.0.1:3000 --ws-url ws://127.0.0.1:9222/devtools/page/TARGET_ID

# Use directly as a verify gate inside uta run or uta race
uta run -g "fix checkout modal layout" --verify 'uta browser check http://127.0.0.1:3000 --assert-selector "#checkout" --fail-on-console --fail-on-network' -y
```

### How It Works & Flag Reference

1. Auto-discovers Chrome/Chromium (`FindChrome` or `--chrome`), launches
   headless Chrome on an ephemeral `127.0.0.1` debugging port with a temporary
   user-data directory, and **always** kills the Chrome process group and deletes
   the temporary profile directory before returning.
2. Enables `Runtime`, `Log`, `Network`, and `Page` CDP domains before
   navigating so console errors, uncaught page exceptions, and HTTP `>= 400` or
   failed network loads are captured from the first byte.
3. Waits for `Page.loadEventFired`, evaluates every `--assert-selector` and
   `--assert-text` assertion against the live rendered DOM, optionally writes a
   PNG screenshot (`--screenshot`), and exits with code `1` whenever any
   assertion or enabled console/network gate fails.

| Flag | Default | Purpose |
|---|---|---|
| `--assert-selector <css>` | none | Repeatable CSS selector that must match at least one DOM element. |
| `--assert-text <text>` | none | Repeatable text substring that must appear in the rendered page. |
| `--fail-on-console` | `false` | Fail the check on any console error or uncaught page exception. |
| `--fail-on-network` | `false` | Fail the check on any failed network load or HTTP status `>= 400`. |
| `--screenshot <path>` | none | Write a PNG screenshot of the loaded page to `<path>`. |
| `--timeout <duration>` | `30s` | Overall deadline for browser startup, page load, assertions, and screenshot. |
| `--chrome <path>` | auto-detected | Explicit path to a Chrome or Chromium executable. |
| `--ws-url <ws://...>` | none | Connect directly to an existing loopback CDP WebSocket URL instead of launching Chrome. |
| `--json` | `false` | Emit structured `CheckResult` JSON (`passed`, `title`, `duration_ms`, `assertions`, `console_errors`, `page_errors`, `network_failures`, `failure_reasons`, `screenshot_path`, `screenshot_bytes`). |

Pair `uta browser check` with the Web Control Plane's **Worktree Preview
Reverse-Proxy & Visual DOM Review** in [`docs/web-dashboard.md`](web-dashboard.md)
and [`docs/isolation.md`](isolation.md).
