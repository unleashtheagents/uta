# Workspace isolation

By default every subtask of a run works in the same directory. That is fine
for read-only work and for one worker at a time. With several workers
writing in parallel it breaks down:

- a worker reads a file another worker has half-edited;
- one worker's scratch file makes another worker's gate (`go test`, `npm run
  build`) fail;
- two workers edit the same file and the later write silently wins;
- a failed subtask leaves its broken edits behind for the next one.

With isolation, each subtask gets a private copy of the project — a git
worktree — runs its worker and its gate there, and has its changes merged
into your working directory only when it succeeds.

```sh
uta run -g "add table tests for every package under internal/" --worker claude --isolate
```

or in `uta.yaml`:

```yaml
defaults:
  worker: claude
  isolation: worktree
```

or for every run on a machine or in a project: `export UTA_ISOLATION=worktree`.

Isolation is off unless you ask for it. It needs `git` 2.25 or newer on
`PATH`; the directory itself does not have to be a git repository.

## What happens to one subtask

```
your working directory ──snapshot──▶ workspace ──worker──▶ gate ──▶ merge back ──▶ your working directory
        ▲                                                             │
        └────────── dependent subtasks start from here ◀──────────────┘
```

1. **Snapshot.** uta captures the directory as it is right now: committed
   files, your uncommitted edits and untracked files. Your index, branches
   and `HEAD` are not touched — the snapshot is built in a private index and
   stored as an unreferenced commit.
2. **Workspace.** The snapshot is checked out as a git worktree under
   `~/.uta/workspaces/<session>/<subtask>`. The worker starts there and sees
   the project's real history.
3. **Worker and gate.** The worker's tools, the permissions gate's hooks and
   the subtask's `gate` command all run in the workspace. A gate that fails
   re-runs the worker in the same workspace, as before.
4. **Merge back.** When the subtask and its gate succeed, the files it
   changed are merged into your working directory. They arrive as ordinary
   uncommitted changes: nothing is committed or staged.
5. **Next subtasks.** A subtask that `needs:` this one starts after the
   merge, from a fresh snapshot that contains it.

A subtask that fails changes nothing in your working directory.

With the `race` strategy every racer works in its own workspace and only the
winner is merged.

## What a workspace contains

Everything git would track: tracked files (with your uncommitted edits) and
untracked files that no ignore rule covers.

Ignored files are **not** copied in, and ignored files a worker creates are
**not** merged back. That keeps `node_modules/`, build output and caches out
of the copy — and it means a fresh workspace has no installed dependencies
and no `.env`. Two settings deal with that:

```yaml
defaults:
  isolation:
    mode: worktree
    setup:                      # run in each fresh workspace, before the worker
      - npm ci
      - ln -s "$UTA_MAIN_WORKDIR/.venv" .venv
    include: [".env", "dist"]   # ignored paths to copy in and merge back anyway
    exclude: ["*.snap"]         # paths never copied in or merged back
```

- `setup` commands run through `sh -c` in the workspace. They see
  `UTA_MAIN_WORKDIR` (your working directory) and `UTA_WORKSPACE`. A setup
  command that fails fails the subtask before any tokens are spent. Have
  them create only ignored files; anything else counts as the subtask's
  change and is merged back.
- `include` and `exclude` take git pathspecs relative to the working
  directory. Included paths are copied into every workspace, so include a
  config file, not a dependency directory.

When a worker leaves ignored files behind, the progress output names them
(`ignored paths were not merged back: dist/`) so a deliverable written to an
ignored directory is not lost silently.

uta's own state directory (`.uta/`: database, blobs, approval markers) never
enters a workspace. The files workers read from it — `.uta/rules`,
`.uta/skills`, `.uta/agents`, `.uta/hooks.json` — and `.mcp.json` travel
with the workspace even when they are untracked or ignored. The shared
context directory (`$UTA_CONTEXT_DIR`) stays shared: workers reach it by its
absolute path.

## When two subtasks change the same file

Merging compares three versions of each changed file: the snapshot the
subtask started from, what your working directory holds now, and what the
subtask produced.

| Working directory since the snapshot | Result |
|---|---|
| unchanged | the subtask's version is copied in |
| changed in other lines | three-way merge; both changes are kept |
| changed in the same lines, or deleted on one side | conflict |

A conflict never leaves markers in your files, and the merge is all or
nothing: either every file of the subtask lands or none does. What happens
next is `on_conflict`:

- `retry` (the default): the subtask runs again in a fresh workspace that
  already contains the other change, with a note in its prompt naming the
  files. One re-run by default; `conflict_retries` raises that.
- `fail`: the subtask fails with error kind `conflict`.

The same check protects edits you make by hand while a run is going: they
are merged with the subtask's, or reported as a conflict, never overwritten.

## Undo

`uta undo` works for isolated runs. Every file a merge overwrites or removes
is checkpointed first, so `uta undo --diff` shows what the run changed in
your working directory and `uta undo` reverts it.

## Workspaces that stay on disk

| `keep` | Kept after the subtask |
|---|---|
| `on_failure` (default) | the workspace of a subtask that failed, so its work can be inspected or finished by hand |
| `never` | nothing |
| `always` | every workspace |

A subtask that was cut short — you pressed Ctrl-C, a sibling won the race —
is not kept under `on_failure`.

```sh
uta workspaces                 # what is on disk, and for which project
uta workspaces clean           # remove them and unregister the worktrees
uta workspaces clean 1a2b3c4d  # one session's
uta workspaces clean --caches  # also the snapshot caches of non-git directories
```

`clean` skips the workspaces of a run that is still going unless `--force`
is given.

## Per-subtask override

```yaml
defaults:
  isolation: worktree
subtasks:
  - id: survey
    prompt: "List every exported function without a test."
    isolation: none        # read-only: runs in the working directory
  - id: tests
    needs: [survey]
    prompt: "Write the missing tests."
```

`isolation: worktree` on a subtask does the reverse in a run that is not
isolated by default.

## Directories that are not git repositories

For a plain directory uta keeps a private "shadow" repository under
`~/.uta/workspaces/.shadow/` and takes its snapshots there. Nothing is
created in the directory itself — no `.git`. Without a `.gitignore` every
file is copied into each workspace, so add one (or `exclude`) if the
directory holds large generated trees.

## Settings

| `uta.yaml` (`defaults.isolation`) | Flag | Default |
|---|---|---|
| `mode: none \| worktree` | `--isolate`, `--isolate=false` | `none` (or `$UTA_ISOLATION`) |
| `setup: [...]` | `--isolate-setup <cmd>` (repeatable) | none |
| `include: [...]` | — | none |
| `exclude: [...]` | — | none |
| `on_conflict: retry \| fail` | — | `retry` |
| `conflict_retries: N` | — | `1` |
| `keep: on_failure \| never \| always` | `--keep-workspaces` | `on_failure` |

Flags win over the workflow file, which wins over `$UTA_ISOLATION`. The
flags exist on `uta run` and `uta pr`; goals fanned out from `uta shell`
follow `$UTA_ISOLATION`.

Trajectory events: `workspace_created`, `workspace_integrated` (the changed
paths, which were merged, what was left behind), `workspace_conflict`,
`workspace_kept`.

## Missions

`uta mission run <file> --isolate` gives every branch of a `par for` its
own workspace. Everything the branch's body does runs there: its calls,
the verifiers of a `judge` inside it, the attempts of a `retry`.

```sh
uta mission run fanout.steer --isolate
```

- A branch merges into the working directory as soon as its body has
  succeeded, in the order the branches finish.
- A merge that collides with a sibling's re-runs the body on a fresh
  workspace that already holds the sibling's change, with a note in the
  prompt that names the colliding files. It is re-run once; a second
  collision fails the branch.
- `--isolate-setup` and `--keep-workspaces` work as for `uta run`. A
  mission has no workflow file, so the other settings keep their defaults.
- A `par for` that fails keeps the work of the branches that succeeded.
  `--resume-session` then replays those branches from the journal and runs
  only the others again.
- A branch whose calls finished but whose workspace was never merged is
  run again on resume. Its recorded results are not reused, because the
  file changes that went with them are gone.
- A `par for` nested inside a branch shares that branch's workspace; only
  the outermost one gets private checkouts.
- Statements outside a `par for` run in the working directory as before.

## Limits

- **Submodules and nested repositories** are not populated in a workspace,
  and changes inside them are not merged back.
- **Symbolic links** are carried over, but `uta undo` does not restore a
  link a merge replaced.
- **Resuming a worker's conversation.** `uta resume` runs in the working
  directory. A CLI such as claude stores a conversation under the directory
  it started in and cannot continue one that started in a workspace. nebius
  and `kind: openai` providers hold the conversation in the running uta
  process, so they continue within one `uta shell` session but not from a
  new process.
- **Scope.** Isolation covers the fan-out, DAG and race strategies of `uta
  run`, `uta pr` and the shell, and the branches of `par for` in `uta
  mission run`. `uta improve` and `uta audit` still share the working
  directory.
- **Verification after the merge.** A gate proves a subtask's changes in its
  own workspace, not in combination with what was merged alongside it. Use a
  dependent subtask's gate, or `--verify`, for the combined check.
- **Windows.** `setup` and `gate` commands need `sh` on `PATH`, as gates
  always have.
- Workers can still run any git command; a branch a worker creates in its
  workspace stays in your repository after the workspace is gone.
