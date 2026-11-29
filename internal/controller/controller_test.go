package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/VirkUsman/canary-gate/internal/gate"
	"github.com/VirkUsman/canary-gate/internal/health"
	"github.com/VirkUsman/canary-gate/internal/kube"
	"github.com/VirkUsman/canary-gate/internal/prom"
	"github.com/VirkUsman/canary-gate/internal/slo"
	"github.com/VirkUsman/canary-gate/internal/state"
)

const total = 20

var t0 = time.Unix(1_700_000_000, 0)

func dep(name string, n int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop"},
		Spec:       appsv1.DeploymentSpec{Replicas: &n, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}},
	}
}

func readyPod(app string, i int) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", app, i), Namespace: "shop", Labels: map[string]string{"app": app}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

// cluster is a fake clientset with 20 stable replicas and a full set of
// ready pods on both sides, so readiness passes unless a test breaks it.
func cluster() (*kube.Rollout, *fake.Clientset) {
	objs := []runtime.Object{dep("stable", total), dep("canary", 0)}
	for i := 0; i < total; i++ {
		objs = append(objs, readyPod("stable", i), readyPod("canary", i))
	}
	cs := fake.NewClientset(objs...)
	return &kube.Rollout{Client: cs, Namespace: "shop", Stable: "stable", Canary: "canary"}, cs
}

type op struct {
	name string
	n    int32
}

func ops(cs *fake.Clientset) []op {
	var out []op
	for _, a := range cs.Actions() {
		if a.GetVerb() == "update" && a.GetResource().Resource == "deployments" {
			d := a.(k8stesting.UpdateAction).GetObject().(*appsv1.Deployment)
			out = append(out, op{d.Name, *d.Spec.Replicas})
		}
	}
	return out
}

func replicas(t *testing.T, cs *fake.Clientset, name string) int32 {
	t.Helper()
	d, err := cs.AppsV1().Deployments("shop").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return *d.Spec.Replicas
}

// scripted returns verdicts in order and repeats the last one.
type scripted struct {
	v []health.Verdict
	i int
}

func (s *scripted) Evaluate(context.Context, time.Time) health.Result {
	v := s.v[min(s.i, len(s.v)-1)]
	s.i++
	return health.Result{Verdict: v, Reasons: []string{"scripted " + v.String()}}
}

func many(v health.Verdict, n int) []health.Verdict {
	out := make([]health.Verdict, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func opts() Options {
	return Options{
		Steps:                []int{5, 25, 50, 100},
		Interval:             30 * time.Second,
		StepTimeout:          10 * time.Minute,
		MaxActuationFailures: 3,
		Policy:               gate.Policy{HealthyToPromote: 2, UnhealthyToRollback: 2},
	}
}

type harness struct {
	c   *Controller
	cs  *fake.Clientset
	clk time.Time
	out *strings.Builder
}

func newHarness(t *testing.T, ev Evaluator, o Options) *harness {
	t.Helper()
	r, cs := cluster()
	h := &harness{cs: cs, clk: t0, out: &strings.Builder{}}
	h.c = New(r, ev, o)
	h.c.Now = func() time.Time { return h.clk }
	h.c.Out = h.out
	return h
}

// tick runs one tick and moves the clock on by the interval.
func (h *harness) tick(t *testing.T) Report {
	t.Helper()
	rep, err := h.c.Tick(context.Background())
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	h.clk = h.clk.Add(30 * time.Second)
	return rep
}

func (h *harness) until(t *testing.T, max int, stop func() bool) {
	t.Helper()
	for i := 0; i < max && !stop(); i++ {
		h.tick(t)
	}
}

func TestHappyPathPromotesStepByStep(t *testing.T) {
	h := newHarness(t, &scripted{v: many(health.Healthy, 1)}, opts())
	h.until(t, 50, func() bool { return h.c.State().Terminal() })
	if h.c.State() != state.Promoted {
		t.Fatalf("state %v", h.c.State())
	}
	want := []op{
		{"canary", 1}, {"stable", 19}, // 5%
		{"canary", 5}, {"stable", 15}, // 25%
		{"canary", 10}, {"stable", 10}, // 50%
		{"canary", 20}, {"stable", 0}, // 100%
	}
	got := ops(h.cs)
	// The final Promoted write only changes the annotation, so it is one extra canary update.
	if len(got) != len(want)+1 || fmt.Sprint(got[:len(want)]) != fmt.Sprint(want) {
		t.Fatalf("updates\n got %v\nwant %v (+ annotation write)", got, want)
	}
	if replicas(t, h.cs, "canary") != total || replicas(t, h.cs, "stable") != 0 {
		t.Fatal("final replicas wrong")
	}
	d, _ := h.cs.AppsV1().Deployments("shop").Get(context.Background(), "canary", metav1.GetOptions{})
	if d.Annotations[kube.AnnotationState] != "Promoted" {
		t.Fatalf("annotations %v", d.Annotations)
	}
	// Two healthy evaluations per step, four steps.
	var advances int
	for _, tr := range h.c.History() {
		if tr.Event == state.Advance {
			advances++
		}
	}
	if advances != 3 {
		t.Fatalf("advances %d", advances)
	}
}

func TestRollbackRestoresStableReplicas(t *testing.T) {
	// Healthy for 2 evaluations at 5% and 25% each (4 ticks), then bad news at 50%.
	script := append(many(health.Healthy, 6), many(health.Unhealthy, 5)...)
	h := newHarness(t, &scripted{v: script}, opts())
	h.until(t, 50, func() bool { return h.c.State().Terminal() })
	if h.c.State() != state.RolledBack {
		t.Fatalf("state %v", h.c.State())
	}
	if replicas(t, h.cs, "stable") != total || replicas(t, h.cs, "canary") != 0 {
		t.Fatalf("stable=%d canary=%d", replicas(t, h.cs, "stable"), replicas(t, h.cs, "canary"))
	}
	got := ops(h.cs)
	tail := got[len(got)-2:]
	if fmt.Sprint(tail) != fmt.Sprint([]op{{"stable", 20}, {"canary", 0}}) {
		t.Fatalf("rollback writes %v, want stable restored before canary drained", tail)
	}
	d, _ := h.cs.AppsV1().Deployments("shop").Get(context.Background(), "canary", metav1.GetOptions{})
	if d.Annotations[kube.AnnotationState] != "RolledBack" {
		t.Fatalf("annotations %v", d.Annotations)
	}
}

func TestOneBadReadingDoesNotRollBack(t *testing.T) {
	script := []health.Verdict{health.Healthy, health.Unhealthy, health.Healthy, health.Healthy}
	h := newHarness(t, &scripted{v: script}, opts())
	for i := 0; i < 4; i++ {
		h.tick(t)
	}
	if h.c.State() == state.RolledBack || h.c.Percent() != 25 {
		t.Fatalf("state %v at %d%%", h.c.State(), h.c.Percent())
	}
}

func TestUnknownPausesAndRecovery(t *testing.T) {
	script := []health.Verdict{health.Healthy, health.Unknown, health.Unknown, health.Healthy, health.Healthy}
	h := newHarness(t, &scripted{v: script}, opts())
	var states []state.State
	for i := 0; i < 5; i++ {
		states = append(states, h.tick(t).State)
	}
	if states[1] != state.Paused || states[2] != state.Paused {
		t.Fatalf("states %v", states)
	}
	if h.c.State() != state.Progressing || h.c.Percent() != 25 {
		t.Fatalf("after recovery: %v at %d%%", h.c.State(), h.c.Percent())
	}
	var sawResume bool
	for _, tr := range h.c.History() {
		sawResume = sawResume || tr.Event == state.Resume
	}
	if !sawResume {
		t.Fatal("no Resume in history")
	}
}

func TestStepTimeoutRollsBack(t *testing.T) {
	o := opts()
	o.StepTimeout = 2 * time.Minute
	h := newHarness(t, &scripted{v: many(health.Unknown, 1)}, o)
	h.until(t, 40, func() bool { return h.c.State().Terminal() })
	if h.c.State() != state.RolledBack {
		t.Fatalf("state %v", h.c.State())
	}
	if replicas(t, h.cs, "stable") != total {
		t.Fatal("stable not restored")
	}
	if !strings.Contains(h.c.History()[len(h.c.History())-1].Event.String(), "Rollback") {
		t.Fatal("last event not Rollback")
	}
}

func TestNotReadyPodsPauseThenRollBack(t *testing.T) {
	o := opts()
	o.StepTimeout = 3 * time.Minute
	h := newHarness(t, &scripted{v: many(health.Healthy, 1)}, o)
	// Canary pods exist but none is Ready.
	for i := 0; i < total; i++ {
		p := readyPod("canary", i)
		p.Status.Conditions[0].Status = corev1.ConditionFalse
		if _, err := h.cs.CoreV1().Pods("shop").Update(context.Background(), p, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	rep := h.tick(t)
	if rep.State != state.Paused || !strings.Contains(strings.Join(rep.Reasons, " "), "readiness") {
		t.Fatalf("%v", rep)
	}
	h.until(t, 20, func() bool { return h.c.State().Terminal() })
	if h.c.State() != state.RolledBack {
		t.Fatalf("state %v", h.c.State())
	}
	for _, o := range ops(h.cs) {
		if o.name == "canary" && o.n > 1 {
			t.Fatalf("promoted past 5%% with unready pods: %v", ops(h.cs))
		}
	}
}

func TestActuationFailuresMarkFailed(t *testing.T) {
	h := newHarness(t, &scripted{v: many(health.Healthy, 1)}, opts())
	h.tick(t) // starts at 5%
	h.cs.PrependReactor("update", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})
	// Promote needs a write; each failing tick adds one failure.
	for i := 0; i < 8 && !h.c.State().Terminal(); i++ {
		_, _ = h.c.Tick(context.Background())
		h.clk = h.clk.Add(30 * time.Second)
	}
	if h.c.State() != state.Failed {
		t.Fatalf("state %v", h.c.State())
	}
}

func TestFailedStartOnMissingDeployment(t *testing.T) {
	cs := fake.NewClientset(dep("stable", 10))
	r := &kube.Rollout{Client: cs, Namespace: "shop", Stable: "stable", Canary: "canary"}
	c := New(r, &scripted{v: many(health.Healthy, 1)}, opts())
	if _, err := c.Tick(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if c.State() != state.Failed {
		t.Fatalf("state %v", c.State())
	}
	if len(ops(cs)) != 0 {
		t.Fatal("wrote to the cluster after a failed start")
	}
}

func TestRollbackRetriesUntilRestoreLands(t *testing.T) {
	h := newHarness(t, &scripted{v: many(health.Unhealthy, 1)}, opts())
	h.tick(t) // start, unhealthy 1
	fail := true
	h.cs.PrependReactor("update", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("conflict")
		}
		return false, nil, nil
	})
	_, err := h.c.Tick(context.Background()) // unhealthy 2: rollback decided, restore fails
	if err == nil || h.c.State() == state.RolledBack {
		t.Fatalf("state %v err %v: must not claim rollback before the restore landed", h.c.State(), err)
	}
	fail = false
	h.clk = h.clk.Add(30 * time.Second)
	h.tick(t)
	if h.c.State() != state.RolledBack || replicas(t, h.cs, "stable") != total {
		t.Fatalf("state %v stable %d", h.c.State(), replicas(t, h.cs, "stable"))
	}
}

func TestDriftIsRepaired(t *testing.T) {
	h := newHarness(t, &scripted{v: many(health.Healthy, 1)}, func() Options { o := opts(); o.Policy.HealthyToPromote = 5; return o }())
	h.tick(t)
	// Someone scales the canary by hand.
	d, _ := h.cs.AppsV1().Deployments("shop").Get(context.Background(), "canary", metav1.GetOptions{})
	n := int32(9)
	d.Spec.Replicas = &n
	_, _ = h.cs.AppsV1().Deployments("shop").Update(context.Background(), d, metav1.UpdateOptions{})
	h.tick(t)
	if replicas(t, h.cs, "canary") != 1 {
		t.Fatalf("canary %d, want 1", replicas(t, h.cs, "canary"))
	}
}

func TestTerminalStateDoesNothing(t *testing.T) {
	h := newHarness(t, &scripted{v: many(health.Healthy, 1)}, opts())
	h.until(t, 50, func() bool { return h.c.State().Terminal() })
	h.cs.ClearActions()
	for i := 0; i < 3; i++ {
		h.tick(t)
	}
	if len(h.cs.Actions()) != 0 {
		t.Fatalf("actions after Promoted: %v", h.cs.Actions())
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	r, cs := cluster()
	var out strings.Builder
	c := New(&DryRun{Inner: r, Out: &out}, &scripted{v: many(health.Healthy, 1)}, opts())
	clk := t0
	c.Now = func() time.Time { return clk }
	for i := 0; i < 50 && !c.State().Terminal(); i++ {
		if _, err := c.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		clk = clk.Add(30 * time.Second)
	}
	if c.State() != state.Promoted {
		t.Fatalf("state %v", c.State())
	}
	if len(ops(cs)) != 0 {
		t.Fatalf("dry run wrote %v", ops(cs))
	}
	for _, want := range []string{"set canary to 5%", "set canary to 25%", "set canary to 50%", "set canary to 100%"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Count(out.String(), "set canary to 5%") != 1 {
		t.Fatal("repeated lines were not collapsed")
	}
}

// With the real evaluator behind a mock Prometheus, drive faults through the
// whole stack and check the canary never moves past the first step.
func realEvaluator(q prom.Querier) *health.Evaluator {
	return &health.Evaluator{Q: q, Spec: health.Spec{
		Objective: 0.999, Pairs: slo.DefaultPairs(), LatencyP99: 500 * time.Millisecond,
		LatencyWindow: 5 * time.Minute, MaxStaleness: 2 * time.Minute,
		Metrics: health.Metrics{RequestMetric: "req", ErrorMatcher: `code=~"5.."`, DurationMetric: "dur", Selector: `d="c"`},
	}}
}

// goodData answers like a healthy canary: 0.01% errors, 120ms p99, scraped 5s ago.
func goodData(m *health.Metrics, ratio func(at time.Time) float64) func(string, time.Time) (prom.Sample, error) {
	return func(q string, at time.Time) (prom.Sample, error) {
		switch q {
		case m.LastSeen():
			return prom.Sample{Value: float64(at.Add(-5 * time.Second).Unix()), Timestamp: at}, nil
		case m.P99(5 * time.Minute):
			return prom.Sample{Value: 0.12, Timestamp: at}, nil
		}
		return prom.Sample{Value: ratio(at), Timestamp: at}, nil
	}
}

func TestFaultsNeverPromote(t *testing.T) {
	healthy := func(time.Time) float64 { return 0.0001 }
	cases := []struct {
		name string
		set  func(m *prom.Mock, base func(string, time.Time) (prom.Sample, error), met *health.Metrics)
	}{
		{"prometheus 500", func(m *prom.Mock, _ func(string, time.Time) (prom.Sample, error), _ *health.Metrics) {
			m.Default = func(string, time.Time) (prom.Sample, error) { return prom.Sample{}, &prom.HTTPError{Status: 500} }
		}},
		{"prometheus timeout", func(m *prom.Mock, _ func(string, time.Time) (prom.Sample, error), _ *health.Metrics) {
			m.Default = func(string, time.Time) (prom.Sample, error) { return prom.Sample{}, context.DeadlineExceeded }
		}},
		{"stale samples", func(m *prom.Mock, _ func(string, time.Time) (prom.Sample, error), _ *health.Metrics) {
			m.Default = func(q string, at time.Time) (prom.Sample, error) {
				return prom.Sample{Value: 0, Timestamp: at.Add(-time.Hour)}, nil
			}
		}},
		{"canary stopped being scraped", func(m *prom.Mock, base func(string, time.Time) (prom.Sample, error), met *health.Metrics) {
			m.Default = func(q string, at time.Time) (prom.Sample, error) {
				if q == met.LastSeen() {
					return prom.Sample{Value: float64(at.Add(-time.Hour).Unix()), Timestamp: at}, nil
				}
				return base(q, at)
			}
		}},
		{"NaN everywhere", func(m *prom.Mock, _ func(string, time.Time) (prom.Sample, error), _ *health.Metrics) {
			m.Default = func(q string, at time.Time) (prom.Sample, error) {
				return prom.Sample{Value: math.NaN(), Timestamp: at}, nil
			}
		}},
		{"empty vectors", func(m *prom.Mock, _ func(string, time.Time) (prom.Sample, error), _ *health.Metrics) {
			m.Default = func(string, time.Time) (prom.Sample, error) { return prom.Sample{}, prom.ErrNoData }
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := prom.NewMock()
			ev := realEvaluator(m)
			c.set(m, goodData(&ev.Spec.Metrics, healthy), &ev.Spec.Metrics)
			o := opts()
			o.StepTimeout = time.Hour
			h := newHarness(t, ev, o)
			for i := 0; i < 20; i++ {
				rep := h.tick(t)
				if rep.State != state.Paused || rep.Percent != 5 {
					t.Fatalf("tick %d: %v", i, rep)
				}
			}
			for _, w := range ops(h.cs) {
				// Only the annotation may change after the first step; replicas may not.
				if (w.name == "canary" && w.n != 1) || (w.name == "stable" && w.n != 19) {
					t.Fatalf("replicas moved past the first step: %v", ops(h.cs))
				}
			}
		})
	}
}

func TestFlappingErrorRateNeverPromotes(t *testing.T) {
	m := prom.NewMock()
	ev := realEvaluator(m)
	// Every other 30s tick the 1h and 5m windows both read 3% errors (30x burn).
	bad := func(at time.Time) float64 {
		if (at.Unix()-t0.Unix())/30%2 == 1 {
			return 0.03
		}
		return 0.0001
	}
	m.Default = goodData(&ev.Spec.Metrics, bad)
	o := opts()
	o.Policy = gate.Policy{HealthyToPromote: 3, UnhealthyToRollback: 2}
	o.StepTimeout = 10 * time.Minute
	h := newHarness(t, ev, o)
	var maxPct int
	h.until(t, 100, func() bool {
		maxPct = max(maxPct, h.c.Percent())
		return h.c.State().Terminal()
	})
	if maxPct != 5 {
		t.Fatalf("a flapping canary reached %d%%", maxPct)
	}
	if h.c.State() != state.RolledBack {
		t.Fatalf("state %v: should have timed out and rolled back", h.c.State())
	}
	if replicas(t, h.cs, "stable") != total {
		t.Fatal("stable not restored")
	}
}

func TestRealEvaluatorBreachRollsBack(t *testing.T) {
	m := prom.NewMock()
	ev := realEvaluator(m)
	m.Default = goodData(&ev.Spec.Metrics, func(time.Time) float64 { return 0.05 })
	h := newHarness(t, ev, opts())
	h.until(t, 10, func() bool { return h.c.State().Terminal() })
	if h.c.State() != state.RolledBack || replicas(t, h.cs, "canary") != 0 {
		t.Fatalf("state %v canary %d", h.c.State(), replicas(t, h.cs, "canary"))
	}
}

func TestRunStopsOnTerminal(t *testing.T) {
	r, _ := cluster()
	o := opts()
	o.Interval = time.Millisecond
	o.Policy = gate.Policy{HealthyToPromote: 1, UnhealthyToRollback: 1}
	var out strings.Builder
	c := New(r, &scripted{v: many(health.Healthy, 1)}, o)
	c.Out = &out
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if c.State() != state.Promoted || !strings.Contains(out.String(), "state=Promoted") {
		t.Fatalf("state %v\n%s", c.State(), out.String())
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	r, _ := cluster()
	o := opts()
	o.Interval = time.Millisecond
	c := New(r, &scripted{v: many(health.Unknown, 1)}, o)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := c.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}
