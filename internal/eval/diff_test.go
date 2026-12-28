package eval

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func floatPtr(v float64) *float64 { return &v }

func TestDiffReports_StatusRegressionsAndImprovements(t *testing.T) {
	baseline := Report{
		Suite:          "ci-core",
		Passed:         2,
		Failed:         1,
		TotalCostCents: 10,
		TotalCostUSD:   0.10,
		P95LatencyMs:   1000,
		TotalTokens:    1000,
		Cells: []CellResult{
			{Case: "auth", Worker: "claude", Passed: true, TokensIn: 200, TokensOut: 100, USDCents: 4, Elapsed: 800 * time.Millisecond, JudgeScore: floatPtr(0.90)},
			{Case: "search", Worker: "claude", Passed: true, TokensIn: 300, TokensOut: 100, USDCents: 4, Elapsed: 1000 * time.Millisecond, JudgeScore: floatPtr(0.85)},
			{Case: "docs", Worker: "claude", Passed: false, TokensIn: 200, TokensOut: 100, USDCents: 2, Elapsed: 500 * time.Millisecond, JudgeScore: floatPtr(0.50)},
			{Case: "legacy", Worker: "claude", Passed: true, TokensIn: 0, TokensOut: 0, USDCents: 0, Elapsed: 200 * time.Millisecond},
		},
	}
	current := Report{
		Suite:          "ci-core",
		Passed:         2,
		Failed:         1,
		TotalCostCents: 11,
		TotalCostUSD:   0.11,
		P95LatencyMs:   1200,
		TotalTokens:    1150,
		Cells: []CellResult{
			{Case: "auth", Worker: "claude", Passed: false, TokensIn: 250, TokensOut: 150, USDCents: 5, Elapsed: 1200 * time.Millisecond, JudgeScore: floatPtr(0.45)},
			{Case: "search", Worker: "claude", Passed: true, TokensIn: 300, TokensOut: 100, USDCents: 4, Elapsed: 900 * time.Millisecond, JudgeScore: floatPtr(0.92)},
			{Case: "docs", Worker: "claude", Passed: true, TokensIn: 250, TokensOut: 100, USDCents: 2, Elapsed: 600 * time.Millisecond, JudgeScore: floatPtr(0.88)},
			{Case: "new-case", Worker: "claude", Passed: true, TokensIn: 0, TokensOut: 0, USDCents: 0, Elapsed: 300 * time.Millisecond},
		},
	}

	diff := DiffReports(baseline, current, DiffOptions{MaxCostDeltaPct: 15})
	if diff.Passed {
		t.Fatalf("expected diff to fail due to auth regression: %+v", diff)
	}
	if diff.Regressions != 1 || diff.Improvements != 1 || diff.Added != 1 || diff.Removed != 1 {
		t.Errorf("counts = reg:%d imp:%d add:%d rem:%d, want 1/1/1/1",
			diff.Regressions, diff.Improvements, diff.Added, diff.Removed)
	}
	if math.Abs(diff.CostDeltaPct-10.0) > 1e-6 {
		t.Errorf("CostDeltaPct = %v, want 10.0", diff.CostDeltaPct)
	}
	if diff.CostBudgetExceeded {
		t.Error("10% cost delta should not exceed 15% threshold")
	}
	if math.Abs(diff.LatencyDeltaPct-20.0) > 1e-6 {
		t.Errorf("LatencyDeltaPct = %v, want 20.0", diff.LatencyDeltaPct)
	}
	if diff.Cases[0].Status != DiffRegressed || diff.Cases[0].ScoreDelta == nil || math.Abs(*diff.Cases[0].ScoreDelta-(-0.45)) > 1e-6 {
		t.Errorf("auth case diff unexpected: %+v", diff.Cases[0])
	}
	if diff.Cases[1].Status != DiffUnchangedPass || diff.Cases[2].Status != DiffImproved {
		t.Errorf("search/docs statuses = %s / %s", diff.Cases[1].Status, diff.Cases[2].Status)
	}
	if diff.Cases[3].Status != DiffAdded || diff.Cases[4].Status != DiffRemoved {
		t.Errorf("added/removed statuses = %s / %s", diff.Cases[3].Status, diff.Cases[4].Status)
	}
}

func TestDiffReports_CostDeltaThreshold(t *testing.T) {
	base := Report{
		Suite:        "cost-check",
		Passed:       1,
		TotalCostUSD: 1.00,
		Cells:        []CellResult{{Case: "c1", Worker: "claude", Passed: true, ExactUSD: 1.00}},
	}
	within := Report{
		Suite:        "cost-check",
		Passed:       1,
		TotalCostUSD: 1.15,
		Cells:        []CellResult{{Case: "c1", Worker: "claude", Passed: true, ExactUSD: 1.15}},
	}
	exceeded := Report{
		Suite:        "cost-check",
		Passed:       1,
		TotalCostUSD: 1.16,
		Cells:        []CellResult{{Case: "c1", Worker: "claude", Passed: true, ExactUSD: 1.16}},
	}

	okDiff := DiffReports(base, within, DiffOptions{MaxCostDeltaPct: 15})
	if !okDiff.Passed || okDiff.CostBudgetExceeded {
		t.Errorf("exact 15%% delta should pass: %+v", okDiff)
	}

	failDiff := DiffReports(base, exceeded, DiffOptions{MaxCostDeltaPct: 15})
	if failDiff.Passed || !failDiff.CostBudgetExceeded {
		t.Errorf("16%% delta must fail --max-cost-delta 15: %+v", failDiff)
	}
	if len(failDiff.Reasons) == 0 || !strings.Contains(failDiff.Reasons[0], "--max-cost-delta") {
		t.Errorf("expected actionable cost reason, got %v", failDiff.Reasons)
	}

	// Zero-baseline cost -> positive current cost stays JSON-safe (no +Inf) and trips threshold.
	zeroBase := Report{
		Suite:  "zero-cost",
		Passed: 1,
		Cells:  []CellResult{{Case: "c1", Worker: "claude", Passed: true}},
	}
	nonZero := Report{
		Suite:  "zero-cost",
		Passed: 1,
		Cells:  []CellResult{{Case: "c1", Worker: "claude", Passed: true, USDCents: 5}},
	}
	zDiff := DiffReports(zeroBase, nonZero, DiffOptions{MaxCostDeltaPct: 15})
	if zDiff.Passed || !zDiff.CostBudgetExceeded {
		t.Errorf("expected zero-to-nonzero cost increase to trip threshold: %+v", zDiff)
	}
	if _, err := json.Marshal(zDiff); err != nil {
		t.Fatalf("DiffResult must remain JSON-serializable when baseline cost is 0: %v", err)
	}
}

func TestLoadReportAndFormatMarkdown(t *testing.T) {
	rep := Report{
		Suite:          "pr-suite",
		Passed:         1,
		Failed:         1,
		Trials:         3,
		PassRate:       5.0 / 6.0,
		PassAtK:        1.0,
		PassPowK:       0.5,
		P95LatencyMs:   420,
		TotalCostCents: 12,
		TotalCostUSD:   0.12,
		TotalTokens:    1500,
		Cells: []CellResult{
			{
				Case: "case|pipe", Worker: "claude", Passed: true,
				TokensIn: 500, TokensOut: 250, USDCents: 6, ExactUSD: 0.06,
				Trials: 3, TrialsPassed: 3, PassRate: 1.0, PassAtK: 1.0, PassPowK: 1.0,
				P95LatencyMs: 300, JudgeScore: floatPtr(0.95),
			},
			{
				Case: "case-fail", Worker: "gemini", Passed: false,
				TokensIn: 500, TokensOut: 250, USDCents: 6, ExactUSD: 0.06,
				Trials: 3, TrialsPassed: 2, PassRate: 2.0 / 3.0, PassAtK: 1.0, PassPowK: 0.0,
				P95LatencyMs: 420, JudgeScore: floatPtr(0.62),
			},
		},
	}

	p := filepath.Join(t.TempDir(), "baseline.json")
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	loaded, err := LoadReport(p)
	if err != nil {
		t.Fatalf("LoadReport: %v", err)
	}
	if loaded.Suite != "pr-suite" || len(loaded.Cells) != 2 || loaded.TotalCostCents != 12 {
		t.Fatalf("loaded mismatch: %+v", loaded)
	}

	mdNoDiff := FormatMarkdown(rep, nil)
	for _, want := range []string{
		"## Eval Report: `pr-suite` (FAIL)",
		`case\|pipe`,
		"pass@3=100.0%",
		"pass^3=50.0%",
		"| Case | Worker | Result |",
	} {
		if !strings.Contains(mdNoDiff, want) {
			t.Errorf("standalone markdown missing %q:\n%s", want, mdNoDiff)
		}
	}

	baseAllPass := rep
	baseAllPass.Failed = 0
	baseAllPass.Passed = 2
	baseAllPass.Cells = append([]CellResult(nil), rep.Cells...)
	baseAllPass.Cells[1].Passed = true
	diff := DiffReports(baseAllPass, rep, DiffOptions{MaxCostDeltaPct: 10})
	mdDiff := FormatMarkdown(rep, &diff)
	for _, want := range []string{
		"### Baseline Diff (REGRESSION)",
		"REGRESSED (PASS -> FAIL)",
		"1 status regression(s)",
		"| Case | Worker | Diff | Score | Tokens | Cost (USD) | Latency |",
	} {
		if !strings.Contains(mdDiff, want) {
			t.Errorf("diff markdown missing %q:\n%s", want, mdDiff)
		}
	}
}
