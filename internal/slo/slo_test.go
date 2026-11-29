package slo

import (
	"math"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestBurnRate(t *testing.T) {
	cases := []struct {
		name string
		obj  Objective
		errs float64
		want float64
	}{
		{"on budget", 0.999, 0.001, 1},
		{"fast burn", 0.999, 0.0144, 14.4},
		{"no errors", 0.999, 0, 0},
		{"looser slo", 0.99, 0.06, 6},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := BurnRate(c.errs, c.obj); !near(got, c.want) {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
}

// The workbook's table: 14.4x for 1h burns 2% of a 30d budget, 6x for 6h
// burns 5%. If these two numbers drift the defaults are wrong.
func TestWorkbookBudgetShares(t *testing.T) {
	period := 30 * 24 * time.Hour
	if got := BudgetConsumed(14.4, time.Hour, period); !near(got, 0.02) {
		t.Fatalf("1h at 14.4x: %v", got)
	}
	if got := BudgetConsumed(6, 6*time.Hour, period); !near(got, 0.05) {
		t.Fatalf("6h at 6x: %v", got)
	}
	for _, p := range DefaultPairs() {
		if err := p.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPairBreached(t *testing.T) {
	p := Pair{Long: time.Hour, Short: 5 * time.Minute, Burn: 14.4}
	cases := []struct {
		name        string
		long, short float64
		want        bool
	}{
		{"both over", 20, 30, true},
		{"exactly at threshold", 14.4, 14.4, true},
		{"long over, short recovered", 20, 2, false},
		{"short spike only", 3, 40, false},
		{"both under", 1, 1, false},
		{"NaN long", math.NaN(), 30, false},
		{"NaN short", 30, math.NaN(), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := p.Breached(c.long, c.short); got != c.want {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
}

func TestValidation(t *testing.T) {
	for _, o := range []Objective{0, 1, -0.5, 1.5, Objective(math.NaN())} {
		if o.Validate() == nil {
			t.Errorf("objective %v accepted", float64(o))
		}
	}
	if err := Objective(0.999).Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []Pair{
		{Long: 0, Short: time.Minute, Burn: 1},
		{Long: time.Minute, Short: time.Hour, Burn: 1},
		{Long: time.Hour, Short: time.Hour, Burn: 1},
		{Long: time.Hour, Short: time.Minute, Burn: 0},
		{Long: time.Hour, Short: time.Minute, Burn: math.NaN()},
	}
	for i, p := range bad {
		if p.Validate() == nil {
			t.Errorf("pair %d accepted", i)
		}
	}
}

// Regression: found by the evaluator tests. Floating point put the burn of a
// 1.44% error ratio at 14.399999999999991, just under the 14.4 threshold.
func TestThresholdSurvivesFloatingPoint(t *testing.T) {
	burn := BurnRate(0.0144, 0.999)
	if burn >= 14.4 {
		t.Skip("this platform rounds the other way; nothing to guard")
	}
	p := Pair{Long: time.Hour, Short: 5 * time.Minute, Burn: 14.4}
	if !p.Breached(burn, burn) {
		t.Fatalf("burn %v should count as 14.4x", burn)
	}
	if p.Breached(14.39, 14.39) {
		t.Fatal("tolerance is too wide")
	}
}
