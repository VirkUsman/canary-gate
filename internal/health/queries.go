// Package health turns Prometheus numbers into one of three verdicts:
// healthy, unhealthy, or unknown. Unknown is its own answer because missing,
// stale or NaN data is not evidence that a release is fine.
package health

import (
	"fmt"
	"strings"
	"time"
)

// Metrics names the series the canary is judged on.
type Metrics struct {
	// RequestMetric is a counter with an HTTP status-class label, e.g. http_requests_total.
	RequestMetric string
	// ErrorMatcher selects error series, e.g. `code=~"5.."`.
	ErrorMatcher string
	// DurationMetric is the histogram base name, e.g. http_request_duration_seconds.
	DurationMetric string
	// Selector picks the canary pods' series, e.g. `deployment="checkout-canary"`.
	Selector string
}

func (m Metrics) sel(extra string) string {
	parts := []string{}
	if m.Selector != "" {
		parts = append(parts, m.Selector)
	}
	if extra != "" {
		parts = append(parts, extra)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// promDuration renders a duration in PromQL's own units, in whole seconds so
// 90m never turns into a fractional hour.
func promDuration(d time.Duration) string {
	return fmt.Sprintf("%ds", int64(d/time.Second))
}

// ErrorRatio is errors over all requests across window.
func (m Metrics) ErrorRatio(window time.Duration) string {
	w := promDuration(window)
	return fmt.Sprintf("sum(rate(%s%s[%s])) / sum(rate(%s%s[%s]))",
		m.RequestMetric, m.sel(m.ErrorMatcher), w,
		m.RequestMetric, m.sel(""), w)
}

// P99 is the 99th percentile latency in seconds across window.
func (m Metrics) P99(window time.Duration) string {
	return fmt.Sprintf("histogram_quantile(0.99, sum by (le) (rate(%s_bucket%s[%s])))",
		m.DurationMetric, m.sel(""), promDuration(window))
}

// LastSeen is the unix time of the newest sample of the request counter, used
// to notice that the canary stopped being scraped.
func (m Metrics) LastSeen() string {
	return fmt.Sprintf("max(timestamp(%s%s))", m.RequestMetric, m.sel(""))
}
