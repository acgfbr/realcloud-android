package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Fleet profile (fleet.json): required apps and settings every device must have.

type ProfileApp struct {
	Name                 string `json:"name"`
	Package              string `json:"package"`
	ClearDataEachSession bool   `json:"clearDataEachSession"`
}

type ProfileSettings struct {
	DisableLockScreen bool `json:"disableLockScreen"`
	StayAwakeOnUsb    bool `json:"stayAwakeOnUsb"`
	AdbOnlyOverUsb    bool `json:"adbOnlyOverUsb"`
	MuteAudio         bool `json:"muteAudio"` // do not disturb + volumes at zero + system sounds off
}

// muteScript silences the device. Android 11+ uses cmd notification/media_session; Android 10
// (S9+) falls back to the old "media volume" command and does not accept do-not-disturb via adb. The
// alarm on some Samsungs does not go below 1.
// Do not disturb set to "alarms only", not "on": with "on" (priority) Samsung mutes MEDIA
// (STREAM_MUSIC Muted), and the session audio, captured after the volume (remote_submix), came out
// silent (iPhone on 07/12/2026: Opus packets arriving at zero level). "Alarms only" lets media
// play and keeps notification, ringtone and system sounds muted (no host noise in the renter's
// audio). Outside a session media goes to the speaker, which is at zero.
const muteScript = `cmd notification set_dnd alarms >/dev/null 2>&1
for st in 1 2 3 4 5; do cmd media_session volume --stream $st --set 0 >/dev/null 2>&1 || media volume --stream $st --set 0 >/dev/null 2>&1; done
media volume --stream 4 --set 1 >/dev/null 2>&1
settings put system sound_effects_enabled 0; settings put system lockscreen_sounds_enabled 0; settings put system dtmf_tone 0
settings put global charging_sounds_enabled 0; settings put secure charging_sounds_enabled 0; settings put system haptic_feedback_enabled 0
true`

type Profile struct {
	Apps     []ProfileApp    `json:"apps"`
	Settings ProfileSettings `json:"settings"`
}

// ProfileStatus goes in each device's JSON for the dashboard.
type ProfileStatus struct {
	OK         bool     `json:"ok"`
	Missing    []string `json:"missing,omitempty"` // names of the missing apps
	Installing string   `json:"installing,omitempty"`
	Error      string   `json:"error,omitempty"`
	CheckedAt  int64    `json:"checkedAt"`
}

var packageRe = regexp.MustCompile(`^[a-zA-Z][\w]*(\.[a-zA-Z][\w]*)+$`)

func LoadProfile(path string) (*Profile, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &Profile{}, nil // no file = no requirements
	}
	if err != nil {
		return nil, err
	}
	var p Profile
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	seen := map[string]bool{}
	for _, a := range p.Apps {
		if !packageRe.MatchString(a.Package) {
			return nil, fmt.Errorf("%s: pacote inválido %q", path, a.Package)
		}
		if seen[a.Package] {
			return nil, fmt.Errorf("%s: pacote repetido %q", path, a.Package)
		}
		seen[a.Package] = true
	}
	return &p, nil
}

// Packages returns the profile's packages (never uninstalled by the cleanup).
func (p *Profile) Packages() []string {
	out := make([]string, 0, len(p.Apps))
	for _, a := range p.Apps {
		out = append(out, a.Package)
	}
	return out
}

// ClearOnSession returns the packages whose data is wiped at the end of each session.
func (p *Profile) ClearOnSession() []string {
	var out []string
	for _, a := range p.Apps {
		if a.ClearDataEachSession {
			out = append(out, a.Package)
		}
	}
	return out
}

// Missing compares against the installed packages and returns the profile apps that are missing.
func (p *Profile) Missing(installed map[string]bool) []ProfileApp {
	var out []ProfileApp
	for _, a := range p.Apps {
		if !installed[a.Package] {
			out = append(out, a)
		}
	}
	return out
}

/* ---------- provisioner ---------- */

// Provisioner applies the profile to every ready device without a session. APKs of missing apps
// come from another fleet device that already has the app (copy of the installed official APK),
// stored in <state>/apks/<package>/<versionCode>/.
type Provisioner struct {
	reg     *Registry
	profile *Profile
	apkDir  string

	mu      sync.Mutex
	applied map[string]bool // settings already applied in this run
	busy    map[string]bool // device with provisioning in progress
	cacheMu sync.Mutex
	source  atomic.Pointer[apkSourceBox] // extra APK source (optional); nil = fleet only
}

// apkSource is an extra source for the profile's APKs, besides the fleet's phones. Fetch downloads
// into dir (base.apk + splits) a version greater than minVersion and returns it (0 = nothing newer).
type apkSource interface {
	Fetch(ctx context.Context, pkg string, minVersion int64, dir func(version int64) string) (int64, error)
}

type apkSourceBox struct{ apkSource }

// SetSource enables the extra APK source (nil disables it).
func (p *Provisioner) SetSource(s apkSource) {
	if s == nil {
		p.source.Store(nil)
		return
	}
	p.source.Store(&apkSourceBox{s})
}

func NewProvisioner(reg *Registry, profile *Profile, stateDir string) *Provisioner {
	return &Provisioner{reg: reg, profile: profile, apkDir: filepath.Join(stateDir, "apks"), applied: map[string]bool{}, busy: map[string]bool{}}
}

func (p *Provisioner) Run(ctx context.Context) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		p.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (p *Provisioner) tick(ctx context.Context) {
	present := map[string]bool{}
	for _, d := range p.reg.Snapshot() {
		if d.AdbState != "device" || d.Health == nil {
			continue
		}
		present[d.Serial] = true
		// only touch idle devices: nothing during a session or cleanup
		if d.Session != nil || d.Status == StatusCleaning || d.Status == StatusBlocked {
			continue
		}
		p.mu.Lock()
		if p.busy[d.Serial] {
			p.mu.Unlock()
			continue
		}
		p.busy[d.Serial] = true
		p.mu.Unlock()
		go func(serial string) {
			defer func() {
				p.mu.Lock()
				delete(p.busy, serial)
				p.mu.Unlock()
			}()
			p.provision(ctx, serial)
		}(d.Serial)
	}
	// a device that left and came back gets the settings again
	p.mu.Lock()
	for s := range p.applied {
		if !present[s] {
			delete(p.applied, s)
		}
	}
	p.mu.Unlock()
}

func (p *Provisioner) setStatus(serial string, st ProfileStatus) {
	st.CheckedAt = time.Now().UnixMilli()
	p.reg.with(serial, func(d *Device) { d.Profile = &st })
}

func (p *Provisioner) provision(ctx context.Context, serial string) {
	p.mu.Lock()
	needSettings := !p.applied[serial]
	p.mu.Unlock()
	if needSettings {
		p.applySettings(ctx, serial)
		p.mu.Lock()
		p.applied[serial] = true
		p.mu.Unlock()
	}

	installed, err := p.installedPackages(ctx, serial)
	if err != nil {
		p.setStatus(serial, ProfileStatus{Error: humanizeAdbError(err)})
		return
	}
	missing := p.profile.Missing(installed)
	if len(missing) == 0 {
		p.setStatus(serial, ProfileStatus{OK: true})
		return
	}
	names := make([]string, len(missing))
	for i, a := range missing {
		names[i] = a.Name
	}
	for _, app := range missing {
		p.setStatus(serial, ProfileStatus{Missing: names, Installing: app.Name})
		dir, err := p.ensureCached(ctx, app.Package)
		if err != nil {
			p.setStatus(serial, ProfileStatus{Missing: names, Error: fmt.Sprintf("%s: %v", app.Name, err)})
			return
		}
		if err := p.install(ctx, serial, dir); err != nil {
			p.reg.store.Audit("profile_install_failed", serial, map[string]any{"package": app.Package, "error": err.Error()})
			p.setStatus(serial, ProfileStatus{Missing: names, Error: fmt.Sprintf("instalar %s: %v", app.Name, err)})
			return
		}
		p.reg.store.Audit("profile_install", serial, map[string]any{"package": app.Package, "from": dir})
		log.Printf("%s: perfil: %s instalado", serial, app.Name)
	}
	p.setStatus(serial, ProfileStatus{OK: true})
}

func (p *Provisioner) applySettings(ctx context.Context, serial string) {
	s := p.profile.Settings
	var cmds []string
	if s.DisableLockScreen {
		cmds = append(cmds, "locksettings set-disabled true >/dev/null 2>&1") // does not bypass PIN/password, only "swipe"
	}
	if s.StayAwakeOnUsb {
		cmds = append(cmds, "svc power stayon usb")
	}
	if s.MuteAudio {
		cmds = append(cmds, muteScript)
	}
	if len(cmds) > 0 {
		p.reg.adb.Shell(ctx, serial, strings.Join(cmds, "; ")+"; true", 15*time.Second)
	}
	if s.AdbOnlyOverUsb {
		// ADB over Wi-Fi (port 5555) leaves debugging exposed on the local network
		if out, _ := p.reg.adb.Shell(ctx, serial, "getprop service.adb.tcp.port", 5*time.Second); atoi(out) > 0 {
			p.reg.adb.Run(ctx, serial, 10*time.Second, "usb")
			p.reg.store.Audit("profile_adb_usb_only", serial, nil)
		}
	}
}

func (p *Provisioner) installedPackages(ctx context.Context, serial string) (map[string]bool, error) {
	out, err := p.reg.adb.Shell(ctx, serial, "pm list packages", 20*time.Second)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		if pkg, ok := strings.CutPrefix(strings.TrimSpace(l), "package:"); ok {
			set[pkg] = true
		}
	}
	return set, nil
}

func (p *Provisioner) install(ctx context.Context, serial, dir string) error {
	apks, _ := filepath.Glob(filepath.Join(dir, "*.apk"))
	if len(apks) == 0 {
		return fmt.Errorf("cache vazio em %s", dir)
	}
	sort.Strings(apks)
	args := append([]string{"install-multiple", "-r", "-g"}, apks...)
	out, err := p.reg.adb.Run(ctx, serial, 10*time.Minute, args...)
	if err != nil {
		return err
	}
	if !strings.Contains(string(out), "Success") {
		return fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	return nil
}

// ensureCached returns the folder with the package's APKs, copying from a fleet device if needed.
// It always uses the highest version available between the cache and the connected devices.
func (p *Provisioner) ensureCached(ctx context.Context, pkg string) (string, error) {
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()

	bestSerial, bestVersion := "", int64(-1)
	for _, d := range p.reg.Snapshot() {
		if d.AdbState != "device" || d.Health == nil || d.Session != nil {
			continue
		}
		if v := p.installedVersion(ctx, d.Serial, pkg); v > bestVersion {
			bestSerial, bestVersion = d.Serial, v
		}
	}
	cached := latestCachedVersion(filepath.Join(p.apkDir, pkg))
	// extra source with a newer version than the fleet and the cache
	if src := p.source.Load(); src != nil {
		dirFor := func(v int64) string { return filepath.Join(p.apkDir, pkg, strconv.FormatInt(v, 10)) }
		if v, err := src.Fetch(ctx, pkg, max(bestVersion, cached), dirFor); err != nil {
			p.reg.store.Audit("profile_source_failed", "", map[string]any{"package": pkg, "error": err.Error()})
			log.Printf("perfil: fonte extra de %s: %v", pkg, err)
		} else if v > 0 {
			log.Printf("perfil: APK de %s v%d da fonte extra", pkg, v)
			return dirFor(v), nil
		}
	}
	if bestVersion <= cached && cached >= 0 {
		return filepath.Join(p.apkDir, pkg, strconv.FormatInt(cached, 10)), nil
	}
	if bestSerial == "" {
		return "", fmt.Errorf("nenhum aparelho da frota tem o app (instale em um celular pela Play Store)")
	}
	dir := filepath.Join(p.apkDir, pkg, strconv.FormatInt(bestVersion, 10))
	if err := p.pull(ctx, bestSerial, pkg, dir); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	log.Printf("perfil: APK de %s v%d copiado de %s", pkg, bestVersion, bestSerial)
	return dir, nil
}

func (p *Provisioner) installedVersion(ctx context.Context, serial, pkg string) int64 {
	out, err := p.reg.adb.Shell(ctx, serial, "dumpsys package "+shellQuote(pkg)+" | grep -m1 versionCode=", 15*time.Second)
	if err != nil {
		return -1
	}
	return parseVersionCode(out)
}

// "    versionCode=2024709030 minSdk=23 targetSdk=36" → 2024709030
func parseVersionCode(line string) int64 {
	_, rest, ok := strings.Cut(line, "versionCode=")
	if !ok {
		return -1
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return -1
	}
	v, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return -1
	}
	return v
}

func latestCachedVersion(pkgDir string) int64 {
	entries, _ := os.ReadDir(pkgDir)
	best := int64(-1)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		v, err := strconv.ParseInt(e.Name(), 10, 64)
		if err != nil {
			continue
		}
		// only a complete copy counts: without base.apk (interrupted copy) the install fails
		if _, err := os.Stat(filepath.Join(pkgDir, e.Name(), "base.apk")); err == nil && v > best {
			best = v
		}
	}
	return best
}

func (p *Provisioner) pull(ctx context.Context, serial, pkg, dir string) error {
	out, err := p.reg.adb.Shell(ctx, serial, "pm path "+shellQuote(pkg), 15*time.Second)
	if err != nil {
		return err
	}
	// copy into a temporary folder and only rename at the end: an interrupted copy (agent closed,
	// cable unplugged) never stays half-done in the cache
	tmp := dir + ".partial"
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	n, base := 0, false
	for _, l := range strings.Split(out, "\n") {
		remote, ok := strings.CutPrefix(strings.TrimSpace(l), "package:")
		if !ok || !strings.HasSuffix(remote, ".apk") {
			continue
		}
		if _, err := p.reg.adb.Run(ctx, serial, 10*time.Minute, "pull", remote, filepath.Join(tmp, filepath.Base(remote))); err != nil {
			os.RemoveAll(tmp)
			return err
		}
		n++
		base = base || filepath.Base(remote) == "base.apk"
	}
	if n == 0 || !base {
		os.RemoveAll(tmp)
		return fmt.Errorf("pm path não devolveu o base.apk de %s", pkg)
	}
	os.RemoveAll(dir)
	return os.Rename(tmp, dir)
}
