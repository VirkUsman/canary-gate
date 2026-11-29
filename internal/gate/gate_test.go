package gate

import (
	"testing"

	"github.com/VirkUsman/canary-gate/internal/health"
)

const (
	H = health.Healthy
	U = health.Unhealthy
	K = health.Unknown
)

func TestSequences(t *testing.T) {
	p := Policy{HealthyToPromote: 3, UnhealthyToRollback: 2}
	cases := []struct {
		name string
		in   []health.Verdict
		want []Action
	}{
		{"steady healthy promotes on the third", []health.Verdict{H, H, H}, []Action{Hold, Hold, Promote}},
		{"flapping never promotes", []health.Verdict{H, H, K, H, H, K, H, H}, []Action{Hold, Hold, Pause, Hold, Hold, Pause, Hold, Hold}},
		{"an unhealthy blip resets the streak", []health.Verdict{H, H, U, H, H, H}, []Action{Hold, Hold, Hold, Hold, Hold, Promote}},
		{"alternating healthy and unhealthy holds forever", []health.Verdict{H, U, H, U, H, U}, []Action{Hold, Hold, Hold, Hold, Hold, Hold}},
		{"two unhealthy in a row rolls back", []health.Verdict{H, U, U}, []Action{Hold, Hold, Rollback}},
		{"unknown between unhealthy keeps the count", []health.Verdict{U, K, U}, []Action{Hold, Pause, Rollback}},
		{"unknown alone only pauses", []health.Verdict{K, K, K}, []Action{Pause, Pause, Pause}},
		{"recovers from a pause", []health.Verdict{K, H, H, H}, []Action{Pause, Hold, Hold, Promote}},
		{"streak restarts after a promote", []health.Verdict{H, H, H, H, H, H}, []Action{Hold, Hold, Promote, Hold, Hold, Promote}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := New(p)
			for i, v := range c.in {
				if got := g.Observe(v); got.Action != c.want[i] {
					t.Fatalf("step %d (%v): got %v (%s) want %v", i, v, got.Action, got.Reason, c.want[i])
				}
			}
		})
	}
}

func TestResetClearsStreaks(t *testing.T) {
	g := New(Policy{HealthyToPromote: 2, UnhealthyToRollback: 2})
	g.Observe(H)
	g.Observe(U)
	g.Reset()
	if h, u := g.Streaks(); h != 0 || u != 0 {
		t.Fatalf("%d %d", h, u)
	}
	// After a reset a single unhealthy reading must not roll back.
	if d := g.Observe(U); d.Action != Hold {
		t.Fatalf("%v", d)
	}
}

func TestPolicyValidate(t *testing.T) {
	if (Policy{1, 1}).Validate() != nil {
		t.Fatal("1,1 is valid")
	}
	for _, p := range []Policy{{0, 1}, {1, 0}, {-1, 2}} {
		if p.Validate() == nil {
			t.Errorf("%+v accepted", p)
		}
	}
}

func TestActionStrings(t *testing.T) {
	if Rollback.String() != "rollback" || Hold.String() != "hold" {
		t.Fatal("names")
	}
}
