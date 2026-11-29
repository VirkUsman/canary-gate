package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/VirkUsman/canary-gate/internal/state"
)

func TestValidatePrintsTheQueries(t *testing.T) {
	var out strings.Builder
	err := run(context.Background(), []string{"-config", "../../examples/config.yaml", "-validate"}, &out, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"config ok: shop/checkout-stable -> checkout-canary",
		"pair 1h0m0s/5m0s at 14.4x",
		`sum(rate(http_requests_total{deployment="checkout-canary",code=~"5.."}[3600s]))`,
		"histogram_quantile(0.99",
		"max(timestamp(http_requests_total",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestBadInvocations(t *testing.T) {
	cases := [][]string{
		{},
		{"-nope"},
		{"-config", "/does/not/exist.yaml"},
		{"-config", "../../examples/config.yaml", "-kubeconfig", "/does/not/exist"},
	}
	for _, args := range cases {
		if err := run(context.Background(), args, io.Discard, io.Discard); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

func TestExitCodes(t *testing.T) {
	if exitCode(rolledBackError{state.RolledBack}) != 3 || exitCode(io.EOF) != 1 {
		t.Fatal("exit codes")
	}
}

// End to end: real HTTP Prometheus client against an httptest server, fake
// clientset, dry-run on. The cluster must not change and the run must finish.
func TestDryRunEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		v := "0.0001"
		switch q := r.URL.Query().Get("query"); {
		case strings.HasPrefix(q, "max(timestamp("):
			v = strconv.FormatInt(now.Add(-2*time.Second).Unix(), 10)
		case strings.HasPrefix(q, "histogram_quantile"):
			v = "0.1"
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[%d,"%s"]}]}}`, now.Unix(), v)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "c.yaml")
	cfg := fmt.Sprintf(`
stable: stable
canary: canary
namespace: shop
steps: [50, 100]
interval: 5ms
healthyEvaluations: 1
rollbackAfter: 1
stepTimeout: 1m
prometheus: {url: %q}
slo: {objective: 0.999, latencyP99: 500ms}
metrics: {selector: 'd="c"'}
`, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	objs := []runtime.Object{deploy("stable", 4), deploy("canary", 0)}
	for i := 0; i < 4; i++ {
		objs = append(objs, readyPod("stable", i))
	}
	cs := fake.NewClientset(objs...)
	old := buildClient
	buildClient = func(string) (kubernetes.Interface, error) { return cs, nil }
	defer func() { buildClient = old }()

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := run(ctx, []string{"-config", cfgPath, "-dry-run"}, &out, io.Discard); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, want := range []string{"dry-run: would set canary to 50%", "dry-run: would set canary to 100%", "state=Promoted"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	for _, a := range cs.Actions() {
		if a.GetVerb() == "update" || a.GetVerb() == "patch" {
			t.Fatalf("dry-run issued %s", a.GetVerb())
		}
	}
}

func deploy(name string, n int32) *appsv1.Deployment {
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
