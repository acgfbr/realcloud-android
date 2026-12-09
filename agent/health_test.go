package main

import "testing"

func TestParsers(t *testing.T) {
	if n := parseCPURange("0-7"); n != 8 {
		t.Fatalf("0-7 → %d", n)
	}
	if n := parseCPURange("0-3,6-7"); n != 6 {
		t.Fatalf("0-3,6-7 → %d", n)
	}
	m := parseMeminfo("MemTotal: 7784048 kB MemAvailable: 4987092 kB SwapTotal: 5838032 kB SwapFree: 4931536 kB ")
	if m["MemTotal"] != 7784048 || m["MemAvailable"] != 4987092 || m["SwapFree"] != 4931536 {
		t.Fatalf("meminfo %v", m)
	}
	for in, want := range map[[3]string]string{
		{"Mediatek", "MT6855V/AZA", "mt6855"}: "MediaTek MT6855V",
		{"", "", "sdm845"}:                    "Snapdragon 845",
		{"", "", "mt6765"}:                    "MediaTek MT6765",
	} {
		if got := socName(in[0], in[1], in[2]); got != want {
			t.Fatalf("socName%v = %q, quer %q", in, got, want)
		}
	}
	if p, e, eq, _ := vcpuEstimate(8, "299 299 299 299 299 299 1024 1024 ", ""); p != 2 || e != 6 || eq < 3.75 || eq > 3.76 {
		t.Fatalf("moto: %d %d %.2f", p, e, eq)
	}
	if p, e, eq, m := vcpuEstimate(8, "", "1766400 1766400 1766400 1766400 2803200 2803200 2803200 2803200"); p != 4 || e != 4 || eq != 5.6 || m == "" {
		t.Fatalf("s9: %d %d %.2f", p, e, eq)
	}
	if u := cpuUsage("x", "cpu  100 0 100 800 0 0 0 0 0 0"); u != -1 {
		t.Fatalf("primeira amostra deveria ser -1, veio %v", u)
	}
	if u := cpuUsage("x", "cpu  150 0 150 900 0 0 0 0 0 0"); u < 49.9 || u > 50.1 {
		t.Fatalf("uso esperado 50%%, veio %v", u)
	}
}
