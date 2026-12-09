package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	ErrNotFound   = errors.New("aparelho não encontrado")
	ErrBusy       = errors.New("aparelho já está em sessão")
	ErrNotReady   = errors.New("aparelho não está pronto")
	ErrHot        = errors.New("aparelho quente demais para nova sessão")
	ErrNoSession  = errors.New("não há sessão ativa com esse id")
	ErrNoBaseline = errors.New("aparelho ainda sem linha de base: aguardando os apps de fábrica terminarem de instalar (ou grave pelo botão Linha de base)")
)

// Pastas de mídia do usuário apagadas na limpeza. O agente só apaga o conteúdo, não as pastas.
var userDirs = []string{
	"/sdcard/DCIM", "/sdcard/Download", "/sdcard/Pictures", "/sdcard/Movies",
	"/sdcard/Documents", "/sdcard/Music", "/sdcard/Recordings",
}

// Apps pré-instalados cujo estado é limpo (navegadores guardam login e histórico).
var clearPackages = []string{"com.android.chrome", "com.sec.android.app.sbrowser"}

// newID: id da sessão no padrão da plataforma (ses_ + 12 hex; ver platform/docs/database.md).
func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "ses_" + hex.EncodeToString(b)
}

// Reserve abre uma sessão exclusiva no aparelho.
func (r *Registry) Reserve(serial, user string) (*Session, error) {
	var sess *Session
	var err error
	debug := r.Debug(serial)
	found := r.with(serial, func(d *Device) {
		switch {
		case d.Session != nil:
			err = ErrBusy
		case r.draining.Load():
			err = fmt.Errorf("%w: %v", ErrBusy, errDraining)
		case d.Status == StatusHot:
			err = fmt.Errorf("%w (%.1f °C, limite %.0f °C)", ErrHot, d.Health.BatteryTemp, r.cfg.TempNoNewSession)
		case d.Status != StatusReady:
			err = fmt.Errorf("%w (%s)", ErrNotReady, d.Status)
		case !debug && !r.store.HasBaseline(serial):
			// sem linha de base a limpeza não tem com o que comparar; melhor recusar agora
			err = ErrNoBaseline
		default:
			now := time.Now().UnixMilli()
			sess = &Session{ID: newID(), User: user, StartedAt: now, Debug: debug, PausedSince: now}
			if r.cfg.MaxSession > 0 {
				sess.ExpiresAt = now + r.cfg.MaxSession.Milliseconds()
			}
			d.ctrlConns = 0
			d.Session = sess
		}
	})
	if !found {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if debug {
		// modo depuração: celular do próprio dono, tela física, sem limpeza (nem depois de queda)
		r.store.Audit("session_start", serial, map[string]any{"session": sess.ID, "user": user, "debug": true})
		go r.Unlock(context.Background(), serial)
		log.Printf("%s: sessão %s aberta para %s em MODO DEPURAÇÃO (sem privacidade)", serial, sess.ID, user)
		return sess, nil
	}
	r.store.SetActiveSession(serial, sess.ID) // sobrevive a queda do agente: limpeza garantida
	r.store.Audit("session_start", serial, map[string]any{"session": sess.ID, "user": user})
	// política do host antes de entregar: se não der para aplicar, não entrega
	if err := r.startPolicy(serial, sess.ID, sess.StartedAt); err != nil {
		log.Printf("%s: política do host falhou: %v", serial, err)
		r.endSession(serial, sess.ID, "policy_failed")
		return nil, fmt.Errorf("não deu para aplicar a política do host: %w", err)
	}
	// entrega o aparelho acordado e sem tela de bloqueio (funciona com bloqueio "deslizar" ou "nenhum")
	go r.Unlock(context.Background(), serial)
	log.Printf("%s: sessão %s aberta para %s", serial, sess.ID, user)
	go r.PrestartUI(serial) // leitor da tela pronto para a IA e a gravação (uiserver.go)
	return sess, nil
}

/* ---------- regras de sessão (P0.4) ---------- */

// pauseGrace: queda curta da aba (rede, recarregar a página) não pausa a cobrança.
const pauseGrace = 30 * time.Second

// billableTime é o tempo cobrável: do início até agora, menos as pausas maiores que pauseGrace.
func billableTime(s Session, now int64) time.Duration {
	paused := s.PausedMs
	if s.PausedSince > 0 && time.Duration(now-s.PausedSince)*time.Millisecond > pauseGrace {
		paused += now - s.PausedSince
	}
	return time.Duration(max(now-s.StartedAt-paused, 0)) * time.Millisecond
}

// billedMinutes: cobrança por minuto iniciado, mínimo de 1.
func billedMinutes(d time.Duration) int {
	m := int(d / time.Minute)
	if d > time.Duration(m)*time.Minute || m == 0 {
		m++
	}
	return m
}

// ControllerJoined/Left: a aba do locatário conectou ou saiu (WebSocket de controle da sessão).
func (r *Registry) ControllerJoined(serial, sessionID string) {
	now := time.Now().UnixMilli()
	r.with(serial, func(d *Device) {
		if d.Session == nil || d.Session.ID != sessionID {
			return
		}
		d.ctrlConns++
		if s := d.Session; s.PausedSince > 0 {
			if gap := now - s.PausedSince; time.Duration(gap)*time.Millisecond > pauseGrace {
				s.PausedMs += gap
			}
			s.PausedSince = 0
		}
	})
}

func (r *Registry) ControllerLeft(serial, sessionID string) {
	now := time.Now().UnixMilli()
	r.with(serial, func(d *Device) {
		if d.Session == nil || d.Session.ID != sessionID {
			return
		}
		if d.ctrlConns > 0 {
			d.ctrlConns--
		}
		if d.ctrlConns == 0 && d.Session.PausedSince == 0 {
			d.Session.PausedSince = now
		}
	})
}

// expireSessions encerra a sessão sem ninguém conectado há mais de IdleEnd e a que passou da
// duração máxima. Sessão de modo depuração (dono do celular) não expira por ociosidade.
func (r *Registry) expireSessions() {
	now := time.Now().UnixMilli()
	for _, d := range r.Snapshot() {
		s := d.Session
		if s == nil {
			continue
		}
		switch {
		case s.ExpiresAt > 0 && now >= s.ExpiresAt:
			log.Printf("%s: sessão %s chegou à duração máxima", d.Serial, s.ID)
			go r.endSession(d.Serial, s.ID, "max_duration")
		case !s.Debug && r.cfg.IdleEnd > 0 && s.PausedSince > 0 && time.Duration(now-s.PausedSince)*time.Millisecond >= r.cfg.IdleEnd:
			log.Printf("%s: sessão %s sem a aba do locatário há %s; encerrando", d.Serial, s.ID, r.cfg.IdleEnd)
			go r.endSession(d.Serial, s.ID, "idle")
		}
	}
}

// Release encerra a sessão a pedido do cliente e dispara a limpeza.
func (r *Registry) Release(ctx context.Context, serial, sessionID string) (minutes int, err error) {
	return r.endSession(serial, sessionID, "release")
}

// endSession fecha a sessão (reason: release, lost, policy_failed). Se o aparelho está no USB, a
// limpeza roda agora; se não, o marcador de sessão ativa continua no disco e a limpeza roda
// quando ele voltar (pollDevices).
func (r *Registry) endSession(serial, sessionID, reason string) (minutes int, err error) {
	defer StopUIServer(serial) // leitor da tela (uiserver.go) não fica conectado depois da sessão
	var billable time.Duration
	var online, debug bool
	var traffic Traffic
	var path string
	if r.flushTraffic != nil {
		r.flushTraffic(serial) // últimos segundos do WebRTC entram no total da sessão
	}
	found := r.with(serial, func(d *Device) {
		if d.Session == nil || (sessionID != "" && d.Session.ID != sessionID) {
			err = ErrNoSession
			return
		}
		billable = billableTime(*d.Session, time.Now().UnixMilli())
		sessionID = d.Session.ID
		debug = d.Session.Debug
		traffic, path = d.Session.Traffic, d.Session.Path
		d.Session = nil
		d.Activity = nil
		d.lostAt = 0
		d.profileUser, d.profilePIN = 0, ""
		d.Identity, d.prevIdentity = nil, nil
		d.wipeOverride, d.noPing = 0, false
		d.lastApp, d.openedApps = "", nil
		d.sessionApks = nil
		if d.stopWatch != nil {
			d.stopWatch()
			d.stopWatch = nil
		}
		online = d.AdbState == "device"
		if debug {
			d.Note = "modo depuração: sessão encerrada sem limpeza"
		} else if online {
			d.cleaning = true
			d.Note = "limpeza iniciada"
		} else {
			d.Note = "sessão encerrada sem o aparelho; limpa quando ele voltar"
		}
	})
	if !found {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	minutes = billedMinutes(billable)
	r.store.Audit("session_end", serial, map[string]any{"session": sessionID, "minutes": minutes, "reason": reason,
		"bytesDirect": traffic.Direct, "bytesRelay": traffic.Relay, "bytesLocal": traffic.Local, "path": path})
	log.Printf("%s: sessão %s encerrada (%s, %d min)", serial, sessionID, reason, minutes)
	if debug {
		r.store.Audit("cleanup_skipped", serial, map[string]any{"session": sessionID, "reason": "debug"})
		return minutes, nil
	}
	if r.Policy(serial) != nil && r.streams != nil {
		r.streams.Restart(serial) // destrói a tela virtual com o que estava nela
	}
	if online {
		go r.cleanup(context.Background(), serial, sessionID)
	}
	return minutes, nil
}

func (r *Registry) note(serial, msg string) {
	r.with(serial, func(d *Device) { d.Note = msg })
}

func (r *Registry) thirdPartyPackages(ctx context.Context, serial string) ([]string, error) {
	out, err := r.adb.Shell(ctx, serial, "pm list packages -3", 20*time.Second)
	if err != nil {
		return nil, err
	}
	var pkgs []string
	for _, l := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(l), "package:"); ok && p != "" {
			pkgs = append(pkgs, p)
		}
	}
	sort.Strings(pkgs)
	return pkgs, nil
}

// CaptureBaseline grava os apps de terceiros atuais como o estado "limpo" do aparelho.
func (r *Registry) CaptureBaseline(ctx context.Context, serial string) error {
	pkgs, err := r.thirdPartyPackages(ctx, serial)
	if err != nil {
		return err
	}
	bl := Baseline{Serial: serial, Packages: pkgs, CreatedAt: time.Now().Format(time.RFC3339)}
	if err := r.store.SaveBaseline(bl); err != nil {
		return err
	}
	r.store.Audit("baseline", serial, map[string]any{"packages": len(pkgs)})
	log.Printf("%s: linha de base gravada (%d apps de terceiros)", serial, len(pkgs))
	r.with(serial, func(d *Device) { d.Baseline = true })
	return nil
}

// cleanup deixa o aparelho como estava na linha de base e verifica o resultado.
// Se a verificação falhar, o aparelho vai pra quarentena e não recebe nova sessão.
func (r *Registry) cleanup(ctx context.Context, serial, sessionID string) {
	t0 := time.Now()
	fail := func(reason string) {
		log.Printf("%s: limpeza falhou: %s", serial, reason)
		r.store.SetQuarantine(serial, "limpeza falhou: "+reason)
		r.store.SetActiveSession(serial, "") // a quarentena assume daqui
		r.store.Audit("cleanup_failed", serial, map[string]any{"session": sessionID, "reason": reason})
		r.with(serial, func(d *Device) {
			d.cleaning = false
			d.quarantine = true
			d.Note = "limpeza falhou: " + reason
		})
	}

	// aparelho de host no modelo perfil de trabalho: o locatário só existiu dentro do perfil.
	// Apagar o perfil é a limpeza inteira; o lado do host (usuário 0) não é tocado.
	if r.Policy(serial) != nil {
		ok, why, err := r.profileCapable(ctx, serial)
		if err != nil {
			// sem saber o modelo, não mexe em nada: fica pendente e roda de novo quando o celular
			// responder (registry.go, sessão pendente)
			log.Printf("%s: limpeza adiada: %v", serial, err)
			r.store.Audit("cleanup_deferred", serial, map[string]any{"session": sessionID, "reason": err.Error()})
			r.with(serial, func(d *Device) {
				d.cleaning = false
				d.Note = "limpeza pendente: celular não respondeu"
			})
			return
		}
		if !ok {
			log.Printf("%s: limpeza completa do modelo antigo (%s)", serial, why)
		}
		if ok {
			r.note(serial, "apagando o perfil do locatário")
			if err := r.liftPolicy(ctx, serial); err != nil {
				fail(err.Error())
				return
			}
			out, err := r.adb.Shell(ctx, serial, "pm list users", 10*time.Second)
			if err != nil {
				fail(humanizeAdbError(err))
				return
			}
			for _, u := range parseUsers(out) {
				if u.Name == profileName {
					fail(fmt.Sprintf("perfil %d continua no aparelho", u.ID))
					return
				}
			}
			// APK próprio de quem aluga: some com o perfil; confere (apkinstall.go)
			if err := r.verifyApksGone(ctx, serial); err != nil {
				fail(err.Error())
				return
			}
			r.store.SetActiveSession(serial, "")
			secs := time.Since(t0).Seconds()
			r.store.Audit("cleanup_ok", serial, map[string]any{"session": sessionID, "via": "work_profile", "seconds": secs})
			log.Printf("%s: limpeza ok em %.1fs (perfil apagado)", serial, secs)
			r.with(serial, func(d *Device) {
				d.cleaning = false
				d.Note = fmt.Sprintf("última limpeza ok em %.0f s", secs)
			})
			return
		}
	}

	bl, err := r.store.LoadBaseline(serial)
	if err != nil {
		fail("sem linha de base gravada")
		return
	}
	keep, clear := cleanupLists(bl, r.profile)

	// 0. reativa os apps que a política do host suspendeu
	r.note(serial, "reativando apps do host")
	if err := r.liftPolicy(ctx, serial); err != nil {
		fail(err.Error())
		return
	}

	// 1. desinstala o que foi instalado durante a sessão
	r.note(serial, "removendo apps instalados na sessão")
	pkgs, err := r.thirdPartyPackages(ctx, serial)
	if err != nil {
		fail(humanizeAdbError(err))
		return
	}
	var removed []string
	for _, p := range pkgs {
		if keep[p] {
			continue
		}
		if out, err := r.adb.Shell(ctx, serial, "pm uninstall "+shellQuote(p), 60*time.Second); err != nil || !strings.Contains(out, "Success") {
			log.Printf("%s: pm uninstall %s: %v %s", serial, p, err, strings.TrimSpace(out))
		}
		removed = append(removed, p)
	}

	// 2. limpa dados de navegadores (logins, histórico, cookies)
	r.note(serial, "apagando dados de navegadores e apps da frota")
	for _, p := range clear {
		if out, _ := r.adb.Shell(ctx, serial, "pm path "+p, 10*time.Second); strings.Contains(out, "package:") {
			r.adb.Shell(ctx, serial, "pm clear "+p, 30*time.Second)
		}
	}

	// 3. apaga arquivos de mídia e downloads
	r.note(serial, "apagando arquivos do usuário")
	r.adb.Shell(ctx, serial, "for d in "+strings.Join(userDirs, " ")+`; do [ -d "$d" ] && find "$d" -mindepth 1 -delete; done; true`, 60*time.Second)

	// 4. volta pra tela inicial
	r.adb.Shell(ctx, serial, "input keyevent KEYCODE_HOME", 10*time.Second)

	// 5. verifica: só apps da linha de base e nenhuma mídia
	r.note(serial, "verificando")
	after, err := r.thirdPartyPackages(ctx, serial)
	if err != nil {
		fail(humanizeAdbError(err))
		return
	}
	var extra []string
	for _, p := range after {
		if !keep[p] {
			extra = append(extra, p)
		}
	}
	if len(extra) > 0 {
		fail("apps não removidos: " + strings.Join(extra, ", "))
		return
	}
	out, err := r.adb.Shell(ctx, serial, "find "+strings.Join(userDirs, " ")+" -type f 2>/dev/null | wc -l", 30*time.Second)
	if err != nil {
		fail(humanizeAdbError(err))
		return
	}
	if n, _ := strconv.Atoi(strings.TrimSpace(out)); n > 0 {
		fail(fmt.Sprintf("%d arquivos de usuário restantes", n))
		return
	}

	r.store.SetActiveSession(serial, "")
	secs := time.Since(t0).Seconds()
	r.store.Audit("cleanup_ok", serial, map[string]any{"session": sessionID, "removed": removed, "seconds": secs})
	log.Printf("%s: limpeza ok em %.1fs (%d apps removidos)", serial, secs, len(removed))
	r.with(serial, func(d *Device) {
		d.cleaning = false
		d.Note = fmt.Sprintf("última limpeza ok em %.0f s", secs)
	})
}

// Unlock acorda a tela e dispensa a tela de bloqueio. Não passa de PIN/senha: aparelhos da frota
// devem ficar com bloqueio "Nenhum" ou "Deslizar".
func (r *Registry) Unlock(ctx context.Context, serial string) error {
	_, err := r.adb.Shell(ctx, serial, "input keyevent KEYCODE_WAKEUP; wm dismiss-keyguard", 10*time.Second)
	if err == nil {
		r.with(serial, func(d *Device) {
			if d.Health != nil {
				d.Health.Locked = false
				d.Health.Awake = true
			}
		})
	}
	return err
}

// cleanupLists monta o que a limpeza mantém instalado (linha de base + apps do perfil, que nunca
// são desinstalados) e de quais apps apaga os dados (navegadores + apps do perfil com
// clearDataEachSession, para o login de um cliente não passar para o próximo).
func cleanupLists(bl *Baseline, profile *Profile) (keep map[string]bool, clear []string) {
	keep = map[string]bool{}
	for _, p := range bl.Packages {
		keep[p] = true
	}
	for _, p := range profile.Packages() {
		keep[p] = true
	}
	keep[splashPkg] = true
	clear = append(append([]string{}, clearPackages...), profile.ClearOnSession()...)
	return keep, clear
}

// ClearQuarantine libera manualmente um aparelho (depois de alguém conferir).
func (r *Registry) ClearQuarantine(serial string) {
	r.store.SetQuarantine(serial, "")
	r.store.Audit("quarantine_cleared", serial, nil)
	r.with(serial, func(d *Device) {
		d.quarantine = false
		d.Note = "liberado manualmente"
	})
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
