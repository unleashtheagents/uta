# Local Privacy Shield (`uta privacy` & `--privacy-shield`)

`uta`'s **Local Privacy Shield** is a reversible, wire-boundary local anonymizer
that keeps sensitive customer names, emails, internal hostnames, RFC 1918 IPs,
proprietary project terms, and credentials off cloud model APIs while keeping
your local repository, git history, tool calls, and rendered answers 100%
unmasked.

1. **Two-stage hybrid span-only anonymization (`internal/privacy`)** — Stage 1
   scrubs hard secrets **one-way** and deterministically detects validated PII,
   internal hostnames, private IPv4 addresses, and `.uta/privacy.yaml` custom
   terms; Stage 2 runs a local Small Language Model (SLM) returning strict
   JSON-schema entity spans verified verbatim against the source text so the
   local model **never rewrites code, diffs, or prose**.
2. **Salted, syntax-safe per-session vault (`__UTA_<4HEX>_<CATEGORY>_<N>__`)**
   — append-only deterministic token assignment preserves cloud prompt-cache
   prefixes across multi-turn conversations, restores streamed SSE deltas
   across arbitrary chunk splits with a bounded holdback buffer, restores
   JSON-escaped tool arguments before local tool execution, detects placeholder
   drift, and logs **only** zero-leak per-category counts.
3. **SHA-256-pinned Hugging Face auto-downloader & local runtimes** — downloads
   permissive-licensed (Apache-2.0 / MIT) GGUF models pinned by exact 40-hex
   commit SHA and LFS SHA-256 (`302`-aware `X-Linked-Etag` probe, CDN
   auth-header stripping, HTTP `Range` resume, `UTA_OFFLINE=1`), imports blobs
   directly into local **Ollama** (`/api/blobs` + `/api/create`), or launches a
   managed loopback **`llama-server`** sidecar.
4. **Loopback vendor proxy & fail-closed external CLI guard** — masks built-in
   cloud API providers (`openai`, `anthropic`, `openrouter`, `nebius`, `groq`)
   at the HTTP wire boundary, proxies API-key external coding CLIs (`claude`,
   `codex`, `gemini`) over a nonce-prefixed `127.0.0.1` reverse proxy, and
   **fails closed** on OAuth/subscription or proprietary-transport CLIs (`agy`,
   OAuth `claude`, ChatGPT OAuth `codex`, OAuth `gemini`).

---

## Quick Start

```sh
# 1. Inspect the 4 curated Apache-2.0 / MIT Hugging Face presets and local verification status
uta privacy models
uta privacy models --json

# 2. Download, SHA-256-verify, and configure the default local SLM preset (osmosis-0.6b, 396.7 MB)
uta privacy setup --model osmosis-0.6b --yes

# 3. Inspect active .uta/privacy.yaml settings, Ollama / llama-server readiness, and cached models
uta privacy status
uta privacy status --json

# 4. Run a 100% local dry-run anonymize -> restore round-trip (zero cloud calls)
uta privacy test --text "Contact Alice Rivera at alice@acme.internal (10.24.8.15)" --mode deterministic
uta privacy test --mode hybrid --json

# 5. Run a governed mission with the Local Privacy Shield active
uta run -g "audit auth middleware for race conditions" --privacy-shield deterministic -y
uta run -g "refactor billing service and add tests" --privacy-shield hybrid -y
uta run -g "refactor billing service and add tests" --privacy-shield hybrid --privacy-auto-download -y
```

> You can also inspect status, download curated SHA-256-verified models with an
> explicit confirmation modal, run interactive side-by-side dry-run masking
> tests, and select `privacy_shield` on new runs inside the Web Control Plane
> (`#/providers` and **`[+ New Run]`**). See
> [`docs/web-dashboard.md`](web-dashboard.md).

---

## 1. Two-Stage Hybrid Span-Only Architecture

`Shield.Anonymize` (`internal/privacy/extractor.go`) never asks a local model to
paraphrase or rewrite your prompt. Every replacement is computed in Go from
verified byte spans and merged deterministically before hitting the vault.

```text
Local prompt / tool output (100% unmasked on disk & in local chat history)
   │
   ├─► Stage 1a: Hard Secrets (one-way via internal/redact.String)
   │     API keys, bearer tokens, private keys -> [REDACTED:...] (NEVER vaulted, NEVER restored)
   │
   ├─► Stage 1b: Deterministic Span Extractor (sub-millisecond, zero model required)
   │     • Validated PII (internal/redact.ScanPII): emails (excluding URI user@host),
   │       Luhn-validated credit cards, SSA-validated US SSNs, E.164 / US phone numbers
   │     • Internal hostnames: *.internal, *.local, *.corp, *.lan
   │     • RFC 1918 private IPv4: 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 (excludes 127.0.0.1)
   │     • Custom literal (`value:`) & regex (`pattern:`) terms from .uta/privacy.yaml
   │
   ├─► Stage 2 (hybrid mode only): Local SLM JSON-Schema Span Extractor
   │     • Bounded 4 KiB UTF-8/newline-safe chunks -> local /v1/chat/completions
   │     • Strict `json_schema` output (`PERSON|ORG|EMAIL|HOST|PROJECT|ID`), `temperature: 0`
   │     • Exact-substring + boundary + keyword-blocklist verification in Go
   │     • Fail-closed default (`ErrLocalExtractorUnavailable`) if local SLM fails
   │
   └─► Priority Span Resolution (`ResolveSpans`) -> Per-Session Salted Vault
         SECRET (100) > EMAIL (90) > HOST/IP (80) > PHONE/SSN/CC (70) > CUSTOM (60) > ENTITY (50)
```

### Stage 1: Deterministic Extraction (`--privacy-shield deterministic`)

Works out of the box with zero downloaded weights and sub-millisecond latency:

- **One-way hard-secret scrubbing (`preserve_secrets_one_way: true`, default):**
  Runs `internal/redact.String` first so real credentials, private keys, and API
  tokens are scrubbed permanently (`[REDACTED:...]`), recorded under category
  `SECRET_ONEWAY`, and **never** placed in the reversible session vault.
- **Validated PII (`internal/redact.ScanPII`):**
  - `EMAIL`: standard email addresses, explicitly excluding URI authorities such
    as `postgres://alice@db.internal:5432/app`.
  - `CREDIT_CARD`: 13–19 digit card numbers passing strict **Luhn** checksum
    validation.
  - `SSN`: `NNN-NN-NNNN` US Social Security Numbers passing **SSA** prefix rules
    (rejecting area `000`, `666`, `900–999`, group `00`, and serial `0000`).
  - `PHONE`: E.164, international formatted, parenthesized US, and
    consistent-separator US phone numbers (rejecting version-like dot tuples).
- **Internal infrastructure:**
  - `HOST`: internal domains ending in `.internal`, `.local`, `.corp`, or `.lan`
    with identifier-boundary checks.
  - `IP`: RFC 1918 private IPv4 addresses (`10/8`, `172.16/12`, `192.168/16`),
    explicitly excluding loopback (`127.0.0.1`) so local URLs stay untouched.
- **Custom terms (`custom_terms` in `.uta/privacy.yaml`):**
  - Literal matches (`value:`, case-insensitive with alphanumeric word-boundary
    checks) and Go RE2 regular expressions (`pattern:`, capped at 1,024 bytes)
    mapped to any sanitized uppercase category label (`type:`, max 24 chars,
    default `CUSTOM`).
- **Overlap resolution (`ResolveSpans`):** Existing `[REDACTED:...]` markers and
  already-issued `__UTA_...__` tokens are protected from double-masking.
  Overlapping spans resolve by priority tier (`SECRET > EMAIL > HOST/IP >
  PHONE/SSN/CREDIT_CARD > CUSTOM > ORG/PERSON/PROJECT/ID`), picking the longest
  span on equal priority.

### Stage 2: Local SLM Span Extraction (`--privacy-shield hybrid`)

Adds local semantic NER for organization names, people, internal projects, and
unstructured identifiers without ever risking code corruption:

- **Chunked structured JSON extraction:** Splits input into UTF-8- and
  newline-safe chunks up to `4,096` bytes (`4 KiB`) and queries the local
  OpenAI-compatible `/v1/chat/completions` endpoint with `temperature: 0`,
  `stream: false`, and strict `response_format` (`type: "json_schema"`,
  `name: "privacy_entities"`, `strict: true`) restricted to `PERSON`, `ORG`,
  `EMAIL`, `HOST`, `PROJECT`, and `ID`.
- **Reasoning suppression:** When `disable_thinking` is active (e.g., `qwen3-*`
  presets), `LocalSLMExtractor` sends `"think": false` plus a `/no_think` system
  directive and strips any leaked `<think>...</think>` blocks or Markdown code
  fences before JSON decoding.
- **Anti-hallucination exact-substring guard:** Every entity returned by the
  SLM is verified in Go before creating a `Span`:
  - Must appear verbatim in the source chunk with valid alphanumeric boundaries.
  - Must be at least 2 runes long, contain at least one letter or digit, and
    never reference `[REDACTED:` or `__UTA_`.
  - Must not appear in the built-in programming keyword / stdlib blocklist
    (`if`, `func`, `struct`, `return`, `err`, `ctx`, `json`, `localhost`, `sql`,
    `main`, etc.).
  - Any paraphrased, truncated, or hallucinated entity is dropped silently; code
    syntax and unified diffs remain byte-exact.
- **Fail-closed default (`fail_closed: true`):** If the local SLM endpoint is
  unreachable, times out (`15s` default), returns a non-2xx HTTP status, or
  produces invalid JSON, `Shield.Anonymize` returns
  `ErrLocalExtractorUnavailable` and aborts the outbound cloud call rather than
  silently leaking entities. Set `fail_closed: false` in `privacy.yaml` only if
  you explicitly want graceful degradation to Stage 1 deterministic mode with a
  warning.

---

## 2. Salted Vault, Prompt-Cache Stability, Streaming & Tool Restoration

### Syntax-Safe Salted Placeholders

Every session generates a cryptographically random 2-byte (`4` uppercase hex)
salt via `crypto/rand`, producing identifier-safe placeholders of the form:

```text
__UTA_<4HEX>_<CATEGORY>_<N>__
# Examples:
__UTA_7F3A_EMAIL_1__
__UTA_7F3A_ORG_2__
__UTA_7F3A_HOST_1__
```

- **Prompt-cache prefix stability:** Vault mappings are **append-only and
  deterministic** within a session — the same raw string always receives the
  same placeholder across all turns, and already-issued tokens pass through
  unchanged. Cloud providers' prefix prompt caches stay warm across long
  multi-turn sessions.
- **Unmasked local history:** For built-in OpenAI-compatible HTTP providers
  (`internal/provider/builtin/nebius.go`, `nebius_history.go`), `uta` keeps
  local conversation history 100% unmasked on disk and in memory, cloning
  `chatReq.Messages` right before `json.Marshal` onto the wire (and similarly in
  `compactHistory`). Local providers (`ollama`, `lmstudio`) automatically skip
  cloud wire masking because traffic never leaves the host.
- **Vault persistence & memory zeroization:**
  - `vault_mode: ephemeral` *(default)* keeps mappings strictly in RAM and
    explicitly `clear()`s every backing `[]byte` value buffer and map inside
    `SessionVault.Close()`.
  - `vault_mode: persisted` writes atomic `0600` JSON under
    `<utaHome>/vault/<sha256(sessionID)>.json` (directory `0700`) so resumed
    sessions (`uta run --resume-session <id>`) reload the exact salt and
    append-only mappings, then still zeroizes RAM on `Close()`.

### Streaming SSE Holdback Buffer (`StreamRestorer`)

Cloud models stream tokens in arbitrary chunks that can split a placeholder
across SSE frames (for example, `"__UTA_7F"` in chunk 1 and `"3A_ORG_1__"` in
chunk 2 — or even 1-byte chunks). `StreamRestorer` wraps both built-in SSE
parsing (`parseNebiusSSEStream`) and the loopback vendor reverse proxy:

- Complete placeholders are restored and emitted immediately with zero added
  latency on normal prose/code.
- Only a trailing suffix that can legitimately extend into `__UTA_<SALT>_...` is
  held back, strictly bounded to `< 64` bytes (`coreMaxPlaceholderLen = 64`).
- At stream EOF (`[DONE]`), `Flush()` restores and emits any remaining buffered
  bytes.

### JSON-Aware Tool-Argument Restoration (`DeanonymizeJSON` / `RestoreJSON`)

Restoring placeholders naively inside raw JSON strings would break JSON syntax
whenever a restored value contains quotes (`"`), backslashes (`\`), or newlines
(`\n`) — common in `edit_file` or `write_file` arguments.

- Before `capGate`, `ToolGate`, `sentinelCheck`, or local tool execution runs
  (and inside the loopback vendor proxy for tool calls), `uta` decodes tool
  argument JSON (`UseNumber()` to preserve exact numeric literals), recursively
  restores placeholders inside every JSON string leaf and object key, and
  re-marshals valid JSON with `SetEscapeHTML(false)`.
- If an argument payload is not valid JSON, `RestoreJSON` falls back cleanly to
  plain `Restore` and marks `FallbackPlain: true`.

### Placeholder Drift Detection & Zero-Leak Audit Summaries

- **Placeholder drift detection (`DetectDrift`):** After restoring inbound
  responses, `uta` scans for partial, case-drifted, underscore-mangled, or
  unmapped placeholder strings referencing the session salt (such as
  `uta_7f3a_org_1`, `__UTA_7F3A_ORG_1_`, or `__UTA_7F3A_ORG_99__`) while
  ignoring exact known tokens, emitting a non-fatal warning event without
  corrupting workspace files.
- **Zero-leak category-count audit summaries (`AuditSummary`):** At session
  completion, `Supervisor` records `ShieldSummary` (`category_counts`,
  `total_vaulted`, `total_one_way`) into the SHA-256 trajectory ledger —
  **never** raw sensitive strings, session salts, or placeholder tokens. See
  [`docs/ledger.md`](ledger.md).

---

## 3. SHA-256-Pinned Hugging Face Catalog & Local Runtimes

Every curated default preset is commercially permissive (`apache-2.0` or `mit` —
`IsPermissiveLicense` strictly rejects non-commercial, no-derivatives such as
`cc-by-nc-nd-4.0`, copyleft, and proprietary licenses) and pinned in
`internal/privacy/catalog.go` by exact 40-hex commit SHA, exact byte size, and
live-verified LFS SHA-256 digest:

| Preset ID | Default | License | Quant | Size | Hugging Face Repo & File | Pinned Commit (short) |
|---|---|---|---|---|---|---|
| `osmosis-0.6b` | **Yes** | `apache-2.0` | `Q4_K_M` | `396.7 MB` (`396,700,288` B) | `osmosis-ai/Osmosis-Structure-0.6B` / `jsonsft-0.6b.Q4_K_M.gguf` | `7986fe308790` |
| `qwen3-0.6b` | — | `apache-2.0` | `Q4_K_M` | `396.7 MB` (`396,705,472` B) | `unsloth/Qwen3-0.6B-GGUF` / `Qwen3-0.6B-Q4_K_M.gguf` | `50968a4468ef` |
| `nuextract-tiny` | — | `mit` | `Q4_K_M` | `397.8 MB` (`397,807,872` B) | `tinyopsec/NuExtract-1.5-tiny-GGUF` / `model-Q4_K_M.gguf` | `ee89f452a02d` |
| `qwen3-1.7b` | — | `apache-2.0` | `Q4_K_M` | `1.11 GB` (`1,107,409,472` B) | `unsloth/Qwen3-1.7B-GGUF` / `Qwen3-1.7B-Q4_K_M.gguf` | `d7f544eead69` |

`qwen3-0.6b` and `qwen3-1.7b` set `disable_thinking: true` automatically;
`osmosis-0.6b` is SFT-tuned specifically for strict structured JSON extraction.

### Pin-Verified Download Protocol (`internal/privacy/hf_download.go`)

1. **Local cache fast path & `UTA_OFFLINE=1`:** Before making any network call,
   `HFDownloader.Download` checks `<utaHome>/models/<id>/<filename>` and
   verifies its full SHA-256 against the pinned digest (or
   `<utaHome>/models/manifest.json`). Air-gapped machines can pre-stage verified
   GGUFs on disk and run with `UTA_OFFLINE=1` or `--offline`; any uncached
   download fails immediately with `ErrHFOffline`.
2. **`302`-aware `X-Linked-Etag` probe:** `Probe` issues a non-following `HEAD`
   request (`http.ErrUseLastResponse`) to
   `https://huggingface.co/{repo}/resolve/{revision}/{filename}`, capturing
   `X-Linked-Etag` (LFS SHA-256), `X-Repo-Commit`, `X-Linked-Size`, and
   `Location` **before** following any redirect to storage CDNs. Both commit SHA
   and digest are checked against the pinned spec (for custom unpinned `--hf-url`
   specs, `HFDownloader` falls back to
   `/api/models/{repo}/revision/{rev}?blobs=true` to obtain the LFS SHA-256 and
   refuses if missing with `ErrHFMissingDigest`).
3. **CDN auth-header stripping:** If `HF_TOKEN` is set for private or gated
   repositories, `Authorization: Bearer ...` is sent **only** to the Hugging
   Face Hub origin and explicitly stripped on any cross-origin CDN redirect.
4. **Resumable downloads (`Range`) & atomic install:** Downloads write to
   `<dest>.part` (`0600`), resuming interrupted transfers via
   `Range: bytes=<offset>-` when `206 Partial Content` is returned (restarting
   cleanly from byte `0` on `416`). After transfer finishes, `VerifyModelFile`
   streams `crypto/sha256` from byte `0` over the entire file; **any** mismatch
   deletes `.part` and returns `ErrHFChecksumMismatch`. Verified files rename
   atomically into `<utaHome>/models/<id>/<filename>` and update
   `<utaHome>/models/manifest.json`.

### Local Runtimes: Ollama Blob Import & Managed `llama-server`

- **Ollama (`--runtime ollama` or `auto`):** Probes `GET /api/tags` on
  `--ollama-url`, `$OLLAMA_HOST`, or `http://127.0.0.1:11434`. When reachable,
  `ImportGGUFToOllama` checks `HEAD /api/blobs/sha256:<hex>`, streams the
  verified GGUF via `POST /api/blobs/sha256:<hex>` only if missing, and
  registers it with `POST /api/create` as `uta-privacy-<preset>` (with
  `temperature: 0` and `/no_think` system prompt when `disable_thinking` is
  enabled).
- **Managed `llama-server` bridge (`--runtime llama-server` or `auto` fallback):**
  Searches `<utaHome>/bin/llama-server` (`.exe` on Windows) then `PATH`. When
  needed for a `hybrid` run, `StartLlamaServer` launches `llama-server` strictly
  on loopback with `--host 127.0.0.1 --port <ephemeral> -m <gguf> --offline`,
  waits for `GET /health` to return HTTP `200`, exposes `/v1/chat/completions`,
  and terminates/reaps the child process cleanly when the run finishes.

```sh
# Install a larger preset targeting llama-server instead of Ollama
uta privacy setup --model qwen3-1.7b --runtime llama-server --yes

# Air-gapped verification against a pre-staged GGUF in ~/.uta/models/osmosis-0.6b/
UTA_OFFLINE=1 uta privacy setup --model osmosis-0.6b --offline --yes

# Custom commit-pinned Hugging Face resolve URL (verified via X-Linked-Etag / blobs API)
uta privacy setup --hf-url https://huggingface.co/osmosis-ai/Osmosis-Structure-0.6B/resolve/7986fe308790f94b768060255c06823445f2922c/jsonsft-0.6b.Q4_K_M.gguf --yes
```

---

## 4. Configuration (`.uta/privacy.yaml` & Environment Variables)

`privacy.LoadConfig(repoDir, utaHome)` merges configuration in ascending
precedence (strict `KnownFields(true)` YAML decoding rejects typos):

1. Built-in defaults (`mode: off`, `vault_mode: ephemeral`,
   `preserve_secrets_one_way: true`, `model_preset: osmosis-0.6b`,
   `runtime: auto`, `fail_closed: true`)
2. User global config: `~/.uta/privacy.yaml` (written by `uta privacy setup`
   with `0600` permissions)
3. Repo config: `<repo>/.uta/privacy.yaml` (`custom_terms` are merged and
   deduplicated with user config)
4. Environment overrides:
   - `UTA_PRIVACY_SHIELD` (`off` | `deterministic` | `hybrid`)
   - `UTA_PRIVACY_MODEL` (preset ID or local model tag)
   - `UTA_PRIVACY_ENDPOINT` (custom local OpenAI-compatible `http(s)` URL)
5. Per-run CLI flags (`--privacy-shield`, `--privacy-auto-download`) or Web UI
   `POST /api/runs` `privacy_shield` field.

### Example `.uta/privacy.yaml`

```yaml
mode: hybrid                  # off | deterministic | hybrid
vault_mode: ephemeral         # ephemeral (RAM, zeroized on exit) | persisted (~/.uta/vault/<sha256>.json, 0600)
preserve_secrets_one_way: true # keep hard secrets one-way scrubbed via internal/redact (recommended)
model_preset: osmosis-0.6b    # osmosis-0.6b | qwen3-0.6b | nuextract-tiny | qwen3-1.7b
runtime: auto                 # auto | ollama | llama-server
# endpoint: http://127.0.0.1:11434/v1  # optional explicit local OpenAI-compatible endpoint
fail_closed: true             # abort cloud calls if Stage 2 local SLM is unavailable

# Optional allowlist of reversible categories (omit or leave empty to mask all categories):
# categories: [EMAIL, HOST, IP, ORG, PERSON, PROJECT, CUSTOM]

custom_terms:
  - value: "Acme Financial Holdings"
    type: ORG
  - value: "Project Helios"
    type: PROJECT
  - pattern: "ACCT-[0-9]{6,10}"
    type: ACCOUNT_ID
```

Other environment variables honored by the Local Privacy Shield:

| Environment Variable | Purpose |
|---|---|
| `UTA_PRIVACY_SHIELD` | Override default shield mode (`off`, `deterministic`, `hybrid`) |
| `UTA_PRIVACY_MODEL` | Override `model_preset` |
| `UTA_PRIVACY_ENDPOINT` | Override local SLM endpoint URL |
| `UTA_OFFLINE` | Set to `1`/`true`/`yes` to block all Hugging Face network calls (verified cache still works) |
| `HF_TOKEN` | Optional Hugging Face token for gated/private repos (stripped automatically on cross-origin CDN redirects) |
| `OLLAMA_HOST` | Local Ollama endpoint override (defaults to `http://127.0.0.1:11434`) |

---

## 5. CLI Command & Flag Reference

| Command | Key Flags | Behavior |
|---|---|---|
| `uta privacy setup` | `--model <id>`, `--runtime auto\|ollama\|llama-server`, `-y, --yes`, `--offline`, `--hf-url <url>`, `--ollama-url <url>`, `--json` | Shows exact repo, commit SHA, file, size, license, and SHA-256; requires explicit confirmation (or `--yes`, mandatory with `--json`), verifies download, registers with Ollama or locates `llama-server`, and writes `~/.uta/privacy.yaml`. |
| `uta privacy models` | `--json` | Lists all 4 curated permissive Hugging Face presets (plus any custom cached models) with license, size, commit SHA, and local SHA-256 verification status. |
| `uta privacy status` | `--ollama-url <url>`, `--json` | Displays active merged config, config sources, custom term count, Ollama availability/models, `llama-server` path, cached models, and recommended mode/runtime. |
| `uta privacy test` | `--text <string>`, `--mode deterministic\|hybrid`, `--ollama-url <url>`, `--json` | Runs a 100% local ephemeral anonymize → restore dry-run (reads `--text`, piped stdin, or a built-in synthetic sample) with zero cloud calls. |
| `uta run` | `--privacy-shield off\|deterministic\|hybrid`, `--privacy-auto-download` | Enables session-scoped Privacy Shield for built-in cloud HTTP providers and API-key external CLIs. `--privacy-auto-download` opts into downloading & importing the configured preset automatically if missing in `hybrid` mode. |

```sh
# Pipe a snippet or diff into the local dry-run tester
echo "Ship Project Helios to db-01.corp.internal (10.0.4.22)" | uta privacy test --mode deterministic

# Resume a persisted-vault session using the same session salt & token mappings
uta run --resume-session 1a2b3c4d --privacy-shield hybrid
```

---

## 6. Loopback Vendor Proxy & Fail-Closed External CLI Guard

Built-in HTTP providers (`openai`, `anthropic`, `openrouter`, `nebius`, `groq` —
see [`docs/openai-providers.md`](openai-providers.md)) mask and restore directly
at the wire boundary in `internal/provider/builtin/`. Local HTTP providers
(`ollama`, `lmstudio`) bypass cloud masking automatically because prompts stay
on your machine.

For external coding CLIs (`claude`, `codex`, `gemini`, `agy`), the CLI reads
workspace files directly on disk. To prevent silent data leaks while letting the
CLI edit real local files, `Supervisor` checks
`privacy.CheckCLIProxyEligibility(providerName, env)` before launching the
subprocess:

| External CLI | Required API-Key Env Var | Injected Loopback Env Var | Default Upstream & Handled Endpoints | OAuth / Missing-Key Behavior |
|---|---|---|---|---|
| `claude` | `ANTHROPIC_API_KEY` | `ANTHROPIC_BASE_URL` | `https://api.anthropic.com` (`/v1/messages`, `/v1/messages/count_tokens`) | **Fail-closed** (`ErrPrivacyCLIUnsupported`) |
| `codex` | `OPENAI_API_KEY` or `CODEX_API_KEY` | `OPENAI_BASE_URL` | `https://api.openai.com/v1` (`/v1/chat/completions`, `/v1/responses`) | **Fail-closed** (`ErrPrivacyCLIUnsupported`) |
| `gemini` | `GEMINI_API_KEY` or `GOOGLE_API_KEY` | `GOOGLE_GEMINI_BASE_URL` | `https://generativelanguage.googleapis.com` (`:generateContent`, `:streamGenerateContent` JSON array & `?alt=sse`) | **Fail-closed** (`ErrPrivacyCLIUnsupported`) |
| `agy` | *(proprietary transport)* | — | — | **Always fail-closed** (`ErrPrivacyCLIUnsupported`) |

### Proxy Hardening (`internal/privacy/proxy.go`)

When an external CLI is eligible (API-key mode), `StartVendorProxy` starts an
ephemeral per-attempt reverse proxy:

- **Loopback + random nonce prefix:** Binds strictly to `127.0.0.1:0` and mounts
  routes under a cryptographically random 16-byte hex `/<nonce>/...` prefix
  checked in constant time (missing or wrong nonce returns `404`).
- **Fixed upstream, zero open-proxy behavior:** Forwards exclusively to the
  validated `UpstreamURL`, rejects path traversal, never follows upstream
  redirects, and enforces a 64 MiB default body cap.
- **Transparent wire masking & restoration:** Strips `Accept-Encoding`
  (`DisableCompression: true`, with defensive gzip decode fallback), preserves
  vendor auth headers (`x-api-key`, `Authorization`, `x-goog-api-key`) without
  logging them, masks outbound JSON prompts/tool results, updates
  `Content-Length`, restores streamed SSE chunks via `StreamRestorer` and
  tool-call JSON arguments via `RestoreJSON`, and fails closed with HTTP `503`
  on any masking error.

```sh
# Eligible API-key CLI harnesses: proxied transparently over loopback 127.0.0.1
ANTHROPIC_API_KEY="sk-ant-..." uta run -g "fix webhook signature check" --worker claude --privacy-shield hybrid -y
OPENAI_API_KEY="sk-..." uta run -g "add table tests for parser" --worker codex --privacy-shield deterministic -y
GEMINI_API_KEY="..." uta run -g "audit SQL query builders" --worker gemini --privacy-shield deterministic -y
```

### Explicit Fail-Closed Refusal for OAuth & Proprietary CLIs

If `claude` is running in Claude.ai OAuth/subscription mode (no
`ANTHROPIC_API_KEY`), `codex` is running in ChatGPT OAuth mode (no
`OPENAI_API_KEY`/`CODEX_API_KEY`), `gemini` is running in Google OAuth / Cloud
Code Assist mode (no `GEMINI_API_KEY`/`GOOGLE_API_KEY`), or `--worker agy` is
selected with `--privacy-shield` active, `uta` refuses to launch the subprocess
with `ErrPrivacyCLIUnsupported` and instructs you to switch to API-key mode or a
built-in API provider (`anthropic`, `openai`, `openrouter`, `nebius`, `ollama`)
so local repository files are never leaked silently. For OS-level filesystem and
network confinement complementary to wire anonymization, see
[`docs/sandbox.md`](sandbox.md).
