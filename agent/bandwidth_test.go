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
	r.AddTraffic("a", "outra", Traffic{Relay: 999}) // old session: ignored
	m := &localMeter{reg: r, serial: "a", session: s.ID, last: time.Now()}
	m.add(10)
	m.add(20)
	m.close() // closes the tab: the accumulated amount is added
	d, _ := r.Get("a")
	if got := d.Session.Traffic; got != (Traffic{Direct: 100, Relay: 50, Local: 30}) {
		t.Fatalf("traffic = %+v", got)
	}
	flushed := false
	r.flushTraffic = func(string) { flushed = true; r.AddTraffic("a", s.ID, Traffic{Relay: 1}) }
	if _, err := r.Release(context.Background(), "a", s.ID); err != nil {
		t.Fatal(err)
	}
	if !flushed {
		t.Fatal("session_end should count the pending traffic before closing")
	}
	var end map[string]any
	for _, ev := range r.store.recent {
		if ev["event"] == "session_end" {
			end = ev
		}
	}
	if end == nil || toU(end["bytesRelay"]) != 51 || toU(end["bytesDirect"]) != 100 || toU(end["bytesLocal"]) != 30 {
		t.Fatalf("session_end without the right bandwidth: %v", end)
	}
	r.AddTraffic("a", s.ID, Traffic{Relay: 5}) // after closing: not counted anywhere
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
