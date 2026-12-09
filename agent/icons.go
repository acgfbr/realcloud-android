package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Ícones dos apps para o seletor do locatário. O app da Real Cloud no celular desenha cada ícone
// em PNG (Icons.java); o agente busca pelo adb e guarda em state/icons (o ícone é do pacote, vale
// para todos os aparelhos).

const iconsRemoteDir = "/sdcard/Android/data/" + splashPkg + "/files/icons"

func (r *Registry) iconPath(pkg string) string {
	return filepath.Join(r.cfg.StateDir, "icons", pkg+".png")
}

// fetchIcons busca os ícones que ainda não estão guardados.
func (r *Registry) fetchIcons(ctx context.Context, serial string, pkgs []string) {
	var missing []string
	for _, p := range pkgs {
		if !packageRe.MatchString(p) {
			continue
		}
		if _, err := os.Stat(r.iconPath(p)); err != nil {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return
	}
	if _, err := r.hostCmd(ctx, serial, "ICONS", "--es pkgs "+shellQuote(strings.Join(missing, ","))); err != nil {
		log.Printf("%s: ícones: %v", serial, err)
		return
	}
	os.MkdirAll(filepath.Join(r.cfg.StateDir, "icons"), 0o755)
	n := 0
	for _, p := range missing {
		if _, err := r.adb.Run(ctx, serial, 30*time.Second, "pull", iconsRemoteDir+"/"+p+".png", r.iconPath(p)); err == nil {
			n++
		}
	}
	log.Printf("%s: %d ícones de apps guardados", serial, n)
}

// icon serve o PNG do ícone de um pacote (404 se ainda não foi buscado: o painel mostra a inicial).
func (a *API) icon(w http.ResponseWriter, r *http.Request) {
	pkg := strings.TrimSuffix(r.PathValue("pkg"), ".png")
	if !packageRe.MatchString(pkg) {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(a.reg.iconPath(pkg))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(b)
}
