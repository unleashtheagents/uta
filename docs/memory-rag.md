# Institutional Memory, Universal Vector RAG & Memory Dreaming

`uta` compounds knowledge across runs. Audit findings, session outcomes, and
consolidated architectural facts persist in the `institutional_facts` SQLite
table alongside a pure-Go hybrid retrieval index inside the exact same WAL
database:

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
```
