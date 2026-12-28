# OpenTelemetry Trace Export (`uta trajectory --format otlp`)

Every `uta` run is recorded as a SQLite trajectory. `uta trajectory --format otlp`
(or `--otel-preset <backend>`) renders any session as an OpenTelemetry trace
(OTLP/JSON, following the [OpenTelemetry GenAI semantic conventions](https://opentelemetry.io/docs/specs/semconv/gen-ai/))
so you can inspect multi-agent DAGs, token/USD attribution, tool calls, gates,
and ledger heads in Langfuse, Braintrust, Arize AX / Phoenix, Jaeger, Grafana
Tempo, or any OTLP/HTTP collector.

## Usage

```sh
# Render OTLP/JSON to stdout or a file
uta trajectory <session-id> --format otlp > trace.json

# Push directly to any OTLP/HTTP collector (base URL or full /v1/traces URL)
uta trajectory <session-id> --format otlp --otlp-endpoint http://localhost:4318

# Push using a named observability preset (--otel-preset implies --format otlp)
uta trajectory latest --otel-preset langfuse
uta trajectory latest --otel-preset braintrust
uta trajectory latest --otel-preset arize
uta trajectory latest --otel-preset otlp

# Override the destination URL while keeping the preset's auth headers
uta trajectory latest --otel-preset braintrust --otlp-endpoint http://localhost:4318
```

When `--otel-preset` is supplied and `--format` is omitted, `uta` automatically
selects `--format otlp` (passing a non-`otlp` format such as `--format json`
with `--otel-preset` returns an error). When `--otlp-endpoint` is given
alongside `--otel-preset`, it overrides the preset's endpoint URL while
retaining the preset's resolved authentication headers.

## Built-in Observability Presets (`--otel-preset`)

Credentials are read strictly from environment variables and never hardcoded or
accepted via CLI flags. Missing credentials for authenticated presets fail fast
with an actionable error listing the required environment variables.

| Preset | Default Endpoint | Auth / Extra Headers | Environment Variables |
|---|---|---|---|
| `langfuse` | `https://cloud.langfuse.com/api/public/otel/v1/traces` | `Authorization: Basic base64(pub:sec)` | `LANGFUSE_PUBLIC_KEY` *(required)*, `LANGFUSE_SECRET_KEY` *(required)*, `LANGFUSE_BASE_URL` *(optional; self-hosted or regional host)* |
| `braintrust` | `https://api.braintrust.dev/otel/v1/traces` | `Authorization: Bearer <key>`, optional `x-bt-parent` | `BRAINTRUST_API_KEY` *(required)*, `BRAINTRUST_API_URL` *(optional)*, `BRAINTRUST_PARENT` *(optional, e.g. `project_name:uta` or `project_id:<id>`)* |
| `arize` | `https://otlp.arize.com/v1/traces` (Arize AX) or `http://localhost:6006/v1/traces` (Phoenix) | `Authorization: Bearer <PHOENIX_API_KEY>` when Phoenix key is set; otherwise `api_key: <ARIZE_API_KEY>` + optional `arize-space-id` | `ARIZE_API_KEY` or `PHOENIX_API_KEY` *(at least one required)*, `ARIZE_SPACE_ID` *(optional, Arize AX)*, `PHOENIX_COLLECTOR_ENDPOINT` *(optional override)* |
| `otlp` | `http://localhost:4318/v1/traces` | Parsed from comma-separated `key=value` header list | `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` *(posted verbatim, takes precedence)*, `OTEL_EXPORTER_OTLP_ENDPOINT` *(appends `/v1/traces`)*, `OTEL_EXPORTER_OTLP_HEADERS` *(optional)* |

### Preset examples

```sh
# Langfuse Cloud (or self-hosted via LANGFUSE_BASE_URL)
export LANGFUSE_PUBLIC_KEY="pk-lf-..."
export LANGFUSE_SECRET_KEY="sk-lf-..."
uta trajectory latest --otel-preset langfuse

# Braintrust
export BRAINTRUST_API_KEY="sk-bt-..."
export BRAINTRUST_PARENT="project_name:uta"
uta trajectory latest --otel-preset braintrust

# Arize Phoenix (local or cloud)
export PHOENIX_API_KEY="..."
export PHOENIX_COLLECTOR_ENDPOINT="http://localhost:6006"
uta trajectory latest --otel-preset arize

# Generic OTLP/HTTP collector via standard OpenTelemetry env vars
export OTEL_EXPORTER_OTLP_ENDPOINT="http://localhost:4318"
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer my-token,x-tenant=platform"
uta trajectory latest --otel-preset otlp
```

## Span Model

```text
invoke_agent uta                 root span — the whole session (service.name="uta")
├─ plan                          planner window (gen_ai.operation.name="plan")
├─ subtask <title>               one per dispatched subtask (gen_ai.operation.name="execute_task")
│    · gen_ai.agent.name         worker provider (claude, agy, codex, gemini, nebius, …)
│    · uta.subtask.id / status / error_kind
│    · gen_ai.usage.input_tokens / output_tokens
│    · uta.usage.usd_cents
│    · span events: subtask_tool_call, subtask_tool_result, gate_started,
│                   gate_passed, gate_failed, capability_gate_denied,
│                   budget_warning, hitl_requested, hitl_approved, hitl_denied
└─ synthesis                     synthesis window (gen_ai.operation.name="synthesize")
```

Status mapping:

- `completed`, `done`, `ok` → OTLP `OK`
- `failed`, `cancelled`, `budget_exhausted` → OTLP `ERROR` (with subtask error text as status message)
- running / other statuses → OTLP `UNSET`

## Ledger Head & Attribution Attributes

The root `invoke_agent uta` span attaches the session's ledger state so an
external observability backend doubles as an off-machine witness for the
session's tamper-evident SHA-256 hash chain:

| Span Attribute | Description |
|---|---|
| `uta.session.id` / `goal` / `status` / `worker` / `mode` | Core session metadata |
| `uta.ledger.head` | Final SHA-256 head hash of the session's event chain |
| `uta.ledger.events` | Number of hash-chained events in the session |
| `uta.surface` | Per-session entry surface (`cli`, `shell`, `mcp`, `acp`, `web`, `ci`) |
| `uta.principal.source` | Where the principal declaration came from (`env`, `git`, `os`, `withheld`) |
| `uta.principal.id` | Declared principal identity — **emitted only when set via `UTA_PRINCIPAL`** (a local `git config user.email` stays on the machine) |

Check the local SQLite ledger against the head recorded in your telemetry
backend at any time:

```sh
uta ledger verify <session> --expect <uta.ledger.head>
```

See [`docs/ledger.md`](ledger.md) for hash chains, Ed25519 detached signatures,
and compliance evidence packs.

## Deterministic Trace & Span IDs

Trace IDs and span IDs are deterministically derived (SHA-256) from session and
subtask IDs. Re-exporting the same session produces identical IDs so collectors
deduplicate or update the trace rather than creating duplicates.

## Quick Local Viewer (Jaeger)

```sh
docker run --rm -p 16686:16686 -p 4318:4318 jaegertracing/all-in-one
uta trajectory latest --format otlp --otlp-endpoint http://localhost:4318
open http://localhost:16686   # service "uta"
```
