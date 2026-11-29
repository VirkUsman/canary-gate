// Command canary-gate drives a canary release between two Deployments.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/VirkUsman/canary-gate/internal/config"
	"github.com/VirkUsman/canary-gate/internal/controller"
	"github.com/VirkUsman/canary-gate/internal/health"
	"github.com/VirkUsman/canary-gate/internal/kube"
	"github.com/VirkUsman/canary-gate/internal/prom"
	"github.com/VirkUsman/canary-gate/internal/state"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "canary-gate:", err)
		os.Exit(exitCode(err))
	}
}

// rolledBackError makes a rollback a non-zero exit, so a pipeline step fails.
type rolledBackError struct{ s state.State }

func (e rolledBackError) Error() string { return "rollout ended in state " + e.s.String() }

func exitCode(err error) int {
	if _, ok := err.(rolledBackError); ok {
		return 3
	}
	return 1
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("canary-gate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to the YAML config (required)")
	kubeconfig := fs.String("kubeconfig", "", "path to a kubeconfig; empty tries in-cluster, then ~/.kube/config")
	dryRun := fs.Bool("dry-run", false, "evaluate and print decisions without changing any Deployment")
	validate := fs.Bool("validate", false, "check the config, print the PromQL it will run, and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgPath == "" {
		fs.Usage()
		return fmt.Errorf("-config is required")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	spec := cfg.HealthSpec()
	if *validate {
		printQueries(stdout, cfg, spec)
		return nil
	}

	q, err := prom.NewClient(cfg.Prometheus.URL, cfg.Prometheus.Timeout)
	if err != nil {
		return err
	}
	cs, err := buildClient(*kubeconfig)
	if err != nil {
		return err
	}
	var act controller.Actuator = &kube.Rollout{Client: cs, Namespace: cfg.Namespace, Stable: cfg.Stable, Canary: cfg.Canary}
	if *dryRun {
		fmt.Fprintln(stdout, "dry-run: no Deployment will be changed")
		act = &controller.DryRun{Inner: act, Out: stdout}
	}
	c := controller.New(act, &health.Evaluator{Q: q, Spec: spec}, controller.Options{
		Steps:                cfg.Steps,
		Interval:             cfg.Interval,
		StepTimeout:          cfg.StepTimeout,
		MaxActuationFailures: cfg.MaxActuationFailure,
		Policy:               cfg.Policy(),
	})
	c.Out = stdout
	if err := c.Run(ctx); err != nil {
		return err
	}
	if s := c.State(); s != state.Promoted {
		return rolledBackError{s}
	}
	return nil
}

func printQueries(w io.Writer, cfg *config.Config, spec health.Spec) {
	fmt.Fprintf(w, "config ok: %s/%s -> %s, steps %v\n", cfg.Namespace, cfg.Stable, cfg.Canary, cfg.Steps)
	for _, p := range cfg.Pairs() {
		fmt.Fprintf(w, "pair %s/%s at %.1fx\n  %s\n  %s\n", p.Long, p.Short, p.Burn,
			spec.Metrics.ErrorRatio(p.Long), spec.Metrics.ErrorRatio(p.Short))
	}
	if spec.LatencyP99 > 0 {
		fmt.Fprintf(w, "p99 limit %s\n  %s\n", spec.LatencyP99, spec.Metrics.P99(spec.LatencyWindow))
	}
	fmt.Fprintf(w, "freshness (limit %s)\n  %s\n", spec.MaxStaleness, spec.Metrics.LastSeen())
}

// buildClient is a variable so the end-to-end test can swap in a fake.
var buildClient = clientset

func clientset(kubeconfig string) (kubernetes.Interface, error) {
	var rc *rest.Config
	var err error
	if kubeconfig == "" {
		if rc, err = rest.InClusterConfig(); err != nil {
			rules := clientcmd.NewDefaultClientConfigLoadingRules()
			rc, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
		}
	} else {
		rc, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	return kubernetes.NewForConfig(rc)
}
