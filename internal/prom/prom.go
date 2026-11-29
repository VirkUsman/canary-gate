// Package prom is the only place that talks to Prometheus. Everything else
// sees the Querier interface.
package prom

import (
	"context"
	"errors"
	"time"
)

// Sample is one instant-vector value and the time Prometheus attached to it.
type Sample struct {
	Value     float64
	Timestamp time.Time
}

// Querier runs an instant query evaluated at `at`.
type Querier interface {
	Query(ctx context.Context, promql string, at time.Time) (Sample, error)
}

var (
	// ErrNoData means the query returned an empty vector.
	ErrNoData = errors.New("prometheus returned no samples")
	// ErrAmbiguous means the query returned more than one series, so there is
	// no single number to act on.
	ErrAmbiguous = errors.New("prometheus returned more than one series")
	// ErrBadResponse covers malformed JSON and unexpected result types.
	ErrBadResponse = errors.New("malformed prometheus response")
)
