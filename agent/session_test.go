package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// registry de teste: sem adb de verdade (o binário "true" aceita qualquer argumento e sai com 0)
func testRegistry(t *testing.T) *Registry {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(&ADB{Bin: "true"}, store, Config{TempNoNewSession: 38, TempCritical: 40})
	// a limpeza depois de encerrar roda em segundo plano e grava na pasta de estado: espera acabar
	// antes do TempDir ser apagado (as limpezas do t rodam na ordem inversa, esta antes)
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
		t.Fatalf("segunda reserva deveria dar ErrBusy, deu %v", err)
	}
	if d, _ := r.Get("a"); d.Status != StatusInSession || d.Session.ID != s1.ID {
		t.Fatalf("status %s / sessão %+v", d.Status, d.Session)
	}
}

func TestReserveRefusesHotDevice(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "quente", 38.5)
	if _, err := r.Reserve("quente", "ana"); !errors.Is(err, ErrHot) {
		t.Fatalf("aparelho a 38,5 °C deveria recusar com ErrHot, deu %v", err)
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
		t.Fatalf("status = %s, quer blocked", d.Status)
	}
	if _, err := r.Reserve("b", "ana"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("bloqueado deveria dar ErrNotReady, deu %v", err)
	}
	if _, err := r.Reserve("nao-existe", "ana"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deu %v", err)
	}
}

func TestReleaseNeedsTheRightSession(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "a", 30)
	s, _ := r.Reserve("a", "ana")
	if _, err := r.Release(context.Background(), "a", "outra"); !errors.Is(err, ErrNoSession) {
		t.Fatalf("encerrar com id errado deveria falhar, deu %v", err)
	}
	if _, err := r.Release(context.Background(), "a", s.ID); err != nil {
		t.Fatal(err)
	}
	// logo depois de encerrar, o aparelho fica em limpeza (não aceita sessão nova)
	if _, err := r.Reserve("a", "bruno"); err == nil {
		t.Fatal("aparelho em limpeza não deveria aceitar sessão")
	}
	waitStatus(t, r, "a", StatusReady) // com o adb falso a limpeza passa e o aparelho volta a ficar livre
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
			t.Fatalf("esperava %s, status = %s", want, d.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// se a linha de base sumir entre a reserva e o fim da sessão, a limpeza não pode "passar":
// o aparelho vai para quarentena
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
			t.Errorf("%+v → %s, quer %s", c.d, d.Status, c.want)
		}
	}
}

// aparelho some do USB com sessão aberta: depois do prazo a sessão fecha; quando ele volta, a
// limpeza roda antes de aceitar outra sessão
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
		t.Fatal("encerrou antes do prazo")
	}
	time.Sleep(60 * time.Millisecond)
	r.reconcile()
	if d, _ := r.Get("a"); d.Session != nil || d.Status != StatusOffline {
		t.Fatalf("sessão %+v status %s", d.Session, d.Status)
	}
	if r.store.ActiveSession("a") != s.ID {
		t.Fatal("marcador de sessão ativa sumiu antes da limpeza")
	}
	r.with("a", func(d *Device) { d.AdbState = "device" })
	r.reconcile()
	waitStatus(t, r, "a", StatusReady)
	if r.store.ActiveSession("a") != "" {
		t.Fatal("marcador continua depois da limpeza")
	}
}

// agente reiniciou no meio de uma sessão: o marcador no disco faz a limpeza rodar
func TestOrphanSessionCleanedAfterRestart(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "a", 30)
	r.store.SetActiveSession("a", "antiga")
	r.reconcile()
	if d, _ := r.Get("a"); d.Status != StatusCleaning {
		t.Fatalf("status %s, quer cleaning", d.Status)
	}
	waitStatus(t, r, "a", StatusReady)
	if _, err := r.Reserve("a", "ana"); err != nil {
		t.Fatalf("depois da limpeza deveria aceitar sessão: %v", err)
	}
}

func TestDebugModeSession(t *testing.T) {
	r := testRegistry(t)
	r.mu.Lock()
	d := &Device{Serial: "dbg", AdbState: "device", Health: &Health{BatteryTemp: 30}}
	r.devices["dbg"] = d // sem linha de base: no modo depuração não precisa
	r.recompute(d)
	r.mu.Unlock()
	if err := r.SetPolicy("dbg", &HostPolicy{AllowedApps: []string{"com.instagram.android"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.SetDebug("dbg", true); err != nil {
		t.Fatal(err)
	}
	// sobrevive a restart do agente
	if !NewRegistry(r.adb, r.store, r.cfg).Debug("dbg") {
		t.Fatal("modo depuração deveria ficar gravado em disco")
	}
	s, err := r.Reserve("dbg", "dono")
	if err != nil {
		t.Fatal(err)
	}
	if !s.Debug || r.wantsVirtual("dbg") {
		t.Fatalf("sessão de depuração deveria espelhar a tela física (debug=%v virtual=%v)", s.Debug, r.wantsVirtual("dbg"))
	}
	if r.store.ActiveSession("dbg") != "" {
		t.Fatal("sessão de depuração não deveria marcar limpeza pendente")
	}
	if err := r.SetDebug("dbg", false); !errors.Is(err, ErrBusy) {
		t.Fatalf("trocar o modo com sessão aberta deveria dar ErrBusy, deu %v", err)
	}
	if _, err := r.Release(context.Background(), "dbg", s.ID); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.Get("dbg"); d.Status != StatusReady {
		t.Fatalf("depois da sessão de depuração deveria ficar livre sem limpeza, está %s", d.Status)
	}
	if err := r.SetDebug("dbg", false); err != nil || r.Debug("dbg") {
		t.Fatalf("desligar: err=%v debug=%v", err, r.Debug("dbg"))
	}
	if r.Policy("dbg") == nil {
		t.Fatal("a política do host deveria continuar guardada")
	}
}

func TestBillableTimePausesWithoutTab(t *testing.T) {
	min := int64(time.Minute / time.Millisecond)
	s := Session{StartedAt: 0}
	// 10 min conectado, sem pausa
	if got := billedMinutes(billableTime(s, 10*min)); got != 10 {
		t.Fatalf("10 min = %d", got)
	}
	// aba fechada há 5 min: não cobra esses 5
	s.PausedSince = 5 * min
	if got := billedMinutes(billableTime(s, 10*min)); got != 5 {
		t.Fatalf("pausa de 5 min: cobrou %d", got)
	}
	// queda de 20 s (recarregar a página) não pausa
	s.PausedSince = 10*min - 20_000
	if got := billableTime(s, 10*min); got != 10*time.Minute {
		t.Fatalf("queda curta não deveria pausar: %v", got)
	}
	if billedMinutes(10*time.Second) != 1 || billedMinutes(61*time.Second) != 2 {
		t.Fatal("cobrança por minuto iniciado, mínimo 1")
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
	r.ControllerJoined("a", s.ID) // duas abas
	r.ControllerLeft("a", s.ID)
	if d, _ := r.Get("a"); d.Session.PausedSince != 0 {
		t.Fatal("com uma aba ainda aberta não deveria pausar")
	}
	r.ControllerLeft("a", s.ID)
	// simula 11 min sem ninguém
	r.with("a", func(d *Device) { d.Session.PausedSince = time.Now().Add(-11 * time.Minute).UnixMilli() })
	r.expireSessions()
	for i := 0; i < 300; i++ {
		// espera também a limpeza em segundo plano, que ainda grava na pasta temporária do teste
		if d, _ := r.Get("a"); d.Session == nil && d.Status != StatusCleaning {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("sessão ociosa deveria ter encerrado")
}

// Erro do adb ou resposta vazia nunca podem virar "celular sem perfil de trabalho": isso levava ao
// modelo antigo (limpeza e sessão no usuário do host). Visto em 08/12/2026 com o USB caindo.
func TestProfileCapableNeverGuessesOnAdbFailure(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, bin := range map[string]string{"adb falhando": "false", "resposta vazia": "true"} {
		r := NewRegistry(&ADB{Bin: bin}, store, Config{})
		ok, why, err := r.profileCapable(context.Background(), "x")
		if err == nil || ok || why != "" {
			t.Errorf("%s: ok=%v why=%q err=%v; esperado erro, sem decidir o modelo", name, ok, why, err)
		}
	}
}
