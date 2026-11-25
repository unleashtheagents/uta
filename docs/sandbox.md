# The sandbox

A model that may run shell commands can do whatever you can. Permission
rules that match the text of a command (`run_command(go test *)`) do not
change that much: a command line says little about what it will do, and a
test suite the model wrote runs whatever the model put in it.

The sandbox draws the line where it can be enforced, at the operating
system. It covers what uta executes itself:

| | What happens |
|---|---|
| A model's command (`run_command`) | runs inside an OS sandbox: Seatbelt on macOS, bubblewrap on Linux |
| A verify command (`--verify`), a workflow `gate:` | the same. The operator wrote the command, but it executes what the model wrote |
| The file tools (`read_file`, `write_file`, `edit_file`, `list_dir`, `search_files`, `glob`) | follow the same path rules, after resolving symbolic links |
| The environment of every such command | is filtered: variables whose names look like secrets are not passed on |

It is on by default. `uta sandbox show` says what applies in the current
directory, and tests it:

```
$ uta sandbox show
sandbox:   on (seatbelt) — a test command was confined
mode:      auto
network:   local (this machine only)
checks:    verify commands and workflow gates run in the sandbox
workdir:   /Users/me/project
rules:     built-in rules

a command may write:
  /Users/me/project
  /private/var/folders/…/T/uta-sandbox-2104632793
  /Users/me/.uta/sandbox-cache

read-only inside those:
  /Users/me/project/.git/hooks
  /Users/me/project/.git/config

hidden (only what exists on this machine is listed):
  /Users/me/.ssh
  /Users/me/.aws
  …
```

"A test command was confined" is meant literally: uta runs a probe that must
succeed in writing where it may and must fail where it may not. A sandbox
that is installed but does not work is reported as not working.

## What a command can do

- **Write** the working directory, a private temporary directory (`$TMPDIR`)
  and uta's sandbox cache. Everything else is read-only, `/tmp` included.
- **Not write** `.uta/` in the working directory, `.git/hooks` and
  `.git/config`. These are the files uta and git read later to decide what
  to run outside the sandbox: permission rules with their hooks, these
  sandbox rules, the verify guard's rules, git hooks. The rest of `.git` is
  writable, so a worker can commit.
- **Read** everything except the files that hold credentials (`~/.ssh`,
  `~/.aws`, `~/.config/gh`, `~/.npmrc`, browser profiles, the login files of
  other agents, …) and uta's own home with its API keys.
- **Reach** this machine over the network and nothing else. That is what a
  test suite that starts a server on `127.0.0.1` needs.
- **See** the environment without variables named like secrets (`*_KEY`,
  `*_TOKEN`, `*SECRET*`, `*PASSWORD*`, `SSH_AUTH_SOCK`, …). The keys uta
  itself runs with do not reach a command.

It also has no terminal (it cannot type into the one you started uta from),
cannot signal or inspect processes outside the sandbox, and on macOS cannot
ask another application to act for it (`open`, Apple events, `launchctl`).

The model is told. The description of `run_command` says that commands are
confined and how, and a command that fails with a permission or network
error gets a note saying the sandbox may be the cause. Without that, a model
spends its turns trying to get around an error it cannot explain.

## Try a command

```
uta sandbox exec -- go test ./...
uta sandbox exec -- 'npm ci && npm test'
```

runs a command exactly the way an agent's command would run, and exits with
its exit code. Use it when a verify command passes in your shell and fails
under uta: you see which file it could not write or which variable it
misses.

## Rules

Rules are layered: uta's built-in rules, then `~/.uta/sandbox.yaml`, then
`<workdir>/.uta/sandbox.yaml`. Each file adds to the ones before it.
`uta sandbox init` writes a commented starter file.

```yaml
version: 1
mode: auto        # off | auto | require
network: local    # none | local | full
checks: true      # verify commands and gates run in the sandbox too

write:            # more places a command may write
  - "../shared-fixtures"
deny_write:       # places inside a writable path that stay read-only
  - "migrations"
deny_read:        # places a command and the file tools cannot see
  - ".env*"
  - "secrets"
read:             # readable again although a rule hides them
  - "~/.config/gh"

env:
  keep: ["MY_TEST_TOKEN"]   # passed on although its name looks like a secret
  drop: ["INTERNAL_*"]
  set:
    CI: "true"
```

**Paths** are absolute, start with `~/`, or are relative to the working
directory. `*`, `?` and `[..]` match inside one path segment and are expanded
against the files that exist when a command starts. Placeholders:
`{workdir}`, `{tmp}`, `{cache}`, `{uta_home}`, `{git_dir}`,
`{git_common_dir}`, `{runtime_dir}`; an entry whose placeholder has no value
on this machine is skipped.

**How the rules decide.** Everything can be read and nothing can be written,
except as listed. For any file, the deepest path that contains it decides;
when a deny and an allow name the same path, the deny decides. So
`deny_read: [secrets]` with `read: [secrets/public]` hides `secrets/` and
shows `secrets/public/`.

**Modes.** `auto` confines commands where the system can and says once where
it cannot. `require` refuses to run a command that cannot be confined; use
it for unattended runs. `off` runs everything as before the sandbox existed.
For one invocation: `uta --sandbox off run …`, or `UTA_SANDBOX=require`.
The flag decides over the variable, the variable over the rules files.

**`extends: none`** in a rules file drops everything that came before it,
including the built-in lists of credential files and secret variable names.
Three things are not in any rules file and always hold while the sandbox is
on: `.uta/` in the working directory and uta's database are not writable,
uta's home is not readable, and `$TMPDIR` and the sandbox cache are writable.

Everything specific to a tool or an operating system is data in the
built-in rules file (`internal/sandbox/default.yaml`), not code: which files
hold credentials, which variable names are secrets, where build tools keep
their caches.

### Build caches

Build tools keep caches outside the project (`~/Library/Caches/go-build`,
`~/.npm`). A confined command cannot write there, and should not: what it
put into a shared cache would be used later by builds that run unconfined.
The built-in rules point the common ones (`GOCACHE`, `XDG_CACHE_HOME`,
`npm_config_cache`, `PIP_CACHE_DIR`, `YARN_CACHE_FOLDER`) at
`~/.uta/sandbox-cache`. The first build in the sandbox is therefore a cold
one; later builds are fast again. Downloaded modules
(`~/go/pkg/mod`, `~/.cargo/registry`) are read where they are.

### Dependencies and the network

With `network: local` a command cannot download anything. Install
dependencies yourself before the run, or allow the network for the project:

```yaml
# .uta/sandbox.yaml
network: full
```

Even then sockets in the file system stay closed (the Docker socket, an SSH
agent): they lead to services that run unconfined.

## Who is trusted

The model is not. The repository's `.uta/` directory is: uta already runs
the hooks in `.uta/permissions.yaml`, so a rules file there may also widen
the sandbox. What the sandbox guarantees is that a *model* cannot change
those files, by command or by file tool. Rules are read once per run; a
change during a run has no effect on it.

## Where it works

| System | Mechanism | Notes |
|---|---|---|
| macOS | Seatbelt (`/usr/bin/sandbox-exec`) | built in |
| Linux | bubblewrap (`bwrap`) | install the `bubblewrap` package; needs unprivileged user namespaces |
| Windows | none yet | commands run unconfined |

Where there is no working mechanism (Windows, Linux without bubblewrap, most
containers, uta itself started inside another sandbox), `auto` runs commands
unconfined and says so once per run. The environment is still filtered and
the file tools still follow the rules. `require` refuses instead.

Differences worth knowing:

- **"This machine" on macOS** is every address of the machine, so a command
  can reach services that listen locally: a database, a development server,
  a local proxy. On Linux the sandbox has a network of its own and reaches
  nothing outside it; `none` and `local` are the same there.
- **Paths that do not exist yet.** The Linux sandbox is built from mounts
  and can only protect what exists. A `deny_write` path that does not exist
  when a command starts can be created by it; `uta sandbox show` lists these.
  `.uta/` is the exception: uta holds a placeholder there while a command
  runs and removes it afterwards.
- **`/tmp`** is read-only on both. Scripts that write there by name need
  `$TMPDIR`, or `write: ["/tmp"]`.

## What it does not do

- **It does not cover a provider that is a CLI of its own.** `claude`,
  `gemini` and `agy` execute their own tools; use that CLI's own sandbox.
  The sandbox covers the tools of the providers uta drives over an API
  (`nebius`, any `kind: openai` provider), and verify commands and gates for
  every provider.
- **It does not confine what the operator runs.** Permission hooks,
  `--isolate-setup` commands, workflow `tool:` steps, eval assertions, MCP
  servers and uta's own git calls run as before.
- **It does not hide the project.** A command can read every file in the
  working directory, `.env` included, and what a model reads goes to the
  model's provider. Hide files with `deny_read`.
- **It does not filter the network by site.** `full` is the whole internet.
- **It does not limit CPU, memory or disk.** A command can fill the working
  directory.
- **It does not protect the working directory from the model.** That is
  what checkpoints and `uta undo` are for.

## In the record

Every tool result and gate result in the trajectory says how it ran:
`"sandbox": "seatbelt"`, `"bwrap"`, or `"unconfined"` when the sandbox was
on but the system had nothing to confine with. The field is absent when the
sandbox was off. Because these events are part of the hash-chained ledger
([ledger.md](ledger.md)), whether a command was confined can be shown later.
