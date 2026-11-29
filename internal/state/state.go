// Package state holds the canary state machine. It knows nothing about
// Kubernetes or Prometheus: it only says which moves are legal.
package state

import (
	"errors"
	"fmt"
)

// State is where a rollout currently is.
type State int

const (
	Pending State = iota
	Progressing
	Paused
	Promoted
	RolledBack
	Failed
)

var stateNames = [...]string{"Pending", "Progressing", "Paused", "Promoted", "RolledBack", "Failed"}

func (s State) String() string {
	if s < 0 || int(s) >= len(stateNames) {
		return fmt.Sprintf("State(%d)", int(s))
	}
	return stateNames[s]
}

// Terminal reports whether no further event can change the state.
func (s State) Terminal() bool {
	return s == Promoted || s == RolledBack || s == Failed
}

// Event is something that happened to the rollout.
type Event int

const (
	// Start begins the first step.
	Start Event = iota
	// Advance moves from one step to the next while staying in Progressing.
	Advance
	// Complete marks the final step as verified.
	Complete
	// Pause holds the rollout because the evidence is missing or unsafe to trust.
	Pause
	// Resume leaves Paused once evidence is back.
	Resume
	// Rollback abandons the canary.
	Rollback
	// Fail records an unrecoverable error.
	Fail
)

var eventNames = [...]string{"Start", "Advance", "Complete", "Pause", "Resume", "Rollback", "Fail"}

func (e Event) String() string {
	if e < 0 || int(e) >= len(eventNames) {
		return fmt.Sprintf("Event(%d)", int(e))
	}
	return eventNames[e]
}

// ErrIllegal is wrapped by every rejected transition.
var ErrIllegal = errors.New("illegal transition")

var table = map[State]map[Event]State{
	Pending: {
		Start: Progressing,
		Fail:  Failed,
	},
	Progressing: {
		Advance:  Progressing,
		Complete: Promoted,
		Pause:    Paused,
		Rollback: RolledBack,
		Fail:     Failed,
	},
	Paused: {
		Pause:    Paused,
		Resume:   Progressing,
		Rollback: RolledBack,
		Fail:     Failed,
	},
}

// Next returns the state reached by applying ev to s, or an error wrapping
// ErrIllegal when the table has no such edge.
func Next(s State, ev Event) (State, error) {
	if to, ok := table[s][ev]; ok {
		return to, nil
	}
	return s, fmt.Errorf("%w: %v in state %v", ErrIllegal, ev, s)
}

// Machine is a State with a history, so a run can be explained afterwards.
type Machine struct {
	cur     State
	history []Transition
}

// Transition is one recorded move.
type Transition struct {
	From, To State
	Event    Event
}

// New returns a machine in Pending.
func New() *Machine { return &Machine{cur: Pending} }

// State returns the current state.
func (m *Machine) State() State { return m.cur }

// Apply moves the machine. On an illegal event the state is unchanged.
func (m *Machine) Apply(ev Event) error {
	to, err := Next(m.cur, ev)
	if err != nil {
		return err
	}
	m.history = append(m.history, Transition{From: m.cur, To: to, Event: ev})
	m.cur = to
	return nil
}

// History returns a copy of the transitions applied so far.
func (m *Machine) History() []Transition {
	return append([]Transition(nil), m.history...)
}
