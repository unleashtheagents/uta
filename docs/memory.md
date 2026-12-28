# Institutional Memory, Universal Embeddings & Skill Crystallization

`uta` maintains a bi-temporal institutional memory store (`institutional_facts`
in SQLite) alongside a hybrid FTS5/BM25 + `sqlite-vec` retrieval index,
sleep-time memory dreaming (`uta memory dream`), and verified skill
crystallization (`uta skills crystallize`). Together they turn raw session
trajectories and gate repairs into durable repository knowledge without prompt
bloat or silent drift.

> For active mid-wave worker blackboard tools (`whiteboard_write`,
> `whiteboard_read`, `memory_recall`) and worker-initiated `UTA_REPLAN:` DAG
> expansion, see [`docs/memory-rag.md`](memory-rag.md).

---

## Bi-Temporal Fact Ledger

Every row in `institutional_facts` carries bi-temporal provenance:

| Column | Purpose |
|---|---|
| `valid_from` | Unix nanosecond timestamp when the fact became valid (defaults to `created_at`). |
| `valid_until` | `NULL` while active; stamped when the fact is superseded or forgotten. |
| `superseded_by` | Foreign key to the replacement `institutional_facts(id)` row when superseded. |
| `confidence` | Certainty weight in `(0, 1]` (defaults to `1.0`). |
| `git_commit` | Short or full Git SHA active when the fact was recorded (auto-detected from `HEAD` when unset). |

Outdated facts are **never hard-deleted** by `supersede` or `forget`. Planner
injection (`TopRelevant`), hybrid search (`uta recall`), and `uta memory stats` /
`uta memory list` filter to `valid_until IS NULL` by default so agents only see
current architectural truth, while `--all` (`--include-historical`) and
`--as-of <RFC3339|YYYY-MM-DD>` expose the complete provenance chain and
point-in-time snapshots for audits.

## `uta memory` CLI

```sh
# Inspect active counts by mode (or include superseded/forgotten history with --all)
uta memory stats
uta memory stats --all --json

# List active facts, filter by mode/kind/window, query point-in-time snapshots, or view full history
uta memory list
uta memory list --mode audit --kind lint_rule --since 30d
uta memory list --as-of 2026-12-01
uta memory list --all --json

# Record a fact explicitly (auto-captures git HEAD SHA unless --git-commit is passed)
uta memory add --kind lint_rule --mode dev --tag sqlite,concurrency \
  --body "Close sql.Rows before issuing nested queries on MaxOpenConns(1)"

# Supersede an outdated fact atomically (links old.superseded_by -> new.id)
uta memory supersede 12 "MCP server negotiates 2025-11-25 over stdio and Streamable HTTP"

# Retire a fact without deleting its audit row
uta memory forget 19
```

---

## Hybrid Retrieval (`uta recall`) & FTS5 External-Content Consistency

`uta recall "<query>"` runs Reciprocal Rank Fusion (`k=60`) across two indexes
stored inside the same pure-Go WAL SQLite database (`CGO_ENABLED=0`, zero
external vector DB daemon):

1. **FTS5 / BM25** (`rag_fts` external-content virtual table backed by
   `rag_documents`) — always active with zero external dependencies. FTS5
   operators in user queries are neutralized before querying.
2. **Vector KNN** (`rag_vec` via pure-Go `sqlite-vec`) — active whenever any
   supported embedding backend is configured (see below).

Fused candidates are weighted by `confidence` and a bounded recency
tie-breaker.

### External-content FTS5 consistency (`internal/memory/rag.go`)

Because `rag_fts` is an external-content FTS5 table linked to `rag_documents`,
plain `DELETE FROM rag_documents` calls would leave stale postings in FTS5 that
later reappear whenever SQLite reuses an integer `rowid`. `uta` eliminates both
failure modes:

- **Targeted removal on `supersede` and `forget` (`removeFactFromRAG`)**:
  before deleting each `rag_documents` row referencing `fact:<id>`, `uta` runs
  `INSERT INTO rag_fts(rag_fts, rowid, body) VALUES('delete', ?, ?)` with the
  exact prior `(id, body)` and removes the matching `rag_vec` row, so retired
  facts vanish from BM25 and KNN immediately.
- **Clean full rebuild on `uta recall --reindex` (`Reindex`)**: executes
  `INSERT INTO rag_fts(rag_fts) VALUES('delete-all')` prior to clearing
  `rag_documents` and `rag_vec`, guaranteeing zero ghost tokens when rowids are
  reassigned — and making model/embedder switches safe and idempotent.

```sh
uta recall "rate limiter concurrency invariants" --k 5
uta recall "workspace sandbox rules" --k 10 --format json
uta recall --reindex
```

---

## Universal Embeddings (`internal/memory/embed.go`)

`memory.NewEmbedderFromEnv()` supports four embedding backends out of the box
with zero extra config when a provider key is already in your environment. When
`UTA_EMBEDDER` is unset, `uta` auto-selects in order:
**`GEMINI_API_KEY` → `OPENAI_API_KEY` → `NEBIUS_API_KEY`**, degrading cleanly
to FTS5/BM25-only retrieval if none is set or if an embedding call fails
(embedding is best-effort and never blocks full-text indexing).

| Environment Variable | Backend & Default Model | Notes |
|---|---|---|
| *(auto — `UTA_EMBEDDER` unset)* | Auto-detects `gemini` → `openai` → `nebius`, else FTS5-only | Zero extra setup if any key is configured |
| `UTA_EMBEDDER=gemini` + `GEMINI_API_KEY` | Google Gemini (`gemini-embedding-001`) | Calls `batchEmbedContents` over plain HTTP |
| `UTA_EMBEDDER=openai` + `OPENAI_API_KEY` | OpenAI `/v1/embeddings` (`text-embedding-3-small`) | Override URL with `UTA_EMBED_BASE_URL` for vLLM/OpenRouter/gateways |
| `UTA_EMBEDDER=nebius` + `NEBIUS_API_KEY` | Nebius Token Factory `/v1/embeddings` (`BAAI/bge-en-icl`) | Defaults to `https://api.tokenfactory.nebius.com/v1` |
| `UTA_EMBEDDER=ollama` | Local Ollama `/api/embed` (`nomic-embed-text`) | Honors `OLLAMA_HOST` (default `http://localhost:11434`) |
| `UTA_EMBEDDER=off` (`none`, `disabled`) | Keyword-only (FTS5 / BM25) | Explicitly disables vector embedding calls |
| `UTA_EMBED_MODEL=<id>` | Overrides default model ID | Run `uta recall --reindex` after changing models or vector dimensions |
| `UTA_EMBED_BASE_URL=<url>` | Custom OpenAI-compatible base URL | Applies to `openai` / `nebius` `/v1/embeddings` backends |

---

## Memory Dreaming (`uta memory dream`)

Sleep-time consolidation scans recent sessions, `gate_failed → gate_passed`
repair pairs, and active facts to merge near-duplicates, supersede stale facts,
and surface candidate skills:

```sh
# Preview merges, supersessions, and candidate skills without mutating SQLite
uta memory dream --since 7d --dry-run

# Consolidate using a configured provider (e.g. Nebius compact tier)
uta memory dream --since 7d --worker nebius

# Restrict consolidation to one MissionProfile mode
uta memory dream --since 7d --mode dev

# Run deterministic offline consolidation with zero LLM calls
uta memory dream --since 7d --worker off --json
```

All fact merges, supersessions, and newly distilled `gate_recovery` takeaways
commit in a single SQLite transaction, followed by an automatic RAG index
rebuild.

MissionProfiles can also declare a consolidation cadence in
`.uta/profiles/<mode>.yaml`:

```yaml
name: dev
memory:
  consolidate: true
  top_k: 5
  dream_every: 10
```

---

## Skill Crystallization (`uta skills crystallize`)

`uta skills crystallize` distills verified passing session trajectories into
portable progressive-disclosure `SKILL.md` playbooks discoverable by
`uta skills list`, `uta`'s HTTP/CLI providers, Claude Code, and Google
Antigravity (`agy`):

```sh
# Preview skills and permission rules from the last 7 days of verified runs
uta skills crystallize --since 7d --dry-run

# Crystallize one specific passing session into .uta/skills/<slug>/SKILL.md
uta skills crystallize --from-session latest

# Write into .agents/skills/ or global ~/.uta/skills/ with an explicit slug name
uta skills crystallize --from-session latest --dir .agents/skills --name rate-limit-hardening
uta skills crystallize --from-session 3f9a1c2e --global

# Deterministic offline crystallization with JSON report
uta skills crystallize --from-session latest --worker off --json
```

Safety invariants enforced by `uta skills crystallize`:

- **Verified-only**: Failed runs and sessions with unrecovered `gate_failed`
  events are rejected; multi-session `--since` scans require an explicit
  verification signal (`gate_passed`, `judge_completed`, `reflector_completed`,
  or a passing test/build command).
- **Mandatory Secret Scrubbing**: Both session inputs and final `SKILL.md`
  outputs (including LLM-refined drafts) pass through `internal/redact` before
  any bytes touch disk.
- **Permission Mining**: Repeatedly approved non-read-only tool invocations
  (`hitl_approved` and verified `run_command` / `write_file` / `edit_file`
  calls) are summarized as copy-pasteable `uta permissions allow` suggestions
  for `.uta/permissions.yaml`, excluding already-allowed patterns and
  destructive commands.

### `uta skills crystallize` flags

| Flag | Default | Description |
|---|---|---|
| `--from-session <id>` | — | Crystallize a specific session ID, short prefix, or `latest` (mutually exclusive with explicit `--since`) |
| `--since <window>` | `7d` | Window of recent sessions to inspect when `--from-session` is unset (e.g. `24h`, `7d`) |
| `--dir <path>` | `.uta/skills` | Override parent skills directory (e.g. `.agents/skills`) |
| `--global` | `false` | Write skills to `<UTA_HOME>/skills/<slug>/SKILL.md` instead of the workspace |
| `--name <slug>` | auto | Override generated skill slug name |
| `--worker <provider>` | auto | Provider for LLM skill refinement (or `off` for deterministic mode) |
| `--timeout <dur>` | `5m` | Timeout for the crystallization provider call |
| `--overwrite` | `true` | Overwrite an existing `SKILL.md` if present (`--overwrite=false` refuses overwrite) |
| `--dry-run` | `false` | Preview crystallized skills and permission suggestions without writing files |
| `--json` | `false` | Emit structured JSON |

---

## See also

- [`docs/memory-rag.md`](memory-rag.md) — Active worker blackboard tools (`whiteboard_write`, `whiteboard_read`, `memory_recall`) and mid-wave `UTA_REPLAN:`.
- [`docs/web-dashboard.md`](web-dashboard.md) — `#/memory` browser view for browsing bi-temporal facts, `As-Of` filtering, inline supersede/forget, and whiteboard editing.
- [`docs/steer.md`](steer.md) — `recall "<query>" top K max_age D` and `recall_memory(...)` inside `.steer` programs.
