# steer — The Agent Programming Language (`uta mission`)

`steer` is `uta`'s statically checked programming language for multi-agent
workflows ([Paper № 02](https://unleashtheagents.ai/uta/steer/), RFC:
[`steer-language.md`](steer-language.md)): a structured authorship layer above
ad-hoc prompts where **inference is an effect, verification is a type, budget
is a linear resource, and a human is an awaitable gate**.

`uta mission` compiles, type-checks, formats, tests, serves LSP diagnostics,
and executes `.steer` programs — turning every `agent fn` call into a governed
provider subtask journaled into `uta`'s tamper-evident SQLite store.

> `steer` is to `uta` verbs what C is to assembly: same execution engine,
> compile-time guarantees.

## Hello, world

```steer
#!/usr/bin/env -S uta mission run
// hello.steer — a minimal steer program.

agent fn greet(name: Text) -> Text
  worker any(nebius, claude, agy, codex, gemini)
  costs <= 50k tokens
  prompt """
  Say "hello, ${name}" back — one short, warm sentence.
  No preamble, no quotes.
  """

mission hello_world {
  budget 200k tokens, $1, 5min   // mandatory linear ceiling

  let greeting = greet("world")
  emit greeting
}
```

Six zero-friction commands:

```sh
uta mission check examples/hello.steer      # parse + static type, policy & budget check (zero spend)
uta mission run examples/hello.steer --dry-run   # render execution plan without calling providers
uta mission run examples/hello.steer        # execute under ToolGate, Sentinel & linear budget
uta mission test examples/nebius-nemotron.steer --script examples/nebius-nemotron.journal.yaml
uta mission fmt examples/hello.steer        # canonical formatting (--write rewrites in place)
uta mission lsp                             # stdio LSP: live diagnostics, formatting & SQLite p50/p95 cost hovers
```

Inside `uta shell`, `/mission [check|run] <file.steer>` runs or validates a
program using the shell's active worker, workdir, and MissionProfile.

## Core capabilities

- **Compile-time diagnostics before spending a token.** Unknown functions (with
  did-you-mean hints), arity errors, unbound `${slot}` interpolations, invalid
  `gate choose` branch comparisons, unbacked `with cap C from policy P`
  capability raises, and `@k` / `@{Lens}` verification refinement mismatches
  are caught by `uta mission check` (and live in your editor via
  `uta mission lsp`).
- **Mandatory linear budgets.** Every `mission` declares token, USD (`$1.50`),
  and/or wall-clock (`10min`) budgets. Every call debits the shared pool;
  exhaustion is a typed, catchable `BudgetExceeded` event (`exit 5`).
- **Dynamic `par for` map-reduce fan-out (`par for x in expr`).** Fan out
  concurrently not only over static `[...]` literals, but dynamically over
  **any upstream expression** — such as a `let`-bound `[Finding]` JSON array
  returned by an upstream `agent fn`, `split_lines(...)`, or `dedupe(...)`.
  When branches return structured JSON records, `par for` preserves a valid
  JSON `[...]` array automatically, and `--isolate` / `--auto-isolate` gives
  every branch its own git worktree!
- **Built-in deterministic & memory combinators (`dedupe`, `split_lines`, `recall_memory`).**
  Clean map-reduce pipelines without LLM overhead or arbitrary host side
  effects:
  - `split_lines(expr)` — splits bulleted/newline text into a JSON array of
    non-empty items ready for `par for`.
  - `dedupe(expr)` — deterministically removes duplicate items or JSON records
    while preserving order and JSON array validity.
  - `recall_memory(query)` — queries `uta`'s hybrid FTS5 + `sqlite-vec`
    institutional memory store and returns top architectural facts.
- **Adversarial `judge … require k of n` verification.** Run $N$ independent
  verifier calls concurrently under the `STANDS` / `REFUTED` contract; values
  pass only when at least $K$ verifiers uphold them, satisfying `@k` and
  `@{Lens}` static verification refinements.
- **Durable `gate human`, `gate choose` & `if / else`.** Suspend cleanly to
  SQLite + HITL state (`uta hitl approve <session> [--option <choice>]` or via
  `uta serve --web`'s live HITL inbox), then resume via
  `uta mission run <file> --resume-session <session>` without re-paying
  completed calls.
- **Scoped capability elevation (`with cap C from policy P`).** Statically
  verified at check time via `capability.Subsumes` against installed
  MissionProfiles, and journaled with `cap_raised` / `cap_dropped` audit events.
- **Full governance & journaled crash replay.** `uta mission run` wires
  `ToolGate` (`.uta/permissions.yaml`), `Sentinel`, user `Usage` spend caps,
  `Memory`, `Whiteboard`, and OS sandboxing (`Seatbelt` / `bubblewrap`).

## Dynamic Map-Reduce Example (`par for` + `dedupe` + `recall_memory`)

```steer
type Finding {
  file: Text,
  issue: Text,
  severity: Text
}

agent fn scan_surface(area: Text, prior_facts: Text) -> [Finding]
  worker any(agy, claude, nebius)
  prompt """
  Prior institutional facts:
  ${prior_facts}

  Scan ${area} for high-severity bugs and return structured Finding records.
  """

agent fn verify_finding(finding: Text) -> Finding
  worker any(claude, codex, nebius)
  prompt """
  Reproduce and confirm this candidate finding in the codebase:
  ${finding}
  """

mission map_reduce_audit {
  policy audit
  budget 400k tokens, $1.50, 15min

  let facts = recall_memory("auth and session security invariants")
  let raw = par for area in ["internal/auth", "internal/mcp", "internal/cli"] {
    scan_surface(area, facts)
  }
  let unique_candidates = dedupe(raw)
  let confirmed = par for candidate in unique_candidates {
    verify_finding(candidate)
  }
  emit confirmed
}
```

## Grammar summary

```text
program    := (typeDecl | agentFn)* mission
typeDecl   := "type" Name "{" (field ":" Type),* "}"
agentFn    := "agent" "fn" name "(" (param ":" Type),* ")" "->" (Type | "[" Type "]")
              [ "worker" (name | "any(" name,* ")") ]
              [ "costs" "<=" N ["k"] "tokens" ]
              "prompt" """…${param}…"""
mission    := "mission" name "{" ["policy" name] budget stmt* onHandler* "}"
budget     := "budget" (N["k"] "tokens" | "$" N[".NN"] | N ("min"|"s"|"h")),*
stmt       := "let" name "=" expr ["retry" N "on" Err]
            | "emit" expr
            | "gate" "human" expr ["within" D]
            | ["let" name "="] "gate" "choose" expr "of" "[" "string",* "]" ["within" D]
            | "if" operand ("==" | "!=") operand "{" stmt* "}"
              ["else" ("{" stmt* "}" | ifStmt)]
            | "with" "cap" "string" "from" "policy" name "{" stmt* "}"
            | "until" "dry" "(" N ")" "{" stmt* "}"
operand    := "string" | name
onHandler  := "on" Err "->" stmt (";" stmt)*      // body may also "halt"
expr       := "string" | name | call(expr,*)      // includes builtins: dedupe, split_lines, recall_memory
            | "par" "for" name "in" ("[" expr,* "]" | expr) "{" expr "}"
            | "judge" expr "by" call,* "require" K "of" N
```

## Zero-Token Testing, Formatting & Editor LSP

- **`uta mission test <file.steer> --script <canned.yaml>`** — executes the
  full interpreter and JSON-Schema boundary validator against scripted responses
  and asserts exact call counts, `gates_fired`, `max_cost_usd`, and expected
  output with zero API keys or network traffic. Pass `--from-session <id>` to
  turn any recorded mission session into a regression test automatically.
- **`uta mission fmt [--write|--check] <file.steer>`** — enforces one canonical
  formatting style (2-space indentation, normalized clause order and budgets).
- **`uta mission lsp`** — speaks Language Server Protocol (JSON-RPC 2.0 with
  `Content-Length` framing) over stdin/stdout, providing instant keystroke
  `textDocument/publishDiagnostics`, `textDocument/formatting`, and
  **historical SQLite telemetry hovers (`textDocument/hover`)** in VS Code,
  Neovim, Zed, Helix, or JetBrains. Hovering over any `agent fn <name>`
  declaration or `<name>(...)` call site queries recorded `subtasks` execution
  history in SQLite and appends live empirical percentiles right inside your
  editor hover card:

  ```markdown
  **Historical Telemetry** (14 calls): pass 98% · p50 1,240 tok / p95 3,100 tok · avg $0.0018 · p50 2.1s
  ```
