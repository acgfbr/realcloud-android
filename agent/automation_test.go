package main

import (
	"context"
	"testing"
)

// guardar e trocar a automação rodando não pode entrar em pânico (função não é comparável)
func TestAutoRunsSwapAndStop(t *testing.T) {
	_, c1 := context.WithCancel(context.Background())
	_, c2 := context.WithCancel(context.Background())
	r1, r2 := &autoRun{cancel: c1}, &autoRun{cancel: c2}
	autoRuns.Store("x", r1)
	if old, ok := autoRuns.Swap("x", r2); !ok || old.(*autoRun) != r1 {
		t.Fatal("swap não devolveu a anterior")
	}
	if autoRuns.CompareAndDelete("x", r1) {
		t.Fatal("apagou a automação errada")
	}
	if !autoRuns.CompareAndDelete("x", r2) {
		t.Fatal("não apagou a atual")
	}
	StopAutomation("x") // sem nada rodando: não faz nada
}
