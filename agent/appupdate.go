package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Keeps the allowed apps on the newest version the extra source has. It also replaces the factory
// placeholders: many phones ship Facebook and Instagram as "version 1", an icon that only opens the
// store, and the renter would get that instead of the app.
//
// Order that protects a session: the files go to the phone first (slow, changes nothing), then, only
// if nobody rented it meanwhile, the install is committed (seconds).

const (
	appUpdateParallel = 2              // phones updating at the same time (shared USB hubs)
	appUpdateRetry    = 6 * time.Hour  // an update that failed; the old version keeps working
	appNeverFitsRetry = 24 * time.Hour // the phone's Android or processor does not take the app
)

// apkVersions is the optional part of apkSource that tells the newest version without downloading.
type apkVersions interface {
	Latest(ctx context.Context, pkg string) int64 // 0 = unknown
}

var errRented = errors.New("celular alugado no meio da atualização")

// outdated returns the apps whose installed version is older than the source's, smallest gap last:
// placeholders (version 1) first, because those do not work at all.
func outdated(apps []ProfileApp, installed map[string]int64, latest func(string) int64) []ProfileApp {
	var out []ProfileApp
	for _, a := range apps {
		if v, ok := installed[a.Package]; ok && v > 0 && v < latest(a.Package) {
			out = append(out, a)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return installed[out[i].Package] == 1 && installed[out[j].Package] != 1 })
	return out
}

// parsePackageVersions reads `pm list packages --show-versioncode`: "package:com.a versionCode:12".
func parsePackageVersions(out string) map[string]int64 {
	m := map[string]int64{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(strings.TrimSpace(l))
		if len(f) < 2 {
			continue
		}
		pkg, ok1 := strings.CutPrefix(f[0], "package:")
		ver, ok2 := strings.CutPrefix(f[1], "versionCode:")
		ver, _, _ = strings.Cut(ver, ",") // one value per user on some versions
		if v, err := strconv.ParseInt(ver, 10, 64); ok1 && ok2 && err == nil {
			m[pkg] = v
		}
	}
	return m
}

// idle: nobody is using the phone and nothing else is working on it.
func (p *Provisioner) idle(serial string) bool {
	d, ok := p.reg.Get(serial)
	return ok && d.AdbState == "device" && d.Status == StatusReady && d.Session == nil && !d.Debug && !d.warming && (d.Smoke == nil || !d.Smoke.Running)
}

// updateApps brings the wanted apps to the newest version, one at a time. base is the phone's status
// (apps that could not be installed stay reported).
func (p *Provisioner) updateApps(ctx context.Context, serial string, base ProfileStatus) {
	box := p.source.Load()
	if box == nil || p.reg.Policy(serial) == nil || !p.idle(serial) {
		return
	}
	src, ok := box.apkSource.(apkVersions)
	if !ok {
		return
	}
	out, err := p.reg.adb.Shell(ctx, serial, "pm list packages --show-versioncode", 20*time.Second)
	if err != nil {
		return
	}
	have := parsePackageVersions(out)
	latest := func(pkg string) int64 { return src.Latest(ctx, pkg) }
	behind := outdated(p.wanted(serial).Apps, have, latest)
	if len(behind) == 0 {
		return
	}
	// the slot comes after knowing there is work: phones already up to date asked for it on every tick
	// and one phone waited half an hour for its turn
	select {
	case p.updating <- struct{}{}:
		defer func() { <-p.updating }()
	default:
		return // other phones are updating: next tick
	}
	for _, app := range behind {
		v := latest(app.Package)
		key := fmt.Sprintf("%s/%s@%d", serial, app.Package, v)
		if p.waiting(key) {
			continue
		}
		if !p.idle(serial) {
			return
		}
		st := base
		st.Installing = app.Name
		p.setStatus(serial, st)
		t0 := time.Now()
		err := p.updateApp(ctx, serial, app.Package, v)
		p.setStatus(serial, base)
		if errors.Is(err, errRented) {
			log.Printf("%s: atualização de %s adiada: %v", serial, app.Name, err)
			return
		}
		p.noteFailure(key, app.Name, err, appUpdateRetry)
		if err != nil {
			p.reg.store.Audit("app_update_failed", serial, map[string]any{"package": app.Package, "from": have[app.Package], "to": v, "error": err.Error()})
			log.Printf("%s: atualizar %s (%d → %d): %v", serial, app.Name, have[app.Package], v, err)
			continue
		}
		p.reg.store.Audit("app_update", serial, map[string]any{"package": app.Package, "from": have[app.Package], "to": v, "seconds": time.Since(t0).Seconds()})
		log.Printf("%s: %s atualizado (%d → %d) em %.0fs", serial, app.Name, have[app.Package], v, time.Since(t0).Seconds())
	}
}

func (p *Provisioner) updateApp(ctx context.Context, serial, pkg string, version int64) error {
	dir, err := p.ensureCached(ctx, pkg)
	if err != nil {
		return err
	}
	if got, _ := strconv.ParseInt(filepath.Base(dir), 10, 64); got < version {
		return fmt.Errorf("a versão %d não está disponível agora", version)
	}
	if err := p.fits(serial, dir); err != nil {
		return err
	}
	return p.installStaged(ctx, serial, pkg, dir)
}

var errNeverFits = errors.New("não roda neste celular")

// fits checks the app's minimum Android before sending hundreds of MB.
func (p *Provisioner) fits(serial, dir string) error {
	d, ok := p.reg.Get(serial)
	meta, err := readApkMeta(filepath.Join(dir, "base.apk"))
	if !ok || d.Health == nil || err != nil || d.Health.SDK == 0 || meta.MinSdk <= d.Health.SDK {
		return nil // when in doubt, Android decides
	}
	return fmt.Errorf("%w: a versão nova exige um Android mais novo", errNeverFits)
}

var installSessionRe = regexp.MustCompile(`install session \[(\d+)\]`)

// installStaged copies the APKs, stages them and commits only if the phone is still free.
func (p *Provisioner) installStaged(ctx context.Context, serial, pkg, dir string) error {
	apks, _ := filepath.Glob(filepath.Join(dir, "*.apk"))
	if len(apks) == 0 {
		return fmt.Errorf("cache vazio em %s", dir)
	}
	sort.Strings(apks)
	tmp := "/data/local/tmp/rc-update-" + pkg
	clean := "rm -rf " + shellQuote(tmp)
	// own context: an update cut in half must not leave files on the phone
	defer p.reg.adb.Shell(context.Background(), serial, clean, 30*time.Second)
	if _, err := p.reg.adb.Shell(ctx, serial, clean+"; mkdir -p "+shellQuote(tmp), 30*time.Second); err != nil {
		return err
	}
	if _, err := p.reg.adb.Run(ctx, serial, 10*time.Minute, append(append([]string{"push"}, apks...), tmp+"/")...); err != nil {
		return err
	}
	out, err := p.reg.adb.Shell(ctx, serial, "pm install-create -r -g", 30*time.Second)
	if err != nil {
		return err
	}
	m := installSessionRe.FindStringSubmatch(out)
	if m == nil {
		return fmt.Errorf("pm install-create: %s", strings.TrimSpace(out))
	}
	id, committed := m[1], false
	defer func() {
		if !committed {
			p.reg.adb.Shell(context.Background(), serial, "pm install-abandon "+id, 30*time.Second)
		}
	}()
	for i, f := range apks {
		st, err := os.Stat(f)
		if err != nil {
			return err
		}
		cmd := fmt.Sprintf("pm install-write -S %d %s %d.apk %s", st.Size(), id, i, shellQuote(tmp+"/"+filepath.Base(f)))
		if out, err := p.reg.adb.Shell(ctx, serial, cmd, 5*time.Minute); err != nil || !strings.Contains(out, "Success") {
			return fmt.Errorf("pm install-write: %s %v", strings.TrimSpace(out), err)
		}
	}
	if !p.idle(serial) {
		return errRented
	}
	out, err = p.reg.adb.Shell(ctx, serial, "pm install-commit "+id, 5*time.Minute)
	if err != nil {
		return err
	}
	if !strings.Contains(out, "Success") {
		return fmt.Errorf("%s", strings.TrimSpace(out))
	}
	committed = true
	return nil
}

// explainInstall turns Android's install codes into a sentence the host understands. never = trying
// again with the same file will not help.
func explainInstall(err error) (msg string, never bool) {
	s := err.Error()
	for _, c := range []struct {
		code, msg string
		never     bool
	}{
		{"INSTALL_FAILED_NO_MATCHING_ABIS", "este celular só roda apps de 64 bits e este app só tem versão de 32 bits", true},
		{"INSTALL_FAILED_OLDER_SDK", "o app exige um Android mais novo que o deste celular", true},
		{"INSTALL_FAILED_MISSING_FEATURE", "o app exige um recurso que este celular não tem", true},
		{"INSTALL_FAILED_UPDATE_INCOMPATIBLE", "o celular tem outra versão deste app, com outra assinatura: desinstale e tente de novo", true},
		{"INSTALL_FAILED_INSUFFICIENT_STORAGE", "sem espaço no celular", false},
		{"INSTALL_FAILED_USER_RESTRICTED", "o celular bloqueou a instalação por USB: libere nas Opções do desenvolvedor", false},
		{"not found", "o celular saiu do USB no meio da instalação", false},
	} {
		if strings.Contains(s, c.code) {
			return c.msg, c.never
		}
	}
	return s, errors.Is(err, errNeverFits)
}

// waiting: this app failed recently and is still waiting for its next try.
func (p *Provisioner) waiting(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, ok := p.failed[key]
	return ok && time.Since(f.at) < f.wait
}

// noteFailure records (or, with err nil, forgets) a failed app and returns the message for the panel.
func (p *Provisioner) noteFailure(key, name string, err error, wait time.Duration) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		delete(p.failed, key)
		return ""
	}
	msg, never := explainInstall(err)
	if never {
		wait = appNeverFitsRetry
	}
	f := appFailure{at: time.Now(), wait: wait, msg: name + ": " + msg}
	p.failed[key] = f
	return f.msg
}

// pruneCache keeps the two newest versions of a package (the previous one may still be going to a phone).
func pruneCache(pkgDir string) {
	entries, _ := os.ReadDir(pkgDir)
	var vs []int64
	for _, e := range entries {
		if v, err := strconv.ParseInt(e.Name(), 10, 64); err == nil && e.IsDir() {
			vs = append(vs, v)
		}
	}
	sort.Slice(vs, func(i, j int) bool { return vs[i] > vs[j] })
	for i, v := range vs {
		if i >= 2 {
			os.RemoveAll(filepath.Join(pkgDir, strconv.FormatInt(v, 10)))
		}
	}
}
