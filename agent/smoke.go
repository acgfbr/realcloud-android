package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Smoke test (P0.10): tells whether the phone is fit to run the product end to end. Uses the real
// flow (session, work profile, virtual display, allowed apps, watchdog, cleanup) and returns a
// per-step report. A phone that failed or has no recent smoke test does not enter the catalog.

const (
	smokeUser        = "smoke-test"
	smokeVideoWait   = 90 * time.Second // a freshly created profile may take a while to draw the 1st frame
	smokeAudioWait   = 10 * time.Second
	smokeAppWait     = 20 * time.Second
	smokeCleanupWait = 2 * time.Minute
	smokeRetryFailed = 30 * time.Minute
	smokeWarmWait    = 10 * time.Minute   // no pre-warmed profile ready by now: run the smoke test anyway
	smokeSettleWait  = 3 * time.Minute    // requested smoke test: wait up to this long for the pre-warmed profile to settle
	smokeWipeAfter   = 30 * time.Second   // deadline for the kill switch in the full smoke test
	smokeFullEvery   = 7 * 24 * time.Hour // full smoke test once a week
)

type SmokeStep struct {
	Name   string `json:"name"`
	Status string `json:"status"` // pass, fail, skip
	Ms     int64  `json:"ms"`
	Detail string `json:"detail,omitempty"`
}

type SmokeReport struct {
	Serial     string      `json:"serial"`
	OK         bool        `json:"ok"`
	Full       bool        `json:"full,omitempty"` // included the safety kill switch
	Agent      string      `json:"agent"`
	StartedAt  int64       `json:"startedAt"`
	FinishedAt int64       `json:"finishedAt"`
	Steps      []SmokeStep `json:"steps"`
}

// SmokeStatus is the summary that goes into the phone's state (dashboard and platform).
type SmokeStatus struct {
	OK      bool     `json:"ok"`
	At      int64    `json:"at"`
	Agent   string   `json:"agent"`
	Failed  []string `json:"failed,omitempty"`
	Running bool     `json:"running,omitempty"`
	FullAt  int64    `json:"fullAt,omitempty"` // last full smoke test that passed
	// Retry: the last run failed only on steps that can fail for a passing reason (USB, network, a slow
	// first open); the phone keeps its last pass (OK, At) and runs again in smokeRetrySoon. A 2nd
	// failure in a row takes it out of the catalog.
	Retry bool `json:"retry,omitempty"`
}

// smokeCritical: steps whose failure takes the phone out of the catalog right away (privacy and the
// renter's data: what the host sees, the renter's identity, the cleanup and the safety switch).
var smokeCritical = map[string]bool{
	"host_policy": true, "work_profile_support": true, "host_app": true, "session_start": true,
	"work_profile": true, "identity": true, "physical_screen": true, "session_end": true,
	"safety_switch": true, "watchdog": true,
}

const smokeRetrySoon = 5 * time.Minute

// onlyTransient: every failed step is one that can fail for a passing reason.
func onlyTransient(failed []string) bool {
	if len(failed) == 0 {
		return false
	}
	for _, f := range failed {
		if smokeCritical[f] {
			return false
		}
	}
	return true
}

func (rep *SmokeReport) status() *SmokeStatus {
	s := &SmokeStatus{OK: rep.OK, At: rep.FinishedAt, Agent: rep.Agent}
	for _, st := range rep.Steps {
		if st.Status == "fail" {
			s.Failed = append(s.Failed, st.Name)
		}
	}
	return s
}

// errSkip marks the step as skipped (does not fail it), with the reason.
type errSkip string

func (e errSkip) Error() string { return string(e) }

/* ---------- storage ---------- */

func (s *Store) SaveSmoke(rep *SmokeReport) error {
	b, _ := json.MarshalIndent(rep, "", "  ")
	return os.WriteFile(s.jsonPath("smoke", rep.Serial), b, 0o644)
}

func (s *Store) LoadSmoke(serial string) *SmokeReport {
	b, err := os.ReadFile(s.jsonPath("smoke", serial))
	if err != nil {
		return nil
	}
	var rep SmokeReport
	if json.Unmarshal(b, &rep) != nil {
		return nil
	}
	return &rep
}

func (s *Store) SaveSmokeFull(rep *SmokeReport) error {
	b, _ := json.MarshalIndent(rep, "", "  ")
	return os.WriteFile(s.jsonPath("smoke-full", rep.Serial), b, 0o644)
}

func (s *Store) LoadSmokeFull(serial string) *SmokeReport {
	b, err := os.ReadFile(s.jsonPath("smoke-full", serial))
	if err != nil {
		return nil
	}
	var rep SmokeReport
	if json.Unmarshal(b, &rep) != nil {
		return nil
	}
	return &rep
}

// LoadSmokeAll returns the summary of the latest smoke test of each phone.
func (s *Store) LoadSmokeAll() map[string]*SmokeStatus {
	out := map[string]*SmokeStatus{}
	files, _ := filepath.Glob(filepath.Join(s.dir, "smoke", "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var rep SmokeReport
		if json.Unmarshal(b, &rep) == nil && rep.Serial != "" {
			st := rep.status()
			if f := s.LoadSmokeFull(rep.Serial); f != nil && f.OK {
				st.FullAt = f.FinishedAt
			}
			out[rep.Serial] = st
		}
	}
	return out
}

/* ---------- execution ---------- */

// Smoke runs the suite on the phone. Only with the phone free; it occupies the phone like a session.
func (r *Registry) Smoke(ctx context.Context, serial string, full bool) (*SmokeReport, error) {
	d, ok := r.Get(serial)
	if !ok {
		return nil, ErrNotFound
	}
	r.mu.Lock()
	cur := r.smoke[serial]
	if cur != nil && cur.Running {
		r.mu.Unlock()
		return nil, fmt.Errorf("%w: smoke test já em andamento", ErrBusy)
	}
	running := &SmokeStatus{Running: true, Agent: agentVersion}
	if cur != nil {
		running.OK, running.At, running.Failed = cur.OK, cur.At, cur.Failed
	}
	r.smoke[serial] = running
	r.mu.Unlock()

	// tests what the renter gets: waits for the pre-warmed profile to finish its preparation (apps
	// already opened once). Right after another session it is still being created; without the wait,
	// the 1st keyboard and the 1st test screen in a freshly created profile take tens of seconds.
	for t0 := time.Now(); time.Since(t0) < smokeSettleWait; time.Sleep(2 * time.Second) {
		settled := false
		r.with(serial, func(d *Device) { settled = d.warmSettled })
		if settled {
			break
		}
	}
	rep := &SmokeReport{Serial: serial, Agent: agentVersion, StartedAt: time.Now().UnixMilli(), Full: full}
	log.Printf("%s: smoke test começou%s", serial, map[bool]string{true: " (completo, com o interruptor de segurança)"}[full])
	r.store.Audit("smoke_start", serial, nil)
	r.runSmoke(ctx, d, rep, full)

	rep.FinishedAt = time.Now().UnixMilli()
	rep.OK = true
	for _, st := range rep.Steps {
		if st.Status == "fail" {
			rep.OK = false
		}
	}
	r.store.SaveSmoke(rep)
	if full {
		r.store.SaveSmokeFull(rep)
	}
	sum := rep.status()
	if f := r.store.LoadSmokeFull(serial); f != nil && f.OK {
		sum.FullAt = f.FinishedAt
	}
	r.mu.Lock()
	if prev := r.smoke[serial]; !rep.OK && prev != nil && prev.OK && !prev.Retry && prev.At > 0 && onlyTransient(sum.Failed) {
		// one passing failure doesn't take a working phone out of the catalog: keeps the last pass
		// and tests again soon (with 4000 phones, a USB hiccup can't empty the catalog)
		sum.OK, sum.At, sum.Retry = true, prev.At, true
		log.Printf("%s: falha passageira %v; continua no catálogo e testa de novo em %s", serial, sum.Failed, smokeRetrySoon)
	}
	r.smoke[serial] = sum
	r.mu.Unlock()
	r.store.Audit("smoke_end", serial, map[string]any{"ok": rep.OK, "failed": sum.Failed, "seconds": float64(rep.FinishedAt-rep.StartedAt) / 1000})
	log.Printf("%s: smoke test %s em %.0fs (falhou: %v)", serial, map[bool]string{true: "APTO", false: "NÃO APTO"}[rep.OK], float64(rep.FinishedAt-rep.StartedAt)/1000, sum.Failed)
	return rep, nil
}

func (r *Registry) runSmoke(ctx context.Context, d Device, rep *SmokeReport, full bool) {
	serial := d.Serial
	stop := false // an essential step failed: the following ones make no sense
	step := func(name string, essential bool, fn func() (string, error)) {
		if stop {
			rep.Steps = append(rep.Steps, SmokeStep{Name: name, Status: "skip", Detail: "etapa anterior falhou"})
			return
		}
		t0 := time.Now()
		detail, err := fn()
		st := SmokeStep{Name: name, Status: "pass", Ms: time.Since(t0).Milliseconds(), Detail: detail}
		var skip errSkip
		switch {
		case errors.As(err, &skip):
			st.Status, st.Detail = "skip", string(skip)
		case err != nil:
			st.Status, st.Detail = "fail", err.Error()
			if essential {
				stop = true
			}
		}
		rep.Steps = append(rep.Steps, st)
	}

	h := d.Health
	step("adb", true, func() (string, error) {
		if d.AdbState != "device" || h == nil {
			return "", fmt.Errorf("adb não responde (%s)", d.AdbState)
		}
		if d.Status != StatusReady {
			return "", fmt.Errorf("celular não está livre (%s)", d.Status)
		}
		return fmt.Sprintf("%s %s", h.Brand, h.Model), nil
	})
	dedicated := r.Dedicated(serial)
	step("android", true, func() (string, error) {
		if dedicated {
			if h.SDK < minDedicatedSDK {
				return "", fmt.Errorf("Android %s (SDK %d): celular dedicado precisa de Android 10+ (perfil de trabalho)", h.Android, h.SDK)
			}
			return fmt.Sprintf("Android %s (SDK %d), celular dedicado: sessão na tela principal", h.Android, h.SDK), nil
		}
		if h.SDK < minHostSDK {
			return "", fmt.Errorf("Android %s (SDK %d): precisa de Android 13+ (antes dele a tela virtual não isola os apps de quem aluga)", h.Android, h.SDK)
		}
		return fmt.Sprintf("Android %s (SDK %d)", h.Android, h.SDK), nil
	})
	step("health", false, func() (string, error) {
		free := h.StorageTotalGB - h.StorageUsedGB
		ramFree := h.RAMTotalMB - h.RAMUsedMB
		var bad []string
		if h.BatteryTemp >= r.cfg.TempNoNewSession {
			bad = append(bad, fmt.Sprintf("bateria a %.1f °C", h.BatteryTemp))
		}
		if h.BatteryPct < 15 && !h.Charging {
			bad = append(bad, fmt.Sprintf("bateria em %d%% sem carregar", h.BatteryPct))
		}
		if free < 2 {
			bad = append(bad, fmt.Sprintf("só %.1f GB livres", free))
		}
		if ramFree < 300 {
			bad = append(bad, fmt.Sprintf("só %d MB de RAM livre", ramFree))
		}
		det := fmt.Sprintf("bateria %d%%%s %.1f °C · %.1f GB livres · %d MB RAM livre", h.BatteryPct, map[bool]string{true: "⚡"}[h.Charging], h.BatteryTemp, free, ramFree)
		if len(bad) > 0 {
			return det, errors.New(strings.Join(bad, "; "))
		}
		return det, nil
	})
	p := r.Policy(serial)
	step("host_policy", true, func() (string, error) {
		if r.Debug(serial) {
			return "", errors.New("celular em modo depuração")
		}
		if p == nil || len(p.AllowedApps) == 0 {
			return "", errors.New("sem apps liberados pelo host")
		}
		return strings.Join(p.AllowedApps, ", "), nil
	})
	step("work_profile_support", true, func() (string, error) {
		ok, why, err := r.profileCapable(ctx, serial)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errors.New(why)
		}
		return "perfil de trabalho disponível", nil
	})
	step("host_app", true, func() (string, error) {
		if err := r.ensureSplash(ctx, serial); err != nil {
			return "", err
		}
		return fmt.Sprintf("versão %d", hostAPKVersion), nil
	})

	// real session: from here on it always ends at the end
	var sess *Session
	if full {
		r.with(serial, func(d *Device) { d.wipeOverride = smokeWipeAfter })
	}
	step("session_start", true, func() (string, error) {
		s, err := r.Reserve(serial, smokeUser)
		if err != nil {
			return "", err
		}
		sess = s
		return "sessão " + s.ID, nil
	})
	if sess != nil {
		r.smokeSession(ctx, serial, sess, p, step, full)
		// releases even if something above failed
		stop = false
		step("session_end", true, func() (string, error) {
			if _, err := r.Release(ctx, serial, sess.ID); err != nil {
				return "", err
			}
			deadline := time.Now().Add(smokeCleanupWait)
			for time.Now().Before(deadline) {
				dd, _ := r.Get(serial)
				if dd.Session == nil && dd.Status != StatusCleaning {
					if dd.Status == StatusQuarantine {
						return "", fmt.Errorf("limpeza falhou: %s", dd.Note)
					}
					return dd.Note, nil
				}
				time.Sleep(time.Second)
			}
			return "", errors.New("limpeza não terminou a tempo")
		})
	}
	if !full {
		step("safety_switch", false, func() (string, error) {
			return "", errSkip("só no smoke completo (realagent smoke -full; roda sozinho toda semana)")
		})
	}
}

// smokeSession runs the steps that need the session open.
func (r *Registry) smokeSession(ctx context.Context, serial string, sess *Session, p *HostPolicy, step func(string, bool, func() (string, error)), full bool) {
	user := 0
	step("work_profile", true, func() (string, error) {
		r.with(serial, func(d *Device) { user = d.profileUser })
		if user == 0 {
			return "", errors.New("sessão sem perfil de trabalho")
		}
		out, _ := r.adb.Shell(ctx, serial, fmt.Sprintf("am get-started-user-state %d", user), 10*time.Second)
		if !strings.Contains(out, "RUNNING_UNLOCKED") {
			return "", fmt.Errorf("perfil %d não está destravado: %s", user, strings.TrimSpace(out))
		}
		return fmt.Sprintf("perfil %d ligado e destravado", user), nil
	})

	step("identity", false, func() (string, error) {
		var id, prev *SessionIdentity
		r.with(serial, func(d *Device) { id, prev = d.Identity, d.prevIdentity })
		if id == nil || id.AndroidID == "" {
			return "", errors.New("não deu para ler o Android ID do perfil")
		}
		if id.AndroidID == id.HostAndroidID {
			return "", fmt.Errorf("Android ID do perfil igual ao do host (%s)", id.AndroidID)
		}
		if prev != nil && prev.AndroidID == id.AndroidID {
			return "", fmt.Errorf("Android ID repetido da sessão anterior (%s)", id.AndroidID)
		}
		det := fmt.Sprintf("perfil %d · Android ID %s (host %s)", id.ProfileUser, id.AndroidID, id.HostAndroidID)
		if prev != nil {
			det += fmt.Sprintf(" · anterior %s", prev.AndroidID)
		}
		return det, nil
	})

	// video signature: counts frames and audio until the end of the steps
	sub := r.streams.Subscribe(serial)
	defer r.streams.Unsubscribe(serial, sub)
	type counts struct{ video, audio, w, h int }
	cnt := make(chan counts, 1)
	cnt <- counts{}
	go func() {
		for m := range sub.C {
			c := <-cnt
			switch {
			case m.Binary != nil && len(m.Binary) > 0 && m.Binary[0]&wsAudio != 0:
				c.audio++
			case m.Binary != nil:
				c.video++
			case m.Text != nil:
				var t struct {
					Type          string
					Width, Height int
				}
				if json.Unmarshal(m.Text, &t) == nil && t.Type == "session" {
					c.w, c.h = t.Width, t.Height
				}
			}
			cnt <- c
		}
	}()
	read := func() counts { c := <-cnt; cnt <- c; return c }

	display := 0
	step("virtual_display", true, func() (string, error) {
		deadline := time.Now().Add(smokeVideoWait)
		for time.Now().Before(deadline) {
			if st := r.streams.Get(serial); st != nil {
				if id, ok := st.SessionScreen(); ok {
					display = id
					if id == 0 {
						return "tela principal (celular dedicado)", nil
					}
					return fmt.Sprintf("tela virtual %d", id), nil
				}
			}
			time.Sleep(300 * time.Millisecond)
		}
		return "", errors.New("a tela virtual não foi criada")
	})

	tops := func() map[int]Top {
		out, _ := r.adb.Shell(ctx, serial, watchCmd, 5*time.Second)
		t, _ := parseWatch(out)
		return t
	}
	open := func(pkg string) (time.Duration, error) {
		st := r.streams.Get(serial)
		if st == nil {
			return 0, errors.New("sem vídeo")
		}
		t0 := time.Now()
		if err := r.launchApp(ctx, serial, st, pkg); err != nil {
			return 0, err
		}
		for time.Since(t0) < smokeAppWait {
			// the app itself, a helper it hands the screen to (Facebook App Manager) or its permission
			// prompt (TikTok asks for notifications on the 1st open): all mean the app opened
			if t := tops()[display]; t.User == user && (t.Pkg == pkg || companionOf(pkg, t.Pkg) || permissionPrompt[t.Pkg]) {
				return time.Since(t0), nil
			}
			time.Sleep(500 * time.Millisecond)
		}
		t := tops()[display]
		return 0, fmt.Errorf("não apareceu na tela virtual (na frente: %s)", t.Pkg)
	}

	step("video", true, func() (string, error) {
		before := read().video
		// our own screen (Meu IP), not a renter app: third-party apps open login, permission and update
		// screens on their own and failed phones that work. The pre-warm already opens each allowed app once.
		if _, err := open(splashPkg); err != nil {
			return "", fmt.Errorf("abrir Meu IP: %w", err)
		}
		t0 := time.Now()
		for time.Since(t0) < smokeVideoWait {
			if c := read(); c.video-before >= 10 && c.w > 0 {
				det := fmt.Sprintf("%dx%d, 1º quadro em %.1fs", c.w, c.h, time.Since(t0).Seconds())
				if time.Since(t0) > 15*time.Second {
					det += " (lento: perfil recém-criado ainda na 1ª configuração; o pré-aquecido abre em ~1 s)"
				}
				return det, nil
			}
			time.Sleep(300 * time.Millisecond)
		}
		c := read()
		return "", fmt.Errorf("só %d pacotes de vídeo em %s", c.video-before, smokeVideoWait)
	})
	step("audio", false, func() (string, error) {
		if d, _ := r.Get(serial); d.Health != nil && d.Health.SDK < 30 {
			return "", errSkip("áudio precisa de Android 11+")
		}
		// packets arriving is not enough: with media muted on Android the packets carry silence
		if out, err := r.adb.Run(ctx, serial, 10*time.Second, "shell", "dumpsys audio | grep -A1 '^- STREAM_MUSIC:'"); err == nil && strings.Contains(string(out), "Muted: true") {
			return "", errors.New("mídia muda no Android (STREAM_MUSIC Muted): o som da sessão sairia em silêncio; não perturbe deve ficar em \"só alarmes\"")
		}
		t0 := time.Now()
		for time.Since(t0) < smokeAudioWait {
			if c := read(); c.audio >= 20 {
				return fmt.Sprintf("%d pacotes Opus; mídia sem mudo no Android", c.audio), nil
			}
			time.Sleep(300 * time.Millisecond)
		}
		return "", fmt.Errorf("só %d pacotes de áudio em %s", read().audio, smokeAudioWait)
	})
	step("physical_screen", false, func() (string, error) {
		if r.Dedicated(serial) {
			return "", errSkip("celular dedicado: a sessão é a própria tela física")
		}
		t := tops()[0]
		if t.Pkg != splashPkg {
			return "", fmt.Errorf("na tela física: %s (usuário %d), esperado a splash", t.Pkg, t.User)
		}
		return "só a splash na tela física", nil
	})
	r.smokeInput(ctx, serial, sess.ID, user, display, tops, step)
	step("files", false, func() (string, error) {
		// sends a real image to the profile's gallery, checks it in the list and reads it back
		var buf bytes.Buffer
		img := image.NewRGBA(image.Rect(0, 0, 64, 64))
		for i := range img.Pix {
			img.Pix[i] = byte(i * 7)
		}
		png.Encode(&buf, img)
		want := buf.Bytes()
		t0 := time.Now()
		f, err := r.UploadFile(ctx, serial, sess.ID, "smoke teste, açaí.png", "image/png", int64(len(want)), bytes.NewReader(want))
		if err != nil {
			return "", fmt.Errorf("enviar: %w", err)
		}
		up := time.Since(t0)
		list, err := r.ListFiles(ctx, serial, sess.ID)
		if err != nil {
			return "", fmt.Errorf("listar: %w", err)
		}
		found := false
		for _, x := range list {
			found = found || (x.Collection == f.Collection && x.ID == f.ID)
		}
		if !found {
			return "", errors.New("enviado, mas não aparece na lista de arquivos do perfil")
		}
		_, rc, err := r.OpenFile(ctx, serial, sess.ID, f.Collection, f.ID)
		if err != nil {
			return "", fmt.Errorf("baixar: %w", err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if !bytes.Equal(got, want) {
			return "", fmt.Errorf("baixado diferente do enviado (%d de %d bytes)", len(got), len(want))
		}
		return fmt.Sprintf("%s em %s: enviado em %.1fs, listado e baixado idêntico", f.Name, f.Path, up.Seconds()), nil
	})
	step("network", false, func() (string, error) {
		if r.netProbe == nil {
			return "", errSkip("agente sem plataforma ou com WebRTC desligado")
		}
		detail, err := r.netProbe(ctx, serial, sess.ID)
		var pe probeError
		if errors.As(err, &pe) {
			// relay down or no platform: our problem, does not fail the phone
			return "", errSkip(err.Error())
		}
		return detail, err
	})
	step("watchdog", false, func() (string, error) {
		// an app in the profile that is not on the host's list: the watchdog has to close it
		out, _ := r.adb.Shell(ctx, serial, fmt.Sprintf("cmd package query-activities --brief --user %d -a android.intent.action.MAIN -c android.intent.category.LAUNCHER", user), 10*time.Second)
		target := ""
		for _, comp := range strings.Fields(out) {
			pkg, _, found := strings.Cut(comp, "/")
			if found && packageRe.MatchString(pkg) && !p.allowed(pkg, "") && pkg != splashPkg {
				target = comp
				break
			}
		}
		if target == "" && !p.allowed("com.android.settings", "") {
			// lean profile: enables Settings only in the profile (goes away with it on cleanup)
			r.adb.Shell(ctx, serial, fmt.Sprintf("pm install-existing --user %d com.android.settings", user), 30*time.Second)
			res, _ := r.adb.Shell(ctx, serial, fmt.Sprintf("cmd package resolve-activity --brief --user %d -a android.intent.action.MAIN -c android.intent.category.LAUNCHER com.android.settings", user), 10*time.Second)
			if f := strings.Fields(strings.TrimSpace(res)); len(f) > 0 && strings.HasPrefix(f[len(f)-1], "com.android.settings/") {
				target = f[len(f)-1]
			}
		}
		if target == "" {
			return "", errSkip("nenhum app fora da lista no perfil para testar")
		}
		pkg, _, _ := strings.Cut(target, "/")
		r.adb.Shell(ctx, serial, fmt.Sprintf("am start --user %d --display %d -n %s", user, display, shellQuote(target)), 15*time.Second)
		t0 := time.Now()
		seen := false
		for time.Since(t0) < 15*time.Second {
			t := tops()[display]
			if t.Pkg == pkg {
				seen = true
			} else if seen {
				return fmt.Sprintf("%s aberto e fechado pelo vigia em %.1fs", appName(pkg), time.Since(t0).Seconds()), nil
			}
			time.Sleep(300 * time.Millisecond)
		}
		if !seen {
			return "", errSkip(fmt.Sprintf("%s não chegou a abrir na tela virtual", appName(pkg)))
		}
		return "", fmt.Errorf("%s continuou aberto", pkg)
	})
	if full {
		// last: deletes the profile. The agent "disappears" (stops the heartbeat) and the phone itself
		// has to delete the renter's profile on its own when the deadline expires.
		step("safety_switch", false, func() (string, error) {
			r.with(serial, func(d *Device) { d.noPing = true })
			t0 := time.Now()
			for time.Since(t0) < smokeWipeAfter+90*time.Second {
				if !r.profileExists(ctx, serial, user) {
					return fmt.Sprintf("sem sinal do agente, o celular apagou o perfil %d sozinho em %.0fs (prazo %s)", user, time.Since(t0).Seconds(), smokeWipeAfter), nil
				}
				time.Sleep(2 * time.Second)
			}
			return "", fmt.Errorf("o perfil %d continuou no celular %s depois de o agente sumir", user, time.Since(t0).Round(time.Second))
		})
	}
}

// smokeInput tests tap, keyboard and text through the renter's real path (scrcpy control
// channel) on the Real Cloud app's test screen, opened inside the profile on the virtual display.
func (r *Registry) smokeInput(ctx context.Context, serial, sessionID string, user, display int, tops func() map[int]Top, step func(string, bool, func() (string, error))) {
	state := func() map[string]string {
		res, err := r.hostCmdUser(ctx, serial, user, "TEST_STATE", "")
		m := map[string]string{}
		if err != nil {
			return m
		}
		res = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(res), " not-owner"), " owner")
		for _, kv := range strings.Split(res, ";") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		if t, err := url.QueryUnescape(m["text"]); err == nil {
			m["text"] = t
		}
		return m
	}
	waitFor := func(d time.Duration, ok func(map[string]string) bool) map[string]string {
		var m map[string]string
		for t0 := time.Now(); time.Since(t0) < d; time.Sleep(400 * time.Millisecond) {
			if m = state(); ok(m) {
				return m
			}
		}
		return m
	}
	tap := func(st *Stream, x, y float64) error {
		if err := st.Touch(0, -2, x, y); err != nil {
			return err
		}
		time.Sleep(60 * time.Millisecond)
		return st.Touch(1, -2, x, y)
	}

	var st *Stream
	ready := false
	step("input", false, func() (string, error) {
		if st = r.streams.Get(serial); st == nil {
			return "", errors.New("sem vídeo")
		}
		// The test screen must be in front on the virtual display before each tap. On the 1st use
		// of the profile after the agent starts, an app opened in the previous step (Instagram/TikTok)
		// sometimes finishes opening late and comes to the front: in that case bring the screen back.
		want := fmt.Sprint(display)
		launch := fmt.Sprintf("am start --user %d --display %d -n %s/.TestActivity", user, display, splashPkg)
		opened := func(m map[string]string) bool { return m["alive"] == "1" && m["display"] == want }
		front := func() string { return tops()[display].Pkg }
		// opens the test screen and, if another app comes to the front during the wait (Instagram or TikTok
		// from the previous step finishing opening late), opens it again every 6 s until the deadline.
		// It used to open only once and wait: the late app covered the screen and the test failed the
		// phone (03:27 and 08:55 on 08/12/2026, with the phone cold)
		bringFront := func(wait time.Duration) (map[string]string, error) {
			var m map[string]string
			var out string
			for deadline := time.Now().Add(wait); ; {
				out, _ = r.adb.Shell(ctx, serial, launch, 15*time.Second)
				m = waitFor(min(6*time.Second, time.Until(deadline)), opened)
				if opened(m) {
					time.Sleep(800 * time.Millisecond) // first render
					if opened(state()) {
						return m, nil
					}
				}
				if time.Now().After(deadline) {
					break
				}
			}
			return m, fmt.Errorf("tela de teste não ficou na frente da tela virtual (na frente: %s; estado: %v; am start: %s)", front(), m, strings.Join(strings.Fields(out), " "))
		}
		m, err := bringFront(30 * time.Second) // freshly created profile: the 1st open may take tens of seconds
		if err != nil {
			return "", err
		}
		ready = true
		note := ""
		for try := 1; ; try++ {
			if !opened(state()) {
				covered := front()
				if m, err = bringFront(12 * time.Second); err != nil {
					return "", err
				}
				note = fmt.Sprintf(" (%s tinha passado na frente; trouxe a tela de teste de volta)", appName(covered))
			}
			if err := tap(st, 0.5, 0.35); err != nil {
				return "", err
			}
			m = waitFor(5*time.Second, func(m map[string]string) bool { return m["taps"] != "" && m["taps"] != "0" })
			if m["taps"] != "" && m["taps"] != "0" {
				break
			}
			if try == 3 {
				return "", fmt.Errorf("toque não chegou em 3 tentativas (na frente: %s; estado: %v)", front(), m)
			}
		}
		var y float64
		fmt.Sscan(m["y"], &y)
		if y < 0.27 || y > 0.43 {
			return "", fmt.Errorf("toque chegou fora do lugar: y=%s (esperado ~0.35)", m["y"])
		}
		return fmt.Sprintf("toque em (0.50, 0.35) chegou em (%s, %s)%s", m["x"], m["y"], note), nil
	})
	step("keyboard", false, func() (string, error) {
		if !ready {
			return "", errSkip("tela de teste não abriu")
		}
		if err := tap(st, 0.5, 0.80); err != nil {
			return "", err
		}
		// in a freshly created profile the keyboard app opens "cold" the 1st time (~10 s on the A06).
		// Two signals: the test screen's IME insets (A06) or the keyboard window itself drawn on the
		// virtual display (WindowManager). On the Galaxy S20+ and moto g73 (Android 13/14, 16/12/2026) the
		// keyboard window is visible on the virtual display but the app never gets the IME insets.
		via := ""
		for t0 := time.Now(); time.Since(t0) < 20*time.Second; time.Sleep(400 * time.Millisecond) {
			if state()["ime"] == "1" {
				via = "insets do app"
				break
			}
			if r.imeShownOn(ctx, serial, display) {
				via = "janela do teclado"
				break
			}
		}
		if display == 0 { // dedicated phone: the physical screen is the session itself
			if via == "" {
				return "", errors.New("teclado não abriu na tela da sessão")
			}
			return "teclado aberto na tela principal (" + via + "; celular dedicado)", nil
		}
		if t := tops()[0]; t.Pkg != splashPkg {
			return "", fmt.Errorf("tela física mudou para %s com o teclado", t.Pkg)
		}
		if via == "" {
			if u := r.imeUser(ctx, serial); u > 0 && u != user {
				return "", fmt.Errorf("teclado do Android preso no usuário %d, um perfil antigo (bug do Android 14): reiniciar o celular resolve", u)
			}
			return "", errors.New("teclado não abriu na tela virtual")
		}
		if r.imeShownOn(ctx, serial, 0) {
			return "", errors.New("teclado apareceu na tela física (o host veria o que é digitado)")
		}
		return "teclado aberto na tela virtual (" + via + "); tela física continua na splash", nil
	})
	step("text", false, func() (string, error) {
		if !ready {
			return "", errSkip("tela de teste não abriu")
		}
		const want = "realcloud123"
		var m map[string]string
		for try := 1; try <= 2; try++ {
			tap(st, 0.5, 0.80) // makes sure the field has focus before typing
			time.Sleep(time.Second)
			// empty field before typing: the freshly opened keyboard sometimes leaves a letter in the field
			// (smoke test of 07/12: "trealcloud123"); Ctrl+A + delete clears whatever is there
			st.KeyMeta(0, keycodeA, metaCtrl) // 0 = DOWN, 1 = UP
			st.KeyMeta(1, keycodeA, metaCtrl)
			st.Press(keycodeDel)
			time.Sleep(300 * time.Millisecond)
			if err := st.Text(want); err != nil {
				return "", err
			}
			m = waitFor(6*time.Second, func(m map[string]string) bool { return m["text"] == want })
			if m["text"] == want {
				return fmt.Sprintf("%q digitado e recebido", want), nil
			}
		}
		return "", fmt.Errorf("texto chegou diferente: %q (esperado %q)", m["text"], want)
	})
	step("clipboard", false, func() (string, error) {
		if !ready {
			return "", errSkip("tela de teste não abriu")
		}
		// paste (browser → phone): full Unicode, which key-by-key typing does not do
		before := state()["text"]
		const add = " açaí ✓"
		if err := r.PasteText(ctx, st, serial, sessionID, add); err != nil {
			return "", err
		}
		m := waitFor(6*time.Second, func(m map[string]string) bool { return m["text"] == before+add })
		if m["text"] != before+add {
			return "", fmt.Errorf("colar: chegou %q (esperado %q)", m["text"], before+add)
		}
		return fmt.Sprintf("colou %q (área de transferência do perfil + tecla Colar)", add), nil
	})
	step("copy", false, func() (string, error) {
		if !ready {
			return "", errSkip("tela de teste não abriu")
		}
		// phone → computer: selects the field, presses Copy and reads the profile's clipboard
		// (Real Cloud's scrcpy-server); it must return the field's text, with accents
		want := state()["text"]
		if want == "" {
			return "", errors.New("campo de teste vazio")
		}
		st.KeyMeta(0, keycodeA, metaCtrl)
		st.KeyMeta(1, keycodeA, metaCtrl)
		time.Sleep(300 * time.Millisecond)
		t0 := time.Now()
		got, err := r.CopyText(ctx, st, serial, sessionID, true)
		if err != nil {
			return "", err
		}
		if got != want {
			return "", fmt.Errorf("copiou %q (esperado %q)", got, want)
		}
		return fmt.Sprintf("copiou %q do perfil em %.1fs (Ctrl+A, Copiar, leitura pelo app do host)", got, time.Since(t0).Seconds()), nil
	})
}

// permissionPrompt: Android's permission dialog, shown on top of an app that asks for a permission.
var permissionPrompt = map[string]bool{
	"com.android.permissioncontroller":        true,
	"com.google.android.permissioncontroller": true,
}

// android.view.KeyEvent keys used in the smoke test
const (
	keycodeA   = 29
	keycodeDel = 67
)

// agentStarted marks when the agent started (the automatic smoke test waits for the pre-warmed profile to settle).
var agentStarted = time.Now()

// maybeSmoke runs the smoke test on its own with the phone free: no report, a report from another
// agent version, or an old report (only in the early morning, so as not to occupy the phone during the day).
func (r *Registry) maybeSmoke() {
	if r.cfg.SmokeEvery <= 0 {
		return
	}
	now := time.Now()
	for _, d := range r.Snapshot() {
		// health == nil: the agent just started and has not read the phone yet
		if d.Status != StatusReady || d.Session != nil || d.Debug || d.Health == nil || r.Policy(d.Serial) == nil {
			continue
		}
		// waits for the pre-warmed profile to finish its preparation: the smoke test tests what the renter gets
		// (in a freshly created profile the 1st open of the keyboard and of the apps takes tens of seconds).
		// A phone that cannot prepare the profile runs it anyway after smokeWarmWait.
		settled := false
		r.with(d.Serial, func(dd *Device) { settled = dd.warmSettled })
		if !settled && time.Since(agentStarted) < smokeWarmWait {
			continue
		}
		s := d.Smoke
		if s != nil && s.Running {
			continue
		}
		age := time.Duration(0)
		if s != nil {
			age = now.Sub(time.UnixMilli(s.At))
		}
		switch {
		case s == nil || s.Agent != agentVersion: // never ran or new agent: run now
		case s.Retry && time.Since(r.smokeRetryFrom(d.Serial)) > smokeRetrySoon: // passing failure: again soon
		case !s.OK && age > smokeRetryFailed: // failed: try again without waiting for the early morning
		case age > r.cfg.SmokeEvery && now.Hour() >= 3 && now.Hour() < 6: // old: in the early morning
		default:
			continue
		}
		night := now.Hour() >= 3 && now.Hour() < 6
		full := s != nil && night && now.Sub(time.UnixMilli(s.FullAt)) > smokeFullEvery
		if !takeHeavy() { // a few at a time (heavySlots); the rest wait for a later tick
			continue
		}
		go func(serial string) {
			defer giveHeavy()
			if _, err := r.Smoke(context.Background(), serial, full); err != nil {
				log.Printf("%s: smoke automático: %v", serial, err)
			}
		}(d.Serial)
	}
}

/* ---------- command line: realagent smoke <serial> ---------- */

// smokeCLI asks the running agent for the smoke test (it is the one that controls the phones).
func smokeCLI(args []string) int {
	fs := flag.NewFlagSet("smoke", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:7070", "endereço do agente")
	asJSON := fs.Bool("json", false, "relatório em JSON")
	full := fs.Bool("full", false, "smoke completo: inclui o interruptor de segurança (o celular apaga o perfil sozinho; +1 min)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "uso: realagent smoke [-addr host:porta] [-json] <serial>")
		return 2
	}
	serial := fs.Arg(0)
	fmt.Fprintf(os.Stderr, "smoke test em %s (1 a 3 minutos)…\n", serial)
	q := ""
	if *full {
		q = "?full=1"
	}
	resp, err := http.Post("http://"+*addr+"/api/devices/"+url.PathEscape(serial)+"/smoke"+q, "application/json", nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agente não respondeu:", err)
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		fmt.Fprintf(os.Stderr, "erro %d: %s\n", resp.StatusCode, body)
		return 1
	}
	if *asJSON {
		os.Stdout.Write(body)
		return 0
	}
	var rep SmokeReport
	if err := json.Unmarshal(body, &rep); err != nil {
		fmt.Fprintln(os.Stderr, "resposta inválida:", err)
		return 1
	}
	icon := map[string]string{"pass": "✓", "fail": "✗", "skip": "–"}
	for _, st := range rep.Steps {
		fmt.Printf("%s %-22s %6.1fs  %s\n", icon[st.Status], st.Name, float64(st.Ms)/1000, st.Detail)
	}
	verdict := "APTO"
	if !rep.OK {
		verdict = "NÃO APTO"
	}
	fmt.Printf("\n%s: %s em %.0fs\n", rep.Serial, verdict, float64(rep.FinishedAt-rep.StartedAt)/1000)
	if !rep.OK {
		return 1
	}
	return 0
}

// imeShownOn: the keyboard window (InputMethod) is on this display, visible and with its surface shown
// (dumpsys window windows). Independent of the app receiving IME insets.
func (r *Registry) imeShownOn(ctx context.Context, serial string, display int) bool {
	out, err := r.adb.Shell(ctx, serial, "dumpsys window windows", 10*time.Second)
	if err != nil {
		return false
	}
	return imeWindowShown(out, display)
}

func imeWindowShown(dump string, display int) bool {
	in := false
	disp, visible, shown := -1, false, false
	check := func() bool { return in && disp == display && visible && shown }
	for _, l := range strings.Split(dump, "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "Window #") {
			if check() {
				return true
			}
			in = strings.HasSuffix(t, " InputMethod}:")
			disp, visible, shown = -1, false, false
			continue
		}
		if !in {
			continue
		}
		switch {
		case strings.HasPrefix(t, "mDisplayId=") && disp < 0:
			fmt.Sscanf(strings.TrimPrefix(t, "mDisplayId="), "%d", &disp)
		case t == "isVisible=true":
			visible = true
		case strings.HasPrefix(t, "Surface: shown=true"):
			shown = true
		}
	}
	return check()
}

// smokeRetryFrom: when the last run finished (s.At keeps the last pass while Retry is set).
func (r *Registry) smokeRetryFrom(serial string) time.Time {
	if rep := r.store.LoadSmoke(serial); rep != nil {
		return time.UnixMilli(rep.FinishedAt)
	}
	return time.Time{}
}
