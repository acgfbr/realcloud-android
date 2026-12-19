package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

/*
Work profile model (P0.1). Each session gets a new work profile on the host's phone, with our app
as owner of the profile only. The apps allowed by the host are enabled inside the profile (same
APK, separate data), the tenant can sign in with their own Google account and, at the end, the whole
profile is deleted in ~0.5 s (apps, logins, accounts, files).

The safety switch runs in the profile's app: with no signal from the agent, a loose cable (20 s) or
a reboot, it deletes the profile on its own. The splash stays on the host's side (user 0).
*/

const profileName = "realcloud"

var (
	createdUserRe = regexp.MustCompile(`created user id (\d+)`)
	userLineRe    = regexp.MustCompile(`UserInfo\{(\d+):([^:]*):([0-9a-fA-F]+)\}`)
)

// profileCapable: the phone supports a work profile and is not on the old model (an administrator
// of the whole device blocks creating a profile).
//
// An adb error (cable dropped, phone rebooting) comes back as err, NEVER as "not supported": falling
// into the old model by mistake would wipe apps from the host's user and open the session there (it
// nearly happened on 08/12/2026: USB dropped mid-session and the empty reply turned into "no profile").
func (r *Registry) profileCapable(ctx context.Context, serial string) (bool, string, error) {
	out, err := r.adb.Shell(ctx, serial, "pm has-feature android.software.managed_users", 10*time.Second)
	if err != nil {
		return false, "", fmt.Errorf("consultar perfil de trabalho: %s", humanizeAdbError(err))
	}
	switch strings.TrimSpace(out) {
	case "true":
	case "false":
		return false, "o celular não tem perfil de trabalho (Android Go?)", nil
	default:
		return false, "", fmt.Errorf("consultar perfil de trabalho: resposta inesperada %q", strings.TrimSpace(out))
	}
	owner, err := r.isOwner(ctx, serial)
	if err != nil {
		return false, "", err
	}
	if owner {
		return false, "o app da Real Cloud é administrador do aparelho (modelo antigo)", nil
	}
	return true, "", nil
}

type androidUser struct {
	ID   int
	Name string
}

func parseUsers(out string) []androidUser {
	var us []androidUser
	for _, m := range userLineRe.FindAllStringSubmatch(out, -1) {
		id, _ := strconv.Atoi(m[1])
		us = append(us, androidUser{ID: id, Name: m[2]})
	}
	return us
}

// removeProfiles deletes leftover Real Cloud profiles (previous session, agent crash), except the
// pre-warmed one. Other profiles (the host's work profile, Secure Folder) are never touched.
func (r *Registry) removeProfiles(ctx context.Context, serial string) error {
	out, err := r.adb.Shell(ctx, serial, "pm list users", 10*time.Second)
	if err != nil {
		return err
	}
	warm := 0
	r.with(serial, func(d *Device) { warm = d.warmProfile })
	for _, u := range parseUsers(out) {
		if u.ID == 0 || u.Name != profileName || u.ID == warm {
			continue
		}
		if err := r.removeProfile(ctx, serial, u.ID); err != nil {
			return err
		}
	}
	return nil
}

// removeProfile deletes a profile and only returns once it is really gone from the user list: on
// the A06 removal sometimes fails or takes a while (found by the smoke test: a "deleted" profile was
// still there and the cleanup sent the phone to quarantine). Retries for up to ~40 s.
func (r *Registry) removeProfile(ctx context.Context, serial string, user int) error {
	r.imeToOwner(ctx, serial, user)
	var last string
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
		if out, err := r.adb.Shell(ctx, serial, "pm list users", 10*time.Second); err == nil {
			gone := true
			for _, u := range parseUsers(out) {
				if u.ID == user {
					gone = false
				}
			}
			if gone {
				if attempt > 0 {
					r.store.Audit("profile_removed", serial, map[string]any{"user": user, "attempts": attempt})
					log.Printf("%s: perfil %d apagado", serial, user)
					r.pruneMediaRecovery(ctx, serial)
				}
				return nil
			}
		}
		res, err := r.adb.Shell(ctx, serial, fmt.Sprintf("pm remove-user %d", user), 30*time.Second)
		last = strings.TrimSpace(res)
		if err != nil {
			last += " " + err.Error()
		}
	}
	return fmt.Errorf("apagar o perfil %d: continua no celular depois de várias tentativas (%s)", user, last)
}

func randomPIN() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1e8))
	return fmt.Sprintf("%08d", n.Int64())
}

// profileKeep: apps with an icon that stay in the profile besides the ones allowed by the host (file
// picker for posting). The rest of the apps with an icon leave the profile before it starts: on the
// A06 the profile was born with 358 apps and the phone ran out of memory during first-time setup.
var profileKeep = map[string]bool{
	splashPkg:                        true,
	"com.google.android.documentsui": true,
	"com.android.documentsui":        true,
}

// profileHeavy: icon-less services that are heavy and useless to the renter.
var profileHeavy = []string{
	"com.android.vending",                // Play Store (background updates)
	"com.osp.app.signin",                 // Samsung account
	"com.google.android.as",              // Android System Intelligence
	"com.samsung.android.app.contacts",   // Samsung contacts
	"com.google.android.apps.bard",       // Gemini
	"com.google.android.apps.maps",       // Maps
	"com.google.android.youtube",         // YouTube
	"com.microsoft.skydrive",             // OneDrive
	"com.sidia.suframa.notification",     // Samsung notice that opens on its own on the physical screen
	"com.google.android.apps.restore",    // "restore backup", opens on its own after Google sign-in
	"com.google.android.setupwizard",     // Google initial setup
	"com.sec.android.app.SecSetupWizard", // Samsung initial setup
}

// createProfile creates a slimmed-down profile with our app as owner and starts it.
func (r *Registry) createProfile(ctx context.Context, serial string, allowed []string) (int, error) {
	out, _ := r.adb.Shell(ctx, serial, "pm list users", 10*time.Second)
	for _, u := range parseUsers(out) {
		if u.ID != 0 && u.Name != profileName {
			return 0, fmt.Errorf("o celular já tem outro perfil (%q, usuário %d): só cabe um perfil de trabalho por aparelho", u.Name, u.ID)
		}
	}
	// Right after deleting a profile Android is still finishing the removal in the background and refuses
	// to create another one ("couldn't create User"): retries for up to ~20 s (found by the smoke test).
	var err error
	var m []string
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(2500 * time.Millisecond):
			}
		}
		out, err = r.adb.Shell(ctx, serial, "pm create-user --profileOf 0 --managed "+profileName, time.Minute)
		if m = createdUserRe.FindStringSubmatch(out); err == nil && m != nil {
			break
		}
		// Android's text may come in the output or in the adb error
		if msg := out + fmt.Sprint(err); !strings.Contains(msg, "couldn't create User") {
			break
		}
		log.Printf("%s: o Android ainda não liberou criar o perfil (tentativa %d); esperando", serial, attempt+1)
	}
	if err != nil || m == nil {
		return 0, fmt.Errorf("criar o perfil: %s %v", strings.TrimSpace(out), err)
	}
	user, _ := strconv.Atoi(m[1])
	fail := func(step string, out string, err error) (int, error) {
		r.removeProfile(context.Background(), serial, user)
		return 0, fmt.Errorf("%s: %s %v", step, strings.TrimSpace(out), err)
	}
	u := strconv.Itoa(user)
	// slim it down before starting: the removed apps never get to run in the profile
	keep := map[string]bool{}
	for k := range profileKeep {
		keep[k] = true
	}
	for _, a := range allowed {
		keep[a] = true
	}
	// the main user's list: the freshly created profile doesn't fully answer queries yet
	la, _ := r.adb.Shell(ctx, serial, launchableCmd, 30*time.Second)
	var drop []string
	inProfile, _ := r.adb.Shell(ctx, serial, "pm list packages --user "+u, 30*time.Second)
	for _, pkg := range append(parseComponents(la), profileHeavy...) {
		if !keep[pkg] && strings.Contains(inProfile, "package:"+pkg+"\n") {
			drop = append(drop, pkg)
		}
	}
	if len(drop) > 0 {
		r.adb.Shell(ctx, serial, "for p in "+strings.Join(drop, " ")+"; do pm uninstall --user "+u+" $p >/dev/null 2>&1; done; true", 2*time.Minute)
	}
	if out, err := r.adb.Shell(ctx, serial, "pm install-existing --user "+u+" "+splashPkg, time.Minute); err != nil || !strings.Contains(out, "installed") {
		return fail("instalar o app no perfil", out, err)
	}
	if out, err := r.adb.Shell(ctx, serial, "dpm set-profile-owner --user "+u+" "+splashPkg+"/.AdminReceiver", time.Minute); err != nil || !strings.Contains(out, "Success") {
		return fail("dono do perfil", out, err)
	}
	// session files (files.go): the app lists and creates in the profile's MediaStore; all-files access
	// only in this profile, which belongs to the renter and is gone at the end of the session
	r.adb.Shell(ctx, serial, "appops set --user "+u+" "+splashPkg+" MANAGE_EXTERNAL_STORAGE allow", 20*time.Second)
	if out, err := r.adb.Shell(ctx, serial, "am start-user -w "+u, time.Minute); err != nil || !strings.Contains(out, "Success") {
		return fail("iniciar o perfil", out, err)
	}
	log.Printf("%s: perfil %d criado (%d apps tirados do perfil)", serial, user, len(drop))
	return user, nil
}

// warmThermalMax: above this Android thermal status (THERMAL_STATUS_MODERATE or higher) a phone with
// little memory does not pre-warm: creating an Android user with the phone hot and low on memory brought
// down the A06's framework (08/12/2026: system_server restarted on its own right after a pre-warm).
// A phone with room to spare pre-warms anyway, up to SEVERE: skipping it saves no heat (the next session
// creates the profile all the same, with the renter waiting ~30 s instead of ~13 s), and in a hot city
// (16/12/2026) SKIN at 45 °C with status 3 is the normal day, not an exception.
const (
	warmThermalMax      = 1
	warmThermalHardMax  = 3    // CRITICAL (4) and above: never
	warmRoomyRAMTotalMB = 6000 // 6 GB phones and up...
	warmRoomyFreeMB     = 1500 // ...with at least this much available
)

// canWarm: phone free, no profile ready, no cleanup or quarantine, outside the 10 min wait
// after an attempt, and not too hot for its memory (warmThermalMax).
func canWarm(d *Device, now int64) bool {
	hot := false
	if h := d.Health; h != nil && h.ThermalStatus > warmThermalMax {
		roomy := h.RAMTotalMB >= warmRoomyRAMTotalMB && h.RAMTotalMB-h.RAMUsedMB >= warmRoomyFreeMB
		hot = h.ThermalStatus > warmThermalHardMax || !roomy
	}
	return d.Session == nil && !d.warming && d.warmProfile == 0 && !d.cleaning && !d.quarantine && !hot && now-d.warmTried > 10*60*1000
}

// warmUp prepares the next session's profile while the phone is free: creates it, waits for the first
// Google setup to finish and stops it. The session only starts it, unlocks it and installs the apps.
func (r *Registry) warmUp(serial string) {
	p := r.Policy(serial)
	start := false
	r.with(serial, func(d *Device) {
		if canWarm(d, time.Now().UnixMilli()) {
			d.warming, d.warmTried, start = true, time.Now().UnixMilli(), true
		}
	})
	if !start || p == nil {
		r.with(serial, func(d *Device) {
			if start {
				d.warming = false
			}
		})
		return
	}
	if !takeHeavy() { // other phones are preparing: try again on a later tick
		r.with(serial, func(d *Device) { d.warming, d.warmTried = false, 0 })
		return
	}
	held := true
	release := func() {
		if held {
			held = false
			giveHeavy()
		}
	}
	defer release()
	defer r.with(serial, func(d *Device) { d.warming = false })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if ok, _, err := r.profileCapable(ctx, serial); !ok || err != nil {
		return
	}
	// a newly connected phone may not have the Real Cloud app yet: the profile copies it from the owner
	// (pm install-existing), so without this the pre-warm fails and the phone never passes the smoke test
	if err := r.ensureSplash(ctx, serial); err != nil {
		log.Printf("%s: perfil pré-aquecido: app da Real Cloud: %v", serial, err)
		return
	}
	if err := r.removeProfiles(ctx, serial); err != nil {
		log.Printf("%s: perfil pré-aquecido: %v", serial, err)
		return
	}
	r.quietAbiWarning(ctx, serial)
	r.pruneMediaRecovery(ctx, serial) // without this the new profile may be unable to save media (files.go)
	t0 := time.Now()
	user, err := r.createProfile(ctx, serial, p.AllowedApps)
	if err != nil {
		log.Printf("%s: perfil pré-aquecido: %v", serial, err)
		return
	}
	// it can be used now; a session arriving now takes the running profile
	r.with(serial, func(d *Device) { d.warmProfile, d.warming, d.warmTried, d.warmSettled = user, false, 0, false })
	r.store.Audit("profile_warm", serial, map[string]any{"user": user, "seconds": time.Since(t0).Seconds()})
	log.Printf("%s: perfil %d pré-aquecido em %.0fs, esperando a próxima sessão", serial, user, time.Since(t0).Seconds())
	// opens each allowed app once (the 1st launch in a new profile takes ~30 s) and lets the first
	// Google setup finish; then stops it, so it doesn't weigh on the host's phone
	settle := time.Now()
	r.prewarmApps(ctx, serial, user, p.AllowedApps)
	release() // the heavy part (profile + 1st open of the apps) is over; the wait below is light
	if rest := 90*time.Second - time.Since(settle); rest > 0 {
		time.Sleep(rest)
	}
	// takes the profile off the shelf while stopping it, so no session grabs it midway
	still := false
	r.with(serial, func(d *Device) {
		if d.warmProfile == user {
			still, d.warmProfile, d.warming = true, 0, true
		}
	})
	if still {
		r.imeToOwner(ctx, serial, user)
		r.adb.Shell(ctx, serial, fmt.Sprintf("am stop-user -w -f %d", user), time.Minute)
		r.with(serial, func(d *Device) { d.warmProfile, d.warming, d.warmSettled = user, false, true })
		log.Printf("%s: perfil %d desligado até a próxima sessão", serial, user)
	}
}

// startProfile starts the session's profile (the pre-warmed one or a new one), installs the
// allowed apps in it and arms the switch.
// prewarmApps opens each allowed app once inside the pre-warmed profile, on a virtual display that
// nobody sees (the host notices nothing and their sound keeps playing). The 1st launch of an app in a
// new profile takes ~30 s (first-use initialization); done here, the renter opens it in seconds.
// Stops immediately if a session takes the profile.
// prewarmWatchMin: minimum time watching the physical screen after opening each app during preparation.
const prewarmWatchMin = 6 * time.Second

func (r *Registry) prewarmApps(ctx context.Context, serial string, user int, apps []string) {
	still := func() bool {
		ok := false
		r.with(serial, func(d *Device) { ok = d.warmProfile == user && d.Session == nil })
		return ok
	}
	// Android 13 or older: the main screen opened by a trampoline screen (YouTube) goes to the
	// physical screen (seen on the Galaxy M62, 09/12/2026). There preparation doesn't open apps (only creates the profile).
	leaks := false
	r.with(serial, func(d *Device) { leaks = d.prewarmLeaks || (d.Health != nil && d.Health.SDK > 0 && d.Health.SDK < 34) })
	if len(apps) == 0 || !still() || leaks || r.Dedicated(serial) { // dedicated: no virtual display to prepare on
		return
	}
	t0 := time.Now()
	r.with(serial, func(d *Device) { d.prewarm = true })
	defer func() {
		r.with(serial, func(d *Device) { d.prewarm = false })
		if still() {
			r.streams.Restart(serial) // closes the preparation's virtual display
		}
	}()
	r.streams.Restart(serial) // whoever was watching the main display (panel) reconnects to the virtual one
	sub := r.streams.Subscribe(serial)
	defer r.streams.Unsubscribe(serial, sub)
	var frames atomic.Int64
	go func() {
		for m := range sub.C {
			if m.Binary != nil && len(m.Binary) > 0 && m.Binary[0]&wsAudio == 0 {
				frames.Add(1)
			}
		}
	}()
	display := 0
	for w := time.Now(); display == 0 && time.Since(w) < 20*time.Second; time.Sleep(300 * time.Millisecond) {
		if !still() {
			return
		}
		if st := r.streams.Get(serial); st != nil {
			if v, id := st.Display(); v && id > 0 {
				display = id
			}
		}
	}
	if display == 0 {
		log.Printf("%s: preparo dos apps: a tela virtual não subiu", serial)
		return
	}
	done := map[string]string{}
	for _, pkg := range apps {
		if !still() {
			log.Printf("%s: preparo dos apps interrompido (sessão chegou)", serial)
			break
		}
		// the allowed apps enter the profile during the session; here they enter earlier (the session repeats it, no effect)
		r.adb.Shell(ctx, serial, fmt.Sprintf("pm install-existing --user %d %s", user, shellQuote(pkg)), time.Minute)
		out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("cmd package resolve-activity --brief --user %d -a android.intent.action.MAIN -c android.intent.category.LAUNCHER %s", user, shellQuote(pkg)), 10*time.Second)
		f := strings.Fields(strings.TrimSpace(out))
		if err != nil || len(f) == 0 || !strings.Contains(f[len(f)-1], "/") {
			continue
		}
		before, a0 := frames.Load(), time.Now()
		r.adb.Shell(ctx, serial, fmt.Sprintf("am start --user %d --display %d -n %s", user, display, shellQuote(f[len(f)-1])), 15*time.Second)
		// watches the physical screen until the app draws AND for at least prewarmWatchMin: an app with a
		// trampoline screen (YouTube) opens the main screen later, and on Android 13 it may go to the physical screen
		for time.Since(a0) < 60*time.Second && still() && (frames.Load()-before < 5 || time.Since(a0) < prewarmWatchMin) {
			time.Sleep(400 * time.Millisecond)
			// the host must not see anything: a profile app on the physical screen is closed and preparation stops for good
			if o, err := r.adb.Shell(ctx, serial, watchCmd, 5*time.Second); err == nil {
				if tops, _ := parseWatch(o); tops[0].User == user {
					r.adb.Shell(ctx, serial, fmt.Sprintf("am force-stop --user %d %s", user, shellQuote(tops[0].Pkg)), 10*time.Second)
					r.with(serial, func(d *Device) { d.prewarmLeaks = true })
					r.store.Audit("profile_prewarm_leak", serial, map[string]any{"user": user, "package": tops[0].Pkg})
					log.Printf("%s: preparo: %s apareceu na tela física; fechado, e o preparo não abre mais apps neste celular", serial, tops[0].Pkg)
					return
				}
			}
		}
		// even if it doesn't draw in time, the first-use initialization is done: in the session, the app
		// opened in ~4 s after preparation (versus ~31 s without it)
		drew := "sem quadro ainda"
		if frames.Load()-before >= 5 {
			drew = "desenhou"
		}
		done[appName(pkg)] = fmt.Sprintf("%.0fs, %s", time.Since(a0).Seconds(), drew)
	}
	r.store.Audit("profile_prewarm", serial, map[string]any{"user": user, "apps": done, "seconds": time.Since(t0).Seconds()})
	log.Printf("%s: perfil %d: apps abertos uma vez no preparo %v (%.0fs)", serial, user, done, time.Since(t0).Seconds())
}

// waitWarm waits for the pre-warmed profile's preparation to finish (up to 2 min). It must come before
// any profile cleanup: deleting the profile mid-preparation hung its `am start-user`
// and the session waited over a minute.
func (r *Registry) waitWarm(serial string) {
	for i := 0; i < 240; i++ {
		warming := false
		r.with(serial, func(d *Device) { warming = d.warming })
		if !warming {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (r *Registry) startProfile(ctx context.Context, serial, sessionID string, since int64, p *HostPolicy) (int, error) {
	t0 := time.Now()
	wipeAfter := r.cfg.WipeAfter
	r.with(serial, func(d *Device) {
		if d.wipeOverride > 0 {
			wipeAfter = d.wipeOverride // full smoke: proves the switch without waiting 5 min
		}
	})
	r.waitWarm(serial) // preparation in progress: wait for it to finish so as not to create two profiles
	user, warm := 0, false
	r.with(serial, func(d *Device) { user, d.warmProfile, d.warmSettled = d.warmProfile, 0, false })
	if user > 0 && r.profileExists(ctx, serial, user) {
		out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("am start-user -w %d", user), time.Minute)
		if err == nil && strings.Contains(out, "Success") {
			warm = true
		} else {
			log.Printf("%s: perfil pré-aquecido %d não ligou (%s %v); criando outro", serial, user, strings.TrimSpace(out), err)
		}
	}
	if !warm {
		if user > 0 {
			// never two profiles: if the old one doesn't go away, the session fails (and the cleanup tries again)
			if err := r.removeProfile(ctx, serial, user); err != nil {
				return 0, err
			}
		}
		var err error
		if user, err = r.createProfile(ctx, serial, p.AllowedApps); err != nil {
			return 0, err
		}
	}
	fail := func(step string, out string, err error) (int, error) {
		r.removeProfile(context.Background(), serial, user)
		return 0, fmt.Errorf("%s: %s %v", step, strings.TrimSpace(out), err)
	}
	u := strconv.Itoa(user)
	// password for the profile only: with the profile locked, the host can't open the renter's apps
	pin := randomPIN()
	if out, err := r.adb.Shell(ctx, serial, "locksettings set-pin --user "+u+" "+pin, 30*time.Second); err != nil || strings.Contains(strings.ToLower(out), "error") {
		return fail("senha do perfil", out, err)
	}
	if err := r.unlockProfile(ctx, serial, user, pin); err != nil {
		return fail("destravar o perfil", "", err)
	}
	// allowed apps: the same APK as the host's, with separate data inside the profile
	var missing []string
	for _, pkg := range p.AllowedApps {
		out, err := r.adb.Shell(ctx, serial, "pm install-existing --user "+u+" "+shellQuote(pkg), time.Minute)
		if err != nil || !strings.Contains(out, "installed") {
			missing = append(missing, pkg)
		}
	}
	// arms the switch in the profile's app (the freshly created profile takes a few seconds to accept
	// commands; repeats until the app answers as owner)
	var res string
	var err error
	for i := 0; i < 15; i++ {
		res, err = r.hostCmdUser(ctx, serial, user, "SESSION_START", fmt.Sprintf("--es session %s --es renter %s --es suspend , --el timeout %d --el since %d",
			shellQuote(sessionID), shellQuote(strings.Join(p.AllowedApps, ",")+","), wipeAfter.Milliseconds(), since))
		if err == nil && strings.Contains(res, " owner") {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil || !strings.Contains(res, " owner") {
		return fail("armar o interruptor no perfil", res, err)
	}
	// renter's network: before any of the renter's apps runs, the profile only goes out through the proxy
	if proxy := r.sessionProxy(serial, sessionID); proxy != "" {
		if err := r.applyProxy(ctx, serial, user, proxy); err != nil {
			return fail("proxy do locatário", "", err)
		}
	}
	ident := r.readIdentity(ctx, serial, user)
	prev := r.store.LoadLastIdentity(serial)
	r.with(serial, func(d *Device) { d.profileUser, d.profilePIN, d.Identity, d.prevIdentity = user, pin, ident, prev })
	r.store.SaveLastIdentity(serial, ident)
	r.store.Audit("session_identity", serial, map[string]any{"session": sessionID, "profileUser": ident.ProfileUser,
		"androidId": ident.AndroidID, "hostAndroidId": ident.HostAndroidID, "serial": ident.Serial,
		"fingerprint": ident.Fingerprint, "model": ident.Model,
		"previousAndroidId": func() string {
			if prev != nil {
				return prev.AndroidID
			}
			return ""
		}()})
	log.Printf("%s: identidade da sessão: perfil %d, Android ID %s (host %s)", serial, user, ident.AndroidID, ident.HostAndroidID)
	r.store.Audit("policy_applied", serial, map[string]any{"session": sessionID, "via": "work_profile", "user": user, "warm": warm,
		"apps": len(p.AllowedApps) - len(missing), "missing": missing, "wipeAfter": r.cfg.WipeAfter.String(), "seconds": time.Since(t0).Seconds()})
	log.Printf("%s: perfil %d pronto em %.1fs (pré-aquecido: %t; %d apps; faltando no celular: %v; apaga após %s sem sinal)",
		serial, user, time.Since(t0).Seconds(), warm, len(p.AllowedApps)-len(missing), missing, r.cfg.WipeAfter)
	return user, nil
}

// OpenedApps: apps that came to the front during the session, and the last of them.
func (r *Registry) OpenedApps(serial string) (opened []string, current string) {
	r.with(serial, func(d *Device) { opened, current = slices.Clone(d.openedApps), d.lastApp })
	return
}

// openedMsg: control channel message with the apps opened in the session (the picker marks them).
func openedMsg(opened []string, current string) []byte {
	if opened == nil {
		opened = []string{}
	}
	return jsonMsg(map[string]any{"type": "opened", "apps": opened, "current": current})
}

// LastApp: last allowed app opened on the session's virtual display ("" = none yet).
func (r *Registry) LastApp(serial string) string {
	pkg := ""
	r.with(serial, func(d *Device) { pkg = d.lastApp })
	return pkg
}

func (r *Registry) profileExists(ctx context.Context, serial string, user int) bool {
	out, err := r.adb.Shell(ctx, serial, "pm list users", 10*time.Second)
	if err != nil {
		return true // with no answer from the device we can't claim it is gone
	}
	for _, u := range parseUsers(out) {
		if u.ID == user {
			return true
		}
	}
	return false
}

// unlockProfile unlocks the profile with the session password and waits for it to be ready.
func (r *Registry) unlockProfile(ctx context.Context, serial string, user int, pin string) error {
	u := strconv.Itoa(user)
	r.adb.Shell(ctx, serial, "locksettings verify --user "+u+" --old "+pin, 30*time.Second)
	for i := 0; i < 30; i++ {
		out, _ := r.adb.Shell(ctx, serial, "am get-started-user-state "+u, 10*time.Second)
		if strings.Contains(out, "RUNNING_UNLOCKED") {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("perfil %d não destravou", user)
}

// hostCmdUser sends a command to the Real Cloud app inside the profile.
func (r *Registry) hostCmdUser(ctx context.Context, serial string, user int, action, extras string) (string, error) {
	return r.hostCmdUserT(ctx, serial, user, action, extras, 20*time.Second)
}

func (r *Registry) hostCmdUserT(ctx context.Context, serial string, user int, action, extras string, timeout time.Duration) (string, error) {
	out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("am broadcast --user %d --receiver-foreground --include-stopped-packages -n %s/.ControlReceiver -a %s.%s %s",
		user, splashPkg, splashPkg, action, extras), timeout)
	if err != nil {
		return "", err
	}
	m := broadcastDataRe.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("%s: app do perfil não respondeu: %s", action, strings.TrimSpace(out))
	}
	return m[1], nil
}

// launchApp opens an allowed app on the virtual display: inside the profile (am start --user) or, on
// the old model, via scrcpy.
func (r *Registry) launchApp(ctx context.Context, serial string, st *Stream, pkg string) error {
	user := 0
	r.with(serial, func(d *Device) { user = d.profileUser })
	if user == 0 {
		return st.StartApp(pkg)
	}
	// marks the request right away: if the virtual display comes up now, onStreamReady opens this app
	// instead of sending the picker again on top of it
	r.with(serial, func(d *Device) {
		if d.Session != nil {
			d.lastApp = pkg
		}
	})
	// the renter may pick the app before the virtual display exists (the picker shows up immediately):
	// wait for it to be ready instead of failing
	display, ready := st.SessionScreen()
	for t0 := time.Now(); !ready && time.Since(t0) < 10*time.Second; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		if cur := r.streams.Get(serial); cur != nil {
			st = cur
		}
		display, ready = st.SessionScreen()
	}
	if !ready {
		// never on the physical screen (except a dedicated phone): the host would see the renter's app
		return fmt.Errorf("tela virtual ainda não está pronta")
	}
	comp := myIPActivity // our own app has no home-screen icon: "Meu IP" opens its screen (myip.go)
	if pkg != splashPkg {
		out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("cmd package resolve-activity --brief --user %d -a android.intent.action.MAIN -c android.intent.category.LAUNCHER %s", user, shellQuote(pkg)), 10*time.Second)
		comps := parseComponents(out)
		if err != nil || len(comps) == 0 {
			return fmt.Errorf("%s não tem tela inicial no perfil", pkg)
		}
		lines := strings.Fields(strings.TrimSpace(out))
		comp = lines[len(lines)-1]
	}
	res, err := r.adb.Shell(ctx, serial, fmt.Sprintf("am start --user %d --display %d -n %s", user, display, shellQuote(comp)), 15*time.Second)
	if err != nil || strings.Contains(res, "Error") {
		return fmt.Errorf("abrir %s: %s %v", pkg, strings.TrimSpace(res), err)
	}
	go st.KickIfIdle(3 * time.Second)
	return nil
}

var imeUserRe = regexp.MustCompile(`(?m)^\s*mCurrentUserId=(\d+)`)

// imeUser: the user the input method service currently serves (-1 if unknown).
func (r *Registry) imeUser(ctx context.Context, serial string) int {
	out, _ := r.adb.Shell(ctx, serial, "dumpsys input_method | grep -m1 mCurrentUserId=", 10*time.Second)
	if m := imeUserRe.FindStringSubmatch(out); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return -1
}

// imeToOwner hands the keyboard back to the phone's owner before a profile is stopped or deleted.
// Android 14 on the moto g73 (per-profile IME) moves the input method service to the profile when one
// of its apps takes focus; deleting the profile then leaves the service pointing at a user that no
// longer exists and no later profile gets a keyboard until the phone reboots (AOSP bug, fixed later in
// IMMS onUserRemoved). Bringing a window of user 0 to the front while the profile still exists makes
// the service switch back.
//
// The window used for that is the splash, and it must not stay: on 19/12/2026 six moto g73 spent 12
// hours with "Phone in use" and a running session timer on the screen, with nobody renting them (this
// runs after every pre-warm, and only a session's cleanup closed the splash).
func (r *Registry) imeToOwner(ctx context.Context, serial string, user int) {
	if user <= 0 || r.imeUser(ctx, serial) != user {
		return
	}
	defer r.closeIdleSplash(ctx, serial)
	r.adb.Shell(ctx, serial, fmt.Sprintf("am start --user 0 --display 0 -n %s", splashActivity), 10*time.Second)
	for t0 := time.Now(); time.Since(t0) < 6*time.Second; time.Sleep(300 * time.Millisecond) {
		if u := r.imeUser(ctx, serial); u != user {
			log.Printf("%s: teclado devolvido do perfil %d ao usuário %d antes de desligar o perfil", serial, user, u)
			return
		}
	}
	log.Printf("%s: teclado continua no perfil %d ao desligar o perfil (o Android pode prender o teclado até reiniciar)", serial, user)
}

// closeIdleSplash takes the splash off the physical screen when nobody is renting the phone. During a
// session it stays (it is what the host sees), and the session's cleanup closes it.
func (r *Registry) closeIdleSplash(ctx context.Context, serial string) {
	if d, ok := r.Get(serial); !ok || d.Session != nil {
		return
	}
	r.adb.Shell(ctx, serial, "am force-stop --user 0 "+splashPkg, 10*time.Second)
}

// quietAbiWarning turns off Android's "This app isn't compatible with the latest version of Android"
// dialog, shown on the physical screen each time a 32-bit-only app opens on a 64-bit phone (Android
// 14+; AppWarnings.showDeprecatedAbiDialogIfNeeded reads this property). Some apps only exist as
// 32-bit (Twitch) and a renter may install one: the host would find a pile of dialogs on the phone.
// The property is lost on reboot, so it is set again before every profile is prepared.
func (r *Registry) quietAbiWarning(ctx context.Context, serial string) {
	r.adb.Shell(ctx, serial, "setprop debug.wm.disable_deprecated_abi_dialog true", 10*time.Second)
}

// heavySlots optionally caps how many phones on the same computer run the heavy steps at once
// (creating and preparing a profile, the automatic smoke test). Off by default (-heavy-max 0): all
// phones run together. Only for a USB hub whose power supply can't take every phone at full load.
var heavySlots chan struct{}

func setHeavyMax(n int) {
	if n > 0 {
		heavySlots = make(chan struct{}, n)
	}
}

func takeHeavy() bool {
	if heavySlots == nil {
		return true
	}
	select {
	case heavySlots <- struct{}{}:
		return true
	default:
		return false
	}
}

func giveHeavy() {
	if heavySlots != nil {
		<-heavySlots
	}
}
