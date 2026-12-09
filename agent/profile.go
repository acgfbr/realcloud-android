package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

/*
Modelo perfil de trabalho (P0.1). Cada sessão ganha um perfil de trabalho novo no celular do host,
com o nosso app como dono só do perfil. Os apps liberados pelo host são ativados dentro do perfil
(mesmo APK, dados separados), o locatário pode entrar com a conta Google dele e, no fim, o perfil
inteiro é apagado em ~0,5 s (apps, logins, contas, arquivos).

O interruptor de segurança roda no app do perfil: sem sinal do agente, cabo solto (20 s) ou
reinício, ele apaga o perfil sozinho. A splash continua do lado do host (usuário 0).
*/

const profileName = "realcloud"

var (
	createdUserRe = regexp.MustCompile(`created user id (\d+)`)
	userLineRe    = regexp.MustCompile(`UserInfo\{(\d+):([^:]*):([0-9a-fA-F]+)\}`)
)

// profileCapable: o celular aceita perfil de trabalho e não está no modelo antigo (administrador
// do aparelho inteiro bloqueia criar perfil).
//
// Erro do adb (cabo caiu, celular reiniciando) volta como err, NUNCA como "não aceita": cair no
// modelo antigo por engano limparia apps do usuário do host e abriria a sessão nele (aconteceu
// por pouco em 08/12/2026: o USB caiu no meio de uma sessão e a resposta vazia virou "sem perfil").
func (r *Registry) profileCapable(ctx context.Context, serial string) (bool, string, error) {
	out, err := r.adb.Shell(ctx, serial, "pm has-feature android.software.managed_users", 10*time.Second)
	if err != nil {
		return false, "", fmt.Errorf("consultar perfil de trabalho: %s", humanizeAdbError(err))
	}
	switch strings.TrimSpace(out) {
	case "true":
	case "false":
		return false, "o celular não tem perfil de trabalho (Android Go?)", nil
	default:
		return false, "", fmt.Errorf("consultar perfil de trabalho: resposta inesperada %q", strings.TrimSpace(out))
	}
	owner, err := r.isOwner(ctx, serial)
	if err != nil {
		return false, "", err
	}
	if owner {
		return false, "o app da Real Cloud é administrador do aparelho (modelo antigo)", nil
	}
	return true, "", nil
}

type androidUser struct {
	ID   int
	Name string
}

func parseUsers(out string) []androidUser {
	var us []androidUser
	for _, m := range userLineRe.FindAllStringSubmatch(out, -1) {
		id, _ := strconv.Atoi(m[1])
		us = append(us, androidUser{ID: id, Name: m[2]})
	}
	return us
}

// removeProfiles apaga os perfis da Real Cloud que sobraram (sessão anterior, queda do agente),
// menos o pré-aquecido. Outros perfis (trabalho do host, Pasta Segura) nunca são tocados.
func (r *Registry) removeProfiles(ctx context.Context, serial string) error {
	out, err := r.adb.Shell(ctx, serial, "pm list users", 10*time.Second)
	if err != nil {
		return err
	}
	warm := 0
	r.with(serial, func(d *Device) { warm = d.warmProfile })
	for _, u := range parseUsers(out) {
		if u.ID == 0 || u.Name != profileName || u.ID == warm {
			continue
		}
		if err := r.removeProfile(ctx, serial, u.ID); err != nil {
			return err
		}
	}
	return nil
}

// removeProfile apaga um perfil e só volta quando ele saiu mesmo da lista de usuários: no A06 a
// remoção às vezes falha ou demora (achado pelo smoke test: um perfil "apagado" continuava lá e a
// limpeza mandava o celular para a quarentena). Tenta de novo por até ~40 s.
func (r *Registry) removeProfile(ctx context.Context, serial string, user int) error {
	var last string
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
		if out, err := r.adb.Shell(ctx, serial, "pm list users", 10*time.Second); err == nil {
			gone := true
			for _, u := range parseUsers(out) {
				if u.ID == user {
					gone = false
				}
			}
			if gone {
				if attempt > 0 {
					r.store.Audit("profile_removed", serial, map[string]any{"user": user, "attempts": attempt})
					log.Printf("%s: perfil %d apagado", serial, user)
					r.pruneMediaRecovery(ctx, serial)
				}
				return nil
			}
		}
		res, err := r.adb.Shell(ctx, serial, fmt.Sprintf("pm remove-user %d", user), 30*time.Second)
		last = strings.TrimSpace(res)
		if err != nil {
			last += " " + err.Error()
		}
	}
	return fmt.Errorf("apagar o perfil %d: continua no celular depois de várias tentativas (%s)", user, last)
}

func randomPIN() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1e8))
	return fmt.Sprintf("%08d", n.Int64())
}

// profileKeep: apps com ícone que ficam no perfil além dos liberados pelo host (seletor de
// arquivos para postar). O resto dos apps com ícone sai do perfil antes de ele ligar: no A06 o
// perfil nascia com 358 apps e o celular ficava sem memória na primeira configuração.
var profileKeep = map[string]bool{
	splashPkg:                        true,
	"com.google.android.documentsui": true,
	"com.android.documentsui":        true,
}

// profileHeavy: serviços sem ícone que pesam e não servem ao locatário.
var profileHeavy = []string{
	"com.android.vending",                // Play Store (atualizações em segundo plano)
	"com.osp.app.signin",                 // conta Samsung
	"com.google.android.as",              // Android System Intelligence
	"com.samsung.android.app.contacts",   // contatos da Samsung
	"com.google.android.apps.bard",       // Gemini
	"com.google.android.apps.maps",       // Maps
	"com.google.android.youtube",         // YouTube
	"com.microsoft.skydrive",             // OneDrive
	"com.sidia.suframa.notification",     // aviso da Samsung que abre sozinho na tela física
	"com.google.android.apps.restore",    // "restaurar backup", abre sozinho depois do login Google
	"com.google.android.setupwizard",     // configuração inicial do Google
	"com.sec.android.app.SecSetupWizard", // configuração inicial da Samsung
}

// createProfile cria um perfil enxuto com o nosso app como dono e liga ele.
func (r *Registry) createProfile(ctx context.Context, serial string, allowed []string) (int, error) {
	out, _ := r.adb.Shell(ctx, serial, "pm list users", 10*time.Second)
	for _, u := range parseUsers(out) {
		if u.ID != 0 && u.Name != profileName {
			return 0, fmt.Errorf("o celular já tem outro perfil (%q, usuário %d): só cabe um perfil de trabalho por aparelho", u.Name, u.ID)
		}
	}
	// Logo depois de apagar um perfil o Android ainda termina a remoção em segundo plano e recusa
	// criar outro ("couldn't create User"): tenta de novo por até ~20 s (achado pelo smoke test).
	var err error
	var m []string
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(2500 * time.Millisecond):
			}
		}
		out, err = r.adb.Shell(ctx, serial, "pm create-user --profileOf 0 --managed "+profileName, time.Minute)
		if m = createdUserRe.FindStringSubmatch(out); err == nil && m != nil {
			break
		}
		// o texto do Android pode vir na saída ou no erro do adb
		if msg := out + fmt.Sprint(err); !strings.Contains(msg, "couldn't create User") {
			break
		}
		log.Printf("%s: o Android ainda não liberou criar o perfil (tentativa %d); esperando", serial, attempt+1)
	}
	if err != nil || m == nil {
		return 0, fmt.Errorf("criar o perfil: %s %v", strings.TrimSpace(out), err)
	}
	user, _ := strconv.Atoi(m[1])
	fail := func(step string, out string, err error) (int, error) {
		r.removeProfile(context.Background(), serial, user)
		return 0, fmt.Errorf("%s: %s %v", step, strings.TrimSpace(out), err)
	}
	u := strconv.Itoa(user)
	// enxuga antes de ligar: os apps removidos nunca chegam a rodar no perfil
	keep := map[string]bool{}
	for k := range profileKeep {
		keep[k] = true
	}
	for _, a := range allowed {
		keep[a] = true
	}
	// lista do usuário principal: o perfil recém-criado ainda não responde a consulta por inteiro
	la, _ := r.adb.Shell(ctx, serial, launchableCmd, 30*time.Second)
	var drop []string
	inProfile, _ := r.adb.Shell(ctx, serial, "pm list packages --user "+u, 30*time.Second)
	for _, pkg := range append(parseComponents(la), profileHeavy...) {
		if !keep[pkg] && strings.Contains(inProfile, "package:"+pkg+"\n") {
			drop = append(drop, pkg)
		}
	}
	if len(drop) > 0 {
		r.adb.Shell(ctx, serial, "for p in "+strings.Join(drop, " ")+"; do pm uninstall --user "+u+" $p >/dev/null 2>&1; done; true", 2*time.Minute)
	}
	if out, err := r.adb.Shell(ctx, serial, "pm install-existing --user "+u+" "+splashPkg, time.Minute); err != nil || !strings.Contains(out, "installed") {
		return fail("instalar o app no perfil", out, err)
	}
	if out, err := r.adb.Shell(ctx, serial, "dpm set-profile-owner --user "+u+" "+splashPkg+"/.AdminReceiver", time.Minute); err != nil || !strings.Contains(out, "Success") {
		return fail("dono do perfil", out, err)
	}
	// arquivos da sessão (files.go): o app lista e cria na MediaStore do perfil; acesso a todos os
	// arquivos só neste perfil, que é de quem aluga e some no fim da sessão
	r.adb.Shell(ctx, serial, "appops set --user "+u+" "+splashPkg+" MANAGE_EXTERNAL_STORAGE allow", 20*time.Second)
	if out, err := r.adb.Shell(ctx, serial, "am start-user -w "+u, time.Minute); err != nil || !strings.Contains(out, "Success") {
		return fail("iniciar o perfil", out, err)
	}
	log.Printf("%s: perfil %d criado (%d apps tirados do perfil)", serial, user, len(drop))
	return user, nil
}

// warmThermalMax: com o Android limitando o processador pelo calor (THERMAL_STATUS_MODERATE ou
// mais), não pré-aquece. Pré-aquecer é otimização, e criar um usuário Android com o celular quente
// e sem memória derrubou o framework do A06 (08/12/2026: system_server reiniciou sozinho logo
// depois de um pré-aquecimento). Tenta de novo quando esfriar.
const warmThermalMax = 1

// canWarm: celular livre, sem perfil pronto, sem limpeza nem quarentena, fora da espera de 10 min
// depois de uma tentativa, e frio.
func canWarm(d *Device, now int64) bool {
	hot := d.Health != nil && d.Health.ThermalStatus > warmThermalMax
	return d.Session == nil && !d.warming && d.warmProfile == 0 && !d.cleaning && !d.quarantine && !hot && now-d.warmTried > 10*60*1000
}

// warmUp prepara o perfil da próxima sessão com o celular livre: cria, espera a primeira
// configuração do Google terminar e desliga. A sessão só liga, destrava e instala os apps.
func (r *Registry) warmUp(serial string) {
	p := r.Policy(serial)
	start := false
	r.with(serial, func(d *Device) {
		if canWarm(d, time.Now().UnixMilli()) {
			d.warming, d.warmTried, start = true, time.Now().UnixMilli(), true
		}
	})
	if !start || p == nil {
		r.with(serial, func(d *Device) {
			if start {
				d.warming = false
			}
		})
		return
	}
	defer r.with(serial, func(d *Device) { d.warming = false })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if ok, _, err := r.profileCapable(ctx, serial); !ok || err != nil {
		return
	}
	if err := r.removeProfiles(ctx, serial); err != nil {
		log.Printf("%s: perfil pré-aquecido: %v", serial, err)
		return
	}
	r.pruneMediaRecovery(ctx, serial) // sem isso o perfil novo pode não conseguir salvar mídia (files.go)
	t0 := time.Now()
	user, err := r.createProfile(ctx, serial, p.AllowedApps)
	if err != nil {
		log.Printf("%s: perfil pré-aquecido: %v", serial, err)
		return
	}
	// já pode ser usado; a sessão que chegar agora pega o perfil ligado
	r.with(serial, func(d *Device) { d.warmProfile, d.warming, d.warmTried, d.warmSettled = user, false, 0, false })
	r.store.Audit("profile_warm", serial, map[string]any{"user": user, "seconds": time.Since(t0).Seconds()})
	log.Printf("%s: perfil %d pré-aquecido em %.0fs, esperando a próxima sessão", serial, user, time.Since(t0).Seconds())
	// abre cada app liberado uma vez (1ª abertura num perfil novo leva ~30 s) e deixa a primeira
	// configuração do Google terminar; depois desliga, para não pesar no celular do host
	settle := time.Now()
	r.prewarmApps(ctx, serial, user, p.AllowedApps)
	if rest := 90*time.Second - time.Since(settle); rest > 0 {
		time.Sleep(rest)
	}
	// tira o perfil da prateleira enquanto desliga, para nenhuma sessão pegá-lo no meio
	still := false
	r.with(serial, func(d *Device) {
		if d.warmProfile == user {
			still, d.warmProfile, d.warming = true, 0, true
		}
	})
	if still {
		r.adb.Shell(ctx, serial, fmt.Sprintf("am stop-user -w -f %d", user), time.Minute)
		r.with(serial, func(d *Device) { d.warmProfile, d.warming, d.warmSettled = user, false, true })
		log.Printf("%s: perfil %d desligado até a próxima sessão", serial, user)
	}
}

// startProfile liga o perfil da sessão (o pré-aquecido ou um novo), instala nele os apps
// liberados e arma o interruptor.
// prewarmApps abre cada app liberado uma vez dentro do perfil pré-aquecido, numa tela virtual que
// ninguém vê (o host não percebe nada e o som dele continua). A 1ª abertura de um app num perfil
// novo leva ~30 s (inicialização de primeiro uso); feita aqui, o locatário abre em segundos.
// Para na hora se uma sessão pegar o perfil.
// prewarmWatchMin: tempo mínimo olhando a tela física depois de abrir cada app no preparo.
const prewarmWatchMin = 6 * time.Second

func (r *Registry) prewarmApps(ctx context.Context, serial string, user int, apps []string) {
	still := func() bool {
		ok := false
		r.with(serial, func(d *Device) { ok = d.warmProfile == user && d.Session == nil })
		return ok
	}
	// Android 13 ou mais velho: a tela principal aberta por uma tela de passagem (YouTube) vai para a
	// tela física (visto no Galaxy M62, 09/12/2026). Lá o preparo não abre apps (só cria o perfil).
	leaks := false
	r.with(serial, func(d *Device) { leaks = d.prewarmLeaks || (d.Health != nil && d.Health.SDK > 0 && d.Health.SDK < 34) })
	if len(apps) == 0 || !still() || leaks {
		return
	}
	t0 := time.Now()
	r.with(serial, func(d *Device) { d.prewarm = true })
	defer func() {
		r.with(serial, func(d *Device) { d.prewarm = false })
		if still() {
			r.streams.Restart(serial) // fecha a tela virtual do preparo
		}
	}()
	r.streams.Restart(serial) // quem estava vendo a tela principal (painel) reconecta na virtual
	sub := r.streams.Subscribe(serial)
	defer r.streams.Unsubscribe(serial, sub)
	var frames atomic.Int64
	go func() {
		for m := range sub.C {
			if m.Binary != nil && len(m.Binary) > 0 && m.Binary[0]&wsAudio == 0 {
				frames.Add(1)
			}
		}
	}()
	display := 0
	for w := time.Now(); display == 0 && time.Since(w) < 20*time.Second; time.Sleep(300 * time.Millisecond) {
		if !still() {
			return
		}
		if st := r.streams.Get(serial); st != nil {
			if v, id := st.Display(); v && id > 0 {
				display = id
			}
		}
	}
	if display == 0 {
		log.Printf("%s: preparo dos apps: a tela virtual não subiu", serial)
		return
	}
	done := map[string]string{}
	for _, pkg := range apps {
		if !still() {
			log.Printf("%s: preparo dos apps interrompido (sessão chegou)", serial)
			break
		}
		// os apps liberados entram no perfil na sessão; aqui entram antes (a sessão repete, sem efeito)
		r.adb.Shell(ctx, serial, fmt.Sprintf("pm install-existing --user %d %s", user, shellQuote(pkg)), time.Minute)
		out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("cmd package resolve-activity --brief --user %d -a android.intent.action.MAIN -c android.intent.category.LAUNCHER %s", user, shellQuote(pkg)), 10*time.Second)
		f := strings.Fields(strings.TrimSpace(out))
		if err != nil || len(f) == 0 || !strings.Contains(f[len(f)-1], "/") {
			continue
		}
		before, a0 := frames.Load(), time.Now()
		r.adb.Shell(ctx, serial, fmt.Sprintf("am start --user %d --display %d -n %s", user, display, shellQuote(f[len(f)-1])), 15*time.Second)
		// olha a tela física até o app desenhar E pelo menos prewarmWatchMin: app com tela de passagem
		// (YouTube) abre a tela principal depois, e no Android 13 ela pode ir para a tela física
		for time.Since(a0) < 60*time.Second && still() && (frames.Load()-before < 5 || time.Since(a0) < prewarmWatchMin) {
			time.Sleep(400 * time.Millisecond)
			// o host não pode ver nada: app do perfil na tela física é fechado e o preparo para de vez
			if o, err := r.adb.Shell(ctx, serial, watchCmd, 5*time.Second); err == nil {
				if tops, _ := parseWatch(o); tops[0].User == user {
					r.adb.Shell(ctx, serial, fmt.Sprintf("am force-stop --user %d %s", user, shellQuote(tops[0].Pkg)), 10*time.Second)
					r.with(serial, func(d *Device) { d.prewarmLeaks = true })
					r.store.Audit("profile_prewarm_leak", serial, map[string]any{"user": user, "package": tops[0].Pkg})
					log.Printf("%s: preparo: %s apareceu na tela física; fechado, e o preparo não abre mais apps neste celular", serial, tops[0].Pkg)
					return
				}
			}
		}
		// mesmo sem desenhar a tempo, a inicialização de primeiro uso fica feita: na sessão, o app
		// abriu em ~4 s depois do preparo (contra ~31 s sem ele)
		drew := "sem quadro ainda"
		if frames.Load()-before >= 5 {
			drew = "desenhou"
		}
		done[appName(pkg)] = fmt.Sprintf("%.0fs, %s", time.Since(a0).Seconds(), drew)
	}
	r.store.Audit("profile_prewarm", serial, map[string]any{"user": user, "apps": done, "seconds": time.Since(t0).Seconds()})
	log.Printf("%s: perfil %d: apps abertos uma vez no preparo %v (%.0fs)", serial, user, done, time.Since(t0).Seconds())
}

// waitWarm espera o preparo do perfil pré-aquecido terminar (até 2 min). Precisa vir antes de
// qualquer limpeza de perfis: apagar o perfil no meio do preparo travava o `am start-user` dele
// e a sessão esperava mais de um minuto.
func (r *Registry) waitWarm(serial string) {
	for i := 0; i < 240; i++ {
		warming := false
		r.with(serial, func(d *Device) { warming = d.warming })
		if !warming {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (r *Registry) startProfile(ctx context.Context, serial, sessionID string, since int64, p *HostPolicy) (int, error) {
	t0 := time.Now()
	wipeAfter := r.cfg.WipeAfter
	r.with(serial, func(d *Device) {
		if d.wipeOverride > 0 {
			wipeAfter = d.wipeOverride // smoke completo: prova o interruptor sem esperar 5 min
		}
	})
	r.waitWarm(serial) // preparo em andamento: espera terminar para não criar dois perfis
	user, warm := 0, false
	r.with(serial, func(d *Device) { user, d.warmProfile, d.warmSettled = d.warmProfile, 0, false })
	if user > 0 && r.profileExists(ctx, serial, user) {
		out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("am start-user -w %d", user), time.Minute)
		if err == nil && strings.Contains(out, "Success") {
			warm = true
		} else {
			log.Printf("%s: perfil pré-aquecido %d não ligou (%s %v); criando outro", serial, user, strings.TrimSpace(out), err)
		}
	}
	if !warm {
		if user > 0 {
			// nunca dois perfis: se o velho não sair, a sessão falha (e a limpeza tenta de novo)
			if err := r.removeProfile(ctx, serial, user); err != nil {
				return 0, err
			}
		}
		var err error
		if user, err = r.createProfile(ctx, serial, p.AllowedApps); err != nil {
			return 0, err
		}
	}
	fail := func(step string, out string, err error) (int, error) {
		r.removeProfile(context.Background(), serial, user)
		return 0, fmt.Errorf("%s: %s %v", step, strings.TrimSpace(out), err)
	}
	u := strconv.Itoa(user)
	// senha só do perfil: com o perfil travado, o host não abre os apps do locatário
	pin := randomPIN()
	if out, err := r.adb.Shell(ctx, serial, "locksettings set-pin --user "+u+" "+pin, 30*time.Second); err != nil || strings.Contains(strings.ToLower(out), "error") {
		return fail("senha do perfil", out, err)
	}
	if err := r.unlockProfile(ctx, serial, user, pin); err != nil {
		return fail("destravar o perfil", "", err)
	}
	// apps liberados: o mesmo APK do host, com dados separados dentro do perfil
	var missing []string
	for _, pkg := range p.AllowedApps {
		out, err := r.adb.Shell(ctx, serial, "pm install-existing --user "+u+" "+shellQuote(pkg), time.Minute)
		if err != nil || !strings.Contains(out, "installed") {
			missing = append(missing, pkg)
		}
	}
	// arma o interruptor no app do perfil (o perfil recém-criado demora alguns segundos para aceitar
	// comandos; repete até o app responder como dono)
	var res string
	var err error
	for i := 0; i < 15; i++ {
		res, err = r.hostCmdUser(ctx, serial, user, "SESSION_START", fmt.Sprintf("--es session %s --es renter %s --es suspend , --el timeout %d --el since %d",
			shellQuote(sessionID), shellQuote(strings.Join(p.AllowedApps, ",")+","), wipeAfter.Milliseconds(), since))
		if err == nil && strings.Contains(res, " owner") {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil || !strings.Contains(res, " owner") {
		return fail("armar o interruptor no perfil", res, err)
	}
	ident := r.readIdentity(ctx, serial, user)
	prev := r.store.LoadLastIdentity(serial)
	r.with(serial, func(d *Device) { d.profileUser, d.profilePIN, d.Identity, d.prevIdentity = user, pin, ident, prev })
	r.store.SaveLastIdentity(serial, ident)
	r.store.Audit("session_identity", serial, map[string]any{"session": sessionID, "profileUser": ident.ProfileUser,
		"androidId": ident.AndroidID, "hostAndroidId": ident.HostAndroidID, "serial": ident.Serial,
		"fingerprint": ident.Fingerprint, "model": ident.Model,
		"previousAndroidId": func() string {
			if prev != nil {
				return prev.AndroidID
			}
			return ""
		}()})
	log.Printf("%s: identidade da sessão: perfil %d, Android ID %s (host %s)", serial, user, ident.AndroidID, ident.HostAndroidID)
	r.store.Audit("policy_applied", serial, map[string]any{"session": sessionID, "via": "work_profile", "user": user, "warm": warm,
		"apps": len(p.AllowedApps) - len(missing), "missing": missing, "wipeAfter": r.cfg.WipeAfter.String(), "seconds": time.Since(t0).Seconds()})
	log.Printf("%s: perfil %d pronto em %.1fs (pré-aquecido: %t; %d apps; faltando no celular: %v; apaga após %s sem sinal)",
		serial, user, time.Since(t0).Seconds(), warm, len(p.AllowedApps)-len(missing), missing, r.cfg.WipeAfter)
	return user, nil
}

// OpenedApps: apps que já foram para a frente na sessão e o último deles.
func (r *Registry) OpenedApps(serial string) (opened []string, current string) {
	r.with(serial, func(d *Device) { opened, current = slices.Clone(d.openedApps), d.lastApp })
	return
}

// openedMsg: mensagem do canal de controle com os apps abertos na sessão (o seletor marca).
func openedMsg(opened []string, current string) []byte {
	if opened == nil {
		opened = []string{}
	}
	return jsonMsg(map[string]any{"type": "opened", "apps": opened, "current": current})
}

// LastApp: último app liberado aberto na tela virtual da sessão ("" = nenhum ainda).
func (r *Registry) LastApp(serial string) string {
	pkg := ""
	r.with(serial, func(d *Device) { pkg = d.lastApp })
	return pkg
}

func (r *Registry) profileExists(ctx context.Context, serial string, user int) bool {
	out, err := r.adb.Shell(ctx, serial, "pm list users", 10*time.Second)
	if err != nil {
		return true // sem resposta do aparelho não dá para afirmar que sumiu
	}
	for _, u := range parseUsers(out) {
		if u.ID == user {
			return true
		}
	}
	return false
}

// unlockProfile destrava o perfil com a senha da sessão e espera ele ficar pronto.
func (r *Registry) unlockProfile(ctx context.Context, serial string, user int, pin string) error {
	u := strconv.Itoa(user)
	r.adb.Shell(ctx, serial, "locksettings verify --user "+u+" --old "+pin, 30*time.Second)
	for i := 0; i < 30; i++ {
		out, _ := r.adb.Shell(ctx, serial, "am get-started-user-state "+u, 10*time.Second)
		if strings.Contains(out, "RUNNING_UNLOCKED") {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("perfil %d não destravou", user)
}

// hostCmdUser manda um comando ao app da Real Cloud dentro do perfil.
func (r *Registry) hostCmdUser(ctx context.Context, serial string, user int, action, extras string) (string, error) {
	return r.hostCmdUserT(ctx, serial, user, action, extras, 20*time.Second)
}

func (r *Registry) hostCmdUserT(ctx context.Context, serial string, user int, action, extras string, timeout time.Duration) (string, error) {
	out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("am broadcast --user %d --include-stopped-packages -n %s/.ControlReceiver -a %s.%s %s",
		user, splashPkg, splashPkg, action, extras), timeout)
	if err != nil {
		return "", err
	}
	m := broadcastDataRe.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("%s: app do perfil não respondeu: %s", action, strings.TrimSpace(out))
	}
	return m[1], nil
}

// launchApp abre um app liberado na tela virtual: dentro do perfil (am start --user) ou, no
// modelo antigo, pelo scrcpy.
func (r *Registry) launchApp(ctx context.Context, serial string, st *Stream, pkg string) error {
	user := 0
	r.with(serial, func(d *Device) { user = d.profileUser })
	if user == 0 {
		return st.StartApp(pkg)
	}
	// marca o pedido já: se a tela virtual subir agora, onStreamReady abre este app em vez de
	// mandar o seletor de novo por cima dele
	r.with(serial, func(d *Device) {
		if d.Session != nil {
			d.lastApp = pkg
		}
	})
	// o locatário pode escolher o app antes de a tela virtual existir (o seletor aparece na hora):
	// espera ela ficar pronta em vez de falhar
	virtual, display := st.Display()
	for t0 := time.Now(); (!virtual || display <= 0) && time.Since(t0) < 10*time.Second; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		if cur := r.streams.Get(serial); cur != nil {
			st = cur
		}
		virtual, display = st.Display()
	}
	if !virtual || display <= 0 {
		// nunca na tela física: o host veria o app do locatário
		return fmt.Errorf("tela virtual ainda não está pronta")
	}
	out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("cmd package resolve-activity --brief --user %d -a android.intent.action.MAIN -c android.intent.category.LAUNCHER %s", user, shellQuote(pkg)), 10*time.Second)
	comps := parseComponents(out)
	if err != nil || len(comps) == 0 {
		return fmt.Errorf("%s não tem tela inicial no perfil", pkg)
	}
	lines := strings.Fields(strings.TrimSpace(out))
	comp := lines[len(lines)-1]
	res, err := r.adb.Shell(ctx, serial, fmt.Sprintf("am start --user %d --display %d -n %s", user, display, shellQuote(comp)), 15*time.Second)
	if err != nil || strings.Contains(res, "Error") {
		return fmt.Errorf("abrir %s: %s %v", pkg, strings.TrimSpace(res), err)
	}
	go st.KickIfIdle(3 * time.Second)
	return nil
}
