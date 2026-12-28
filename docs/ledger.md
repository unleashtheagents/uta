# The Tamper-Evident Ledger (`uta ledger`)

`uta` records every event of a run in SQLite: prompts, tool calls, gate
results, approvals, sentinel alerts, and token counts. The ledger makes that
record cryptographically tamper-evident. Each event carries the SHA-256 hash of
the event before it, and the first event of a session is chained to a seal
capturing who started the session and on which surface. If any event is edited,
deleted, inserted, or reordered, the chain breaks and `uta ledger verify`
pinpoints every discrepancy.

```sh
uta run -g "bump the version and update the changelog" --worker claude
uta ledger verify latest
# 3f9a1c2e  verified   212 event(s), head 8d41c07be2a9
```

Nothing has to be switched on: every session created by `uta` is hash-chained
from its first event, and can optionally be signed with **Ed25519** (`uta ledger
keygen` / `sign`) or bundled into a framework-mapped **compliance evidence
pack** (`uta ledger pack` / `verify-pack`).

---

## What Is Chained

- **Each event**: its session ID, subtask ID, chain position, sequence number,
  timestamp, event kind, and canonicalized payload JSON, chained to the hash of
  the immediately preceding event. Because payloads are hashed in canonical
  form, whitespace, key order, and string-escape representation do not matter —
  any content change does.
- **The session's seal**: session ID, start timestamp (`created_at`),
  `principal_id`, `principal_source`, per-session `surface`, and `ledger_base`
  (number of pre-ledger events if continuing a legacy session). The first event
  chains directly to `ledger.Genesis(seal)`, so session attribution cannot be
  rewritten without breaking the chain.
- **The head**: the final event's SHA-256 hash plus the total count of chained
  events stored on the `sessions` row, preventing silent tail truncation.

---

## Checking Chains (`uta ledger verify` & `uta ledger head`)

```sh
uta ledger verify latest               # an id, a unique prefix, or "latest"
uta ledger verify --all                # every session in this database
uta ledger verify --file run.json      # verify an export file without SQLite
uta ledger verify latest --expect 8d41c07be2a9...
uta ledger verify latest --json
uta ledger head latest
```

One line per session:

| Result | Meaning |
|---|---|
| `verified` | Every chained event (and detached signature, when checked) is intact and in place. |
| `unchained` | The session was recorded before the ledger existed; nothing can be said about it. |
| `BROKEN` | At least one integrity problem; every problem is listed with its event position and sequence number. |

Exit status is `1` when any checked session is `BROKEN`.

```text
bbbb2222  BROKEN     2 problem(s) in 4 event(s)
    event 2 (seq 2, subtask_stdout): the event's content does not match its hash: it was changed after it was recorded
    event 5 (seq 5, subtask_stdout): 1 event(s) are missing between positions 3 and 5
```

| Problem | What happened |
|---|---|
| content does not match its hash | The event payload/metadata was modified after recording. |
| N event(s) are missing between positions | Events were deleted from the middle of the session. |
| N event(s) are missing from the end | Events were truncated from the end of the session. |
| does not follow the one before it | An event was replaced or reordered. |
| two events claim position N | An event was inserted. |
| N event(s) carry no hash | Events were inserted outside `uta`'s chained writer. |
| not chained to this session's seal | The recorded principal, surface, or start time was altered. |

---

## Principal Attribution & Per-Session Surface Sealing (R5)

When a session is created, `uta` resolves and seals the **principal** (the
person or service that launched the process) from the first source that answers:

1. `UTA_PRINCIPAL`, when set (use this in services and CI, e.g.
   `UTA_PRINCIPAL=release-bot`). Setting `export UTA_PRINCIPAL=` (empty string)
   explicitly records source `withheld` without consulting git or OS identity.
2. `git config --get user.email` in the working directory (`source = "git"`).
3. Operating-system username and hostname (`source = "os"`).

The principal is a declaration, not an identity proof: `uta` records what the
environment declared and where it came from.

### Per-session `Surface` attribution (R5)

Every session also seals its originating **surface** into its genesis hash:

| Surface | Origin |
|---|---|
| `cli` | Standard CLI invocations (`uta run`, `uta pr`, `uta issue run`, `uta mission run`, …) |
| `shell` | Interactive `uta shell` sessions |
| `mcp` | MCP tools (`uta_run`, `uta_audit`, `uta_mission_run`) via stdio or Streamable HTTP `/mcp` |
| `acp` | Upstream ACP IDE server (`uta serve --acp`) |
| `web` | Browser runs, forks, and A2A invocations via `uta serve --web` |
| `ci` | Automatically selected when the `CI` environment variable is set (non-empty and not `false`/`0`) |

Rather than relying on process-wide mutable state, `store.Session.Surface`
(propagated via `engine.RunRequest.Surface` and `engine.MissionRequest.Surface`)
stamps the entry surface **per session** at `CreateSession` time (falling back
to the store's default only when empty). That guarantees co-hosted multi-surface
servers — such as `uta serve --web` simultaneously handling Web Control Plane
launches (`surface = "web"`) and co-hosted `/mcp` calls (`surface = "mcp"`) —
never overwrite or cross-contaminate each other's genesis seals.

```sh
uta ledger head latest
# session    3f9a1c2e-...
# head       8d41c07be2a9...
# events     212
# principal  dev@example.com (declared by git)
# surface    cli
```

---

## Keeping the Head Somewhere Else

A hash chain stored on the same disk as the database has a fundamental limit:
someone with write access to `uta.db` can edit an event and recompute every
subsequent hash so the chain still validates locally. What they cannot do is
make a rewritten chain match a head hash recorded outside the machine — or forge
a signature under an Ed25519 private key they do not hold.

Two complementary mechanisms close that gap:

1. **Out-of-band head pinning (`--expect`)**: record `uta ledger head latest --json`
   in a ticket, commit message, CI log, or OTLP trace (`uta.ledger.head`), then
   verify locally with `uta ledger verify <session> --expect <head>`.
2. **Detached Ed25519 signatures (`keygen` / `sign` / `verify`)** and **signed
   compliance evidence packs (`pack` / `verify-pack`)** below.

---

## Detached Ed25519 Signatures (`keygen`, `sign`, `verify`)

### 1. Generate a signing key pair (`uta ledger keygen`)

```sh
# Default paths: <UTA_HOME>/signing.key (mode 0600) and <UTA_HOME>/signing.pub
uta ledger keygen

# Custom path prefix or directory, overwrite, or JSON metadata
uta ledger keygen -o ./keys/ci.key --json
uta ledger keygen --force
```

`keygen` uses Go's standard library CSPRNG (`crypto/ed25519`) and prints
`private_key`, `public_key`, `key_id`, and `public_hex`. Store `signing.pub`
(or its hex fingerprint) outside the execution host so a compromised machine
cannot substitute keys.

### 2. Sign a verified session (`uta ledger sign`)

```sh
# Sign using <UTA_HOME>/signing.key; writes <StateDir>/ledger/<session>.sig
uta ledger sign latest

# Sign with an explicit private key and also write a portable copy
uta ledger sign latest --key ./keys/ci.key -o run.sig --json
```

`uta ledger sign <session>` refuses to sign an `unchained` or `BROKEN` session.
It signs a canonical length-prefixed commitment binding:

- ledger version (`uta-ledger-v1`),
- `session_id`,
- final chain `head` hash,
- chained event count,
- `principal_id` & `principal_source`, and
- `surface`.

### 3. Verify against a public key (`uta ledger verify --pub-key`)

```sh
# Verify stored session(s) against their sidecar <StateDir>/ledger/<id>.sig
uta ledger verify latest --pub-key ~/.uta/signing.pub
uta ledger verify --all --pub-key ~/.uta/signing.pub

# Verify an offline export against a detached signature (no SQLite required)
uta ledger sign latest -o run.sig
uta exportdb latest -o run.json
uta ledger verify --file run.json --sig run.sig --pub-key ~/.uta/signing.pub
```

Because `uta exportdb` redacts secret-shaped payloads without altering recorded
event hashes or the session head, a signature produced before export continues
to verify cleanly on a redacted export.

---

## Compliance Evidence Packs (`pack` & `verify-pack`)

`uta ledger pack` builds a deterministic, self-contained `.zip` archive or
directory bundling a redacted session export, chain verification report, and
framework-mapped control checklist:

```sh
uta ledger pack latest --framework eu-ai-act -o evidence.zip --sign
uta ledger pack latest --framework nist-ai-600-1 -o ./evidence-dir --sign --key ./keys/ci.key
uta ledger pack latest --framework soc2 -o soc2-pack.zip --no-blobs --json
```

Supported frameworks (`--framework`):

| `--framework` | Mapped Controls |
|---|---|
| `eu-ai-act` | Art. 12(1) automatic event logging, Art. 12(2)–(3) principal attribution, Art. 14 human oversight (`hitl_*`, halts), Art. 15(1) verification & adversarial `judge` gates, Art. 15(4)–(5) guardrails, secret redaction & budgets |
| `nist-ai-600-1` | `GOVERN 1.2` accountability, `MAP 2.3` cryptographic provenance, `MEASURE 2.6` gates & evaluation, `MANAGE 2.4` human intervention, `MANAGE 4.1` guardrails, redaction & spend bounds |
| `soc2` | `CC6.1` logical attribution, `CC7.2` tamper-evident logging, `CC7.3` guardrails & redaction, `CC7.4` human escalation, `CC8.1` pre-deployment verification |

Every pack contains:

- `manifest.json` — pack metadata and SHA-256 digests + byte sizes for every member file
- `controls.md` & `controls.json` — framework control checklist with pass/warn status and trajectory `seq` citations
- `verification.json` — `ledger.Verify` report for the session
- `session.json` — secret-scrubbed session export (`internal/redact`; omit inlined blobs with `--no-blobs`)
- `manifest.sig` & `signing.pub` — included when `--sign` or `--key <path>` is passed

Verify any pack completely offline without SQLite:

```sh
uta ledger verify-pack evidence.zip --pub-key ~/.uta/signing.pub
uta ledger verify-pack ./evidence-dir --json
```

`verify-pack` recomputes every member's SHA-256 against `manifest.json`, rejects
missing or unlisted files, re-verifies the embedded hash chain inside
`session.json`, and checks `manifest.sig` against `--pub-key` (or the bundled
`signing.pub`). Exit status is `1` if any byte was modified.

---

## Exports and Imports

`uta exportdb` writes the chain into JSON, and `uta ledger verify --file` checks
it without a database. Exports are redacted by default: secret-shaped strings
are scrubbed from event payloads, and scrubbed events are marked so verification
reports them as *not checked (redacted)* while still verifying their position
and linkage in the chain:

```text
eeee5555  verified   3 event(s), head 61b0e4a7c1d3, content of 1 not checked (redacted)
```

`uta exportdb --no-redact` writes a full unredacted archive for local-only
verification. `uta import` restores the chain verbatim and never recomputes
hashes, preserving the original principal and surface.

## Sessions from Before the Ledger

Sessions recorded by an older `uta` have no chain and report as `unchained`. If
such a session is continued, new events chain starting from that point; the seal
records `ledger_base` (the count of pre-ledger events) so earlier rows cannot be
added or removed unnoticed.

## Limits

- The ledger detects tampering; it does not prevent database edits or encrypt SQLite contents at rest.
- Without an out-of-band head (`--expect`) or Ed25519 public key (`--pub-key`), a chain only detects edits made without rebuilding the chain.
- The chain covers trajectory events and session attribution; subtask rows, blobs, and file checkpoints are not individually chained.
- The principal is declared by the environment, not authenticated by an identity provider.
- Each session has an independent chain; deleting an entire session leaves no trace in other sessions.

## In Telemetry

OTLP trace export (`uta trajectory <session> --format otlp` / `--otel-preset`)
adds the session's ledger state to the root span:

| Attribute | Description |
|---|---|
| `uta.ledger.head` | Head SHA-256 hash of the session's chain |
| `uta.ledger.events` | Number of chained events |
| `uta.surface` | Per-session entry surface (`cli`, `shell`, `mcp`, `acp`, `web`, `ci`) |
| `uta.principal.source` | `env`, `git`, `os`, or `withheld` |
| `uta.principal.id` | Declared principal, **only** when set via `UTA_PRINCIPAL` |

See [`docs/otel-export.md`](otel-export.md).
