# uta shell — the interactive AI Director control plane

`uta shell` (alias: `uta repl`, or simply bare `uta` in an interactive
terminal) is a persistent, terminal-style prompt on top of the orchestration
engine. Where `uta run` is one shot, the shell is a live session: type a goal,
review or unleash the DAG plan, type again and the same conversation
continues — every turn after the first resumes the prior session, even when
you switch agents mid-stream.

## Interactive terminal ergonomics

The built-in pure-Go terminal reader (`internal/cli/lineedit.go`) and output
renderer include:

- **Tab completion (`Tab`)** — completes `/commands`, `@<agent>` provider
  names, `@<file>` and `@<dir>/` workspace paths, provider names after
  `/worker`, and installed MissionProfile names after `/mode`.
- **Bracketed multi-line paste** — pasting a multi-line stack trace, diff, or
  log snippet inserts cleanly into the current prompt buffer instead of
  triggering separate agent runs per newline.
- **Persistent command history** — Up/Down arrow history persisted across
  sessions in `<state_dir>/shell_history`, plus Emacs editing keys (`Ctrl-A`,
  `Ctrl-E`, `Ctrl-W`, `Ctrl-U`, `Ctrl-K`).
- **Code-safe Markdown wrapping & TTY ANSI styling** — prose wraps cleanly to
  terminal width while fenced ```` ``` ```` code blocks and `|` tables keep
  100% of their indentation, with subtle ANSI highlighting for headings,
  fenced blocks, and inline code on color TTYs.
- **Multi-lane live progress & transparent route indicator** — every turn shows
  whether `uta` chose a fast single-worker turn (`[uta] route: direct turn` —
  use `/fanout <goal>` to force DAG planning) or multi-agent orchestration
  (`[uta] route: director dag` — use `/direct on` for low-latency chat), and
  parallel waves display per-subtask worker lanes, active tool calls, file
  diffs, and elapsed durations (`(1.4s)`).

## The whole interface, abstractly

Every line you type at the `uta>` prompt is one of **four things**:

```text
text          a goal — uta plans it, fans it out to agents, synthesizes an answer
@name text    the same, but routed to one specific agent (or @file attached)
/command      control — steer the shell, Plan Studio, modes, models, and diffs
!command      local — run it directly in your terminal; no agents involved
```

Plain text is *conversation*, `/` is *control*, `!` is *escape to the local
shell*, and `@` is *addressing & context attachment*. The slash commands are a
**superset** of what single-agent CLIs (`claude`, `agy`, `codex`, `gemini`)
offer in their own REPLs — `/clear`, `/model`, `/tools`, `/compact`, `/diff`,
`/rewind` work as expected — plus AI Director controls only a multi-agent
coordinator can provide: interactive **Director Plan Studio** (`/studio`),
switching workers mid-conversation, cross-agent `@agent` turns, and `.steer`
missions.

The control commands split into three groups:

| Group | Commands | What they steer |
|---|---|---|
| conversation | `/new` `/clear` `/compact` `/use` `/resume` `/sessions` `/direct` `/fanout` `/diff` `/rewind` `/image` | *which* conversation you're in, direct vs fan-out execution, and workspace rollback |
| agent & director control | `/grill` `/run` `/steer` `/studio` `/plan` `/agents` `/worker` `/model` `/nebius` `/tools` `/mode` `/skills` `/permissions` `/cost` `/mission` `/status` | *how* requirements are interviewed, saved plans executed, or waves steered mid-flight, *who* works, on *what model*, under *which rules* |
| terminal | `/cd` `/help` `/exit` | the shell itself |

## Hello world (with cross-agent handoff & Plan Studio)

```text
$ uta shell
[uta] shell — text talks to agents, /commands control them, !commands run locally. /help for details, /exit to leave.
[uta] worker: claude   mode: (none)   agents detected: agy, claude, codex, nebius

uta> /studio on
Director Plan Studio on: planned turns pause so you can inspect/edit workers, gates, or subtasks before execution.

uta> audit @internal/auth/ and add missing table tests
  ┌─ Director Plan Studio (2 subtask(s)) ─────────────────────────────
  │ Wave 1
  │ [s1] @claude   Audit internal/auth/ for edge cases
  │ Wave 2
  │ [s2] @claude   Add table-driven unit tests  (needs: s1)
  └─────────────────────────────────────────────────────────────────────
  [Enter/y] unleash  [w id=agent] worker  [g id=cmd] gate  [e id] edit  [a title] add  [x id] drop  [n] cancel > w s1=agy
  ...
  > g s2=go test ./internal/auth/...
  > y
[uta] ✓ [s1] @agy     Audit internal/auth/ for edge cases (2.3s)
[uta] ✓ [s2] @claude  Add table-driven unit tests (4.1s)

[uta] session 4f6c1b2a status=completed

uta [4f6c1b2a]> @codex review the new tests and run race detection
...routed to codex with a Portable Session Briefing Envelope carrying the prior goal, subtask outcomes, and synthesized answer...

uta [4f6c1b2a]> /diff
...colored unified diff of every file touched...

uta [4f6c1b2a]> /exit
```

## Starting the shell

```sh
uta                                    # bare `uta` in a TTY opens the shell (runs setup first if 0 providers)
uta shell                              # first detected provider becomes the worker (nebius preferred when configured)
uta shell --direct                     # start in low-latency direct mode (1 worker with tools, no planner; /fanout for big goals)
uta shell --worker claude              # pin the initial worker
uta shell --session 1a2b3c4d           # re-enter an existing conversation
uta shell --pre-approve Read,Bash      # tools pre-approved for every turn
uta shell --mode dev                   # start under an embedded or custom MissionProfile
```

Per-turn limits mirror `uta run`: `--max-parallel`, `--max-subtasks`,
`--subtask-timeout`, `--timeout`. Workspace isolation in the shell honors
`$UTA_ISOLATION` (`worktree` or `auto`).

## Command reference

| Input | Effect |
|---|---|
| `<text>` | Send a goal to the active agent. First input starts a run; later inputs resume the session. |
| `@<agent> <text>` | Route one turn to a specific agent (`@agy`, `@claude`, `@codex`, `@nebius`, `@gemini`, etc.) without changing the default worker. |
| `@<file> <text>`, `... @dir/ ...` | Attach a file (or directory listing) to the goal, leading or inline (`"compare @pkg/a.go with @README.md"`). Known agent names route instead. |
| `/grill <goal>` | Run a strictly read-only **pre-flight adversarial requirements interview** (`uta plan --interview`), optionally edit the resulting DAG in Director Plan Studio, and save a versionable `.uta/plans/<slug>.md` artifact ([`docs/race-and-plan.md`](race-and-plan.md)). |
| `/run <plan-file>` | Execute a saved `.uta/plans/<slug>.md` plan artifact immediately inside the shell using your active worker, mode, and workdir (equivalent to `uta run --plan-file <path>`). |
| `/steer <note>` | Post a **live mid-flight operator steering note** to the active (or most-recent) session via the SQLite Whiteboard (`steer:notes:<sessionID>`). Active wave workers finish undisturbed; every subsequent DAG wave and final synthesis receives your `## Live Operator Steering` directive (works even from a second terminal attached to the same workspace DB!). |
| `/steer pause` | Request a **clean pause-after-wave** (`steer:pause:<sessionID>`) on an active DAG run. The current wave finishes and integrates cleanly, remaining downstream waves pause without wasting tokens, and completed `result_ref` outcomes stay ready for `uta run --resume-session <id>`. |
| `/studio [on\|off]` | Toggle interactive **Director Plan Studio** before planned fan-out turns so you can inspect waves, reassign workers (`w`), attach gates (`g`), edit (`e`), add (`a`), or drop (`x`) subtasks before execution. |
| `/plan [on\|off\|<goal>]` | With no args or `on`/`off`, toggles Director Plan Studio. With `<goal>`, previews 90/10 Nemotron tier routing (planner, worker, sentinel) without running. |
| `/direct [on\|off]` | Toggle direct mode: each input goes straight to one worker with the full tool set + institutional memory/whiteboard context, skipping planner and synthesis (`uta direct>`). History auto-compacts past threshold. |
| `/fanout <goal>` (alias `/orchestrate`) | Run one goal through full DAG planning + parallel workers + synthesis, even while `/direct` is on. |
| `/compact` | Compact and reset the active conversation context window so the next input starts fresh. |
| `/image <png\|jpg> [question]` (alias `/see`) | Nemotron 3.5 Super-VL analyzes the screenshot or diagram and attaches its findings to your next goal. |
| `/diff` | Colored unified diff of every file the last turn changed (works across both HTTP tool loops and external CLI providers). |
| `/rewind` (alias `/undo`) | Restore every file the last run touched (`uta undo`), preserving file modes. |
| `/cost` | Per-tier Nebius Token Factory cost and counterfactual savings report for the last run (`uta nebius cost`). |
| `/permissions` (alias `/perms`) | Display effective `allow` / `ask` / `deny` tool rules and their source files. |
| `/skills` (alias `/rules`) | List discovered workspace rules (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`) and `SKILL.md` playbooks. |
| `/nebius [status\|models\|route <goal>\|<tier>]` | Inspect the 5 NVIDIA Nemotron tiers, preview tier routing, or switch the active worker to `nebius` pinned to `<tier>` (`ultra`, `super`, `nano`, `lightning`, `vl`). |
| `/new`, `/clear` | Detach from the current session so the next input starts a fresh run. |
| `/use <id>`, `/resume <id>` | Attach to any existing session (short IDs from `/sessions` work). |
| `/sessions [n]` | List recent sessions (default 10). |
| `/agents` (alias `/providers`) | List registered providers, availability, and model pins (`*` marks the active worker). |
| `/worker [name]` | Show or switch the active worker provider. |
| `/model [m\|default]` | Show or pin the model for the active worker (`ANTHROPIC_MODEL`, `GEMINI_MODEL`, `AGY_MODEL`, `NEBIUS_MODEL`, or `<NAME>_MODEL` / `VAR=value`). |
| `/tools [t,...\|none]` | Show or set tools pre-approved for every turn. |
| `/mode [name\|none]` | Show, switch, or clear the active MissionProfile (`default`, `dev`, `ops`, `audit`, `research`, or custom). |
| `/mission [check\|run] <file.steer>` | Static-check or execute a [`.steer` program](steer.md) using the shell's worker, workdir, and mode env (runs as its own session without clobbering the attached conversation). |
| `/status` | Worker, session, model, tools, mode, workdir, and project scope at a glance. |
| `!<command>` | Run a local shell command in the workdir. |
| `/cd [dir]` | Show or change the workdir agents operate in. |
| `/help` | Full command reference. |
| `/exit` | Leave the shell (`exit`, `quit`, `/quit`, and `Ctrl-D` also exit). |

## Behavior notes

- **Portable cross-agent session continuity.** HTTP providers (`nebius`,
  `openai`, `anthropic`, `openrouter`, `groq`, `ollama`, `kind: openai`)
  persist their chat histories on disk under `<state_dir>/chat_sessions`.
  Whenever a follow-up turn crosses a multi-subtask DAG or switches providers
  (via `/worker` or `@<agent>`), `uta` automatically synthesizes a **Portable
  Session Briefing Envelope** containing the prior goal, all subtask outcomes,
  and the synthesized final answer so the new agent picks up with full context.
- **Unified governance in every turn.** Spend caps (`uta limits`), `.uta/permissions.yaml`
  tool gates, MissionProfile capabilities, Sentinel monitoring, and OS
  sandboxing (`Seatbelt` / `bubblewrap`) apply identically to shell turns,
  resumes, and `/mission` runs.
- **Cross-terminal live mid-flight steering (`/steer`).** Because `/steer <note>`
  and `/steer pause` write structured JSON to SQLite WAL Whiteboard keys
  (`steer:notes:<sessionID>` and `steer:pause:<sessionID>`), you can open a
  second `uta shell` window (or `uta serve --web`) while a multi-wave `uta` DAG
  is running in another terminal, attach with `/use <id>` (or target the latest
  session automatically), and inject high-priority guidance or pause cleanly at
  the next wave boundary without hitting Ctrl-C.
- **Ctrl-C cancels the active turn, not the shell.** At an idle prompt, Ctrl-C
  clears the current input line; during a turn, it cancels execution cleanly
  and returns to `uta>`.
