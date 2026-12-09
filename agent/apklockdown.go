package main

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

/*
Travamento em tempo de execução do APK de quem aluga (2ª camada, vale mesmo para o que a checagem
estática não pegou: ofuscação, permissão implícita, comportamento dinâmico). Roda depois do
`pm install --user <perfil>` e antes de o app aparecer no seletor; se qualquer conferência falhar,
o app sai do perfil e a instalação volta com erro (fail closed).

O que trava, e quem garante (pesquisado no código do AOSP, frameworks/base, Android 12 a 16):

 1. Instalação com `pm install --restrict-permissions` (PackageManagerShellCommand, Android 10+):
    sem isso o adb libera as permissões "hard restricted" (SMS e registro de chamadas). Com a flag,
    elas ficam com APPLY_RESTRICTION e nem a tela "Permitir" consegue conceder.

 2. App ops do app no perfil: modo do pacote "ignore" e modo do UID "deny"
    (`cmd appops set --user U [--uid] PKG OP …`; o shell tem MANAGE_APP_OPS_MODES). No
    AppOpsService o modo do UID, quando existe, vale por cima do modo do pacote, e as telas de
    Configurações ("sobrepor a outros apps", "instalar apps desconhecidos", consentimento de VPN e
    de captura de tela) mudam só o modo do pacote: não desfazem o travamento. O do UID é "deny"
    (MODE_ERRORED) porque um modo igual ao padrão da op é apagado (setUidMode), e algumas ops têm
    "ignore" como padrão (ACTIVATE_VPN, ACTIVATE_PLATFORM_VPN, PROJECT_MEDIA, WRITE_SMS): com
    "ignore" o modo do UID sumiria e o consentimento voltaria a valer. Lista em apkDeniedOps.

 3. Permissões de execução que o Android diz que o app pede (dumpsys package, a leitura do próprio
    Android, não a nossa) e que estão em apkLockPermissions: `pm revoke --user U` +
    `pm set-permission-flags --user U … user-fixed` (o comando existe do Android 13 em diante; a
    tela de permissão não pergunta mais) e, pelo dono do perfil (app do celular 0.23+, comando
    LOCK_APP), DevicePolicyManager.setPermissionGrantState(DENIED), que deixa POLICY_FIXED: nem
    em Configurações dá para liberar. Conferido: granted=false e USER_FIXED/POLICY_FIXED (ou
    APPLY_RESTRICTION sem isenção, no caso das "hard restricted").

 4. Restrições do perfil inteiro, postas pelo dono do perfil na abertura da sessão (Session.java,
    app 0.23+): DISALLOW_INSTALL_UNKNOWN_SOURCES (o adb continua instalando: o shell tem
    INSTALL_PACKAGES e o PackageInstallerSession não pede confirmação; a documentação do UserManager
    diz "Unknown sources exclude adb"), DISALLOW_CONFIG_VPN (também impede VPN de subir, Android 7+;
    do 12 em diante derruba a VPN do usuário), DISALLOW_CONFIG_CREDENTIALS e DISALLOW_OUTGOING_CALLS
    (o Telecom ignora num perfil de trabalho, segundo a documentação, mas o AppOpsService aplica a
    restrição às app ops READ_CALL_LOG/WRITE_CALL_LOG do perfil). O agente confere em
    `dumpsys user` ("Effective restrictions:"; `pm get-user-restriction --all`, Android 15+, só
    se o dumpsys não achar o perfil).

 5. Conferência pelo resolvedor do próprio Android (`cmd package query-services/-receivers`): o
    app não pode responder como serviço de acessibilidade, VPN, leitor de notificações, teclado,
    telefone/SMS padrão nem administrador do aparelho.

O que NÃO dá para pôr (e por quê):
  - DISALLOW_SMS: só o dono do aparelho ou o dono do perfil do usuário principal (ou de perfil de
    empresa, "organization-owned") pode pôr (UserRestrictionsUtils.MAIN_USER_ONLY_RESTRICTIONS); o
    nosso é dono de um perfil de trabalho comum. E o shell não tem MANAGE_USERS, então
    `pm set-user-restriction` também é recusado. SMS fica com a checagem estática + app ops +
    permissão travada.
  - DISALLOW_DEBUGGING_FEATURES: num perfil, bloqueia o próprio shell do adb naquele usuário
    (UserController.handleIncomingUser: "Shell does not have permission to access user"); o agente
    perderia o controle da sessão e da limpeza.
  - DISALLOW_INSTALL_APPS: bloqueia também o `pm install` do adb (PackageInstallerService).
  - DISALLOW_UNINSTALL_APPS: bloquearia o `pm uninstall --user` do fail closed.
  - DISALLOW_MODIFY_ACCOUNTS: quebraria o login de quem aluga (Google, Instagram).
  - DISALLOW_INSTALL_UNKNOWN_SOURCES_GLOBALLY: vale para o aparelho inteiro, inclusive o lado do host.
*/

// shellFunc: roda um comando no shell do celular (o adb do Registry; nos testes, um falso).
type shellFunc func(ctx context.Context, cmd string, timeout time.Duration) (string, error)

// apkOp: app op travada no pacote, com o Android mínimo em que ela existe (AppOpsManager).
type apkOp struct {
	Name   string
	MinSdk int
}

// apkDeniedOps: app ops travadas no app de quem aluga (pacote "ignore", UID "deny", só no perfil).
var apkDeniedOps = []apkOp{
	// SMS e MMS
	{"SEND_SMS", 0}, {"READ_SMS", 0}, {"RECEIVE_SMS", 0}, {"RECEIVE_MMS", 0}, {"RECEIVE_WAP_PUSH", 0},
	// (READ_ICC_SMS e WRITE_ICC_SMS não entram: o Android grava e lê o modo delas em READ_SMS e
	// WRITE_SMS, as "switch ops", e o get por elas sairia vazio)
	{"WRITE_SMS", 0}, {"SMS_FINANCIAL_TRANSACTIONS", 28},
	// ligações e registro de chamadas
	{"CALL_PHONE", 0}, {"READ_CALL_LOG", 0}, {"WRITE_CALL_LOG", 0}, {"PROCESS_OUTGOING_CALLS", 0},
	{"ANSWER_PHONE_CALLS", 26}, {"MANAGE_ONGOING_CALLS", 31}, {"USE_SIP", 0}, {"ADD_VOICEMAIL", 0},
	// número e estado do chip
	{"READ_PHONE_NUMBERS", 26}, {"READ_PHONE_STATE", 0},
	// instalar e apagar apps
	{"REQUEST_INSTALL_PACKAGES", 26}, {"REQUEST_DELETE_PACKAGES", 28},
	// janela por cima (iria para a tela física do host), configurações, todos os arquivos
	{"SYSTEM_ALERT_WINDOW", 0}, {"WRITE_SETTINGS", 0}, {"MANAGE_EXTERNAL_STORAGE", 30},
	// VPN (de app e da plataforma) e captura de tela (a tela física é a do host)
	{"ACTIVATE_VPN", 0}, {"ACTIVATE_PLATFORM_VPN", 30}, {"PROJECT_MEDIA", 0},
}

// apkOpPermission: app ops que o Android liga a uma permissão "appop" do manifesto. Num app que NÃO
// pede a permissão, o Android 16 (Samsung A06, SDK 36) ignora o "set" e devolve "OP: default"; e
// "default" ali resolve pela permissão, que o app não tem: a op já fica negada. Por isso "default"
// só é aceito quando o app não pede a permissão; se pedir, a trava tem de pegar, ou o APK sai.
var apkOpPermission = map[string]string{
	"SYSTEM_ALERT_WINDOW":        "android.permission.SYSTEM_ALERT_WINDOW",
	"WRITE_SETTINGS":             "android.permission.WRITE_SETTINGS",
	"MANAGE_EXTERNAL_STORAGE":    "android.permission.MANAGE_EXTERNAL_STORAGE",
	"MANAGE_ONGOING_CALLS":       "android.permission.MANAGE_ONGOING_CALLS",
	"SMS_FINANCIAL_TRANSACTIONS": "android.permission.SMS_FINANCIAL_TRANSACTIONS",
	"REQUEST_INSTALL_PACKAGES":   "android.permission.REQUEST_INSTALL_PACKAGES",
	"REQUEST_DELETE_PACKAGES":    "android.permission.REQUEST_DELETE_PACKAGES",
}

// apkProfileRestrictions: restrições do perfil conferidas antes e depois de instalar (as duas
// últimas já vinham do app 0.22; as outras, do 0.23).
var apkProfileRestrictions = []string{
	"no_install_unknown_sources",
	"no_config_vpn",
	"no_config_credentials",
	"no_outgoing_calls",
	"no_cross_profile_copy_paste",
	"no_sharing_into_profile",
}

// apkForbiddenRoles: ações pelas quais o Android acha serviços/receptores de sistema. O app de quem
// aluga não pode aparecer em nenhuma (conferência pelo resolvedor do Android, não pelo nosso leitor).
var apkForbiddenServices = map[string]string{
	"android.accessibilityservice.AccessibilityService":        "accessibility",
	"android.net.VpnService":                                   "vpn",
	"android.service.notification.NotificationListenerService": "notification_listener",
	"android.view.InputMethod":                                 "input_method",
	"android.telecom.InCallService":                            "calls",
	"android.telecom.CallScreeningService":                     "calls",
	"android.telecom.CallRedirectionService":                   "calls",
	"android.telecom.ConnectionService":                        "calls",
	"android.service.carrier.CarrierMessagingService":          "sms",
	"android.service.carrier.CarrierService":                   "sms",
	"android.intent.action.RESPOND_VIA_MESSAGE":                "sms",
}

var apkForbiddenReceivers = map[string]string{
	"android.app.action.DEVICE_ADMIN_ENABLED":     "device_admin",
	"android.provider.Telephony.SMS_DELIVER":      "sms",
	"android.provider.Telephony.WAP_PUSH_DELIVER": "sms",
}

// queryFlagsAll: MATCH_DISABLED_COMPONENTS | MATCH_DIRECT_BOOT_AWARE | MATCH_DIRECT_BOOT_UNAWARE
// (o app pode ligar sozinho um componente que vem desligado no manifesto).
const queryFlagsAll = "0xC0200"

// ApkLockReport: o que ficou travado (vai para a auditoria).
type ApkLockReport struct {
	SDK               int      `json:"sdk"`
	Ops               []string `json:"ops"`
	SkippedOps        []string `json:"skippedOps,omitempty"`
	LockedPermissions []string `json:"lockedPermissions,omitempty"`
	PolicyFixed       []string `json:"policyFixed,omitempty"`
	Restrictions      []string `json:"restrictions"`
}

type apkLocker struct {
	sh      shellFunc
	hostCmd func(ctx context.Context, action, extras string) (string, error) // app do perfil (LOCK_APP)
	user    int
	pkg     string
}

/* ---------- leitura do estado no Android ---------- */

var sdkRe = regexp.MustCompile(`^\d+$`)

func (l *apkLocker) sdk(ctx context.Context) (int, error) {
	out, err := l.sh(ctx, "getprop ro.build.version.sdk", 10*time.Second)
	s := strings.TrimSpace(out)
	if err != nil || !sdkRe.MatchString(s) {
		return 0, fmt.Errorf("versão do Android: %q %v", s, err)
	}
	n, _ := strconv.Atoi(s)
	return n, nil
}

// permState: estado de uma permissão de execução para um usuário (dumpsys package).
type permState struct {
	Granted bool
	Flags   []string
}

// fixed: a tela de permissão não consegue mais conceder.
func (p permState) fixed() bool {
	exempt := false
	restricted := false
	for _, f := range p.Flags {
		switch f {
		case "USER_FIXED", "POLICY_FIXED", "SYSTEM_FIXED":
			return true
		case "APPLY_RESTRICTION":
			restricted = true
		case "RESTRICTION_INSTALLER_EXEMPT", "RESTRICTION_SYSTEM_EXEMPT", "RESTRICTION_UPGRADE_EXEMPT", "RESTRICTION_ROLE_EXEMPT":
			exempt = true
		}
	}
	return restricted && !exempt
}

// pkgPerms: o que o Android diz do pacote (dumpsys package <pkg>).
type pkgPerms struct {
	Found     bool
	Requested map[string]bool
	Install   map[string]bool              // permissão de instalação → concedida
	Runtime   map[int]map[string]permState // usuário → permissão de execução → estado
}

var (
	userHdrRe   = regexp.MustCompile(`^User (\d+):`)
	permLineRe  = regexp.MustCompile(`^([A-Za-z0-9_$]+(?:\.[A-Za-z0-9_$]+)+)(?::(.*))?$`)
	grantedRe   = regexp.MustCompile(`granted=(true|false)`)
	permFlagsRe = regexp.MustCompile(`flags=\[([^\]]*)\]`)
)

// parseDumpsysPackage lê o bloco "Package [pkg]" do dumpsys package.
func parseDumpsysPackage(out, pkg string) pkgPerms {
	res := pkgPerms{Requested: map[string]bool{}, Install: map[string]bool{}, Runtime: map[int]map[string]permState{}}
	in := false
	pkgIndent := 0
	mode := ""
	user := -1
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimRight(raw, "\r ")
		t := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if strings.HasPrefix(t, "Package [") {
			if in {
				break // próximo pacote (ou o mesmo em "Hidden system packages")
			}
			if strings.HasPrefix(t, "Package ["+pkg+"]") {
				in, pkgIndent, res.Found = true, indent, true
			}
			continue
		}
		if !in {
			continue
		}
		if t != "" && indent <= pkgIndent {
			break // fim do bloco do pacote
		}
		switch {
		case t == "requested permissions:":
			mode = "req"
			continue
		case t == "install permissions:":
			mode = "inst"
			continue
		case t == "runtime permissions:":
			mode = "rt"
			continue
		}
		if m := userHdrRe.FindStringSubmatch(t); m != nil {
			user, _ = strconv.Atoi(m[1])
			mode = ""
			continue
		}
		m := permLineRe.FindStringSubmatch(t)
		if m == nil || mode == "" {
			mode = ""
			continue
		}
		name, rest := m[1], m[2]
		switch mode {
		case "req":
			res.Requested[name] = true
		case "inst":
			res.Install[name] = strings.Contains(rest, "granted=true")
		case "rt":
			if user < 0 {
				continue
			}
			st := permState{}
			if g := grantedRe.FindStringSubmatch(rest); g != nil {
				st.Granted = g[1] == "true"
			}
			if f := permFlagsRe.FindStringSubmatch(rest); f != nil {
				for _, x := range strings.FieldsFunc(f[1], func(r rune) bool { return r == '|' || r == ' ' }) {
					st.Flags = append(st.Flags, x)
				}
			}
			if res.Runtime[user] == nil {
				res.Runtime[user] = map[string]permState{}
			}
			res.Runtime[user][name] = st
		}
	}
	return res
}

// parseAppopsGet: modo que vale para a op (o do UID, se existir; senão o do pacote; senão o
// padrão). Saída de `cmd appops get --user U PKG OP` (AppOpsService.Shell).
func parseAppopsGet(out, op string) (mode string, from string) {
	var uid, pkg, def string
	for _, l := range strings.Split(out, "\n") {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(t, "Uid mode: "+op+":"):
			uid = appopsMode(strings.TrimPrefix(t, "Uid mode: "+op+":"))
		case strings.HasPrefix(t, op+":"):
			pkg = appopsMode(strings.TrimPrefix(t, op+":"))
		case strings.HasPrefix(t, "Default mode:"):
			def = appopsMode(strings.TrimPrefix(t, "Default mode:"))
		}
	}
	switch {
	case uid != "":
		return uid, "uid"
	case pkg != "":
		return pkg, "package"
	case def != "":
		return def, "default"
	}
	return "", ""
}

func appopsMode(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "; "); i >= 0 {
		s = s[:i]
	}
	return s
}

// opBlocked: o modo impede a operação (ignore = finge que deu certo; deny = erro).
func opBlocked(mode string) bool { return mode == "ignore" || mode == "deny" || mode == "errored" }

var bundleKeyRe = regexp.MustCompile(`([a-z_]+)=true`)

// parseRestrictions: restrições em vigor no usuário. Aceita a saída de
// `pm get-user-restriction --user U --all` (Android 15+: "All restrictions:\nBundle[{no_x=true}]")
// e, senão, o bloco do usuário em `dumpsys user` ("Effective restrictions:").
func parseRestrictions(out string, user int) (map[string]bool, bool) {
	set := map[string]bool{}
	if i := strings.Index(out, "All restrictions:"); i >= 0 {
		// Bundle.toString() de um Bundle ainda serializado sai "Bundle[mParcelledData.dataSize=…]",
		// sem as chaves: aí não serve (o chamador cai no dumpsys user)
		if !strings.Contains(out[i:], "Bundle[{") {
			return set, false
		}
		for _, m := range bundleKeyRe.FindAllStringSubmatch(out[i:], -1) {
			set[m[1]] = true
		}
		return set, true
	}
	lines := strings.Split(out, "\n")
	start := -1
	hdr := fmt.Sprintf("UserInfo{%d:", user)
	for i, l := range lines {
		if strings.Contains(l, hdr) {
			start = i
			break
		}
	}
	if start < 0 {
		return set, false
	}
	blockIndent := len(lines[start]) - len(strings.TrimLeft(lines[start], " "))
	var all, effective map[string]bool = map[string]bool{}, nil
	section, sectionIndent := "", 0
	for _, l := range lines[start+1:] {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " "))
		if indent <= blockIndent || strings.Contains(l, "UserInfo{") {
			break
		}
		if section != "" && indent <= sectionIndent {
			section = "" // a lista da seção acabou
		}
		if strings.HasSuffix(t, ":") && strings.HasSuffix(strings.ToLower(t), "restrictions:") {
			section, sectionIndent = t, indent
			if t == "Effective restrictions:" {
				effective = map[string]bool{}
			}
			continue
		}
		if section == "" || !restrictionKeyRe.MatchString(t) || t == "none" || t == "null" {
			continue
		}
		all[t] = true
		if section == "Effective restrictions:" {
			effective[t] = true
		}
	}
	if effective != nil {
		return effective, true
	}
	return all, true
}

var restrictionKeyRe = regexp.MustCompile(`^[a-z][a-z_]+$`)

// profileRestrictions: restrições em vigor no perfil.
// O dumpsys user tem o mesmo formato do Android 12 ao 16 ("Effective restrictions:" no bloco do
// usuário); `pm get-user-restriction --all` (Android 15+) só entra se o dumpsys não achar o perfil.
func profileRestrictions(ctx context.Context, sh shellFunc, user int) (map[string]bool, error) {
	out, err := sh(ctx, "dumpsys user", 30*time.Second)
	if err == nil {
		if set, ok := parseRestrictions(out, user); ok && !strings.Contains(out, "All restrictions:") {
			return set, nil
		}
	}
	alt, _ := sh(ctx, fmt.Sprintf("pm get-user-restriction --user %d --all 2>&1", user), 20*time.Second)
	if set, ok := parseRestrictions(alt, user); ok && strings.Contains(alt, "All restrictions:") {
		return set, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dumpsys user: %w", err)
	}
	return nil, fmt.Errorf("dumpsys user: perfil %d não encontrado", user)
}

// missingRestrictions: restrições do perfil que faltam (vazio = perfil travado).
func missingRestrictions(ctx context.Context, sh shellFunc, user int) ([]string, error) {
	set, err := profileRestrictions(ctx, sh, user)
	if err != nil {
		return nil, err
	}
	var miss []string
	for _, k := range apkProfileRestrictions {
		if !set[k] {
			miss = append(miss, k)
		}
	}
	return miss, nil
}

/* ---------- travamento ---------- */

// lockDown trava o app e confere tudo. Erro *ApkRefusedError (apk_lockdown) com o que não
// conferiu; o chamador tira o app do perfil.
func (l *apkLocker) lockDown(ctx context.Context) (ApkLockReport, error) {
	var rep ApkLockReport
	var fails []ApkDeniedItem
	fail := func(item, cat string) { fails = append(fails, ApkDeniedItem{Item: item, Category: cat}) }
	sdk, err := l.sdk(ctx)
	if err != nil {
		return rep, err
	}
	rep.SDK = sdk
	u := strconv.Itoa(l.user)
	pkg := shellQuote(l.pkg)

	// 1. app ops (pacote e UID)
	var ops []string
	for _, op := range apkDeniedOps {
		if sdk >= op.MinSdk {
			ops = append(ops, op.Name)
		} else {
			rep.SkippedOps = append(rep.SkippedOps, op.Name)
		}
	}
	rep.Ops = ops
	l.sh(ctx, fmt.Sprintf("for op in %s; do cmd appops set --user %s %s $op ignore 2>&1; cmd appops set --user %s --uid %s $op deny 2>&1; done; true",
		strings.Join(ops, " "), u, pkg, u, pkg), time.Minute)

	// 2. permissões de execução que o Android diz que o app pede
	out, err := l.sh(ctx, "dumpsys package "+pkg, time.Minute)
	if err != nil {
		return rep, fmt.Errorf("dumpsys package: %w", err)
	}
	st := parseDumpsysPackage(out, l.pkg)
	if !st.Found {
		return rep, fmt.Errorf("dumpsys package: %s não apareceu", l.pkg)
	}
	var lock []string
	for _, p := range apkLockPermissions() {
		if st.Requested[p] {
			lock = append(lock, p)
		}
	}
	if len(lock) > 0 {
		var b strings.Builder
		for _, p := range lock {
			fmt.Fprintf(&b, "pm revoke --user %s %s %s 2>&1; ", u, pkg, p)
			if sdk >= 33 {
				fmt.Fprintf(&b, "pm set-permission-flags --user %s %s %s user-fixed 2>&1; ", u, pkg, p)
			}
		}
		b.WriteString("true")
		l.sh(ctx, b.String(), time.Minute)
		// dono do perfil: POLICY_FIXED (app do celular 0.23+; versão velha responde "unknown")
		if l.hostCmd != nil {
			res, err := l.hostCmd(ctx, "LOCK_APP", fmt.Sprintf("--es pkg %s --es perms %s", pkg, shellQuote(strings.Join(lock, ","))))
			if err == nil {
				rep.PolicyFixed = parseLockApp(res)
			}
		}
		rep.LockedPermissions = lock
	}

	// 3. confere as permissões (nova leitura do Android)
	if len(lock) > 0 {
		out, err = l.sh(ctx, "dumpsys package "+pkg, time.Minute)
		if err != nil {
			return rep, fmt.Errorf("dumpsys package: %w", err)
		}
		st = parseDumpsysPackage(out, l.pkg)
		for _, p := range lock {
			ps, ok := st.Runtime[l.user][p]
			cat := apkDeniedPermissions[p]
			if cat == "" {
				cat = "phone_number"
			}
			switch {
			case !ok:
				// pedida, mas não é de execução: a checagem estática devia ter recusado
				fail(shortPerm(p)+": o Android vê a permissão e ela não pode ser revogada", cat)
			case ps.Granted:
				fail(shortPerm(p)+": continua concedida", cat)
			case !ps.fixed():
				fail(shortPerm(p)+": não ficou travada (USER_FIXED/POLICY_FIXED)", cat)
			}
		}
	}

	// 4. confere as app ops
	var b strings.Builder
	for _, op := range ops {
		fmt.Fprintf(&b, "echo '@@ %s'; cmd appops get --user %s %s %s 2>&1; ", op, u, pkg, op)
	}
	b.WriteString("true")
	out, err = l.sh(ctx, b.String(), time.Minute)
	if err != nil {
		return rep, fmt.Errorf("conferir app ops: %w", err)
	}
	sections := splitSections(out, "@@ ")
	for _, op := range ops {
		mode, _ := parseAppopsGet(sections[op], op)
		if mode == "default" {
			if perm, ok := apkOpPermission[op]; ok && !st.Requested[perm] {
				continue // sem a permissão no manifesto, "default" já nega (ver apkOpPermission)
			}
		}
		if !opBlocked(mode) {
			if mode == "" {
				mode = "sem resposta"
			}
			fail(fmt.Sprintf("app op %s: %s", op, mode), "lockdown")
		}
	}

	// 5. o resolvedor do Android não pode achar o app como serviço de sistema
	b.Reset()
	for _, a := range sortedKeys(apkForbiddenServices) {
		fmt.Fprintf(&b, "echo '@@ %s'; cmd package query-services --user %s --components --query-flags %s -a %s 2>&1; ", a, u, queryFlagsAll, a)
	}
	for _, a := range sortedKeys(apkForbiddenReceivers) {
		fmt.Fprintf(&b, "echo '@@ %s'; cmd package query-receivers --user %s --components --query-flags %s -a %s 2>&1; ", a, u, queryFlagsAll, a)
	}
	b.WriteString("true")
	out, err = l.sh(ctx, b.String(), time.Minute)
	if err != nil {
		return rep, fmt.Errorf("conferir serviços: %w", err)
	}
	sections = splitSections(out, "@@ ")
	for a, s := range sections {
		cat := apkForbiddenServices[a]
		if cat == "" {
			cat = apkForbiddenReceivers[a]
		}
		for _, line := range strings.Split(s, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), l.pkg+"/") {
				fail(fmt.Sprintf("%s (%s)", strings.TrimSpace(line), a), cat)
			}
		}
	}

	// 6. restrições do perfil
	miss, err := missingRestrictions(ctx, l.sh, l.user)
	if err != nil {
		return rep, err
	}
	for _, k := range miss {
		fail("restrição do perfil "+k, "lockdown")
	}
	for _, k := range apkProfileRestrictions {
		if !slices.Contains(miss, k) {
			rep.Restrictions = append(rep.Restrictions, k)
		}
	}

	if len(fails) > 0 {
		slices.SortFunc(fails, func(a, b ApkDeniedItem) int { return strings.Compare(a.Item, b.Item) })
		return rep, &ApkRefusedError{Code: "apk_lockdown", Items: fails}
	}
	return rep, nil
}

// parseLockApp: "locked=a,b;failed=c owner" → [a b].
func parseLockApp(res string) []string {
	res = strings.TrimSuffix(strings.TrimSuffix(res, " owner"), " not-owner")
	for _, part := range strings.Split(res, ";") {
		if v, ok := strings.CutPrefix(part, "locked="); ok && v != "" {
			return strings.Split(v, ",")
		}
	}
	return nil
}

// splitSections separa a saída de um script com marcadores "@@ nome".
func splitSections(out, marker string) map[string]string {
	res := map[string]string{}
	cur := ""
	for _, l := range strings.Split(out, "\n") {
		if name, ok := strings.CutPrefix(strings.TrimSpace(l), marker); ok {
			cur = name
			res[cur] = ""
			continue
		}
		if cur != "" {
			res[cur] += l + "\n"
		}
	}
	return res
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
