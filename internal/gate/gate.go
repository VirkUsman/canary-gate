// Package gate turns a stream of verdicts into decisions. It is where the
// hysteresis lives: one good reading never promotes and one bad reading
// never rolls back.
package gate

import (
	"fmt"

	"github.com/VirkUsman/canary-gate/internal/health"
)

// Action is what the controller should do with the current step.
type Action int

const (
	// Hold keeps the step and evaluates again.
	Hold Action = iota
	// Promote moves to the next step (or finishes, on the last one).
	Promote
	// Pause enters the Paused state: the evidence is missing.
	Pause
	// Rollback abandons the canary.
	Rollback
)

func (a Action) String() string {
	return [...]string{"hold", "promote", "pause", "rollback"}[a]
}

// Decision is an Action with its reason.
type Decision struct {
	Action Action
	Reason string
}

// Policy sets how much evidence each decision needs.
type Policy struct {
	// HealthyToPromote is the number of consecutive healthy evaluations
	// before a step is promoted.
	HealthyToPromote int
	// UnhealthyToRollback is the number of consecutive unhealthy evaluations
	// before rollback. Unknown evaluations do not count and do not reset it.
	UnhealthyToRollback int
}

// Validate checks the counts.
func (p Policy) Validate() error {
	if p.HealthyToPromote < 1 || p.UnhealthyToRollback < 1 {
		return fmt.Errorf("policy counts must be at least 1, got promote=%d rollback=%d", p.HealthyToPromote, p.UnhealthyToRollback)
	}
	return nil
}

// Gate carries the streaks for one step. It is not safe for concurrent use.
type Gate struct {
	P         Policy
	healthy   int
	unhealthy int
}

// New returns a Gate with zeroed streaks.
func New(p Policy) *Gate { return &Gate{P: p} }

// Reset clears both streaks. Call it whenever the step changes: evidence
// gathered at 5% says little about 25%.
func (g *Gate) Reset() { g.healthy, g.unhealthy = 0, 0 }

// Streaks reports the current counts, for logs.
func (g *Gate) Streaks() (healthy, unhealthy int) { return g.healthy, g.unhealthy }

// Observe folds one verdict in and returns the decision.
func (g *Gate) Observe(v health.Verdict) Decision {
	switch v {
	case health.Healthy:
		g.healthy++
		g.unhealthy = 0
		if g.healthy >= g.P.HealthyToPromote {
			g.Reset()
			return Decision{Promote, fmt.Sprintf("%d consecutive healthy evaluations", g.P.HealthyToPromote)}
		}
		return Decision{Hold, fmt.Sprintf("healthy %d of %d needed", g.healthy, g.P.HealthyToPromote)}
	case health.Unhealthy:
		g.unhealthy++
		g.healthy = 0
		if g.unhealthy >= g.P.UnhealthyToRollback {
			return Decision{Rollback, fmt.Sprintf("%d consecutive unhealthy evaluations", g.unhealthy)}
		}
		return Decision{Hold, fmt.Sprintf("unhealthy %d of %d before rollback", g.unhealthy, g.P.UnhealthyToRollback)}
	default:
		// No evidence: the healthy streak is lost, the unhealthy one is kept.
		g.healthy = 0
		return Decision{Pause, "no trustworthy data"}
	}
}
