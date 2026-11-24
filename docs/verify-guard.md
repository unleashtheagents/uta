# The verify guard

When a check fails, uta asks a worker to repair the code and runs the check
again. A model that is asked to turn a red check green has shortcuts that
fix nothing: delete the failing test, mark it skipped, add a lint
suppression, edit the CI configuration. The check then passes and the bug is
still there.

The verify guard closes those shortcuts. It is deterministic: no model
judges the repair. Before the first repair turn it takes a snapshot of the
files that make up the project's checks; after every repair turn it compares
the working directory with that snapshot.

```
[uta] verify failed (exit 1) — repairing, attempt 1/2…
[uta] verify guard: the repair weakened the checks (1 undone, 0 left for the worker):
[uta]   calc/calc_test.go: test functions went from 2 to 1 (restored)
[uta] verify failed (exit 1) — repairing, attempt 2/2…
[uta] verify passed after 2 repair attempt(s): go test ./...
```

It is on by default wherever uta repairs against a check:

| Where | The check |
|---|---|
| `uta run --verify '<cmd>'`, `uta pr --verify '<cmd>'` | the command |
| a workflow subtask with `gate:` and `retry_producer: true` | the gate |
| `uta improve --verify '<cmd>'` | the command, as each idea's gate |
| `uta pr watch` | the pull request's CI checks ([pr-watch.md](pr-watch.md)) |

## What it watches

Only repair turns. The first turn of a run is the work itself, and it may
write, change and delete tests freely. The snapshot is taken when the first
check has failed, so the checks as they stand at that moment are what the
repair has to satisfy.

Three kinds of rules, applied per file:

| Rule | Violated when | Example |
|---|---|---|
| `keep` | a count goes down, or the file is deleted | test functions in `*_test.go` |
| `limit` | a count goes up | `t.Skip(` calls, `//nolint` comments |
| `frozen` | the file changes or is deleted | `.github/workflows/**` |

What is not a violation: adding tests and test files, editing the body of a
test, changing ordinary code, adding a new workflow file.

## What happens on a violation

- **Files that are checks themselves** (anything with a `keep` rule, and
  frozen files) are put back exactly as they were. The worker is told what
  was undone and why.
- **Ordinary code** is never rewritten by the guard, because the real fix
  may be in the same file. A suppression added to it is reported to the
  worker, and as long as it is there a passing check **does not count**:

```
[uta] verify passes only with weakened checks — repairing, attempt 2/2…
[uta] verify not accepted after 2 repair attempt(s): golangci-lint run passes only with weakened checks:
[uta]   calc/calc.go: suppressions went from 0 to 1
```

In a workflow, the same thing is recorded as a `gate_tampered` event and the
gate is recorded as failed.

## The rules are data

The guard knows no language. What counts as a check is a rules file; the
built-in one covers Go, JavaScript and TypeScript, Python, Rust and
Solidity tests, common lint suppressions, and CI and linter configuration.
It is in the source tree as `internal/verifyguard/default.yaml`.

A project adds to it, or replaces parts of it, in `.uta/verifyguard.yaml`
(or `~/.uta/verifyguard.yaml` for every project of a user):

```yaml
# Layered over the built-in rules. A group with the name of a built-in
# group replaces it; other groups are added.
groups:
  - name: feature files
    files: ["features/**/*.feature"]
    keep:
      scenarios: '(?m)^\s*Scenario( Outline)?:'

  - name: snapshot tests
    files: ["**/__snapshots__/**"]
    frozen: true

  - name: Rust tests        # this project has no Rust; switch the group off
    disabled: true

ignore:
  - "third_party/**"
```

With `extends: none` only the file's own groups apply.

| Key | |
|---|---|
| `files` | Path patterns relative to the project root. `*` stays within one directory, `**` crosses directories, `**/` also matches the root, `{a,b}` is either. |
| `keep` | Label → regular expression (Go syntax, matched against the whole file; start with `(?m)` for line anchors). |
| `limit` | Label → regular expression. |
| `frozen` | `true`: the file must not change. Cannot be combined with `keep` or `limit`. |
| `disabled` | `true`: drop the group. |
| `ignore` | Paths the guard never looks at. `.git` and `.uta` are always skipped. |

A rules file that does not load stops the command. A guard that silently
fell back to other rules would not be one.

## Turning it off

A repair sometimes has to change a test, for instance when the test itself
was wrong. Then:

```sh
uta run -g "..." --verify 'go test ./...' --no-verify-guard
UTA_VERIFY_GUARD=off uta improve --verify 'npm test'
```

## Limits

- It counts; it does not understand. A repair that changes an expected
  value so a wrong result passes keeps every count the same and is not
  detected. Review still matters.
- Counts are per file. Moving a test to another file during a repair turn
  looks like a removal in the old file, and the old file is restored.
- A new file can break a `limit` (a new test file that only skips) but is
  never deleted by the guard; the worker is told to fix it.
- Check files larger than 4 MiB are compared but cannot be restored.
- It covers what the rules name. A check implemented somewhere the rules do
  not look (a custom script, a Makefile target) is not protected until you
  add a group for it.
