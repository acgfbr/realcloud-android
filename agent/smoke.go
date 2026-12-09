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

// Smoke test (P0.10): diz se o celular está apto a rodar o produto de ponta a ponta. Usa o fluxo
// de verdade (sessão, perfil de trabalho, tela virtual, apps liberados, vigia, limpeza) e devolve
// um relatório por etapa. Celular reprovado ou sem smoke recente não entra no catálogo.

const (
	smokeUser        = "smoke-test"
	smokeVideoWait   = 90 * time.Second // perfil recém-criado pode demorar para desenhar o 1º quadro
	smokeAudioWait   = 10 * time.Second
	smokeAppWait     = 20 * time.Second
	smokeCleanupWait = 2 * time.Minute
	smokeRetryFailed = 30 * time.Minute
	smokeWarmWait    = 10 * time.Minute   // sem perfil pré-aquecido pronto até aqui, roda o smoke assim mesmo
	smokeSettleWait  = 3 * time.Minute    // smoke pedido: espera o pré-aquecido assentar até isto
	smokeWipeAfter   = 30 * time.Second   // prazo do interruptor no smoke completo
	smokeFullEvery   = 7 * 24 * time.Hour // smoke completo uma vez por semana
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
	Full       bool        `json:"full,omitempty"` // incluiu o interruptor de segurança
	Agent      string      `json:"agent"`
	StartedAt  int64       `json:"startedAt"`
	FinishedAt int64       `json:"finishedAt"`
	Steps      []SmokeStep `json:"steps"`
}

// SmokeStatus é o resumo que vai no estado do celular (painel e plataforma).
type SmokeStatus struct {
	OK      bool     `json:"ok"`
	At      int64    `json:"at"`
	Agent   string   `json:"agent"`
	Failed  []string `json:"failed,omitempty"`
	Running bool     `json:"running,omitempty"`
	FullAt  int64    `json:"fullAt,omitempty"` // último smoke completo aprovado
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

// errSkip marca a etapa como pulada (não reprova), com o motivo.
type errSkip string

func (e errSkip) Error() string { return string(e) }

/* ---------- armazenamento ---------- */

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

// LoadSmokeAll devolve o resumo do último smoke de cada celular.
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

/* ---------- execução ---------- */

// Smoke roda a suíte no celular. Só com o celular livre; ocupa o celular como uma sessão.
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

	// testa o que quem aluga recebe: espera o perfil pré-aquecido terminar o preparo (apps já
	// abertos uma vez). Logo depois de outra sessão ele ainda está sendo criado; sem a espera, o
	// 1º teclado e a 1ª tela de teste num perfil recém-criado levam dezenas de segundos.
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
	r.smoke[serial] = sum
	r.mu.Unlock()
	r.store.Audit("smoke_end", serial, map[string]any{"ok": rep.OK, "failed": sum.Failed, "seconds": float64(rep.FinishedAt-rep.StartedAt) / 1000})
	log.Printf("%s: smoke test %s em %.0fs (falhou: %v)", serial, map[bool]string{true: "APTO", false: "NÃO APTO"}[rep.OK], float64(rep.FinishedAt-rep.StartedAt)/1000, sum.Failed)
	return rep, nil
}

func (r *Registry) runSmoke(ctx context.Context, d Device, rep *SmokeReport, full bool) {
	serial := d.Serial
	stop := false // etapa essencial falhou: as seguintes não fazem sentido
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
	step("android", true, func() (string, error) {
		if h.SDK < 29 {
			return "", fmt.Errorf("Android %s (SDK %d): precisa de Android 10+", h.Android, h.SDK)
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

	// sessão de verdade: daqui em diante sempre encerra no fim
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
		// libera mesmo se algo acima falhou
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

// smokeSession roda as etapas que precisam da sessão aberta.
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

	// assinatura do vídeo: conta quadros e áudio até o fim das etapas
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
				if v, id := st.Display(); v && id > 0 {
					display = id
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
			if t := tops()[display]; t.Pkg == pkg && t.User == user {
				return time.Since(t0), nil
			}
			time.Sleep(500 * time.Millisecond)
		}
		t := tops()[display]
		return 0, fmt.Errorf("não apareceu na tela virtual (na frente: %s)", t.Pkg)
	}

	step("video", true, func() (string, error) {
		before := read().video
		if _, err := open(p.AllowedApps[0]); err != nil {
			return "", fmt.Errorf("abrir %s: %w", appName(p.AllowedApps[0]), err)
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
		// pacote chegando não basta: com a mídia muda no Android os pacotes vêm com silêncio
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
	step("apps", false, func() (string, error) {
		var okApps, bad []string
		for _, pkg := range p.AllowedApps {
			if dur, err := open(pkg); err != nil {
				bad = append(bad, fmt.Sprintf("%s: %v", appName(pkg), err))
			} else {
				okApps = append(okApps, fmt.Sprintf("%s %.1fs", appName(pkg), dur.Seconds()))
			}
		}
		if len(bad) > 0 {
			return strings.Join(okApps, ", "), errors.New(strings.Join(bad, "; "))
		}
		return strings.Join(okApps, ", "), nil
	})
	step("physical_screen", false, func() (string, error) {
		t := tops()[0]
		if t.Pkg != splashPkg {
			return "", fmt.Errorf("na tela física: %s (usuário %d), esperado a splash", t.Pkg, t.User)
		}
		return "só a splash na tela física", nil
	})
	r.smokeInput(ctx, serial, sess.ID, user, display, tops, step)
	step("files", false, func() (string, error) {
		// envia uma imagem de verdade para a galeria do perfil, confere na lista e lê de volta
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
			// relay fora do ar ou sem plataforma: problema nosso, não reprova o celular
			return "", errSkip(err.Error())
		}
		return detail, err
	})
	step("watchdog", false, func() (string, error) {
		// um app do perfil fora da lista do host: o vigia tem de fechar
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
			// perfil enxuto: ativa as Configurações só no perfil (some com ele na limpeza)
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
		// por último: apaga o perfil. O agente "some" (para o sinal de vida) e o próprio celular
		// tem de apagar o perfil do locatário sozinho quando o prazo vence.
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

// smokeInput testa toque, teclado e texto pelo caminho real do locatário (canal de controle do
// scrcpy) na tela de teste do app da Real Cloud, aberta dentro do perfil na tela virtual.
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
		// A tela de teste precisa estar na frente da tela virtual antes de cada toque. No 1º uso
		// do perfil depois de o agente subir, um app aberto na etapa anterior (Instagram/TikTok)
		// às vezes termina de abrir atrasado e passa na frente: nesse caso traz a tela de volta.
		want := fmt.Sprint(display)
		launch := fmt.Sprintf("am start --user %d --display %d -n %s/.TestActivity", user, display, splashPkg)
		opened := func(m map[string]string) bool { return m["alive"] == "1" && m["display"] == want }
		front := func() string { return tops()[display].Pkg }
		// abre a tela de teste e, se outro app passar na frente durante a espera (Instagram ou TikTok
		// da etapa anterior terminando de abrir atrasado), abre de novo a cada 6 s até o prazo.
		// Antes abria uma vez só e esperava: o app atrasado cobria a tela e o teste reprovava o
		// celular (03:27 e 08:55 de 08/12/2026, com o celular frio)
		bringFront := func(wait time.Duration) (map[string]string, error) {
			var m map[string]string
			var out string
			for deadline := time.Now().Add(wait); ; {
				out, _ = r.adb.Shell(ctx, serial, launch, 15*time.Second)
				m = waitFor(min(6*time.Second, time.Until(deadline)), opened)
				if opened(m) {
					time.Sleep(800 * time.Millisecond) // primeira renderização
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
		m, err := bringFront(30 * time.Second) // perfil recém-criado: a 1ª abertura pode levar dezenas de segundos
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
		// num perfil recém-criado o app de teclado abre "frio" na 1ª vez (~10 s no A06)
		m := waitFor(20*time.Second, func(m map[string]string) bool { return m["ime"] == "1" })
		if t := tops()[0]; t.Pkg != splashPkg {
			return "", fmt.Errorf("tela física mudou para %s com o teclado", t.Pkg)
		}
		if m["ime"] != "1" {
			return "", errors.New("teclado não abriu na tela virtual")
		}
		return "teclado aberto na tela virtual; tela física continua na splash", nil
	})
	step("text", false, func() (string, error) {
		if !ready {
			return "", errSkip("tela de teste não abriu")
		}
		const want = "realcloud123"
		var m map[string]string
		for try := 1; try <= 2; try++ {
			tap(st, 0.5, 0.80) // garante o foco no campo antes de digitar
			time.Sleep(time.Second)
			// campo vazio antes de digitar: o teclado recém-aberto às vezes deixa uma letra no campo
			// (smoke de 07/12: "trealcloud123"); Ctrl+A + apagar limpa o que houver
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
		// colar (navegador → celular): Unicode inteiro, o que a digitação tecla a tecla não faz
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
		// celular → computador: seleciona o campo, aperta Copiar e lê a área de transferência do
		// perfil (scrcpy-server da Real Cloud); tem de voltar o texto do campo, com acento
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

// teclas do android.view.KeyEvent usadas no smoke
const (
	keycodeA   = 29
	keycodeDel = 67
)

// agentStarted marca a subida do agente (o smoke automático espera o perfil pré-aquecido assentar).
var agentStarted = time.Now()

// maybeSmoke roda o smoke sozinho com o celular livre: sem relatório, relatório de outra versão
// do agente, ou relatório velho (só de madrugada, para não ocupar o celular de dia).
func (r *Registry) maybeSmoke() {
	if r.cfg.SmokeEvery <= 0 {
		return
	}
	now := time.Now()
	for _, d := range r.Snapshot() {
		// health == nil: o agente acabou de subir e ainda não leu o celular
		if d.Status != StatusReady || d.Session != nil || d.Debug || d.Health == nil || r.Policy(d.Serial) == nil {
			continue
		}
		// espera o perfil pré-aquecido terminar o preparo: o smoke testa o que quem aluga recebe
		// (num perfil recém-criado a 1ª abertura do teclado e dos apps leva dezenas de segundos).
		// Celular que não consegue preparar o perfil roda assim mesmo depois de smokeWarmWait.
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
		case s == nil || s.Agent != agentVersion: // nunca rodou ou agente novo: roda já
		case !s.OK && age > smokeRetryFailed: // reprovado: tenta de novo sem esperar a madrugada
		case age > r.cfg.SmokeEvery && now.Hour() >= 3 && now.Hour() < 6: // velho: de madrugada
		default:
			continue
		}
		night := now.Hour() >= 3 && now.Hour() < 6
		full := s != nil && night && now.Sub(time.UnixMilli(s.FullAt)) > smokeFullEvery
		go func(serial string) {
			if _, err := r.Smoke(context.Background(), serial, full); err != nil {
				log.Printf("%s: smoke automático: %v", serial, err)
			}
		}(d.Serial)
	}
}

/* ---------- linha de comando: realagent smoke <serial> ---------- */

// smokeCLI pede o smoke ao agente que está rodando (é ele que controla os celulares).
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
