// Package kube changes replica counts on the stable and canary Deployments
// and reads pod readiness. It takes a kubernetes.Interface so the tests can
// pass the client-go fake clientset.
package kube

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Annotation keys written on the canary Deployment so `kubectl describe`
// shows where the rollout is.
const (
	AnnotationState = "canary-gate/state"
	AnnotationStep  = "canary-gate/step-percent"
)

// Rollout owns the two Deployments of one release.
type Rollout struct {
	Client    kubernetes.Interface
	Namespace string
	Stable    string
	Canary    string

	// total is the stable replica count when the rollout began. Every step
	// splits this fixed total, and rollback restores it.
	total int32
}

// Total is the fleet size the steps divide up. Zero before Init.
func (r *Rollout) Total() int32 { return r.total }

// Split divides total replicas between stable and canary for a step. The
// canary gets the rounded-up share but never all of it before step 100, so
// there is always a stable replica to fall back on.
func Split(total int32, percent int) (stable, canary int32) {
	if percent <= 0 {
		return total, 0
	}
	if percent >= 100 {
		return 0, total
	}
	canary = int32((int64(total)*int64(percent) + 99) / 100)
	if canary < 1 {
		canary = 1
	}
	if canary > total-1 {
		canary = total - 1
	}
	return total - canary, canary
}

// Init records the fleet size and checks both Deployments exist. The canary
// must start at zero replicas, otherwise some other process is already using it.
func (r *Rollout) Init(ctx context.Context) error {
	st, err := r.get(ctx, r.Stable)
	if err != nil {
		return err
	}
	ca, err := r.get(ctx, r.Canary)
	if err != nil {
		return err
	}
	if replicas(st) < 2 {
		return fmt.Errorf("stable deployment %s has %d replicas, a canary split needs at least 2", r.Stable, replicas(st))
	}
	if replicas(ca) != 0 {
		return fmt.Errorf("canary deployment %s already has %d replicas, expected 0", r.Canary, replicas(ca))
	}
	r.total = replicas(st)
	return nil
}

// SetStep moves the Deployments to the split for percent. State is the label
// written to the canary's annotation. Whichever side grows is scaled first so
// serving capacity never dips below the total during a step.
func (r *Rollout) SetStep(ctx context.Context, percent int, state string) error {
	stable, canary := Split(r.total, percent)
	return r.apply(ctx, stable, canary, percent, state)
}

// Restore puts every replica back on the stable Deployment and drains the
// canary. The stable side is scaled up first.
func (r *Rollout) Restore(ctx context.Context, state string) error {
	return r.apply(ctx, r.total, 0, 0, state)
}

func (r *Rollout) apply(ctx context.Context, stable, canary int32, percent int, state string) error {
	if r.total == 0 {
		return fmt.Errorf("rollout not initialised")
	}
	cur, err := r.get(ctx, r.Canary)
	if err != nil {
		return err
	}
	ann := map[string]string{AnnotationState: state, AnnotationStep: fmt.Sprint(percent)}
	if canary >= replicas(cur) {
		// The canary grows or stays: canary first, then stable.
		if err := r.scale(ctx, r.Canary, canary, ann); err != nil {
			return err
		}
		return r.scale(ctx, r.Stable, stable, nil)
	}
	if err := r.scale(ctx, r.Stable, stable, nil); err != nil {
		return err
	}
	return r.scale(ctx, r.Canary, canary, ann)
}

func (r *Rollout) get(ctx context.Context, name string) (*appsv1.Deployment, error) {
	d, err := r.Client.AppsV1().Deployments(r.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get deployment %s/%s: %w", r.Namespace, name, err)
	}
	return d, nil
}

func replicas(d *appsv1.Deployment) int32 {
	if d.Spec.Replicas == nil {
		return 1
	}
	return *d.Spec.Replicas
}

// scale updates a Deployment only when something would change.
func (r *Rollout) scale(ctx context.Context, name string, n int32, ann map[string]string) error {
	d, err := r.get(ctx, name)
	if err != nil {
		return err
	}
	changed := replicas(d) != n
	for k, v := range ann {
		if d.Annotations[k] != v {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	d = d.DeepCopy()
	d.Spec.Replicas = &n
	if len(ann) > 0 && d.Annotations == nil {
		d.Annotations = map[string]string{}
	}
	for k, v := range ann {
		d.Annotations[k] = v
	}
	if _, err := r.Client.AppsV1().Deployments(r.Namespace).Update(ctx, d, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update deployment %s/%s to %d replicas: %w", r.Namespace, name, n, err)
	}
	return nil
}

// Ready checks that the pods wanted at this step are Ready on both sides.
// The error says which side is short.
func (r *Rollout) Ready(ctx context.Context, percent int) error {
	stable, canary := Split(r.total, percent)
	if err := r.ready(ctx, r.Canary, canary); err != nil {
		return err
	}
	return r.ready(ctx, r.Stable, stable)
}

func (r *Rollout) ready(ctx context.Context, name string, want int32) error {
	if want == 0 {
		return nil
	}
	d, err := r.get(ctx, name)
	if err != nil {
		return err
	}
	if d.Spec.Selector == nil {
		return fmt.Errorf("deployment %s has no selector", name)
	}
	sel := metav1.FormatLabelSelector(d.Spec.Selector)
	pods, err := r.Client.CoreV1().Pods(r.Namespace).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return fmt.Errorf("list pods for %s: %w", name, err)
	}
	var ok int32
	for i := range pods.Items {
		if podReady(&pods.Items[i]) {
			ok++
		}
	}
	if ok < want {
		return fmt.Errorf("%s has %d of %d pods ready", name, ok, want)
	}
	return nil
}

func podReady(p *corev1.Pod) bool {
	if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
