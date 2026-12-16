package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Apps installed on each phone, for the host dashboard (real.cloud/app/host, store style): the
// host picks which ones to offer renters among the apps they installed themselves. The Real Cloud
// app on the phone lists the apps with an icon on the home screen (excluding system ones), with
// name, Android category and icon (Apps.java, APPS command); the agent keeps it for 10 min and
// sends it to the platform. Phone with the old app (no APPS): only the installed social catalog apps.

const installedTTL = 10 * time.Minute

// HostApp is an app installed on the host's phone (name and category come from Android itself).
type HostApp struct {
	Package  string `json:"p"`
	Name     string `json:"n"`
	Category string `json:"c,omitempty"` // social, video, image, audio, game, news, maps, productivity
	System   bool   `json:"s,omitempty"` // system app updated through the store (e.g. YouTube, Chrome)
}

type installedCache struct {
	mu   sync.Mutex
	at   map[string]time.Time
	apps map[string][]HostApp
	busy map[string]bool
}

var installed = &installedCache{at: map[string]time.Time{}, apps: map[string][]HostApp{}, busy: map[string]bool{}}

// appLabels: name of each package seen on any phone (app picker, audit)
var appLabels sync.Map // package → name

// InstalledApps returns the last result and, if it is stale, refreshes it in the background.
func (r *Registry) InstalledApps(serial string) []HostApp {
	c := installed
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at[serial]) > installedTTL && !c.busy[serial] {
		c.busy[serial] = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			apps, err := r.hostApps(ctx, serial)
			c.mu.Lock()
			defer c.mu.Unlock()
			c.busy[serial] = false
			if err != nil {
				log.Printf("%s: apps instalados: %v", serial, err)
				return // tries again on the next read
			}
			c.apps[serial], c.at[serial] = apps, time.Now()
		}()
	}
	return c.apps[serial]
}

// forgetInstalled: an app was just installed; the next read asks the phone again.
func forgetInstalled(serial string) {
	installed.mu.Lock()
	delete(installed.at, serial)
	installed.mu.Unlock()
}

// InstalledCatalog: only the packages (installedApps field, which the platform already knows).
func (r *Registry) InstalledCatalog(serial string) []string {
	apps := r.InstalledApps(serial)
	pkgs := make([]string, 0, len(apps))
	for _, a := range apps {
		pkgs = append(pkgs, a.Package)
	}
	return pkgs
}

const appsRemoteFile = "/sdcard/Android/data/" + splashPkg + "/files/apps.json"

// hostApps asks the phone app for the list and fetches the missing icons.
func (r *Registry) hostApps(ctx context.Context, serial string) ([]HostApp, error) {
	out, err := r.hostCmdT(ctx, serial, "APPS", "", 90*time.Second)
	if err == nil && strings.HasPrefix(out, "ok ") {
		raw, err := r.adb.Run(ctx, serial, 30*time.Second, "exec-out", "cat", appsRemoteFile)
		if err != nil {
			return nil, err
		}
		var apps []HostApp
		if err := json.Unmarshal(raw, &apps); err != nil {
			return nil, err
		}
		var ok []HostApp
		for _, a := range apps {
			if packageRe.MatchString(a.Package) && !neverAllowed[a.Package] {
				if a.Name == "" {
					a.Name = a.Package
				}
				appLabels.Store(a.Package, a.Name)
				ok = append(ok, a)
			}
		}
		r.pullIcons(ctx, serial, ok)
		return ok, nil
	}
	// old phone app: the social catalog apps that are installed
	comps, err := r.LaunchableApps(ctx, serial)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, comp := range comps {
		have[strings.SplitN(comp, "/", 2)[0]] = true
	}
	var apps []HostApp
	for _, app := range SocialCatalog {
		if have[app.Package] {
			apps = append(apps, HostApp{Package: app.Package, Name: app.Name, Category: "social"})
		}
	}
	return apps, nil
}

// pullIcons pulls the icons the phone app just wrote that are not stored yet.
func (r *Registry) pullIcons(ctx context.Context, serial string, apps []HostApp) {
	os.MkdirAll(filepath.Join(r.cfg.StateDir, "icons"), 0o755)
	n := 0
	for _, a := range apps {
		if _, err := os.Stat(r.iconPath(a.Package)); err == nil {
			continue
		}
		if _, err := r.adb.Run(ctx, serial, 30*time.Second, "pull", iconsRemoteDir+"/"+a.Package+".png", r.iconPath(a.Package)); err == nil {
			n++
		}
	}
	if n > 0 {
		log.Printf("%s: %d ícones de apps guardados", serial, n)
	}
}

// neverAllowed: never go to the host's list, even if updated through the store (they change the
// device, install things or open the owner's account).
var neverAllowed = map[string]bool{
	splashPkg:                              true,
	"com.android.settings":                 true,
	"com.android.vending":                  true, // Play Store
	"com.sec.android.app.samsungapps":      true, // Galaxy Store
	"com.google.android.gms":               true,
	"com.google.android.packageinstaller":  true,
	"com.android.packageinstaller":         true,
	"com.samsung.android.app.galaxyfinder": true,
	"com.sec.android.app.myfiles":          true,
	"com.google.android.apps.nbu.files":    true,
	"com.android.documentsui":              true,
	// send SMS or call through the host's SIM, control their home and watch, remote support, transfer data
	"com.google.android.apps.messaging":      true,
	"com.samsung.android.messaging":          true,
	"com.android.mms":                        true,
	"com.google.android.dialer":              true,
	"com.samsung.android.dialer":             true,
	"com.android.dialer":                     true,
	"com.samsung.android.app.contacts":       true,
	"com.google.android.contacts":            true,
	"com.rsupport.rs.activity.rsupport.aas2": true,
	"com.sec.android.easyMover":              true,
	"com.samsung.android.oneconnect":         true,
	"com.samsung.android.app.watchmanager":   true,
	"com.samsung.android.voc":                true,
}
