package main

import (
	"context"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Status de um aparelho, do ponto de vista do produto.
const (
	StatusReady        = "ready"        // livre, saudável, aceita sessão
	StatusInSession    = "in_session"   // reservado para alguém
	StatusCleaning     = "cleaning"     // limpeza pós-sessão rodando
	StatusQuarantine   = "quarantine"   // limpeza falhou ou intervenção manual
	StatusHot          = "hot"          // temperatura acima do limite para nova sessão
	StatusBlocked      = "blocked"      // adb lista, mas o aparelho recusa comandos
	StatusUnauthorized = "unauthorized" // falta aceitar a chave RSA no aparelho
	StatusOffline      = "offline"      // sumiu do USB ou adb offline
)

type Session struct {
	ID        string `json:"id"`
	User      string `json:"user"`
	StartedAt int64  `json:"startedAt"`
	Debug     bool   `json:"debug,omitempty"` // aberta em modo depuração: sem privacidade
	// Regras de sessão (P0.4): sem a aba do locatário conectada a cobrança pausa; depois de
	// IdleEnd sem ninguém a sessão encerra; ExpiresAt é o limite de duração (0 = sem limite).
	PausedMs    int64 `json:"pausedMs"`              // tempo já pausado (fora da cobrança)
	PausedSince int64 `json:"pausedSince,omitempty"` // desde quando ninguém está conectado (0 = conectado)
	ExpiresAt   int64 `json:"expiresAt,omitempty"`
	// banda da sessão (bandwidth.go) e por onde o vídeo está passando: direct ou relay
	Traffic Traffic `json:"traffic"`
	Path    string  `json:"path,omitempty"`
}

type Device struct {
	Serial    string           `json:"serial"`
	AdbState  string           `json:"adbState"`
	Status    string           `json:"status"`
	Model     string           `json:"model"`
	USB       string           `json:"usb"`
	Health    *Health          `json:"health,omitempty"`
	Session   *Session         `json:"session,omitempty"`
	Error     string           `json:"error,omitempty"`
	Note      string           `json:"note,omitempty"` // motivo da quarentena, progresso da limpeza etc.
	Baseline  bool             `json:"hasBaseline"`
	Profile   *ProfileStatus   `json:"profile,omitempty"` // situação do perfil da frota (fleet.json)
	Streaming bool             `json:"streaming"`
	Viewers   int              `json:"viewers"`
	Activity  *Activity        `json:"activity,omitempty"` // apps do locatário em execução (só com sessão)
	Debug     bool             `json:"debug"`              // modo depuração: sem splash, sem perfil, sem limpeza
	Smoke     *SmokeStatus     `json:"smoke,omitempty"`    // último smoke test (P0.10)
	Identity  *SessionIdentity `json:"identity,omitempty"` // identificadores da sessão atual (perfil)
	FirstSeen int64            `json:"firstSeen"`
	LastSeen  int64            `json:"lastSeen"`

	// estado interno (não vai pro JSON)
	cleaning     bool
	quarantine   bool
	stopWatch    func()           // encerra o vigia da política do host
	lastApp      string           // último app liberado aberto na tela virtual (reabre se o vídeo reconectar)
	openedApps   []string         // apps liberados que já foram para a frente nesta sessão (marcados no seletor)
	lostAt       int64            // quando sumiu do USB com sessão aberta (ms); 0 = presente
	profileUser  int              // perfil de trabalho da sessão (0 = modelo antigo ou sem sessão)
	profilePIN   string           // senha do perfil, só em memória
	warmProfile  int              // perfil pré-aquecido esperando a próxima sessão (0 = nenhum)
	warming      bool             // preparando o perfil pré-aquecido agora
	warmSettled  bool             // o pré-aquecido terminou o preparo (apps já abertos uma vez) e está desligado
	warmTried    int64            // última tentativa de preparar (ms), para não insistir em erro
	ctrlConns    int              // abas do locatário conectadas à sessão (controle)
	prevIdentity *SessionIdentity // identidade da sessão anterior (o smoke compara)
	wipeOverride time.Duration    // smoke completo: prazo curto do interruptor nesta sessão
	noPing       bool             // smoke completo: o agente "some" (para de mandar sinal de vida)
	prewarm      bool             // abrindo os apps no perfil pré-aquecido (tela virtual sem som)
	prewarmLeaks bool             // um app do preparo foi parar na tela física (Android 13): não abre mais apps no preparo
	sessionApks  []string         // APKs que quem aluga instalou no perfil desta sessão (apkinstall.go)
}

type Registry struct {
	adb      *ADB
	store    *Store
	cfg      Config
	mu       sync.Mutex
	devices  map[string]*Device
	streams  *StreamManager
	profile  *Profile
	policies map[string]*HostPolicy  // cache de state/policies (nil = sem restrição)
	debug    map[string]bool         // aparelhos em modo depuração (state/debug)
	smoke    map[string]*SmokeStatus // último smoke test de cada aparelho (state/smoke)
	// flushTraffic conta na hora o tráfego WebRTC pendente do aparelho (chamado antes de fechar
	// a sessão, para o session_end sair com o total certo)
	flushTraffic func(serial string)
	// netProbe conecta como quem aluga, só pelo relay, à sessão aberta (etapa network do smoke)
	netProbe func(ctx context.Context, serial, sessionID string) (string, error)
	// draining: o auto-update achou um momento ocioso e vai reiniciar; sessão nova é recusada (update.go)
	draining atomic.Bool
}

func NewRegistry(adb *ADB, store *Store, cfg Config) *Registry {
	return &Registry{adb: adb, store: store, cfg: cfg, devices: map[string]*Device{}, profile: &Profile{}, policies: map[string]*HostPolicy{}, debug: store.LoadDebug(), smoke: store.LoadSmokeAll()}
}

// Snapshot devolve cópias ordenadas por serial, seguras para serializar.
func (r *Registry) Snapshot() []Device {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Device, 0, len(r.devices))
	for _, d := range r.devices {
		c := *d
		if d.Health != nil {
			h := *d.Health
			c.Health = &h
		}
		if d.Session != nil {
			s := *d.Session
			c.Session = &s
		}
		if d.Profile != nil {
			p := *d.Profile
			c.Profile = &p
		}
		if r.streams != nil {
			c.Streaming, c.Viewers = r.streams.Info(d.Serial)
		}
		c.Debug = r.debug[d.Serial]
		if s := r.smoke[d.Serial]; s != nil {
			cp := *s
			c.Smoke = &cp
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Serial < out[j].Serial })
	return out
}

func (r *Registry) Get(serial string) (Device, bool) {
	for _, d := range r.Snapshot() {
		if d.Serial == serial {
			return d, true
		}
	}
	return Device{}, false
}

// with executa fn com o aparelho travado.
func (r *Registry) with(serial string, fn func(d *Device)) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[serial]
	if ok {
		fn(d)
		r.recompute(d)
	}
	return ok
}

// recompute deriva o Status a partir do estado bruto. Chamar com r.mu travado.
func (r *Registry) recompute(d *Device) {
	switch {
	case d.AdbState == "unauthorized":
		d.Status = StatusUnauthorized
	case d.AdbState != "device":
		d.Status = StatusOffline
	case d.Error != "" && d.Health == nil:
		d.Status = StatusBlocked
	case d.quarantine:
		d.Status = StatusQuarantine
	case d.cleaning:
		d.Status = StatusCleaning
	case d.Session != nil:
		d.Status = StatusInSession
	case d.Health != nil && d.Health.BatteryTemp >= r.cfg.TempNoNewSession:
		d.Status = StatusHot
	default:
		d.Status = StatusReady
	}
}

// Run mantém a lista de aparelhos e a saúde atualizadas até ctx acabar.
func (r *Registry) Run(ctx context.Context) {
	r.pollDevices(ctx)
	r.pollHealth(ctx)
	devTick := time.NewTicker(2 * time.Second)
	healthTick := time.NewTicker(5 * time.Second)
	defer devTick.Stop()
	defer healthTick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-devTick.C:
			r.pollDevices(ctx)
		case <-healthTick.C:
			r.pollHealth(ctx)
		}
	}
}

func (r *Registry) pollDevices(ctx context.Context) {
	list, err := r.adb.Devices(ctx)
	if err != nil {
		log.Printf("adb devices: %v", err)
		return
	}
	now := time.Now().UnixMilli()
	seen := map[string]bool{}
	r.mu.Lock()
	for _, a := range list {
		seen[a.Serial] = true
		d, ok := r.devices[a.Serial]
		if !ok {
			d = &Device{Serial: a.Serial, FirstSeen: now}
			r.devices[a.Serial] = d
			log.Printf("aparelho apareceu: %s (%s, %s)", a.Serial, a.Model, a.State)
			r.store.Audit("device_seen", a.Serial, map[string]any{"model": a.Model, "state": a.State})
		}
		if d.AdbState != a.State && ok {
			log.Printf("%s: %s → %s", a.Serial, d.AdbState, a.State)
		}
		d.AdbState = a.State
		if a.Model != "" {
			d.Model = a.Model
		}
		d.USB = a.USB
		d.LastSeen = now
		d.Baseline = r.store.HasBaseline(a.Serial)
		d.quarantine = r.store.Quarantined(a.Serial) != ""
		if d.quarantine {
			d.Note = r.store.Quarantined(a.Serial)
		}
		r.recompute(d)
	}
	for serial, d := range r.devices {
		if !seen[serial] && d.AdbState != "gone" {
			log.Printf("aparelho sumiu: %s", serial)
			d.AdbState = "gone"
			d.Health = nil
			r.recompute(d)
		}
	}
	r.mu.Unlock()
	r.reconcile()
}

// reconcile marca quem sumiu com sessão aberta, encerra a sessão depois de LostGrace e limpa
// sessão órfã: o aparelho voltou (ou o agente reiniciou) com uma sessão que não está mais
// aberta. Limpa antes de aceitar outra.
func (r *Registry) reconcile() {
	now := time.Now().UnixMilli()
	r.mu.Lock()
	var orphans []string
	for serial, d := range r.devices {
		if d.AdbState != "device" {
			if d.Session != nil && d.lostAt == 0 {
				d.lostAt = now
				log.Printf("%s: sumiu com a sessão %s aberta; encerra em %s se não voltar", serial, d.Session.ID, r.cfg.LostGrace)
			}
			continue
		}
		d.lostAt = 0
		if d.Session == nil && !d.cleaning && !d.quarantine && r.store.ActiveSession(serial) != "" {
			d.cleaning = true
			d.Note = "limpando sessão que ficou pendente"
			r.recompute(d)
			orphans = append(orphans, serial)
		}
	}
	r.mu.Unlock()
	for _, serial := range orphans {
		id := r.store.ActiveSession(serial)
		log.Printf("%s: limpando sessão pendente %s", serial, id)
		r.store.Audit("orphan_cleanup", serial, map[string]any{"session": id})
		go r.cleanup(context.Background(), serial, id)
	}
	r.expireLost()
	r.expireSessions()
	r.maybeSmoke()
	// aparelho de host livre: deixa um perfil pré-aquecido esperando a próxima sessão
	for _, d := range r.Snapshot() {
		if d.Status == StatusReady && d.Session == nil && !d.Debug && r.Policy(d.Serial) != nil {
			go r.warmUp(d.Serial)
		}
	}
}

// expireLost encerra a sessão de aparelho que sumiu do USB há mais que LostGrace (desplugou,
// desligou, resetou). A limpeza roda quando ele voltar.
func (r *Registry) expireLost() {
	if r.cfg.LostGrace <= 0 {
		return
	}
	now := time.Now().UnixMilli()
	for _, d := range r.Snapshot() {
		if d.Session == nil {
			continue
		}
		var lostAt int64
		r.with(d.Serial, func(dd *Device) { lostAt = dd.lostAt })
		if lostAt > 0 && time.Duration(now-lostAt)*time.Millisecond >= r.cfg.LostGrace {
			r.endSession(d.Serial, d.Session.ID, "lost")
		}
	}
}

func (r *Registry) pollHealth(ctx context.Context) {
	var wg sync.WaitGroup
	for _, d := range r.Snapshot() {
		if d.AdbState != "device" {
			continue
		}
		wg.Add(1)
		go func(serial string) {
			defer wg.Done()
			h, err := r.readHealth(ctx, serial)
			r.with(serial, func(d *Device) {
				if err != nil {
					d.Error = humanizeAdbError(err)
					d.Health = nil
					return
				}
				d.Error = ""
				d.Health = h
				if h.Model != "" {
					d.Model = h.Model
				}
			})
			// linha de base automática só depois que os apps pararem de mudar (ver baseline.go)
			if err == nil && !r.store.HasBaseline(serial) {
				r.maybeAutoBaseline(ctx, serial)
			}
		}(d.Serial)
	}
	wg.Wait()
}

func humanizeAdbError(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "closed"):
		return "o aparelho recusou o comando (error: closed). Desbloqueie a tela, desligue o Bloqueador automático e reautorize a depuração USB."
	case strings.Contains(msg, "unauthorized"):
		return "aceite a chave RSA na tela do aparelho"
	case strings.Contains(msg, "timeout"):
		return "o aparelho não respondeu a tempo"
	}
	return msg
}
