package main

import (
	"context"
	"testing"
)

// saving and swapping the running automation must not panic (functions are not comparable)
func TestAutoRunsSwapAndStop(t *testing.T) {
	_, c1 := context.WithCancel(context.Background())
	_, c2 := context.WithCancel(context.Background())
	r1, r2 := &autoRun{cancel: c1}, &autoRun{cancel: c2}
	autoRuns.Store("x", r1)
	if old, ok := autoRuns.Swap("x", r2); !ok || old.(*autoRun) != r1 {
		t.Fatal("swap did not return the previous one")
	}
	if autoRuns.CompareAndDelete("x", r1) {
		t.Fatal("deleted the wrong automation")
	}
	if !autoRuns.CompareAndDelete("x", r2) {
		t.Fatal("did not delete the current one")
	}
	StopAutomation("x") // with nothing running: does nothing
}
