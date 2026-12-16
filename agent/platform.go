package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Outbound connection to the platform (P0.5): the agent opens a WebSocket to the host's Durable
// Object on Cloudflare, sends the phones' state and receives commands (open/close session,
// policy, debug mode). The host does not need to open any port for this.
// Protocol described in platform/src/protocol.ts.

const agentVersion = "0.15.14"

const (
	platformPing = 20 * time.Second // text "ping"; the Durable Object answers "pong" without waking up
	// heartbeat through the command path: the automatic "pong" keeps arriving even when the
	// platform can no longer send commands over this connection (08/12/2026: stale socket in the
	// Durable Object after a deploy/reconnect). With no "hb" back within platformHBDead, reconnect.
	platformHB       = time.Minute
	platformHBDead   = 3*time.Minute + 30*time.Second
	platformResend   = 30 * time.Second // resends the state even without changes
	platformPoll     = 2 * time.Second  // checks the local state for changes
	platformMaxRetry = time.Minute
	auditBatch       = 200              // events per message
	auditAckTimeout  = 30 * time.Second // without an ack, resend (the platform ignores duplicates)
)

type Platform struct {
	url     string
	token   string
	reg     *Registry
	cfg     Config
	rtc     *RTC        // direct video: the platform relays the offer from the renter's browser
	portmap *PortMapper // how the host is reached from outside (sent to the platform to test)
	ice     iceWaiter   // relay credential requests (smoke test, netprobe.go)
	speed   speedResult // upload speed (speedtest.go)
	speedGo sync.Once
	xfers   fileXfers // files through the REST API
	// auto-update (update.go): the platform answered the heartbeat (good connection) and announced a new version
	OnUp     func()
	OnUpdate func(version string)
}

// platformDevice is what the platform receives for each phone (no detailed telemetry).
type platformDevice struct {
	Serial      string  `json:"serial"`
	Status      string  `json:"status"`
	Model       string  `json:"model"`
	Android     string  `json:"android,omitempty"`
	BatteryPct  int     `json:"batteryPct,omitempty"`
	BatteryTemp float64 `json:"batteryTemp,omitempty"`
	// charging: the platform warns the host about low battery while not charging (src/alertrules.ts)
	Charging *bool `json:"charging,omitempty"`
	// phone pressure for the host panel: free memory (MB) and Android thermal state
	RAMFreeMB     int `json:"ramFreeMb,omitempty"`
	RAMTotalMB    int `json:"ramTotalMb,omitempty"` // total memory: the catalog shows it (4 GB, 8 GB) and the price may vary
	ThermalStatus int `json:"thermalStatus,omitempty"`
	// static device sheet for the catalog's "stats for nerds": brand, chip, cores and storage size
	Brand          string    `json:"brand,omitempty"`
	SoC            string    `json:"soc,omitempty"`
	CPUCores       int       `json:"cpuCores,omitempty"`
	CPUMaxMHz      int       `json:"cpuMaxMhz,omitempty"`
	StorageTotalGB float64   `json:"storageTotalGb,omitempty"`
	Debug          bool      `json:"debug"`
	HasPolicy      bool      `json:"hasPolicy"`
	AllowedApps    []string  `json:"allowedApps,omitempty"`
	PriceCents     int       `json:"priceCentsPerMinute,omitempty"` // host price (0 = default)
	Installed      []string  `json:"installedApps,omitempty"`       // installed apps the host can allow (host panel)
	Apps           []HostApp `json:"apps,omitempty"`                // the same, with name and category (catalog.go)
	// apps the host allowed that are still being installed (fleet.go): packages, the current one and the last error
	AppsMissing    []string     `json:"appsMissing,omitempty"`
	AppsInstalling string       `json:"appsInstalling,omitempty"`
	AppsError      string       `json:"appsError,omitempty"`
	Session        *Session     `json:"session,omitempty"`
	Smoke          *SmokeStatus `json:"smoke,omitempty"`
}

type platformCmd struct {
	T       string          `json:"t"`
	ID      string          `json:"id"`
	Cmd     string          `json:"cmd"`
	Serial  string          `json:"serial"`
	User    string          `json:"user"`
	Proxy   string          `json:"proxy"` // reserve: the renter's proxy (proxy.go)
	Session string          `json:"session"`
	On      bool            `json:"on"`
	Policy  json.RawMessage `json:"policy"`
	IDs     []string        `json:"ids"`     // audit ack
	SDP     string          `json:"sdp"`     // webrtc_offer
	Msg     json.RawMessage `json:"msg"`     // control: the same message as the control channel (REST API, MCP)
	Package string          `json:"package"` // icon: the app
	// files through the API (filexfer.go)
	Xfer   string `json:"xfer"`
	Seq    int    `json:"seq"`
	Data   []byte `json:"data"` // base64 in the JSON
	Name   string `json:"name"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	Last   bool   `json:"last"`
	Coll   string `json:"collection"`
	FileID int64  `json:"fileId"`
	Offset int64  `json:"offset"`
	// apk_put: packages the platform never allows to be installed (exact or prefix ending in ".")
	Deny []string `json:"deny"`
	// reply to ice_req (short-lived relay credential for the smoke test)
	IceServers []iceServerJSON `json:"iceServers"`
	Version    string          `json:"version"` // update: new agent version published
}

type platformRes struct {
	T     string `json:"t"`
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"`
}

// loadPlatformToken reads the host token from the environment or from a file (never from the
// command line, which shows up in `ps`).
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
			backoff = time.Second // stayed connected for a while: restart the wait from zero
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
	c.SetReadLimit(8 << 20) // API file chunks (4 MB in base64, filexfer.go)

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

	var lastHB atomic.Int64 // last heartbeat returned by the platform (counted since the connection)
	lastHB.Store(time.Now().UnixNano())

	// state sending: immediately, on change and every platformResend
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
				r.UpdatedAt = 0 // compare only the content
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

	// audit: one batch at a time; leaves the on-disk queue only after the platform's ack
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

// devices summarizes the local state for the platform.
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
			pd.Brand, pd.SoC, pd.CPUCores, pd.CPUMaxMHz = d.Health.Brand, d.Health.SoC, d.Health.CPUCores, d.Health.CPUMaxMHz
			pd.StorageTotalGB = math.Round(d.Health.StorageTotalGB*10) / 10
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
		if d.Profile != nil {
			pd.AppsMissing, pd.AppsInstalling, pd.AppsError = d.Profile.Packages, d.Profile.Installing, d.Profile.Error
		}
		out = append(out, pd)
	}
	return out
}

// handle runs a platform command with the same rules as the local API.
func (p *Platform) handle(ctx context.Context, m platformCmd) platformRes {
	log.Printf("plataforma: comando %s %s", m.Cmd, m.Serial)
	fail := func(err error) platformRes {
		res := platformRes{Error: err.Error(), Code: errCode(err)}
		var re *ApkRefusedError
		if errors.As(err, &re) {
			res.Data = map[string]any{"denied": re.Items} // the platform shows the list to the renter
		}
		return res
	}
	switch m.Cmd {
	case "reserve":
		if m.User == "" {
			return platformRes{Error: "user obrigatório", Code: "invalid"}
		}
		sess, err := p.reg.ReserveProxy(m.Serial, m.User, m.Proxy)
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
		// session actions through the API (for those not using WebRTC: scripts, AI agents); same handling
		// as the control channel, returning the replies produced during the action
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
		// renter's APK (apkinstall.go): counts as an open tab, like the files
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
		// like the other API actions: counts as an open tab (same billing and inactivity)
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
		// the operator checked the phone and releases it (backoffice)
		if _, ok := p.reg.Get(m.Serial); !ok {
			return fail(ErrNotFound)
		}
		p.reg.ClearQuarantine(m.Serial)
		return platformRes{OK: true}
	case "icon":
		// icon of an installed app (host panel); stored by the agent in state/icons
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
		rep, err := p.reg.Smoke(ctx, m.Serial, m.On) // on = full smoke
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

// errCode maps the agent's errors to stable API codes.
func errCode(err error) string {
	switch {
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrBusy), errors.Is(err, ErrNotReady), errors.Is(err, ErrHot), errors.Is(err, ErrNoBaseline):
		return "busy"
	case errors.Is(err, ErrNoSession):
		return "no_session"
	case errors.Is(err, errProxyInvalid), errors.Is(err, errProxyNoProfile), errors.Is(err, errProxyDown):
		return "proxy"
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
