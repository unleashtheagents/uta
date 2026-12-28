# steer v1 — The Agent Programming Language (`uta mission`)

`steer` is `uta`'s statically checked programming language for multi-agent
workflows ([Paper № 02](https://unleashtheagents.ai/uta/steer/), RFC:
[`steer-language.md`](steer-language.md)): a structured authorship layer above
ad-hoc prompts where **inference is an effect, verification is a type, budget
is a linear resource, and a human is an awaitable gate**.

`uta mission` parses, statically checks types / `@k` & `@{Lens}` verification
refinements / capability raises / budgets, formats, runs zero-token golden
journal tests, serves a full Language Server (`uta mission lsp`), and executes
`.steer` programs — turning every `agent fn` call into a governed provider
subtask journaled into `uta`'s tamper-evident SQLite store.

> `steer` is to `uta` verbs what C is to assembly: same execution engine,
> compile-time guarantees.

---

## Hello, World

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
uta mission check examples/hello.steer           # parse + static type, refinement, policy & budget check (zero spend)
uta mission run examples/hello.steer --dry-run   # render execution plan without calling providers
uta mission run examples/hello.steer             # execute under ToolGate, Sentinel & linear budget
uta mission test examples/nebius-nemotron.steer --script examples/nebius-nemotron.journal.yaml
uta mission fmt examples/hello.steer             # canonical formatting (prints diff; --write rewrites in place)
uta mission lsp                                  # full stdio LSP: diagnostics, formatting, hover, definition, completion
```

Also supported: `--print-jsonl` streams every trajectory event to stdout,
`--mode <name>` applies a `MissionProfile`'s environment and capability policy
(while linear budget authority stays in the `.steer` text), `--isolate` /
`--auto-isolate` runs `par for` branches in isolated git worktrees, and inside
`uta shell`, `/mission [check|run] <file.steer>` validates or executes a program
with the shell's active worker and workdir.

See [`examples/hello.steer`](../examples/hello.steer),
[`examples/fanout.steer`](../examples/fanout.steer),
[`examples/records.steer`](../examples/records.steer), and
[`examples/release-v1.steer`](../examples/release-v1.steer).

---

## Core Language Capabilities (v1)

- **Compile-time diagnostics before spending a token.** Unknown functions (with
  did-you-mean suggestions), arity errors, unbound `${slot}` interpolations
  (checked against both parameters and mission `context` bindings), duplicate
  bindings, invalid `gate choose` comparisons, unbacked `with cap C from policy P`
  capability raises, and `@k` / `@{Lens}` refinement mismatches report with
  `file:line:col`, source excerpts, and carets via `uta mission check` and
  `uta mission lsp`.
- **Verification refinements as static types (`@k` and `@{Lens}`).** Parameters
  can require `Text@2`, `[Finding@2]`, or named-lens provenance
  `[Finding@{Security, Repro}]`. Passing an unjudged (`@0`), recalled, or
  under-judged value is rejected at check time with a diagnostic pointing to the
  missing `judge … require k of n` step.
- **Mandatory linear budgets & per-call ceilings.** Every `mission` must declare
  a token and/or USD (`$1.50`) budget (and optional wall-clock deadline like
  `15min`). Every call debits the shared pool; exhaustion triggers a typed
  `BudgetExceeded` event (`exit 5`) catchable by `on BudgetExceeded -> …`.
  Individual `agent fn` definitions can additionally enforce `costs <= N tokens`.
- **Workdir-confined `context <name> = load("<path>")`.** Loads a workspace
  file (strictly confined inside the mission's workdir — path traversal is
  rejected) into a named `Text` binding, snapshotted into the content-addressed
  blob store and journaled for deterministic `--resume-session` replay. Context
  bindings are also usable directly as `${slot}` interpolations in `agent fn`
  prompts.
- **Bounded institutional memory recall (`recall "<query>" [top K] [max_age D]`).**
  Queries `uta`'s hybrid FTS5 + `sqlite-vec` institutional memory store with
  optional `top K` result cap and `max_age D` recency cutoff (e.g. `max_age 30d`).
  Per Paper № 02 Open Question Q5, recalled values are always typed as unjudged
  `@0` — memory never bypasses verification refinements unless passed through a
  `judge` expression in the current mission.
- **Dynamic `par for` map-reduce fan-out (`par for x in expr`).** Concurrently
  fans out over either a static literal list (`["security", "perf"]`) or **any
  dynamic upstream expression** (such as a `let`-bound `[Finding]` JSON array,
  `split_lines(...)`, or `dedupe(...)`). When branches return structured JSON
  records, `par for` automatically preserves a valid JSON `[...]` array; passing
  `--isolate` or `--auto-isolate` gives each branch its own git worktree.
- **Deterministic & memory built-in combinators (`dedupe`, `split_lines`, `recall_memory`).**
  - `split_lines(expr)` — splits bulleted/newline text into a JSON array of
    non-empty items ready for dynamic `par for`.
  - `dedupe(expr)` — deterministically deduplicates text items or JSON records
    while preserving order and JSON array validity.
  - `recall_memory(query)` — expression-form hybrid institutional memory lookup.
- **Typed JSON-Schema record boundaries (`type Name { … }`).** Record
  declarations compile to JSON Schema (`Text`, `Int`, `Bool` fields). When an
  `agent fn` returns a record or `[Record]`, the schema is appended to its
  prompt and replies are validated at the boundary before flowing downstream
  (mismatch → bounded retry → catchable `SchemaMismatch`).
- **Adversarial `judge … by … require k of n` verification.** Runs $N$ verifier
  calls concurrently under the `STANDS` / `REFUTED` contract; values stand only
  when at least $K$ verifiers uphold them, statically satisfying `@k` and
  (when $K = N$) `@{Lens}` provenance refinements.
- **Durable `gate human`, `gate choose`, and `if / else`.** Suspend cleanly to
  SQLite + HITL state (`uta hitl approve <session> [--option <choice>]`, signed
  webhook callback, MCP `elicitation/create`, or Web Control Plane's
  `#/approvals` view), then resume via `uta mission run <file> --resume-session <id>`
  without re-spending completed calls. Optional `within <duration>` deadlines
  raise catchable `GateTimedOut`.
- **Scoped capability elevation (`with cap C from policy P`).** Statically
  checked via `capability.Subsumes` against installed `MissionProfile`s so an
  unbacked raise never reaches runtime; journals `cap_raised` / `cap_dropped`
  events around the block.
- **Discovery loops (`until dry(N)`) & typed error handling (`retry`, `on … -> …; halt`).**
  `until dry(N)` iterates until $N$ consecutive dry rounds or budget exhaustion
  (emitting partial yields cleanly); `retry N on SchemaMismatch|JudgeRejected`
  retries specific typed failures; mission-level `on Err -> …; halt` runs
  compensation statements with already-bound `let`s in scope.

---

## Unified v1 Example (`context load` + `recall` + dynamic `par for` + `dedupe` + `judge`)

```steer
type Finding {
  file: Text,
  issue: Text,
  severity: Text
}

agent fn scan_surface(area: Text, prior_facts: Text) -> [Finding]
  worker any(agy, claude, nebius)
  prompt """
  Architecture brief:
  ${brief}

  Prior institutional facts:
  ${prior_facts}

  Scan ${area} for high-severity bugs and return structured Finding records.
  """

agent fn refute(lens: Text, finding: Text) -> Text
  worker any(claude, codex, nebius)
  prompt """
  Challenge this candidate finding from the ${lens} lens:
  ${finding}
  """

agent fn write_patch(confirmed: [Finding@{security, repro}]) -> Text
  worker any(claude, nebius)
  prompt """
  Produce minimal fixes for the confirmed findings:
  ${confirmed}
  """

mission map_reduce_audit {
  policy audit
  budget 400k tokens, $1.50, 15min

  context brief = load("README.md")
  let prior = recall "auth and session security invariants" top 5 max_age 30d

  let raw = par for area in ["internal/mcp", "internal/acp", "internal/cli"] {
    scan_surface(area, prior)
  }
  let unique = dedupe(raw)
  let confirmed = judge unique by refute("security"), refute("repro") require 2 of 2

  let decision = gate choose "Apply patch for confirmed findings?" of ["apply", "report-only"] within 24h
  if decision == "apply" {
    with cap "write_file(*)" from policy dev {
      let patch = write_patch(confirmed)
      emit patch
    }
  } else {
    emit confirmed
  }

  on BudgetExceeded -> emit unique; halt
}
```

---

## Grammar Summary

```text
program    := (typeDecl | agentFn)* mission
typeDecl   := "type" Name "{" (field ":" Type),* "}"
agentFn    := "agent" "fn" name "(" (param ":" RefinedType),* ")" "->" (Type | "[" Type "]")
              [ "worker" (name | "any(" name,* ")") ]
              [ "costs" "<=" N ["k"] "tokens" ]
              "prompt" """…${param_or_context}…"""
mission    := "mission" name "{" ["policy" name] budget stmt* onHandler* "}"
budget     := "budget" (N["k"] "tokens" | "$" N[".NN"] | N ("min"|"s"|"h")),*
stmt       := "context" name "=" "load" "(" "string" ")"
            | "let" name "=" expr ["retry" N "on" Err]
            | "emit" expr
            | "gate" "human" expr ["within" D]
            | ["let" name "="] "gate" "choose" expr "of" "[" "string",* "]" ["within" D]
            | "if" operand ("==" | "!=") operand "{" stmt* "}"
              ["else" ("{" stmt* "}" | ifStmt)]
            | "with" "cap" "string" "from" "policy" name "{" stmt* "}"
            | "until" "dry" "(" N ")" "{" stmt* "}"
operand    := "string" | name
onHandler  := "on" Err "->" stmt (";" stmt)*      // body may also contain "halt"
expr       := "string" | name | call(expr,*)      // includes builtins: dedupe, split_lines, recall_memory
            | "recall" operand ["top" K] ["max_age" D]
            | "par" "for" name "in" ("[" expr,* "]" | expr) "{" expr "}"
            | "judge" expr "by" call,* "require" K "of" N
```

---

## Full Language Server (`uta mission lsp`)

`uta mission lsp` speaks JSON-RPC 2.0 with `Content-Length` framing over
stdin/stdout (`internal/lsp/server.go`, `internal/cli/missionlsp.go`), giving
VS Code, Neovim, Zed, Helix, and JetBrains live type-, policy-, and cost-aware
intelligence for `*.steer` files:

- **Push diagnostics (`textDocument/didOpen`, `didChange`, `didClose`)** — runs
  the full `steer.Parse` + `steer.Check` + `CheckPolicy` + `CheckCapRaises`
  pipeline on every edit.
- **Canonical formatting (`textDocument/formatting`)** — returns a whole-document
  edit matching `uta mission fmt` (preserving leading `#!` shebangs).
- **Rich hover (`textDocument/hover`)** — over variables, `agent fn`
  declarations and call sites, `type` declarations, `context` bindings,
  `recall`, or `policy` clauses:
  - Inferred static type and `@k` / `@{Lens}` verification refinement (including
    `@0` Q5 provenance notes on `recall` bindings),
  - Active capability grants from `policy <name>` plus enclosing `with cap`
    raises and denied tool rules,
  - Declared `costs <= … tokens` ceilings and JSON-Schema record shapes,
  - **Historical SQLite telemetry (`p50` / `p95` tokens, avg USD, pass rate, and
    `p50` duration)** queried read-only from recorded `subtasks` in `uta.db`:

    ```markdown
    **Historical Telemetry** (14 calls): pass 98% · p50 1,240 tok / p95 3,100 tok · avg $0.0018 · p50 2.1s
    ```

- **Go to definition (`textDocument/definition`)** — jumps to `type`,
  `agent fn`, `context`, `let` / `gate choose` / `par for` bindings (including
  `${slot}` references inside prompt blocks), or straight to
  `.uta/profiles/<policy>.yaml` from a `policy` clause.
- **Scoped completion (`textDocument/completion`)** — completes `steer`
  keywords, declared `agent fn` signatures/cost ceilings, record and built-in
  types, and lexically in-scope bindings (with fallback declaration scanning on
  half-typed buffers).

---

## Zero-Token Testing & Formatting

- **`uta mission test <file.steer> --script <canned.yaml>`** — executes the
  interpreter and JSON-Schema boundary validator against scripted YAML responses
  (zero providers, zero network, zero spend) against a throwaway journal,
  asserting `expect`, per-function `calls`, `gates_fired`, and `max_cost_usd`.
  Pass `--from-session <id>` to derive a regression test automatically from any
  recorded mission run.
- **`uta mission fmt [--write] <file.steer>`** — enforces canonical formatting
  (2-space indentation, normalized clause order and budgets), printing a unified
  diff by default and preserving `#!` shebang lines.
