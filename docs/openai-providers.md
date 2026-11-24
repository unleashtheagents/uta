# OpenAI-compatible providers

uta has an agent loop of its own: it sends a conversation to a model, runs
the tool calls the model asks for, and feeds the results back until the
model answers. The built-in `nebius` provider is that loop pointed at Nebius
Token Factory. A `kind: openai` provider is the same loop pointed at any
endpoint that speaks the OpenAI chat-completions API: a hosted API, a
company gateway, or a model server on your own machine.

```sh
uta providers add ollama --model llama3.3
uta run -g "add a table test for ParseDuration" --worker ollama --pre-approve '*' -y
```

What the model gets is the same for every such provider:

- **Tools** — `read_file`, `write_file`, `edit_file`, `list_dir`,
  `search_files`, `glob`, `run_command`, web research through Tavily, and the
  tools of every MCP server in `.mcp.json`.
- **The permissions gate** — each tool call is checked against
  `--pre-approve` and the allow / ask / deny rules of
  `.uta/permissions.yaml`, and pre/post hooks run around it.
- **Undo** — every file a tool changes is checkpointed; `uta undo` reverts
  a run.
- **Isolation** — `--isolate` gives each parallel subtask its own worktree
  ([isolation.md](isolation.md)).
- **Accounting** — tokens per call, and dollars when the descriptor has
  prices, so `--budget-usd` and `uta limits` hold.

Agent CLIs (`claude`, `gemini`, a `kind: cli` descriptor) are a different
kind of provider: there the CLI runs its own loop and its own tools, and uta
only starts it and reads its output.

## Adding one

```sh
uta providers add <name> --model <model id>                         # <name> is a preset
uta providers add <name> --base-url <url> --model <model id>        # any other endpoint
```

Presets fill in the address of a well-known service:

| Preset | Address | Key |
|---|---|---|
| `openai` | `https://api.openai.com/v1` | `OPENAI_API_KEY` |
| `openrouter` | `https://openrouter.ai/api/v1` | `OPENROUTER_API_KEY` |
| `groq` | `https://api.groq.com/openai/v1` | `GROQ_API_KEY` |
| `nvidia` | `https://integrate.api.nvidia.com/v1` | `NVIDIA_API_KEY` |
| `ollama` | `http://localhost:11434/v1` | none |
| `lmstudio` | `http://localhost:1234/v1` | none |
| `vllm` | `http://localhost:8000/v1` | none |

The command writes `~/.uta/providers/<name>.yaml` and tells you whether the
provider is ready. Other flags: `--no-key` for an endpoint without a key,
`--key-env VAR` to read the key from another variable, `--planner-model`
for a stronger model on planning, synthesis and judging, `--preset` to
reuse a preset's address under another name (`uta providers add local-big
--preset ollama --model deepseek-r1:70b`), `--force` to replace a file.

Leave `--model` out and the command lists what the endpoint offers; `uta
providers models <name>` does the same later. `uta providers remove <name>`
deletes the file.

### The key

The key never goes into the descriptor. uta reads it from `<NAME>_API_KEY`
(dashes become underscores: `my-gateway` reads `MY_GATEWAY_API_KEY`), from
your shell or from `~/.uta/credentials.env`:

```sh
uta auth set openrouter      # prompts without echo, stores it with mode 0600
```

## The descriptor

Everything below `model` is optional.

```yaml
name: gateway
kind: openai
notes: Company model gateway

api:
  base_url: https://llm.example.com/v1   # /chat/completions is appended
  key_env: GATEWAY_TOKEN                 # default: <NAME>_API_KEY
  key_optional: false                    # true: works without a key
  headers:                               # sent with every request
    X-Team: platform
    api-key: ${GATEWAY_TOKEN}            # ${VAR} is read from the environment

model: vendor/coder-large                # the default model

roles:                                   # a model per orchestration role
  planner: vendor/reasoner               # splits the goal into subtasks
  synthesis: vendor/reasoner             # merges the subtask results
  judge: vendor/reasoner
  compact: vendor/small                  # summarises long conversations
  sentinel: vendor/small                 # verdicts, when options.sentinel is on

aliases:                                 # short names for model ids
  big: vendor/reasoner

pricing:                                 # U.S. dollars per one million tokens
  vendor/coder-large: {input_usd_per_mtok: 0.50, output_usd_per_mtok: 1.50}
  vendor/reasoner:    {input_usd_per_mtok: 3.00, output_usd_per_mtok: 15.00}
  "*":                {input_usd_per_mtok: 0.10, output_usd_per_mtok: 0.30}

options:
  max_tool_rounds: 20
  max_tokens: 4096
  temperature: 0.2
```

A descriptor that does not load is skipped with a warning at startup; the
other providers keep working. Unknown keys are errors, so a typo does not
pass silently.

## Which model runs

In order:

1. A `[model:<id or alias>]` directive in the prompt, for that one turn.
2. `<NAME>_MODEL` in the environment, in a workflow's `env:` or in a mode's
   `env:` ([model-selection.md](model-selection.md)). It applies to every
   role.
3. The model of the call's role under `roles:`.
4. `model`.

`UTA_<NAME>_ROUTING=0` skips step 3. Workers, planners and synthesizers are
separate calls, so a small model can do the parallel work while a larger one
plans and merges:

```yaml
model: qwen2.5-coder:32b
roles:
  planner: deepseek-r1:70b
  synthesis: deepseek-r1:70b
```

In the shell, `/model <id or alias>` selects the model of the current
worker.

## Cost

Without `pricing`, a provider reports tokens only and a dollar budget cannot
trip on it. With prices, each call is charged at the model's entry, or at
`"*"` when it has none. `UTA_<NAME>_PRICING=off` turns the accounting off
for a run.

After a run, the footer has one line per provider:

```
[uta] gateway: vendor/coder-large 6 calls 48.2k in / 3900 out $0.0300 · vendor/reasoner 2 calls 11.0k in / 1800 out $0.0600 · total $0.0900
```

## Options

Each option is a default in the descriptor and can be overridden for one run
with `UTA_<NAME>_<OPTION>`, in the environment or in a workflow's `env:`.

| `options:` | Variable suffix | Default | |
|---|---|---|---|
| `max_tool_rounds` | `MAX_TOOL_ROUNDS` | 12 | Tool-calling rounds per turn. When they are used up the model gets one last turn without tools to report. |
| `max_tokens` | `MAX_TOKENS` | unset | Output cap per completion. |
| `max_tokens_param` | — | `max_tokens` | `max_completion_tokens` for services that reject `max_tokens`. |
| `temperature` | `TEMPERATURE` | unset | |
| `reasoning_effort` | `REASONING_EFFORT` | unset | Sent as `reasoning_effort` on planning, work, synthesis and judging calls. Only for models that accept it. |
| `stream` | `STREAM` | on | `false`: one JSON response per turn. |
| `max_retries` | `MAX_RETRIES` | 3 | Retries on 429, 5xx and transport errors, honouring `Retry-After`. |
| `compact_history_tokens` | `COMPACT_HISTORY_TOKENS` | 40000 | A conversation longer than this is summarised by the `compact` role's model. `0`: never. |
| `system_prompt` | `SYSTEM_PROMPT` | unset | Starts every new conversation. |
| `inject_rules` | `INJECT_RULES` | off | Adds `AGENTS.md` / `CLAUDE.md` and the skill index to the system prompt. |
| `mcp` | `MCP` | on | `false`: MCP servers are not offered. |
| `sentinel` | `SENTINEL` | off | See below. |
| `sentinel_strict` | `SENTINEL_STRICT` | off | |
| `text_tool_calls` | `TEXT_TOOL_CALLS` | on | See below. |
| `service_tier` | `SERVICE_TIER` | unset | |

Three more exist as variables only: `UTA_<NAME>_AGENTIC` (`0`: no tools at
all, `1`: every tool for every role), `UTA_<NAME>_ROUTING` and
`UTA_<NAME>_PRICING`. `<NAME>_BASE_URL` points one run at another address.

## The sentinel

With `sentinel: true`, every `write_file`, `edit_file` and `run_command`
call is first shown to the `sentinel` role's model, which answers PASS or
FAIL. A FAIL on a command blocks it and the worker is told why; a FAIL on a
file write is a warning unless `sentinel_strict` is on, because writes are
confined to the working directory and can be undone. An error or an unclear
answer lets the call through.

It costs one extra request per guarded call, so give the role a small, fast
model that answers directly. A model that thinks at length before answering
will not fit its verdict into the short reply the check allows.

The sentinel is a second opinion, not a boundary. The permissions gate is
what decides whether a tool may run.

## Tool calls written as text

Models served by local runtimes do not always return tool calls in the
field the protocol has for them. When the runtime does not recognise what
the model produced, most often several calls at once, the calls arrive as
the text of the answer:

```
["{\"name\": \"write_file\", \"parameters\": {...}}", "{\"name\": \"read_file\", \"parameters\": {...}}"]
```

uta reads such an answer back into tool calls and runs them, and the
progress output says so. The rule is narrow: the whole answer must be tool
calls and nothing else, and each must name a tool that was offered in that
request. An answer that mentions or shows a tool call inside prose is left
alone, and recovered calls pass the permissions gate like any other.
`text_tool_calls: false` turns this off.

## Local models

- Use a model that was trained for tool calling; one that was not will
  describe what it would do instead of doing it.
- Runtimes often start with a small context window, and a conversation that
  outgrows it is cut off without an error. Raise it in the runtime's own
  settings. Lowering `compact_history_tokens` below the window makes uta
  summarise before the runtime truncates.
- A provider without a key is checked for reachability: `uta providers`
  shows it as missing while its server is not running.
- Parallel subtasks are parallel requests. Whether they run side by side or
  queue is the server's decision.

## Limits

- The endpoint must implement `POST /chat/completions` with function tools.
  Other API shapes are not supported.
- A conversation lives in the memory of the uta process. It continues
  across turns in `uta shell`; `uta resume` from a new process starts the
  provider with an empty history.
- `uta nebius see` (image input) and the `uta nebius` cost report are
  specific to the Nebius provider.
- Price entries cover input and output tokens. Cached-token discounts and
  per-request fees are not modelled.
