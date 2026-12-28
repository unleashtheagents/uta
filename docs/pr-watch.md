# uta pr watch

`uta pr` ends when the pull request is created. `uta pr watch` picks up from
there: it waits for the CI checks, and while one fails it repairs the code
and pushes, until the checks pass or a limit is reached.

```sh
uta pr -g "add rate limiting middleware" --verify 'go test ./...'
uta pr watch --verify 'go test ./...'
```

```
[uta pr] watching PR #142 (uta/add-rate-limiting-middleware) https://github.com/acme/api/pull/142
[uta pr] checks: 3 passed, 0 failed, 2 running…
[uta pr] 1 check(s) failed on PR #142:
[uta pr]   ci / test  https://github.com/acme/api/actions/runs/7781/job/90122
[uta pr] repairing, fix 1/2…
[uta pr] pushed 4c1e9a07; waiting for the checks to run again…
[uta pr] all 5 check(s) of PR #142 pass after 1 fix(es).
```

## What one round does

1. Ask GitHub for the checks of the pull request's latest commit, and wait
   while any is still running.
2. All pass: done, exit 0.
3. One failed: fetch the log of the failed steps (`gh run view
   --log-failed`), cut it to its end, scrub secret-shaped strings.
4. Run one worker turn with the check names and the log.
5. Compare the result with the [verify guard](verify-guard.md).
6. With `--verify`, run that command locally and repair until it passes.
7. Commit (`uta: fix failing checks (<names>)`) and push to the pull
   request's branch.
8. Wait until GitHub shows the pushed commit and its checks, then go to 1.

## Before it starts

The pull request's branch must be checked out, with no uncommitted changes,
at exactly the commit GitHub has as the pull request's head. That way a fix
is one commit on top of what CI tested, and contains nothing else. If one of
these does not hold, the command says which and stops.

Without an argument the pull request of the current branch is watched;
otherwise pass a number, a URL or a branch.

## What it will not do

- **Force-push, or push anywhere else.** It runs a plain `git push` to the
  pull request's own branch. If the branch moved on the remote, the push
  fails and the fix stays committed locally.
- **Change anything on GitHub.** It reads the pull request, its checks and
  the run logs. It does not comment, approve, merge or re-run.
- **Work on a pull request from a fork.** The CI output of someone else's
  branch is not input you control.
- **Follow instructions in a CI log.** The log is handed to the worker as
  marked data. This lowers the risk; it does not remove it, which is one
  reason forks are refused.
- **Push a fix that weakens the checks.** A deleted or skipped test and an
  edited workflow file are undone. A fix that still relies on a lint
  suppression is not pushed; the changes stay in the working tree for you
  to look at. `--no-verify-guard` hands that decision back to you.
- **Push while the local check fails**, when `--verify` is given.

## Flags

| Flag | Default | |
|---|---|---|
| `--max-fixes` | 2 | Repairs to push before giving up. |
| `--verify '<cmd>'` | none | Run locally after each repair, before the push. |
| `--verify-retries` | 2 | Local repair attempts per fix. |
| `--worker` | first available | Provider for the repair turns. |
| `--pre-approve` | none | Tools allowed without prompting. |
| `--poll` | 20s | How often to ask GitHub. |
| `--timeout` | 45m | Give up when the checks have not finished. |
| `--settle` | 90s | How long to wait for checks to appear after a push. |
| `--dry-run` | off | Show the failing checks and what a worker would be given; change nothing. |
| `--no-verify-guard` | off | Let repairs change tests, suppressions and CI configuration. |

Exit status: 0 when the checks pass (or the pull request has none), 6 when
they still fail, 8 when they did not finish within `--timeout`.

## Stacked PRs & Crash Recovery (`uta pr --stack`, `uta pr stack resume`)

For multi-wave DAG workflows, `uta pr --stack` turns each topological wave into
its own chained branch and GitHub pull request (`wave 1 -> main`,
`wave 2 -> wave 1`, …), persisting stack state under
`.uta/pr-stacks/<stack-id>.json`:

```sh
# Create a stacked PR chain from a workflow DAG
uta pr --stack -f examples/workflows/wordlab.yaml --verify 'go test ./...'

# Inspect wave branches, sync state, and PR statuses
uta pr stack status

# Cascade git rebase --onto across downstream waves after an upstream update
uta pr stack sync --dry-run
uta pr stack sync

# Resume an interrupted stack from the first incomplete wave
uta pr stack resume <stack-id>
```

### Per-wave durability & resume safety

- **Incremental persistence:** `.uta/pr-stacks/<stack-id>.json` is saved before
  wave execution and updated after every committed, pushed, and PR-created wave
  (recording `status` in `pending` / `committed` / `pushed` / `completed`,
  `head_oid`, `pushed`, `pr_number`, `pr_url`, and upstream `task_summaries`).
  `uta pr stack sync` (`CascadeRebase`) also saves after every rebased wave so
  a conflict on wave `K` preserves progress on waves `1..K-1`.
- **Zero wasted tokens on resume:** `uta pr stack resume <stack-id>` skips
  waves already marked `completed`, restores upstream task summaries into
  downstream prompts, and skips re-running agents for waves already recorded as
  `committed` or `pushed` (proceeding straight to push / PR creation when the
  local branch head matches the recorded `head_oid`).
- **Branch & working-tree guards:** Resume refuses to run on a dirty working
  tree, refuses to overwrite a pending wave's local branch that already has
  unrecorded commits ahead of its base, and refuses to clobber a recorded
  committed/pushed branch whose local `HEAD` diverged from `head_oid`.
- **Resume flags:** Supports `--workdir`, `-f`/`--file` (defaults to the
  workflow recorded in the stack), `--worker`, `--title`, `--verify`,
  `--verify-retries`, `--draft`, `--dry-run`, `--pre-approve`,
  `--subtask-timeout`, `--timeout`, plus isolation and verify-guard flags.

## Limits

- It needs the GitHub CLI (`gh`), signed in for the repository.
- Logs are fetched for GitHub Actions jobs. For checks reported by another
  CI system the worker gets the check names and links only.
- It answers failing checks. It does not read or answer review comments.
- Repair turns run with the permissions you give them (`--pre-approve`,
  `.uta/permissions.yaml`). Unattended runs execute commands a model
  chose; give them only what the repair needs.
- Each fix is a commit on the pull request. `--max-fixes` bounds how many.
