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
| A verify command (`--verify`), a workflow `gate:`, or an eval `gate:` | the same. The operator wrote the command, but it executes or inspects what the model wrote |
| The file tools (`read_file`, `write_file`, `edit_file`, `list_dir`, `search_files`, `glob`) | follow the same path rules, after resolving symbolic links |
| The environment of every such command | is filtered: variables whose names look like secrets are not passed on |
| A provider that is a CLI of its own (`claude`, `agy`, `codex`, `gemini`) | the whole CLI runs in the OS sandbox on macOS and Linux, with its own login and runtime state given back: see [Providers that are a CLI of their own](#providers-that-are-a-cli-of-their-own) |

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
- **Not write** `.uta/` in the working directory, `.git/hooks`,
  `.git/config`, `.git/config.worktree`, and submodule `hooks`/`config`
  under `.git/modules/*/`. These are the files uta and git read later to
  decide what to run outside the sandbox: permission rules with their hooks,
  these sandbox rules, the verify guard's rules, git hooks and git config.
  The rest of `.git` is writable, so a worker can commit.
- **Read** everything except the files that hold credentials (`~/.ssh`,
  `~/.aws`, `~/.config/gh`, `~/.npmrc`, browser profiles, the login files of
  other agents, …) and uta's own home with its API keys.
- **Reach** this machine over the network and nothing else. That is what a
  test suite that starts a server on `127.0.0.1` needs. The rules can
  [name hosts](#dependencies-and-the-network) a command may reach as well.
- **See** the environment without variables named like secrets (matched
  case-insensitively by default in `internal/sandbox/default.yaml`):
  `*_KEY`, `*_API_KEY*`, `*_ACCESS_KEY*`, `*PRIVATE_KEY*`, `*SECRET*`,
  `*_TOKEN`, `*_TOKENS`, `*_TOKEN_*`, `*PASSWORD*`, `*PASSWD*`, `*_PWD`,
  `*CREDENTIAL*`, `SSH_AUTH_SOCK`, `SSH_AGENT_PID`, `GPG_AGENT_INFO`,
  `DOCKER_HOST`, `KUBECONFIG`, `DATABASE_URL`, `POSTGRES_URL`, `REDIS_URL`,
  `MONGODB_URI`, `*_DSN`, `*_AUTH`, `AUTHORIZATION`, `BEARER*`,
  `UTA_WEB_TOKEN`, `UTA_MCP_TOKEN`, and `UTA_HITL_WEBHOOK_SECRET`. The keys
  and control-plane secrets uta itself runs with do not reach a command.

It also has no terminal (it cannot type into the one you started uta from),
cannot signal or inspect processes outside the sandbox, and on macOS cannot
ask another application to act for it (`open`, Apple events, `launchctl`).

The model is told. The description of `run_command` says that commands are
confined and how, and a command that fails with a permission or network
error gets a note saying the sandbox may be the cause, with the file and
the rule where the output names one. Without that, a model spends its turns
trying to get around an error it cannot explain.

## Try a command

```
uta sandbox exec -- go test ./...
uta sandbox exec -- 'npm ci && npm test'
```

runs a command exactly the way an agent's command would run, and exits with
its exit code. Use it when a verify command passes in your shell and fails
under uta: you see which file it could not write or which variable it
misses. A failure the sandbox may have caused is followed by the note an
agent gets, which names the file and the rule.

## Why was that refused?

`uta sandbox why` says for any path whether a command may read and write
it, and names the rule that decides and the file the rule is written in:

```
$ uta sandbox why .git/hooks/pre-commit ~/.ssh/id_ed25519 /tmp/build.log
/Users/me/project/.git/hooks/pre-commit
  asked as  .git/hooks/pre-commit
  read      yes  no rule hides it
  write     no   deny_write "{git_common_dir}/hooks" (built-in rules)

/Users/me/.ssh/id_ed25519
  read      no   deny_read "~/.ssh" (built-in rules)
  write     no   hidden by deny_read "~/.ssh" (built-in rules)

/private/tmp/build.log
  asked as  /tmp/build.log
  read      yes  no rule hides it
  write     no   no rule allows writing here
```

The first line of each answer is the path with its symbolic links resolved,
which is what the rules are applied to. A rule's source is `built-in rules`,
the rules file it is in, or `always, not from a rules file` for the three
things no file can change.

A model gets the same answer without asking. When a confined command fails
and its output names a file the rules protect, the note uta adds to the
output names the file and the rule:

```
sh: .git/hooks/pre-commit: Operation not permitted

[uta sandbox] This command ran in a sandbox: … /Users/me/project/.git/hooks/pre-commit
can be read but not written: deny_write "{git_common_dir}/hooks" (built-in rules). …
```

A hidden file is named wherever the output mentions it, because a hidden
file often fails with "No such file" and nothing that looks like a refusal.
A file that cannot be written is named only when its line reports a refusal:
most files cannot be written, and most mentions of them are about something
else.

## Providers that are a CLI of their own

`claude`, `agy`, `codex`, and `gemini` do not hand their tool calls to uta.
Each CLI runs its own shell and its own file tools: what its model does, the
CLI does. So uta runs the whole CLI in the OS sandbox (Seatbelt on macOS,
`bubblewrap` on Linux), and every command the CLI starts inherits it. The
rules are the ones for commands, plus what the provider's section in
`internal/sandbox/default.yaml` gives back so the CLI can authenticate and
save session history:

| | Claude Code (`claude`) | Antigravity (`agy`) | OpenAI Codex (`codex`) | Gemini CLI (`gemini`) |
|---|---|---|---|---|
| `systems` | `darwin`, `linux` | `darwin`, `linux` | `darwin`, `linux` | `darwin`, `linux` |
| may read | `~/.claude`, `~/.claude.json`, `~/.config/claude`, plus XDG/Node/Homebrew/system read-only paths | `~/.gemini`, `~/.antigravity`, `~/.config/antigravity`, plus XDG/Homebrew/system read-only paths | `~/.codex`, `~/.config/codex`, plus XDG/Node/Rust/Homebrew/system read-only paths | `~/.gemini`, `~/.config/gemini`, plus XDG/Node/Homebrew/system read-only paths (`~/.gemini/antigravity-cli` stays hidden via `deny_read`) |
| may write | session & runtime state under `~/.claude` (`projects`, `sessions`, `todos`, `shell-snapshots`, `.credentials.json`, …) and `~/.cache/claude*` / `~/.local/state/claude` | runtime state under `~/.gemini/antigravity-cli` (`conversations`, `cache`, `brain`, `oauth_creds.json`, …) and `~/.cache/antigravity*` / `~/.local/state/antigravity*` | runtime state under `~/.codex` (`sessions`, `log`, `tmp`, `cache`, `state`, `sqlite`, `auth.json`, …) and `~/.cache/codex` / `~/.local/state/codex` | runtime state under `~/.gemini` (`tmp`, `history`, `logs`, `cache`, `state`, `telemetry`, `oauth_creds.json`, …) and `~/.cache/gemini*` / `~/.local/state/gemini*` |
| macOS Keychain | `keychain_unless_env`: `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN` | `~/Library/Keychains` RW (interactive macOS OAuth) | `keychain_unless_env`: `OPENAI_API_KEY`, `CODEX_API_KEY` | `keychain_unless_env`: `GEMINI_API_KEY`, `GOOGLE_API_KEY` |
| network | `full` | `full` | `full` | `full` |

Everything else holds as for a command: the project is writable, `.uta/`
and the git hooks/config are not, your credentials (`~/.ssh`, `~/.aws`,
`~/.config/gh`, `~/.config/gcloud`, `~/.local/share/keyrings`, `~/.npmrc`,
`~/.cargo/credentials*`) and uta's home remain hidden, and other CLI
providers' login/config directories (`~/.claude`, `~/.config/claude`,
`~/.codex`, `~/.config/codex`, `~/.gemini`, `~/.config/gemini`,
`~/.antigravity`, `~/.config/antigravity`) stay hidden from one another
(including `gemini` isolating `~/.gemini/antigravity-cli`).

```
uta sandbox show --provider claude                      what applies to the CLI
uta sandbox show --provider codex                       inspect codex confinement (macOS or Linux)
uta sandbox show --provider gemini                      inspect gemini confinement (macOS or Linux)
uta sandbox exec --provider claude -- claude -p hi      run it the way uta runs it
uta sandbox why  --provider claude ~/.claude/settings.json
```

**Settings are not writable.** What a CLI may write is an explicit allowlist
of runtime state paths, and configuration files are excluded:
`~/.claude/settings.json` and `~/.claude.json` for `claude`,
`~/.codex/config.toml` / `AGENTS.md` / skills for `codex`, and
`~/.gemini/settings.json` / `~/.config/gemini/settings.json` / `GEMINI.md` /
extensions for `gemini`. A model that could edit those settings could install
a hook or MCP server that runs unconfined the next time you invoke the CLI
yourself. Conversations and session state stay writable, so `--resume` /
`codex exec resume` / `gemini -r` keep working.

Things to know:

- **macOS (`Seatbelt`) and Linux (`bubblewrap`) parity.** All four built-in
  CLI sections (`claude`, `agy`, `codex`, `gemini`) carry
  `systems: [darwin, linux]`. Each includes Linux/XDG/toolchain read-only
  paths (`/usr`, `/lib`, `/lib64`, `/etc`, `/home/linuxbrew`, `~/.config`,
  `~/.cache`, `~/.local`, Node/nvm/volta/fnm, and Rust/cargo for `codex`)
  while deeper `deny_read` rules keep secrets and other providers hidden. On
  Windows (or any OS not listed in `systems`), CLIs run unconfined unless
  `mode: require` refuses them.
- **Conditional Keychain tightening (`keychain_unless_env`).** Interactive
  macOS OAuth logins store and refresh tokens in `~/Library/Keychains`, but
  exposing the user's Keychain is unnecessary when explicit API-key or
  OAuth-token environment variables are provided. `claude`, `codex`, and
  `gemini` use declarative `keychain_unless_env` rules in
  `internal/sandbox/default.yaml`:
  - `claude`: `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN`
  - `codex`: `OPENAI_API_KEY`, `CODEX_API_KEY`
  - `gemini`: `GEMINI_API_KEY`, `GOOGLE_API_KEY`

  On macOS (`darwin`), `~/Library/Keychains` is granted read/write access
  **only when none** of that provider's listed environment variables is set
  (interactive OAuth session). Whenever any listed variable is non-empty
  (headless CI, API-key runs, or `CLAUDE_CODE_OAUTH_TOKEN`),
  `~/Library/Keychains` remains hidden by the base `deny_read` rule. On
  Linux, `keychain_unless_env` has no effect (Linux file-backed OAuth refresh
  paths such as `~/.claude/.credentials.json`, `~/.codex/auth.json`, and
  `~/.gemini/oauth_creds.json` are scoped individually). You can always close
  the Keychain unconditionally for any provider (such as `agy`) in
  `~/.uta/sandbox.yaml`:

  ```yaml
  providers:
    agy:
      deny_read: ["~/Library/Keychains"]
  ```
- **The network is open** to the CLI and to what it starts, because the
  model's service has to be reached. What the CLI can read, it can send.
  You can narrow it to the hosts the CLI needs:

  ```yaml
  providers:
    claude:
      network: hosts
      hosts: ["api.anthropic.com"]
  ```

  With this Claude Code answered here, and a `curl` its model ran to another
  host was refused. Renewing a login, fetching a web page and an MCP server
  each reach other hosts; when a run fails for that, its error names what
  the proxy refused, and you add it.
- **A sandbox in a sandbox.** macOS does not let a sandboxed program start
  another sandbox. If you switched on Claude Code's own sandbox, it cannot
  start inside this one; use one of the two (`confine: false` below).
- **Custom providers.** A provider you defined yourself runs unconfined until
  you write a section under its name.
- **`require`** refuses to run a provider that has no section for the current
  OS: it could not be confined.

A section of your own, for a provider uta has none for or to change one it
has:

```yaml
# ~/.uta/sandbox.yaml or .uta/sandbox.yaml
providers:
  mycli:
    systems: [darwin, linux]   # where you tried it; leave out for all
    network: full
    read:  ["~/.mycli"]
    write: ["~/.mycli/sessions"]
    env:
      keep: ["MYCLI_API_KEY"]  # variables named like secrets are dropped otherwise
    seatbelt:                  # macOS: a system service the CLI must reach
      - '(allow mach-lookup (global-name "com.apple.SecurityServer"))'
  claude:
    confine: false             # run this one as before
```

What a section says is read after what the same file says for commands, and
before the next file. Start from an empty section and
`uta sandbox exec --provider mycli -- mycli …`: the note after a failure
names the file the CLI could not reach. `seatbelt:` lines are added to the
macOS profile as they are written, before the path rules, so they cannot
open a path a rule protects.

## Secrets inside the project

The built-in rules hide the places where credentials usually live in your
home directory. They do not hide anything in the working directory: a model
has to read the project to work on it, and a test suite may need its `.env`.
That leaves the files nobody decided about, because nobody thought of them:
a `.env`, a `.envrc`, a private key next to a deploy script.

uta finds them by name and says so. `uta sandbox show` lists them:

```
files here that look like secrets, and that a model can read:
  .envrc
  deploy/prod.pem
  what a model reads goes to its provider. Hide a file with deny_read, or accept it
  with read, in .uta/sandbox.yaml
```

and a run that gives a model the tools of the directory says once that
there are some. Both stop when you have decided, either way:

```yaml
# .uta/sandbox.yaml
deny_read:
  - ".envrc"        # no command and no file tool can read it
read:
  - "deploy"        # these are test keys; a model may read them
```

A file that is hidden is hidden from verify commands and gates too, so hide
a file your tests load only if they can do without it.

The names are a list in the built-in rules (`secret_files:`): `.env`,
`.env.*`, `*.env`, `.envrc`, `*.pem`, `*.key`, `id_rsa`, `.npmrc`,
`credentials.json`, `*.tfstate` and others, without the usual examples
(`.env.example`). A rules file adds names, and takes a name off with `!`:

```yaml
secret_files:
  - "*.token"
  - "!*.pem"        # this repository is full of test certificates
```

Only the name is looked at, never the content, and an empty file is not
listed. The search takes the nearest files first and stops after 50,000
directory entries; the list then says that there may be more.

## Rules

Rules are layered: uta's built-in rules, then `~/.uta/sandbox.yaml`, then
an optional explicit `--sandbox-config` file, then `<workdir>/.uta/sandbox.yaml`.
Each trusted layer adds to the ones before it; unless the repository is
explicitly trusted, `<workdir>/.uta/sandbox.yaml` is clamped so it can only
monotonically tighten the active policy (see [Who is trusted](#who-is-trusted)).
`uta sandbox init` writes a commented starter file.

```yaml
version: 1
mode: auto        # off | auto | require
network: local    # none | local | hosts | full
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
except as listed. For any file, the deepest path that contains it decides.
So `deny_read: [secrets]` with `read: [secrets/public]` hides `secrets/` and
shows `secrets/public/`.

When two rules name the same path, the file that is read later decides: the
built-in rules are read first, then `~/.uta/sandbox.yaml` (and any explicit
`--sandbox-config`), then the project's file — except that an untrusted
project file can never override a trusted layer's origin or weaken it (see
[Who is trusted](#who-is-trusted)). That is how `read: ["~/.config/gh"]` in
your user file gives back a path the built-in rules hide, and how a project
can still narrow what your file gave. Within one file a deny decides.
`uta sandbox why <path>` shows which rule decided and where it is written.

**Modes.** `auto` confines commands where the system can and says once where
it cannot. `require` refuses to run a command that cannot be confined; use
it for unattended runs. `off` runs everything as before the sandbox existed.
For one invocation: `uta --sandbox off run …`, or `UTA_SANDBOX=require`.
The flag decides over the variable, the variable over the rules files.

**`extends: none`** in a trusted rules file drops everything that came before
it, including the built-in lists of credential files and secret variable
names (in an untrusted `<workdir>/.uta/sandbox.yaml`, `extends: none` is
ignored with a warning). Three things are not in any rules file and always
hold while the sandbox is on: `.uta/` in the working directory and uta's
database are not writable, uta's home is not readable, and `$TMPDIR` and
the sandbox cache are writable.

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

With `network: local` a command cannot download anything. You can install
dependencies yourself before the run, open the network for the project
(`network: full`), or name the hosts a command may reach:

```yaml
# .uta/sandbox.yaml
network: hosts
hosts:
  - proxy.golang.org
  - sum.golang.org
  - "*.npmjs.org"            # every name below npmjs.org, not npmjs.org itself
  - "git.example.com:8443"   # a port other than 80 and 443; ":*" is any port
```

A command then reaches this machine and these hosts, and nothing else.

The sandbox of the operating system cannot do this by itself: it knows
addresses, and a name has many that change. So the command gets the network
of `local`, and uta runs a proxy on this machine that is the only way out.
Programs find it in `HTTPS_PROXY` and `HTTP_PROXY`, which uta sets. The
proxy sees the name a program asks for and connects when the name is on the
list. An encrypted connection stays encrypted from the program to the host:
the proxy sees its name and passes the rest on unread.

- **A program that does not look at these variables** has no network beyond
  this machine. `curl`, `git`, `go`, `npm`, `pip` and `cargo` look. For a
  tool that wants to be told in its own way, `{proxy}` is the address in
  `env.set`.
- **A refusal** is the proxy answering 403, and the note after a failed
  command names the host: `The proxy refused example.org:443: not on the
  list of hosts.`
- **A name, not what is sent to it.** A listed host that takes uploads from
  anyone is a way out for whatever a command can read. List the hosts you
  would trust with the project.
- **Each list has a key.** The address a command gets carries a key for its
  list of hosts, so a command with a shorter list cannot use the proxy with
  a longer one.
- **SSRF & DNS-rebinding defense (`net.Dialer.Control`).** Before `connect(2)`,
  the proxy (`internal/sandbox/hosts.go`) validates the resolved destination
  IP inside `net.Dialer.Control` (`safeDialContext`) for both `CONNECT`
  tunnels and plain HTTP forwarding. Any host whose DNS resolves to a
  blocked address — loopback (`127.0.0.0/8`, `::1`), link-local and cloud
  metadata (`169.254.0.0/16`, `fe80::/10`), private RFC 1918 / IPv6 ULA
  (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `fc00::/7`),
  unspecified (`0.0.0.0/8`, `::`), CGNAT (`100.64.0.0/10`), IPv4 reserved
  (`240.0.0.0/4`), IPv6 NAT64 (`64:ff9b::/96`), multicast, or IPv4-mapped
  IPv6 equivalents — is rejected with `403 Forbidden` (`ErrBlockedAddress`),
  even if the hostname itself is on `hosts:`.
- **Tunnel concurrency and lifetime caps.** The proxy caps concurrent
  `CONNECT` tunnels at **64** (`defaultMaxTunnels = 64`; excess tunnels
  receive `429 Too Many Requests`) and enforces a **5-minute idle timeout**
  and **30-minute hard maximum duration** per tunnel so stuck or runaway
  connections cannot exhaust file descriptors. Plain HTTP forwarding strips
  hop-by-hop headers, ignores ambient proxy env vars, disables keep-alives,
  and applies a 30-second response header timeout.
- **On Linux** the sandbox has a network of its own and cannot reach a proxy
  on the machine. uta starts the command through a bridge, which is uta
  itself started again inside the sandbox; nothing has to be installed.

With `network: full` sockets in the file system still stay closed (the
Docker socket, an SSH agent): they lead to services that run unconfined.

## Who is trusted

Neither the model nor an untrusted repository is trusted by default.
Cloning or opening a third-party repository with files in `.uta/` or
`.mcp.json` cannot silently widen the sandbox, run shell hooks, or spawn
local MCP server processes.

### Workspace trust store (`~/.uta/trusted_repos.json`) & `UTA_TRUST_REPO`

Repository trust is fail-closed (`internal/sandbox/trust.go`):

- **Persistent trust store:** `~/.uta/trusted_repos.json` (or
  `$UTA_HOME/trusted_repos.json`, written atomically with `0600`
  permissions). Canonical symlink-resolved repository paths are matched
  against `{"version": 1, "repos": [{"path": "/abs/path/to/repo", "trusted_at": "..."}]}`
  (plain JSON arrays `["/abs/path"]` and boolean maps `{"/abs/path": true}`
  are also accepted when edited by hand). A missing, unreadable, or
  malformed file fails closed as untrusted.
- **Per-invocation environment override (`UTA_TRUST_REPO`):**
  - `UTA_TRUST_REPO=1` (`true`, `yes`, `on`) explicitly trusts the current
    repository for that invocation.
  - `UTA_TRUST_REPO=0` (`false`, `no`, `off`) explicitly marks the
    repository untrusted for that invocation, **overriding**
    `~/.uta/trusted_repos.json`.

### Monotonic tightening for untrusted `.uta/sandbox.yaml`

Built-in rules, `~/.uta/sandbox.yaml`, and an explicit `--sandbox-config`
file are trusted layers. Unless the repository is explicitly trusted,
`<workdir>/.uta/sandbox.yaml` is clamped to **monotonic tightening**
(`internal/sandbox/config.go`):

- **Allowed (tightening):** stricter `mode` (e.g. `require` over `auto`),
  `checks: true`, narrower `network` (e.g. `none` over `local`, or `hosts`
  over `full`), `deny_write`, `deny_read`, `env.drop`, additional
  `secret_files` patterns, and `write`/`read` entries syntactically scoped
  within `{workdir}` (without overriding any trusted layer's origin).
- **Ignored with a warning (weakening):** `extends: none`, weakening `mode`
  (e.g. `off` or `auto` over `require`), `checks: false`, widening
  `network`, adding `hosts:` (unless narrowing `network: full` to
  `network: hosts`), `write:` or `read:` entries pointing outside
  `{workdir}` (absolute paths, `~/`, `..` traversal, or external
  placeholders), `env.keep`, `env.set`, `seatbelt:` rules, new
  `providers.<name>` sections, `providers.<name>.confine: false`,
  `providers.<name>.systems`, `providers.<name>.keychain_unless_env`, and
  `secret_files` `!` negations.

When any weakening directive is ignored, uta logs a one-time warning naming
the ignored directives and explaining how to opt in via `UTA_TRUST_REPO=1`
or `~/.uta/trusted_repos.json`.

### Trust guards for repo-local hooks and `.mcp.json`

Two additional fail-closed guards protect host execution outside the OS
sandbox:

- **Repo-local permission hooks (`UTA_ALLOW_REPO_HOOKS=1`):** `pre_tool`
  and `post_tool` shell hooks defined in `<workdir>/.uta/permissions.yaml`
  are refused at execution time (`ErrUntrustedHook` in
  `internal/policy/policy.go`) unless explicitly allowed by
  `UTA_ALLOW_REPO_HOOKS=1`, `UTA_TRUST_REPO=1`, or
  `~/.uta/trusted_repos.json`. Setting `UTA_ALLOW_REPO_HOOKS=0` keeps repo
  hooks blocked even when `UTA_TRUST_REPO=1` or the repository is listed in
  `trusted_repos.json`. Global hooks in `~/.uta/permissions.yaml` remain
  trusted.
- **Repo-local MCP servers (`UTA_ALLOW_REPO_MCP=1`):** Auto-discovered
  `<workdir>/.mcp.json` stdio servers (`internal/provider/builtin/nebius_mcp.go`)
  are skipped unless the operator explicitly opts in via host process
  environment variable `UTA_ALLOW_REPO_MCP=1` or `UTA_TRUST_REPO=1` (read
  strictly from the host process environment, never from subtask `opts.Env`,
  so an untrusted profile cannot self-trust). Even when opted in,
  repo-local `.mcp.json` files never expand host environment variables,
  preventing secret exfiltration via `${VAR}` interpolation. Explicit
  operator-supplied `--mcp-config` files remain trusted.

Regardless of repository trust, what the sandbox always guarantees is that
a *model* cannot modify `.uta/` (or uta's database), by command or by file
tool. Rules are read once per run; a change during a run has no effect on
it.

## Where it works

| System | Mechanism | As installed |
|---|---|---|
| macOS 15, 26 | Seatbelt (`/usr/bin/sandbox-exec`) | works |
| Ubuntu 22.04, 26.04 | bubblewrap (`bwrap`) | works once the `bubblewrap` package is installed |
| Ubuntu 24.04 | bubblewrap | needs one of the fixes below |
| a container | bubblewrap | needs to be started with three options, see below |
| Windows | none yet | commands run unconfined |

These rows are not from reading documentation. The workflow
`.github/workflows/sandbox.yml` runs the sandbox on each of these systems,
and a test that finds no working sandbox fails there instead of being
skipped. Other Linux systems work where a normal user may create user
namespaces; `uta sandbox show` tells you in a second.

Where there is no working mechanism, `auto` runs commands unconfined and
says so once per run. The environment is still filtered and the file tools
still follow the rules. `require` refuses instead.

### When it cannot confine

`uta sandbox show` names the cause when it knows it, and prints what to do:

```
$ uta sandbox show
sandbox:   NOT CONFINED — bwrap cannot confine a command here (bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted)
           (file tools still follow the rules; the environment is still filtered)
why:       AppArmor on this system keeps a program from using user namespaces unless a profile allows it (Ubuntu 23.10 and later), and bubblewrap needs them.
to fix:    Allow it for uta, once:
             printf '%s\n' 'abi <abi/4.0>,' … | sudo tee /etc/apparmor.d/uta
             sudo apparmor_parser -r /etc/apparmor.d/uta
```

The causes it knows are a list in the built-in rules (`diagnose:`), and a
rules file of your own can add to it, for a kernel setting particular to
your machines.

**Ubuntu 24.04.** AppArmor gives a program a user namespace but no rights
inside it unless a profile says otherwise. Ubuntu 22.04 does not have the
restriction, and on 26.04 bubblewrap is allowed as installed. On 24.04
there are two ways:

1. A profile for uta, which is what `uta sandbox show` prints, with the
   path of your binary filled in:

   ```
   # /etc/apparmor.d/uta
   abi <abi/4.0>,
   include <tunables/global>
   profile uta /usr/local/bin/uta flags=(unconfined) {
     userns,
     include if exists <local/uta>
   }
   ```

   then `sudo apparmor_parser -r /etc/apparmor.d/uta`. It allows user
   namespaces for uta and for what uta starts, and for nothing else. The
   profile names the binary by its path: where the path contains a version
   number, as under Homebrew, write `*` in its place, or the profile stops
   matching after an upgrade and uta says again that it cannot confine.
2. `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0` switches
   the restriction off for every program on the machine. It works, and it
   gives up something Ubuntu turned on deliberately.

**Containers.** Docker's defaults keep a program from creating namespaces
(seccomp), from mounting (AppArmor) and from mounting `/proc` (its masked
paths), and bubblewrap does all three. A container is a boundary of its
own; to confine commands inside it as well, start it with

```
docker run --security-opt seccomp=unconfined --security-opt apparmor=unconfined --security-opt systempaths=unconfined …
```

These three are enough; `--privileged` is not needed. Where the machine that
runs the container is Ubuntu 24.04, its AppArmor is what is left: load the
profile above on that machine and start the container with
`--security-opt apparmor=uta` in place of `apparmor=unconfined`. A profile on
the machine does not attach by path to a program inside a container.

**uta started inside another sandbox** (an editor's, another agent's): macOS
does not let a sandboxed program start a second one. Start uta outside, or
rely on that sandbox and pass `--sandbox off`.

Differences worth knowing:

- **"This machine" on macOS** is every address of the machine, so a command
  can reach services that listen locally: a database, a development server,
  a local proxy. On Linux the sandbox has a network of its own and reaches
  nothing outside it; `none` and `local` are the same there.
- **Paths that do not exist yet.** The Linux sandbox (`bwrap`) is built from
  bind mounts and can only protect a path that exists when a command starts.
  For critical protected paths inside existing writable parents,
  `holdBwrapPaths` (`internal/sandbox/bwrap.go` & `hold_unix.go`)
  automatically materializes temporary read-only placeholders before
  invoking `bwrap` and removes them once the last concurrent command
  finishes:
  - `<workdir>/.uta` (sticky-bit placeholder directory via `holdDir` with
    per-command PID markers and stale-PID reaping),
  - `{git_common_dir}/hooks` and submodule `hooks` directories under `.git`
    (placeholder directories via `holdDir`), and
  - `{git_common_dir}/config`, `{git_dir}/config.worktree`, and submodule
    `config` / `config.worktree` files under `.git` (ref-counted empty
    `0444` placeholder files via `holdFile`).
  Real existing files and directories are left untouched, and symlinks at
  any of those paths are refused so a command cannot swap a target out from
  under the mount. Any other `deny_write` path that does not exist yet
  could be created by a command and is listed by `uta sandbox show`.
- **`/tmp`** is read-only on both. Scripts that write there by name need
  `$TMPDIR`, or `write: ["/tmp"]`.

## What it does not do

- **It does not cover custom CLI providers or Windows.** Built-in CLI
  providers (`claude`, `agy`, `codex`, `gemini`) are confined on both macOS
  (Seatbelt) and Linux (`bubblewrap`); custom providers you defined run as
  before until a `providers.<name>` section says otherwise, and Windows has
  no OS sandbox yet. Verify commands, workflow gates, and eval `gate:`
  assertions are confined for every provider (with secret env vars scrubbed).
- **It does not confine what the operator runs.** Permission hooks,
  `--isolate-setup` commands, workflow `tool:` steps, MCP servers and uta's
  own git calls run as before.
- **It does not hide the project.** A command can read every file in the
  working directory, and what a model reads goes to the model's provider.
  uta names the files that look like secrets and leaves the decision to you:
  see [Secrets inside the project](#secrets-inside-the-project).
- **It does not look at what is sent.** `network: hosts` limits where a
  command can connect, by name; `full` is the whole internet.
- **It does not limit CPU, memory or disk.** A command can fill the working
  directory.
- **It does not protect the working directory from the model.** That is
  what checkpoints and `uta undo` are for.

## In the record

Every tool result and gate result in the trajectory says how it ran:
`"sandbox": "seatbelt"`, `"bwrap"`, or `"unconfined"` when the sandbox was
on but the system had nothing to confine with. The field is absent when the
sandbox was off. A subtask a CLI provider ran carries the same field in its
`subtask_completed` event; there `"unconfined"` also stands for a provider
the rules do not confine. Because these events are part of the hash-chained ledger
([ledger.md](ledger.md)), whether a command was confined can be shown later.
