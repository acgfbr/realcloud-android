package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Política do host: o dono do aparelho escolhe quais apps o locatário pode abrir. Por padrão
// tudo vem bloqueado; quem libera é o host. Tudo sem root, só com o shell do adb:
//   1. o locatário usa uma TELA VIRTUAL (new_display do scrcpy, Android 10+), que só existe no
//      vídeo dele. A tela física mostra a splash da Real Cloud (android/host-splash) com brilho
//      de 40%: o host vê que o aparelho está em uso, não vê o que o locatário faz;
//   2. a tela virtual não tem tela inicial nem barra de status: o painel abre os apps liberados
//      (START_APP do scrcpy). Apps fora da lista são suspensos (cmd package suspend; o que o
//      Android recusa, como Configurações e Play Store, fica só com o vigia);
//   3. um vigia olha o app em primeiro plano NA TELA VIRTUAL a cada 1,5 s e fecha o que não é
//      permitido (um app pode abrir outro por link). Se o aparelho dormir, acorda e reabre a
//      splash: dormindo, a tela virtual quase para de gerar quadros (testado no A06);
//   4. ao encerrar, a tela virtual é destruída com o que estava nela, a splash fecha e os apps
//      são reativados antes da limpeza.
// Limite: protege contra a olhada casual e o uso fora do combinado, não contra quem tem o
// aparelho na mão (pode desplugar, reiniciar ou resetar).

const (
	splashPkg      = "cloud.real.host"
	splashActivity = splashPkg + "/.SplashActivity"
)

type CatalogApp struct {
	Name     string `json:"name"`
	Package  string `json:"package"`
	Category string `json:"category"`
}

// SocialCatalog: apps que o host pode liberar com um clique no painel.
// Fora do catálogo o host pode liberar qualquer pacote instalado: quem decide é ele.
var SocialCatalog = []CatalogApp{
	{"TikTok", "com.zhiliaoapp.musically", "rede social"},
	{"TikTok Lite", "com.zhiliaoapp.musically.go", "rede social"},
	{"Instagram", "com.instagram.android", "rede social"},
	{"Threads", "com.instagram.barcelona", "rede social"},
	{"Facebook", "com.facebook.katana", "rede social"},
	{"YouTube", "com.google.android.youtube", "rede social"},
	{"Kwai", "com.kwai.video", "rede social"},
	{"X", "com.twitter.android", "rede social"},
	{"Pinterest", "com.pinterest", "rede social"},
	{"LinkedIn", "com.linkedin.android", "rede social"},
	{"Snapchat", "com.snapchat.android", "rede social"},
	{"Reddit", "com.reddit.frontpage", "rede social"},
	{"Twitch", "tv.twitch.android.app", "rede social"},
	{"CapCut", "com.lemon.lvoverseas", "criação"},
	{"Canva", "com.canva.editor", "criação"},
	{"Meta Business Suite", "com.facebook.pages.app", "gestão"},
	{"TikTok Studio", "com.ss.android.tt.creator", "gestão"},
}

// Telas de sistema que o vigia nunca fecha e que nunca são suspensas: launcher, seletor de
// arquivos e fotos (para postar), login do Google, permissões e folha de compartilhamento.
var systemPassThrough = map[string]bool{
	splashPkg:                                   true,
	"android":                                   true,
	"com.android.systemui":                      true,
	"com.google.android.gms":                    true,
	"com.android.permissioncontroller":          true,
	"com.google.android.permissioncontroller":   true,
	"com.android.documentsui":                   true,
	"com.google.android.documentsui":            true,
	"com.android.providers.media.module":        true,
	"com.google.android.providers.media.module": true,
	"com.android.intentresolver":                true,
	"com.google.android.webview":                true,
	"com.android.chrome.customtabs":             true,
}

type HostPolicy struct {
	AllowedApps   []string `json:"allowedApps"`          // pacotes que o locatário pode abrir
	BlockInstalls bool     `json:"blockInstalls"`        // recusa APK pelo painel
	Brightness    float64  `json:"brightness,omitempty"` // brilho da splash, 0..1 (padrão 0,4)
	// preço que o host cobra por minuto deste celular, em centavos (0 = padrão da plataforma).
	// Vale para as sessões que começarem depois; a sessão aberta mantém o preço do início.
	PriceCentsPerMinute int    `json:"priceCentsPerMinute,omitempty"`
	UpdatedAt           string `json:"updatedAt,omitempty"`
}

// maxPriceCents: teto do preço por minuto (em centavos), contra erro de digitação do host.
const maxPriceCents = 1000

func (p *HostPolicy) Validate() error {
	seen := map[string]bool{}
	for _, pkg := range p.AllowedApps {
		if !packageRe.MatchString(pkg) {
			return fmt.Errorf("pacote inválido %q", pkg)
		}
		if seen[pkg] {
			return fmt.Errorf("pacote repetido %q", pkg)
		}
		seen[pkg] = true
	}
	if p.Brightness < 0 || p.Brightness > 1 {
		return fmt.Errorf("brilho entre 0 e 1")
	}
	if p.PriceCentsPerMinute < 0 || p.PriceCentsPerMinute > maxPriceCents {
		return fmt.Errorf("preço por minuto entre 1 e %d centavos (0 = padrão da plataforma)", maxPriceCents)
	}
	return nil
}

func (p *HostPolicy) brightness() float64 {
	if p.Brightness == 0 {
		return 0.4
	}
	return p.Brightness
}

func (p *HostPolicy) allowed(pkg, launcher string) bool {
	if pkg == "" || pkg == launcher || systemPassThrough[pkg] {
		return true
	}
	for _, a := range p.AllowedApps {
		if a == pkg {
			return true
		}
	}
	return false
}

// toRestrict: apps de tela inicial que ficam suspensos durante a sessão.
func toRestrict(launchable []string, p *HostPolicy, launcher string) []string {
	var out []string
	for _, pkg := range launchable {
		if !p.allowed(pkg, launcher) {
			out = append(out, pkg)
		}
	}
	return out
}

/* ---------- leitura da saída dos comandos ---------- */

var componentRe = regexp.MustCompile(`^\s*([A-Za-z][\w]*(?:\.[\w]+)+)/[\w.$]+\s*$`)

// parseComponents lê a saída de `cmd package query-activities --brief` / `resolve-activity --brief`.
func parseComponents(out string) []string {
	seen := map[string]bool{}
	var pkgs []string
	for _, l := range strings.Split(out, "\n") {
		m := componentRe.FindStringSubmatch(l)
		if m == nil || seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		pkgs = append(pkgs, m[1])
	}
	sort.Strings(pkgs)
	return pkgs
}

var (
	displayHdrRe = regexp.MustCompile(`^Display #(\d+)`)
	// Android até 15: topResumedActivity= / mResumedActivity: dentro da seção de cada tela.
	// Android 16: "Resumed: ActivityRecord{…}" dentro da seção; a linha global "ResumedActivity:"
	// (sem a seção da tela certa) fica de fora de propósito.
	topRe  = regexp.MustCompile(`(?:topResumedActivity=|mResumedActivity: |\bResumed: )ActivityRecord\{\S+ u(\d+) ([A-Za-z][\w]*(?:\.[\w]+)+)/([^\s}]+)`)
	wakeRe = regexp.MustCompile(`mWakefulness=(\w+)`)
)

// Top: atividade na frente de uma tela (usuário Android, pacote, classe).
type Top struct {
	User int
	Pkg  string
	Cls  string
}

// customTab: aba do Chrome aberta por dentro de um app (fluxos de login). Não é o navegador livre.
func (t Top) customTab() bool {
	return t.Pkg == "com.android.chrome" && strings.Contains(strings.ToLower(t.Cls), "customtab")
}

// parseWatch lê a saída de watchCmd: o app do topo de cada tela e se o aparelho está dormindo.
func parseWatch(out string) (tops map[int]Top, asleep bool) {
	tops = map[int]Top{}
	cur := -1
	for _, l := range strings.Split(out, "\n") {
		if m := displayHdrRe.FindStringSubmatch(l); m != nil {
			fmt.Sscan(m[1], &cur)
			continue
		}
		if m := topRe.FindStringSubmatch(l); m != nil && cur >= 0 {
			if _, seen := tops[cur]; !seen {
				u := 0
				fmt.Sscan(m[1], &u)
				tops[cur] = Top{User: u, Pkg: m[2], Cls: m[3]}
			}
		}
	}
	if m := wakeRe.FindStringSubmatch(out); m != nil {
		asleep = m[1] == "Asleep" || m[1] == "Dozing"
	}
	return tops, asleep
}

/* ---------- aplicação no aparelho ---------- */

const (
	watchCmd      = "dumpsys activity activities 2>/dev/null | grep -E '^Display #|topResumedActivity=|mResumedActivity: | Resumed: '; dumpsys power 2>/dev/null | grep -m1 mWakefulness="
	launchableCmd = "cmd package query-activities --brief -a android.intent.action.MAIN -c android.intent.category.LAUNCHER"
	homeCmd       = "cmd package resolve-activity --brief -a android.intent.action.MAIN -c android.intent.category.HOME"
)

// Policy devolve a política do aparelho (nil = sem restrição).
func (r *Registry) Policy(serial string) *HostPolicy {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.policies[serial]; ok {
		return p
	}
	p, _ := r.store.LoadPolicy(serial)
	r.policies[serial] = p
	return p
}

func (r *Registry) SetPolicy(serial string, p *HostPolicy) error {
	if p != nil {
		if err := p.Validate(); err != nil {
			return err
		}
		p.UpdatedAt = time.Now().Format(time.RFC3339)
	}
	if err := r.store.SavePolicy(serial, p); err != nil {
		return err
	}
	r.mu.Lock()
	r.policies[serial] = p
	r.mu.Unlock()
	r.store.Audit("policy_set", serial, map[string]any{"policy": p})
	return nil
}

func (r *Registry) launcher(ctx context.Context, serial string) string {
	out, _ := r.adb.Shell(ctx, serial, homeCmd, 10*time.Second)
	pkgs := parseComponents(out)
	if len(pkgs) == 1 {
		return pkgs[0]
	}
	return ""
}

// LaunchableApps lista os apps de tela inicial instalados (para o host escolher no painel).
func (r *Registry) LaunchableApps(ctx context.Context, serial string) ([]string, error) {
	out, err := r.adb.Shell(ctx, serial, launchableCmd, 15*time.Second)
	if err != nil {
		return nil, err
	}
	return parseComponents(out), nil
}

// wantsVirtual: o stream usa tela virtual quando é aparelho de host em sessão (fora do modo
// depuração, que espelha a tela física).
func (r *Registry) wantsVirtual(serial string) bool {
	d, ok := r.Get(serial)
	if !ok {
		return false
	}
	prewarm := false
	r.with(serial, func(dd *Device) { prewarm = dd.prewarm })
	return d.Session != nil && !d.Session.Debug && r.Policy(serial) != nil || d.Session == nil && prewarm
}

// wantsAudio: som só na sessão do locatário (o preparo do perfil não tira o som do host).
func (r *Registry) wantsAudio(serial string) bool {
	d, ok := r.Get(serial)
	return ok && d.Session != nil
}

/* ---------- modo depuração ---------- */

// Debug diz se o aparelho está em modo depuração.
func (r *Registry) Debug(serial string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.debug[serial]
}

// SetDebug liga ou desliga o modo depuração. É para o dono usar os próprios celulares: a sessão
// espelha a tela física (o que aparece no celular aparece no navegador e vice-versa), sem splash,
// sem perfil de trabalho e sem limpeza no fim. A política do host fica guardada e volta ao
// desligar. Na plataforma, só a conta dona do aparelho pode ligar e abrir sessão neste modo.
func (r *Registry) SetDebug(serial string, on bool) error {
	d, ok := r.Get(serial)
	if !ok {
		return ErrNotFound
	}
	if d.Session != nil || d.cleaning {
		return fmt.Errorf("%w: o modo depuração muda só sem sessão nem limpeza", ErrBusy)
	}
	if err := r.store.SaveDebug(serial, on); err != nil {
		return err
	}
	r.mu.Lock()
	if on {
		r.debug[serial] = true
	} else {
		delete(r.debug, serial)
	}
	r.mu.Unlock()
	r.store.Audit("debug_mode", serial, map[string]any{"on": on})
	log.Printf("%s: modo depuração %s", serial, map[bool]string{true: "LIGADO (sem privacidade)", false: "desligado"}[on])
	return nil
}

// applyPolicy suspende os apps fora da lista. Grava o que vai mexer antes de mexer, para
// conseguir desfazer mesmo se o agente cair no meio da sessão.
func (r *Registry) applyPolicy(ctx context.Context, serial, sessionID string, since int64, p *HostPolicy) (launcher string, err error) {
	launcher = r.launcher(ctx, serial)
	apps, err := r.LaunchableApps(ctx, serial)
	if err != nil {
		return launcher, err
	}
	targets := toRestrict(apps, p, launcher)
	if err := r.store.SaveRestricted(serial, targets); err != nil {
		return launcher, err
	}
	owner, err := r.isOwner(ctx, serial)
	if err != nil {
		return launcher, err
	}
	if owner {
		// administrador do aparelho: o próprio app pausa os apps do host (e consegue reativar
		// sozinho se o agente sumir) e arma o interruptor de segurança
		res, err := r.hostCmd(ctx, serial, "SESSION_START", fmt.Sprintf("--es session %s --es renter %s --es suspend %s --el timeout %d --el since %d",
			shellQuote(sessionID), shellQuote(strings.Join(p.AllowedApps, ",")+","), shellQuote(strings.Join(targets, ",")+","), r.cfg.WipeAfter.Milliseconds(), since))
		if err != nil {
			return launcher, err
		}
		failed := strings.TrimPrefix(strings.Fields(res + " ")[0], "failed=")
		r.store.Audit("policy_applied", serial, map[string]any{"session": sessionID, "via": "device_owner", "suspended": len(targets), "watchOnly": failed, "wipeAfter": r.cfg.WipeAfter.String()})
		log.Printf("%s: política aplicada pelo administrador (%d apps, só pelo vigia: %s; apaga após %s sem sinal)", serial, len(targets), failed, r.cfg.WipeAfter)
		return launcher, nil
	}
	if len(targets) == 0 {
		return launcher, nil
	}
	// Sem disable-user de propósito: o Android recusa suspender Configurações, discador e
	// loja (testado no A06, Android 16), e desativá-los no aparelho do host é arriscado.
	script := "for p in " + strings.Join(targets, " ") + `; do
  if cmd package suspend --user 0 "$p" 2>&1 | grep -q 'suspended state: true'; then echo "S $p"; else echo "F $p"; fi
done`
	out, err := r.adb.Shell(ctx, serial, script, 2*time.Minute)
	if err != nil {
		return launcher, err
	}
	var suspended, failed []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		switch f[0] {
		case "S":
			suspended = append(suspended, f[1])
		case "F":
			failed = append(failed, f[1])
		}
	}
	r.store.Audit("policy_applied", serial, map[string]any{"session": sessionID, "suspended": suspended, "watchOnly": failed})
	log.Printf("%s: política aplicada (%d suspensos, %d só pelo vigia)", serial, len(suspended), len(failed))
	return launcher, nil
}

var versionCodeRe = regexp.MustCompile(`versionCode=(\d+)`)

// ensureSplash instala o app da Real Cloud se faltar ou se estiver numa versão antiga.
func (r *Registry) ensureSplash(ctx context.Context, serial string) error {
	out, _ := r.adb.Shell(ctx, serial, "dumpsys package "+splashPkg+" | grep -m1 versionCode=", 10*time.Second)
	if m := versionCodeRe.FindStringSubmatch(out); m != nil {
		if v, _ := strconv.Atoi(m[1]); v >= hostAPKVersion {
			return nil
		}
	}
	apk := r.cfg.HostAPK // só para testar um APK fora do agente; o normal é o embutido (hostapk.go)
	if apk == "" {
		p, err := hostAPKFile(r.cfg.StateDir)
		if err != nil {
			return fmt.Errorf("app do celular embutido: %w", err)
		}
		apk = p
	}
	if _, err := r.adb.Run(ctx, serial, 2*time.Minute, "install", "-r", apk); err != nil {
		return err
	}
	r.store.Audit("splash_installed", serial, nil)
	return nil
}

func (r *Registry) showSplash(ctx context.Context, serial string, since int64, p *HostPolicy) {
	guard := false // perfil de trabalho pelo cabo: a splash avisa (vermelho) quando o cabo sai
	r.with(serial, func(d *Device) { guard = d.profileUser > 0 && d.USB != "" })
	cmd := fmt.Sprintf("input keyevent KEYCODE_WAKEUP; am start --user 0 --display 0 -n %s --el since %d --ef brightness %.2f --ez usbGuard %t", splashActivity, since, p.brightness(), guard)
	if _, err := r.adb.Shell(ctx, serial, cmd, 10*time.Second); err != nil {
		log.Printf("%s: splash: %v", serial, err)
	}
}

// liftPolicy desfaz tudo: fecha a splash e reativa os apps suspensos. Chamado na limpeza e ao
// abrir sessão (sobra de queda do agente). Erro aqui manda o aparelho para quarentena: o host
// recebe o aparelho de volta como entregou.
func (r *Registry) liftPolicy(ctx context.Context, serial string) error {
	if err := r.removeProfiles(ctx, serial); err != nil {
		return err
	}
	owner, err := r.isOwner(ctx, serial)
	if err != nil {
		return err
	}
	if owner {
		if _, err := r.hostCmd(ctx, serial, "SESSION_END", ""); err != nil {
			return err
		}
	}
	if _, err := r.adb.Shell(ctx, serial, "am force-stop "+splashPkg, 10*time.Second); err != nil {
		return err
	}
	pkgs, err := r.store.LoadRestricted(serial)
	if err != nil || len(pkgs) == 0 {
		return nil
	}
	script := "for p in " + strings.Join(pkgs, " ") + `; do
  cmd package unsuspend --user 0 "$p" >/dev/null 2>&1
  if dumpsys package "$p" 2>/dev/null | grep -q 'suspended=true'; then echo "F $p"; fi
done; true`
	out, err := r.adb.Shell(ctx, serial, script, 2*time.Minute)
	if err != nil {
		return err
	}
	if strings.Contains(out, "F ") {
		return fmt.Errorf("apps continuam suspensos: %s", strings.TrimSpace(out))
	}
	r.store.SaveRestricted(serial, nil)
	r.store.Audit("policy_lifted", serial, map[string]any{"packages": len(pkgs)})
	return nil
}

// Activity: o que o locatário está usando agora (painel e auditoria). Só nomes de apps e horários:
// nada de conteúdo da tela nem do que é digitado.
type Activity struct {
	Foreground *CatalogApp  `json:"foreground,omitempty"` // app na frente da tela virtual
	Running    []CatalogApp `json:"running"`              // apps liberados com processo vivo
	UpdatedAt  int64        `json:"updatedAt"`
}

const psCmd = "ps -A -o USER,NAME"

// topAllowed: o que pode ficar na tela virtual do locatário. No perfil de trabalho, só apps do
// próprio perfil (liberados pelo host, telas de sistema como login do Google e abas de login do
// Chrome); um app do host (usuário 0) ali mostraria dados do host e é fechado.
func topAllowed(t Top, p *HostPolicy, launcher string, user int) bool {
	if t.Pkg == "" || t.Pkg == "android" || t.Pkg == "com.android.systemui" {
		return true
	}
	if user > 0 && t.User != user {
		return false
	}
	return p.allowed(t.Pkg, launcher) || t.customTab()
}

// runningApps cruza a lista de processos com os apps liberados (inclui processos tipo pkg:push).
// user > 0: só processos do perfil de trabalho (u10_a271...); 0: do usuário principal.
func runningApps(ps string, p *HostPolicy, user int) []CatalogApp {
	alive := map[string]bool{}
	prefix := fmt.Sprintf("u%d_", user)
	for _, l := range strings.Split(ps, "\n") {
		f := strings.Fields(l)
		if len(f) != 2 || !strings.HasPrefix(f[0], prefix) {
			continue
		}
		name := f[1]
		if i := strings.IndexByte(name, ':'); i > 0 {
			name = name[:i]
		}
		alive[name] = true
	}
	out := []CatalogApp{}
	for _, pkg := range p.AllowedApps {
		if alive[pkg] {
			out = append(out, CatalogApp{Name: appName(pkg), Package: pkg})
		}
	}
	return out
}

// appName: nome amigável do catálogo, ou o pacote.
func appName(pkg string) string {
	for _, c := range SocialCatalog {
		if c.Package == pkg {
			return c.Name
		}
	}
	if n, ok := appLabels.Load(pkg); ok {
		return n.(string) // nome que o Android deu (apps instalados pelo host, catalog.go)
	}
	return pkg
}

// watch fecha o que não é permitido na tela virtual e mantém o aparelho acordado com a splash.
func (r *Registry) watch(ctx context.Context, serial, sessionID string, since int64, p *HostPolicy, launcher string) {
	tick := time.NewTicker(1500 * time.Millisecond)
	defer tick.Stop()
	lastBlocked, fg := "", ""
	owner, _ := r.isOwner(ctx, serial) // só decide como o vigia age; o perfil de trabalho não depende disso
	user, pin := 0, ""
	r.with(serial, func(d *Device) { user, pin = d.profileUser, d.profilePIN })
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		noPing := false
		r.with(serial, func(d *Device) { noPing = d.noPing })
		if user > 0 && n%4 == 0 && !noPing { // sinal de vida para o app do perfil (~6 s)
			res, err := r.hostCmdUser(ctx, serial, user, "PING", "")
			if err == nil && strings.HasPrefix(res, "inactive") || err != nil && !r.profileExists(ctx, serial, user) {
				log.Printf("%s: o perfil do locatário já foi apagado no aparelho (interruptor de segurança)", serial)
				go r.endSession(serial, sessionID, "device_wiped")
				return
			}
			if n%8 == 0 { // perfil travou (o Android trava junto com a tela): destrava com a senha da sessão
				if out, _ := r.adb.Shell(ctx, serial, fmt.Sprintf("am get-started-user-state %d", user), 5*time.Second); strings.Contains(out, "RUNNING_LOCKED") {
					r.unlockProfile(ctx, serial, user, pin)
				}
			}
		}
		if owner && n%4 == 0 { // sinal de vida para o interruptor de segurança (~6 s)
			if res, err := r.hostCmd(ctx, serial, "PING", ""); err == nil && strings.HasPrefix(res, "inactive") {
				log.Printf("%s: o aparelho já apagou a sessão (interruptor de segurança)", serial)
				go r.endSession(serial, sessionID, "device_wiped")
				return
			}
		}
		out, err := r.adb.Shell(ctx, serial, watchCmd, 5*time.Second)
		if err != nil {
			continue
		}
		tops, asleep := parseWatch(out)
		if t := tops[0]; user > 0 && t.User == user {
			// app do locatário na tela física (o host veria): fecha e devolve a splash
			r.adb.Shell(ctx, serial, fmt.Sprintf("am force-stop --user %d %s", user, shellQuote(t.Pkg)), 10*time.Second)
			r.store.Audit("physical_screen_block", serial, map[string]any{"session": sessionID, "package": t.Pkg, "app": appName(t.Pkg)})
			log.Printf("%s: %s do perfil apareceu na tela física; fechado", serial, t.Pkg)
			asleep = true
		}
		if asleep {
			r.showSplash(ctx, serial, since, p) // acorda e põe a splash na frente
		}
		if n%4 == 2 { // apps do locatário em execução (~6 s)
			if ps, err := r.adb.Shell(ctx, serial, psCmd, 5*time.Second); err == nil {
				act := &Activity{Running: runningApps(ps, p, user), UpdatedAt: time.Now().UnixMilli()}
				if fg != "" {
					act.Foreground = &CatalogApp{Name: appName(fg), Package: fg}
				}
				r.with(serial, func(d *Device) { d.Activity = act })
			}
		}
		st := r.streams.Get(serial)
		if st == nil {
			continue // ninguém olhando: a tela virtual não existe
		}
		virtual, id := st.Display()
		if !virtual || id == 0 {
			continue
		}
		top := tops[id]
		pkg := top.Pkg
		if !topAllowed(top, p, launcher, user) && !(user > 0 && top.User == user && r.sessionApp(serial, pkg)) {
			r.adb.Shell(ctx, serial, fmt.Sprintf("am force-stop --user %d %s", top.User, shellQuote(pkg)), 10*time.Second)
			if pkg != lastBlocked {
				r.store.Audit("policy_block", serial, map[string]any{"session": sessionID, "package": pkg})
				log.Printf("%s: %s fora da política, fechado", serial, pkg)
			}
			st.broadcast(Msg{Text: jsonMsg(map[string]string{"type": "blocked", "package": pkg})})
			lastBlocked = pkg
			continue
		}
		lastBlocked = ""
		if pkg != "" && !systemPassThrough[pkg] && pkg != launcher {
			r.with(serial, func(d *Device) {
				d.lastApp = pkg
				if d.Activity != nil {
					a := *d.Activity
					a.Foreground = &CatalogApp{Name: appName(pkg), Package: pkg}
					d.Activity = &a
				}
			})
			if pkg != fg {
				r.store.Audit("app_foreground", serial, map[string]any{"session": sessionID, "package": pkg, "app": appName(pkg)})
				var opened []string
				r.with(serial, func(d *Device) {
					if !slices.Contains(d.openedApps, pkg) {
						d.openedApps = append(d.openedApps, pkg)
					}
					opened = slices.Clone(d.openedApps)
				})
				st.broadcast(Msg{Text: openedMsg(opened, pkg)})
			}
			fg = pkg
		}
	}
}

// onStreamReady abre um app na tela virtual assim que o vídeo conecta (sem app, ela não gera
// quadro nenhum): o último que o locatário usou ou o primeiro liberado.
func (r *Registry) onStreamReady(serial string, st *Stream) {
	if virtual, _ := st.Display(); !virtual {
		return
	}
	p := r.Policy(serial)
	d, ok := r.Get(serial)
	if p == nil || !ok || d.Session == nil {
		return
	}
	pkg := ""
	r.with(serial, func(dd *Device) { pkg = dd.lastApp })
	if pkg == "" { // começo da sessão: o locatário escolhe entre os apps liberados pelo host
		st.broadcast(Msg{Text: jsonMsg(map[string]string{"type": "picker"})})
		return
	}
	if err := r.launchApp(context.Background(), serial, st, pkg); err != nil {
		log.Printf("%s: abrir %s: %v", serial, pkg, err)
	}
}

// startPolicy roda no Reserve. Sem política = aparelho próprio da frota, nada muda.
func (r *Registry) startPolicy(serial, sessionID string, since int64) error {
	p := r.Policy(serial)
	if p == nil {
		return nil
	}
	if d, ok := r.Get(serial); ok && d.Health != nil && d.Health.SDK > 0 && d.Health.SDK < 29 {
		return fmt.Errorf("aparelho de host precisa de Android 10 ou mais novo (tela virtual)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	r.waitWarm(serial)                                // a limpeza abaixo não pode apagar o perfil que está sendo preparado
	if err := r.liftPolicy(ctx, serial); err != nil { // sobra de sessão anterior
		return err
	}
	if err := r.ensureSplash(ctx, serial); err != nil {
		log.Printf("%s: splash indisponível: %v", serial, err) // a privacidade vem da tela virtual
	}
	go r.fetchIcons(context.Background(), serial, p.AllowedApps)
	var launcher string
	ok, why, err := r.profileCapable(ctx, serial)
	if err != nil {
		return err // sem confirmação, nada de modelo antigo: a sessão falha e o celular é limpo depois
	}
	if ok {
		if _, err := r.startProfile(ctx, serial, sessionID, since, p); err != nil {
			return err
		}
	} else {
		log.Printf("%s: sem perfil de trabalho (%s): modelo antigo", serial, why)
		l, err := r.applyPolicy(ctx, serial, sessionID, since, p)
		if err != nil {
			return err
		}
		launcher = l
	}
	r.showSplash(ctx, serial, since, p)
	wctx, wcancel := context.WithCancel(context.Background())
	ok = r.with(serial, func(d *Device) {
		if d.Session != nil && d.Session.ID == sessionID {
			d.stopWatch = wcancel
			d.lastApp, d.openedApps = "", nil
		}
	})
	if !ok {
		wcancel()
		return ErrNotFound
	}
	r.streams.Restart(serial) // quem estava vendo a tela principal reconecta já na tela virtual
	go r.watch(wctx, serial, sessionID, since, p, launcher)
	return nil
}

/* ---------- administrador do aparelho (Device Owner) ---------- */

var broadcastDataRe = regexp.MustCompile(`data="([^"]*)"`)

// hostCmd manda um comando ao app da Real Cloud e devolve a resposta (data do broadcast).
func (r *Registry) hostCmd(ctx context.Context, serial, action, extras string) (string, error) {
	return r.hostCmdT(ctx, serial, action, extras, 20*time.Second)
}

func (r *Registry) hostCmdT(ctx context.Context, serial, action, extras string, timeout time.Duration) (string, error) {
	out, err := r.adb.Shell(ctx, serial, "am broadcast -n "+splashPkg+"/.ControlReceiver -a "+splashPkg+"."+action+" "+extras, timeout)
	if err != nil {
		return "", err
	}
	m := broadcastDataRe.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("%s: app da Real Cloud não respondeu: %s", action, strings.TrimSpace(out))
	}
	return m[1], nil
}

// isOwner: o app é administrador do aparelho inteiro (modelo antigo). Dono de perfil de
// trabalho ("ProfileOwner") não conta.
func (r *Registry) isOwner(ctx context.Context, serial string) (bool, error) {
	out, err := r.adb.Shell(ctx, serial, "dpm list-owners", 10*time.Second)
	if err != nil {
		return false, fmt.Errorf("consultar administrador do aparelho: %s", humanizeAdbError(err))
	}
	return isDeviceOwnerLine(out), nil
}

func isDeviceOwnerLine(out string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, splashPkg+"/") && strings.Contains(l, "DeviceOwner") {
			return true
		}
	}
	return false
}

// Enroll instala o app e o torna administrador do aparelho. O Android só aceita em aparelho sem
// nenhuma conta (recém-resetado): é a etapa de cadastro do host.
func (r *Registry) Enroll(ctx context.Context, serial string) (string, error) {
	if err := r.ensureSplash(ctx, serial); err != nil {
		return "", err
	}
	owner, err := r.isOwner(ctx, serial)
	if err != nil {
		return "", err
	}
	if owner {
		return "já é administrador", nil
	}
	out, err := r.adb.Shell(ctx, serial, "dpm set-device-owner "+splashPkg+"/.AdminReceiver", 30*time.Second)
	if err != nil || !strings.Contains(out, "Success") {
		return strings.TrimSpace(out), fmt.Errorf("não deu para tornar administrador (o aparelho precisa estar sem contas): %s %v", strings.TrimSpace(out), err)
	}
	r.store.Audit("enrolled", serial, nil)
	return strings.TrimSpace(out), nil
}

// Unenroll tira o administrador e desinstala o app (o host sai do programa). Sem o modo de teste no
// APK, este é o único jeito além do reset de fábrica: o host não desarma o interruptor pelo adb.
func (r *Registry) Unenroll(ctx context.Context, serial string) error {
	owner, err := r.isOwner(ctx, serial)
	if err != nil {
		return err
	}
	if owner {
		res, err := r.hostCmd(ctx, serial, "UNENROLL", "")
		if err != nil {
			return err
		}
		if !strings.HasPrefix(res, "ok") {
			return fmt.Errorf("o app recusou o descadastro: %s", res)
		}
	}
	// o Android libera a desinstalação alguns instantes depois de remover o administrador
	var out string
	for i := 0; i < 10; i++ {
		out, _ = r.adb.Shell(ctx, serial, "pm uninstall "+splashPkg, 30*time.Second)
		if strings.Contains(out, "Success") {
			break
		}
		time.Sleep(time.Second)
	}
	if !strings.Contains(out, "Success") {
		return fmt.Errorf("desinstalar o app: %s", strings.TrimSpace(out))
	}
	r.store.Audit("unenrolled", serial, nil)
	return nil
}
