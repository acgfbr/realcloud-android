package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Conexão de saída com a plataforma (P0.5): o agente abre um WebSocket para o Durable Object do
// host na Cloudflare, manda o estado dos celulares e recebe os comandos (abrir/fechar sessão,
// política, modo depuração). O host não precisa abrir porta nenhuma para isso.
// Protocolo descrito em platform/src/protocol.ts.

const agentVersion = "0.14.7"

const (
	platformPing = 20 * time.Second // "ping" em texto; o Durable Object responde "pong" sem acordar
	// batimento pelo caminho dos comandos: o "pong" automático continua chegando mesmo quando a
	// plataforma não consegue mais mandar comandos por esta conexão (08/12/2026: socket velho no
	// Durable Object depois de deploy/reconexão). Sem "hb" de volta por platformHBDead, reconecta.
	platformHB       = time.Minute
	platformHBDead   = 3*time.Minute + 30*time.Second
	platformResend   = 30 * time.Second // reenvia o estado mesmo sem mudança
	platformPoll     = 2 * time.Second  // olha o estado local procurando mudança
	platformMaxRetry = time.Minute
	auditBatch       = 200              // eventos por mensagem
	auditAckTimeout  = 30 * time.Second // sem confirmação, reenvia (a plataforma ignora repetidos)
)

type Platform struct {
	url     string
	token   string
	reg     *Registry
	cfg     Config
	rtc     *RTC        // vídeo direto: a plataforma repassa a oferta do navegador de quem aluga
	portmap *PortMapper // como o host é alcançado de fora (vai para a plataforma testar)
	ice     iceWaiter   // pedidos de credencial do relay (smoke test, netprobe.go)
	speed   speedResult // velocidade de envio (speedtest.go)
	speedGo sync.Once
	xfers   fileXfers // arquivos pela API REST
	// auto-update (update.go): a plataforma respondeu o batimento (conexão boa) e avisou de versão nova
	OnUp     func()
	OnUpdate func(version string)
}

// platformDevice é o que a plataforma recebe de cada celular (sem telemetria detalhada).
type platformDevice struct {
	Serial      string  `json:"serial"`
	Status      string  `json:"status"`
	Model       string  `json:"model"`
	Android     string  `json:"android,omitempty"`
	BatteryPct  int     `json:"batteryPct,omitempty"`
	BatteryTemp float64 `json:"batteryTemp,omitempty"`
	// carregando: a plataforma avisa o host de bateria baixa sem carregar (src/alertrules.ts)
	Charging *bool `json:"charging,omitempty"`
	// aperto do celular para o painel do host: memória livre (MB) e estado térmico do Android
	RAMFreeMB     int          `json:"ramFreeMb,omitempty"`
	RAMTotalMB    int          `json:"ramTotalMb,omitempty"` // memória total: o catálogo mostra (4 GB, 8 GB) e o preço pode variar
	ThermalStatus int          `json:"thermalStatus,omitempty"`
	Debug         bool         `json:"debug"`
	HasPolicy     bool         `json:"hasPolicy"`
	AllowedApps   []string     `json:"allowedApps,omitempty"`
	PriceCents    int          `json:"priceCentsPerMinute,omitempty"` // preço do host (0 = padrão)
	Installed     []string     `json:"installedApps,omitempty"`       // apps instalados que o host pode liberar (painel do host)
	Apps          []HostApp    `json:"apps,omitempty"`                // os mesmos, com nome e categoria (catalog.go)
	Session       *Session     `json:"session,omitempty"`
	Smoke         *SmokeStatus `json:"smoke,omitempty"`
}

type platformCmd struct {
	T       string          `json:"t"`
	ID      string          `json:"id"`
	Cmd     string          `json:"cmd"`
	Serial  string          `json:"serial"`
	User    string          `json:"user"`
	Session string          `json:"session"`
	On      bool            `json:"on"`
	Policy  json.RawMessage `json:"policy"`
	IDs     []string        `json:"ids"`     // ack da auditoria
	SDP     string          `json:"sdp"`     // webrtc_offer
	Msg     json.RawMessage `json:"msg"`     // control: a mesma mensagem do canal de controle (API REST, MCP)
	Package string          `json:"package"` // icon: o app
	// arquivos pela API (filexfer.go)
	Xfer   string `json:"xfer"`
	Seq    int    `json:"seq"`
	Data   []byte `json:"data"` // base64 no JSON
	Name   string `json:"name"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	Last   bool   `json:"last"`
	Coll   string `json:"collection"`
	FileID int64  `json:"fileId"`
	Offset int64  `json:"offset"`
	// apk_put: pacotes que a plataforma nunca deixa instalar (exato ou prefixo terminado em ".")
	Deny []string `json:"deny"`
	// resposta ao ice_req (credencial curta do relay para o smoke test)
	IceServers []iceServerJSON `json:"iceServers"`
	Version    string          `json:"version"` // update: versão nova do agente publicada
}

type platformRes struct {
	T     string `json:"t"`
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"`
}

// loadPlatformToken lê o token do host do ambiente ou de um arquivo (nunca da linha de comando,
// que aparece no `ps`).
func loadPlatformToken(path string) (string, error) {
	if t := strings.TrimSpace(os.Getenv("REALCLOUD_PLATFORM_TOKEN")); t != "" {
		return t, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("token do host: defina REALCLOUD_PLATFORM_TOKEN ou grave em %s", path)
	}
	return strings.TrimSpace(string(b)), nil
}

func (p *Platform) Run(ctx context.Context) {
	p.speedGo.Do(func() { go p.runSpeedTests() })
	backoff := time.Second
	for ctx.Err() == nil {
		t0 := time.Now()
		err := p.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(t0) > time.Minute {
			backoff = time.Second // ficou conectado um tempo: recomeça a espera do zero
		}
		wait := backoff + time.Duration(mrand.Int64N(int64(backoff/2)+1))
		log.Printf("plataforma: desconectado (%v); tentando de novo em %s", err, wait.Round(100*time.Millisecond))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, platformMaxRetry)
	}
}

func (p *Platform) session(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dctx, dcancel := context.WithTimeout(ctx, 15*time.Second)
	c, resp, err := websocket.Dial(dctx, p.url, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + p.token}},
	})
	dcancel()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return errors.New("token do host recusado pela plataforma")
		}
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(8 << 20) // pedaços de arquivo da API (4 MB em base64, filexfer.go)

	send := func(v any) error {
		b, _ := json.Marshal(v)
		wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
		defer wcancel()
		return c.Write(wctx, websocket.MessageText, b)
	}
	hostname, _ := os.Hostname()
	if err := send(map[string]string{"t": "hello", "agent": "realagent", "version": agentVersion, "hostname": hostname}); err != nil {
		return err
	}
	log.Printf("plataforma: conectado em %s", p.url)
	p.ice.attach(send)
	defer p.ice.detach()

	var lastHB atomic.Int64 // último batimento devolvido pela plataforma (conta desde a conexão)
	lastHB.Store(time.Now().UnixNano())

	// envio do estado: na hora, quando muda e a cada platformResend
	go func() {
		defer cancel()
		poll := time.NewTicker(platformPoll)
		defer poll.Stop()
		ping := time.NewTicker(platformPing)
		defer ping.Stop()
		hb := time.NewTicker(platformHB)
		defer hb.Stop()
		var last, lastReach []byte
		var lastSent time.Time
		for {
			devs := p.devices()
			b, _ := json.Marshal(devs)
			if string(b) != string(last) || time.Since(lastSent) > platformResend {
				if err := send(map[string]any{"t": "devices", "devices": devs}); err != nil {
					return
				}
				last, lastSent = b, time.Now()
			}
			if p.portmap != nil {
				r := p.portmap.Reach()
				r.UploadMbps, r.UploadAt = p.speed.get()
				full := r
				r.UpdatedAt = 0 // compara só o conteúdo
				if rb, _ := json.Marshal(r); string(rb) != string(lastReach) || time.Since(lastSent) < platformPoll {
					if err := send(map[string]any{"t": "reach", "reach": full}); err != nil {
						return
					}
					lastReach = rb
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-hb.C:
				if time.Since(time.Unix(0, lastHB.Load())) > platformHBDead {
					log.Printf("plataforma: sem batimento há %s; reconectando", time.Since(time.Unix(0, lastHB.Load())).Round(time.Second))
					return
				}
				if err := send(map[string]string{"t": "hb"}); err != nil {
					return
				}
			case <-ping.C:
				wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
				err := c.Write(wctx, websocket.MessageText, []byte("ping"))
				wcancel()
				if err != nil {
					return
				}
			case <-poll.C:
			}
		}
	}()

	// auditoria: um lote por vez; sai da fila em disco só com a confirmação da plataforma
	acked := make(chan []string, 4)
	go func() {
		defer cancel()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		var inflight time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case ids := <-acked:
				p.reg.store.AckAudit(ids)
				inflight = time.Time{}
			case <-tick.C:
			}
			if !inflight.IsZero() && time.Since(inflight) < auditAckTimeout {
				continue
			}
			batch := p.reg.store.PendingAudit(auditBatch)
			if len(batch) == 0 {
				continue
			}
			if err := send(map[string]any{"t": "audit", "events": batch}); err != nil {
				return
			}
			inflight = time.Now()
		}
	}()

	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			return err
		}
		if string(b) == "pong" {
			continue
		}
		var m platformCmd
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		if m.T == "hb" {
			lastHB.Store(time.Now().UnixNano())
			if p.OnUp != nil {
				p.OnUp()
			}
			continue
		}
		if m.T == "update" {
			if p.OnUpdate != nil {
				p.OnUpdate(m.Version)
			}
			continue
		}
		if m.T == "ice" {
			p.ice.deliver(m.ID, m.IceServers)
			continue
		}
		if m.T == "ack" {
			select {
			case acked <- m.IDs:
			case <-ctx.Done():
			}
			continue
		}
		if m.T != "cmd" || m.ID == "" {
			continue
		}
		go func() {
			res := p.handle(ctx, m)
			res.T, res.ID = "res", m.ID
			if err := send(res); err != nil {
				log.Printf("plataforma: resposta de %s perdida: %v", m.Cmd, err)
			}
		}()
	}
}

// devices resume o estado local para a plataforma.
func (p *Platform) devices() []platformDevice {
	snap := p.reg.Snapshot()
	out := make([]platformDevice, 0, len(snap))
	for _, d := range snap {
		pd := platformDevice{Serial: d.Serial, Status: d.Status, Model: d.Model, Debug: d.Debug, Session: d.Session, Smoke: d.Smoke}
		if d.Health != nil {
			pd.Android, pd.BatteryPct, pd.BatteryTemp = d.Health.Android, d.Health.BatteryPct, d.Health.BatteryTemp
			charging := d.Health.Charging
			pd.Charging = &charging
			if d.Health.RAMTotalMB > 0 {
				pd.RAMFreeMB = d.Health.RAMTotalMB - d.Health.RAMUsedMB
				pd.RAMTotalMB = d.Health.RAMTotalMB
			}
			pd.ThermalStatus = d.Health.ThermalStatus
			if d.Health.Model != "" {
				pd.Model = d.Health.Model
			}
		}
		if d.Status != StatusOffline && d.Status != StatusUnauthorized {
			pd.Apps = p.reg.InstalledApps(d.Serial)
			for _, a := range pd.Apps {
				pd.Installed = append(pd.Installed, a.Package)
			}
		}
		if pol := p.reg.Policy(d.Serial); pol != nil {
			pd.HasPolicy, pd.AllowedApps, pd.PriceCents = true, pol.AllowedApps, pol.PriceCentsPerMinute
		}
		out = append(out, pd)
	}
	return out
}

// handle executa um comando da plataforma com as mesmas regras da API local.
func (p *Platform) handle(ctx context.Context, m platformCmd) platformRes {
	log.Printf("plataforma: comando %s %s", m.Cmd, m.Serial)
	fail := func(err error) platformRes {
		res := platformRes{Error: err.Error(), Code: errCode(err)}
		var re *ApkRefusedError
		if errors.As(err, &re) {
			res.Data = map[string]any{"denied": re.Items} // a plataforma mostra a lista a quem aluga
		}
		return res
	}
	switch m.Cmd {
	case "reserve":
		if m.User == "" {
			return platformRes{Error: "user obrigatório", Code: "invalid"}
		}
		sess, err := p.reg.Reserve(m.Serial, m.User)
		if err != nil {
			return fail(err)
		}
		return platformRes{OK: true, Data: sess}
	case "release":
		minutes, err := p.reg.Release(ctx, m.Serial, m.Session)
		if err != nil {
			return fail(err)
		}
		return platformRes{OK: true, Data: map[string]any{"minutes": minutes}}
	case "debug":
		if err := p.reg.SetDebug(m.Serial, m.On); err != nil {
			return fail(err)
		}
		return platformRes{OK: true, Data: map[string]bool{"debug": m.On}}
	case "control":
		// ações na sessão pela API (quem não usa WebRTC: scripts, agentes de IA); o mesmo tratamento
		// do canal de controle, devolvendo as respostas que saírem durante a ação
		if p.rtc == nil {
			return platformRes{Error: errNoRTC.Error(), Code: "unavailable"}
		}
		if len(m.Msg) == 0 || len(m.Msg) > 64<<10 {
			return platformRes{Error: "ação inválida", Code: "invalid"}
		}
		if err := p.rtc.api.ensureHeadless(m.Serial, m.Session); err != nil {
			return fail(err)
		}
		var replies []json.RawMessage
		var mu sync.Mutex
		p.rtc.api.controlMsg(ctx, m.Serial, m.Session, m.Msg, func(b []byte) {
			mu.Lock()
			replies = append(replies, json.RawMessage(append([]byte(nil), b...)))
			mu.Unlock()
		})
		mu.Lock()
		defer mu.Unlock()
		for _, r := range replies {
			var e struct{ Type, Error string }
			if json.Unmarshal(r, &e) == nil && e.Type == "error" {
				return platformRes{Error: e.Error, Code: "invalid"}
			}
		}
		return platformRes{OK: true, Data: map[string]any{"replies": replies}}
	case "apk_put":
		// APK de quem aluga (apkinstall.go): conta como aba aberta, como os arquivos
		if p.rtc != nil {
			if err := p.rtc.api.ensureHeadless(m.Serial, m.Session); err != nil {
				return fail(err)
			}
		}
		out, err := p.xfers.putApk(p.reg, m)
		if err != nil {
			return fail(err)
		}
		return platformRes{OK: true, Data: out}
	case "file_list", "file_put", "file_get":
		// como as outras ações pela API: conta como aba aberta (cobrança e inatividade iguais)
		if p.rtc != nil {
			if err := p.rtc.api.ensureHeadless(m.Serial, m.Session); err != nil {
				return fail(err)
			}
		}
		switch m.Cmd {
		case "file_put":
			out, err := p.xfers.put(p.reg, m)
			if err != nil {
				return fail(err)
			}
			return platformRes{OK: true, Data: out}
		case "file_get":
			out, err := p.xfers.get(p.reg, m)
			if err != nil {
				return fail(err)
			}
			return platformRes{OK: true, Data: out}
		}
		files, err := p.reg.ListFiles(ctx, m.Serial, m.Session)
		if err != nil {
			return fail(err)
		}
		return platformRes{OK: true, Data: map[string]any{"files": files}}
	case "unquarantine":
		// o operador conferiu o celular e libera (backoffice)
		if _, ok := p.reg.Get(m.Serial); !ok {
			return fail(ErrNotFound)
		}
		p.reg.ClearQuarantine(m.Serial)
		return platformRes{OK: true}
	case "icon":
		// ícone de um app instalado (painel do host); guardado pelo agente em state/icons
		if !packageRe.MatchString(m.Package) {
			return platformRes{Error: "pacote inválido", Code: "invalid"}
		}
		b, err := os.ReadFile(p.reg.iconPath(m.Package))
		if err != nil {
			return platformRes{Error: "ícone ainda não buscado", Code: "not_found"}
		}
		return platformRes{OK: true, Data: map[string]any{"png": base64.StdEncoding.EncodeToString(b)}}
	case "screenshot":
		if p.rtc != nil {
			if err := p.rtc.api.ensureHeadless(m.Serial, m.Session); err != nil {
				return fail(err)
			}
		}
		img, w, h, err := p.reg.Screenshot(ctx, m.Serial, m.Session)
		if err != nil {
			return fail(err)
		}
		return platformRes{OK: true, Data: map[string]any{"jpeg": img, "width": w, "height": h}}
	case "webrtc_offer":
		if p.rtc == nil {
			return platformRes{Error: errNoRTC.Error(), Code: "unavailable"}
		}
		if m.SDP == "" || len(m.SDP) > 64<<10 {
			return platformRes{Error: "oferta SDP inválida", Code: "invalid"}
		}
		ans, err := p.rtc.Answer(ctx, m.Serial, m.Session, m.SDP)
		if err != nil {
			return fail(err)
		}
		return platformRes{OK: true, Data: map[string]string{"sdp": ans}}
	case "smoke":
		rep, err := p.reg.Smoke(ctx, m.Serial, m.On) // on = smoke completo
		if err != nil {
			return fail(err)
		}
		return platformRes{OK: true, Data: rep}
	case "policy":
		d, ok := p.reg.Get(m.Serial)
		if !ok {
			return fail(ErrNotFound)
		}
		if d.Session != nil {
			return fail(fmt.Errorf("%w: a política muda só sem sessão ativa", ErrBusy))
		}
		var pol *HostPolicy
		if len(m.Policy) > 0 && string(m.Policy) != "null" {
			pol = &HostPolicy{}
			if err := json.Unmarshal(m.Policy, pol); err != nil {
				return platformRes{Error: "política inválida: " + err.Error(), Code: "invalid"}
			}
		}
		if err := p.reg.SetPolicy(m.Serial, pol); err != nil {
			return platformRes{Error: err.Error(), Code: "invalid"}
		}
		return platformRes{OK: true, Data: map[string]any{"policy": pol}}
	}
	return platformRes{Error: "comando desconhecido: " + m.Cmd, Code: "invalid"}
}

// errCode traduz os erros do agente para códigos estáveis da API.
func errCode(err error) string {
	switch {
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrBusy), errors.Is(err, ErrNotReady), errors.Is(err, ErrHot), errors.Is(err, ErrNoBaseline):
		return "busy"
	case errors.Is(err, ErrNoSession):
		return "no_session"
	case errors.As(err, new(*ApkRefusedError)):
		var re *ApkRefusedError
		errors.As(err, &re)
		return re.Code // apk_permissions, apk_split, apk_lockdown
	case errors.Is(err, ErrApkBlocked):
		return "apk_not_allowed"
	case errors.Is(err, ErrApkDenied):
		return "apk_denied"
	case errors.Is(err, ErrApkExists):
		return "apk_exists"
	case errors.Is(err, ErrApkInvalid):
		return "apk_invalid"
	case errors.Is(err, ErrApkTooBig):
		return "too_large"
	case errors.Is(err, ErrNoProfile):
		return "no_profile"
	}
	return "error"
}
