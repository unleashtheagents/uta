package budget

import (
	"errors"
	"testing"
)

func TestBudget_SubCentExactUSDAccumulatesAndTripsCap(t *testing.T) {
	b := &Budget{MaxUSDCents: 2} // $0.02 cap

	// Nine calls of $0.002 = $0.018 (18,000 micro-USD): should warn at 80% ($0.016)
	// on call 8, never trip early, and trip on call 10 ($0.020).
	sawWarn := false
	for i := 1; i <= 9; i++ {
		warn, err := b.AddOutcome(Usage{TokensIn: 100, TokensOut: 50, ApproxUSDCents: 0, ExactUSD: 0.002})
		if err != nil {
			t.Fatalf("call %d unexpectedly tripped cap: %v", i, err)
		}
		if warn != nil && warn.Kind == "usd_cents" {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Fatal("expected 80% usd_cents warning across sub-cent ExactUSD accumulation")
	}
	if got := b.TotalMicroUSD(); got != 18_000 {
		t.Fatalf("TotalMicroUSD = %d, want 18000", got)
	}

	_, err := b.AddOutcome(Usage{TokensIn: 100, TokensOut: 50, ApproxUSDCents: 0, ExactUSD: 0.002})
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("call 10 err = %v, want ErrBudgetExceeded", err)
	}
	if got := b.TotalUSDCents(); got != 2 {
		t.Fatalf("TotalUSDCents = %d, want 2", got)
	}
}
