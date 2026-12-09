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
	for _, st := range []int{2, 3, 4} {
		if canWarm(&Device{Health: &Health{ThermalStatus: st}}, now) {
			t.Errorf("thermal status %d: should not pre-warm", st)
		}
	}
	if canWarm(&Device{Session: &Session{}}, now) {
		t.Error("no pre-warm with a session open")
	}
	if canWarm(&Device{warmTried: now - 60_000}, now) {
		t.Error("tried 1 min ago: wait 10 min")
	}
}
