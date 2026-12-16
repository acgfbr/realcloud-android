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
		t.Fatal("first read never saves")
	}
	// the manufacturer installed one more app: the clock restarts
	p, ready = nextBaselineState(p, "a,b,c", t0.Add(3*time.Minute))
	if ready || !p.since.Equal(t0.Add(3*time.Minute)) {
		t.Fatal("list changed: should restart the count")
	}
	p, ready = nextBaselineState(p, "a,b,c", t0.Add(7*time.Minute))
	if ready {
		t.Fatal("only 4 min stable: not yet")
	}
	if _, ready = nextBaselineState(p, "a,b,c", t0.Add(8*time.Minute)); !ready {
		t.Fatal("5 min stable: should save")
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
		t.Fatalf("without a baseline it should refuse, got %v", err)
	}
}

// A phone with the host's policy does not wait for factory apps: the session lives in a work profile.
func TestReserveWithPolicyNeedsNoBaseline(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(nil, st, Config{})
	r.devices["novo"] = &Device{Serial: "novo", Status: StatusBlocked}
	r.policies["novo"] = &HostPolicy{AllowedApps: []string{"com.kwai.video"}}
	if _, err := r.Reserve("novo", "ana"); errors.Is(err, ErrNoBaseline) {
		t.Fatalf("a phone with a policy must not ask for a baseline: %v", err)
	}
	r.devices["novo"].Status = StatusReady
	r.policies["novo"] = nil
	if _, err := r.Reserve("novo", "ana"); !errors.Is(err, ErrNoBaseline) {
		t.Fatalf("without a policy the baseline is still required: %v", err)
	}
}

func TestWantedAppsFromPolicy(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(nil, st, Config{})
	r.policies["a"] = &HostPolicy{AllowedApps: []string{"com.kwai.video", "com.instagram.android", "com.vendor.app"}}
	p := NewProvisioner(r, &Profile{Apps: []ProfileApp{{Name: "Instagram", Package: "com.instagram.android"}}}, t.TempDir())
	got := p.wanted("a").Packages()
	if len(got) != 2 || got[0] != "com.instagram.android" || got[1] != "com.kwai.video" {
		t.Fatalf("want the profile's app plus the catalog app, got %v", got)
	}
	p.failed["a/com.kwai.video"] = appFailure{at: time.Now()}
	p.failed["b/com.kwai.video"] = appFailure{at: time.Now()}
	p.PolicySaved("a")
	if len(p.failed) != 1 || len(p.kick) != 1 {
		t.Fatalf("saving must forget this phone's failures and start now: %v %d", p.failed, len(p.kick))
	}
}
