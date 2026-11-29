package health

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/VirkUsman/canary-gate/internal/prom"
	"github.com/VirkUsman/canary-gate/internal/slo"
)

var now = time.Unix(1_700_000_000, 0)

func spec() Spec {
	return Spec{
		Objective:     0.999,
		Pairs:         slo.DefaultPairs(),
		LatencyP99:    500 * time.Millisecond,
		LatencyWindow: 5 * time.Minute,
		MaxStaleness:  2 * time.Minute,
		Metrics: Metrics{
			RequestMetric:  "http_requests_total",
			ErrorMatcher:   `code=~"5.."`,
			DurationMetric: "http_request_duration_seconds",
			Selector:       `deployment="checkout-canary"`,
		},
	}
}

func fresh(v float64) prom.Sample { return prom.Sample{Value: v, Timestamp: now} }

// rig serves healthy numbers (error ratio 0.0001, p99 120ms, scraped 5s ago)
// and lets a test overwrite individual answers.
type rig struct {
	m *prom.Mock
	s Spec
}

func newRig() *rig {
	s := spec()
	m := prom.NewMock()
	m.Default = func(q string, at time.Time) (prom.Sample, error) { return fresh(0.0001), nil }
	m.Set(s.Metrics.LastSeen(), fresh(float64(now.Add(-5*time.Second).Unix())), nil)
	m.Set(s.Metrics.P99(s.LatencyWindow), fresh(0.12), nil)
	return &rig{m: m, s: s}
}

func (r *rig) ratio(w time.Duration, s prom.Sample, err error) {
	r.m.Set(r.s.Metrics.ErrorRatio(w), s, err)
}

func (r *rig) eval() Result {
	return (&Evaluator{Q: r.m, Spec: r.s}).Evaluate(context.Background(), now)
}

func hasReason(r Result, sub string) bool {
	for _, x := range r.Reasons {
		if strings.Contains(x, sub) {
			return true
		}
	}
	return false
}

func TestHealthy(t *testing.T) {
	r := newRig().eval()
	if r.Verdict != Healthy {
		t.Fatalf("%v %v", r.Verdict, r.Reasons)
	}
	if got := r.Burn[time.Hour]; math.Abs(got-0.1) > 1e-9 {
		t.Fatalf("burn %v", got)
	}
	if r.P99 != 120*time.Millisecond {
		t.Fatalf("p99 %v", r.P99)
	}
}

func TestBurnRateRules(t *testing.T) {
	cases := []struct {
		name string
		set  map[time.Duration]float64 // error ratios per window
		want Verdict
	}{
		// 0.0144 / 0.001 = 14.4x
		{"fast pair breached", map[time.Duration]float64{time.Hour: 0.0144, 5 * time.Minute: 0.03}, Unhealthy},
		{"fast long only, short recovered", map[time.Duration]float64{time.Hour: 0.0144, 5 * time.Minute: 0.0001}, Healthy},
		{"fast short spike only", map[time.Duration]float64{time.Hour: 0.0001, 5 * time.Minute: 0.5}, Healthy},
		{"slow pair breached", map[time.Duration]float64{6 * time.Hour: 0.006, 30 * time.Minute: 0.007}, Unhealthy},
		{"just under slow threshold", map[time.Duration]float64{6 * time.Hour: 0.0059, 30 * time.Minute: 0.007}, Healthy},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rg := newRig()
			for w, v := range c.set {
				rg.ratio(w, fresh(v), nil)
			}
			if got := rg.eval(); got.Verdict != c.want {
				t.Fatalf("got %v (%v) want %v", got.Verdict, got.Reasons, c.want)
			}
		})
	}
}

func TestLatency(t *testing.T) {
	rg := newRig()
	rg.m.Set(rg.s.Metrics.P99(rg.s.LatencyWindow), fresh(0.9), nil)
	got := rg.eval()
	if got.Verdict != Unhealthy || !hasReason(got, "p99") {
		t.Fatalf("%v %v", got.Verdict, got.Reasons)
	}
	rg = newRig()
	rg.s.LatencyP99 = 0 // disabled: a slow canary passes
	rg.m.Set(rg.s.Metrics.P99(rg.s.LatencyWindow), fresh(9), nil)
	if got := rg.eval(); got.Verdict != Healthy {
		t.Fatalf("disabled check still failed: %v", got.Reasons)
	}
}

// Every way the data can be bad must come out Unknown, never Healthy.
func TestFaultInjectionIsNeverHealthy(t *testing.T) {
	short := 5 * time.Minute
	cases := []struct {
		name  string
		apply func(r *rig)
		why   string
	}{
		{"stale sample timestamp", func(r *rig) {
			r.ratio(short, prom.Sample{Value: 0, Timestamp: now.Add(-10 * time.Minute)}, nil)
		}, "old"},
		{"stale newest scrape", func(r *rig) {
			r.m.Set(r.s.Metrics.LastSeen(), fresh(float64(now.Add(-30*time.Minute).Unix())), nil)
		}, "newest scrape"},
		{"prometheus 500", func(r *rig) {
			r.ratio(time.Hour, prom.Sample{}, &prom.HTTPError{Status: 500, Body: "boom"})
		}, "HTTP 500"},
		{"prometheus 503", func(r *rig) {
			r.m.Set(r.s.Metrics.P99(r.s.LatencyWindow), prom.Sample{}, &prom.HTTPError{Status: 503})
		}, "503"},
		{"timeout", func(r *rig) {
			r.ratio(6*time.Hour, prom.Sample{}, context.DeadlineExceeded)
		}, "timed out"},
		{"NaN error ratio", func(r *rig) { r.ratio(short, fresh(math.NaN()), nil) }, "NaN"},
		{"+Inf error ratio", func(r *rig) { r.ratio(short, fresh(math.Inf(1)), nil) }, "Inf"},
		{"empty vector", func(r *rig) { r.ratio(time.Hour, prom.Sample{}, prom.ErrNoData) }, "no data"},
		{"NaN p99 (no traffic)", func(r *rig) { r.m.Set(r.s.Metrics.P99(r.s.LatencyWindow), fresh(math.NaN()), nil) }, "NaN"},
		{"ratio above one", func(r *rig) { r.ratio(short, fresh(2), nil) }, "outside"},
		{"negative ratio", func(r *rig) { r.ratio(short, fresh(-0.1), nil) }, "outside"},
		{"freshness query fails", func(r *rig) { r.m.Set(r.s.Metrics.LastSeen(), prom.Sample{}, errors.New("conn refused")) }, "freshness"},
		{"freshness is NaN", func(r *rig) { r.m.Set(r.s.Metrics.LastSeen(), fresh(math.NaN()), nil) }, "freshness"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rg := newRig()
			c.apply(rg)
			got := rg.eval()
			if got.Verdict != Unknown {
				t.Fatalf("verdict %v, want Unknown (%v)", got.Verdict, got.Reasons)
			}
			if !hasReason(got, c.why) {
				t.Fatalf("reasons %v lack %q", got.Reasons, c.why)
			}
		})
	}
}

func TestBreachOutranksMissingData(t *testing.T) {
	rg := newRig()
	rg.ratio(time.Hour, fresh(0.05), nil)
	rg.ratio(5*time.Minute, fresh(0.05), nil)
	rg.ratio(6*time.Hour, prom.Sample{}, prom.ErrNoData)
	if got := rg.eval(); got.Verdict != Unhealthy {
		t.Fatalf("got %v %v", got.Verdict, got.Reasons)
	}
}

func TestHalfAPairIsNotAnAlarm(t *testing.T) {
	// The long window is over threshold but the short one is missing: that
	// is not enough to roll back, and not enough to call healthy either.
	rg := newRig()
	rg.ratio(time.Hour, fresh(0.05), nil)
	rg.ratio(5*time.Minute, prom.Sample{}, prom.ErrNoData)
	if got := rg.eval(); got.Verdict != Unknown {
		t.Fatalf("got %v %v", got.Verdict, got.Reasons)
	}
}

func TestStalenessCheckCanBeDisabled(t *testing.T) {
	rg := newRig()
	rg.s.MaxStaleness = 0
	rg.ratio(5*time.Minute, prom.Sample{Value: 0, Timestamp: now.Add(-24 * time.Hour)}, nil)
	if got := rg.eval(); got.Verdict != Healthy {
		t.Fatalf("%v %v", got.Verdict, got.Reasons)
	}
}

func TestQueriesAreWhatWeThink(t *testing.T) {
	m := spec().Metrics
	got := m.ErrorRatio(90 * time.Minute)
	want := `sum(rate(http_requests_total{deployment="checkout-canary",code=~"5.."}[5400s])) / sum(rate(http_requests_total{deployment="checkout-canary"}[5400s]))`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	if p := m.P99(5 * time.Minute); !strings.Contains(p, "histogram_quantile(0.99, sum by (le) (rate(http_request_duration_seconds_bucket{deployment=\"checkout-canary\"}[300s])))") {
		t.Fatal(p)
	}
	if (Metrics{RequestMetric: "x"}).LastSeen() != "max(timestamp(x{}))" {
		t.Fatal((Metrics{RequestMetric: "x"}).LastSeen())
	}
}
