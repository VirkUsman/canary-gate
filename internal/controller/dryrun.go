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
}

// Init reads the Deployments.
func (d DryRun) Init(ctx context.Context) error { return d.Inner.Init(ctx) }

// SetStep prints the change it would have made.
func (d DryRun) SetStep(_ context.Context, percent int, st string) error {
	fmt.Fprintf(d.Out, "dry-run: would set canary to %d%% (state %s)\n", percent, st)
	return nil
}

// Restore prints the rollback it would have made.
func (d DryRun) Restore(_ context.Context, st string) error {
	fmt.Fprintf(d.Out, "dry-run: would restore all replicas to stable and drain the canary (state %s)\n", st)
	return nil
}

// Ready checks only that the real stable fleet is fully ready.
func (d DryRun) Ready(ctx context.Context, _ int) error { return d.Inner.Ready(ctx, 0) }
