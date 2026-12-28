# OpenTelemetry Trace Export (`uta trajectory --format otlp`) & Live Async Streaming (`UTA_OTEL_PRESET`)

Every `uta` run is recorded as a SQLite trajectory. You can export OpenTelemetry
traces (OTLP/JSON, carrying both [OpenTelemetry GenAI semantic conventions](https://opentelemetry.io/docs/specs/semconv/gen-ai/)
and **OpenInference** `AGENT` / `LLM` / `TOOL` child spans) in two ways:

1. **On-demand retrospective export** — `uta trajectory <id> --format otlp` or
   `--otel-preset <backend>` pushes any recorded session cleanly after the fact.
2. **Live asynchronous OTLP streaming** — set `UTA_OTEL_PRESET=<backend>` (or
   `OTEL_EXPORTER_OTLP_ENDPOINT`) in your environment to stream spans live in
   non-blocking bounded batches from `trajectory.Bus` during CLI runs and
   `uta serve --web` into Langfuse, Braintrust, Arize AX / Phoenix, Jaeger,
   Grafana Tempo, or any OTLP/HTTP collector.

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

## Live Async OTLP Streaming (`UTA_OTEL_PRESET`)

Set `UTA_OTEL_PRESET` (`langfuse`, `braintrust`, `arize`, or `otlp`) — or set
standard `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` —
to attach `otel.StreamExporter` automatically to `trajectory.Bus` during CLI
runs and `uta serve --web`:

```sh
# Stream live OpenInference + OTel GenAI child spans to Langfuse during every run
export UTA_OTEL_PRESET=langfuse
export LANGFUSE_PUBLIC_KEY="pk-lf-..."
export LANGFUSE_SECRET_KEY="sk-lf-..."
uta run -g "audit auth middleware and add tests" --worker claude

# Or stream to any local OTLP/HTTP collector (Jaeger, Phoenix, OTel Collector)
export OTEL_EXPORTER_OTLP_ENDPOINT="http://localhost:4318"
uta run -g "summarize repository layout"
```

Runtime behavior (`internal/otel/stream.go`):

- **Zero overhead when unset:** When neither `UTA_OTEL_PRESET` nor
  `OTEL_EXPORTER_OTLP(_TRACES)_ENDPOINT` is set, `StartStreamExporterFromEnv`
  returns `(nil, nil)` and spawns zero goroutines.
- **Non-blocking & bounded:** Subscribes to `trajectory.Bus` with a 512-event
  buffer and a 1,024-span outbound queue (dropping non-blockingly under
  collector backpressure rather than stalling agent turns), flushing batches of
  up to 64 spans every 2 seconds (`10s` per-POST HTTP timeout).
- **Clean shutdown drain:** On run exit or server shutdown, `Close(ctx)` drains
  buffered events, finalizes open spans, and flushes the final OTLP/JSON batch
  before `bus.Shutdown()`.

## Span Model (OTel GenAI + OpenInference Child Spans)

Both retrospective export (`BuildTrace`) and live streaming (`StreamExporter`)
emit hierarchical spans carrying `openinference.span.kind` (`AGENT`, `LLM`,
`TOOL`) alongside OTel GenAI attributes, with every error, tool parameter, and
tool outcome scrubbed through `internal/redact`:

```text
invoke_agent uta                 root AGENT span (openinference.span.kind="AGENT", service.name="uta")
├─ plan                          LLM span (openinference.span.kind="LLM", gen_ai.operation.name="plan")
│    · llm.model_name, gen_ai.request.model, uta.ledger.head
├─ subtask <title>               AGENT span per dispatched subtask ("TOOL" for tool: workers)
│   │  · gen_ai.agent.name, uta.subtask.id / status / error_kind
│   │  · gen_ai.usage.{input,output}_tokens, uta.usage.usd_cents, uta.usage.cost_usd, llm.cost.total
│   ├─ llm <model>               per-LLM-call child span (openinference.span.kind="LLM")
│   │    · llm.model_name, gen_ai.request.model / gen_ai.response.model
│   │    · llm.token_count.{prompt,completion,total}, gen_ai.usage.{input,output}_tokens
│   │    · uta.usage.cost_usd, llm.cost.total, uta.ledger.head
│   ├─ tool <name>               per-tool-call child span (openinference.span.kind="TOOL")
│   │    · tool.name, gen_ai.tool.name, gen_ai.tool.call.id
│   │    · tool.parameters, uta.tool.outcome, uta.tool.error (internal/redact scrubbed)
│   │    · uta.ledger.head
│   └─ span events: subtask_tool_call, subtask_tool_result, gate_started,
│                   gate_passed, gate_failed, capability_gate_denied,
│                   budget_warning, hitl_requested, hitl_approved, hitl_denied
└─ synthesis                     LLM span (openinference.span.kind="LLM", gen_ai.operation.name="synthesize")
     · llm.model_name, gen_ai.request.model, uta.ledger.head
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
