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

// Agent auto-update (macOS, Linux and Windows). The agent checks https://real.cloud/agent/latest/VERSION
// every ~6 h (randomized, so the fleet does not download at the same time) and when the platform announces a
// new version ({"t":"update"} on the WebSocket, platform/src/agent.ts). Safety rules:
//
//   - only the release binary (agent/release.sh sets releaseBuild=1) sitting in the installer's folder
//     (installDir) is updated; a development build (agent/bin/realagent) is never replaced.
//     REALCLOUD_NO_AUTOUPDATE=1 or -auto-update=false turn it off.
//   - the new binary is only accepted if its SHA-256 matches SHA256SUMS (no line: refused) and if
//     it runs on this computer (`realagent version` returns the announced version).
//   - the swap waits for an idle moment: no phone in a session, cleanup, profile app install
//     or profile preparation, for updateIdleFor in a row; at that point the agent refuses
//     new sessions (draining) until it exits.
//   - the previous binary is kept as realagent.prev; the new one goes into "trial": if it does not talk to
//     the platform within updateTrial (with the internet working) or crash-loops on startup, the previous
//     one comes back and the version is marked bad for updateBadFor.
//   - restart through the service manager: replaces the process in place (macOS/Linux, same PID for
//     launchd/systemd) or the helper starts the scheduled task again (Windows, proc_windows.go).

// idle time required before swapping, and the polling interval (variables for the tests)
var (
	updateIdleFor  = time.Minute
	updateIdlePoll = 10 * time.Second
)

// releaseBuild comes from agent/release.sh's -ldflags "-X main.releaseBuild=1".
var releaseBuild = ""

const (
	updateBaseURL     = "https://real.cloud/agent/latest"
	updateEvery       = 6 * time.Hour
	updateJitter      = time.Hour
	updateFirstMin    = 3 * time.Minute // after starting, first check between 3 and 15 min
	updateFirstMax    = 15 * time.Minute
	updateKickDelay   = 10 * time.Minute // platform notice: random wait up to this (fleet does not download at once)
	updateTrial       = 10 * time.Minute // the new version must talk to the platform within this
	updateMaxStarts   = 5                // starts without connecting (crash loop) before rolling back
	updateBadFor      = 24 * time.Hour   // rolled-back version: only retried after this
	updateMaxBinary   = 200 << 20
	updateStateFile   = "update.json"
	updateVersionWait = 20 * time.Second
)

type updateState struct {
	Phase     string `json:"phase"` // "trial" (new version on trial), "ok", "rolled_back"
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	SwappedAt int64  `json:"swappedAt,omitempty"` // ms
	Deadline  int64  `json:"deadline,omitempty"`  // ms: deadline for the new version to connect
	Starts    int    `json:"starts,omitempty"`    // how many times the trial version started
	Bad       string `json:"bad,omitempty"`       // rolled-back version
	BadAt     int64  `json:"badAt,omitempty"`
	Note      string `json:"note,omitempty"`
}

/* ---------- decisions (pure, tested in update_test.go) ---------- */

// parseVersion "0.14.3" → [0 14 3]; nil if it is not a version.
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

// newerVersion: a is newer than b (both must be valid versions).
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

// shouldUpdate: the published version is newer and is not the one that was just rolled back.
func shouldUpdate(current, latest string, st updateState, now time.Time) bool {
	if !newerVersion(latest, current) {
		return false
	}
	if st.Bad == strings.TrimSpace(latest) && now.Sub(time.UnixMilli(st.BadAt)) < updateBadFor {
		return false
	}
	return true
}

// expectedSum finds the file's SHA-256 in SHA256SUMS (shasum format: "<hex>  <name>").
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

// verifySum refuses a binary with no line in SHA256SUMS or with a different hash.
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

// busyReason says what prevents swapping the agent now ("" = idle).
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

// trialAction decides what to do with the trial version: "confirm" (talked to the platform),
// "rollback", or "wait". Without internet it is not the new version's fault: wait.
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

// selfUpdateAllowed: only the release binary, in the installer's folder, without opt-out.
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

// argValue reads "-name value" or "-name=value" from an agent command line.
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

/* ---------- the updater ---------- */

type Updater struct {
	base    string
	dir     string // installer's folder
	exe     string // binary in use (dir/realagent[.exe])
	goos    string
	arch    string
	reg     *Registry
	client  *http.Client
	restart func(exe string) // asks main to exit and start this binary
	kick    chan string

	mu        sync.Mutex
	st        updateState
	connected bool
	upOnce    sync.Once
	upCh      chan struct{}
}

// NewUpdater returns nil (logging the reason) when this agent cannot update itself.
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

// Connected: the platform answered over the command path (heartbeat): the version is good.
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

// Notify: the platform announced that version v is out.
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
		return // rolled back to the previous version: main restarts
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

// startTrial handles the trial version on startup. false = rolling back to the previous one (do not continue).
func (u *Updater) startTrial(ctx context.Context) bool {
	st := u.state()
	if st.Phase != "trial" {
		return true
	}
	if st.To != agentVersion {
		if st.From == agentVersion {
			// the previous version is running again with the trial still open (rolled back by hand)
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

// rollback restores the previous binary and restarts. true = restart requested.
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

// check looks at the published version and, if it is new, downloads, verifies, waits for idleness and swaps.
// true = restart requested.
func (u *Updater) check(ctx context.Context) bool {
	if st := u.state(); st.Phase == "trial" {
		return false // still testing the current version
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

// stage writes the new binary alongside and confirms that it runs here and is the announced version.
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

// swap: current → .prev, new → current (on Windows the .exe in use can be renamed). Records the trial.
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

// waitIdle waits for updateIdleFor in a row with nothing running on the phones; then blocks new sessions
// (draining) and checks again. true = may swap (with draining on).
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
