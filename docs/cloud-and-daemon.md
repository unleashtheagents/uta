# Cloud & MicroVM Runners (`--runner`), Session Teleport (`uta teleport`) & Detached Daemon (`uta daemon` / `uta attach`)

`uta` extends its local-first orchestration model across local hardware microVMs,
cloud microVMs, remote workstations, and crash-proof detached terminal sessions
— using pure Go with zero external runtime dependencies:

1. **Pluggable `sandbox.Runner` Backends (`uta run --runner`)** — unify local OS
   sandboxing (`local`), local Docker Sandboxes microVMs (`docker-sbx`), Fly.io
   Sprites (`sprites`), E2B Firecracker BYOC (`e2b`), and remote SSH hosts
   (`ssh`) behind one interface with uniform secret-env scrubbing and SSRF
   defenses.
2. **Local↔Remote Continuity (`uta teleport`)** — pack and import
   secret-redacted, SHA-256-checksummed, zip-slip-hardened `.tar.gz` bundles
   carrying session metadata, subtasks, trajectory events, ledger state, and git
   patches (`changes.patch`).
3. **Detached Crash-Proof `uta daemon` & `uta attach`** — host long-running
   processes in detached process groups backed by a bounded 256 KiB scrollback
   ring buffer, macOS idle-sleep protection (`caffeinate`), live multi-client
   SSE streaming (CLI + Web UI VT drawer), `Ctrl+]` detach, and ledger-sealed
   secret-redacted keystroke auditing.

---

## 1. Pluggable `sandbox.Runner` Backends (`internal/sandbox`)

Every execution backend implements `sandbox.Runner` (`Name`, `Available`,
`Capabilities`, `Exec`, `Snapshot`, `Restore`, `Fork`, `Tunnel`, `Close`) and is
registered in `sandbox.DefaultRunnerRegistry()`.

### Backend Matrix

| Runner | Isolation / Platform | Capabilities | Configuration & Auth |
|---|---|---|---|
| `local` *(default)* | Local OS sandbox (`sandbox.Current()`: macOS Seatbelt, Linux `bubblewrap`, Windows env-scrubbed fallback) | `windows` | Works out of the box (see [`docs/sandbox.md`](sandbox.md)) |
| `docker-sbx` | Docker Sandboxes (`sbx`) hardware microVMs: **macOS Virtualization.framework**, **Linux KVM**, **Windows Hyper-V** + **private Docker-in-Docker** | `vm`, `dind`, `windows` | `sbx` CLI on `PATH` (override with `UTA_SBX_BIN`); optional `Template`, `SandboxName` |
| `sprites` | **Fly.io Sprites** cloud microVMs (`https://api.sprites.dev`) with CoW checkpoints (`Snapshot` / `Restore` / `Fork`) and `*.sprites.app` HTTPS tunnels | `vm`, `snapshots`, `fork`, `tunnels`, `remote`, `windows` | `FLY_SPRITES_TOKEN` (optional `SPRITES_API_URL` override) |
| `e2b` | **E2B Firecracker** BYOC cloud microVMs (`https://api.e2b.dev`) with pause/resume snapshots and `https://<port>-<id>.e2b.app` HTTPS tunnels | `vm`, `snapshots`, `tunnels`, `remote`, `windows` | `E2B_API_KEY` (optional `E2B_API_URL`, default template `base`, timeout `300s`) |
| `ssh` | Bring-your-own remote Linux/macOS/Windows workstation or VPS over OpenSSH (`BatchMode=yes`, `StrictHostKeyChecking=accept-new`, `ConnectTimeout=10`) | `remote`, `windows` | `UTA_SSH_HOST` (`user@host` or `host`), optional `UTA_SSH_USER`, `UTA_SSH_PORT`, `UTA_SSH_KEY`, `UTA_SSH_WORKDIR` |

### Quick Start: Discovering & Selecting Runners

```sh
# Probe all 5 registered runners, readiness, capabilities, and actionable setup details
uta teleport runners
uta teleport runners --json

# Run a goal locally (default) or target a hardware microVM / cloud / SSH backend
uta run -g "run full race suite and summarize failures" --runner local -y
uta run -g "build container image and run integration tests" --runner docker-sbx -y
uta run -g "benchmark query plan in isolated cloud VM" --runner sprites -y
uta run -g "run untrusted fuzz harness" --runner e2b -y
uta run -g "compile release artifacts on build box" --runner ssh -y
```

When `--runner` is set to a non-local backend (`docker-sbx`, `sprites`, `e2b`,
or `ssh`), `uta run` checks `Available(ctx)` up front and fails fast with
actionable installation or credential instructions if the backend is not ready
(leaving the default `local` path zero-overhead).

### Backend Details & Security Guarantees

- **Uniform secret-environment scrubbing (`ScrubRunnerEnv`):** Every runner
  strips host credentials and API keys matching `sandbox.DefaultRules().EnvDrop`
  plus `FLY_SPRITES_TOKEN`, `E2B_API_KEY`, and `UTA_SSH_KEY` before launching
  guest commands unless explicitly allowlisted via `AllowEnv`.
- **Docker `sbx` (`docker-sbx`):** Boots an ephemeral microVM (`uta-sbx-<hex>`)
  on first `Exec` via `sbx run --name ...`, reuses it on subsequent `Exec` calls
  via `sbx exec`, and destroys it on `Close()` via `sbx rm -f`. Supports private
  Docker-in-Docker inside the microVM across macOS, Linux, and Windows Hyper-V.
  If `sbx` is absent from `PATH`, `Available()` returns cross-platform install
  commands (`brew install docker/tap/sbx`, `winget install Docker.sbx`, or Linux
  Docker Desktop / `sbx` package).
- **Fly.io Sprites (`sprites`):** Lazily provisions an ephemeral sprite
  (`uta-<hex>`) via `POST /v1/sprites`, runs commands over
  `POST /v1/sprites/{sprite}/exec`, creates copy-on-write checkpoints via
  `POST /v1/sprites/{sprite}/checkpoints`, restores checkpoints, forks new
  sprites from checkpoints, and exposes HTTPS port tunnels (`https://<sprite>.sprites.app`)
  whose `io.Closer` automatically deletes `/url` on teardown.
- **E2B Firecracker (`e2b`):** Provisions a Firecracker sandbox via
  `POST /sandboxes`, executes commands via `/sandboxes/{id}/commands`, snapshots
  and resumes via `/pause` and `/resume`, exposes HTTPS tunnels
  (`https://<port>-<sandboxID>.e2b.app`), and deletes auto-created sandboxes on
  `Close()`.
- **Cloud SSRF & metadata defense (`ValidateRunnerEndpointURL`):** Both
  `sprites` and `e2b` enforce strict URL and dial-time IP validation: only
  `https://` (or loopback `http://127.0.0.1` / `localhost` / `::1` for local
  testing) is permitted; ambient HTTP proxies are bypassed; cross-host redirects
  and embedded URL credentials are rejected; and cloud metadata endpoints
  (`metadata.google.internal`, `169.254.0.0/16`, `fe80::/10`, AWS IMDSv6
  `fd00:ec2::254`, Alibaba/Oracle IMDS, CGNAT, NAT64, multicast, and reserved
  ranges) are blocked with `ErrRunnerSSRFBlocked`.
- **SSH (`ssh`):** Rejects leading-dash host/user option injection, quotes every
  workdir, environment value, and command argument with POSIX single-quote
  escaping (`ShellQuote`), preserves `SSH_AUTH_SOCK` locally while scrubbing
  host secrets from both local `ssh` and remote command environments, and runs
  strictly non-interactively (`BatchMode=yes`).

---

## 2. Local↔Remote Continuity (`uta teleport`)

`uta teleport` moves a recorded session — its metadata, subtasks, trajectory
events, ledger head commitment, and working-tree git diff — cleanly between a
laptop and any remote runner or teammate machine.

### Commands

```sh
# Export a session and uncommitted git patch into a checksummed, secret-redacted .tar.gz
uta teleport export latest --out ./handoff.tar.gz
uta teleport export 1a2b3c4d -o /tmp/handoff.tar.gz --workdir . --json

# Verify checksums and import the session (metadata + trajectory only)
uta teleport import ./handoff.tar.gz

# Verify, import, and atomically check + apply changes.patch to the target repository
uta teleport import ./handoff.tar.gz --apply-patch --workdir .

# Replace an already-imported session with the same ID and emit JSON manifest
uta teleport import ./handoff.tar.gz --force --json
```

### CLI Flags

| Subcommand | Flags | Default / Behavior |
|---|---|---|
| `uta teleport export <session-id>` | `-o, --out <path>`, `--workdir <dir>`, `--json` | Defaults to `<stateDir>/teleport-<short-id>.tar.gz`. Accepts `latest` or unique session ID prefix. |
| `uta teleport import <bundle.tar.gz>` | `--apply-patch`, `--force`, `--workdir <dir>`, `--json` | Refuses to overwrite an existing session ID unless `--force` is passed. |
| `uta teleport runners` | `--json` | Probes `local`, `docker-sbx`, `sprites`, `e2b`, `ssh` via `DefaultRunnerRegistry().DetectAll`. |

### Bundle Format & Hardening (`internal/engine/teleport.go`)

Every bundle is a deterministic gzip-compressed tar archive (`version: 1`) with
four regular-file entries (`0600`):

1. `manifest.json` — format version, `session_id`, redacted `goal`,
   `base_commit`, `ledger_head`, `created_at`, `event_count`, `has_patch`,
   `redacted: true`, `redactions` counts, and lowercase hex `sha256` digests for
   every sibling member.
2. `session.json` — redacted session metadata, subtasks, optional `final_answer`,
   and ledger state (`principal_id`, `principal_source`, `surface`, `head`,
   `count`, `base`).
3. `trajectory.jsonl` — secret-redacted event records (`internal/redact`).
4. `changes.patch` — unified git diff captured against `HEAD` (empty when clean).

On `uta teleport import`, `ImportTeleportBundle` enforces five security checks
before writing to SQLite or touching git:

- **Zip-slip & path-traversal rejection (`ErrTeleportPathTraversal`):** rejects
  `..` / `.` segments, absolute paths, backslashes, Windows drive letters
  (`C:...`), null bytes, non-canonical paths, symlinks, hardlinks, and any
  non-regular tar entry.
- **Archive-bomb cap (`ErrTeleportOversize`):** bounds total uncompressed
  payload extraction to **50 MiB** (`TeleportMaxBundleBytes`).
- **Constant-time SHA-256 verification (`ErrTeleportChecksumMismatch`):**
  verifies every file listed in `manifest.json` and rejects any unlisted archive
  member.
- **Pre-validated patch application:** when `--apply-patch` is set, runs
  `git apply --check` before modifying the database so a conflicting patch never
  leaves half-imported state, then applies `changes.patch` via `git apply`.
- **Ledger provenance preservation:** restored sessions record
  `ledger_origin = "import-redacted"` (or `"import"`) in SQLite.

---

## 3. Detached Crash-Proof `uta daemon` & `uta attach`

Long-running agent sessions, test watches, and builds should survive terminal
disconnects, laptop idle periods, and SSH drops — while remaining observable
from both the CLI and the Web Control Plane.

### Architecture (`internal/daemon`)

- **Authenticated local control API:**
  - Unix (macOS / Linux): `0600` Unix domain socket at `<stateDir>/daemon.sock`
    (automatically falling back to loopback TCP in `<stateDir>/daemon.addr` when
    socket paths exceed OS length limits).
  - Windows: loopback `127.0.0.1` TCP address recorded in `<stateDir>/daemon.addr`.
  - Every HTTP/SSE request requires a per-daemon `0600` Bearer token stored at
    `<stateDir>/daemon.token` (constant-time comparison, `401` on mismatch).
  - Daemon PID is recorded in `<stateDir>/daemon.pid`; background logs write to
    `<stateDir>/daemon/daemon.log`; host metadata persists under
    `<stateDir>/daemon/hosts/`.
- **Crash-proof detached process groups & orphan recovery:** Spawned session
  hosts execute in detached process groups/sessions so CLI disconnects never
  send `SIGHUP` to children. On startup, the daemon reaps stale PIDs from dead
  hosts and tracks any surviving orphaned host PIDs.
- **256 KiB bounded scrollback ring buffer (`RingBuffer`):** Each host retains
  the most recent **256 KiB** (`DefaultRingBufferSize = 262144`, configurable
  via `--buffer-size`) of output in a circular buffer with non-blocking
  multi-subscriber fan-out. Slow subscribers drop their oldest queued chunk
  rather than stalling child output.
- **macOS idle-sleep guard (`caffeinate -i -w <pid>`):** On macOS, the daemon
  maintains a reference-counted idle-sleep assertion while at least one session
  host is running (`sleep_guard=true` in `uta daemon status`), releasing it
  immediately when the last host exits (and binding `-w <pid>` so macOS clears
  the assertion automatically if the daemon terminates). Disable with
  `--no-sleep-guard` or `UTA_DAEMON_NO_SLEEP_GUARD=1`.
- **Ledger-sealed keystroke auditing:** The foreground daemon wires
  `buildDaemonLedgerAuditHook` into `app.Store`, cryptographically sealing every
  `daemon_spawn`, `daemon_attach`, `daemon_detach`, secret-redacted
  `daemon_input` (`internal/redact`), and `daemon_exit` event into `uta`'s
  SHA-256 hash-chained ledger under session `daemon-<host-id>` (or the explicit
  `--session <id>`), verifiable via [`uta ledger verify`](ledger.md).

### Quick Start: Daemon & Attach Workflow

```sh
# Start the background daemon (or run in the foreground)
uta daemon start
uta daemon start --foreground --no-sleep-guard --buffer-size 524288

# Check health, active host count, and macOS sleep-guard state
uta daemon status
uta daemon status --json

# Spawn a detached, ring-buffered command (with optional name and ledger session ID)
uta daemon spawn --name test-watch -- go test -race ./...
uta daemon spawn --name worker --workdir . --session my-session --json -- make build

# List hosted sessions (ID, name, status, PID, ring buffer usage, start time, command)
uta daemon ps
uta daemon ps --json

# Attach to live output + scrollback (unique ID prefix supported; press Ctrl+] to detach)
uta attach <host-id>
uta attach <host-id> --no-raw --principal operator@workstation

# Stop one host or shut down the daemon cleanly
uta daemon stop <host-id>
uta daemon shutdown
uta daemon shutdown --keep-hosts --json
```

> [!TIP]
> To stop every currently running host without shutting down the daemon itself,
> run `uta daemon stop --all` (or `uta daemon stop --all --json`).

### `uta daemon` & `uta attach` Flag Reference

| Command | Flags | Purpose |
|---|---|---|
| `uta daemon start` | `--foreground`, `--no-sleep-guard`, `--buffer-size <bytes>`, `--json` | Launch the local daemon detached (default) or in foreground. Default ring buffer is `262144` bytes (256 KiB). |
| `uta daemon status` | `--json` | Print PID, uptime, active/total host counts, `sleep_guard` status, and socket/address endpoint. |
| `uta daemon ps` | `--json` | List all detached session hosts with ring-buffer utilization (`BufferBytes/BufferCap`). |
| `uta daemon spawn -- <cmd...>` | `--name`, `--workdir`, `--session`, `--buffer-size`, `--json` | Spawn a detached session host inside the daemon and print its `host-id` and attach hint. |
| `uta daemon stop <host-id\|--all>` | `--all`, `--json` | Terminate a single host (by full ID or unique prefix) or all running hosts (`--all`). |
| `uta daemon shutdown` | `--keep-hosts`, `--json` | Gracefully shut down the daemon control server (pass `--keep-hosts` to leave running children detached). |
| `uta attach <host-id>` | `--no-raw`, `--principal` | Replay scrollback, stream live SSE output, forward audited stdin, and detach cleanly on **`Ctrl+]`** (`0x1d`) or EOF while restoring terminal raw mode. |

### Local Daemon Control Endpoints (Used by `uta attach` & Web Terminal VT Drawer)

| Method & Path | Purpose |
|---|---|
| `GET /status` | Daemon health, PID, uptime, active/total/reaped host counts, `sleep_guard_active` |
| `GET /hosts` | List all managed `HostInfo` records |
| `POST /hosts` | Spawn a new detached `SessionHost` (`SpawnRequest`) |
| `GET /hosts/{id}` | Inspect one host (supports unique ID prefix) |
| `GET /hosts/{id}/scrollback` | Download current bounded ring-buffer scrollback bytes |
| `GET /hosts/{id}/stream` | SSE stream (`scrollback`, `ready`, live `chunk`, `exit`; supports `?skip_scrollback=1` used by the Web UI VT drawer so scrollback is never duplicated) |
| `POST /hosts/{id}/input` | Send keystrokes/stdin with `principal` and `surface` attribution (redacted and sealed into the ledger) |
| `POST /hosts/{id}/stop` | Stop a single host |
| `POST /shutdown` | Gracefully shut down the daemon (`{"keep_hosts": bool}`) |

To monitor and interact with detached daemon hosts directly from your browser
or paired mobile PWA, open the **Web Terminal VT Drawer** (`T` or topbar
`>_ Terminal` button) in [`uta serve --web`](web-dashboard.md).
