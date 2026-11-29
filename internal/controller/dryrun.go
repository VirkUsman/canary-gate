package controller

import (
	"context"
	"fmt"
	"io"
)

// DryRun wraps an Actuator so that reads still hit the cluster and writes are
// printed instead of sent. The state machine still advances as if the writes
// had landed, which means readiness is only checked against the stable fleet
// (step 0): the cluster never scales, so pretending it did would pause every run.
type DryRun struct {
	Inner Actuator
	Out   io.Writer

	last string
}

// Init reads the Deployments.
func (d *DryRun) Init(ctx context.Context) error { return d.Inner.Init(ctx) }

// SetStep prints the change it would have made.
func (d *DryRun) SetStep(_ context.Context, percent int, st string) error {
	d.say(fmt.Sprintf("dry-run: would set canary to %d%% (state %s)", percent, st))
	return nil
}

// Restore prints the rollback it would have made.
func (d *DryRun) Restore(_ context.Context, st string) error {
	d.say(fmt.Sprintf("dry-run: would restore all replicas to stable and drain the canary (state %s)", st))
	return nil
}

// Ready checks only that the real stable fleet is fully ready.
func (d *DryRun) Ready(ctx context.Context, _ int) error { return d.Inner.Ready(ctx, 0) }

// say prints a line unless it repeats the previous one: the controller
// reasserts the current step on every tick and that should not scroll.
func (d *DryRun) say(line string) {
	if line == d.last {
		return
	}
	d.last = line
	fmt.Fprintln(d.Out, line)
}
