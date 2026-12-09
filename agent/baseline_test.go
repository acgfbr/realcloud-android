package main

import (
	"errors"
	"testing"
	"time"
)

func TestBaselineWaitsForStableApps(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 23, 0, 0, 0, time.UTC)
	p, ready := nextBaselineState(nil, "a,b", t0)
	if ready {
		t.Fatal("primeira leitura nunca grava")
	}
	// fabricante instalou mais um app: o relógio recomeça
	p, ready = nextBaselineState(p, "a,b,c", t0.Add(3*time.Minute))
	if ready || !p.since.Equal(t0.Add(3*time.Minute)) {
		t.Fatal("lista mudou: deveria recomeçar a contagem")
	}
	p, ready = nextBaselineState(p, "a,b,c", t0.Add(7*time.Minute))
	if ready {
		t.Fatal("só 4 min estável: ainda não")
	}
	if _, ready = nextBaselineState(p, "a,b,c", t0.Add(8*time.Minute)); !ready {
		t.Fatal("5 min estável: deveria gravar")
	}
}

func TestReserveRefusedWithoutBaseline(t *testing.T) {
	r := testRegistry(t)
	r.mu.Lock()
	d := &Device{Serial: "novo", AdbState: "device", Health: &Health{BatteryTemp: 30}}
	r.devices["novo"] = d
	r.recompute(d)
	r.mu.Unlock()
	if _, err := r.Reserve("novo", "ana"); !errors.Is(err, ErrNoBaseline) {
		t.Fatalf("sem linha de base deveria recusar, deu %v", err)
	}
}
