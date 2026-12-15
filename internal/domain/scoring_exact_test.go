package domain

import (
	"math"
	"testing"
)

func TestComputeExpectedLossMinor_ExactIntegerRounding(t *testing.T) {
	// Source: code review Major #4 & AGENTS.md invariant (exact big.Int half-away-from-zero rounding, no float64).
	zero := int64(0)

	// price_minor=50, score=29, balance=0 => exact 50 * 29 / 100 = 14.5 => half-away-from-zero = 15.
	// Note: IEEE-754 float64 computes 50.0 * (29.0/100.0) = 14.499999999999998 -> math.Round gives 14 (wrong!).
	if got := computeExpectedLossMinor(50, 29, &zero); got != 15 {
		t.Fatalf("computeExpectedLossMinor(50, 29, 0) = %d, want 15", got)
	}
	if got := computeExpectedLossMinor(50, 29, nil); got != 15 {
		t.Fatalf("computeExpectedLossMinor(50, 29, nil) = %d, want 15", got)
	}

	// Zero price: no division by zero, returns 0.
	if got := computeExpectedLossMinor(0, 75, &zero); got != 0 {
		t.Fatalf("computeExpectedLossMinor(0, 75, 0) = %d, want 0", got)
	}
	if got := computeBalancePoints(0, &zero); got != 0 {
		t.Fatalf("computeBalancePoints(0, 0) = %d, want 0", got)
	}

	// Exact half-away-from-zero for balance points: deficit=39, price=40 -> 39*20/40 = 19.5 -> 20.
	balOne := int64(1)
	if got := computeBalancePoints(40, &balOne); got != 20 {
		t.Fatalf("computeBalancePoints(40, 1) = %d, want 20", got)
	}

	// MaxInt64 price with score=100, balance=0 must not overflow int64.
	if got := computeExpectedLossMinor(math.MaxInt64, 100, &zero); got != math.MaxInt64 {
		t.Fatalf("computeExpectedLossMinor(MaxInt64, 100, 0) = %d, want %d", got, int64(math.MaxInt64))
	}
}
