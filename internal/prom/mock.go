package prom

import (
	"context"
	"sync"
	"time"
)

// Mock answers queries from a map keyed by the exact PromQL text, or from a
// fallback function. It is safe for concurrent use.
type Mock struct {
	mu      sync.Mutex
	Fixed   map[string]Result
	Default func(promql string, at time.Time) (Sample, error)
	calls   []string
}

// Result is a canned answer.
type Result struct {
	Sample Sample
	Err    error
}

// NewMock returns an empty mock; unknown queries return ErrNoData.
func NewMock() *Mock { return &Mock{Fixed: map[string]Result{}} }

// Set registers the answer for one query.
func (m *Mock) Set(promql string, s Sample, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Fixed[promql] = Result{Sample: s, Err: err}
}

// Query implements Querier.
func (m *Mock) Query(ctx context.Context, promql string, at time.Time) (Sample, error) {
	if err := ctx.Err(); err != nil {
		return Sample{}, err
	}
	m.mu.Lock()
	m.calls = append(m.calls, promql)
	r, ok := m.Fixed[promql]
	def := m.Default
	m.mu.Unlock()
	if ok {
		return r.Sample, r.Err
	}
	if def != nil {
		return def(promql, at)
	}
	return Sample{}, ErrNoData
}

// Calls returns the queries seen, in order.
func (m *Mock) Calls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.calls...)
}
