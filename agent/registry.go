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

// Status of a device, from the product's point of view.
const (
	StatusReady        = "ready"        // free, healthy, accepts sessions
	StatusInSession    = "in_session"   // reserved for someone
	StatusCleaning     = "cleaning"     // post-session cleanup running
	StatusQuarantine   = "quarantine"   // cleanup failed or manual intervention
	StatusHot          = "hot"          // temperature above the limit for a new session
	StatusBlocked      = "blocked"      // adb lists it, but the device refuses commands
	StatusUnauthorized = "unauthorized" // the RSA key still has to be accepted on the device
	StatusOffline      = "offline"      // gone from USB or adb offline
)

type Session struct {
	ID        string `json:"id"`
	User      string `json:"user"`
	StartedAt int64  `json:"startedAt"`
	Debug     bool   `json:"debug,omitempty"` // opened in debug mode: no privacy
	// Session rules (P0.4): without the renter's tab connected, billing pauses; after IdleEnd
	// with nobody connected the session ends; ExpiresAt is the duration limit (0 = no limit).
	PausedMs    int64 `json:"pausedMs"`              // time already paused (not billed)
	PausedSince int64 `json:"pausedSince,omitempty"` // since when nobody has been connected (0 = connected)
	ExpiresAt   int64 `json:"expiresAt,omitempty"`
	// session bandwidth (bandwidth.go) and the path the video is taking: direct or relay
	Traffic Traffic `json:"traffic"`
	Path    string  `json:"path,omitempty"`
	// Proxy: the renter's exit (socks5://user:pass@host:port), applied to the work profile's VPN
	// (proxy.go). Never serialized: it carries the proxy password.
	Proxy string `json:"-"`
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
	Note      string           `json:"note,omitempty"` // quarantine reason, cleanup progress, etc.
	Baseline  bool             `json:"hasBaseline"`
	Profile   *ProfileStatus   `json:"profile,omitempty"` // fleet profile status (fleet.json)
	Streaming bool             `json:"streaming"`
	Viewers   int              `json:"viewers"`
	Activity  *Activity        `json:"activity,omitempty"`  // renter's running apps (only with a session)
	Debug     bool             `json:"debug"`               // debug mode: no splash, no profile, no cleanup
	Dedicated bool             `json:"dedicated,omitempty"` // fleet phone: the session runs on the main display
	Smoke     *SmokeStatus     `json:"smoke,omitempty"`     // last smoke test (P0.10)
	Identity  *SessionIdentity `json:"identity,omitempty"`  // current session identifiers (profile)
	FirstSeen int64            `json:"firstSeen"`
	LastSeen  int64            `json:"lastSeen"`

	// internal state (not in the JSON)
	cleaning     bool
	quarantine   bool
	stopWatch    func()           // stops the host policy watcher
	lastApp      string           // last allowed app opened on the virtual display (reopened if the video reconnects)
	openedApps   []string         // allowed apps already brought to the foreground in this session (marked in the picker)
	lostAt       int64            // when it disappeared from USB with a session open (ms); 0 = present
	profileUser  int              // session's work profile (0 = old model or no session)
	profilePIN   string           // profile password, in memory only
	warmProfile  int              // pre-warmed profile waiting for the next session (0 = none)
	warming      bool             // preparing the pre-warmed profile right now
	warmSettled  bool             // the pre-warmed profile finished preparing (apps already opened once) and is stopped
	warmTried    int64            // last preparation attempt (ms), to avoid retrying on error
	ctrlConns    int              // renter tabs connected to the session (control)
	prevIdentity *SessionIdentity // previous session's identity (the smoke test compares)
	wipeOverride time.Duration    // full smoke: short switch deadline in this session
	noPing       bool             // full smoke: the agent "disappears" (stops sending signs of life)
	prewarm      bool             // opening the apps in the pre-warmed profile (virtual display without sound)
	prewarmLeaks bool             // a preparation app ended up on the physical display (Android 13): stop opening apps during preparation
	sessionApks  []string         // APKs the renter installed in this session's profile (apkinstall.go)
}

type Registry struct {
	adb       *ADB
	store     *Store
	cfg       Config
	mu        sync.Mutex
	devices   map[string]*Device
	streams   *StreamManager
	profile   *Profile
	policies  map[string]*HostPolicy  // cache of state/policies (nil = no restriction)
	debug     map[string]bool         // devices in debug mode (state/debug)
	dedicated map[string]bool         // fleet phones whose session uses the main display (state/dedicated)
	smoke     map[string]*SmokeStatus // last smoke test of each device (state/smoke)
	// flushTraffic counts the device's pending WebRTC traffic right away (called before closing
	// the session, so session_end goes out with the right total)
	flushTraffic func(serial string)
	// netProbe connects to the open session as a renter, through the relay only (network step of the smoke test)
	netProbe func(ctx context.Context, serial, sessionID string) (string, error)
	// policySaved: the host chose the phone's apps (the provisioner installs the missing ones now)
	policySaved func(serial string)
	// draining: auto-update found an idle moment and will restart; new sessions are refused (update.go)
	draining atomic.Bool
}

func NewRegistry(adb *ADB, store *Store, cfg Config) *Registry {
	return &Registry{adb: adb, store: store, cfg: cfg, devices: map[string]*Device{}, profile: &Profile{}, policies: map[string]*HostPolicy{}, debug: store.LoadDebug(), dedicated: store.LoadDedicated(), smoke: store.LoadSmokeAll()}
}

// Snapshot returns copies sorted by serial, safe to serialize.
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
		c.Dedicated = r.dedicated[d.Serial]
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

// with runs fn with the device locked.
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

// recompute derives Status from the raw state. Call with r.mu held.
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

// Run keeps the device list and health up to date until ctx is done.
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

// reconcile flags devices that disappeared with a session open, ends the session after LostGrace and
// cleans up orphan sessions: the device came back (or the agent restarted) with a session that is no
// longer open. Cleans up before accepting another one.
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
	// free host device: leave a pre-warmed profile waiting for the next session
	for _, d := range r.Snapshot() {
		// apps still being installed (fleet.go): the profile is prepared with them already there
		installing := d.Profile != nil && d.Profile.Installing != ""
		if d.Status == StatusReady && d.Session == nil && !d.Debug && !installing && r.Policy(d.Serial) != nil {
			go r.warmUp(d.Serial)
		}
	}
}

// expireLost ends the session of a device that has been gone from USB for longer than LostGrace
// (unplugged, powered off, reset). The cleanup runs when it comes back.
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
			// automatic baseline only after the apps stop changing (see baseline.go)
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
