# uta discuss — Multi-Agent Debates & N-Agent Adversarial Councils

`uta discuss` runs a structured, multi-round adversarial debate across **two or
more agents** — spanning distinct LLMs, distinct model tiers, and distinct
specialist personas — and then has a moderator synthesize agreements,
disagreements, open risks, and a final verdict.

```sh
# Two different LLMs debate (auto-pairs first two detected providers, e.g. agy vs claude)
uta discuss -t "Should we migrate our monolith to microservices?"

# 3-seat Adversarial Council (Systems Architect vs Security Skeptic vs Pragmatic Operator)
uta discuss -t "Should we adopt PASETO v4 over JWT for service-to-service auth?" --council
```

## Council mode & rich seat specs (`<provider>[:<model>][@<persona>]`)

`uta discuss` supports both classic 2-agent head-to-head debates and **N-seat
Adversarial Councils** ($N \ge 2$):

- **`--council`**: Assembles a 3-seat adversarial review board (*Systems
  Architect*, *Security & Failure Skeptic*, and *Pragmatic Operator*). Even if
  only a **single** provider is configured (for example, a `nebius`-only setup,
  which automatically alternates `nebius:ultra` and `nebius:super` across the 3
  personas), `--council` works out of the box.
- **Inline `<provider>[:<model>][@<persona>]` seat specs on `--agents`**: Pin
  provider, model alias/ID, and persona ID (from `~/.uta/personas/*.yaml`) or
  inline role description per seat:

```sh
uta discuss -t "Design the payment webhook idempotency layer" \
  --agents "agy@Systems Architect,claude@Security & Failure Skeptic,nebius:ultra@Formal Verifier" \
  --rounds 3
```

## How a debate or council runs

1. **Round 1 (Opening positions)** — Seat 1 opens with its architectural
   position; each subsequent seat reads the prior openings and stakes out its
   critique or counter-proposal.
2. **Middle rounds (Rebuttals)** — Each participant sees the full transcript so
   far and must directly address counterparts' strongest points, concede valid
   trade-offs, and introduce new evidence rather than repeating prior claims.
3. **Final round (Closing statements)** — Every seat states where consensus was
   reached, which disagreements remain fundamental, and its final recommendation.
4. **Moderator synthesis** — A moderator (default: the first seat's provider;
   override with `--synth`, disable with `--no-synth`) produces structured
   points of agreement, points of disagreement with strength assessments, open
   questions, and an actionable verdict.

Turns are threaded statelessly (each prompt embeds the transcript so far), so
every CLI and HTTP provider participates seamlessly.

## Flags

```text
-t, --topic          the question or design under debate (required; positional args work too)
    --council        assemble a 3-seat adversarial council (architect, security skeptic, pragmatic operator)
    --agents         2+ seat specs (<provider>[:<model>][@<persona>]), comma-separated
    --rounds         full rounds, one turn per seat each (default 3)
    --personas       role per seat: persona id from ~/.uta/personas/ or free text
    --synth          moderator provider for final synthesis (default: first seat)
    --no-synth       skip the moderator; the raw transcript is the output
    --turn-timeout   per-turn timeout (default 5m)
    --timeout        overall debate timeout (default 30m)
    --workdir        working directory exposed to agents (default: CWD / project root)
-o, --out            also write the full markdown transcript + synthesis to a file
    --json           emit structured JSON result on stdout instead of live transcript
```

The global `--mode` flag applies MissionProfile `env:`, tool capability lists,
and token/dollar budgets (`token_budget`, `dollar_budget_cents`,
`per_call_budget`), while global `uta limits` spend caps remain enforced.

## Recipes

**3-provider heterogeneous council:**

```sh
uta discuss -t "Is event sourcing worth the complexity for our ledger?" \
  --agents claude,agy,codex \
  --council --rounds 3
```

**Single-key multi-tier Nebius × Nemotron council:**

```sh
uta discuss -t "Audit our multi-tenant SQLite isolation boundary" \
  --agents "nebius:ultra@Systems Architect,nebius:super@Security Auditor,nebius:ultra@Pragmatic SRE"
```

**Feed a council verdict straight into an isolated implementation run:**

```sh
uta discuss -t "Best sharded rate-limiter design for internal/http?" --council --json > council.json
uta run -g "Implement the moderator verdict in @council.json" --auto-isolate --verify 'go test ./...'
```

## Inspecting a debate afterwards

Every debate or council is recorded as a standard session in SQLite (each turn
is a subtask row):

```sh
uta sessions                      # lists the council session
uta trajectory latest             # full chronological event timeline
uta ledger verify latest          # verify SHA-256 tamper-evident hash chain
uta perf latest                   # latency + token/cost breakdown per turn
uta exportdb latest -o council.json
```

Exit codes match `uta run`: `0` success, `4` a turn failed, `130` cancelled
(`Ctrl-C`; completed turns remain persisted).
