package eval

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// DiffOptions controls CI regression checks in DiffReports.
type DiffOptions struct {
	// MaxCostDeltaPct, when > 0, fails the diff when total cost USD increased
	// by more than this percentage vs baseline (e.g. 15 means +15%).
	MaxCostDeltaPct float64
}

// CaseDiffStatus classifies the pass/fail change for one (case, worker) cell.
type CaseDiffStatus string

const (
	DiffUnchangedPass CaseDiffStatus = "unchanged_pass"
	DiffUnchangedFail CaseDiffStatus = "unchanged_fail"
	DiffRegressed     CaseDiffStatus = "regressed" // PASS -> FAIL
	DiffImproved      CaseDiffStatus = "improved"  // FAIL -> PASS
	DiffAdded         CaseDiffStatus = "added"
	DiffRemoved       CaseDiffStatus = "removed"
)

// CaseDiff compares one (case, worker) cell between baseline and current reports.
type CaseDiff struct {
	Case   string         `json:"case"`
	Worker string         `json:"worker"`
	Status CaseDiffStatus `json:"status"`

	BaselinePassed *bool `json:"baseline_passed,omitempty"`
	CurrentPassed  *bool `json:"current_passed,omitempty"`

	BaselineScore *float64 `json:"baseline_score,omitempty"`
	CurrentScore  *float64 `json:"current_score,omitempty"`
	ScoreDelta    *float64 `json:"score_delta,omitempty"`

	BaselineTokens int64   `json:"baseline_tokens"`
	CurrentTokens  int64   `json:"current_tokens"`
	TokenDelta     int64   `json:"token_delta"`
	TokenDeltaPct  float64 `json:"token_delta_pct"`

	BaselineCostUSD float64 `json:"baseline_cost_usd"`
	CurrentCostUSD  float64 `json:"current_cost_usd"`
	CostDeltaUSD    float64 `json:"cost_delta_usd"`
	CostDeltaPct    float64 `json:"cost_delta_pct"`

	BaselineLatencyMs float64 `json:"baseline_latency_ms"`
	CurrentLatencyMs  float64 `json:"current_latency_ms"`
	LatencyDeltaMs    float64 `json:"latency_delta_ms"`
	LatencyDeltaPct   float64 `json:"latency_delta_pct"`

	BaselinePassRate float64 `json:"baseline_pass_rate,omitempty"`
	CurrentPassRate  float64 `json:"current_pass_rate,omitempty"`
}

// DiffResult summarizes regressions, improvements, and cost/latency deltas
// between a baseline Report and a current Report.
type DiffResult struct {
	Suite string `json:"suite"`

	BaselinePassed int `json:"baseline_passed"`
	BaselineFailed int `json:"baseline_failed"`
	CurrentPassed  int `json:"current_passed"`
	CurrentFailed  int `json:"current_failed"`

	Regressions  int `json:"regressions"`
	Improvements int `json:"improvements"`
	Added        int `json:"added"`
	Removed      int `json:"removed"`

	BaselineCostUSD    float64 `json:"baseline_cost_usd"`
	CurrentCostUSD     float64 `json:"current_cost_usd"`
	CostDeltaUSD       float64 `json:"cost_delta_usd"`
	CostDeltaPct       float64 `json:"cost_delta_pct"`
	CostBudgetExceeded bool    `json:"cost_budget_exceeded"`
	MaxCostDeltaPct    float64 `json:"max_cost_delta_pct,omitempty"`

	BaselineP95LatencyMs float64 `json:"baseline_p95_latency_ms"`
	CurrentP95LatencyMs  float64 `json:"current_p95_latency_ms"`
	LatencyDeltaMs       float64 `json:"latency_delta_ms"`
	LatencyDeltaPct      float64 `json:"latency_delta_pct"`

	BaselineTokens int64   `json:"baseline_tokens"`
	CurrentTokens  int64   `json:"current_tokens"`
	TokenDelta     int64   `json:"token_delta"`
	TokenDeltaPct  float64 `json:"token_delta_pct"`

	Cases   []CaseDiff `json:"cases"`
	Passed  bool       `json:"passed"`
	Reasons []string   `json:"reasons,omitempty"`
}

// LoadReport reads a JSON-encoded eval Report from disk (e.g. a saved CI
// baseline produced by `uta eval --format json`).
func LoadReport(path string) (Report, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Report{}, fmt.Errorf("eval: read baseline report: %w", err)
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		return Report{}, fmt.Errorf("eval: parse baseline report %s: %w", path, err)
	}
	return rep, nil
}

type cellKey struct {
	Case   string
	Worker string
}

// DiffReports compares baseline and current eval Reports, detecting status
// regressions (PASS -> FAIL), improvements (FAIL -> PASS), cost USD and
// latency percentage deltas, and per-case score/token/cost differences.
func DiffReports(baseline, current Report, opts DiffOptions) DiffResult {
	suiteName := current.Suite
	if suiteName == "" {
		suiteName = baseline.Suite
	}

	res := DiffResult{
		Suite:           suiteName,
		BaselinePassed:  baseline.Passed,
		BaselineFailed:  baseline.Failed,
		CurrentPassed:   current.Passed,
		CurrentFailed:   current.Failed,
		MaxCostDeltaPct: opts.MaxCostDeltaPct,
		Passed:          true,
	}

	baseByKey := make(map[cellKey]CellResult, len(baseline.Cells))
	for _, c := range baseline.Cells {
		baseByKey[cellKey{Case: c.Case, Worker: c.Worker}] = c
	}
	seenBase := make(map[cellKey]bool, len(baseline.Cells))

	for _, curr := range current.Cells {
		key := cellKey{Case: curr.Case, Worker: curr.Worker}
		base, hasBase := baseByKey[key]
		if hasBase {
			seenBase[key] = true
			cd := buildMatchedCaseDiff(base, curr)
			switch cd.Status {
			case DiffRegressed:
				res.Regressions++
			case DiffImproved:
				res.Improvements++
			}
			res.Cases = append(res.Cases, cd)
		} else {
			res.Added++
			res.Cases = append(res.Cases, buildAddedCaseDiff(curr))
		}
	}

	for _, base := range baseline.Cells {
		key := cellKey{Case: base.Case, Worker: base.Worker}
		if !seenBase[key] {
			res.Removed++
			res.Cases = append(res.Cases, buildRemovedCaseDiff(base))
		}
	}

	res.BaselineCostUSD = reportCostUSD(baseline)
	res.CurrentCostUSD = reportCostUSD(current)
	res.CostDeltaUSD = res.CurrentCostUSD - res.BaselineCostUSD
	res.CostDeltaPct = pctDelta(res.BaselineCostUSD, res.CurrentCostUSD)

	res.BaselineP95LatencyMs = reportP95LatencyMs(baseline)
	res.CurrentP95LatencyMs = reportP95LatencyMs(current)
	res.LatencyDeltaMs = res.CurrentP95LatencyMs - res.BaselineP95LatencyMs
	res.LatencyDeltaPct = pctDelta(res.BaselineP95LatencyMs, res.CurrentP95LatencyMs)

	res.BaselineTokens = reportTokens(baseline)
	res.CurrentTokens = reportTokens(current)
	res.TokenDelta = res.CurrentTokens - res.BaselineTokens
	res.TokenDeltaPct = pctDelta(float64(res.BaselineTokens), float64(res.CurrentTokens))

	if res.Regressions > 0 {
		res.Passed = false
		res.Reasons = append(res.Reasons, fmt.Sprintf("%d status regression(s) (PASS -> FAIL)", res.Regressions))
	}

	if opts.MaxCostDeltaPct > 0 {
		exceeded := false
		if res.BaselineCostUSD == 0 && res.CurrentCostUSD > 0 {
			exceeded = true
		} else if res.CostDeltaPct > opts.MaxCostDeltaPct+1e-9 {
			exceeded = true
		}
		if exceeded {
			res.CostBudgetExceeded = true
			res.Passed = false
			res.Reasons = append(res.Reasons, fmt.Sprintf(
				"cost USD increased by %+.1f%% ($%.4f -> $%.4f), exceeding --max-cost-delta %.1f%%",
				res.CostDeltaPct, res.BaselineCostUSD, res.CurrentCostUSD, opts.MaxCostDeltaPct,
			))
		}
	}

	return res
}

func buildMatchedCaseDiff(base, curr CellResult) CaseDiff {
	bp := base.Passed
	cp := curr.Passed
	var status CaseDiffStatus
	switch {
	case bp && !cp:
		status = DiffRegressed
	case !bp && cp:
		status = DiffImproved
	case bp && cp:
		status = DiffUnchangedPass
	default:
		status = DiffUnchangedFail
	}

	bTok := base.TokensIn + base.TokensOut
	cTok := curr.TokensIn + curr.TokensOut
	bCost := cellCostUSD(base)
	cCost := cellCostUSD(curr)
	bLat := cellLatencyMs(base)
	cLat := cellLatencyMs(curr)

	cd := CaseDiff{
		Case:              curr.Case,
		Worker:            curr.Worker,
		Status:            status,
		BaselinePassed:    &bp,
		CurrentPassed:     &cp,
		BaselineScore:     cellJudgeScore(base),
		CurrentScore:      cellJudgeScore(curr),
		BaselineTokens:    bTok,
		CurrentTokens:     cTok,
		TokenDelta:        cTok - bTok,
		TokenDeltaPct:     pctDelta(float64(bTok), float64(cTok)),
		BaselineCostUSD:   bCost,
		CurrentCostUSD:    cCost,
		CostDeltaUSD:      cCost - bCost,
		CostDeltaPct:      pctDelta(bCost, cCost),
		BaselineLatencyMs: bLat,
		CurrentLatencyMs:  cLat,
		LatencyDeltaMs:    cLat - bLat,
		LatencyDeltaPct:   pctDelta(bLat, cLat),
		BaselinePassRate:  cellPassRate(base),
		CurrentPassRate:   cellPassRate(curr),
	}
	if cd.BaselineScore != nil && cd.CurrentScore != nil {
		d := *cd.CurrentScore - *cd.BaselineScore
		cd.ScoreDelta = &d
	}
	return cd
}

func buildAddedCaseDiff(curr CellResult) CaseDiff {
	cp := curr.Passed
	cTok := curr.TokensIn + curr.TokensOut
	cCost := cellCostUSD(curr)
	cLat := cellLatencyMs(curr)
	return CaseDiff{
		Case:             curr.Case,
		Worker:           curr.Worker,
		Status:           DiffAdded,
		CurrentPassed:    &cp,
		CurrentScore:     cellJudgeScore(curr),
		CurrentTokens:    cTok,
		TokenDelta:       cTok,
		TokenDeltaPct:    pctDelta(0, float64(cTok)),
		CurrentCostUSD:   cCost,
		CostDeltaUSD:     cCost,
		CostDeltaPct:     pctDelta(0, cCost),
		CurrentLatencyMs: cLat,
		LatencyDeltaMs:   cLat,
		LatencyDeltaPct:  pctDelta(0, cLat),
		CurrentPassRate:  cellPassRate(curr),
	}
}

func buildRemovedCaseDiff(base CellResult) CaseDiff {
	bp := base.Passed
	bTok := base.TokensIn + base.TokensOut
	bCost := cellCostUSD(base)
	bLat := cellLatencyMs(base)
	return CaseDiff{
		Case:              base.Case,
		Worker:            base.Worker,
		Status:            DiffRemoved,
		BaselinePassed:    &bp,
		BaselineScore:     cellJudgeScore(base),
		BaselineTokens:    bTok,
		TokenDelta:        -bTok,
		TokenDeltaPct:     pctDelta(float64(bTok), 0),
		BaselineCostUSD:   bCost,
		CostDeltaUSD:      -bCost,
		CostDeltaPct:      pctDelta(bCost, 0),
		BaselineLatencyMs: bLat,
		LatencyDeltaMs:    -bLat,
		LatencyDeltaPct:   pctDelta(bLat, 0),
		BaselinePassRate:  cellPassRate(base),
	}
}

func cellCostUSD(c CellResult) float64 {
	if c.ExactUSD > 0 {
		return c.ExactUSD
	}
	return float64(c.USDCents) / 100.0
}

func reportCostUSD(r Report) float64 {
	if r.TotalCostUSD > 0 {
		return r.TotalCostUSD
	}
	if r.TotalCostCents > 0 {
		return float64(r.TotalCostCents) / 100.0
	}
	var sum float64
	for _, c := range r.Cells {
		sum += cellCostUSD(c)
	}
	return sum
}

func cellLatencyMs(c CellResult) float64 {
	if c.P95LatencyMs > 0 {
		return c.P95LatencyMs
	}
	return float64(c.Elapsed) / float64(time.Millisecond)
}

func reportP95LatencyMs(r Report) float64 {
	if r.P95LatencyMs > 0 {
		return r.P95LatencyMs
	}
	if len(r.Cells) == 0 {
		return 0
	}
	vals := make([]float64, 0, len(r.Cells))
	for _, c := range r.Cells {
		vals = append(vals, cellLatencyMs(c))
	}
	return percentile95(vals)
}

func reportTokens(r Report) int64 {
	if r.TotalTokens > 0 {
		return r.TotalTokens
	}
	var sum int64
	for _, c := range r.Cells {
		sum += c.TokensIn + c.TokensOut
	}
	return sum
}

func cellJudgeScore(c CellResult) *float64 {
	if c.JudgeScore != nil {
		v := *c.JudgeScore
		return &v
	}
	for _, ch := range c.Checks {
		if ch.Score != nil {
			v := *ch.Score
			return &v
		}
	}
	return nil
}

func cellPassRate(c CellResult) float64 {
	if c.Trials > 0 {
		return c.PassRate
	}
	if c.Passed {
		return 1.0
	}
	return 0.0
}

// pctDelta computes ((curr - base) / base) * 100 while staying JSON-safe
// (never returning Inf or NaN when base == 0).
func pctDelta(base, curr float64) float64 {
	if base == 0 {
		if curr == 0 {
			return 0
		}
		if curr > 0 {
			return 100.0
		}
		return -100.0
	}
	return ((curr - base) / base) * 100.0
}

// FormatMarkdown renders an eval Report (and optional baseline DiffResult)
// as a GitHub PR-ready Markdown report with regression tables.
func FormatMarkdown(rep Report, diff *DiffResult) string {
	var b strings.Builder

	statusBadge := "PASS"
	if !rep.AllPassed() || (diff != nil && !diff.Passed) {
		statusBadge = "FAIL"
	}

	suiteTitle := rep.Suite
	if suiteTitle == "" {
		suiteTitle = "eval"
	}
	fmt.Fprintf(&b, "## Eval Report: `%s` (%s)\n\n", escapeMD(suiteTitle), statusBadge)

	totalCells := rep.Passed + rep.Failed
	fmt.Fprintf(&b, "- **Cells:** %d/%d passed (%d failed)\n", rep.Passed, totalCells, rep.Failed)
	if rep.Trials > 1 {
		fmt.Fprintf(&b, "- **Trials (`k=%d`):** pass_rate=%.1f%% · pass@%d=%.1f%% · pass^%d=%.1f%%\n",
			rep.Trials, rep.PassRate*100, rep.Trials, rep.PassAtK*100, rep.Trials, rep.PassPowK*100)
	}
	fmt.Fprintf(&b, "- **P95 Latency:** %.0f ms\n", reportP95LatencyMs(rep))
	fmt.Fprintf(&b, "- **Total Cost:** $%.4f (%d tokens)\n", reportCostUSD(rep), reportTokens(rep))

	if diff != nil {
		b.WriteString("\n")
		b.WriteString(FormatDiffMarkdown(*diff))
		return b.String()
	}

	b.WriteString("\n| Case | Worker | Result | Pass Rate | Pass@k | Pass^k | Score | Tokens | Cost (USD) | Latency |\n")
	b.WriteString("| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, cell := range rep.Cells {
		resStr := "PASS"
		if !cell.Passed {
			resStr = "FAIL"
		}
		scoreStr := "-"
		if sc := cellJudgeScore(cell); sc != nil {
			scoreStr = fmt.Sprintf("%.2f", *sc)
		}
		trials := cell.Trials
		if trials <= 0 {
			trials = 1
		}
		passAtK := cell.PassAtK
		passPowK := cell.PassPowK
		passRate := cellPassRate(cell)
		if cell.Trials == 0 {
			if cell.Passed {
				passAtK, passPowK = 1, 1
			} else {
				passAtK, passPowK = 0, 0
			}
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %.0f%% | %.0f%% | %.0f%% | %s | %d | $%.4f | %.0f ms |\n",
			escapeMD(cell.Case), escapeMD(cell.Worker), resStr,
			passRate*100, passAtK*100, passPowK*100, scoreStr,
			cell.TokensIn+cell.TokensOut, cellCostUSD(cell), cellLatencyMs(cell))
	}
	return b.String()
}

// FormatDiffMarkdown renders a baseline regression DiffResult as a GitHub PR
// Markdown summary and per-case diff table.
func FormatDiffMarkdown(diff DiffResult) string {
	var b strings.Builder

	verdict := "PASS"
	if !diff.Passed {
		verdict = "REGRESSION"
	}
	fmt.Fprintf(&b, "### Baseline Diff (%s)\n\n", verdict)
	fmt.Fprintf(&b, "- **Status Changes:** %d regression(s), %d improvement(s), %d added, %d removed\n",
		diff.Regressions, diff.Improvements, diff.Added, diff.Removed)
	fmt.Fprintf(&b, "- **Cost Delta:** $%.4f -> $%.4f (%+.1f%%)\n",
		diff.BaselineCostUSD, diff.CurrentCostUSD, diff.CostDeltaPct)
	fmt.Fprintf(&b, "- **P95 Latency Delta:** %.0f ms -> %.0f ms (%+.1f%%)\n",
		diff.BaselineP95LatencyMs, diff.CurrentP95LatencyMs, diff.LatencyDeltaPct)
	fmt.Fprintf(&b, "- **Token Delta:** %d -> %d (%+.1f%%)\n",
		diff.BaselineTokens, diff.CurrentTokens, diff.TokenDeltaPct)
	if len(diff.Reasons) > 0 {
		for _, r := range diff.Reasons {
			fmt.Fprintf(&b, "- **Failure:** %s\n", r)
		}
	}

	b.WriteString("\n| Case | Worker | Diff | Score | Tokens | Cost (USD) | Latency |\n")
	b.WriteString("| --- | --- | --- | ---: | ---: | ---: | ---: |\n")
	for _, cd := range diff.Cases {
		scoreStr := "-"
		switch {
		case cd.BaselineScore != nil && cd.CurrentScore != nil:
			scoreStr = fmt.Sprintf("%.2f -> %.2f (%+.2f)", *cd.BaselineScore, *cd.CurrentScore, *cd.ScoreDelta)
		case cd.CurrentScore != nil:
			scoreStr = fmt.Sprintf("%.2f", *cd.CurrentScore)
		case cd.BaselineScore != nil:
			scoreStr = fmt.Sprintf("%.2f -> -", *cd.BaselineScore)
		}
		tokStr := fmt.Sprintf("%d -> %d (%+.1f%%)", cd.BaselineTokens, cd.CurrentTokens, cd.TokenDeltaPct)
		costStr := fmt.Sprintf("$%.4f -> $%.4f (%+.1f%%)", cd.BaselineCostUSD, cd.CurrentCostUSD, cd.CostDeltaPct)
		latStr := fmt.Sprintf("%.0f -> %.0f ms (%+.1f%%)", cd.BaselineLatencyMs, cd.CurrentLatencyMs, cd.LatencyDeltaPct)
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s |\n",
			escapeMD(cd.Case), escapeMD(cd.Worker), diffStatusLabel(cd.Status),
			scoreStr, tokStr, costStr, latStr)
	}
	return b.String()
}

func diffStatusLabel(s CaseDiffStatus) string {
	switch s {
	case DiffRegressed:
		return "REGRESSED (PASS -> FAIL)"
	case DiffImproved:
		return "IMPROVED (FAIL -> PASS)"
	case DiffUnchangedPass:
		return "PASS"
	case DiffUnchangedFail:
		return "FAIL"
	case DiffAdded:
		return "ADDED"
	case DiffRemoved:
		return "REMOVED"
	default:
		return string(s)
	}
}

func escapeMD(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}
