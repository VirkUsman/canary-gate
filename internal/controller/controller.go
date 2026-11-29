// Package controller drives one canary release: each tick it reads the
// cluster and Prometheus, asks the gate for a decision, and moves the
// Deployments and the state machine together.
package controller

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/VirkUsman/canary-gate/internal/gate"
	"github.com/VirkUsman/canary-gate/internal/health"
	"github.com/VirkUsman/canary-gate/internal/state"
)

// Actuator is what the controller needs from the cluster. *kube.Rollout
// implements it.
type Actuator interface {
	Init(ctx context.Context) error
	SetStep(ctx context.Context, percent int, state string) error
	Restore(ctx context.Context, state string) error
	Ready(ctx context.Context, percent int) error
}

// Evaluator judges the canary. *health.Evaluator implements it.
type Evaluator interface {
	Evaluate(ctx context.Context, at time.Time) health.Result
}

// Options tune the controller.
type Options struct {
	Steps       []int
	Interval    time.Duration
	StepTimeout time.Duration
	// MaxActuationFailures is how many consecutive failed cluster writes are
	// tolerated before the rollout is marked Failed.
	MaxActuationFailures int
	Policy               gate.Policy
}

// Controller owns one rollout. It is not safe for concurrent use.
type Controller struct {
	Act  Actuator
	Eval Evaluator
	Opts Options
	// Now defaults to time.Now; tests replace it.
	Now func() time.Time
	// Out receives one line per tick. Nil discards.
	Out io.Writer

	machine     *state.Machine
	gate        *gate.Gate
	step        int
	stepStart   time.Time
	actFailures int
}

// New builds a controller in Pending.
func New(act Actuator, ev Evaluator, o Options) *Controller {
	return &Controller{
		Act: act, Eval: ev, Opts: o, Now: time.Now,
		machine: state.New(), gate: gate.New(o.Policy),
	}
}

// Report is what one tick did.
type Report struct {
	State    state.State
	Percent  int
	Verdict  health.Verdict
	Decision gate.Decision
	Reasons  []string
}

func (r Report) String() string {
	return fmt.Sprintf("state=%s step=%d%% verdict=%s decision=%s (%s)%s",
		r.State, r.Percent, r.Verdict, r.Decision.Action, r.Decision.Reason, reasons(r.Reasons))
}

func reasons(rs []string) string {
	if len(rs) == 0 {
		return ""
	}
	return " | " + strings.Join(rs, "; ")
}

// State returns the current state.
func (c *Controller) State() state.State { return c.machine.State() }

// Percent returns the canary share of the current step.
func (c *Controller) Percent() int {
	if c.machine.State() == state.Pending || c.step >= len(c.Opts.Steps) {
		return 0
	}
	return c.Opts.Steps[c.step]
}

// History returns every state transition so far.
func (c *Controller) History() []state.Transition { return c.machine.History() }

// Run ticks until the rollout is terminal or ctx ends.
func (c *Controller) Run(ctx context.Context) error {
	t := time.NewTicker(c.Opts.Interval)
	defer t.Stop()
	for {
		rep, err := c.Tick(ctx)
		if err != nil {
			c.logf("error: %v", err)
		} else {
			c.logf("%s", rep)
		}
		if c.machine.State().Terminal() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (c *Controller) logf(format string, a ...any) {
	if c.Out != nil {
		fmt.Fprintf(c.Out, "%s "+format+"\n", append([]any{c.Now().UTC().Format(time.RFC3339)}, a...)...)
	}
}

// Tick runs one evaluation. A returned error means a cluster write failed
// and will be retried on the next tick, unless the failure budget ran out, in
// which case the state is Failed.
func (c *Controller) Tick(ctx context.Context) (Report, error) {
	if c.machine.State().Terminal() {
		return c.report(health.Unknown, gate.Decision{Action: gate.Hold, Reason: "rollout finished"}, nil), nil
	}
	if c.machine.State() == state.Pending {
		if err := c.begin(ctx); err != nil {
			return c.report(health.Unknown, gate.Decision{Action: gate.Hold, Reason: "start failed"}, nil), err
		}
	} else if err := c.reassert(ctx); err != nil {
		// Re-asserting the step repairs drift, and doubles as the retry for a
		// write that failed last tick.
		return c.report(health.Unknown, gate.Decision{Action: gate.Hold, Reason: "could not reassert step"}, nil), err
	}

	now := c.Now()
	var res health.Result
	if err := c.Act.Ready(ctx, c.Percent()); err != nil {
		res = health.Result{Verdict: health.Unknown, Reasons: []string{"unknown: readiness: " + err.Error()}}
	} else {
		res = c.Eval.Evaluate(ctx, now)
	}
	dec := c.gate.Observe(res.Verdict)
	if dec.Action != gate.Promote && now.Sub(c.stepStart) > c.Opts.StepTimeout {
		dec = gate.Decision{Action: gate.Rollback, Reason: fmt.Sprintf("step %d%% did not promote within %s", c.Percent(), c.Opts.StepTimeout)}
	}
	if err := c.apply(ctx, dec); err != nil {
		return c.report(res.Verdict, dec, res.Reasons), err
	}
	return c.report(res.Verdict, dec, res.Reasons), nil
}

func (c *Controller) report(v health.Verdict, d gate.Decision, rs []string) Report {
	return Report{State: c.machine.State(), Percent: c.Percent(), Verdict: v, Decision: d, Reasons: rs}
}

// begin initialises the Deployments and enters the first step.
func (c *Controller) begin(ctx context.Context) error {
	if len(c.Opts.Steps) == 0 {
		return c.fail(fmt.Errorf("no steps configured"))
	}
	if err := c.Act.Init(ctx); err != nil {
		return c.fail(err)
	}
	if err := c.actuate(ctx, func() error { return c.Act.SetStep(ctx, c.Opts.Steps[0], state.Progressing.String()) }); err != nil {
		return err
	}
	if err := c.machine.Apply(state.Start); err != nil {
		return err
	}
	c.stepStart = c.Now()
	c.gate.Reset()
	return nil
}

func (c *Controller) fail(cause error) error {
	if err := c.machine.Apply(state.Fail); err != nil {
		return err
	}
	return fmt.Errorf("rollout failed: %w", cause)
}

// reassert re-applies the current step. A success here does not clear the
// failure count: most of the time it writes nothing, so it proves nothing
// about whether the next promote or rollback write will land.
func (c *Controller) reassert(ctx context.Context) error {
	return c.count(func() error { return c.Act.SetStep(ctx, c.Percent(), c.machine.State().String()) })
}

// actuate runs a cluster write that moves the rollout and keeps the
// consecutive-failure count; a success clears it.
func (c *Controller) actuate(ctx context.Context, f func() error) error {
	err := c.count(f)
	if err == nil {
		c.actFailures = 0
	}
	return err
}

func (c *Controller) count(f func() error) error {
	err := f()
	if err == nil {
		return nil
	}
	c.actFailures++
	if c.actFailures >= c.Opts.MaxActuationFailures {
		if ferr := c.machine.Apply(state.Fail); ferr == nil {
			return fmt.Errorf("rollout failed after %d cluster errors: %w", c.actFailures, err)
		}
	}
	return err
}

// apply performs the cluster change first and the state change second, so a
// failed write leaves the state machine where the cluster still is.
func (c *Controller) apply(ctx context.Context, d gate.Decision) error {
	switch d.Action {
	case gate.Pause:
		return c.machine.Apply(state.Pause)
	case gate.Hold:
		return c.resume()
	case gate.Rollback:
		if err := c.actuate(ctx, func() error { return c.Act.Restore(ctx, state.RolledBack.String()) }); err != nil {
			return err
		}
		return c.machine.Apply(state.Rollback)
	case gate.Promote:
		if err := c.resume(); err != nil {
			return err
		}
		if c.step == len(c.Opts.Steps)-1 {
			if err := c.actuate(ctx, func() error { return c.Act.SetStep(ctx, 100, state.Promoted.String()) }); err != nil {
				return err
			}
			return c.machine.Apply(state.Complete)
		}
		next := c.Opts.Steps[c.step+1]
		if err := c.actuate(ctx, func() error { return c.Act.SetStep(ctx, next, state.Progressing.String()) }); err != nil {
			return err
		}
		if err := c.machine.Apply(state.Advance); err != nil {
			return err
		}
		c.step++
		c.stepStart = c.Now()
		c.gate.Reset()
		return nil
	}
	return fmt.Errorf("unknown action %v", d.Action)
}

// resume leaves Paused if we are in it.
func (c *Controller) resume() error {
	if c.machine.State() == state.Paused {
		return c.machine.Apply(state.Resume)
	}
	return nil
}
