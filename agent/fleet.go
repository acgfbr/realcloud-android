package main

import (
	"archive/zip"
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
	Missing    []string `json:"missing,omitempty"`  // names of the missing apps
	Packages   []string `json:"packages,omitempty"` // the same, by package (host panel)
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
// stored in <state>/apks/<arm64|arm>/<package>/<versionCode>/.
type Provisioner struct {
	reg     *Registry
	profile *Profile
	apkDir  string

	mu      sync.Mutex
	applied map[string]bool // settings already applied in this run
	busy    map[string]bool // device with provisioning in progress
	cacheMu sync.Mutex
	source  atomic.Pointer[apkSourceBox] // extra APK source (optional); nil = fleet only
	kick    chan struct{}                // the host saved the apps: install now, without waiting for the tick
	failed  map[string]appFailure        // serial/package → last failed install (guarded by mu)

	updating chan struct{} // slots for phones updating apps (appupdate.go)
}

// appFailure: an app that did not install waits before the next try, so a phone without space does
// not receive the same hundreds of MB every 20 s.
type appFailure struct {
	at   time.Time
	wait time.Duration
	msg  string
}

const appRetryWait = 10 * time.Minute

// apkPhone is what decides which file of an app a phone takes: the processors it runs and its Android.
// The same app version ships as separate files per processor (Facebook publishes the 32-bit and the
// 64-bit builds under different version codes), so there is no single "newest file" for every phone.
type apkPhone struct {
	Abis []string // ro.product.cpu.abilist, best first
	SDK  int      // API level; 0 = unknown
}

// class names the phone's processor family, also the cache folder: arm64 (runs 64-bit) or arm (32-bit only).
func (ph apkPhone) class() string {
	for _, a := range ph.Abis {
		if a == "arm64-v8a" {
			return "arm64"
		}
	}
	return "arm"
}

func (ph apkPhone) runs32() bool {
	for _, a := range ph.Abis {
		if strings.HasPrefix(a, "armeabi") {
			return true
		}
	}
	return false
}

// phone describes a connected phone; one that has not reported yet counts as an ordinary 64-bit phone.
func (p *Provisioner) phone(serial string) apkPhone {
	ph := apkPhone{Abis: []string{"arm64-v8a", "armeabi-v7a", "armeabi"}}
	if d, ok := p.reg.Get(serial); ok && d.Health != nil {
		ph.SDK = d.Health.SDK
		if abis := strings.FieldsFunc(d.Health.Abis, func(r rune) bool { return r == ',' || r == ' ' }); len(abis) > 0 {
			ph.Abis = abis
		}
	}
	return ph
}

// apkSource is an extra source for the profile's APKs, besides the fleet's phones. Version tells
// which version it has for that phone (0 = none) and whether that app only exists as a 32-bit build;
// Fetch downloads that version into dir (base.apk + splits).
type apkSource interface {
	Version(ctx context.Context, pkg string, phone apkPhone) (version int64, only32 bool)
	Fetch(ctx context.Context, pkg string, phone apkPhone, version int64, dir string) error
}

// apkAbis reads which processors the APKs in dir carry native code for (lib/<abi>/ in each file).
func apkAbis(dir string) (has64, has32, native bool) {
	apks, _ := filepath.Glob(filepath.Join(dir, "*.apk"))
	for _, f := range apks {
		z, err := zip.OpenReader(f)
		if err != nil {
			continue
		}
		for _, e := range z.File {
			rest, ok := strings.CutPrefix(e.Name, "lib/")
			if !ok {
				continue
			}
			abi, _, ok := strings.Cut(rest, "/")
			if !ok {
				continue
			}
			native = true
			has64 = has64 || abi == "arm64-v8a"
			has32 = has32 || strings.HasPrefix(abi, "armeabi")
		}
		z.Close()
	}
	return
}

// dirFits: the cached copy in dir is right for this phone. A 64-bit phone never takes a 32-bit-only
// build (Android 14+ warns "this app isn't compatible with the latest version of Android" every time
// such an app opens) unless allow32 says the app has no 64-bit build at all. Also checks the minimum
// Android when both are known.
func dirFits(dir string, phone apkPhone, allow32 bool) bool {
	if meta, err := readApkMeta(filepath.Join(dir, "base.apk")); err != nil || (phone.SDK > 0 && meta.MinSdk > phone.SDK) {
		return false
	}
	has64, has32, native := apkAbis(dir)
	switch {
	case !native:
		return true
	case phone.class() == "arm64":
		return has64 || (allow32 && has32 && phone.runs32())
	default:
		return has32
	}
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
	dropLegacyCache(filepath.Join(stateDir, "apks"))
	return &Provisioner{reg: reg, profile: profile, apkDir: filepath.Join(stateDir, "apks"), applied: map[string]bool{}, busy: map[string]bool{}, kick: make(chan struct{}, 1), failed: map[string]appFailure{}, updating: make(chan struct{}, appUpdateParallel)}
}

// PolicySaved: the host just chose the phone's apps; failed ones get a new chance right away.
func (p *Provisioner) PolicySaved(serial string) {
	p.mu.Lock()
	for k := range p.failed {
		if strings.HasPrefix(k, serial+"/") {
			delete(p.failed, k)
		}
	}
	p.mu.Unlock()
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// wanted: apps the phone must have: the fleet profile's plus the catalog apps the host allowed.
// Packages outside the catalog (already on the phone) have nowhere to come from and are not installed.
func (p *Provisioner) wanted(serial string) *Profile {
	out := &Profile{Apps: append([]ProfileApp(nil), p.profile.Apps...)}
	pol := p.reg.Policy(serial)
	if pol == nil {
		return out
	}
	have := map[string]bool{}
	for _, a := range out.Apps {
		have[a.Package] = true
	}
	for _, pkg := range pol.AllowedApps {
		for _, c := range SocialCatalog {
			if c.Package == pkg && !have[pkg] {
				have[pkg] = true
				out.Apps = append(out.Apps, ProfileApp{Name: c.Name, Package: pkg})
			}
		}
	}
	return out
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
		case <-p.kick:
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
	missing := p.wanted(serial).Missing(installed)
	var lastErr string
	for len(missing) > 0 {
		app := missing[0]
		st := ProfileStatus{Error: lastErr}
		for _, a := range missing {
			st.Missing, st.Packages = append(st.Missing, a.Name), append(st.Packages, a.Package)
		}
		key := serial + "/" + app.Package
		p.mu.Lock()
		failMsg := p.failed[key].msg
		p.mu.Unlock()
		wait := p.waiting(key)
		if !wait {
			// the phone was rented meanwhile: the rest goes in after the session
			if d, ok := p.reg.Get(serial); !ok || d.Session != nil || d.Status == StatusCleaning {
				p.setStatus(serial, st)
				return
			}
			st.Installing = app.Name
			p.setStatus(serial, st)
			t0 := time.Now()
			dir, err := p.ensureCached(ctx, app.Package, p.phone(serial))
			if err == nil {
				err = p.install(ctx, serial, dir)
			}
			failMsg = p.noteFailure(key, app.Name, err, appRetryWait)
			if err != nil {
				p.reg.store.Audit("profile_install_failed", serial, map[string]any{"package": app.Package, "error": err.Error()})
				log.Printf("%s: instalar %s: %v", serial, app.Name, err)
			} else {
				p.reg.store.Audit("profile_install", serial, map[string]any{"package": app.Package, "from": dir, "seconds": time.Since(t0).Seconds()})
				log.Printf("%s: %s instalado em %.0fs", serial, app.Name, time.Since(t0).Seconds())
				installed[app.Package] = true
				forgetInstalled(serial)
			}
		}
		if !installed[app.Package] { // one app that fails does not hold back the others
			lastErr = failMsg
		}
		missing = missing[1:]
	}
	// what is still missing (failed, waiting for the next try)
	left := ProfileStatus{Error: lastErr}
	for _, a := range p.wanted(serial).Missing(installed) {
		left.Missing, left.Packages = append(left.Missing, a.Name), append(left.Packages, a.Package)
	}
	left.OK = len(left.Missing) == 0
	p.setStatus(serial, left)
	p.updateApps(ctx, serial, left)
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

// ensureCached returns the folder with the package's APKs for this phone, downloading or copying if
// needed. The cache is per processor family (<state>/apks/<arm64|arm>/<package>/<versionCode>/).
// Order: the extra source's version for this phone, a newer copy already in the cache, then the highest
// version among the fleet's phones of the same family. Every copy is checked against the phone first.
func (p *Provisioner) ensureCached(ctx context.Context, pkg string, phone apkPhone) (string, error) {
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()

	root := filepath.Join(p.apkDir, phone.class(), pkg)
	dirFor := func(v int64) string { return filepath.Join(root, strconv.FormatInt(v, 10)) }
	src := p.source.Load()
	var want int64
	allow32 := src == nil // without a source the fleet's own copy is all there is
	if src != nil {
		var only32 bool
		want, only32 = src.Version(ctx, pkg, phone)
		allow32 = want > 0 && only32
	}
	cached := latestFitting(root, phone, allow32)
	// the platform's mirror comes first (complete APK, official signature checked); another phone is the fallback
	if want > cached {
		err := error(nil)
		if !isComplete(dirFor(want)) || !dirFits(dirFor(want), phone, allow32) {
			err = src.Fetch(ctx, pkg, phone, want, dirFor(want))
		}
		if err != nil {
			p.reg.store.Audit("profile_source_failed", "", map[string]any{"package": pkg, "error": err.Error()})
			log.Printf("perfil: fonte extra de %s: %v", pkg, err)
		} else {
			log.Printf("perfil: APK de %s v%d (%s) da fonte extra", pkg, want, phone.class())
			pruneCache(root)
			return dirFor(want), nil
		}
	}
	if src != nil && cached >= 0 {
		return dirFor(cached), nil
	}
	bestSerial, bestVersion := "", int64(-1)
	for _, d := range p.reg.Snapshot() {
		if d.AdbState != "device" || d.Health == nil || d.Session != nil || p.phone(d.Serial).class() != phone.class() {
			continue
		}
		if v := p.installedVersion(ctx, d.Serial, pkg); v > bestVersion {
			bestSerial, bestVersion = d.Serial, v
		}
	}
	if bestVersion <= cached && cached >= 0 {
		return dirFor(cached), nil
	}
	if bestSerial == "" {
		return "", fmt.Errorf("nenhum aparelho da frota tem o app (instale em um celular pela Play Store)")
	}
	dir := dirFor(bestVersion)
	if err := p.pull(ctx, bestSerial, pkg, dir); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	if !dirFits(dir, phone, allow32) {
		os.RemoveAll(dir)
		if cached >= 0 {
			return dirFor(cached), nil
		}
		return "", fmt.Errorf("a cópia de %s que está em %s não serve para este celular (processador ou versão do Android)", pkg, bestSerial)
	}
	log.Printf("perfil: APK de %s v%d copiado de %s", pkg, bestVersion, bestSerial)
	return dir, nil
}

// isComplete: the folder has the main APK (an interrupted copy leaves only splits, or nothing).
func isComplete(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "base.apk"))
	return err == nil
}

// latestFitting: the newest cached version that is right for this phone (-1 = none).
func latestFitting(pkgDir string, phone apkPhone, allow32 bool) int64 {
	entries, _ := os.ReadDir(pkgDir)
	best := int64(-1)
	for _, e := range entries {
		v, err := strconv.ParseInt(e.Name(), 10, 64)
		if err != nil || !e.IsDir() || v <= best {
			continue
		}
		if dirFits(filepath.Join(pkgDir, e.Name()), phone, allow32) {
			best = v
		}
	}
	return best
}

// dropLegacyCache removes the cache from before it was split by processor family
// (<state>/apks/<package>/...): it held one copy per app for every phone, 32-bit builds included.
func dropLegacyCache(apkDir string) {
	entries, _ := os.ReadDir(apkDir)
	for _, e := range entries {
		if e.Name() != "arm64" && e.Name() != "arm" {
			os.RemoveAll(filepath.Join(apkDir, e.Name()))
		}
	}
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
