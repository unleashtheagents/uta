# The ledger

uta records every event of a run in SQLite: prompts, tool calls, gate
results, approvals, token counts. The ledger makes that record
tamper-evident. Each event carries the SHA-256 hash of the event before it,
and the first event of a session is chained to who started the session and
how. If an event is later edited, removed, inserted or reordered, the chain
no longer holds, and `uta ledger verify` says where.

```sh
uta run -g "bump the version and update the changelog" --worker claude
uta ledger verify latest
# 3f9a1c2e  verified   212 event(s), head 8d41c07be2a9
```

Nothing has to be switched on. Every session created by a uta that has the
ledger is chained from its first event.

## What is chained

- **Each event**: its session, subtask, position, sequence number,
  timestamp, kind and payload, together with the hash of the event before
  it. The payload is hashed in a canonical form, so whitespace, key order
  and the choice of string escapes do not matter; any change of content
  does.
- **The session's seal**: the session id, its start time, the principal and
  the surface (below). The first event is chained to the seal, so the
  attribution of a session cannot be rewritten without breaking the chain.
- **The head**: the hash of the last event. The session row stores it with
  the number of chained events, so events cannot be dropped from the end
  unnoticed.

## Checking

```sh
uta ledger verify <session>      # an id, a unique prefix, or "latest"
uta ledger verify --all          # every session in this database
uta ledger verify --file run.json   # an export file; no database needed
uta ledger verify <session> --json
```

One line per session:

| Result | Meaning |
|---|---|
| `verified` | Every chained event is intact and in place. |
| `unchained` | The session was recorded before the ledger existed. Nothing can be said about it. |
| `BROKEN` | At least one problem; each is listed with the event it was found at. |

The exit status is 1 when any session is broken.

```
bbbb2222  BROKEN     2 problem(s) in 4 event(s)
    event 2 (seq 2, subtask_stdout): the event's content does not match its hash: it was changed after it was recorded
    event 5 (seq 5, subtask_stdout): 1 event(s) are missing between positions 3 and 5
```

What the problems mean:

| Problem | What happened |
|---|---|
| content does not match its hash | The event was changed after it was recorded. |
| N event(s) are missing between positions | Events were deleted from the middle. |
| N event(s) are missing from the end | Events were deleted from the end. |
| does not follow the one before it | An event was replaced by another one. |
| two events claim position N | An event was inserted. |
| N event(s) carry no hash | Events were added by something other than uta. |
| not chained to this session's seal | The recorded principal, surface or start time was changed. |

## Who a session is attributed to

When a session is created, uta records the *principal*: the person or
service that started it. It takes the first of these that answers:

1. `UTA_PRINCIPAL`, when set. Use it for services and CI
   (`UTA_PRINCIPAL=release-bot`, or the actor variable of your CI system).
2. The e-mail address git is configured with in the working directory.
3. The operating-system user and host name.

It also records the *surface*: `cli`, `shell`, `mcp` (`uta serve --mcp`),
`web` (`uta serve --web`), or `ci` when the `CI` variable is set.

```sh
uta ledger head latest
# session    3f9a1c2e-...
# head       8d41c07be2a9...
# events     212
# principal  dev@example.com (declared by git)
# surface    cli
```

The principal is a declaration, not a proof. uta records what the
environment says and where it read it; it does not authenticate anyone.

To record no principal, set the variable to the empty string
(`export UTA_PRINCIPAL=`). The session is then marked `withheld`.

## Keeping the head somewhere else

A hash chain that lives on the same disk as the data it protects has a
limit you should know: someone who can write to the database can change an
event and then recompute every hash after it. The result is a chain that
verifies.

What they cannot do is make the rebuilt chain end in the old head. So keep
the head of a run outside the machine, and check against it:

```sh
uta ledger head latest --json            # store the "head" value
uta ledger verify <session> --expect 8d41c07be2a9...
```

Places that work: a ticket, a commit message, a CI log, a telemetry
backend. `uta trajectory <session> --format otlp` puts the head on the
session span as `uta.ledger.head` (with `uta.ledger.events`), so a
collector that received the trace is such a record.

## Exports and imports

`uta exportdb` writes the chain into the file, and `uta ledger verify
--file` checks it without a database.

Exports are redacted by default: secret-shaped strings are scrubbed from
payloads. A scrubbed event no longer matches its hash. The export marks
those events, and verification reports them as *not checked* instead of
changed, while still verifying their place in the chain:

```
eeee5555  verified   3 event(s), head 61b0e4a7c1d3, content of 1 not checked (redacted)
```

`uta exportdb --no-redact` writes a file that verifies in full.

`uta import` restores the chain exactly as recorded and never recomputes
it, so importing cannot make an edited event look genuine. An imported
session keeps the principal it was recorded with.

## Sessions from before the ledger

Sessions recorded by an older uta have no chain and are reported as
`unchained`. If such a session is continued (for example with `uta shell
--session`), new events are chained from that point. The seal then holds
the number of earlier events, so they cannot be removed or added to
unnoticed, although their content is not protected.

## Limits

- The ledger detects changes. It does not prevent them, and it does not
  encrypt anything.
- Without a head kept elsewhere, it detects edits by someone who did not
  rebuild the chain. With one, it also detects a rebuilt chain.
- It covers trajectory events and the session's attribution. Subtask rows,
  blobs (full prompts and raw outputs) and file checkpoints are not chained.
- The principal is declared by the environment, not verified.
- The chain is per session. Deleting a whole session leaves no trace in the
  other sessions.

## In telemetry

The OTLP export adds to the session span:

| Attribute | |
|---|---|
| `uta.ledger.head` | Head hash of the session's chain. |
| `uta.ledger.events` | Number of chained events. |
| `uta.surface` | How the session was started. |
| `uta.principal.source` | `env`, `git`, `os` or `withheld`. |
| `uta.principal.id` | The principal, **only** when it was declared with `UTA_PRINCIPAL`. An address uta merely found in the git configuration stays on the machine. |
