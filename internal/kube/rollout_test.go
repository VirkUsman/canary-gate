package kube

import (
	"context"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func deployment(name string, replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
		},
	}
}

func pod(deploy string, i int, ready bool) *corev1.Pod {
	st := corev1.ConditionFalse
	if ready {
		st = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", deploy, i), Namespace: "shop", Labels: map[string]string{"app": deploy}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: st}},
		},
	}
}

func newRollout(stable int32) (*Rollout, *fake.Clientset) {
	cs := fake.NewClientset(deployment("stable", stable), deployment("canary", 0))
	return &Rollout{Client: cs, Namespace: "shop", Stable: "stable", Canary: "canary"}, cs
}

type scaleOp struct {
	name     string
	replicas int32
}

func updates(cs *fake.Clientset) []scaleOp {
	var out []scaleOp
	for _, a := range cs.Actions() {
		if a.GetVerb() == "update" && a.GetResource().Resource == "deployments" {
			d := a.(k8stesting.UpdateAction).GetObject().(*appsv1.Deployment)
			out = append(out, scaleOp{d.Name, *d.Spec.Replicas})
		}
	}
	return out
}

func current(t *testing.T, cs *fake.Clientset, name string) *appsv1.Deployment {
	t.Helper()
	d, err := cs.AppsV1().Deployments("shop").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestSplit(t *testing.T) {
	cases := []struct {
		total          int32
		pct            int
		stable, canary int32
	}{
		{20, 5, 19, 1},
		{20, 25, 15, 5},
		{20, 50, 10, 10},
		{20, 100, 0, 20},
		{10, 5, 9, 1}, // 0.5 rounds up
		{3, 5, 2, 1},
		{3, 50, 1, 2},
		{3, 99, 1, 2}, // never all of it before 100
		{2, 50, 1, 1},
		{100, 7, 93, 7},
		{10, 0, 10, 0}, // percent 0 means everything on stable
	}
	for _, c := range cases {
		s, k := Split(c.total, c.pct)
		if s != c.stable || k != c.canary || s+k != c.total {
			t.Errorf("Split(%d,%d) = %d,%d want %d,%d", c.total, c.pct, s, k, c.stable, c.canary)
		}
	}
}

func TestInit(t *testing.T) {
	r, _ := newRollout(10)
	if err := r.Init(context.Background()); err != nil || r.Total() != 10 {
		t.Fatalf("%v total %d", err, r.Total())
	}
	// Refusals.
	r, _ = newRollout(1)
	if err := r.Init(context.Background()); err == nil || !strings.Contains(err.Error(), "at least 2") {
		t.Fatalf("one replica: %v", err)
	}
	r = &Rollout{Client: fake.NewClientset(deployment("stable", 4), deployment("canary", 2)), Namespace: "shop", Stable: "stable", Canary: "canary"}
	if err := r.Init(context.Background()); err == nil || !strings.Contains(err.Error(), "expected 0") {
		t.Fatalf("busy canary: %v", err)
	}
	r = &Rollout{Client: fake.NewClientset(deployment("stable", 4)), Namespace: "shop", Stable: "stable", Canary: "canary"}
	if err := r.Init(context.Background()); err == nil {
		t.Fatal("missing canary accepted")
	}
}

func TestStepsScaleInSafeOrder(t *testing.T) {
	r, cs := newRollout(20)
	ctx := context.Background()
	if err := r.Init(ctx); err != nil {
		t.Fatal(err)
	}
	// 5%: canary grows, so canary is updated before stable.
	if err := r.SetStep(ctx, 5, "Progressing"); err != nil {
		t.Fatal(err)
	}
	want := []scaleOp{{"canary", 1}, {"stable", 19}}
	if got := updates(cs); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if a := current(t, cs, "canary").Annotations; a[AnnotationState] != "Progressing" || a[AnnotationStep] != "5" {
		t.Fatalf("annotations %v", a)
	}
	// Idempotent: the same step again issues no update.
	cs.ClearActions()
	if err := r.SetStep(ctx, 5, "Progressing"); err != nil {
		t.Fatal(err)
	}
	if got := updates(cs); len(got) != 0 {
		t.Fatalf("repeat step issued %v", got)
	}
	// 25% then 100%.
	cs.ClearActions()
	_ = r.SetStep(ctx, 25, "Progressing")
	_ = r.SetStep(ctx, 100, "Progressing")
	want = []scaleOp{{"canary", 5}, {"stable", 15}, {"canary", 20}, {"stable", 0}}
	if got := updates(cs); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestRestoreScalesStableFirst(t *testing.T) {
	r, cs := newRollout(20)
	ctx := context.Background()
	_ = r.Init(ctx)
	_ = r.SetStep(ctx, 50, "Progressing")
	cs.ClearActions()
	if err := r.Restore(ctx, "RolledBack"); err != nil {
		t.Fatal(err)
	}
	want := []scaleOp{{"stable", 20}, {"canary", 0}}
	if got := updates(cs); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if a := current(t, cs, "canary").Annotations; a[AnnotationState] != "RolledBack" {
		t.Fatalf("annotations %v", a)
	}
}

func TestUpdateFailureIsReported(t *testing.T) {
	r, cs := newRollout(10)
	_ = r.Init(context.Background())
	cs.PrependReactor("update", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("etcd unavailable")
	})
	err := r.SetStep(context.Background(), 5, "Progressing")
	if err == nil || !strings.Contains(err.Error(), "etcd unavailable") {
		t.Fatalf("%v", err)
	}
}

func TestSetStepBeforeInit(t *testing.T) {
	r, _ := newRollout(10)
	if err := r.SetStep(context.Background(), 5, "x"); err == nil {
		t.Fatal("want error")
	}
}

func TestReady(t *testing.T) {
	r, cs := newRollout(10)
	ctx := context.Background()
	_ = r.Init(ctx)
	add := func(p *corev1.Pod) {
		if _, err := cs.CoreV1().Pods("shop").Create(ctx, p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// 25% of 10 = canary 3, stable 7.
	for i := 0; i < 7; i++ {
		add(pod("stable", i, true))
	}
	add(pod("canary", 0, true))
	add(pod("canary", 1, true))
	add(pod("canary", 2, false))
	err := r.Ready(ctx, 25)
	if err == nil || !strings.Contains(err.Error(), "canary has 2 of 3") {
		t.Fatalf("got %v", err)
	}
	// Terminating and not-running pods are not ready.
	p := pod("canary", 2, true)
	if _, err := cs.CoreV1().Pods("shop").Update(ctx, p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Ready(ctx, 25); err != nil {
		t.Fatalf("all ready: %v", err)
	}
	now := metav1.Now()
	p.DeletionTimestamp = &now
	_, _ = cs.CoreV1().Pods("shop").Update(ctx, p, metav1.UpdateOptions{})
	if err := r.Ready(ctx, 25); err == nil {
		t.Fatal("terminating pod counted as ready")
	}
	// Stable short.
	p.DeletionTimestamp = nil
	_, _ = cs.CoreV1().Pods("shop").Update(ctx, p, metav1.UpdateOptions{})
	_ = cs.CoreV1().Pods("shop").Delete(ctx, "stable-0", metav1.DeleteOptions{})
	if err := r.Ready(ctx, 25); err == nil || !strings.Contains(err.Error(), "stable has 6 of 7") {
		t.Fatalf("got %v", err)
	}
}
