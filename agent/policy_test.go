package main

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseComponents(t *testing.T) {
	out := `priority=0 preferredOrder=0 match=0x108000 specificIndex=-1 isDefault=false
com.instagram.android/.activity.MainTabActivity
priority=0 preferredOrder=0 match=0x108000 specificIndex=-1 isDefault=false
com.android.settings/.Settings
com.instagram.android/com.instagram.mainactivity.LauncherActivity
com.sec.android.app.launcher/com.android.launcher3.uioverrides.QuickstepLauncher
`
	got := parseComponents(out)
	want := []string{"com.android.settings", "com.instagram.android", "com.sec.android.app.launcher"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestParseWatch(t *testing.T) {
	// saída real do A06 (Android 16) com a tela virtual do scrcpy como Display #12
	out := `Display #0 (activities from top to bottom):
    topResumedActivity=ActivityRecord{117371148 u0 cloud.real.host/.SplashActivity t33}
Display #12 (activities from top to bottom):
    topResumedActivity=ActivityRecord{232598945 u0 com.zhiliaoapp.musically/com.ss.android.ugc.aweme.main.MainActivity t32}
  mWakefulness=Awake
`
	tops, asleep := parseWatch(out)
	if tops[0].Pkg != splashPkg || tops[12].Pkg != "com.zhiliaoapp.musically" || tops[12].User != 0 || tops[12].Cls != "com.ss.android.ugc.aweme.main.MainActivity" || asleep {
		t.Fatalf("got %v %v", tops, asleep)
	}
	// Android 10 e aparelho dormindo
	tops, asleep = parseWatch("Display #0 (activities from top to bottom):\n    mResumedActivity: ActivityRecord{b2 u0 com.android.settings/.Settings t9}\nmWakefulness=Dozing")
	if tops[0].Pkg != "com.android.settings" || !asleep {
		t.Fatalf("got %v %v", tops, asleep)
	}
	// tela virtual vazia
	if tops, _ := parseWatch("Display #7 (activities from top to bottom):\n"); tops[7].Pkg != "" {
		t.Fatalf("got %v", tops)
	}
}

func TestToRestrict(t *testing.T) {
	p := &HostPolicy{AllowedApps: []string{"com.instagram.android", "com.zhiliaoapp.musically"}}
	apps := []string{"com.android.chrome", "com.android.settings", "com.google.android.documentsui",
		"com.instagram.android", "com.sec.android.app.launcher", "com.whatsapp", "com.zhiliaoapp.musically"}
	got := toRestrict(apps, p, "com.sec.android.app.launcher")
	want := []string{"com.android.chrome", "com.android.settings", "com.whatsapp"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestPolicyValidate(t *testing.T) {
	cases := []struct {
		apps []string
		err  string
	}{
		{[]string{"com.instagram.android"}, ""},
		{nil, ""},                      // tudo bloqueado
		{[]string{"com.whatsapp"}, ""}, // o host decide
		{[]string{"rm -rf /"}, "inválido"},
		{[]string{"com.instagram.android", "com.instagram.android"}, "repetido"},
	}
	for _, c := range cases {
		err := (&HostPolicy{AllowedApps: c.apps}).Validate()
		if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%v: got %v want %q", c.apps, err, c.err)
		}
	}
}

func TestCatalogIsValidAndAllowed(t *testing.T) {
	for _, c := range SocialCatalog {
		if err := (&HostPolicy{AllowedApps: []string{c.Package}}).Validate(); err != nil {
			t.Errorf("%s: %v", c.Name, err)
		}
	}
}

func TestStartAppMessage(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	s := &Stream{ctrl: a}
	go s.StartApp("com.instagram.android")
	got := readN(t, b, 2+len("com.instagram.android"))
	if got[0] != ctrlStartApp || got[1] != byte(len("com.instagram.android")) || string(got[2:]) != "com.instagram.android" {
		t.Fatalf("mensagem errada: %v", got)
	}
	if err := s.StartApp("rm -rf /"); err == nil {
		t.Fatal("aceitou pacote inválido")
	}
}

func TestSplashNeverRestricted(t *testing.T) {
	p := &HostPolicy{}
	if got := toRestrict([]string{splashPkg, "com.android.chrome"}, p, ""); len(got) != 1 || got[0] != "com.android.chrome" {
		t.Fatalf("got %v", got)
	}
}

func TestRunningApps(t *testing.T) {
	ps := "USER NAME\nu0_a271 com.zhiliaoapp.musically\nu0_a271 com.zhiliaoapp.musically:push\nu0_a90 com.android.chrome\nu0_a300 cloud.real.host\nu10_a245 com.instagram.android\n"
	p := &HostPolicy{AllowedApps: []string{"com.instagram.android", "com.zhiliaoapp.musically"}}
	got := runningApps(ps, p, 0)
	if len(got) != 1 || got[0].Package != "com.zhiliaoapp.musically" || got[0].Name != "TikTok" {
		t.Fatalf("runningApps = %+v", got)
	}
	// só processo secundário (pkg:push) também conta como em execução
	// perfil de trabalho: só os processos do usuário 10 (o Instagram do host não conta)
	got = runningApps("u0_a245 com.instagram.android\nu10_a245 com.instagram.android:mqtt\nu10_a271 com.zhiliaoapp.musically\n", p, 10)
	if len(got) != 2 || got[0].Name != "Instagram" {
		t.Fatalf("runningApps (processo secundário) = %+v", got)
	}
}

func TestReadAudit(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.Audit("session_start", "A", map[string]any{"session": "s1"})
	s.Audit("app_foreground", "B", map[string]any{"session": "s9", "package": "x"})
	s.Audit("app_foreground", "A", map[string]any{"session": "s1", "package": "com.instagram.android"})
	s.Audit("session_start", "A", map[string]any{"session": "s2"})
	evs, err := s.ReadAudit("A", "s1", 100)
	if err != nil || len(evs) != 2 || evs[1]["package"] != "com.instagram.android" {
		t.Fatalf("ReadAudit = %v, %v", evs, err)
	}
	if evs, _ := s.ReadAudit("A", "", 1); len(evs) != 1 || evs[0]["session"] != "s2" {
		t.Fatalf("ReadAudit limite = %v", evs)
	}
}

func TestProfileHelpers(t *testing.T) {
	out := "Users:\n\tUserInfo{0:Dono:c13} running\n\tUserInfo{10:realcloud:1030} running\n\tUserInfo{150:Pasta Segura:10001030}\n"
	us := parseUsers(out)
	if len(us) != 3 || us[1].ID != 10 || us[1].Name != profileName || us[2].Name != "Pasta Segura" {
		t.Fatalf("parseUsers = %+v", us)
	}
	p := &HostPolicy{AllowedApps: []string{"com.zhiliaoapp.musically"}}
	cases := []struct {
		top  Top
		user int
		want bool
	}{
		{Top{User: 10, Pkg: "com.zhiliaoapp.musically"}, 10, true},
		{Top{User: 0, Pkg: "com.zhiliaoapp.musically"}, 10, false},                   // TikTok do host na tela do locatário
		{Top{User: 10, Pkg: "com.google.android.gms", Cls: ".auth.Login"}, 10, true}, // entrar com Google, dentro do perfil
		{Top{User: 0, Pkg: "com.google.android.gms"}, 10, false},                     // contas do host
		{Top{User: 10, Pkg: "com.android.chrome", Cls: "org.chromium.chrome.browser.customtabs.CustomTabActivity"}, 10, true},
		{Top{User: 10, Pkg: "com.android.chrome", Cls: "com.google.android.apps.chrome.Main"}, 10, false}, // navegador livre não
		{Top{User: 0, Pkg: "com.android.systemui"}, 10, true},
		{Top{User: 0, Pkg: "com.zhiliaoapp.musically"}, 0, true}, // modelo antigo
	}
	for _, c := range cases {
		if got := topAllowed(c.top, p, "", c.user); got != c.want {
			t.Errorf("topAllowed(%+v, perfil %d) = %v, quero %v", c.top, c.user, got, c.want)
		}
	}
}

func TestIsDeviceOwnerLine(t *testing.T) {
	if !isDeviceOwnerLine("1 owner:\nUser  0: admin=cloud.real.host/.AdminReceiver,DeviceOwner,Affiliated\n") {
		t.Fatal("administrador do aparelho não reconhecido")
	}
	if isDeviceOwnerLine("1 owner:\nUser 12: admin=cloud.real.host/.AdminReceiver,ProfileOwner\n") {
		t.Fatal("dono do perfil confundido com administrador do aparelho")
	}
}

func TestRemoteAuditOutbox(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewStore(dir)
	s.Audit("antigo", "A", nil) // laboratório: vai para o audit.log
	s2, _ := NewStore(dir)
	if n := s2.EnableRemoteAudit(); n != 1 {
		t.Fatalf("o audit.log antigo deveria entrar na fila: %d", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "audit.log")); !os.IsNotExist(err) {
		t.Fatal("o audit.log não deveria continuar no disco do host")
	}
	s2.Audit("session_start", "A", map[string]any{"session": "s1"})
	s2.Audit("session_end", "A", map[string]any{"session": "s1"})
	if _, err := os.Stat(filepath.Join(dir, "audit.log")); !os.IsNotExist(err) {
		t.Fatal("com plataforma, nada vai para o audit.log")
	}
	batch := s2.PendingAudit(2)
	if len(batch) != 2 {
		t.Fatalf("lote = %d", len(batch))
	}
	s2.AckAudit([]string{batch[0]["id"].(string), batch[1]["id"].(string)})
	// reinício do agente: a fila em disco continua com o que não foi confirmado
	s3, _ := NewStore(dir)
	if n := s3.EnableRemoteAudit(); n != 1 {
		t.Fatalf("depois do ack deveria sobrar 1 evento na fila, sobraram %d", n)
	}
	if ev := s3.PendingAudit(10)[0]; ev["event"] != "session_end" {
		t.Fatalf("evento errado na fila: %v", ev)
	}
	evs, _ := s2.ReadAudit("A", "s1", 10)
	if len(evs) != 2 {
		t.Fatalf("painel local deveria ver os eventos recentes: %v", evs)
	}
}

// Android 16 (A06, 06/12/2026): a tela virtual não tem topResumedActivity; o app aparece em
// "Resumed:" dentro da seção dela, e a linha global "ResumedActivity:" não pode virar a tela 0.
func TestParseWatchAndroid16(t *testing.T) {
	out := `Display #42 (activities from top to bottom):
    Resumed: ActivityRecord{43933835 u44 com.instagram.android/com.instagram.mainactivity.InstagramMainActivity t79}
Display #0 (activities from top to bottom):
    topResumedActivity=ActivityRecord{248951963 u0 cloud.real.host/.SplashActivity t78}
    Resumed: ActivityRecord{248951963 u0 cloud.real.host/.SplashActivity t78}
  ResumedActivity: ActivityRecord{43933835 u44 com.instagram.android/com.instagram.mainactivity.InstagramMainActivity t79}
mWakefulness=Awake`
	tops, asleep := parseWatch(out)
	if asleep {
		t.Fatal("acordado")
	}
	if got := tops[42]; got.Pkg != "com.instagram.android" || got.User != 44 {
		t.Fatalf("tela virtual = %+v", got)
	}
	if got := tops[0]; got.Pkg != splashPkg || got.User != 0 {
		t.Fatalf("tela física deveria ser a splash, veio %+v", got)
	}
}

func TestPolicyPrice(t *testing.T) {
	for price, ok := range map[int]bool{0: true, 1: true, 2: true, maxPriceCents: true, -1: false, maxPriceCents + 1: false} {
		p := HostPolicy{PriceCentsPerMinute: price}
		if err := p.Validate(); (err == nil) != ok {
			t.Errorf("preço %d: erro %v, esperado ok=%v", price, err, ok)
		}
	}
}
