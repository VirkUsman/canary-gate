package config

import (
	"strings"
	"testing"
	"time"
)

const minimal = `
stable: a
canary: b
prometheus: {url: "http://prom:9090"}
slo: {objective: 0.999}
`

func TestExampleFileLoads(t *testing.T) {
	c, err := Load("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Namespace != "shop" || len(c.Steps) != 4 || c.SLO.Windows[0].Burn != 14.4 || c.SLO.LatencyP99 != 500*time.Millisecond {
		t.Fatalf("%+v", c)
	}
	if got := c.HealthSpec().Metrics.Selector; got != `deployment="checkout-canary"` {
		t.Fatalf("selector %q", got)
	}
}

func TestDefaults(t *testing.T) {
	c, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.Namespace != "default" || c.Interval != 30*time.Second || c.HealthyEvaluations != 3 || c.RollbackAfter != 2 {
		t.Fatalf("%+v", c)
	}
	if len(c.Pairs()) != 2 || c.Pairs()[0].Burn != 14.4 || c.Pairs()[1].Long != 6*time.Hour {
		t.Fatalf("pairs %+v", c.Pairs())
	}
	if c.Steps[len(c.Steps)-1] != 100 {
		t.Fatal(c.Steps)
	}
}

func TestRejects(t *testing.T) {
	cases := []struct{ name, yaml, want string }{
		{"typo key", minimal + "intervall: 5s\n", "intervall"},
		{"same deployment", strings.Replace(minimal, "canary: b", "canary: a", 1), "different"},
		{"no canary", "stable: a\nprometheus: {url: http://p}\nslo: {objective: 0.99}\n", "required"},
		{"steps not increasing", minimal + "steps: [25, 5, 100]\n", "increasing"},
		{"steps do not end at 100", minimal + "steps: [10, 50]\n", "100"},
		{"step over 100", minimal + "steps: [10, 150]\n", "increasing"},
		{"objective 1", strings.Replace(minimal, "0.999", "1", 1), "objective"},
		{"objective missing", strings.Replace(minimal, "slo: {objective: 0.999}", "", 1), "objective"},
		{"no prometheus", "stable: a\ncanary: b\nslo: {objective: 0.99}\n", "prometheus.url"},
		{"timeout shorter than evidence", minimal + "interval: 1m\nhealthyEvaluations: 5\nstepTimeout: 2m\n", "no step could ever promote"},
		{"bad window", minimal + "slo2: 1\n", "slo2"},
		{"short >= long", strings.Replace(minimal, "slo: {objective: 0.999}", "slo: {objective: 0.999, windows: [{long: 5m, short: 1h, burn: 6}]}", 1), "shorter"},
		{"not yaml", "::: [", "parse config"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.yaml))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want mention of %q", err, c.want)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load("/nonexistent/x.yaml"); err == nil {
		t.Fatal("want error")
	}
}
