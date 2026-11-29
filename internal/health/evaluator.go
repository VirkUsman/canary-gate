package health

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/VirkUsman/canary-gate/internal/prom"
	"github.com/VirkUsman/canary-gate/internal/slo"
)

// Verdict is the outcome of one evaluation.
type Verdict int

const (
	// Unknown means the data could not be trusted. Never a reason to promote.
	Unknown Verdict = iota
	Healthy
	Unhealthy
)

func (v Verdict) String() string {
	switch v {
	case Healthy:
		return "healthy"
	case Unhealthy:
		return "unhealthy"
	default:
		return "unknown"
	}
}

// Spec is what the evaluator checks.
type Spec struct {
	Objective slo.Objective
	Pairs     []slo.Pair
	// LatencyP99 is the ceiling for p99 latency; zero disables the check.
	LatencyP99    time.Duration
	LatencyWindow time.Duration
	// MaxStaleness is how old a sample, or the newest scrape, may be.
	MaxStaleness time.Duration
	Metrics      Metrics
}

// Result explains a verdict.
type Result struct {
	Verdict Verdict
	// Reasons has one line per finding, in the order they were found.
	Reasons []string
	// Burn maps a window to its measured burn rate, for windows with good data.
	Burn map[time.Duration]float64
	P99  time.Duration
}

// Evaluator judges the canary from Prometheus data.
type Evaluator struct {
	Q    prom.Querier
	Spec Spec
}

// Evaluate runs every check at time `at`. It never returns an error: a query
// that fails is an Unknown finding, so callers cannot forget to handle it.
func (e *Evaluator) Evaluate(ctx context.Context, at time.Time) Result {
	res := Result{Burn: map[time.Duration]float64{}}
	unknown := func(format string, a ...any) {
		res.Reasons = append(res.Reasons, "unknown: "+fmt.Sprintf(format, a...))
	}
	unhealthy := false

	// Freshness first: if the canary is not being scraped, rates computed over
	// long windows still return numbers that describe the past.
	if e.Spec.MaxStaleness > 0 {
		if s, err := e.Q.Query(ctx, e.Spec.Metrics.LastSeen(), at); err != nil {
			unknown("freshness query: %v", describe(err))
		} else if bad(s.Value) {
			unknown("freshness query returned %v", s.Value)
		} else if age := at.Sub(time.Unix(0, int64(s.Value*1e9))); age > e.Spec.MaxStaleness {
			unknown("newest scrape is %s old, limit %s", age.Round(time.Second), e.Spec.MaxStaleness)
		}
	}

	windows := map[time.Duration]bool{}
	for _, p := range e.Spec.Pairs {
		windows[p.Long], windows[p.Short] = true, true
	}
	good := map[time.Duration]bool{}
	for w := range windows {
		s, err := e.Q.Query(ctx, e.Spec.Metrics.ErrorRatio(w), at)
		if err != nil {
			unknown("error ratio over %s: %v", w, describe(err))
			continue
		}
		if why := e.untrusted(s, at); why != "" {
			unknown("error ratio over %s: %s", w, why)
			continue
		}
		if s.Value < 0 || s.Value > 1 {
			unknown("error ratio over %s is %v, outside [0,1]", w, s.Value)
			continue
		}
		res.Burn[w] = slo.BurnRate(s.Value, e.Spec.Objective)
		good[w] = true
	}
	for _, p := range e.Spec.Pairs {
		if !good[p.Long] || !good[p.Short] {
			continue
		}
		if p.Breached(res.Burn[p.Long], res.Burn[p.Short]) {
			unhealthy = true
			res.Reasons = append(res.Reasons, fmt.Sprintf("unhealthy: burn %.1fx over %s and %.1fx over %s, both at or above %.1fx",
				res.Burn[p.Long], p.Long, res.Burn[p.Short], p.Short, p.Burn))
		}
	}

	if e.Spec.LatencyP99 > 0 {
		s, err := e.Q.Query(ctx, e.Spec.Metrics.P99(e.Spec.LatencyWindow), at)
		switch {
		case err != nil:
			unknown("p99 query: %v", describe(err))
		case e.untrusted(s, at) != "":
			unknown("p99: %s", e.untrusted(s, at))
		default:
			res.P99 = time.Duration(s.Value * float64(time.Second))
			if res.P99 > e.Spec.LatencyP99 {
				unhealthy = true
				res.Reasons = append(res.Reasons, fmt.Sprintf("unhealthy: p99 %s above limit %s", res.P99.Round(time.Millisecond), e.Spec.LatencyP99))
			}
		}
	}

	hasUnknown := false
	for _, r := range res.Reasons {
		if strings.HasPrefix(r, "unknown:") {
			hasUnknown = true
		}
	}
	switch {
	case unhealthy:
		// A breach measured on good data stands even if something else is missing.
		res.Verdict = Unhealthy
	case hasUnknown:
		res.Verdict = Unknown
	default:
		res.Verdict = Healthy
		res.Reasons = append(res.Reasons, "healthy: every window under its burn threshold")
	}
	return res
}

// untrusted returns why a sample must not be used, or "".
func (e *Evaluator) untrusted(s prom.Sample, at time.Time) string {
	if bad(s.Value) {
		return fmt.Sprintf("value is %v", s.Value)
	}
	if e.Spec.MaxStaleness > 0 && !s.Timestamp.IsZero() {
		if age := at.Sub(s.Timestamp); age > e.Spec.MaxStaleness {
			return fmt.Sprintf("sample is %s old, limit %s", age.Round(time.Second), e.Spec.MaxStaleness)
		}
	}
	return ""
}

func bad(f float64) bool { return math.IsNaN(f) || math.IsInf(f, 0) }

func describe(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, prom.ErrNoData):
		return "no data"
	}
	return err.Error()
}
