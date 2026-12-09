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

// Apps instalados em cada celular, para o painel do host (real.cloud/app/host, estilo loja): o
// host escolhe quais liberar para quem aluga entre os apps que ele mesmo instalou. O app da Real
// Cloud no celular lista os apps com ícone na tela inicial (sem os de sistema), com nome, categoria
// do Android e ícone (Apps.java, comando APPS); o agente guarda por 10 min e manda à plataforma.
// Celular com o app antigo (sem APPS): só os apps do catálogo social que estão instalados.

const installedTTL = 10 * time.Minute

// HostApp é um app instalado no celular do host (nome e categoria vêm do próprio Android).
type HostApp struct {
	Package  string `json:"p"`
	Name     string `json:"n"`
	Category string `json:"c,omitempty"` // social, video, image, audio, game, news, maps, productivity
	System   bool   `json:"s,omitempty"` // app de sistema atualizado pela loja (ex.: YouTube, Chrome)
}

type installedCache struct {
	mu   sync.Mutex
	at   map[string]time.Time
	apps map[string][]HostApp
	busy map[string]bool
}

var installed = &installedCache{at: map[string]time.Time{}, apps: map[string][]HostApp{}, busy: map[string]bool{}}

// appLabels: nome de cada pacote visto em qualquer celular (seletor de apps, auditoria)
var appLabels sync.Map // pacote → nome

// InstalledApps devolve o último resultado e, se estiver velho, atualiza em segundo plano.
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
				return // tenta de novo na próxima leitura
			}
			c.apps[serial], c.at[serial] = apps, time.Now()
		}()
	}
	return c.apps[serial]
}

// InstalledCatalog: só os pacotes (campo installedApps, que a plataforma já conhece).
func (r *Registry) InstalledCatalog(serial string) []string {
	apps := r.InstalledApps(serial)
	pkgs := make([]string, 0, len(apps))
	for _, a := range apps {
		pkgs = append(pkgs, a.Package)
	}
	return pkgs
}

const appsRemoteFile = "/sdcard/Android/data/" + splashPkg + "/files/apps.json"

// hostApps pede a lista ao app do celular e busca os ícones que faltam.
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
	// app do celular antigo: os apps do catálogo social que estão instalados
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

// pullIcons traz os ícones que o app do celular acabou de gravar e ainda não estão guardados.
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

// neverAllowed: nunca vão para a lista do host, mesmo atualizados pela loja (mexem no aparelho,
// instalam coisas ou abrem a conta do dono).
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
	// mandam SMS ou ligam pelo chip do host, controlam a casa e o relógio dele, suporte remoto, transferem dados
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
