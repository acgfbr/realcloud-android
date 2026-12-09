package main

import (
	"context"
	"testing"
	"time"
)

func TestTrafficCountsOnlyTheOpenSession(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "a", 30)
	s, err := r.Reserve("a", "ana")
	if err != nil {
		t.Fatal(err)
	}
	r.AddTraffic("a", s.ID, Traffic{Direct: 100, Relay: 50})
	r.AddTraffic("a", "outra", Traffic{Relay: 999}) // sessão antiga: ignora
	m := &localMeter{reg: r, serial: "a", session: s.ID, last: time.Now()}
	m.add(10)
	m.add(20)
	m.close() // fecha a aba: o acumulado entra
	d, _ := r.Get("a")
	if got := d.Session.Traffic; got != (Traffic{Direct: 100, Relay: 50, Local: 30}) {
		t.Fatalf("tráfego = %+v", got)
	}
	flushed := false
	r.flushTraffic = func(string) { flushed = true; r.AddTraffic("a", s.ID, Traffic{Relay: 1}) }
	if _, err := r.Release(context.Background(), "a", s.ID); err != nil {
		t.Fatal(err)
	}
	if !flushed {
		t.Fatal("session_end deveria contar o tráfego pendente antes de fechar")
	}
	var end map[string]any
	for _, ev := range r.store.recent {
		if ev["event"] == "session_end" {
			end = ev
		}
	}
	if end == nil || toU(end["bytesRelay"]) != 51 || toU(end["bytesDirect"]) != 100 || toU(end["bytesLocal"]) != 30 {
		t.Fatalf("session_end sem a banda certa: %v", end)
	}
	r.AddTraffic("a", s.ID, Traffic{Relay: 5}) // depois de fechar: não conta em lugar nenhum
}

func toU(v any) uint64 {
	switch n := v.(type) {
	case uint64:
		return n
	case float64:
		return uint64(n)
	case int:
		return uint64(n)
	}
	return 0
}
