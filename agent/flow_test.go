package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeExec records the executed steps; if_element/wait_element answer from the found map (by id).
func fakeExec(log *[]string, found map[string]bool) flowExec {
	return func(_ context.Context, s AutoStep) (bool, error) {
		name := s.ID
		if name == "" {
			name = s.T
		}
		*log = append(*log, name)
		if s.T == "tap" && s.Text == "falha" {
			return false, errors.New("falhou")
		}
		return found[s.ID], nil
	}
}

func noProgress(int, int) error { return nil }

func sel(text string) *Selector { return &Selector{Text: text} }

func TestFlowLinearLegacy(t *testing.T) {
	var log []string
	steps := []AutoStep{{T: "app", Package: "com.x.y"}, {T: "wait", MS: 10}, {T: "key", Key: 4}}
	n, err := runFlow(context.Background(), steps, fakeExec(&log, nil), noProgress)
	if err != nil || n != 3 || strings.Join(log, ",") != "app,wait,key" {
		t.Fatalf("linear: n=%d err=%v log=%v", n, err, log)
	}
	// with an id but no next it stays linear (flow without branches compiled by the platform)
	log = nil
	steps = []AutoStep{{T: "app", ID: "a"}, {T: "wait", ID: "b"}}
	if n, err := runFlow(context.Background(), steps, fakeExec(&log, nil), noProgress); err != nil || n != 2 || strings.Join(log, ",") != "a,b" {
		t.Fatalf("linear with id: n=%d err=%v log=%v", n, err, log)
	}
}

func TestFlowBranch(t *testing.T) {
	steps := []AutoStep{
		{ID: "a", T: "app", Next: "if"},
		{ID: "if", T: "if_element", Sel: sel("Aceitar"), MS: 0, Yes: "sim", No: "nao"},
		{ID: "sim", T: "tap", Next: "fim"},
		{ID: "nao", T: "swipe", Next: "fim"},
		{ID: "fim", T: "end"},
	}
	for _, c := range []struct {
		found bool
		want  string
	}{{true, "a,if,sim"}, {false, "a,if,nao"}} {
		var log []string
		n, err := runFlow(context.Background(), steps, fakeExec(&log, map[string]bool{"if": c.found}), noProgress)
		if err != nil || strings.Join(log, ",") != c.want || n != 4 {
			t.Fatalf("found=%v: n=%d err=%v log=%v", c.found, n, err, log)
		}
	}
}

func TestFlowLoopCounts(t *testing.T) {
	// repeats 3 times (body → b1 → back to the loop), then "depois"; the inner loop 2 times per round
	steps := []AutoStep{
		{ID: "L", T: "loop", Times: 3, Body: "b1", Next: "depois"},
		{ID: "b1", T: "tap", Next: "L2"},
		{ID: "L2", T: "loop", Times: 2, Body: "in", Next: "L"},
		{ID: "in", T: "wait", Next: "L2"},
		{ID: "depois", T: "key"},
	}
	var log []string
	progressed := 0
	n, err := runFlow(context.Background(), steps, fakeExec(&log, nil), func(int, int) error { progressed++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if c := strings.Count(strings.Join(log, ","), "b1"); c != 3 {
		t.Fatalf("body ran %d times, wanted 3 (%v)", c, log)
	}
	if c := strings.Count(strings.Join(log, ","), "in"); c != 6 {
		t.Fatalf("inner loop ran %d times, wanted 6 (%v)", c, log)
	}
	if log[len(log)-1] != "depois" || n != progressed {
		t.Fatalf("wrong ending: %v n=%d progress=%d", log, n, progressed)
	}
}

func TestFlowStepCap(t *testing.T) {
	// endless cycle (two steps pointing at each other): stops at the limit
	steps := []AutoStep{{ID: "a", T: "wait", Next: "b"}, {ID: "b", T: "wait", Next: "a"}}
	var log []string
	n, err := runFlow(context.Background(), steps, fakeExec(&log, nil), noProgress)
	if err == nil || n != flowMaxExec {
		t.Fatalf("limit: n=%d err=%v", n, err)
	}
}

func TestFlowWaitElement(t *testing.T) {
	steps := []AutoStep{{ID: "w", T: "wait_element", Sel: sel("Ok"), MS: 1000, Next: "t"}, {ID: "t", T: "tap"}}
	var log []string
	if _, err := runFlow(context.Background(), steps, fakeExec(&log, nil), noProgress); err == nil {
		t.Fatal("without the element it should stop")
	} else if se := (*flowStepErr)(nil); !errors.As(err, &se) || se.s.ID != "w" {
		t.Fatalf("error without the step: %v", err)
	}
	steps[0].Fail = "continue"
	log = nil
	if _, err := runFlow(context.Background(), steps, fakeExec(&log, nil), noProgress); err != nil || strings.Join(log, ",") != "w,t" {
		t.Fatalf("continue: err=%v log=%v", err, log)
	}
}

func TestFlowErrorsAndCancel(t *testing.T) {
	bad := [][]AutoStep{
		{{ID: "a", T: "wait", Next: "x"}},              // target that doesn't exist
		{{ID: "a", T: "wait"}, {ID: "a", T: "end"}},    // repeated id
		{{ID: "L", T: "loop", Times: 101, Body: "L"}},  // too many times
		{{ID: "L", T: "loop", Times: 2}},               // no body
		{{ID: "i", T: "if_element", Yes: "i"}},         // no selector
		{{T: "wait", Next: "b"}, {ID: "b", T: "wait"}}, // no id
	}
	for k, steps := range bad {
		var log []string
		if _, err := runFlow(context.Background(), steps, fakeExec(&log, nil), noProgress); err == nil || len(log) > 0 {
			t.Fatalf("case %d should be rejected before running (err=%v log=%v)", k, err, log)
		}
	}
	// a failing step stops the flow and says which one
	steps := []AutoStep{{ID: "a", T: "tap", Text: "falha", Next: "b"}, {ID: "b", T: "wait"}}
	var log []string
	if n, err := runFlow(context.Background(), steps, fakeExec(&log, nil), noProgress); err == nil || n != 1 || len(log) != 1 {
		t.Fatalf("failure: n=%d err=%v log=%v", n, err, log)
	}
	// cancelled before starting
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	log = nil
	if _, err := runFlow(ctx, []AutoStep{{T: "wait"}}, fakeExec(&log, nil), noProgress); !errors.Is(err, context.Canceled) || len(log) > 0 {
		t.Fatalf("cancelled: err=%v log=%v", err, log)
	}
	// progress reporting may stop (session ended)
	stop := errors.New("fim da sessão")
	if _, err := runFlow(context.Background(), []AutoStep{{T: "wait"}}, fakeExec(&log, nil), func(int, int) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("progress: %v", err)
	}
}
