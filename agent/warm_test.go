package main

import "testing"

func TestCanWarmSkipsWhenHot(t *testing.T) {
	now := int64(100 * 60 * 1000)
	cool := &Device{Health: &Health{ThermalStatus: 0}}
	if !canWarm(cool, now) {
		t.Error("celular frio e livre deveria pré-aquecer")
	}
	if !canWarm(&Device{Health: &Health{ThermalStatus: -1}}, now) {
		t.Error("estado térmico desconhecido não deveria travar o pré-aquecimento")
	}
	if !canWarm(&Device{}, now) {
		t.Error("sem leitura de saúde ainda: pré-aquece")
	}
	for _, st := range []int{2, 3, 4} {
		if canWarm(&Device{Health: &Health{ThermalStatus: st}}, now) {
			t.Errorf("estado térmico %d: não deveria pré-aquecer", st)
		}
	}
	if canWarm(&Device{Session: &Session{}}, now) {
		t.Error("com sessão aberta não pré-aquece")
	}
	if canWarm(&Device{warmTried: now - 60_000}, now) {
		t.Error("tentou há 1 min: espera 10 min")
	}
}
