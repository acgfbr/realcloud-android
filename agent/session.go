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

// User media folders wiped on cleanup. The agent only deletes the contents, not the folders.
var userDirs = []string{
	"/sdcard/DCIM", "/sdcard/Download", "/sdcard/Pictures", "/sdcard/Movies",
	"/sdcard/Documents", "/sdcard/Music", "/sdcard/Recordings",
}

// Preinstalled apps whose state is cleared (browsers keep login and history).
var clearPackages = []string{"com.android.chrome", "com.sec.android.app.sbrowser"}

// newID: session id in the platform's format (ses_ + 12 hex; see platform/docs/database.md).
func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "ses_" + hex.EncodeToString(b)
}

// Reserve opens an exclusive session on the device.
func (r *Registry) Reserve(serial, user string) (*Session, error) {
	return r.ReserveProxy(serial, user, "")
}

// ReserveProxy opens the session with the renter's traffic going out through proxy (empty = the
// phone's own network: local panel, smoke test, the owner using their own phone).
func (r *Registry) ReserveProxy(serial, user, proxy string) (*Session, error) {
	if proxy != "" && !validProxyURL(proxy) {
		return nil, errProxyInvalid
	}
	var sess *Session
	var err error
	debug := r.Debug(serial)
	// with the host's policy the renter lives in a work profile that is deleted at the end: nothing on
	// the phone's own side to compare, so no baseline (and no waiting for factory apps)
	needBaseline := !debug && r.Policy(serial) == nil && !r.store.HasBaseline(serial)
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
		case needBaseline:
			// without a baseline the cleanup has nothing to compare against; better to refuse now
			err = ErrNoBaseline
		default:
			now := time.Now().UnixMilli()
			sess = &Session{ID: newID(), User: user, StartedAt: now, Debug: debug, PausedSince: now, Proxy: proxy}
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
		// debug mode: the owner's own phone, physical screen, no cleanup (not even after a crash)
		r.store.Audit("session_start", serial, map[string]any{"session": sess.ID, "user": user, "debug": true})
		go r.Unlock(context.Background(), serial)
		log.Printf("%s: sessão %s aberta para %s em MODO DEPURAÇÃO (sem privacidade)", serial, sess.ID, user)
		return sess, nil
	}
	r.store.SetActiveSession(serial, sess.ID) // survives an agent crash: cleanup guaranteed
	r.store.Audit("session_start", serial, map[string]any{"session": sess.ID, "user": user})
	// host policy before handing over: if it cannot be applied, do not hand over
	if err := r.startPolicy(serial, sess.ID, sess.StartedAt); err != nil {
		log.Printf("%s: política do host falhou: %v", serial, err)
		r.endSession(serial, sess.ID, "policy_failed")
		return nil, fmt.Errorf("não deu para aplicar a política do host: %w", err)
	}
	// hands over the device awake and without a lock screen (works with "swipe" or "none" lock)
	go r.Unlock(context.Background(), serial)
	log.Printf("%s: sessão %s aberta para %s", serial, sess.ID, user)
	go r.PrestartUI(serial) // screen reader ready for the AI and the recording (uiserver.go)
	return sess, nil
}

/* ---------- session rules (P0.4) ---------- */

// pauseGrace: a short drop of the tab (network, page reload) does not pause billing.
const pauseGrace = 30 * time.Second

// billableTime is the billable time: from the start until now, minus pauses longer than pauseGrace.
func billableTime(s Session, now int64) time.Duration {
	paused := s.PausedMs
	if s.PausedSince > 0 && time.Duration(now-s.PausedSince)*time.Millisecond > pauseGrace {
		paused += now - s.PausedSince
	}
	return time.Duration(max(now-s.StartedAt-paused, 0)) * time.Millisecond
}

// billedMinutes: billing per started minute, minimum of 1.
func billedMinutes(d time.Duration) int {
	m := int(d / time.Minute)
	if d > time.Duration(m)*time.Minute || m == 0 {
		m++
	}
	return m
}

// ControllerJoined/Left: the renter's tab connected or left (session control WebSocket).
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

// expireSessions ends a session with nobody connected for longer than IdleEnd and one that went past
// the maximum duration. A debug-mode session (phone owner) does not expire from idleness.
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

// Release ends the session at the client's request and triggers the cleanup.
func (r *Registry) Release(ctx context.Context, serial, sessionID string) (minutes int, err error) {
	return r.endSession(serial, sessionID, "release")
}

// endSession closes the session (reason: release, lost, policy_failed). If the device is on USB, the
// cleanup runs now; if not, the active-session marker stays on disk and the cleanup runs
// when it comes back (pollDevices).
func (r *Registry) endSession(serial, sessionID, reason string) (minutes int, err error) {
	defer StopUIServer(serial) // the screen reader (uiserver.go) does not stay connected after the session
	var billable time.Duration
	var online, debug bool
	var traffic Traffic
	var path string
	if r.flushTraffic != nil {
		r.flushTraffic(serial) // the last seconds of WebRTC go into the session total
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
		r.streams.Restart(serial) // destroys the virtual display along with what was on it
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

// CaptureBaseline records the current third-party apps as the device's "clean" state.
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

// cleanup restores the device to its baseline and verifies the result.
// If the verification fails, the device goes to quarantine and gets no new session.
func (r *Registry) cleanup(ctx context.Context, serial, sessionID string) {
	t0 := time.Now()
	fail := func(reason string) {
		if usbGone(reason) {
			// the phone fell off USB mid-cleanup (hub reset): not a cleanup failure. Keeps the session
			// pending and runs the whole cleanup again when the phone is back (registry.go)
			log.Printf("%s: limpeza adiada, celular saiu do USB: %s", serial, reason)
			r.store.Audit("cleanup_deferred", serial, map[string]any{"session": sessionID, "reason": reason})
			r.with(serial, func(d *Device) {
				d.cleaning = false
				d.Note = "limpeza pendente: celular saiu do USB"
			})
			return
		}
		log.Printf("%s: limpeza falhou: %s", serial, reason)
		r.store.SetQuarantine(serial, "limpeza falhou: "+reason)
		r.store.SetActiveSession(serial, "") // quarantine takes over from here
		r.store.Audit("cleanup_failed", serial, map[string]any{"session": sessionID, "reason": reason})
		r.with(serial, func(d *Device) {
			d.cleaning = false
			d.quarantine = true
			d.Note = "limpeza falhou: " + reason
		})
	}

	// host device on the work profile model: the renter only existed inside the profile.
	// Deleting the profile is the whole cleanup; the host side (user 0) is not touched.
	if r.Policy(serial) != nil {
		ok, why, err := r.profileCapable(ctx, serial)
		if err != nil {
			// without knowing the model, touches nothing: stays pending and runs again when the phone
			// responds (registry.go, pending session)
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
			// the renter's own APK: goes away with the profile; checks it (apkinstall.go)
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
	if p := r.Policy(serial); p != nil { // the apps the host chose were installed by us (fleet.go): they stay
		for _, pkg := range p.AllowedApps {
			keep[pkg] = true
		}
	}

	// 0. re-enables the apps the host policy suspended
	r.note(serial, "reativando apps do host")
	if err := r.liftPolicy(ctx, serial); err != nil {
		fail(err.Error())
		return
	}

	// 1. uninstalls what was installed during the session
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

	// 2. clears browser data (logins, history, cookies)
	r.note(serial, "apagando dados de navegadores e apps da frota")
	for _, p := range clear {
		if out, _ := r.adb.Shell(ctx, serial, "pm path "+p, 10*time.Second); strings.Contains(out, "package:") {
			r.adb.Shell(ctx, serial, "pm clear "+p, 30*time.Second)
		}
	}

	// 3. deletes media files and downloads
	r.note(serial, "apagando arquivos do usuário")
	r.adb.Shell(ctx, serial, "for d in "+strings.Join(userDirs, " ")+`; do [ -d "$d" ] && find "$d" -mindepth 1 -delete; done; true`, 60*time.Second)

	// 4. goes back to the home screen
	r.adb.Shell(ctx, serial, "input keyevent KEYCODE_HOME", 10*time.Second)

	// 5. verifies: only baseline apps and no media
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

// Unlock wakes the screen and dismisses the lock screen. Does not get past a PIN/password: fleet
// devices must have the "None" or "Swipe" lock.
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

// cleanupLists builds what the cleanup keeps installed (baseline + profile apps, which are never
// uninstalled) and which apps get their data cleared (browsers + profile apps with
// clearDataEachSession, so that one client's login does not carry over to the next).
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

// ClearQuarantine manually releases a device (after someone has checked it).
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

// usbGone: the adb error means the phone is not connected right now (not that the cleanup failed).
func usbGone(reason string) bool {
	for _, m := range []string{"not found", "device offline", "no devices/emulators", "closed"} {
		if strings.Contains(reason, m) {
			return true
		}
	}
	return false
}
