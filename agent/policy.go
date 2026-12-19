package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// minHostSDK: Android 13. Before it, scrcpy cannot create a TRUSTED virtual display with its own
// display group (NewDisplayCapture, VIRTUAL_DISPLAY_FLAG_TRUSTED | OWN_DISPLAY_GROUP from API 33):
// on the Galaxy S9+ (Android 10, 15/12/2026) the keyboard was refused on the untrusted display,
// the test screen never came to the front and the profile's TikTok opened on the host's physical
// screen. That leaks the renter's session to the host, so older phones are not certified.
const minHostSDK = 33

// minDedicatedSDK: a dedicated phone (fleet hub, see SetDedicated) has no virtual display, so the
// limit above does not apply; it still needs the work profile and the Real Cloud app (Android 10).
const minDedicatedSDK = 29

// minSDKFor: the oldest Android a phone may run to be rented.
func (r *Registry) minSDKFor(serial string) int {
	if r.Dedicated(serial) {
		return minDedicatedSDK
	}
	return minHostSDK
}

// Host policy: the device owner chooses which apps the renter can open. By default everything
// is blocked; the host is the one who allows. All without root, using only the adb shell:
//   1. the renter uses a VIRTUAL DISPLAY (scrcpy's new_display, Android 10+), which only exists in
//      their video. The physical screen shows the Real Cloud splash (android/host-splash) at 40%
//      brightness: the host sees that the device is in use, not what the renter is doing;
//   2. the virtual display has no home screen or status bar: the panel opens the allowed apps
//      (scrcpy's START_APP). Apps not on the list are suspended (cmd package suspend; what
//      Android refuses, such as Settings and Play Store, is left to the watcher alone);
//   3. a watcher checks the foreground app ON THE VIRTUAL DISPLAY every 1.5 s and closes whatever
//      is not allowed (one app can open another via a link). If the device sleeps, it wakes it and
//      reopens the splash: while asleep, the virtual display almost stops producing frames (tested on the A06);
//   4. on teardown, the virtual display is destroyed along with whatever was on it, the splash closes
//      and the apps are re-enabled before the cleanup.
// Limit: protects against the casual glance and use outside what was agreed, not against someone
// who has the device in hand (they can unplug, reboot or reset it).

const (
	splashPkg      = "cloud.real.host"
	splashActivity = splashPkg + "/.SplashActivity"
)

type CatalogApp struct {
	Name     string `json:"name"`
	Package  string `json:"package"`
	Category string `json:"category"`
}

// SocialCatalog: apps the host can allow with one click in the panel.
// Outside the catalog the host can allow any installed package: it is their call.
var SocialCatalog = []CatalogApp{
	{"TikTok", "com.zhiliaoapp.musically", "rede social"},
	{"TikTok Lite", "com.zhiliaoapp.musically.go", "rede social"},
	{"Instagram", "com.instagram.android", "rede social"},
	{"Threads", "com.instagram.barcelona", "rede social"},
	{"Facebook", "com.facebook.katana", "rede social"},
	{"YouTube", "com.google.android.youtube", "rede social"},
	{"Kwai", "com.kwai.video", "rede social"},
	{"X", "com.twitter.android", "rede social"},
	{"Pinterest", "com.pinterest", "rede social"},
	{"LinkedIn", "com.linkedin.android", "rede social"},
	{"Snapchat", "com.snapchat.android", "rede social"},
	{"Reddit", "com.reddit.frontpage", "rede social"},
	{"Twitch", "tv.twitch.android.app", "rede social"},
	{"CapCut", "com.lemon.lvoverseas", "criação"},
	{"Canva", "com.canva.editor", "criação"},
	{"Meta Business Suite", "com.facebook.pages.app", "gestão"},
	{"TikTok Studio", "com.ss.android.tt.creator", "gestão"},
}

// System screens the watcher never closes and that are never suspended: launcher, file and
// photo pickers (for posting), Google sign-in, permissions and the share sheet.
var systemPassThrough = map[string]bool{
	splashPkg:                                   true,
	"android":                                   true,
	"com.android.systemui":                      true,
	"com.google.android.gms":                    true,
	"com.android.permissioncontroller":          true,
	"com.google.android.permissioncontroller":   true,
	"com.android.documentsui":                   true,
	"com.google.android.documentsui":            true,
	"com.android.providers.media.module":        true,
	"com.google.android.providers.media.module": true,
	"com.android.intentresolver":                true,
	"com.google.android.webview":                true,
	"com.android.chrome.customtabs":             true,
}

type HostPolicy struct {
	AllowedApps   []string `json:"allowedApps"`          // packages the renter can open
	BlockInstalls bool     `json:"blockInstalls"`        // rejects APKs from the panel
	Brightness    float64  `json:"brightness,omitempty"` // splash brightness, 0..1 (default 0.4)
	// price the host charges per minute for this phone, in cents (0 = platform default).
	// Applies to sessions that start afterwards; an open session keeps the price it started with.
	PriceCentsPerMinute int    `json:"priceCentsPerMinute,omitempty"`
	UpdatedAt           string `json:"updatedAt,omitempty"`
}

// maxPriceCents: cap on the per-minute price (in cents), against host typos.
const maxPriceCents = 1000

func (p *HostPolicy) Validate() error {
	seen := map[string]bool{}
	for _, pkg := range p.AllowedApps {
		if !packageRe.MatchString(pkg) {
			return fmt.Errorf("pacote inválido %q", pkg)
		}
		if seen[pkg] {
			return fmt.Errorf("pacote repetido %q", pkg)
		}
		seen[pkg] = true
	}
	if p.Brightness < 0 || p.Brightness > 1 {
		return fmt.Errorf("brilho entre 0 e 1")
	}
	if p.PriceCentsPerMinute < 0 || p.PriceCentsPerMinute > maxPriceCents {
		return fmt.Errorf("preço por minuto entre 1 e %d centavos (0 = padrão da plataforma)", maxPriceCents)
	}
	return nil
}

func (p *HostPolicy) brightness() float64 {
	if p.Brightness == 0 {
		return 0.4
	}
	return p.Brightness
}

func (p *HostPolicy) allowed(pkg, launcher string) bool {
	if pkg == "" || pkg == launcher || systemPassThrough[pkg] {
		return true
	}
	for _, a := range p.AllowedApps {
		if a == pkg || companionOf(a, pkg) {
			return true
		}
	}
	return false
}

// companions: helper packages an app hands its screen to while opening. Samsung phones ship the
// Facebook App Manager: opening Facebook in a fresh profile shows its StubInstallActivity first, and
// closing it (outside the policy) killed Facebook along with it.
var companions = map[string][]string{
	"com.facebook.katana":     {"com.facebook.appmanager", "com.facebook.services", "com.facebook.system"},
	"com.facebook.orca":       {"com.facebook.appmanager", "com.facebook.services", "com.facebook.system"},
	"com.facebook.lite":       {"com.facebook.appmanager", "com.facebook.services", "com.facebook.system"},
	"com.instagram.android":   {"com.facebook.appmanager", "com.facebook.services", "com.facebook.system"},
	"com.instagram.barcelona": {"com.facebook.appmanager", "com.facebook.services", "com.facebook.system"},
	"com.facebook.pages.app":  {"com.facebook.appmanager", "com.facebook.services", "com.facebook.system"},
	"com.whatsapp":            {"com.facebook.appmanager", "com.facebook.services", "com.facebook.system"},
	"com.whatsapp.w4b":        {"com.facebook.appmanager", "com.facebook.services", "com.facebook.system"},
}

// companionOf: pkg is a helper that app may put in front while opening.
func companionOf(app, pkg string) bool {
	for _, c := range companions[app] {
		if c == pkg {
			return true
		}
	}
	return false
}

// toRestrict: home-screen apps that stay suspended during the session.
func toRestrict(launchable []string, p *HostPolicy, launcher string) []string {
	var out []string
	for _, pkg := range launchable {
		if !p.allowed(pkg, launcher) {
			out = append(out, pkg)
		}
	}
	return out
}

/* ---------- parsing command output ---------- */

var componentRe = regexp.MustCompile(`^\s*([A-Za-z][\w]*(?:\.[\w]+)+)/[\w.$]+\s*$`)

// parseComponents reads the output of `cmd package query-activities --brief` / `resolve-activity --brief`.
func parseComponents(out string) []string {
	seen := map[string]bool{}
	var pkgs []string
	for _, l := range strings.Split(out, "\n") {
		m := componentRe.FindStringSubmatch(l)
		if m == nil || seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		pkgs = append(pkgs, m[1])
	}
	sort.Strings(pkgs)
	return pkgs
}

var (
	displayHdrRe = regexp.MustCompile(`^Display #(\d+)`)
	// Android up to 15: topResumedActivity= / mResumedActivity: inside each display's section.
	// Android 16: "Resumed: ActivityRecord{…}" inside the section; the global "ResumedActivity:" line
	// (outside the right display's section) is left out on purpose.
	topRe  = regexp.MustCompile(`(?:topResumedActivity=|mResumedActivity: |\bResumed: )ActivityRecord\{\S+ u(\d+) ([A-Za-z][\w]*(?:\.[\w]+)+)/([^\s}]+)`)
	wakeRe = regexp.MustCompile(`mWakefulness=(\w+)`)
)

// Top: the activity in front of a display (Android user, package, class).
type Top struct {
	User int
	Pkg  string
	Cls  string
}

// customTab: a Chrome tab opened from inside an app (login flows). Not the free browser.
func (t Top) customTab() bool {
	return t.Pkg == "com.android.chrome" && strings.Contains(strings.ToLower(t.Cls), "customtab")
}

// parseWatch reads watchCmd's output: the top app of each display and whether the device is asleep.
func parseWatch(out string) (tops map[int]Top, asleep bool) {
	tops = map[int]Top{}
	cur := -1
	for _, l := range strings.Split(out, "\n") {
		if m := displayHdrRe.FindStringSubmatch(l); m != nil {
			fmt.Sscan(m[1], &cur)
			continue
		}
		if m := topRe.FindStringSubmatch(l); m != nil && cur >= 0 {
			if _, seen := tops[cur]; !seen {
				u := 0
				fmt.Sscan(m[1], &u)
				tops[cur] = Top{User: u, Pkg: m[2], Cls: m[3]}
			}
		}
	}
	if m := wakeRe.FindStringSubmatch(out); m != nil {
		asleep = m[1] == "Asleep" || m[1] == "Dozing"
	}
	return tops, asleep
}

/* ---------- applying on the device ---------- */

const (
	watchCmd      = "dumpsys activity activities 2>/dev/null | grep -E '^Display #|topResumedActivity=|mResumedActivity: | Resumed: '; dumpsys power 2>/dev/null | grep -m1 mWakefulness="
	launchableCmd = "cmd package query-activities --brief -a android.intent.action.MAIN -c android.intent.category.LAUNCHER"
	homeCmd       = "cmd package resolve-activity --brief -a android.intent.action.MAIN -c android.intent.category.HOME"
)

// Policy returns the device's policy (nil = no restriction).
func (r *Registry) Policy(serial string) *HostPolicy {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.policies[serial]; ok {
		return p
	}
	p, _ := r.store.LoadPolicy(serial)
	r.policies[serial] = p
	return p
}

func (r *Registry) SetPolicy(serial string, p *HostPolicy) error {
	if p != nil {
		if err := p.Validate(); err != nil {
			return err
		}
		p.UpdatedAt = time.Now().Format(time.RFC3339)
	}
	if err := r.store.SavePolicy(serial, p); err != nil {
		return err
	}
	r.mu.Lock()
	r.policies[serial] = p
	r.mu.Unlock()
	r.store.Audit("policy_set", serial, map[string]any{"policy": p})
	if r.policySaved != nil {
		r.policySaved(serial)
	}
	return nil
}

func (r *Registry) launcher(ctx context.Context, serial string) string {
	out, _ := r.adb.Shell(ctx, serial, homeCmd, 10*time.Second)
	pkgs := parseComponents(out)
	if len(pkgs) == 1 {
		return pkgs[0]
	}
	return ""
}

// LaunchableApps lists the installed home-screen apps (for the host to choose in the panel).
func (r *Registry) LaunchableApps(ctx context.Context, serial string) ([]string, error) {
	out, err := r.adb.Shell(ctx, serial, launchableCmd, 15*time.Second)
	if err != nil {
		return nil, err
	}
	return parseComponents(out), nil
}

// wantsVirtual: the stream uses a virtual display when it is a host device in a session (except in
// debug mode, which mirrors the physical screen).
func (r *Registry) wantsVirtual(serial string) bool {
	d, ok := r.Get(serial)
	if !ok {
		return false
	}
	prewarm := false
	r.with(serial, func(dd *Device) { prewarm = dd.prewarm })
	if r.Dedicated(serial) {
		return false // the session runs on the main display (wantsMain)
	}
	return d.Session != nil && !d.Session.Debug && r.Policy(serial) != nil || d.Session == nil && prewarm
}

// wantsMain: renter's session on a dedicated phone: the video is the main display itself.
func (r *Registry) wantsMain(serial string) bool {
	d, ok := r.Get(serial)
	return ok && r.Dedicated(serial) && d.Session != nil && !d.Session.Debug && r.Policy(serial) != nil
}

// wantsAudio: sound only in the renter's session (profile preparation doesn't mute the host).
func (r *Registry) wantsAudio(serial string) bool {
	d, ok := r.Get(serial)
	return ok && d.Session != nil
}

/* ---------- debug mode ---------- */

// Debug reports whether the device is in debug mode.
func (r *Registry) Debug(serial string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.debug[serial]
}

// SetDebug turns debug mode on or off. It is for owners using their own phones: the session
// mirrors the physical screen (what shows on the phone shows in the browser and vice versa), with no
// splash, no work profile and no cleanup at the end. The host policy is kept and comes back when it
// is turned off. On the platform, only the account that owns the device can enable it and open sessions in this mode.
// (SetDedicated is the other way around: full privacy for the renter, only the host's screen changes.)
func (r *Registry) SetDebug(serial string, on bool) error {
	d, ok := r.Get(serial)
	if !ok {
		return ErrNotFound
	}
	if d.Session != nil || d.cleaning {
		return fmt.Errorf("%w: o modo depuração muda só sem sessão nem limpeza", ErrBusy)
	}
	if err := r.store.SaveDebug(serial, on); err != nil {
		return err
	}
	r.mu.Lock()
	if on {
		r.debug[serial] = true
	} else {
		delete(r.debug, serial)
	}
	r.mu.Unlock()
	r.store.Audit("debug_mode", serial, map[string]any{"on": on})
	log.Printf("%s: modo depuração %s", serial, map[bool]string{true: "LIGADO (sem privacidade)", false: "desligado"}[on])
	return nil
}

/* ---------- dedicated phone ---------- */

// Dedicated reports whether the phone is dedicated.
func (r *Registry) Dedicated(serial string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dedicated[serial]
}

// SetDedicated marks a phone of the fleet's own hub as dedicated: nobody uses it or looks at its
// screen, so the renter's session runs on the main display instead of a virtual one. Everything
// else stays: work profile deleted at the end, host policy, watcher, proxy. It is what lets
// Android 10–12 phones be rented (their virtual display cannot isolate the session, minHostSDK).
// Only for phones in the agent owner's hands: on someone else's phone the owner would see the
// renter's session on the screen. Set through the local API only (the platform cannot turn it on).
func (r *Registry) SetDedicated(serial string, on bool) error {
	d, ok := r.Get(serial)
	if !ok {
		return ErrNotFound
	}
	if d.Session != nil || d.cleaning {
		return fmt.Errorf("%w: o modo dedicado muda só sem sessão nem limpeza", ErrBusy)
	}
	if err := r.store.SaveDedicated(serial, on); err != nil {
		return err
	}
	r.mu.Lock()
	if on {
		r.dedicated[serial] = true
	} else {
		delete(r.dedicated, serial)
	}
	r.mu.Unlock()
	r.store.Audit("dedicated_mode", serial, map[string]any{"on": on})
	log.Printf("%s: celular dedicado %s", serial, map[bool]string{true: "LIGADO (sessão na tela principal)", false: "desligado"}[on])
	r.with(serial, func(d *Device) { d.Smoke = nil }) // the certification was for the other mode
	r.mu.Lock()
	delete(r.smoke, serial)
	r.mu.Unlock()
	return nil
}

// applyPolicy suspends the apps not on the list. It records what it will change before changing it,
// so it can undo it even if the agent dies mid-session.
func (r *Registry) applyPolicy(ctx context.Context, serial, sessionID string, since int64, p *HostPolicy) (launcher string, err error) {
	launcher = r.launcher(ctx, serial)
	apps, err := r.LaunchableApps(ctx, serial)
	if err != nil {
		return launcher, err
	}
	targets := toRestrict(apps, p, launcher)
	if err := r.store.SaveRestricted(serial, targets); err != nil {
		return launcher, err
	}
	owner, err := r.isOwner(ctx, serial)
	if err != nil {
		return launcher, err
	}
	if owner {
		// device administrator: the app itself pauses the host's apps (and can re-enable them
		// on its own if the agent disappears) and arms the safety switch
		res, err := r.hostCmd(ctx, serial, "SESSION_START", fmt.Sprintf("--es session %s --es renter %s --es suspend %s --el timeout %d --el since %d",
			shellQuote(sessionID), shellQuote(strings.Join(p.AllowedApps, ",")+","), shellQuote(strings.Join(targets, ",")+","), r.cfg.WipeAfter.Milliseconds(), since))
		if err != nil {
			return launcher, err
		}
		failed := strings.TrimPrefix(strings.Fields(res + " ")[0], "failed=")
		r.store.Audit("policy_applied", serial, map[string]any{"session": sessionID, "via": "device_owner", "suspended": len(targets), "watchOnly": failed, "wipeAfter": r.cfg.WipeAfter.String()})
		log.Printf("%s: política aplicada pelo administrador (%d apps, só pelo vigia: %s; apaga após %s sem sinal)", serial, len(targets), failed, r.cfg.WipeAfter)
		return launcher, nil
	}
	if len(targets) == 0 {
		return launcher, nil
	}
	// No disable-user on purpose: Android refuses to suspend Settings, the dialer and the
	// store (tested on the A06, Android 16), and disabling them on the host's device is risky.
	script := "for p in " + strings.Join(targets, " ") + `; do
  if cmd package suspend --user 0 "$p" 2>&1 | grep -q 'suspended state: true'; then echo "S $p"; else echo "F $p"; fi
done`
	out, err := r.adb.Shell(ctx, serial, script, 2*time.Minute)
	if err != nil {
		return launcher, err
	}
	var suspended, failed []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		switch f[0] {
		case "S":
			suspended = append(suspended, f[1])
		case "F":
			failed = append(failed, f[1])
		}
	}
	r.store.Audit("policy_applied", serial, map[string]any{"session": sessionID, "suspended": suspended, "watchOnly": failed})
	log.Printf("%s: política aplicada (%d suspensos, %d só pelo vigia)", serial, len(suspended), len(failed))
	return launcher, nil
}

var versionCodeRe = regexp.MustCompile(`versionCode=(\d+)`)

// ensureSplash installs the Real Cloud app if it is missing or on an old version.
func (r *Registry) ensureSplash(ctx context.Context, serial string) error {
	out, _ := r.adb.Shell(ctx, serial, "dumpsys package "+splashPkg+" | grep -m1 versionCode=", 10*time.Second)
	if m := versionCodeRe.FindStringSubmatch(out); m != nil {
		if v, _ := strconv.Atoi(m[1]); v >= hostAPKVersion {
			return nil
		}
	}
	apk := r.cfg.HostAPK // only for testing an APK outside the agent; normally it's the embedded one (hostapk.go)
	if apk == "" {
		p, err := hostAPKFile(r.cfg.StateDir)
		if err != nil {
			return fmt.Errorf("app do celular embutido: %w", err)
		}
		apk = p
	}
	if _, err := r.adb.Run(ctx, serial, 2*time.Minute, "install", "-r", apk); err != nil {
		return err
	}
	r.store.Audit("splash_installed", serial, nil)
	return nil
}

func (r *Registry) showSplash(ctx context.Context, serial string, since int64, p *HostPolicy) {
	guard := false // work profile over the cable: the splash warns (red) when the cable is pulled
	r.with(serial, func(d *Device) { guard = d.profileUser > 0 && d.USB != "" })
	cmd := fmt.Sprintf("input keyevent KEYCODE_WAKEUP; am start --user 0 --display 0 -n %s --el since %d --ef brightness %.2f --ez usbGuard %t", splashActivity, since, p.brightness(), guard)
	if _, err := r.adb.Shell(ctx, serial, cmd, 10*time.Second); err != nil {
		log.Printf("%s: splash: %v", serial, err)
	}
}

// liftPolicy undoes everything: closes the splash and re-enables the suspended apps. Called during
// cleanup and when opening a session (leftover from an agent crash). An error here sends the device
// to quarantine: the host gets the device back as they handed it over.
func (r *Registry) liftPolicy(ctx context.Context, serial string) error {
	if err := r.removeProfiles(ctx, serial); err != nil {
		return err
	}
	owner, err := r.isOwner(ctx, serial)
	if err != nil {
		return err
	}
	if owner {
		if _, err := r.hostCmd(ctx, serial, "SESSION_END", ""); err != nil {
			return err
		}
	}
	if _, err := r.adb.Shell(ctx, serial, "am force-stop "+splashPkg, 10*time.Second); err != nil {
		return err
	}
	pkgs, err := r.store.LoadRestricted(serial)
	if err != nil || len(pkgs) == 0 {
		return nil
	}
	script := "for p in " + strings.Join(pkgs, " ") + `; do
  cmd package unsuspend --user 0 "$p" >/dev/null 2>&1
  if dumpsys package "$p" 2>/dev/null | grep -q 'suspended=true'; then echo "F $p"; fi
done; true`
	out, err := r.adb.Shell(ctx, serial, script, 2*time.Minute)
	if err != nil {
		return err
	}
	if strings.Contains(out, "F ") {
		return fmt.Errorf("apps continuam suspensos: %s", strings.TrimSpace(out))
	}
	r.store.SaveRestricted(serial, nil)
	r.store.Audit("policy_lifted", serial, map[string]any{"packages": len(pkgs)})
	return nil
}

// Activity: what the renter is using right now (panel and audit). Only app names and times:
// nothing of the screen content or of what is typed.
type Activity struct {
	Foreground *CatalogApp  `json:"foreground,omitempty"` // app in front of the virtual display
	Running    []CatalogApp `json:"running"`              // allowed apps with a live process
	UpdatedAt  int64        `json:"updatedAt"`
}

const psCmd = "ps -A -o USER,NAME"

// topAllowed: what may stay on the renter's virtual display. In the work profile, only apps from the
// profile itself (allowed by the host, system screens such as Google sign-in, and Chrome login
// tabs); a host app (user 0) there would show host data and is closed.
func topAllowed(t Top, p *HostPolicy, launcher string, user int) bool {
	if t.Pkg == "" || t.Pkg == "android" || t.Pkg == "com.android.systemui" {
		return true
	}
	if user > 0 && t.User != user {
		return false
	}
	return p.allowed(t.Pkg, launcher) || t.customTab()
}

// runningApps crosses the process list with the allowed apps (includes processes like pkg:push).
// user > 0: only work-profile processes (u10_a271...); 0: the main user's.
func runningApps(ps string, p *HostPolicy, user int) []CatalogApp {
	alive := map[string]bool{}
	prefix := fmt.Sprintf("u%d_", user)
	for _, l := range strings.Split(ps, "\n") {
		f := strings.Fields(l)
		if len(f) != 2 || !strings.HasPrefix(f[0], prefix) {
			continue
		}
		name := f[1]
		if i := strings.IndexByte(name, ':'); i > 0 {
			name = name[:i]
		}
		alive[name] = true
	}
	out := []CatalogApp{}
	for _, pkg := range p.AllowedApps {
		if alive[pkg] {
			out = append(out, CatalogApp{Name: appName(pkg), Package: pkg})
		}
	}
	return out
}

// appName: friendly name from the catalog, or the package.
func appName(pkg string) string {
	for _, c := range SocialCatalog {
		if c.Package == pkg {
			return c.Name
		}
	}
	if n, ok := appLabels.Load(pkg); ok {
		return n.(string) // name Android gave it (apps installed by the host, catalog.go)
	}
	return pkg
}

// watch closes what is not allowed on the virtual display and keeps the device awake with the splash.
func (r *Registry) watch(ctx context.Context, serial, sessionID string, since int64, p *HostPolicy, launcher string) {
	tick := time.NewTicker(1500 * time.Millisecond)
	defer tick.Stop()
	lastBlocked, fg := "", ""
	owner, _ := r.isOwner(ctx, serial) // only decides how the watcher acts; the work profile doesn't depend on it
	user, pin := 0, ""
	r.with(serial, func(d *Device) { user, pin = d.profileUser, d.profilePIN })
	dedicated, home := r.Dedicated(serial), ""
	if dedicated {
		home = r.launcher(ctx, serial) // the phone's home screen: the renter is sent back to the session
	}
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		noPing := false
		r.with(serial, func(d *Device) { noPing = d.noPing })
		if user > 0 && n%4 == 0 && !noPing { // heartbeat for the profile's app (~6 s)
			res, err := r.hostCmdUser(ctx, serial, user, "PING", "")
			if err == nil && strings.HasPrefix(res, "inactive") || err != nil && !r.profileExists(ctx, serial, user) {
				log.Printf("%s: o perfil do locatário já foi apagado no aparelho (interruptor de segurança)", serial)
				go r.endSession(serial, sessionID, "device_wiped")
				return
			}
			if n%8 == 0 { // profile locked (Android locks it along with the screen): unlock with the session password
				if out, _ := r.adb.Shell(ctx, serial, fmt.Sprintf("am get-started-user-state %d", user), 5*time.Second); strings.Contains(out, "RUNNING_LOCKED") {
					r.unlockProfile(ctx, serial, user, pin)
				}
			}
		}
		if owner && n%4 == 0 { // heartbeat for the safety switch (~6 s)
			if res, err := r.hostCmd(ctx, serial, "PING", ""); err == nil && strings.HasPrefix(res, "inactive") {
				log.Printf("%s: o aparelho já apagou a sessão (interruptor de segurança)", serial)
				go r.endSession(serial, sessionID, "device_wiped")
				return
			}
		}
		out, err := r.adb.Shell(ctx, serial, watchCmd, 5*time.Second)
		if err != nil {
			continue
		}
		tops, asleep := parseWatch(out)
		if dedicated {
			if asleep { // scrcpy keeps it on (stay_awake); covers the power button pressed by hand
				r.adb.Shell(ctx, serial, "input keyevent KEYCODE_WAKEUP; wm dismiss-keyguard", 5*time.Second)
			}
			asleep = false
		} else if t := tops[0]; user > 0 && t.User == user {
			// renter's app on the physical screen (the host would see it): close it and bring the splash back
			r.adb.Shell(ctx, serial, fmt.Sprintf("am force-stop --user %d %s", user, shellQuote(t.Pkg)), 10*time.Second)
			r.store.Audit("physical_screen_block", serial, map[string]any{"session": sessionID, "package": t.Pkg, "app": appName(t.Pkg)})
			log.Printf("%s: %s do perfil apareceu na tela física; fechado", serial, t.Pkg)
			asleep = true
		}
		if asleep {
			r.showSplash(ctx, serial, since, p) // wakes up and puts the splash in front
		}
		if n%4 == 2 { // renter apps running (~6 s)
			if ps, err := r.adb.Shell(ctx, serial, psCmd, 5*time.Second); err == nil {
				act := &Activity{Running: runningApps(ps, p, user), UpdatedAt: time.Now().UnixMilli()}
				if fg != "" {
					act.Foreground = &CatalogApp{Name: appName(fg), Package: fg}
				}
				r.with(serial, func(d *Device) { d.Activity = act })
			}
		}
		st := r.streams.Get(serial)
		if st == nil {
			continue // nobody watching: the virtual display doesn't exist
		}
		id, ok := st.SessionScreen()
		if !ok {
			continue
		}
		top := tops[id]
		pkg := top.Pkg
		if dedicated && top.User == 0 && home != "" && pkg == home {
			// Home or a gesture took the renter to the phone's home screen (host apps): back to the session
			last := ""
			r.with(serial, func(d *Device) { last = d.lastApp })
			if last == "" || r.launchApp(ctx, serial, st, last) != nil {
				st.broadcast(Msg{Text: jsonMsg(map[string]string{"type": "picker"})})
			}
			continue
		}
		if !topAllowed(top, p, launcher, user) && !(user > 0 && top.User == user && r.sessionApp(serial, pkg)) {
			r.adb.Shell(ctx, serial, fmt.Sprintf("am force-stop --user %d %s", top.User, shellQuote(pkg)), 10*time.Second)
			if pkg != lastBlocked {
				r.store.Audit("policy_block", serial, map[string]any{"session": sessionID, "package": pkg})
				log.Printf("%s: %s fora da política, fechado", serial, pkg)
			}
			st.broadcast(Msg{Text: jsonMsg(map[string]string{"type": "blocked", "package": pkg})})
			lastBlocked = pkg
			continue
		}
		lastBlocked = ""
		if pkg != "" && !systemPassThrough[pkg] && pkg != launcher {
			r.with(serial, func(d *Device) {
				d.lastApp = pkg
				if d.Activity != nil {
					a := *d.Activity
					a.Foreground = &CatalogApp{Name: appName(pkg), Package: pkg}
					d.Activity = &a
				}
			})
			if pkg != fg {
				r.store.Audit("app_foreground", serial, map[string]any{"session": sessionID, "package": pkg, "app": appName(pkg)})
				var opened []string
				r.with(serial, func(d *Device) {
					if !slices.Contains(d.openedApps, pkg) {
						d.openedApps = append(d.openedApps, pkg)
					}
					opened = slices.Clone(d.openedApps)
				})
				st.broadcast(Msg{Text: openedMsg(opened, pkg)})
			}
			fg = pkg
		}
	}
}

// onStreamReady opens an app on the virtual display as soon as the video connects (without an app it
// produces no frames at all): the last one the renter used or the first allowed one.
func (r *Registry) onStreamReady(serial string, st *Stream) {
	// virtual display (its id may not be known yet: launchApp waits) or the main one of a dedicated phone
	if virtual, _ := st.Display(); !virtual && !st.isMain() {
		return
	}
	p := r.Policy(serial)
	d, ok := r.Get(serial)
	if p == nil || !ok || d.Session == nil {
		return
	}
	pkg := ""
	r.with(serial, func(dd *Device) { pkg = dd.lastApp })
	if pkg == "" { // start of the session: the renter picks among the apps allowed by the host
		st.broadcast(Msg{Text: jsonMsg(map[string]string{"type": "picker"})})
		return
	}
	if err := r.launchApp(context.Background(), serial, st, pkg); err != nil {
		log.Printf("%s: abrir %s: %v", serial, pkg, err)
	}
}

// startPolicy runs in Reserve. No policy = the fleet's own device, nothing changes.
func (r *Registry) startPolicy(serial, sessionID string, since int64) error {
	p := r.Policy(serial)
	proxy := r.sessionProxy(serial, sessionID)
	if p == nil {
		if proxy != "" {
			return errProxyNoProfile
		}
		return nil
	}
	if d, ok := r.Get(serial); ok && d.Health != nil && d.Health.SDK > 0 && d.Health.SDK < r.minSDKFor(serial) {
		if r.Dedicated(serial) {
			return fmt.Errorf("celular dedicado precisa de Android 10 ou mais novo (perfil de trabalho)")
		}
		return fmt.Errorf("aparelho de host precisa de Android 13 ou mais novo (tela virtual isolada)")
	}
	dedicated := r.Dedicated(serial)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	r.waitWarm(serial)                                // the cleanup below must not delete the profile being prepared
	if err := r.liftPolicy(ctx, serial); err != nil { // leftover from a previous session
		return err
	}
	if err := r.ensureSplash(ctx, serial); err != nil {
		log.Printf("%s: splash indisponível: %v", serial, err) // privacy comes from the virtual display
	}
	r.quietAbiWarning(ctx, serial)
	go r.fetchIcons(context.Background(), serial, p.AllowedApps)
	var launcher string
	ok, why, err := r.profileCapable(ctx, serial)
	if err != nil {
		return err // no confirmation, no old model: the session fails and the phone is cleaned afterwards
	}
	if ok {
		if _, err := r.startProfile(ctx, serial, sessionID, since, p); err != nil {
			return err
		}
	} else {
		if proxy != "" {
			return errProxyNoProfile
		}
		log.Printf("%s: sem perfil de trabalho (%s): modelo antigo", serial, why)
		l, err := r.applyPolicy(ctx, serial, sessionID, since, p)
		if err != nil {
			return err
		}
		launcher = l
	}
	if !dedicated { // dedicated phone: the main display is the renter's screen
		r.showSplash(ctx, serial, since, p)
	}
	wctx, wcancel := context.WithCancel(context.Background())
	ok = r.with(serial, func(d *Device) {
		if d.Session != nil && d.Session.ID == sessionID {
			d.stopWatch = wcancel
			d.lastApp, d.openedApps = "", nil
		}
	})
	if !ok {
		wcancel()
		return ErrNotFound
	}
	r.streams.Restart(serial) // whoever was watching the main display reconnects straight onto the virtual display
	go r.watch(wctx, serial, sessionID, since, p, launcher)
	return nil
}

/* ---------- device administrator (Device Owner) ---------- */

var broadcastDataRe = regexp.MustCompile(`data="([^"]*)"`)

// hostCmd sends a command to the Real Cloud app and returns the reply (broadcast data).
// Every command goes through the foreground broadcast queue (--receiver-foreground): right after
// a profile is created, Android 10 (Galaxy S9+, 15/12/2026) fills the background queue with
// system broadcasts and a command in it waited past the 20 s timeout; the foreground queue
// answered in 0.2 s.
func (r *Registry) hostCmd(ctx context.Context, serial, action, extras string) (string, error) {
	return r.hostCmdT(ctx, serial, action, extras, 20*time.Second)
}

func (r *Registry) hostCmdT(ctx context.Context, serial, action, extras string, timeout time.Duration) (string, error) {
	out, err := r.adb.Shell(ctx, serial, "am broadcast --receiver-foreground -n "+splashPkg+"/.ControlReceiver -a "+splashPkg+"."+action+" "+extras, timeout)
	if err != nil {
		return "", err
	}
	m := broadcastDataRe.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("%s: app da Real Cloud não respondeu: %s", action, strings.TrimSpace(out))
	}
	return m[1], nil
}

// isOwner: the app is administrator of the whole device (old model). A work profile owner
// ("ProfileOwner") doesn't count.
func (r *Registry) isOwner(ctx context.Context, serial string) (bool, error) {
	// retries: while a work profile is being created/removed "dpm list-owners" can fail once (seen on the
	// A25 on 16/12/2026), and a failure here sends a working phone to quarantine
	var err error
	for try := 0; try < 4; try++ {
		if try > 0 {
			time.Sleep(2 * time.Second)
		}
		var out string
		if out, err = r.adb.Shell(ctx, serial, "dpm list-owners", 10*time.Second); err == nil {
			return isDeviceOwnerLine(out), nil
		}
	}
	return false, fmt.Errorf("consultar administrador do aparelho: %s", humanizeAdbError(err))
}

func isDeviceOwnerLine(out string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, splashPkg+"/") && strings.Contains(l, "DeviceOwner") {
			return true
		}
	}
	return false
}

// Enroll installs the app and makes it device administrator. Android only accepts this on a device
// with no accounts at all (freshly reset): it is the host's sign-up step.
func (r *Registry) Enroll(ctx context.Context, serial string) (string, error) {
	if err := r.ensureSplash(ctx, serial); err != nil {
		return "", err
	}
	owner, err := r.isOwner(ctx, serial)
	if err != nil {
		return "", err
	}
	if owner {
		return "já é administrador", nil
	}
	out, err := r.adb.Shell(ctx, serial, "dpm set-device-owner "+splashPkg+"/.AdminReceiver", 30*time.Second)
	if err != nil || !strings.Contains(out, "Success") {
		return strings.TrimSpace(out), fmt.Errorf("não deu para tornar administrador (o aparelho precisa estar sem contas): %s %v", strings.TrimSpace(out), err)
	}
	r.store.Audit("enrolled", serial, nil)
	return strings.TrimSpace(out), nil
}

// Unenroll removes the administrator and uninstalls the app (the host leaves the program). Without
// test mode in the APK, this is the only way besides a factory reset: the host can't disarm the switch over adb.
func (r *Registry) Unenroll(ctx context.Context, serial string) error {
	owner, err := r.isOwner(ctx, serial)
	if err != nil {
		return err
	}
	if owner {
		res, err := r.hostCmd(ctx, serial, "UNENROLL", "")
		if err != nil {
			return err
		}
		if !strings.HasPrefix(res, "ok") {
			return fmt.Errorf("o app recusou o descadastro: %s", res)
		}
	}
	// Android allows uninstalling a few moments after the administrator is removed
	var out string
	for i := 0; i < 10; i++ {
		out, _ = r.adb.Shell(ctx, serial, "pm uninstall "+splashPkg, 30*time.Second)
		if strings.Contains(out, "Success") {
			break
		}
		time.Sleep(time.Second)
	}
	if !strings.Contains(out, "Success") {
		return fmt.Errorf("desinstalar o app: %s", strings.TrimSpace(out))
	}
	r.store.Audit("unenrolled", serial, nil)
	return nil
}
