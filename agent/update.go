package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Auto-update do agente (macOS, Linux e Windows). O agente olha https://real.cloud/agent/latest/VERSION
// a cada ~6 h (com sorteio, para a frota não baixar junto) e quando a plataforma avisa que saiu
// versão nova ({"t":"update"} no WebSocket, platform/src/agent.ts). Regras de segurança:
//
//   - só se atualiza o binário de release (agent/release.sh grava releaseBuild=1) que está na pasta
//     do instalador (installDir); build de desenvolvimento (agent/bin/realagent) nunca se troca.
//     REALCLOUD_NO_AUTOUPDATE=1 ou -auto-update=false desligam.
//   - o binário novo só é aceito com o SHA-256 batendo com o SHA256SUMS (sem a linha: recusa) e se
//     ele rodar neste computador (`realagent version` devolve a versão anunciada).
//   - a troca espera um momento ocioso: nenhum celular em sessão, limpeza, instalação de app do
//     perfil ou preparo de perfil, por updateIdleFor seguidos; nesse instante o agente recusa
//     sessão nova (draining) até sair.
//   - o binário anterior fica como realagent.prev; o novo entra em "teste": se não conversar com a
//     plataforma em updateTrial (com a internet funcionando) ou cair em loop ao subir, volta o
//     anterior e a versão fica marcada como ruim por updateBadFor.
//   - reinício pelo gerenciador: troca o processo no lugar (macOS/Linux, mesmo PID para o
//     launchd/systemd) ou o ajudante sobe a tarefa agendada de novo (Windows, proc_windows.go).

// tempo ocioso exigido antes de trocar e intervalo de conferência (variáveis para os testes)
var (
	updateIdleFor  = time.Minute
	updateIdlePoll = 10 * time.Second
)

// releaseBuild vem do -ldflags "-X main.releaseBuild=1" do agent/release.sh.
var releaseBuild = ""

const (
	updateBaseURL     = "https://real.cloud/agent/latest"
	updateEvery       = 6 * time.Hour
	updateJitter      = time.Hour
	updateFirstMin    = 3 * time.Minute // depois de subir, primeira olhada entre 3 e 15 min
	updateFirstMax    = 15 * time.Minute
	updateKickDelay   = 10 * time.Minute // aviso da plataforma: espera sorteada até isto (frota não baixa junto)
	updateTrial       = 10 * time.Minute // a versão nova precisa conversar com a plataforma até aqui
	updateMaxStarts   = 5                // subidas sem conectar (loop de queda) antes de voltar
	updateBadFor      = 24 * time.Hour   // versão que voltou: só tenta de novo depois disto
	updateMaxBinary   = 200 << 20
	updateStateFile   = "update.json"
	updateVersionWait = 20 * time.Second
)

type updateState struct {
	Phase     string `json:"phase"` // "trial" (versão nova em teste), "ok", "rolled_back"
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	SwappedAt int64  `json:"swappedAt,omitempty"` // ms
	Deadline  int64  `json:"deadline,omitempty"`  // ms: até quando a versão nova precisa conectar
	Starts    int    `json:"starts,omitempty"`    // quantas vezes a versão em teste subiu
	Bad       string `json:"bad,omitempty"`       // versão que voltou
	BadAt     int64  `json:"badAt,omitempty"`
	Note      string `json:"note,omitempty"`
}

/* ---------- decisões (puras, testadas em update_test.go) ---------- */

// parseVersion "0.14.3" → [0 14 3]; nil se não for uma versão.
func parseVersion(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return nil
	}
	out := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil
		}
		out[i] = n
	}
	return out
}

// newerVersion: a é mais nova que b (as duas precisam ser versões válidas).
func newerVersion(a, b string) bool {
	va, vb := parseVersion(a), parseVersion(b)
	if va == nil || vb == nil {
		return false
	}
	for i := 0; i < max(len(va), len(vb)); i++ {
		x, y := 0, 0
		if i < len(va) {
			x = va[i]
		}
		if i < len(vb) {
			y = vb[i]
		}
		if x != y {
			return x > y
		}
	}
	return false
}

// shouldUpdate: a versão publicada é mais nova e não é a que acabou de voltar.
func shouldUpdate(current, latest string, st updateState, now time.Time) bool {
	if !newerVersion(latest, current) {
		return false
	}
	if st.Bad == strings.TrimSpace(latest) && now.Sub(time.UnixMilli(st.BadAt)) < updateBadFor {
		return false
	}
	return true
}

// expectedSum acha o SHA-256 do arquivo no SHA256SUMS (formato do shasum: "<hex>  <nome>").
func expectedSum(sums []byte, name string) (string, error) {
	for _, line := range strings.Split(string(sums), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			if len(f[0]) != 64 {
				return "", fmt.Errorf("SHA256SUMS: linha de %s inválida", name)
			}
			if _, err := hex.DecodeString(f[0]); err != nil {
				return "", fmt.Errorf("SHA256SUMS: linha de %s inválida", name)
			}
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("%s não está no SHA256SUMS", name)
}

// verifySum recusa o binário sem linha no SHA256SUMS ou com hash diferente.
func verifySum(sums []byte, name string, data []byte) error {
	want, err := expectedSum(sums, name)
	if err != nil {
		return err
	}
	h := sha256.Sum256(data)
	if got := hex.EncodeToString(h[:]); got != want {
		return fmt.Errorf("SHA-256 de %s não confere (%s, esperado %s)", name, got, want)
	}
	return nil
}

// busyReason diz o que impede trocar o agente agora ("" = ocioso).
func busyReason(devs []Device) string {
	for _, d := range devs {
		switch {
		case d.Session != nil:
			return d.Serial + " em sessão"
		case d.cleaning || d.Status == StatusCleaning:
			return d.Serial + " em limpeza"
		case d.Profile != nil && d.Profile.Installing != "":
			return d.Serial + " instalando " + d.Profile.Installing
		case d.warming || d.prewarm:
			return d.Serial + " preparando o perfil"
		}
	}
	return ""
}

// trialAction decide o que fazer com a versão em teste: "confirm" (conversou com a plataforma),
// "rollback", ou "wait". Sem internet a culpa não é da versão nova: espera.
func trialAction(st updateState, version string, now time.Time, connected, netOK bool) string {
	if st.Phase != "trial" || st.To != version {
		return "none"
	}
	if connected {
		return "confirm"
	}
	if st.Starts > updateMaxStarts {
		return "rollback"
	}
	if now.Before(time.UnixMilli(st.Deadline)) {
		return "wait"
	}
	if !netOK {
		return "wait"
	}
	return "rollback"
}

// selfUpdateAllowed: só o binário de release, na pasta do instalador, sem opt-out.
func selfUpdateAllowed(release, exe, dir, goos string, optOut bool) (bool, string) {
	switch {
	case optOut:
		return false, "desligado (REALCLOUD_NO_AUTOUPDATE ou -auto-update=false)"
	case release != "1":
		return false, "build de desenvolvimento"
	case dir == "" || exe == "":
		return false, "pasta do instalador desconhecida"
	}
	same := filepath.Clean(filepath.Dir(exe)) == filepath.Clean(dir)
	if goos == "windows" {
		same = strings.EqualFold(filepath.Clean(filepath.Dir(exe)), filepath.Clean(dir))
	}
	if !same || !strings.EqualFold(filepath.Base(exe), exeName(goos)) {
		return false, "binário fora da pasta do instalador (" + exe + ")"
	}
	return true, ""
}

// argValue lê "-nome valor" ou "-nome=valor" de uma linha de comando do agente.
func argValue(args []string, name string) string {
	for i, a := range args {
		a = strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-")
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v
		}
	}
	return ""
}

/* ---------- o atualizador ---------- */

type Updater struct {
	base    string
	dir     string // pasta do instalador
	exe     string // binário em uso (dir/realagent[.exe])
	goos    string
	arch    string
	reg     *Registry
	client  *http.Client
	restart func(exe string) // pede ao main para encerrar e subir este binário
	kick    chan string

	mu        sync.Mutex
	st        updateState
	connected bool
	upOnce    sync.Once
	upCh      chan struct{}
}

// NewUpdater devolve nil (com o motivo no log) quando este agente não pode se atualizar.
func NewUpdater(reg *Registry, optOut bool, restart func(string)) *Updater {
	dir, _ := installDir()
	exe, err := os.Executable()
	if err == nil {
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
	}
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = d
	}
	if ok, why := selfUpdateAllowed(releaseBuild, exe, dir, runtime.GOOS, optOut); !ok {
		log.Printf("atualização automática: desligada (%s)", why)
		return nil
	}
	base := updateBaseURL
	if b := strings.TrimRight(os.Getenv("REALCLOUD_UPDATE_BASE"), "/"); b != "" {
		base = b
	}
	u := &Updater{base: base, dir: dir, exe: exe, goos: runtime.GOOS, arch: runtime.GOARCH, reg: reg,
		client: &http.Client{Timeout: 5 * time.Minute}, restart: restart, kick: make(chan string, 1), upCh: make(chan struct{})}
	u.st = u.load()
	return u
}

func (u *Updater) statePath() string { return filepath.Join(u.dir, updateStateFile) }
func (u *Updater) prevPath() string {
	return filepath.Join(u.dir, strings.Replace(exeName(u.goos), "realagent", "realagent.prev", 1))
}
func (u *Updater) newPath() string {
	return filepath.Join(u.dir, strings.Replace(exeName(u.goos), "realagent", "realagent.new", 1))
}
func (u *Updater) badPath() string {
	return filepath.Join(u.dir, strings.Replace(exeName(u.goos), "realagent", "realagent.bad", 1))
}
func (u *Updater) assetName() string {
	n := "realagent-" + u.goos + "-" + u.arch
	if u.goos == "windows" {
		n += ".exe"
	}
	return n
}

func (u *Updater) load() updateState {
	var st updateState
	if b, err := os.ReadFile(u.statePath()); err == nil {
		json.Unmarshal(b, &st)
	}
	return st
}

func (u *Updater) save(st updateState) {
	u.mu.Lock()
	u.st = st
	u.mu.Unlock()
	b, _ := json.MarshalIndent(st, "", "  ")
	tmp := u.statePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		os.Rename(tmp, u.statePath())
	}
}

func (u *Updater) state() updateState {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.st
}

// Connected: a plataforma respondeu pelo caminho dos comandos (batimento): a versão está boa.
func (u *Updater) Connected() {
	if u == nil {
		return
	}
	u.upOnce.Do(func() {
		u.mu.Lock()
		u.connected = true
		u.mu.Unlock()
		close(u.upCh)
	})
}

// Notify: a plataforma avisou que saiu a versão v.
func (u *Updater) Notify(v string) {
	if u == nil || !newerVersion(v, agentVersion) {
		return
	}
	select {
	case u.kick <- v:
	default:
	}
}

func (u *Updater) Run(ctx context.Context) {
	log.Printf("atualização automática: ligada (%s, %s/%s, pasta %s)", agentVersion, u.goos, u.arch, u.dir)
	if !u.startTrial(ctx) {
		return // voltou para a versão anterior: o main reinicia
	}
	wait := updateFirstMin + time.Duration(mrand.Int64N(int64(updateFirstMax-updateFirstMin)))
	for {
		select {
		case <-ctx.Done():
			return
		case v := <-u.kick:
			d := time.Duration(mrand.Int64N(int64(updateKickDelay)))
			log.Printf("atualização: a plataforma avisou da versão %s; olho em %s", v, d.Round(time.Second))
			select {
			case <-ctx.Done():
				return
			case <-time.After(d):
			}
		case <-time.After(wait):
		}
		if done := u.check(ctx); done {
			return
		}
		wait = updateEvery - updateJitter + time.Duration(mrand.Int64N(int64(2*updateJitter)))
	}
}

// startTrial cuida da versão em teste ao subir. false = vai voltar para a anterior (não seguir).
func (u *Updater) startTrial(ctx context.Context) bool {
	st := u.state()
	if st.Phase != "trial" {
		return true
	}
	if st.To != agentVersion {
		if st.From == agentVersion {
			// a versão anterior está rodando de novo com o teste aberto (voltaram à mão)
			log.Printf("atualização: %s não ficou (rodando %s de novo); marco %s como ruim", st.To, agentVersion, st.To)
			st.Phase, st.Bad, st.BadAt, st.Note = "rolled_back", st.To, time.Now().UnixMilli(), "voltou fora do agente"
		} else {
			st.Phase, st.Note = "ok", "teste de outra versão"
		}
		u.save(st)
		return true
	}
	st.Starts++
	u.save(st)
	log.Printf("atualização: %s em teste (subida %d); precisa conversar com a plataforma até %s",
		agentVersion, st.Starts, time.UnixMilli(st.Deadline).Format("15:04:05"))
	if st.Starts > updateMaxStarts {
		log.Printf("atualização: %s subiu %d vezes sem conectar: voltando", agentVersion, st.Starts)
		return !u.rollback(ctx, "caiu ao subir")
	}
	go u.watchTrial(ctx)
	return true
}

func (u *Updater) watchTrial(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		u.mu.Lock()
		connected := u.connected
		u.mu.Unlock()
		st := u.state()
		netOK := true
		if !connected && time.Now().After(time.UnixMilli(st.Deadline)) {
			netOK = u.netOK(ctx)
		}
		switch trialAction(st, agentVersion, time.Now(), connected, netOK) {
		case "confirm":
			st.Phase, st.Note = "ok", "conectou à plataforma"
			u.save(st)
			log.Printf("atualização: %s conectou à plataforma; fica (a anterior continua em %s)", agentVersion, u.prevPath())
			return
		case "rollback":
			log.Printf("atualização: %s não conectou à plataforma em %s com a internet funcionando: voltando para %s", agentVersion, updateTrial, st.From)
			u.rollback(ctx, "não conectou à plataforma")
			return
		case "none":
			return
		}
		if !netOK {
			log.Printf("atualização: %s ainda sem plataforma, mas a internet também não responde; espero", agentVersion)
		}
		select {
		case <-ctx.Done():
			return
		case <-u.upCh:
		case <-t.C:
		}
	}
}

func (u *Updater) netOK(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := u.fetch(ctx, "VERSION", 64)
	return err == nil
}

// rollback volta o binário anterior e reinicia. true = reinício pedido.
func (u *Updater) rollback(ctx context.Context, why string) bool {
	st := u.state()
	if _, err := os.Stat(u.prevPath()); err != nil {
		log.Printf("atualização: sem %s para voltar (%v); fico em %s", u.prevPath(), err, agentVersion)
		st.Phase, st.Note = "ok", "sem binário anterior"
		u.save(st)
		return false
	}
	if !u.waitIdle(ctx) {
		return false
	}
	os.Remove(u.badPath())
	if err := os.Rename(u.exe, u.badPath()); err != nil {
		log.Printf("atualização: voltar: tirar %s: %v", u.exe, err)
		u.reg.draining.Store(false)
		return false
	}
	if err := os.Rename(u.prevPath(), u.exe); err != nil {
		log.Printf("atualização: voltar: repor %s: %v", u.exe, err)
		os.Rename(u.badPath(), u.exe)
		u.reg.draining.Store(false)
		return false
	}
	st.Phase, st.Bad, st.BadAt, st.Note = "rolled_back", agentVersion, time.Now().UnixMilli(), why
	u.save(st)
	log.Printf("atualização: voltei para %s (%s ficou em %s); reiniciando", st.From, agentVersion, u.badPath())
	u.restart(u.exe)
	return true
}

func (u *Updater) fetch(ctx context.Context, name string, limit int64) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.base+"/"+name, nil)
	req.Header.Set("User-Agent", "realagent/"+agentVersion)
	req.Header.Set("Cache-Control", "no-cache")
	res, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", name, res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s maior que o esperado", name)
	}
	return b, nil
}

// check olha a versão publicada e, se for nova, baixa, confere, espera ociosidade e troca.
// true = reinício pedido.
func (u *Updater) check(ctx context.Context) bool {
	if st := u.state(); st.Phase == "trial" {
		return false // ainda testando a versão atual
	}
	vb, err := u.fetch(ctx, "VERSION", 64)
	if err != nil {
		log.Printf("atualização: olhar a versão publicada: %v", err)
		return false
	}
	latest := strings.TrimSpace(string(vb))
	if !shouldUpdate(agentVersion, latest, u.state(), time.Now()) {
		if newerVersion(latest, agentVersion) {
			log.Printf("atualização: %s publicada, mas voltou há menos de %s; fico em %s", latest, updateBadFor, agentVersion)
		}
		return false
	}
	log.Printf("atualização: %s → %s; baixando %s", agentVersion, latest, u.assetName())
	sums, err := u.fetch(ctx, "SHA256SUMS", 64<<10)
	if err != nil {
		log.Printf("atualização: baixar o SHA256SUMS: %v (não atualizo sem conferir)", err)
		return false
	}
	if _, err := expectedSum(sums, u.assetName()); err != nil {
		log.Printf("atualização: %v (não atualizo sem conferir)", err)
		return false
	}
	bin, err := u.fetch(ctx, u.assetName(), updateMaxBinary)
	if err != nil {
		log.Printf("atualização: baixar %s: %v", u.assetName(), err)
		return false
	}
	if err := verifySum(sums, u.assetName(), bin); err != nil {
		log.Printf("atualização: recusada: %v", err)
		return false
	}
	log.Printf("atualização: %s conferido (SHA-256 ok, %d MB)", u.assetName(), len(bin)>>20)
	if err := u.stage(ctx, bin, latest); err != nil {
		log.Printf("atualização: recusada: %v", err)
		os.Remove(u.newPath())
		return false
	}
	log.Printf("atualização: %s pronto; esperando os celulares ficarem livres", latest)
	if !u.waitIdle(ctx) {
		os.Remove(u.newPath())
		return false
	}
	if err := u.swap(latest); err != nil {
		log.Printf("atualização: trocar o binário: %v", err)
		u.reg.draining.Store(false)
		return false
	}
	log.Printf("atualização: %s instalado (anterior em %s); reiniciando", latest, u.prevPath())
	u.restart(u.exe)
	return true
}

// stage grava o binário novo ao lado e confirma que ele roda aqui e é a versão anunciada.
func (u *Updater) stage(ctx context.Context, bin []byte, latest string) error {
	if err := os.WriteFile(u.newPath(), bin, 0o755); err != nil {
		return err
	}
	vctx, cancel := context.WithTimeout(ctx, updateVersionWait)
	defer cancel()
	out, err := noWindow(exec.CommandContext(vctx, u.newPath(), "version")).Output()
	if err != nil {
		return fmt.Errorf("o binário novo não rodou neste computador: %v", err)
	}
	if got := strings.TrimSpace(string(bytes.TrimSpace(out))); got != latest {
		return fmt.Errorf("o binário novo diz ser %q, esperado %q", got, latest)
	}
	return nil
}

// swap: atual → .prev, novo → atual (no Windows dá para renomear o .exe em uso). Grava o teste.
func (u *Updater) swap(latest string) error {
	os.Remove(u.prevPath())
	if err := os.Rename(u.exe, u.prevPath()); err != nil {
		return err
	}
	if err := os.Rename(u.newPath(), u.exe); err != nil {
		os.Rename(u.prevPath(), u.exe)
		return err
	}
	now := time.Now()
	st := u.state()
	u.save(updateState{Phase: "trial", From: agentVersion, To: latest, SwappedAt: now.UnixMilli(),
		Deadline: now.Add(updateTrial).UnixMilli(), Bad: st.Bad, BadAt: st.BadAt})
	return nil
}

// waitIdle espera updateIdleFor seguidos sem nada rodando nos celulares; aí trava sessão nova
// (draining) e confere de novo. true = pode trocar (com draining ligado).
func (u *Updater) waitIdle(ctx context.Context) bool {
	var idleSince time.Time
	lastWhy := ""
	t := time.NewTicker(updateIdlePoll)
	defer t.Stop()
	for {
		why := busyReason(u.reg.Snapshot())
		switch {
		case why != "":
			idleSince = time.Time{}
			if why != lastWhy {
				log.Printf("atualização: esperando (%s)", why)
			}
		case idleSince.IsZero():
			idleSince = time.Now()
		case time.Since(idleSince) >= updateIdleFor:
			u.reg.draining.Store(true)
			if why := busyReason(u.reg.Snapshot()); why == "" {
				log.Printf("atualização: celulares livres há %s; sessões novas recusadas até reiniciar", updateIdleFor)
				return true
			}
			u.reg.draining.Store(false)
			idleSince = time.Time{}
		}
		lastWhy = why
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
}

var errDraining = errors.New("agente atualizando: tente em instantes")
