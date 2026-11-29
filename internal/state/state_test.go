package state

import (
	"errors"
	"testing"
)

var allStates = []State{Pending, Progressing, Paused, Promoted, RolledBack, Failed}
var allEvents = []Event{Start, Advance, Complete, Pause, Resume, Rollback, Fail}

// legal lists every edge that must exist. Anything not listed must be refused.
var legal = map[State]map[Event]State{
	Pending:     {Start: Progressing, Fail: Failed},
	Progressing: {Advance: Progressing, Complete: Promoted, Pause: Paused, Rollback: RolledBack, Fail: Failed},
	Paused:      {Pause: Paused, Resume: Progressing, Rollback: RolledBack, Fail: Failed},
}

func TestEveryStateAndEvent(t *testing.T) {
	for _, from := range allStates {
		for _, ev := range allEvents {
			want, ok := legal[from][ev]
			got, err := Next(from, ev)
			t.Run(from.String()+"/"+ev.String(), func(t *testing.T) {
				if ok {
					if err != nil {
						t.Fatalf("expected legal, got %v", err)
					}
					if got != want {
						t.Fatalf("got %v want %v", got, want)
					}
					return
				}
				if !errors.Is(err, ErrIllegal) {
					t.Fatalf("expected ErrIllegal, got %v", err)
				}
				if got != from {
					t.Fatalf("illegal event moved state to %v", got)
				}
			})
		}
	}
}

func TestTerminalStatesAcceptNothing(t *testing.T) {
	for _, s := range []State{Promoted, RolledBack, Failed} {
		if !s.Terminal() {
			t.Fatalf("%v should be terminal", s)
		}
		for _, ev := range allEvents {
			if _, err := Next(s, ev); err == nil {
				t.Errorf("%v accepted %v", s, ev)
			}
		}
	}
	for _, s := range []State{Pending, Progressing, Paused} {
		if s.Terminal() {
			t.Fatalf("%v should not be terminal", s)
		}
	}
}

func TestPromotedOnlyFromProgressing(t *testing.T) {
	// A paused rollout must resume and re-verify before it can complete.
	if _, err := Next(Paused, Complete); err == nil {
		t.Fatal("Paused -> Promoted must not be possible in one move")
	}
	if _, err := Next(Pending, Complete); err == nil {
		t.Fatal("Pending -> Promoted must not be possible")
	}
}

func TestMachineHistoryAndRefusal(t *testing.T) {
	m := New()
	for _, ev := range []Event{Start, Advance, Pause, Resume, Complete} {
		if err := m.Apply(ev); err != nil {
			t.Fatalf("%v: %v", ev, err)
		}
	}
	if m.State() != Promoted {
		t.Fatalf("state %v", m.State())
	}
	if err := m.Apply(Rollback); !errors.Is(err, ErrIllegal) {
		t.Fatalf("rollback after promote: %v", err)
	}
	if m.State() != Promoted {
		t.Fatal("refused event changed state")
	}
	h := m.History()
	if len(h) != 5 || h[2].From != Progressing || h[2].To != Paused {
		t.Fatalf("history %+v", h)
	}
	h[0].To = Failed
	if m.History()[0].To != Progressing {
		t.Fatal("History must return a copy")
	}
}

func TestStringers(t *testing.T) {
	if Paused.String() != "Paused" || Rollback.String() != "Rollback" {
		t.Fatal("names")
	}
	if State(99).String() != "State(99)" || Event(-1).String() != "Event(-1)" {
		t.Fatal("out of range names")
	}
}
