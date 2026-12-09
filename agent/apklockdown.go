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
Runtime lockdown of the renter's APK (2nd layer; it also covers what the static check missed:
obfuscation, implicit permissions, dynamic behavior). Runs after `pm install --user <profile>` and before
the app shows up in the picker; if any check fails, the app is removed from the profile and the install
returns an error (fail closed).

What gets locked, and what enforces it (researched in the AOSP code, frameworks/base, Android 12 to 16):

 1. Install with `pm install --restrict-permissions` (PackageManagerShellCommand, Android 10+):
    without it adb grants the "hard restricted" permissions (SMS and call log). With the flag,
    they get APPLY_RESTRICTION and not even the "Allow" screen can grant them.

 2. The app's app ops in the profile: package mode "ignore" and UID mode "deny"
    (`cmd appops set --user U [--uid] PKG OP …`; the shell has MANAGE_APP_OPS_MODES). In
    AppOpsService the UID mode, when present, overrides the package mode, and the Settings
    screens ("display over other apps", "install unknown apps", VPN and screen capture consent)
    only change the package mode: they do not undo the lockdown. The UID mode is "deny"
    (MODE_ERRORED) because a mode equal to the op's default is erased (setUidMode), and some ops have
    "ignore" as default (ACTIVATE_VPN, ACTIVATE_PLATFORM_VPN, PROJECT_MEDIA, WRITE_SMS): with
    "ignore" the UID mode would vanish and the consent would take effect again. List in apkDeniedOps.

 3. Runtime permissions that Android says the app requests (dumpsys package, Android's own reading,
    not ours) and that are in apkLockPermissions: `pm revoke --user U` +
    `pm set-permission-flags --user U … user-fixed` (the command exists from Android 13 on; the
    permission screen no longer asks) and, through the profile owner (phone app 0.23+, LOCK_APP
    command), DevicePolicyManager.setPermissionGrantState(DENIED), which sets POLICY_FIXED: not even
    Settings can grant it. Checked: granted=false and USER_FIXED/POLICY_FIXED (or
    APPLY_RESTRICTION without exemption, for the "hard restricted" ones).

 4. Whole-profile restrictions, set by the profile owner when the session opens (Session.java,
    app 0.23+): DISALLOW_INSTALL_UNKNOWN_SOURCES (adb still installs: the shell has
    INSTALL_PACKAGES and PackageInstallerSession does not ask for confirmation; the UserManager docs
    say "Unknown sources exclude adb"), DISALLOW_CONFIG_VPN (also prevents a VPN from starting, Android 7+;
    from 12 on it tears down the user's VPN), DISALLOW_CONFIG_CREDENTIALS and DISALLOW_OUTGOING_CALLS
    (Telecom ignores it in a work profile, according to the docs, but AppOpsService applies the
    restriction to the profile's READ_CALL_LOG/WRITE_CALL_LOG app ops). The agent checks them in
    `dumpsys user` ("Effective restrictions:"; `pm get-user-restriction --all`, Android 15+, only
    if dumpsys does not find the profile).

 5. Check through Android's own resolver (`cmd package query-services/-receivers`): the
    app must not respond as an accessibility service, VPN, notification listener, keyboard,
    default phone/SMS app, or device administrator.

What CANNOT be set (and why):
  - DISALLOW_SMS: only the device owner or the profile owner of the main user (or of an
    "organization-owned" work profile) can set it (UserRestrictionsUtils.MAIN_USER_ONLY_RESTRICTIONS);
    ours owns a regular work profile. And the shell does not have MANAGE_USERS, so
    `pm set-user-restriction` is refused too. SMS is left to the static check + app ops +
    locked permission.
  - DISALLOW_DEBUGGING_FEATURES: in a profile, it blocks adb's own shell for that user
    (UserController.handleIncomingUser: "Shell does not have permission to access user"); the agent
    would lose control of the session and of the cleanup.
  - DISALLOW_INSTALL_APPS: also blocks adb's `pm install` (PackageInstallerService).
  - DISALLOW_UNINSTALL_APPS: would block the fail-closed `pm uninstall --user`.
  - DISALLOW_MODIFY_ACCOUNTS: would break the renter's logins (Google, Instagram).
  - DISALLOW_INSTALL_UNKNOWN_SOURCES_GLOBALLY: applies to the whole device, including the host side.
*/

// shellFunc: runs a command in the phone's shell (the Registry's adb; a fake one in tests).
type shellFunc func(ctx context.Context, cmd string, timeout time.Duration) (string, error)

// apkOp: app op locked on the package, with the minimum Android version where it exists (AppOpsManager).
type apkOp struct {
	Name   string
	MinSdk int
}

// apkDeniedOps: app ops locked on the renter's app (package "ignore", UID "deny", only in the profile).
var apkDeniedOps = []apkOp{
	// SMS and MMS
	{"SEND_SMS", 0}, {"READ_SMS", 0}, {"RECEIVE_SMS", 0}, {"RECEIVE_MMS", 0}, {"RECEIVE_WAP_PUSH", 0},
	// (READ_ICC_SMS and WRITE_ICC_SMS are left out: Android stores and reads their mode in READ_SMS and
	// WRITE_SMS, the "switch ops", and a get on them would come back empty)
	{"WRITE_SMS", 0}, {"SMS_FINANCIAL_TRANSACTIONS", 28},
	// calls and call log
	{"CALL_PHONE", 0}, {"READ_CALL_LOG", 0}, {"WRITE_CALL_LOG", 0}, {"PROCESS_OUTGOING_CALLS", 0},
	{"ANSWER_PHONE_CALLS", 26}, {"MANAGE_ONGOING_CALLS", 31}, {"USE_SIP", 0}, {"ADD_VOICEMAIL", 0},
	// SIM number and state
	{"READ_PHONE_NUMBERS", 26}, {"READ_PHONE_STATE", 0},
	// installing and deleting apps
	{"REQUEST_INSTALL_PACKAGES", 26}, {"REQUEST_DELETE_PACKAGES", 28},
	// overlay window (would go to the host's physical screen), settings, all files
	{"SYSTEM_ALERT_WINDOW", 0}, {"WRITE_SETTINGS", 0}, {"MANAGE_EXTERNAL_STORAGE", 30},
	// VPN (app and platform) and screen capture (the physical screen is the host's)
	{"ACTIVATE_VPN", 0}, {"ACTIVATE_PLATFORM_VPN", 30}, {"PROJECT_MEDIA", 0},
}

// apkOpPermission: app ops that Android ties to an "appop" permission in the manifest. In an app that does NOT
// request the permission, Android 16 (Samsung A06, SDK 36) ignores the "set" and returns "OP: default"; and
// "default" there resolves through the permission, which the app does not have: the op is already denied. So
// "default" is only accepted when the app does not request the permission; if it does, the lock must take, or the
// APK is removed.
var apkOpPermission = map[string]string{
	"SYSTEM_ALERT_WINDOW":        "android.permission.SYSTEM_ALERT_WINDOW",
	"WRITE_SETTINGS":             "android.permission.WRITE_SETTINGS",
	"MANAGE_EXTERNAL_STORAGE":    "android.permission.MANAGE_EXTERNAL_STORAGE",
	"MANAGE_ONGOING_CALLS":       "android.permission.MANAGE_ONGOING_CALLS",
	"SMS_FINANCIAL_TRANSACTIONS": "android.permission.SMS_FINANCIAL_TRANSACTIONS",
	"REQUEST_INSTALL_PACKAGES":   "android.permission.REQUEST_INSTALL_PACKAGES",
	"REQUEST_DELETE_PACKAGES":    "android.permission.REQUEST_DELETE_PACKAGES",
}

// apkProfileRestrictions: profile restrictions checked before and after installing (the last two
// already came from app 0.22; the others, from 0.23).
var apkProfileRestrictions = []string{
	"no_install_unknown_sources",
	"no_config_vpn",
	"no_config_credentials",
	"no_outgoing_calls",
	"no_cross_profile_copy_paste",
	"no_sharing_into_profile",
}

// apkForbiddenRoles: actions through which Android finds system services/receivers. The renter's app
// must not show up in any of them (checked through Android's resolver, not our own parser).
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
// (the app can enable on its own a component that is disabled in the manifest).
const queryFlagsAll = "0xC0200"

// ApkLockReport: what got locked (goes to the audit log).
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
	hostCmd func(ctx context.Context, action, extras string) (string, error) // profile app (LOCK_APP)
	user    int
	pkg     string
}

/* ---------- reading the state from Android ---------- */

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

// permState: state of a runtime permission for a user (dumpsys package).
type permState struct {
	Granted bool
	Flags   []string
}

// fixed: the permission screen can no longer grant it.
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

// pkgPerms: what Android says about the package (dumpsys package <pkg>).
type pkgPerms struct {
	Found     bool
	Requested map[string]bool
	Install   map[string]bool              // install permission → granted
	Runtime   map[int]map[string]permState // user → runtime permission → state
}

var (
	userHdrRe   = regexp.MustCompile(`^User (\d+):`)
	permLineRe  = regexp.MustCompile(`^([A-Za-z0-9_$]+(?:\.[A-Za-z0-9_$]+)+)(?::(.*))?$`)
	grantedRe   = regexp.MustCompile(`granted=(true|false)`)
	permFlagsRe = regexp.MustCompile(`flags=\[([^\]]*)\]`)
)

// parseDumpsysPackage reads the "Package [pkg]" block of dumpsys package.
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
				break // next package (or the same one under "Hidden system packages")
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
			break // end of the package block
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

// parseAppopsGet: the mode in effect for the op (the UID's, if present; otherwise the package's; otherwise
// the default). Output of `cmd appops get --user U PKG OP` (AppOpsService.Shell).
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

// opBlocked: the mode prevents the operation (ignore = pretends it succeeded; deny = error).
func opBlocked(mode string) bool { return mode == "ignore" || mode == "deny" || mode == "errored" }

var bundleKeyRe = regexp.MustCompile(`([a-z_]+)=true`)

// parseRestrictions: restrictions in effect for the user. Accepts the output of
// `pm get-user-restriction --user U --all` (Android 15+: "All restrictions:\nBundle[{no_x=true}]")
// and, otherwise, the user's block in `dumpsys user` ("Effective restrictions:").
func parseRestrictions(out string, user int) (map[string]bool, bool) {
	set := map[string]bool{}
	if i := strings.Index(out, "All restrictions:"); i >= 0 {
		// Bundle.toString() of a still-serialized Bundle prints "Bundle[mParcelledData.dataSize=…]",
		// without the keys: then it is useless (the caller falls back to dumpsys user)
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
			section = "" // the section's list ended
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

// profileRestrictions: restrictions in effect in the profile.
// dumpsys user has the same format from Android 12 to 16 ("Effective restrictions:" in the user's
// block); `pm get-user-restriction --all` (Android 15+) is only used if dumpsys does not find the profile.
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

// missingRestrictions: profile restrictions that are missing (empty = profile locked).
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

/* ---------- lockdown ---------- */

// lockDown locks the app and checks everything. Error *ApkRefusedError (apk_lockdown) with what did not
// check out; the caller removes the app from the profile.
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

	// 1. app ops (package and UID)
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

	// 2. runtime permissions that Android says the app requests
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
		// profile owner: POLICY_FIXED (phone app 0.23+; an old version answers "unknown")
		if l.hostCmd != nil {
			res, err := l.hostCmd(ctx, "LOCK_APP", fmt.Sprintf("--es pkg %s --es perms %s", pkg, shellQuote(strings.Join(lock, ","))))
			if err == nil {
				rep.PolicyFixed = parseLockApp(res)
			}
		}
		rep.LockedPermissions = lock
	}

	// 3. checks the permissions (fresh reading from Android)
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
				// requested, but not a runtime permission: the static check should have refused it
				fail(shortPerm(p)+": o Android vê a permissão e ela não pode ser revogada", cat)
			case ps.Granted:
				fail(shortPerm(p)+": continua concedida", cat)
			case !ps.fixed():
				fail(shortPerm(p)+": não ficou travada (USER_FIXED/POLICY_FIXED)", cat)
			}
		}
	}

	// 4. checks the app ops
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
				continue // without the permission in the manifest, "default" already denies (see apkOpPermission)
			}
		}
		if !opBlocked(mode) {
			if mode == "" {
				mode = "sem resposta"
			}
			fail(fmt.Sprintf("app op %s: %s", op, mode), "lockdown")
		}
	}

	// 5. Android's resolver must not find the app as a system service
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

	// 6. profile restrictions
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

// splitSections splits the output of a script with "@@ name" markers.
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
