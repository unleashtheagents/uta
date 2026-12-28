# Universal, OpenAI-Compatible (`kind: openai`) & ACP (`kind: acp`) Providers

`uta` coordinates three provider families side by side in heterogeneous DAGs:

1. **Native HTTP Agentic Tool Loop (`nebius`, zero-config `AutoEnvProviders`, and `kind: openai`)** — streams conversations directly against cloud or local OpenAI-compatible endpoints, executes 12 built-in tools + `.mcp.json` tools behind `.uta/permissions.yaml` and the OS sandbox, checkpoints touched files for `uta undo`, and feeds tool results back until the subtask finishes.
2. **Bidirectional ACP Stdio Agents (`kind: acp`)** — drives any external **Agent Client Protocol (ACP v1, JSON-RPC 2.0)** coding agent binary over full-duplex stdio, streaming `session/update` notifications (`agent_message_chunk`, `tool_call`, `tool_call_update`), resuming sessions via `session/load`, and intercepting reverse **`session/request_permission`** requests *pre-execution* through `uta`'s unified `ToolGate`!
3. **Built-In & Declarative Coding-Agent CLIs (`claude`, `agy`, `codex`, `gemini`, and `kind: cli`)** — auto-detected on `PATH` and run inside `uta`'s worktree isolation, OS sandbox, portable session handoff, and pre-execution hooks (including automatic ephemeral `0700` `--settings` **`PreToolUse`** synchronous policy hooks on `claude` whenever deny rules are active in `.uta/permissions.yaml` / `DeniedTools` or `UTA_CLAUDE_PRETOOL_HOOK=1` is set).

## 1. Zero-Config Auto-Detection (`AutoEnvProviders`)

Before writing any YAML file, `uta` inspects your environment and automatically
registers ready-to-use HTTP providers with built-in **role-tier routing**
(`planner`, `worker`, `synthesis`, `judge`, `compact`, `sentinel`) and **USD
token pricing**:

| Provider Name | Auto-Detected When Set | Default & Role-Routed Models |
|---|---|---|
| `nebius` | `NEBIUS_API_KEY` (or `uta setup` / `uta auth set nebius`) | Nemotron 3 Ultra (plan/synth/judge), Super (worker), Nano (compact), Lightning (sentinel), Super-VL (vision) |
| `openai` | `OPENAI_API_KEY` | `gpt-4.1` (plan/synth/judge), `gpt-4.1-mini` (worker), `gpt-4.1-nano` (compact/sentinel) |
| `anthropic` | `ANTHROPIC_API_KEY` | `claude-sonnet-4-5` (plan/worker/synth/judge), `claude-haiku-4-5` (compact/sentinel) |
| `openrouter` | `OPENROUTER_API_KEY` | `anthropic/claude-sonnet-4.5` |
| `groq` | `GROQ_API_KEY` | `llama-3.3-70b-versatile` |
| `ollama` | `OLLAMA_HOST`, `UTA_OLLAMA_MODEL`, or `UTA_DETECT_LOCAL=1` (probes `127.0.0.1:11434/api/tags`) | `UTA_OLLAMA_MODEL` or first locally installed Ollama tag |
| `lmstudio` | `LMSTUDIO_HOST` or `UTA_LMSTUDIO_MODEL` | `UTA_LMSTUDIO_MODEL` on `http://127.0.0.1:1234/v1` |

Any explicit descriptor you create in `~/.uta/providers/<name>.yaml` cleanly
overrides the zero-config preset of the same name. To hide any auto-detected or
CLI provider, set `UTA_DISABLED_PROVIDERS=gemini,groq`.

## 2. What every native HTTP provider gets

- **Twelve built-in tools + `.mcp.json` bridge** — `read_file`, `write_file`,
  `edit_file`, `list_dir`, `search_files`, `glob`, `run_command`, inter-agent
  blackboard & institutional memory tools (`whiteboard_write`,
  `whiteboard_read`, `memory_recall`), live web grounding (`tavily_search`,
  `tavily_extract` wrapped in **OWASP ASI01 cryptographic nonce boundary tags**
  with prompt-injection detection), plus every MCP server in `.mcp.json`
  (`mcp__<server>__<tool>`).
- **Automatic rules & `SKILL.md` discovery** — `AGENTS.md`, `CLAUDE.md`,
  `GEMINI.md`, `.uta/rules/*.md`, `.agents/rules/*.md`, and progressive
  `SKILL.md` summaries are injected automatically whenever a `workdir` is set
  (disable with `UTA_<NAME>_INJECT_RULES=0` or `inject_rules: false`).
- **Pre-execution governance & OS sandbox** — every tool call passes through
  `.uta/permissions.yaml` (`-y` auto-approves `ask` prompts while `deny` rules
  and Seatbelt/`bubblewrap` confinement remain enforced).
- **Persistent chat sessions, portable resume & universal `uta undo`** — chat
  histories persist on disk under `<state_dir>/chat_sessions` so `uta resume`
  works across new CLI processes and hands off cleanly across providers; every
  file mutation is checkpointed for `uta undo`.
- **Exact sub-cent USD accounting** — enforces `--budget-usd`, `.steer` linear
  dollar budgets, and `uta limits` daily/monthly spend caps.

## 3. Adding or customizing an endpoint (`uta providers add`)

```sh
uta providers add ollama --model qwen2.5-coder:32b
uta providers add work --base-url https://llm.example.com/v1 --model vendor/coder-large --planner-model vendor/reasoner
uta auth set work                                  # stores WORK_API_KEY in ~/.uta/credentials.env (0600)
uta run -g "add table tests for ParseDuration" --worker ollama --auto-isolate -y
```

Built-in presets for `uta providers add`:

| Preset | Base URL | Default Key Env |
|---|---|---|
| `openai` | `https://api.openai.com/v1` | `OPENAI_API_KEY` |
| `openrouter` | `https://openrouter.ai/api/v1` | `OPENROUTER_API_KEY` |
| `groq` | `https://api.groq.com/openai/v1` | `GROQ_API_KEY` |
| `nvidia` | `https://integrate.api.nvidia.com/v1` | `NVIDIA_API_KEY` |
| `ollama` | `http://localhost:11434/v1` | none |
| `lmstudio` | `http://localhost:1234/v1` | none |
| `vllm` | `http://localhost:8000/v1` | none |

Useful flags: `--no-key`, `--key-env VAR`, `--planner-model <id>`,
`--preset <preset>`, `--force`. Omit `--model` (or run
`uta providers models <name>`) to query `/v1/models` live; `uta providers remove <name>`
removes the descriptor.

## 4. Full YAML descriptor reference (`~/.uta/providers/<name>.yaml`)

```yaml
name: gateway
kind: openai
notes: Company model gateway

api:
  base_url: https://llm.example.com/v1   # /chat/completions is appended
  key_env: GATEWAY_TOKEN                 # default: <NAME>_API_KEY
  key_optional: false                    # true: works without a key
  headers:
    X-Team: platform
    api-key: ${GATEWAY_TOKEN}

model: vendor/coder-large                # default worker model

roles:                                   # role-tier routing (90/10 economics)
  planner: vendor/reasoner
  synthesis: vendor/reasoner
  judge: vendor/reasoner
  compact: vendor/small
  sentinel: vendor/small

aliases:
  big: vendor/reasoner

pricing:                                 # USD per 1M tokens (cache read/write optional; default 0.10x / 1.25x input)
  vendor/coder-large:
    input_usd_per_mtok: 0.50
    output_usd_per_mtok: 1.50
    cache_read_usd_per_mtok: 0.05
    cache_write_usd_per_mtok: 0.625
  vendor/reasoner:    {input_usd_per_mtok: 3.00, output_usd_per_mtok: 15.00}
  "*":                {input_usd_per_mtok: 0.10, output_usd_per_mtok: 0.30}

options:
  max_tool_rounds: 20
  max_tokens: 4096
  temperature: 0.2
  inject_rules: true
  zdr: false                             # OpenRouter only: send provider.zdr=true
  prompt_cache: false                    # Anthropic-compatible only: ephemeral system prompt caching
```

## 5. Model resolution order

1. Inline `[model:<id or alias>]` tag in the prompt (single turn).
2. `<NAME>_MODEL` in the environment, workflow `env:`, mode `env:`, or `/model`
   in `uta shell`.
3. Role-specific entry under `roles:` (skipped when `UTA_<NAME>_ROUTING=0`).
4. Default `model`.

## 6. Runtime options & environment overrides

Every option under `options:` can be overridden per run via
`UTA_<NAME>_<OPTION>`:

| `options:` | Env suffix | Default | Behavior |
|---|---|---|---|
| `max_tool_rounds` | `MAX_TOOL_ROUNDS` | `12` | Tool-calling iterations per turn before final summary turn |
| `max_tokens` | `MAX_TOKENS` | unset | Output token cap per completion |
| `max_tokens_param` | — | `max_tokens` | Set to `max_completion_tokens` for reasoning endpoints |
| `temperature` | `TEMPERATURE` | unset | Sampling temperature |
| `reasoning_effort` | `REASONING_EFFORT` | unset | Sent on planning, worker, synthesis & judge calls |
| `stream` | `STREAM` | `true` | Incremental SSE token streaming |
| `max_retries` | `MAX_RETRIES` | `3` | Exponential backoff on 429/5xx honoring `Retry-After` |
| `compact_history_tokens` | `COMPACT_HISTORY_TOKENS` | `40000` | Summarizes older turns via `compact` role (`0` disables) |
| `system_prompt` | `SYSTEM_PROMPT` | unset | Prepended to new conversations |
| `inject_rules` | `INJECT_RULES` | `true` (when workdir set) | Injects `AGENTS.md` / `CLAUDE.md` / `GEMINI.md` + `SKILL.md` index |
| `mcp` | `MCP` | `true` | Exposes `.mcp.json` server tools (`0` disables) |
| `sentinel` | `SENTINEL` | `false` (`true` on `nebius`) | Pre-screens mutating tool calls via `sentinel` role |
| `sentinel_strict` | `SENTINEL_STRICT` | `false` | Hard-blocks `write_file` / `edit_file` on sentinel FAIL |
| `text_tool_calls` | `TEXT_TOOL_CALLS` | `true` | Recovers JSON tool calls emitted as plain assistant text by local runtimes |
| `service_tier` | `SERVICE_TIER` | unset | Forwarded in chat-completion payload |
| `zdr` | `UTA_ZDR` | `false` | OpenRouter Zero Data Retention (`"provider": {"zdr": true}` on OpenRouter requests only) |
| `prompt_cache` | `UTA_PROMPT_CACHE` | `false` | Opt-in Anthropic ephemeral system prompt caching (`cache_control: {"type": "ephemeral"}`) |

## 7. Resilient Provider Fallback, Prompt-Cache Billing, ZDR & PII Redaction

### Ordered fallback chains & circuit breakers (`--fallback`, `UTA_FALLBACK_WORKERS`, `fallback.chains`)

Configure ordered failover chains so infrastructure outages (`ErrAuth`,
`ErrQuota`, `ErrTransport`, HTTP `429` and `5xx`) automatically fail over to
secondary providers without failing the wave (semantic worker errors, budget
exhaustion, and user cancellations never burn secondary providers or trip
circuit breakers):

```sh
# Per-run CLI override on `uta run` (comma-separated, overrides UTA_FALLBACK_WORKERS)
uta run -g "audit auth middleware" --worker claude --fallback openrouter,nebius

# Environment-level ordered failover chain (comma-separated)
export UTA_FALLBACK_WORKERS="claude,openrouter,nebius"
export UTA_FALLBACK_COOLDOWN_SECONDS=60   # default: 60s
```

Or declare per-provider chains in `~/.uta/config.yaml`, `.uta/config.yaml`, or
`uta.yaml`:

```yaml
fallback:
  cooldown_seconds: 60          # base circuit-breaker open window (default 60)
  max_cooldown_seconds: 600     # exponential backoff cap (default 600)
  chains:
    claude: [claude, openrouter, nebius]
    "*": [nebius, openrouter]   # default fallback chain for other primaries
```

- **Per-provider circuit breaker (`internal/provider/fallback.go`):** Each
  provider tracks `closed` → `open` → `half_open` state with a 60-second
  default cooldown, exponential backoff capped at `max_cooldown_seconds` (10m
  default), and single in-flight half-open probe recovery.
- **Trajectory visibility:** Every live failover or circuit-open skip records a
  `provider_failover` event in the session's SHA-256 ledger.

### Prompt-cache billing & opt-in Anthropic caching

- **Automatic cache-token extraction:** `uta` parses cached prompt token counts
  from OpenAI / OpenRouter / Nebius JSON and SSE responses
  (`usage.prompt_tokens_details.cached_tokens`, `cache_write_tokens`),
  Anthropic / Claude (`cache_read_input_tokens`, `cache_creation_input_tokens`),
  and Codex (`cached_input_tokens`).
- **Cache-aware USD accounting:** Cache reads default to **10% of the model's
  input price** (90% discount, `DefaultCacheReadMultiplier = 0.10`) and cache
  writes default to **125% of input price** (`DefaultCacheWriteMultiplier =
  1.25`), overridable per model via `pricing.<model>.cache_read_usd_per_mtok`
  and `cache_write_usd_per_mtok`. When cache counts are zero, billing is
  unchanged.
- **Opt-in Anthropic system prompt caching:** Set `UTA_PROMPT_CACHE=1` or
  `options.prompt_cache: true` to attach
  `cache_control: {"type": "ephemeral"}` on system prompts for
  Anthropic-compatible requests.

### OpenRouter Zero Data Retention (`UTA_ZDR=1`)

Set `UTA_ZDR=1` (or `options.zdr: true` on a descriptor / `zdr: true` in
`~/.uta/config.yaml` or `.uta/config.yaml`) to include
`"provider": {"zdr": true}` on OpenRouter chat-completion payloads — covering
main turns, history compaction, and sentinel calls. Non-OpenRouter endpoints
never receive the OpenRouter-specific `provider` field.

### Opt-in PII redaction (`UTA_REDACT_PII=1`)

`uta` scrubs credentials and secret shapes (`internal/redact`) by default on
outward-facing surfaces. For regulated environments, enable opt-in PII
scrubbing via `UTA_REDACT_PII=1` (or `redact_pii: true` in `~/.uta/config.yaml`,
`.uta/config.yaml`, or `uta.yaml`) to also redact validated personally
identifiable information:

- US SSNs (`[REDACTED:pii-ssn]`, SSA prefix validated)
- 13–19 digit credit cards (`[REDACTED:pii-credit-card]`, strictly Luhn-validated)
- Email addresses (`[REDACTED:pii-email]`, excluding URI authorities such as `postgres://user@host`)
- E.164, US, and international phone numbers (`[REDACTED:pii-phone]`, avoiding version strings, IPs, and dates)

## 8. Declarative Downstream ACP Agents (`kind: acp`)

While `uta serve --acp` lets IDEs (Zed, JetBrains, Neovim, VS Code) drive `uta`
*upstream* as an AI Director (see [`mcp-server.md`](mcp-server.md)), any
external coding agent CLI that speaks the **Agent Client Protocol** over stdio
can be registered *downstream* as a first-class `uta` worker by dropping a
`kind: acp` YAML descriptor into `~/.uta/providers/<name>.yaml`:

```yaml
name: custom-acp
kind: acp
notes: "ACP JSON-RPC 2.0 coding agent with pre-execution ToolGate permission bridging"
binary: my-acp-agent
args: ["--acp"]                        # subprocess argv (or use invocation.argv)
mode: code                             # optional default ACP modeId sent on session/new or session/load
env:                                   # optional extra environment variables
  MY_AGENT_TELEMETRY: "0"

detect:
  args: ["--version"]                  # default: ["--version"]
  version_regex: '(\d+\.\d+(?:\.\d+)?)'

invocation:
  mcp_config_argv: ["--mcp-config", "{{mcp_config}}"]   # optional: advertises CapMCP when set
```

### How `kind: acp` works at runtime

1. **Full-duplex JSON-RPC 2.0 handshake & session continuity** — `uta`'s
   pure-Go `acp.Client` (`internal/acp/client.go`) spawns `binary` inside the
   active OS sandbox (`Seatbelt` / `bubblewrap`), negotiates `initialize`
   (`protocolVersion: 1`), opens a workspace-scoped session via `session/new`
   (or resumes an existing ACP session via `session/load` on `uta resume` /
   `uta shell` follow-ups), optionally applies `mode`, and dispatches
   `session/prompt`.
2. **Structured live streaming** — incoming `session/update` notifications map
   directly onto `uta` trajectory and TUI lanes (`agent_message_chunk` →
   assistant text, `tool_call` → active tool call, `tool_call_update` → tool
   result) without brittle stdout regex scraping.
3. **Pre-execution `session/request_permission` → `ToolGate` bridging** — when
   the ACP subprocess requests permission to execute a tool or shell command,
   `acp.Client` intercepts the reverse JSON-RPC request *before* the tool runs,
   evaluates `DeniedTools` → `AllowedTools` → `opts.ToolGate.Check`
   (`.uta/permissions.yaml` + HITL) → `PreApproveTools`, and replies with
   `{"outcome":{"outcome":"selected","optionId":"..."}}` (preferring single-call
   `allow_once` over `allow_always`) when permitted, or
   `{"outcome":{"outcome":"cancelled"}}` (emitting `EventToolDenied`) when
   blocked.
4. **Advertised capabilities** — every `kind: acp` provider automatically
   advertises `CapResume`, `CapStreamJSON`, and `CapToolPreApprove` (plus
   `CapMCP` when `invocation.mcp_config_argv` is configured), making it
   immediately eligible for `--heterogeneous` specialist casting, `uta resume`,
   and universal `uta undo`.

## Limits & notes

- `kind: openai` endpoints must support OpenAI-style `POST /chat/completions`
  with function tools (Anthropic's OpenAI-compatible Messages endpoint is
  pre-configured in the `anthropic` preset).
- `kind: acp` binaries must speak JSON-RPC 2.0 newline-delimited frames over
  stdin/stdout (`protocolVersion: 1`).
- For local models (Ollama, LM Studio, vLLM), pick a tool-calling coder model
  (e.g. `qwen2.5-coder`, `llama3.3`, `mistral-small`) and ensure the server's
  context window (`num_ctx`) exceeds your `compact_history_tokens` threshold.
