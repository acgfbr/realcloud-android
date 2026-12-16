package main

import "testing"

func TestCanWarmSkipsWhenHot(t *testing.T) {
	now := int64(100 * 60 * 1000)
	cool := &Device{Health: &Health{ThermalStatus: 0}}
	if !canWarm(cool, now) {
		t.Error("cool, free phone should pre-warm")
	}
	if !canWarm(&Device{Health: &Health{ThermalStatus: -1}}, now) {
		t.Error("unknown thermal status should not block pre-warming")
	}
	if !canWarm(&Device{}, now) {
		t.Error("no health reading yet: pre-warm")
	}
	// little memory (A06, 4 GB): hot means no pre-warm
	for _, st := range []int{2, 3, 4} {
		if canWarm(&Device{Health: &Health{ThermalStatus: st, RAMTotalMB: 3800, RAMUsedMB: 2500}}, now) {
			t.Errorf("thermal status %d, 4 GB: should not pre-warm", st)
		}
	}
	// room to spare (M62, 8 GB): pre-warms up to SEVERE, never at CRITICAL
	for st, want := range map[int]bool{2: true, 3: true, 4: false} {
		if canWarm(&Device{Health: &Health{ThermalStatus: st, RAMTotalMB: 7600, RAMUsedMB: 4000}}, now) != want {
			t.Errorf("thermal status %d, 8 GB: pre-warm should be %v", st, want)
		}
	}
	// 8 GB but almost full: no
	if canWarm(&Device{Health: &Health{ThermalStatus: 3, RAMTotalMB: 7600, RAMUsedMB: 6800}}, now) {
		t.Error("hot and low on free memory: should not pre-warm")
	}
	if canWarm(&Device{Session: &Session{}}, now) {
		t.Error("no pre-warm with a session open")
	}
	if canWarm(&Device{warmTried: now - 60_000}, now) {
		t.Error("tried 1 min ago: wait 10 min")
	}
}
