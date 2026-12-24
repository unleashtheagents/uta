# Workspace isolation, Auto-Worktrees & AI Merge Referee

When a single worker runs or a run is strictly read-only, operating in your
working directory is fast and zero-overhead. When several workers write in
parallel, sharing one directory breaks down immediately:

- one worker reads a file another worker has half-edited;
- a scratch edit or `.git/index.lock` makes a sibling worker's test gate fail;
- concurrent dev/test servers collide on hardcoded localhost ports;
- two workers edit the same file and the later write silently overwrites the
  earlier one;
- a failed subtask leaves broken edits behind in your working tree.

With `uta`'s workspace isolation, parallel subtasks each get a private git
worktree snapshot of your project, hydrated dependencies, and a namespaced port
range. Their gates run inside the isolated worktree, and changes integrate back
into your working directory sequentially — invoking an optional **AI Merge
Referee** if two workers touched overlapping hunks.

```sh
# Explicit worktree isolation for every subtask
uta run -g "add table tests for every package under internal/" --isolate

# Smart auto-isolation: zero overhead for 1-subtask goals, automatic worktrees for parallel waves / races
uta run -g "refactor auth middleware and add integration tests" --auto-isolate --on-conflict referee
```

Or in `uta.yaml`:

```yaml
defaults:
  worker: claude
  isolation:
    mode: auto          # none | worktree | auto
    on_conflict: referee # retry | referee | fail
```

Or across your shell / project: `export UTA_ISOLATION=auto` (or `worktree`).
Isolation requires `git` 2.25+ on `PATH`; the directory itself does not even
have to be a git repository (non-git directories use a private shadow repo).

## Lifecycle of an isolated subtask

```text
your working directory ──snapshot──▶ worktree (+ hydrated deps & port slot)
        ▲                                      │
        │                               worker + gate
        │                                      ▼
        └──── sequential 3-way merge (+ AI Merge Referee on conflict) ◀──┘
```

1. **Private-index snapshot.** `uta` captures your directory exactly as it is
   right now — committed files, uncommitted edits, and untracked files — using
   a temporary private git index stored as an unreferenced commit. Your real
   `HEAD`, index, and branches are untouched.
2. **Worktree + Zero-Copy Dependency Hydration + Port Namespacing.** The
   snapshot checks out under `~/.uta/workspaces/<session>/<subtask>`. Before
   marking the baseline:
   - Heavy ignored dependency directories present in your main workspace
     (`node_modules`, `.venv`, `venv`, `vendor`) are automatically hydrated into
     the worktree (`UTA_ISOLATION_HYDRATE_DEPS=0` disables) so `npm test`,
     `pytest`, and `go test` gates run immediately without copying gigabytes or
     merging ignored dependencies back:
     - **Default (`UTA_ISOLATION_COW` unset):** sub-millisecond zero-copy
       symlinks (`os.Symlink`).
     - **Opt-in Copy-on-Write clones (`UTA_ISOLATION_COW=1`):** atomic
       filesystem reflink clones (`cp -cR` on macOS APFS `clonefile(2)` /
       `cp -R --reflink=always` on Linux Btrfs/XFS `FICLONE`) when parallel
       workers mutate `node_modules` or `.venv`, falling back automatically and
       cleanly to zero-copy symlinks on filesystems without reflink support.
   - Any ignored files matching `.worktreeinclude` (one pathspec per line) or
     `defaults.isolation.include` travel into the worktree, alongside
     `.uta/rules`, `.uta/skills`, `.uta/agents`, `.uta/hooks.json`, and
     `.mcp.json`.
   - Every worker receives `UTA_MAIN_WORKDIR`, `UTA_WORKSPACE`,
     `UTA_WORKER_ID`, `UTA_WORKER_SLOT`, and `UTA_WORKER_PORT_BASE`
     (`19000 + slot*20`) so parallel test suites never collide on ports.
3. **Worker & gate execution.** Tools, hooks, and the subtask's `gate` command
   execute inside the worktree. A failing gate triggers bounded repair turns
   inside the same worktree (watched by `verifyguard`).
4. **Sequential 3-way integration (and AI Merge Referee).** Passing subtasks
   integrate back into your working directory as ordinary uncommitted changes
   (checkpointed first for `uta undo`). Dependent subtasks in the next DAG wave
   start from a fresh snapshot containing upstream merges.

A subtask that fails leaves **zero** changes in your working directory. Under
the `race` strategy, every racer runs in its own worktree and only the first
passing winner integrates.

## Copy-on-Write (CoW) Dependency Cloning (`UTA_ISOLATION_COW=1`)

By default, `uta` hydrates `node_modules`, `.venv`, `venv`, and `vendor` via
symlinks (`<1 ms`, zero extra disk blocks). Symlinks are ideal when parallel
workers only *read* dependencies to compile and run tests — but if a subtask
runs `npm install`, `pip install`, `patch-package`, or writes build artifacts
inside `node_modules/.cache` or `.venv/lib`, mutating a shared symlink can
interfere with sibling workers or your main directory.

Exporting `UTA_ISOLATION_COW=1` (in your shell, `uta.yaml` `env:`, or a
`MissionProfile`'s `env:`) upgrades dependency hydration to **kernel-level
Copy-on-Write directory clones** (`internal/engine/isolation_cow.go`):

```sh
# Clone node_modules / .venv per worktree via APFS clonefile(2) or Linux Btrfs/XFS FICLONE reflinks
UTA_ISOLATION_COW=1 uta run -g "upgrade auth packages and add tests" --auto-isolate --verify 'npm test'
```

How `UTA_ISOLATION_COW=1` behaves across platforms:

- **macOS (APFS):** runs `cp -cR <src> <tmpDst>` (`clonefile(2)`), sharing 100%
  of physical data extents with near-instant metadata creation until a worker
  modifies a specific block.
- **Linux (Btrfs / XFS / bcachefs):** runs `cp -R --reflink=always <src> <tmpDst>`
  (`FICLONE`). `uta` deliberately uses `--reflink=always` (never `--reflink=auto`)
  so `ext4` or cross-volume `tmpfs` mounts never stall on a silent multi-gigabyte
  byte-for-byte copy.
- **Atomic fallback & zero merge-back pollution:** if the underlying filesystem
  or cross-device mount rejects reflinks, `uta` removes any partial `.uta-cow-tmp`
  directory and falls back automatically to `os.Symlink`. Both CoW clones and
  symlinks materialize *before* `MarkBaseline`, so `uta` never merges hydrated
  `node_modules` or `.venv` files back into your git working tree.

## Reconciling overlapping edits (`--on-conflict`)

When two parallel subtasks modify different files — or different regions of the
same file — `uta`'s three-way merge combines both cleanly. When two parallel
subtasks modify the **exact same lines** (or one edits a file the other
deleted), `uta` never dumps raw conflict markers into your tree. Instead,
`on_conflict` (`--on-conflict`) governs reconciliation:

- `retry` *(default)* — discards the conflicting attempt and re-runs the
  subtask in a fresh worktree built on top of the newly landed sibling changes,
  appending a conflict note naming the affected files (`conflict_retries`,
  default `1`).
- `referee` *(AI Merge Referee)* — invokes the synthesizer/judge role to
  semantically combine both workers' versions of each conflicting file inside
  the worktree, verifies zero `<<<<<<<` conflict markers remain, **re-runs the
  subtask's verification `gate`** when present, and integrates the verified
  merge cleanly (falling back to `retry` if the gate fails).
- `fail` — aborts the conflicting subtask immediately with error kind
  `conflict` without touching your working directory.

## Universal `uta undo`

`uta undo` works seamlessly across **all** runs — isolated worktree merges,
native HTTP tool loops (`nebius`, `openai`, `anthropic`, `ollama`), and
in-place external CLI runs (`claude`, `agy`, `codex`, `gemini`):

- Every file an isolated merge or HTTP tool overwrites/removes is checkpointed
  into the content-addressed blob store; in-place CLI runs capture pre/post
  workdir diff snapshots automatically.
- `uta undo --diff` prints a colored unified diff of the session's net changes;
  `uta undo --dry-run` and `uta undo --list` preview; `uta undo [session]`
  restores every touched file (preserving executable permissions such as
  `0o755`) and warns clearly if the very latest session made zero file edits.

## Managing kept workspaces

| `keep` | Kept on disk after subtask completion |
|---|---|
| `on_failure` *(default)* | Only failed subtasks (so partial work can be inspected or salvaged) |
| `never` | None |
| `always` | Every worktree |

```sh
uta workspaces                 # list kept or in-use workspaces on disk
uta workspaces clean           # remove kept workspaces & unregister git worktrees
uta workspaces clean 1a2b3c4d  # clean one session's workspaces
uta workspaces clean --caches  # also clear shadow snapshot caches for non-git dirs
```

## Settings summary

| `uta.yaml` (`defaults.isolation`) | CLI Flag | Default |
|---|---|---|
| `mode: none \| worktree \| auto` | `--isolate`, `--auto-isolate` | `none` (or `$UTA_ISOLATION`) |
| `on_conflict: retry \| referee \| fail` | `--on-conflict <mode>` | `retry` |
| `conflict_retries: N` | — | `1` |
| `setup: [...]` | `--isolate-setup <cmd>` (repeatable) | none |
| `include: [...]` | `.worktreeinclude` file | none |
| `exclude: [...]` | — | none |
| `keep: on_failure \| never \| always` | `--keep-workspaces <policy>` | `on_failure` |
| `env: {UTA_ISOLATION_COW: "1"}` | `UTA_ISOLATION_COW=1` env var | `0` (zero-copy symlinks; `1` = APFS/Btrfs/XFS CoW clone with symlink fallback) |
| `env: {UTA_ISOLATION_HYDRATE_DEPS: "0"}` | `UTA_ISOLATION_HYDRATE_DEPS=0` env var | `1` (hydrate `node_modules`, `.venv`, `venv`, `vendor`) |

Flags exist on `uta run`, `uta pr`, and `uta mission run` (`par for` branches).
Goals fanned out from `uta shell` or `uta serve` honor `$UTA_ISOLATION`.

Trajectory events: `workspace_created`, `workspace_integrated`,
`workspace_conflict`, `workspace_kept`.

## Limits & notes

- **Submodules** are not recursively checked out inside ephemeral worktrees.
- **Post-merge whole-repo verification**: a subtask's `gate` verifies its
  worktree (including AI Merge Referee resolutions); attach `--verify 'go test ./...'`
  on `uta run` or `uta pr` to run a final combined check across the integrated
  tree.
- **Session resumption (`uta resume`)**: HTTP providers (`nebius`, `openai`,
  `anthropic`, `kind: openai`) persist chat transcripts on disk under
  `<state_dir>/chat_sessions`, and `uta resume` automatically constructs a
  **Portable Session Briefing Envelope** across multi-subtask isolated DAGs and
  cross-provider handoffs so follow-up turns always see what was built.
