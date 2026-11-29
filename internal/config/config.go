// Package config loads and validates the controller's YAML file.
package config

import (
	"bytes"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/VirkUsman/canary-gate/internal/gate"
	"github.com/VirkUsman/canary-gate/internal/health"
	"github.com/VirkUsman/canary-gate/internal/slo"
)

// Config is the whole file.
type Config struct {
	Namespace string `yaml:"namespace"`
	Stable    string `yaml:"stable"`
	Canary    string `yaml:"canary"`
	// Steps are canary traffic shares in percent, strictly increasing, ending at 100.
	Steps []int `yaml:"steps"`

	Interval            time.Duration `yaml:"interval"`
	HealthyEvaluations  int           `yaml:"healthyEvaluations"`
	RollbackAfter       int           `yaml:"rollbackAfter"`
	StepTimeout         time.Duration `yaml:"stepTimeout"`
	MaxActuationFailure int           `yaml:"maxActuationFailures"`

	Prometheus struct {
		URL          string        `yaml:"url"`
		Timeout      time.Duration `yaml:"timeout"`
		MaxStaleness time.Duration `yaml:"maxStaleness"`
	} `yaml:"prometheus"`

	SLO struct {
		Objective float64 `yaml:"objective"`
		Windows   []struct {
			Long  time.Duration `yaml:"long"`
			Short time.Duration `yaml:"short"`
			Burn  float64       `yaml:"burn"`
		} `yaml:"windows"`
		LatencyP99    time.Duration `yaml:"latencyP99"`
		LatencyWindow time.Duration `yaml:"latencyWindow"`
	} `yaml:"slo"`

	Metrics struct {
		Requests string `yaml:"requests"`
		Errors   string `yaml:"errors"`
		Duration string `yaml:"duration"`
		Selector string `yaml:"selector"`
	} `yaml:"metrics"`
}

// Load reads and validates a file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse decodes YAML, rejecting unknown keys so a typo does not silently fall
// back to a default, then fills defaults and validates.
func Parse(b []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.defaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) defaults() {
	if c.Namespace == "" {
		c.Namespace = "default"
	}
	if len(c.Steps) == 0 {
		c.Steps = []int{5, 25, 50, 100}
	}
	if c.Interval == 0 {
		c.Interval = 30 * time.Second
	}
	if c.HealthyEvaluations == 0 {
		c.HealthyEvaluations = 3
	}
	if c.RollbackAfter == 0 {
		c.RollbackAfter = 2
	}
	if c.StepTimeout == 0 {
		c.StepTimeout = 30 * time.Minute
	}
	if c.MaxActuationFailure == 0 {
		c.MaxActuationFailure = 3
	}
	if c.Prometheus.Timeout == 0 {
		c.Prometheus.Timeout = 5 * time.Second
	}
	if c.Prometheus.MaxStaleness == 0 {
		c.Prometheus.MaxStaleness = 2 * time.Minute
	}
	if c.SLO.LatencyWindow == 0 {
		c.SLO.LatencyWindow = 5 * time.Minute
	}
	if len(c.SLO.Windows) == 0 {
		for _, p := range slo.DefaultPairs() {
			c.SLO.Windows = append(c.SLO.Windows, struct {
				Long  time.Duration `yaml:"long"`
				Short time.Duration `yaml:"short"`
				Burn  float64       `yaml:"burn"`
			}{p.Long, p.Short, p.Burn})
		}
	}
	if c.Metrics.Requests == "" {
		c.Metrics.Requests = "http_requests_total"
	}
	if c.Metrics.Errors == "" {
		c.Metrics.Errors = `code=~"5.."`
	}
	if c.Metrics.Duration == "" {
		c.Metrics.Duration = "http_request_duration_seconds"
	}
}

// Validate checks every field that has a rule.
func (c *Config) Validate() error {
	if c.Stable == "" || c.Canary == "" {
		return fmt.Errorf("stable and canary deployment names are required")
	}
	if c.Stable == c.Canary {
		return fmt.Errorf("stable and canary must be different deployments, both are %q", c.Stable)
	}
	prev := 0
	for _, s := range c.Steps {
		if s <= prev || s > 100 {
			return fmt.Errorf("steps must be strictly increasing percentages up to 100, got %v", c.Steps)
		}
		prev = s
	}
	if prev != 100 {
		return fmt.Errorf("the last step must be 100, got %v", c.Steps)
	}
	if c.Interval <= 0 || c.StepTimeout <= 0 {
		return fmt.Errorf("interval and stepTimeout must be positive")
	}
	if c.StepTimeout < c.Interval*time.Duration(c.HealthyEvaluations) {
		return fmt.Errorf("stepTimeout %v is shorter than %d evaluations at %v, no step could ever promote",
			c.StepTimeout, c.HealthyEvaluations, c.Interval)
	}
	if c.Prometheus.URL == "" {
		return fmt.Errorf("prometheus.url is required")
	}
	if err := slo.Objective(c.SLO.Objective).Validate(); err != nil {
		return fmt.Errorf("slo.objective: %w", err)
	}
	for i, p := range c.Pairs() {
		if err := p.Validate(); err != nil {
			return fmt.Errorf("slo.windows[%d]: %w", i, err)
		}
	}
	if c.SLO.LatencyP99 < 0 {
		return fmt.Errorf("slo.latencyP99 must not be negative")
	}
	if c.MaxActuationFailure < 1 {
		return fmt.Errorf("maxActuationFailures must be at least 1")
	}
	return c.Policy().Validate()
}

// Pairs converts the window list.
func (c *Config) Pairs() []slo.Pair {
	var out []slo.Pair
	for _, w := range c.SLO.Windows {
		out = append(out, slo.Pair{Long: w.Long, Short: w.Short, Burn: w.Burn})
	}
	return out
}

// Policy is the gate policy.
func (c *Config) Policy() gate.Policy {
	return gate.Policy{HealthyToPromote: c.HealthyEvaluations, UnhealthyToRollback: c.RollbackAfter}
}

// HealthSpec is what the evaluator needs.
func (c *Config) HealthSpec() health.Spec {
	return health.Spec{
		Objective:     slo.Objective(c.SLO.Objective),
		Pairs:         c.Pairs(),
		LatencyP99:    c.SLO.LatencyP99,
		LatencyWindow: c.SLO.LatencyWindow,
		MaxStaleness:  c.Prometheus.MaxStaleness,
		Metrics: health.Metrics{
			RequestMetric:  c.Metrics.Requests,
			ErrorMatcher:   c.Metrics.Errors,
			DurationMetric: c.Metrics.Duration,
			Selector:       c.Metrics.Selector,
		},
	}
}
