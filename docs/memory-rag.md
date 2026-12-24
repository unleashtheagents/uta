# Institutional Memory, Active Worker Blackboard & Dynamic DAG Replanning

`uta` compounds knowledge across runs *and* coordinates discoveries mid-wave.
Audit findings, session outcomes, and consolidated architectural facts persist
in the `institutional_facts` SQLite table alongside an append-only inter-agent
`whiteboard` table and a pure-Go hybrid retrieval index inside the exact same
WAL database:

- **FTS5 / BM25** full-text keyword index — always active, zero external
  dependencies.
- **`sqlite-vec` KNN** vector index — active whenever any supported embedding
  backend (Gemini, OpenAI, Nebius Token Factory, local Ollama, or custom
  OpenAI-compatible `/v1/embeddings`) is available. Pure Go (`CGO_ENABLED=0`),
  no external vector DB daemon.

Keyword and semantic hits fuse via Reciprocal Rank Fusion (RRF, $k=60$).

## Searching & hybrid injection

```sh
uta recall "rate limiter concurrency invariants"
uta recall "workspace sandbox rules" --k 10 --format json
```

Where institutional memory flows automatically:

1. **DAG & Scout Planners** — when a MissionProfile enables memory
   (`memory.top_k > 0`, enabled by default in `dev`, `ops`, and `research`
   embedded profiles), `Supervisor` injects the top hybrid-retrieved facts into
   the planning prompt.
2. **Direct-Mode Turns (`uta run --direct` & `uta shell --direct`)** — direct
   worker turns bypass the planner and now receive relevant institutional memory
   and active whiteboard notes directly.
3. **`.steer` Missions (`recall_memory`)** — `.steer` programs can query hybrid
   institutional memory as a first-class deterministic expression:
   `let prior = recall_memory("auth token invariants")`.
4. **Active Parallel Worker Loops (`memory_recall`, `whiteboard_read`, `whiteboard_write`)** —
   workers running on the built-in agentic tool loop (`nebius` and
   OpenAI-compatible `kind: openai` endpoints) can query institutional memory
   and read/write shared blackboard discoveries dynamically mid-subtask (see
   below).

## Active Worker Blackboard Tools & Mid-Wave `UTA_REPLAN:`

Static prompt injection at planning time is not enough when parallel workers
discover new invariants mid-wave (for example, Worker A discovering that auth
tokens use PASETO v4 rather than JWT while Worker B is authoring integration
tests). `uta` closes inter-agent misalignment via two runtime mechanisms:

### 1. Built-In Worker Blackboard & Memory Recall Tools

Every worker turn in the built-in HTTP tool loop receives three stigmergic
coordination tools alongside file, search, web, and command tools (opt out via
`UTA_NEBIUS_BLACKBOARD=0` or `UTA_<PROVIDER>_BLACKBOARD=0`; `RolePlanner`
retains zero mutation tools and `--scout` retains strictly read-only repository
exploration tools):

| Worker Tool | Arguments | Behavior |
|---|---|---|
| `whiteboard_write` | `{"key": "<topic>", "value": "<note or JSON>"}` | Appends a timestamped discovery to the shared SQLite `whiteboard` table (automatically JSON-normalizing plain-text values so `whiteboard.Store`'s `json.Valid` invariant always holds, with an in-process workdir fallback when running in ephemeral directories without `.uta/state`), immediately visible to sibling workers and downstream waves. |
| `whiteboard_read` | `{"key": "<topic>"}` *(optional `key`)* | Returns the latest value for `key`, or lists the 20 newest distinct blackboard entries when `key` is omitted. Read-only under default policy. |
| `memory_recall` | `{"query": "<search query>"}` | Runs hybrid FTS5/BM25 + `sqlite-vec` KNN retrieval (`SearchHybrid` + `TopRelevant`) against `institutional_facts` mid-turn. Read-only under default policy. |

External CLI agents connected over stdio or Streamable HTTP MCP (`/mcp`) share
the exact same SQLite blackboard via `uta_whiteboard_set`,
`uta_whiteboard_get`, and `uta_whiteboard_list`.

### 2. Worker-Initiated Mid-Wave Dynamic DAG Expansion (`UTA_REPLAN:`)

When a subtask finishes scouting or hits an unexpected architectural boundary
during `runDAG`, it can request dynamic downstream subtasks by emitting a
`UTA_REPLAN:` JSON directive in its output (either single-line or inside a
fenced `json` block):

```text
UTA_REPLAN: {"add": [
  {"id": "migrate-paseto", "title": "Update token verifier", "prompt": "Migrate pkg/auth verifier to PASETO v4", "worker": "claude"},
  {"id": "paseto-tests", "title": "Add PASETO boundary tests", "prompt": "Add unit tests in pkg/auth", "needs": ["migrate-paseto"], "worker": "nebius"}
]}
```

`Supervisor` enforces strict termination and safety invariants on every dynamic
replan:

- **Bounded expansion:** capped by the session's `MaxSubtasks` limit (default
  `12`) and at most **one** replan expansion per parent subtask, making
  infinite replanning loops impossible.
- **Collision-free acyclic graph:** omitted IDs auto-assign `<parent>.r1`,
  `<parent>.r2`, … while explicit duplicate IDs, invalid references, or cycles
  are atomically rejected via `validateDAG`, and every dynamically added subtask
  is anchored to depend on at least its parent subtask ID (`needs`).
- **Tamper-evident audit trail:** emits a `plan_proposed` ledger event tagged
  with `"source": "dynamic-replan"` and `"parent_spec_id"` before scheduling the
  new wave ahead of final synthesis.

## Universal Embedder Configuration

When `UTA_EMBEDDER` is unset, `uta` automatically enables vector RAG using the
first configured credential in order: **`GEMINI_API_KEY` $\rightarrow$
`OPENAI_API_KEY` $\rightarrow$ `NEBIUS_API_KEY`**, degrading gracefully to
FTS5/BM25 keyword retrieval if none is set or if an endpoint is unreachable.

| Environment Variable | Backend & Default Model | Notes |
|---|---|---|
| *(auto — `UTA_EMBEDDER` unset)* | Auto-detects `gemini` $\rightarrow$ `openai` $\rightarrow$ `nebius`, else FTS5-only | Zero extra setup if any of those keys is configured |
| `GEMINI_API_KEY=...` (`UTA_EMBEDDER=gemini`) | Google Gemini `gemini-embedding-001` | Batch HTTP embedding endpoint |
| `OPENAI_API_KEY=...` (`UTA_EMBEDDER=openai`) | OpenAI `/v1/embeddings` (`text-embedding-3-small`) | Override endpoint via `UTA_EMBED_BASE_URL` |
| `NEBIUS_API_KEY=...` (`UTA_EMBEDDER=nebius`) | Nebius Token Factory `/v1/embeddings` (`BAAI/bge-en-icl`) | Uses `https://api.tokenfactory.nebius.com/v1` |
| `UTA_EMBEDDER=ollama` | Local Ollama `/api/embed` (`nomic-embed-text`) | Honors `OLLAMA_HOST` (default `http://localhost:11434`) |
| `UTA_EMBEDDER=off` | Keyword-only (FTS5 / BM25) | Explicitly disables vector calls |
| `UTA_EMBED_MODEL=<id>` | Custom model ID | Overrides default embedding model for the active backend |
| `UTA_EMBED_BASE_URL=<url>` | Custom `/v1` base URL | Point `UTA_EMBEDDER=openai` at vLLM, OpenRouter, or a corporate gateway |

## Offline Memory Consolidation ("Dreaming") & Stats

Over dozens of autonomous sessions, raw outcome facts can accumulate
near-duplicates. `uta memory dream` runs an offline consolidation pass over
`institutional_facts`, merging near-duplicate facts within the same kind into
the newest canonical entry (preserving the union of all tags) and pruning
redundant rows:

```sh
uta memory stats                 # fact counts grouped by source MissionProfile mode
uta memory dream --dry-run       # preview how many duplicate facts would merge
uta memory dream                 # consolidate and prune redundant facts in SQLite
```

## Reindexing & Skill Crystallization

```sh
# Rebuild the FTS5 + sqlite-vec retrieval index (e.g. after switching embedding models)
uta recall --reindex

# Distill a completed verified trajectory into a portable .agents/skills/<slug>/SKILL.md playbook
uta skills crystallize latest

# Export a completed session into a secret-redacted YAML regression eval case
uta eval export latest -o evals.yaml

# Run GEPA reflective trajectory optimization over recorded failures & evals
uta optimize --mode dev -f evals.yaml --dry-run
```

See [`optimize-and-issues.md`](optimize-and-issues.md) for the full
`uta optimize` Pareto profile evolution guide.
