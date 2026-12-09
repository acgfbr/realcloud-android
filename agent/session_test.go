package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// test registry: no real adb (the "true" binary accepts any argument and exits with 0)
func testRegistry(t *testing.T) *Registry {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(&ADB{Bin: "true"}, store, Config{TempNoNewSession: 38, TempCritical: 40})
	// the cleanup after ending runs in the background and writes to the state folder: wait for it to
	// finish before TempDir is deleted (t's cleanups run in reverse order, this one first)
	t.Cleanup(func() {
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			busy := false
			for _, d := range r.Snapshot() {
				busy = busy || d.Status == StatusCleaning
			}
			if !busy {
				return
			}
		}
	})
	return r
}

func addDevice(r *Registry, serial string, temp float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store.SaveBaseline(Baseline{Serial: serial})
	d := &Device{Serial: serial, AdbState: "device", Health: &Health{BatteryTemp: temp}}
	r.devices[serial] = d
	r.recompute(d)
}

func TestReserveIsExclusive(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "a", 30)
	s1, err := r.Reserve("a", "ana")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reserve("a", "bruno"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second reservation should give ErrBusy, got %v", err)
	}
	if d, _ := r.Get("a"); d.Status != StatusInSession || d.Session.ID != s1.ID {
		t.Fatalf("status %s / session %+v", d.Status, d.Session)
	}
}

func TestReserveRefusesHotDevice(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "quente", 38.5)
	if _, err := r.Reserve("quente", "ana"); !errors.Is(err, ErrHot) {
		t.Fatalf("device at 38.5 °C should refuse with ErrHot, got %v", err)
	}
}

func TestReserveRefusesBlockedAndUnknown(t *testing.T) {
	r := testRegistry(t)
	r.mu.Lock()
	d := &Device{Serial: "b", AdbState: "device", Error: "error: closed"}
	r.devices["b"] = d
	r.recompute(d)
	r.mu.Unlock()
	if d.Status != StatusBlocked {
		t.Fatalf("status = %s, want blocked", d.Status)
	}
	if _, err := r.Reserve("b", "ana"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("blocked should give ErrNotReady, got %v", err)
	}
	if _, err := r.Reserve("nao-existe", "ana"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestReleaseNeedsTheRightSession(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "a", 30)
	s, _ := r.Reserve("a", "ana")
	if _, err := r.Release(context.Background(), "a", "outra"); !errors.Is(err, ErrNoSession) {
		t.Fatalf("ending with the wrong id should fail, got %v", err)
	}
	if _, err := r.Release(context.Background(), "a", s.ID); err != nil {
		t.Fatal(err)
	}
	// right after ending, the device is in cleanup (does not accept a new session)
	if _, err := r.Reserve("a", "bruno"); err == nil {
		t.Fatal("device in cleanup should not accept a session")
	}
	waitStatus(t, r, "a", StatusReady) // with the fake adb the cleanup passes and the device becomes free again
}

func waitStatus(t *testing.T, r *Registry, serial, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		d, _ := r.Get(serial)
		if d.Status == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %s, status = %s", want, d.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// if the baseline disappears between the reservation and the end of the session, the cleanup must not
// "pass": the device goes to quarantine
func TestCleanupWithoutBaselineQuarantines(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "a", 30)
	s, err := r.Reserve("a", "ana")
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(r.store.baselinePath("a"))
	if _, err := r.Release(context.Background(), "a", s.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, r, "a", StatusQuarantine)
}

func TestStatusPriority(t *testing.T) {
	r := testRegistry(t)
	cases := []struct {
		d    Device
		want string
	}{
		{Device{AdbState: "unauthorized"}, StatusUnauthorized},
		{Device{AdbState: "gone"}, StatusOffline},
		{Device{AdbState: "device", Health: &Health{}, quarantine: true}, StatusQuarantine},
		{Device{AdbState: "device", Health: &Health{}, cleaning: true}, StatusCleaning},
		{Device{AdbState: "device", Health: &Health{BatteryTemp: 39}, Session: &Session{}}, StatusInSession},
		{Device{AdbState: "device", Health: &Health{BatteryTemp: 39}}, StatusHot},
		{Device{AdbState: "device", Health: &Health{BatteryTemp: 30}}, StatusReady},
	}
	for _, c := range cases {
		d := c.d
		r.recompute(&d)
		if d.Status != c.want {
			t.Errorf("%+v → %s, want %s", c.d, d.Status, c.want)
		}
	}
}

// device drops off USB with a session open: after the grace period the session closes; when it comes
// back, the cleanup runs before accepting another session
func TestLostDeviceEndsSessionAndCleansOnReturn(t *testing.T) {
	r := testRegistry(t)
	r.cfg.LostGrace = 50 * time.Millisecond
	addDevice(r, "a", 30)
	s, err := r.Reserve("a", "ana")
	if err != nil {
		t.Fatal(err)
	}
	r.with("a", func(d *Device) { d.AdbState = "gone" })
	r.reconcile()
	if d, _ := r.Get("a"); d.Session == nil {
		t.Fatal("ended before the grace period")
	}
	time.Sleep(60 * time.Millisecond)
	r.reconcile()
	if d, _ := r.Get("a"); d.Session != nil || d.Status != StatusOffline {
		t.Fatalf("session %+v status %s", d.Session, d.Status)
	}
	if r.store.ActiveSession("a") != s.ID {
		t.Fatal("active session marker disappeared before the cleanup")
	}
	r.with("a", func(d *Device) { d.AdbState = "device" })
	r.reconcile()
	waitStatus(t, r, "a", StatusReady)
	if r.store.ActiveSession("a") != "" {
		t.Fatal("marker still there after the cleanup")
	}
}

// agent restarted in the middle of a session: the on-disk marker makes the cleanup run
func TestOrphanSessionCleanedAfterRestart(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "a", 30)
	r.store.SetActiveSession("a", "antiga")
	r.reconcile()
	if d, _ := r.Get("a"); d.Status != StatusCleaning {
		t.Fatalf("status %s, want cleaning", d.Status)
	}
	waitStatus(t, r, "a", StatusReady)
	if _, err := r.Reserve("a", "ana"); err != nil {
		t.Fatalf("after the cleanup it should accept a session: %v", err)
	}
}

func TestDebugModeSession(t *testing.T) {
	r := testRegistry(t)
	r.mu.Lock()
	d := &Device{Serial: "dbg", AdbState: "device", Health: &Health{BatteryTemp: 30}}
	r.devices["dbg"] = d // no baseline: not needed in debug mode
	r.recompute(d)
	r.mu.Unlock()
	if err := r.SetPolicy("dbg", &HostPolicy{AllowedApps: []string{"com.instagram.android"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.SetDebug("dbg", true); err != nil {
		t.Fatal(err)
	}
	// survives an agent restart
	if !NewRegistry(r.adb, r.store, r.cfg).Debug("dbg") {
		t.Fatal("debug mode should be persisted on disk")
	}
	s, err := r.Reserve("dbg", "dono")
	if err != nil {
		t.Fatal(err)
	}
	if !s.Debug || r.wantsVirtual("dbg") {
		t.Fatalf("debug session should mirror the physical display (debug=%v virtual=%v)", s.Debug, r.wantsVirtual("dbg"))
	}
	if r.store.ActiveSession("dbg") != "" {
		t.Fatal("debug session should not mark a pending cleanup")
	}
	if err := r.SetDebug("dbg", false); !errors.Is(err, ErrBusy) {
		t.Fatalf("switching the mode with a session open should give ErrBusy, got %v", err)
	}
	if _, err := r.Release(context.Background(), "dbg", s.ID); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.Get("dbg"); d.Status != StatusReady {
		t.Fatalf("after the debug session it should be free without cleanup, it is %s", d.Status)
	}
	if err := r.SetDebug("dbg", false); err != nil || r.Debug("dbg") {
		t.Fatalf("turn off: err=%v debug=%v", err, r.Debug("dbg"))
	}
	if r.Policy("dbg") == nil {
		t.Fatal("the host policy should still be stored")
	}
}

func TestBillableTimePausesWithoutTab(t *testing.T) {
	min := int64(time.Minute / time.Millisecond)
	s := Session{StartedAt: 0}
	// 10 min connected, no pause
	if got := billedMinutes(billableTime(s, 10*min)); got != 10 {
		t.Fatalf("10 min = %d", got)
	}
	// tab closed 5 min ago: those 5 are not charged
	s.PausedSince = 5 * min
	if got := billedMinutes(billableTime(s, 10*min)); got != 5 {
		t.Fatalf("5 min pause: charged %d", got)
	}
	// a 20 s drop (page reload) does not pause
	s.PausedSince = 10*min - 20_000
	if got := billableTime(s, 10*min); got != 10*time.Minute {
		t.Fatalf("short drop should not pause: %v", got)
	}
	if billedMinutes(10*time.Second) != 1 || billedMinutes(61*time.Second) != 2 {
		t.Fatal("billing per started minute, minimum 1")
	}
}

func TestSessionIdleAndMaxDuration(t *testing.T) {
	r := testRegistry(t)
	r.cfg.IdleEnd = 10 * time.Minute
	r.cfg.MaxSession = time.Hour
	addDevice(r, "a", 30)
	s, err := r.Reserve("a", "ana")
	if err != nil {
		t.Fatal(err)
	}
	if s.ExpiresAt != s.StartedAt+time.Hour.Milliseconds() {
		t.Fatalf("expiresAt = %d", s.ExpiresAt)
	}
	r.ControllerJoined("a", s.ID)
	r.ControllerJoined("a", s.ID) // two tabs
	r.ControllerLeft("a", s.ID)
	if d, _ := r.Get("a"); d.Session.PausedSince != 0 {
		t.Fatal("with one tab still open it should not pause")
	}
	r.ControllerLeft("a", s.ID)
	// simulate 11 min with nobody connected
	r.with("a", func(d *Device) { d.Session.PausedSince = time.Now().Add(-11 * time.Minute).UnixMilli() })
	r.expireSessions()
	for i := 0; i < 300; i++ {
		// also wait for the background cleanup, which still writes to the test's temporary folder
		if d, _ := r.Get("a"); d.Session == nil && d.Status != StatusCleaning {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("idle session should have ended")
}

// An adb error or an empty response must never become "phone without a work profile": that led to
// the old model (cleanup and session in the host's user). Seen on 08/12/2026 with USB dropping.
func TestProfileCapableNeverGuessesOnAdbFailure(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, bin := range map[string]string{"adb falhando": "false", "resposta vazia": "true"} {
		r := NewRegistry(&ADB{Bin: bin}, store, Config{})
		ok, why, err := r.profileCapable(context.Background(), "x")
		if err == nil || ok || why != "" {
			t.Errorf("%s: ok=%v why=%q err=%v; expected an error, without deciding the model", name, ok, why, err)
		}
	}
}
