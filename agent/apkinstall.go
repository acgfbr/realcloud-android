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
APK próprio de quem aluga (só se o host liga "aceita APK próprio" no recurso; a plataforma manda a
política com blockInstalls=false). O APK entra SÓ no perfil de trabalho da sessão (pm install --user
<perfil>), nunca no usuário do host (0):

  - sem perfil de trabalho (modo depuração, aparelho da frota sem política) não instala;
  - pacote que já existe no celular (em qualquer usuário) é recusado: instalar por cima trocaria o
    APK do app do host;
  - pacote da lista do que nunca entra (neverAllowed e a lista da plataforma) é recusado;
  - 1ª camada, antes de instalar (apkpolicy.go): o APK que pede SMS, ligações, número do chip,
    instalar apps, configurações, todos os arquivos, acessibilidade, administrador, VPN, leitor de
    notificações ou teclado, que tem targetSdk < 23 ou que é parte de um APK dividido é recusado,
    com a lista do que pediu;
  - 2ª camada, depois de instalar e antes de aparecer no seletor (apklockdown.go): app ops
    travadas, permissões revogadas e fixas, restrições do perfil e o resolvedor do Android
    conferidos; se algo não conferir, o app sai do perfil (fail closed);
  - no fim da sessão o perfil é apagado e, com ele, o app (o Android tira o pacote que não está
    instalado em mais nenhum usuário). A limpeza confere que o pacote sumiu do celular; se sobrou
    algo que o usuário 0 não tem, apaga; se não der, o celular vai para a quarentena.
*/

const apkMaxBytes = 300 << 20

var (
	ErrApkBlocked = errors.New("o host não permite instalar APK neste celular")
	ErrApkInvalid = errors.New("arquivo não é um APK válido")
	ErrApkDenied  = errors.New("este app não pode ser instalado")
	ErrApkExists  = errors.New("este app já existe no celular do host (peça ao host para liberar)")
	ErrApkTooBig  = fmt.Errorf("APK maior que %d MB", apkMaxBytes>>20)
)

// ApkResult: o que voltou da instalação (a plataforma registra e mostra).
type ApkResult struct {
	Package     string         `json:"package"`
	VersionCode int64          `json:"versionCode,omitempty"`
	VersionName string         `json:"versionName,omitempty"`
	Size        int64          `json:"size"`
	SHA256      string         `json:"sha256"`
	Lockdown    *ApkLockReport `json:"lockdown,omitempty"` // o que ficou travado (apklockdown.go)
}

// apkDenied: nunca entra (lista do agente) ou está na lista da plataforma (pacote exato ou prefixo
// terminado em ".").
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

// SessionApps: apps que quem aluga instalou nesta sessão (contam como liberados até o fim dela).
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

// listedFor: o pacote aparece instalado para o usuário (linha exata de pm list packages).
func listedFor(out, pkg string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) == "package:"+pkg {
			return true
		}
	}
	return false
}

// shellFor: o shell do celular como shellFunc (apklockdown.go).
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

// packageOnDevice: o Android conhece o pacote (instalado em algum usuário, ou desinstalado com dados).
func (r *Registry) packageOnDevice(ctx context.Context, serial, pkg string) (bool, error) {
	out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("dumpsys package %s | grep -F -c 'Package [%s]'; true", pkg, pkg), 30*time.Second)
	if err != nil {
		return false, err
	}
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	return n > 0, nil
}

// InstallSessionAPK instala o APK no perfil de trabalho da sessão. deny vem da plataforma.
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
	// 1ª camada: o que o APK declara (SMS, ligações, instalar apps, acessibilidade, VPN, split…)
	if err := checkApkStatic(meta); err != nil {
		log.Printf("%s: APK %s recusado: %v", serial, meta.Package, err)
		return res, err
	}
	// o pacote não pode existir fora desta sessão: instalar por cima trocaria o app do host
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
	// a sessão pode ter acabado enquanto o arquivo chegava
	cur := 0
	r.with(serial, func(d *Device) {
		if d.Session != nil && d.Session.ID == sessionID {
			cur = d.profileUser
		}
	})
	if cur != user {
		return res, ErrNoSession
	}
	// o perfil tem que estar travado antes de qualquer coisa entrar nele (Session.java, app 0.23+)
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
	// --restrict-permissions: sem ela o adb libera as permissões "hard restricted" (SMS, registro
	// de chamadas) na instalação; com ela nem o "Permitir" consegue conceder (apklockdown.go)
	out, err := r.adb.Shell(ctx, serial, fmt.Sprintf("pm install --user %d --restrict-permissions -r %s", user, remote), 5*time.Minute)
	if err != nil || !strings.Contains(out, "Success") {
		return res, fmt.Errorf("instalar no perfil: %s %v", strings.TrimSpace(out), err)
	}
	// confere: no perfil sim, no usuário do host não
	if ok, err := r.installedForUser(ctx, serial, user, meta.Package); err != nil || !ok {
		return res, fmt.Errorf("instalar no perfil: o app não apareceu no perfil %d (%v)", user, err)
	}
	if on0, err := r.installedForUser(ctx, serial, 0, meta.Package); err != nil || on0 {
		r.adb.Shell(context.Background(), serial, fmt.Sprintf("pm uninstall --user %d %s", user, meta.Package), time.Minute)
		return res, fmt.Errorf("instalar no perfil: o app apareceu no usuário do host; desfeito (%v)", err)
	}
	// guardado em disco já: se o travamento falhar e o app não sair, a limpeza confere mesmo depois
	// de uma queda do agente
	saved := append(r.store.LoadSessionApks(serial), meta.Package)
	slices.Sort(saved)
	r.store.SaveSessionApks(serial, slices.Compact(saved))
	// 2ª camada: app ops, permissões travadas, restrições do perfil, resolvedor do Android
	locker := &apkLocker{sh: sh, user: user, pkg: meta.Package,
		hostCmd: func(ctx context.Context, action, extras string) (string, error) {
			return r.hostCmdUser(ctx, serial, user, action, extras)
		}}
	rep, lerr := locker.lockDown(ctx)
	res.Lockdown = &rep
	if lerr != nil {
		// fail closed: o app sai do perfil antes de poder rodar
		r.adb.Shell(context.Background(), serial, fmt.Sprintf("pm uninstall --user %d %s", user, meta.Package), time.Minute)
		if still, err := r.installedForUser(context.Background(), serial, user, meta.Package); err != nil || still {
			r.adb.Shell(context.Background(), serial, fmt.Sprintf("pm suspend --user %d %s", user, meta.Package), time.Minute)
			log.Printf("%s: APK %s não saiu do perfil %d depois do travamento falhar; pausado até o perfil ser apagado", serial, meta.Package, user)
		}
		log.Printf("%s: APK %s: travamento falhou, removido do perfil: %v", serial, meta.Package, lerr)
		// atualização de um APK desta sessão que não travou: sai do seletor também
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

// broadcastApps manda ao locatário a lista de apps do seletor (liberados + instalados por ele).
func (r *Registry) broadcastApps(serial string, extra []string) {
	st := r.streams.Get(serial)
	p := r.Policy(serial)
	if st == nil || p == nil {
		return
	}
	st.broadcast(Msg{Text: jsonMsg(map[string]any{"type": "apps", "apps": sessionAppList(p, extra)})})
}

// sessionAppList: apps do seletor = liberados pelo host + os APKs que quem aluga instalou.
func sessionAppList(p *HostPolicy, extra []string) []CatalogApp {
	apps := allowedList(p)
	for _, pkg := range extra {
		if !slices.ContainsFunc(apps, func(a CatalogApp) bool { return a.Package == pkg }) {
			apps = append(apps, CatalogApp{Name: appName(pkg), Package: pkg})
		}
	}
	return apps
}

// verifyApksGone roda na limpeza depois de apagar o perfil: os APKs de quem aluga têm que ter
// sumido do celular. O que sobrou e o usuário do host não tem é apagado; se não sair, erro
// (quarentena). O usuário 0 nunca é tocado.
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

/* ---------- disco ---------- */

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
