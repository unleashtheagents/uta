# CI-Grade Evaluation Suites (`uta eval`)

`uta eval` runs YAML suites of golden engineering goals through `uta`'s real
orchestrator (`Supervisor`, governance gates, budgets, and OS sandbox), grades
each `(case, worker)` cell against deterministic checks, sandboxed shell gates,
and LLM-as-Judge rubrics, computes multi-trial `pass@k` / `pass^k` reliability
metrics, and diffs against saved baselines for CI regression gating.

## Quick Start

```sh
# Run the built-in smoke suite
uta eval -f examples/evals/smoke.yaml

# Export a real recorded session into a secret-redacted regression suite
uta eval export latest -o evals.yaml

# Save a JSON baseline on main
uta eval -f evals.yaml --trials 3 --format json > baseline.json

# Gate a PR against baseline (fail on regressions or >15% cost increase) and emit PR Markdown
uta eval -f evals.yaml --trials 3 --baseline baseline.json --max-cost-delta 15 --format markdown
```

**Exit codes:** `0` when every cell passes with no baseline regression or
cost-delta breach; `5` on any failing cell, `PASS -> FAIL` regression, or
`--max-cost-delta` breach.

---

## CLI Flags

### `uta eval`

| Flag | Default | Purpose |
|---|---|---|
| `-f, --file <path>` | `evals.yaml` | Eval suite YAML file (parsed with strict `KnownFields` validation). |
| `--worker <provider>` | auto-detected | Fallback worker when neither the suite nor a case pins `workers:`. |
| `--format <fmt>` | `pretty` | Output format: `pretty`, `json`, or `markdown` (alias `md`, GitHub PR-ready tables). |
| `--baseline <report.json>` | none | Baseline JSON report (from `--format json`) used to detect `PASS -> FAIL` regressions, `FAIL -> PASS` improvements, and cost/latency deltas. |
| `--max-cost-delta <pct>` | `0` (off) | Fail with exit code `5` if total cost USD increases by more than `<pct>%` versus `--baseline` (e.g. `15` for `+15%`). |
| `--trials <k>` | `0` (suite `runs` or `1`) | Number of trials per `(case, worker)` cell for unbiased `pass@k` and `pass^k` consistency metrics. |

### `uta eval export [session-id...]`

Converts one or more recorded SQLite trajectories (defaults to `latest`) into a
self-validated YAML or JSON eval suite scrubbed through `internal/redact`:

| Flag | Default | Purpose |
|---|---|---|
| `-o, --out <path>` | stdout | Write exported suite atomically and self-validate with `LoadSuite`. |
| `--format <fmt>` | `yaml` | Export format: `yaml` or `json`. |
| `--name <name>` | derived | Override exported suite name. |
| `--budget-multiplier <f>` | `1.5` | Scale recorded token/USD usage into regression ceilings. |
| `--no-redact` | `false` | Skip secret scrubbing (local fixtures only; never commit). |

---

## Suite Schema (`evals.yaml`)

```yaml
version: 1
name: auth-regression
workers: [claude, nebius]          # optional provider matrix
runs: 3                            # default trials per cell (overridden by --trials)

defaults:
  timeout: 5m
  mode: dev
  runs: 3

cases:
  - name: explain-middleware
    goal: "Explain how rate limiting works in internal/http and cite the limiter file."
    assert:
      status: completed            # default: "completed"
      contains: ["limiter"]
      not_contains: ["cannot access"]
      min_chars: 40
      max_usd_cents: 50
      max_tokens: 40000
      gate: "grep -qi 'limiter'"   # sandboxed shell gate; answer on stdin and $UTA_EVAL_ANSWER
      judge:
        rubric: "Accurately explains the token-bucket rate limiter and cites the exact file path."
        min_score: 0.8             # [0.0, 1.0], default 0.7
        provider: nebius           # optional; defaults to case worker / --worker
        model: ultra               # optional model override
```

### Assertions

- **Text & budget checks:** `contains` / `not_contains` (case-insensitive),
  `min_chars`, `max_usd_cents`, `max_tokens`, and `status` (defaults to
  `"completed"`). Every case must declare at least one assertion.
- **LLM-as-Judge (`judge:`):** Calls the configured judge provider with
  `provider.RoleJudge` (resolution order: `judge.provider` → case worker →
  fallback `--worker`) using a strict JSON prompt requiring
  `{"score": 0.0-1.0, "passed": bool, "rationale": "..."}`. A check passes only
  when `passed == true` and `score >= min_score` (default `0.7`). Score and
  rationale are persisted on `CheckResult` and surfaced in JSON and Markdown
  reports.
- **Sandboxed shell `gate:`:** Executes the shell command inside `uta`'s active
  OS sandbox (`sandbox.Current()` via Seatbelt on macOS or `bubblewrap` on
  Linux when sandbox checks are enabled) with a 60-second timeout. Secret
  environment variables matching `sandbox.DefaultRules().EnvDrop` are always
  scrubbed before injecting the final answer on `stdin` and `$UTA_EVAL_ANSWER`.

---

## Multi-Trial Metrics (`pass@k` / `pass^k`) & Baseline Diffs

When `--trials k` (or YAML `runs: k`) is greater than `1`, `uta eval` runs `k`
independent trials per `(case, worker)` cell and computes:

- **`pass@k`**: unbiased probability that at least one of `k` samples passes
  (`1 - C(n-c, k)/C(n, k)` — capability ceiling).
- **`pass^k`**: unbiased probability that all `k` consecutive samples pass
  (`C(c, k)/C(n, k)` — production reliability / consistency).
- **Aggregate latency & spend:** `pass_rate`, `p95_latency_ms`,
  `total_cost_usd`, `total_cost_cents`, and `total_tokens`.

When `--baseline <report.json>` is supplied:

- Any matched `(case, worker)` cell transitioning `PASS -> FAIL` marks the diff
  as failed (`regressions > 0`, exit code `5`).
- `FAIL -> PASS` cells are reported as `improvements`; added/removed cells and
  per-case score, token, cost USD, and latency deltas appear in both JSON
  (`diff` object) and `--format markdown` PR summary tables.
- When `--max-cost-delta <pct>` is set (`> 0`), a total cost increase exceeding
  `<pct>%` (or increasing from `$0` to `> $0`) sets `cost_budget_exceeded: true`
  and exits with code `5`.

## See also

- [`docs/optimize-and-issues.md`](optimize-and-issues.md) — Feed exported eval suites into `uta optimize -f evals.yaml` for Pareto profile evolution.
- [`docs/sandbox.md`](sandbox.md) — OS sandbox confinement and secret-env filtering applied to eval `gate:` commands.
- [`examples/evals/smoke.yaml`](../examples/evals/smoke.yaml) — Minimal starter suite.
