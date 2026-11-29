// Package slo holds the error-budget arithmetic: burn rate and the
// multi-window multi-burn-rate rule from the Google SRE workbook.
package slo

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// Objective is the success target as a fraction, e.g. 0.999.
type Objective float64

// Validate rejects objectives with no budget to burn or more than a whole one.
func (o Objective) Validate() error {
	if math.IsNaN(float64(o)) || o <= 0 || o >= 1 {
		return fmt.Errorf("objective %v must be strictly between 0 and 1", float64(o))
	}
	return nil
}

// Budget is the allowed error ratio, 1 - objective.
func (o Objective) Budget() float64 { return 1 - float64(o) }

// BurnRate is how many times faster than "exactly on budget" errors are
// being spent. 1.0 uses the budget up exactly at the end of the SLO period.
func BurnRate(errorRatio float64, o Objective) float64 {
	return errorRatio / o.Budget()
}

// BudgetConsumed is the share of the whole period's budget spent when the
// burn rate holds for window. 14.4x for one hour of a 30 day period is 2%.
func BudgetConsumed(burn float64, window, period time.Duration) float64 {
	return burn * float64(window) / float64(period)
}

// Pair is one alert condition: both the long and the short window must be
// above Burn. The long window proves it is not a blip, the short one proves
// it is still happening, so the alert clears soon after the problem does.
type Pair struct {
	Long  time.Duration
	Short time.Duration
	Burn  float64
}

// DefaultPairs are the two page-level pairs from the SRE workbook table:
// 2% of a 30 day budget in 1 hour, and 5% in 6 hours.
func DefaultPairs() []Pair {
	return []Pair{
		{Long: time.Hour, Short: 5 * time.Minute, Burn: 14.4},
		{Long: 6 * time.Hour, Short: 30 * time.Minute, Burn: 6},
	}
}

// Validate checks a pair is usable.
func (p Pair) Validate() error {
	switch {
	case p.Long <= 0 || p.Short <= 0:
		return errors.New("windows must be positive")
	case p.Short >= p.Long:
		return fmt.Errorf("short window %v must be shorter than long window %v", p.Short, p.Long)
	case math.IsNaN(p.Burn) || p.Burn <= 0:
		return errors.New("burn threshold must be positive")
	}
	return nil
}

// Breached reports whether the pair fires for the given burn rates. NaN on
// either side never fires: callers must treat missing data separately.
func (p Pair) Breached(longBurn, shortBurn float64) bool {
	// 1 - 0.999 is 0.0010000000000000009 in float64, so a ratio of exactly
	// 0.0144 gives a burn of 14.399999999999991 and would miss a 14.4 threshold.
	// A relative tolerance of one part in a billion closes that gap.
	min := p.Burn * (1 - 1e-9)
	return longBurn >= min && shortBurn >= min
}
