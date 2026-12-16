package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

/*
The renter's own APK (only if the host turns on "accepts own APK" on the resource; the platform sends the
policy with blockInstalls=false). The APK goes ONLY into the session's work profile (pm install --user
<profile>), never into the host's user (0):

  - no work profile (debug mode, fleet device without policy): does not install;
  - a package that already exists on the phone (in any user) is refused: installing over it would replace the
    host app's APK;
  - a package on the never-allowed list (neverAllowed and the platform's list) is refused;
  - 1st layer, before installing (apkpolicy.go): an APK that asks for SMS, calls, SIM number,
    installing apps, settings, all files, accessibility, device admin, VPN, notification
    listener or keyboard, that has targetSdk < 23 or that is part of a split APK is refused,
    with the list of what it asked for;
  - 2nd layer, after installing and before showing up in the picker (apklockdown.go): app ops
    locked, permissions revoked and fixed, profile restrictions and the Android resolver
    checked; if anything does not check out, the app leaves the profile (fail closed);
  - at the end of the session the profile is deleted and, with it, the app (Android removes a package that is not
    installed in any other user). The cleanup checks that the package is gone from the phone; if something
    user 0 does not have is left over, deletes it; if that fails, the phone goes to quarantine.
*/

const apkMaxBytes = 300 << 20

var (
	ErrApkBlocked = errors.New("o host não permite instalar APK neste celular")
	ErrApkInvalid = errors.New("arquivo não é um APK válido")
	ErrApkDenied  = errors.New("este app não pode ser instalado")
	ErrApkExists  = errors.New("este app já existe no celular do host (peça ao host para liberar)")
	ErrApkTooBig  = fmt.Errorf("APK maior que %d MB", apkMaxBytes>>20)
)

// ApkResult: what came back from the install (the platform records and shows it).
type ApkResult struct {
	Package     string         `json:"package"`
	VersionCode int64          `json:"versionCode,omitempty"`
	VersionName string         `json:"versionName,omitempty"`
	Size        int64          `json:"size"`
	SHA256      string         `json:"sha256"`
	Lockdown    *ApkLockReport `json:"lockdown,omitempty"` // what got locked (apklockdown.go)
}

// apkDenied: never allowed (agent's list) or is on the platform's list (exact package or prefix
// ending in ".").
func apkDenied(pkg string, deny []string) bool {
	if neverAllowed[pkg] || systemPassThrough[pkg] || pkg == splashPkg || pkg == "android" {
		return true
	}
	for _, d := range deny {
		if d == "" {
			continue
		}
		if strings.HasSuffix(d, ".") && strings.HasPrefix(pkg, d) || pkg == d {
			return true
		}
	}
	return false
}

// SessionApps: apps the renter installed in this session (they count as allowed until it ends).
func (r *Registry) SessionApps(serial string) []string {
	var out []string
	r.with(serial, func(d *Device) { out = slices.Clone(d.sessionApks) })
	return out
}

func (r *Registry) sessionApp(serial, pkg string) bool {
	ok := false
	r.with(serial, func(d *Device) { ok = d.Session != nil && slices.Contains(d.sessionApks, pkg) })
	return ok
}

// listedFor: the package shows as installed for the user (exact line of pm list packages).
func listedFor(out, pkg string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) == "package:"+pkg {
			return true
		}
	}
	return false
}

// shellFor: the phone's shell as a shellFunc (apklockdown.go).
func (r *Registry) shellFor(serial string) shellFunc {
	return func(ctx context.Context, cmd string, timeout time.Duration) (string, error) {
		return r.adb.Shell(ctx, serial, cmd, timeout)
	}
}

func (r *Registry) installedForUser(ctx context.Context, serial string, user int, pkg string) (bool, error) {
	out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("pm list packages --user %d %s", user, pkg), 20*time.Second)
	if err != nil {
		return false, err
	}
	return listedFor(out, pkg), nil
}

// packageOnDevice: Android knows the package (installed in some user, or uninstalled with data kept).
func (r *Registry) packageOnDevice(ctx context.Context, serial, pkg string) (bool, error) {
	out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("dumpsys package %s | grep -F -c 'Package [%s]'; true", pkg, pkg), 30*time.Second)
	if err != nil {
		return false, err
	}
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	return n > 0, nil
}

// InstallSessionAPK installs the APK into the session's work profile. deny comes from the platform.
func (r *Registry) InstallSessionAPK(ctx context.Context, serial, sessionID string, src io.Reader, deny []string) (res ApkResult, err error) {
	var user int
	var debug, has bool
	found := r.with(serial, func(d *Device) {
		if d.Session == nil || d.Session.ID != sessionID {
			return
		}
		has, debug, user = true, d.Session.Debug, d.profileUser
	})
	if !found {
		return res, ErrNotFound
	}
	if !has {
		return res, ErrNoSession
	}
	defer func() {
		if err != nil {
			ev := map[string]any{"session": sessionID, "ok": false, "package": res.Package, "sha256": res.SHA256, "size": res.Size, "error": err.Error()}
			var re *ApkRefusedError
			if errors.As(err, &re) {
				ev["code"], ev["denied"] = re.Code, re.Items
			}
			if res.Lockdown != nil {
				ev["lockdown"] = res.Lockdown
			}
			r.store.Audit("apk_install", serial, ev)
		}
	}()
	if p := r.Policy(serial); p == nil || p.BlockInstalls || debug {
		return res, ErrApkBlocked
	}
	if user <= 0 {
		return res, ErrNoProfile
	}

	tmp, err := os.CreateTemp("", "realcloud-apk-*.apk")
	if err != nil {
		return res, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(src, apkMaxBytes+1))
	tmp.Close()
	if err != nil {
		return res, err
	}
	res.Size, res.SHA256 = n, hex.EncodeToString(h.Sum(nil))
	if n > apkMaxBytes {
		return res, ErrApkTooBig
	}
	meta, err := readApkMeta(tmp.Name())
	if err != nil {
		return res, fmt.Errorf("%w: %v", ErrApkInvalid, err)
	}
	res.Package, res.VersionCode, res.VersionName = meta.Package, meta.VersionCode, meta.VersionName
	if !packageRe.MatchString(meta.Package) {
		return res, fmt.Errorf("%w: pacote %q", ErrApkInvalid, meta.Package)
	}
	if apkDenied(meta.Package, deny) {
		return res, ErrApkDenied
	}
	// 1st layer: what the APK declares (SMS, calls, installing apps, accessibility, VPN, split…)
	if err := checkApkStatic(meta); err != nil {
		log.Printf("%s: APK %s recusado: %v", serial, meta.Package, err)
		return res, err
	}
	// the package must not exist outside this session: installing over it would replace the host app
	if !r.sessionApp(serial, meta.Package) {
		exists, err := r.packageOnDevice(ctx, serial, meta.Package)
		if err != nil {
			return res, err
		}
		if exists {
			return res, ErrApkExists
		}
	} else if on0, err := r.installedForUser(ctx, serial, 0, meta.Package); err != nil || on0 {
		if err == nil {
			err = ErrApkExists
		}
		return res, err
	}
	// the session may have ended while the file was arriving
	cur := 0
	r.with(serial, func(d *Device) {
		if d.Session != nil && d.Session.ID == sessionID {
			cur = d.profileUser
		}
	})
	if cur != user {
		return res, ErrNoSession
	}
	// the profile has to be locked before anything goes into it (Session.java, app 0.23+)
	sh := r.shellFor(serial)
	if miss, err := missingRestrictions(ctx, sh, user); err != nil {
		return res, fmt.Errorf("conferir o perfil: %w", err)
	} else if len(miss) > 0 {
		items := make([]ApkDeniedItem, len(miss))
		for i, k := range miss {
			items[i] = ApkDeniedItem{Item: "restrição do perfil " + k, Category: "lockdown"}
		}
		return res, &ApkRefusedError{Code: "apk_lockdown", Items: items, Note: "o perfil da sessão não está travado; o app do celular precisa ser o 0.23 ou mais novo"}
	}

	rnd := make([]byte, 6)
	rand.Read(rnd)
	remote := "/data/local/tmp/rc-apk-" + hex.EncodeToString(rnd) + ".apk"
	defer r.adb.Shell(context.Background(), serial, "rm -f "+remote, 20*time.Second)
	if out, err := r.adb.Run(ctx, serial, 5*time.Minute, "push", tmp.Name(), remote); err != nil {
		return res, fmt.Errorf("enviar o APK ao celular: %s %v", strings.TrimSpace(string(out)), err)
	}
	// --restrict-permissions: without it adb grants the "hard restricted" permissions (SMS, call
	// log) on install; with it not even "Allow" can grant them (apklockdown.go)
	out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("pm install --user %d --restrict-permissions -r %s", user, remote), 5*time.Minute)
	if err != nil || !strings.Contains(out, "Success") {
		return res, fmt.Errorf("instalar no perfil: %s %v", strings.TrimSpace(out), err)
	}
	// checks: in the profile yes, in the host's user no
	if ok, err := r.installedForUser(ctx, serial, user, meta.Package); err != nil || !ok {
		return res, fmt.Errorf("instalar no perfil: o app não apareceu no perfil %d (%v)", user, err)
	}
	if on0, err := r.installedForUser(ctx, serial, 0, meta.Package); err != nil || on0 {
		r.adb.Shell(context.Background(), serial, fmt.Sprintf("pm uninstall --user %d %s", user, meta.Package), time.Minute)
		return res, fmt.Errorf("instalar no perfil: o app apareceu no usuário do host; desfeito (%v)", err)
	}
	// already saved on disk: if the lockdown fails and the app does not leave, the cleanup checks even after
	// an agent crash
	saved := append(r.store.LoadSessionApks(serial), meta.Package)
	slices.Sort(saved)
	r.store.SaveSessionApks(serial, slices.Compact(saved))
	// 2nd layer: app ops, locked permissions, profile restrictions, Android resolver
	locker := &apkLocker{sh: sh, user: user, pkg: meta.Package,
		hostCmd: func(ctx context.Context, action, extras string) (string, error) {
			return r.hostCmdUser(ctx, serial, user, action, extras)
		}}
	rep, lerr := locker.lockDown(ctx)
	res.Lockdown = &rep
	if lerr != nil {
		// fail closed: the app leaves the profile before it can run
		r.adb.Shell(context.Background(), serial, fmt.Sprintf("pm uninstall --user %d %s", user, meta.Package), time.Minute)
		if still, err := r.installedForUser(context.Background(), serial, user, meta.Package); err != nil || still {
			r.adb.Shell(context.Background(), serial, fmt.Sprintf("pm suspend --user %d %s", user, meta.Package), time.Minute)
			log.Printf("%s: APK %s não saiu do perfil %d depois do travamento falhar; pausado até o perfil ser apagado", serial, meta.Package, user)
		}
		log.Printf("%s: APK %s: travamento falhou, removido do perfil: %v", serial, meta.Package, lerr)
		// update of an APK from this session that did not get locked: leaves the picker too
		var list []string
		removed := false
		r.with(serial, func(d *Device) {
			if i := slices.Index(d.sessionApks, meta.Package); i >= 0 {
				d.sessionApks = slices.Delete(d.sessionApks, i, i+1)
				removed = true
			}
			list = slices.Clone(d.sessionApks)
		})
		if removed {
			r.broadcastApps(serial, list)
		}
		var re *ApkRefusedError
		if !errors.As(lerr, &re) {
			lerr = &ApkRefusedError{Code: "apk_lockdown", Note: lerr.Error()}
		}
		return res, lerr
	}
	var list []string
	r.with(serial, func(d *Device) {
		if !slices.Contains(d.sessionApks, meta.Package) {
			d.sessionApks = append(d.sessionApks, meta.Package)
		}
		list = slices.Clone(d.sessionApks)
	})
	r.store.Audit("apk_install", serial, map[string]any{"session": sessionID, "ok": true, "package": meta.Package, "versionCode": meta.VersionCode,
		"versionName": meta.VersionName, "sha256": res.SHA256, "size": res.Size, "user": user, "targetSdk": meta.TargetSdk,
		"permissions": meta.Permissions, "lockdown": rep})
	log.Printf("%s: APK %s instalado e travado no perfil %d (%d bytes; %d app ops, permissões travadas %v, restrições %v)",
		serial, meta.Package, user, res.Size, len(rep.Ops), rep.LockedPermissions, rep.Restrictions)
	r.broadcastApps(serial, list)
	return res, nil
}

// broadcastApps sends the renter the list of picker apps (allowed + installed by them).
func (r *Registry) broadcastApps(serial string, extra []string) {
	st := r.streams.Get(serial)
	p := r.Policy(serial)
	if st == nil || p == nil {
		return
	}
	st.broadcast(Msg{Text: jsonMsg(map[string]any{"type": "apps", "apps": sessionAppList(p, extra)})})
}

// sessionAppList: picker apps = allowed by the host + the APKs the renter installed.
func sessionAppList(p *HostPolicy, extra []string) []CatalogApp {
	apps := allowedList(p)
	for _, pkg := range extra {
		if !slices.ContainsFunc(apps, func(a CatalogApp) bool { return a.Package == pkg }) {
			apps = append(apps, CatalogApp{Name: appName(pkg), Package: pkg})
		}
	}
	return append(apps, myIPApp) // in every session (myip.go)
}

// verifyApksGone runs during cleanup after the profile is deleted: the renter's APKs must be
// gone from the phone. Whatever is left over that the host's user does not have is deleted; if it does not go, error
// (quarantine). User 0 is never touched.
func (r *Registry) verifyApksGone(ctx context.Context, serial string) error {
	pkgs := r.store.LoadSessionApks(serial)
	if len(pkgs) == 0 {
		return nil
	}
	var removed []string
	for _, pkg := range pkgs {
		if !packageRe.MatchString(pkg) {
			continue
		}
		exists, err := r.packageOnDevice(ctx, serial, pkg)
		if err != nil {
			return fmt.Errorf("conferir o APK %s: %s", pkg, humanizeAdbError(err))
		}
		if !exists {
			continue
		}
		on0, err := r.installedForUser(ctx, serial, 0, pkg)
		if err != nil {
			return fmt.Errorf("conferir o APK %s: %s", pkg, humanizeAdbError(err))
		}
		if on0 {
			return fmt.Errorf("APK %s instalado na sessão aparece no usuário do host", pkg)
		}
		out, _ := r.adb.Shell(ctx, serial, "pm uninstall "+pkg, time.Minute)
		if still, err := r.packageOnDevice(ctx, serial, pkg); err != nil || still {
			return fmt.Errorf("APK %s instalado na sessão continua no celular (%s)", pkg, strings.TrimSpace(out))
		}
		removed = append(removed, pkg)
	}
	r.store.SaveSessionApks(serial, nil)
	r.store.Audit("apk_cleanup_ok", serial, map[string]any{"packages": pkgs, "removedAfterProfile": removed})
	return nil
}

/* ---------- disk ---------- */

func (s *Store) LoadSessionApks(serial string) []string {
	b, err := os.ReadFile(s.jsonPath("session-apks", serial))
	if err != nil {
		return nil
	}
	var pkgs []string
	json.Unmarshal(b, &pkgs)
	return pkgs
}

func (s *Store) SaveSessionApks(serial string, pkgs []string) error {
	path := s.jsonPath("session-apks", serial)
	if len(pkgs) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, _ := json.Marshal(pkgs)
	return os.WriteFile(path, b, 0o644)
}
