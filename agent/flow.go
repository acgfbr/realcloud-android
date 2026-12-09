package main

import (
	"context"
	"errors"
	"fmt"
)

// Flow automations (the app's canvas editor: nodes connected by arrows). The platform validates the
// drawing and sends a program: each step has an id and says where it goes next (next); the control
// steps choose the path:
//
//	if_element   sel, ms        → yes (the element appeared within ms) or no
//	wait_element sel, ms, fail  → next; without the element within ms, stops with an error (or continues, fail "continue")
//	loop         times          → body until it has repeated times times; then next (resets the count)
//	end                         → ends
//
// Without next the program ends. A list with no id or next (automations recorded earlier) stays linear:
// one step after the other. The agent runs it as a state machine, with at most flowMaxExec steps
// executed per run (a wrong loop does not tie up the phone), and each step follows the usual rules
// (allowed apps, permitted keys, session open, stop).

const (
	flowMaxExec  = 2000 // steps executed in one run, counting repetitions
	flowMaxTimes = 100  // repetitions of a loop
)

// isFlow: the program uses paths (next/yes/no/body) or control steps.
func isFlow(steps []AutoStep) bool {
	for _, s := range steps {
		if s.Next != "" || s.Yes != "" || s.No != "" || s.Body != "" {
			return true
		}
		switch s.T {
		case "if_element", "wait_element", "loop", "end":
			return true
		}
	}
	return false
}

// flowIndex validates the program and returns id → position. Linear: no id needed.
func flowIndex(steps []AutoStep) (map[string]int, error) {
	idx := map[string]int{}
	if !isFlow(steps) {
		return idx, nil
	}
	for i, s := range steps {
		if s.ID == "" {
			return nil, fmt.Errorf("passo %d sem id", i+1)
		}
		if _, dup := idx[s.ID]; dup {
			return nil, fmt.Errorf("id repetido %q", s.ID)
		}
		idx[s.ID] = i
	}
	for _, s := range steps {
		for _, to := range []string{s.Next, s.Yes, s.No, s.Body} {
			if _, ok := idx[to]; to != "" && !ok {
				return nil, fmt.Errorf("passo %q aponta para %q, que não existe", s.ID, to)
			}
		}
		switch s.T {
		case "loop":
			if s.Times < 1 || s.Times > flowMaxTimes {
				return nil, fmt.Errorf("repetir de 1 a %d vezes", flowMaxTimes)
			}
			if s.Body == "" {
				return nil, errors.New("repetir sem passos dentro")
			}
		case "if_element", "wait_element":
			if s.Sel.empty() {
				return nil, fmt.Errorf("%s sem elemento (texto, descrição ou id)", s.T)
			}
			if s.MS < 0 || s.MS > 60_000 {
				return nil, errors.New("espera do elemento de até 60 s")
			}
		}
	}
	return idx, nil
}

// flowExec executes a step that acts on the phone; for if_element/wait_element it returns whether the element
// appeared. The control steps (loop, end) are handled by the machine itself.
type flowExec func(ctx context.Context, s AutoStep) (found bool, err error)

// flowProgress reports the step about to run (executed so far, position in the program); an error stops it.
type flowProgress func(executed, i int) error

// runFlow runs the program (flow or linear list) and returns how many steps it executed.
func runFlow(ctx context.Context, steps []AutoStep, exec flowExec, progress flowProgress) (int, error) {
	idx, err := flowIndex(steps)
	if err != nil {
		return 0, err
	}
	graph := isFlow(steps)
	target := func(i int, id string) int {
		if !graph {
			if i+1 < len(steps) {
				return i + 1
			}
			return -1
		}
		if id == "" {
			return -1
		}
		return idx[id]
	}
	counts := map[int]int{} // iterations of each loop in this run
	executed := 0
	for i := 0; i >= 0 && i < len(steps); {
		if err := ctx.Err(); err != nil {
			return executed, err
		}
		if executed >= flowMaxExec {
			return executed, fmt.Errorf("passou de %d passos executados (um Repetir sem fim?)", flowMaxExec)
		}
		s := steps[i]
		if err := progress(executed, i); err != nil {
			return executed, err
		}
		executed++
		switch s.T {
		case "end":
			return executed, nil
		case "loop":
			if counts[i] < s.Times {
				counts[i]++
				i = idx[s.Body]
			} else {
				counts[i] = 0 // a loop inside another restarts its count on the outer loop's next iteration
				i = target(i, s.Next)
			}
			continue
		}
		found, err := exec(ctx, s)
		if err != nil {
			return executed, &flowStepErr{i: i, s: s, err: err}
		}
		switch s.T {
		case "if_element":
			if found {
				i = target(i, s.Yes)
			} else {
				i = target(i, s.No)
			}
		case "wait_element":
			if !found && s.Fail != "continue" {
				return executed, &flowStepErr{i: i, s: s, err: fmt.Errorf("não achei %s na tela em %d s", *s.Sel, s.MS/1000)}
			}
			i = target(i, s.Next)
		default:
			i = target(i, s.Next)
		}
	}
	return executed, nil
}

// flowStepErr: the step that failed (so the message can say which one).
type flowStepErr struct {
	i   int
	s   AutoStep
	err error
}

func (e *flowStepErr) Error() string { return e.err.Error() }
func (e *flowStepErr) Unwrap() error { return e.err }
