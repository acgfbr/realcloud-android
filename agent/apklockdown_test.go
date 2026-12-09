package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// fakeAndroid: fake phone that answers the lockdown commands in the real Android format
// (AppOpsService.Shell, dumpsys package, dumpsys user, cmd package query-*).
type fakeAndroid struct {
	sdk          int
	user         int
	pkg          string
	opsUid       map[string]string
	opsPkg       map[string]string
	stuckOps     map[string]bool // the "set" does not stick
	defaultOps   map[string]bool // the "set" does not stick and get says "OP: default" (Android 16, permission not requested)
	requested    []string
	runtime      map[string]permState
	restrictions []string
	services     map[string][]string // action → components that respond
	hostAppNew   bool                // phone app 0.23+ (LOCK_APP)
	getRestrAll  bool                // Android 15+: pm get-user-restriction --all
	cmds         []string
}

func newFake(sdk int) *fakeAndroid {
	return &fakeAndroid{
		sdk: sdk, user: 11, pkg: "com.example.app",
		opsUid: map[string]string{}, opsPkg: map[string]string{}, stuckOps: map[string]bool{}, defaultOps: map[string]bool{},
		requested:    []string{"android.permission.INTERNET"},
		runtime:      map[string]permState{},
		restrictions: slices.Clone(apkProfileRestrictions),
		services:     map[string][]string{},
		hostAppNew:   true,
	}
}

var (
	forOpsRe   = regexp.MustCompile(`for op in ([A-Z_ ]+); do`)
	setModesRe = regexp.MustCompile(`cmd appops set --user \d+ \S+ \$op (\w+) 2>&1; cmd appops set --user \d+ --uid \S+ \$op (\w+) 2>&1`)
	markRe     = regexp.MustCompile(`echo '@@ ([^']+)'`)
	revokeRe   = regexp.MustCompile(`pm revoke --user \d+ \S+ (\S+) 2>&1`)
	flagsRe    = regexp.MustCompile(`pm set-permission-flags --user \d+ \S+ (\S+) user-fixed`)
	lockAppRe  = regexp.MustCompile(`--es perms '?([^' ]+)'?`)
)

func (f *fakeAndroid) shell(_ context.Context, cmd string, _ time.Duration) (string, error) {
	f.cmds = append(f.cmds, cmd)
	switch {
	case cmd == "getprop ro.build.version.sdk":
		return fmt.Sprintf("%d\n", f.sdk), nil
	case strings.HasPrefix(cmd, "for op in") && strings.Contains(cmd, "cmd appops set"):
		modes := setModesRe.FindStringSubmatch(cmd) // package and UID mode, as they go to the shell
		for _, op := range strings.Fields(forOpsRe.FindStringSubmatch(cmd)[1]) {
			if !f.stuckOps[op] && !f.defaultOps[op] {
				f.opsPkg[op], f.opsUid[op] = modes[1], modes[2]
			}
		}
		return "", nil
	case strings.HasPrefix(cmd, "dumpsys package "):
		return f.dumpsysPackage(), nil
	case strings.Contains(cmd, "pm revoke"):
		var out strings.Builder
		for _, m := range revokeRe.FindAllStringSubmatch(cmd, -1) {
			st, ok := f.runtime[m[1]]
			if !ok {
				fmt.Fprintf(&out, "Exception occurred while executing 'revoke':\njava.lang.SecurityException: Permission %s requested by %s is not a changeable permission type\n", m[1], f.pkg)
				continue
			}
			st.Granted = false
			f.runtime[m[1]] = st
		}
		for _, m := range flagsRe.FindAllStringSubmatch(cmd, -1) {
			if f.sdk < 33 {
				out.WriteString("Unknown command: set-permission-flags\n")
				continue
			}
			if st, ok := f.runtime[m[1]]; ok {
				st.Flags = append(st.Flags, "USER_FIXED")
				f.runtime[m[1]] = st
			}
		}
		return out.String(), nil
	case strings.Contains(cmd, "cmd appops get"):
		var out strings.Builder
		for _, m := range markRe.FindAllStringSubmatch(cmd, -1) {
			op := m[1]
			fmt.Fprintf(&out, "@@ %s\n", op)
			uid, pkg := f.opsUid[op], f.opsPkg[op]
			switch {
			case f.defaultOps[op]:
				fmt.Fprintf(&out, "%s: default\n", op)
			case uid == "" && pkg == "":
				out.WriteString("No operations.\nDefault mode: allow\n")
			default:
				if uid != "" {
					fmt.Fprintf(&out, "Uid mode: %s: %s\n", op, uid)
				}
				if pkg != "" {
					fmt.Fprintf(&out, "%s: %s; rejectTime=+3s120ms ago\n", op, pkg)
				}
			}
		}
		return out.String(), nil
	case strings.Contains(cmd, "cmd package query-"):
		var out strings.Builder
		for _, m := range markRe.FindAllStringSubmatch(cmd, -1) {
			fmt.Fprintf(&out, "@@ %s\n", m[1])
			if comps := f.services[m[1]]; len(comps) > 0 {
				out.WriteString(strings.Join(comps, "\n") + "\n")
			} else {
				out.WriteString("No services found\n")
			}
		}
		return out.String(), nil
	case strings.HasPrefix(cmd, "pm get-user-restriction"):
		if !f.getRestrAll {
			return "Unknown command: get-user-restriction\n", nil
		}
		var kv []string
		for _, r := range f.restrictions {
			kv = append(kv, r+"=true")
		}
		return "All restrictions:\nBundle[{" + strings.Join(kv, ", ") + "}]\n", nil
	case cmd == "dumpsys user":
		return f.dumpsysUser(), nil
	}
	return "", fmt.Errorf("comando inesperado: %s", cmd)
}

func (f *fakeAndroid) hostCmd(_ context.Context, action, extras string) (string, error) {
	if action != "LOCK_APP" || !f.hostAppNew {
		return "unknown owner", nil
	}
	m := lockAppRe.FindStringSubmatch(extras)
	var ok []string
	for _, p := range strings.Split(m[1], ",") {
		if st, has := f.runtime[p]; has {
			st.Granted = false
			st.Flags = append(st.Flags, "POLICY_FIXED")
			f.runtime[p] = st
			ok = append(ok, p)
		}
	}
	return "locked=" + strings.Join(ok, ",") + ";failed= owner", nil
}

func (f *fakeAndroid) dumpsysPackage() string {
	var b strings.Builder
	b.WriteString("Permissions:\n  Permission [android.permission.SEND_SMS] (abc):\n    sourcePackage=android\n\nPackages:\n")
	fmt.Fprintf(&b, "  Package [%s] (1a2b3c4):\n    userId=10234\n    versionCode=7 minSdk=24 targetSdk=34\n", f.pkg)
	b.WriteString("    requested permissions:\n")
	for _, p := range f.requested {
		fmt.Fprintf(&b, "      %s\n", p)
	}
	b.WriteString("    install permissions:\n      android.permission.INTERNET: granted=true\n")
	b.WriteString("    User 0: ceDataInode=0 installed=false hidden=false suspended=false stopped=true\n")
	fmt.Fprintf(&b, "    User %d: ceDataInode=99 installed=true hidden=false suspended=false stopped=true\n      gids=[3003]\n", f.user)
	if len(f.runtime) > 0 {
		b.WriteString("      runtime permissions:\n")
		keys := make([]string, 0, len(f.runtime))
		for k := range f.runtime {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			st := f.runtime[k]
			fmt.Fprintf(&b, "        %s: granted=%t, flags=[ %s]\n", k, st.Granted, strings.Join(append(slices.Clone(st.Flags), "USER_SENSITIVE_WHEN_GRANTED"), "|"))
		}
	}
	b.WriteString("      enabledComponents:\n        com.example.app.Main\n\nQueries:\n  system apps queryable: false\n")
	return b.String()
}

func (f *fakeAndroid) dumpsysUser() string {
	var b strings.Builder
	b.WriteString("Current user: 0\nUsers:\n  UserInfo{0:Host:c13} running\n    Type: android.os.usertype.full.SYSTEM\n    Restrictions:\n      none\n    Device policy restrictions:\n      none\n    Effective restrictions:\n      no_sms\n")
	fmt.Fprintf(&b, "  UserInfo{%d:realcloud:1030} running\n    Type: android.os.usertype.profile.MANAGED\n    Has profile owner: true\n    Restrictions:\n      no_wallpaper\n    Device policy restrictions:\n", f.user)
	for _, r := range f.restrictions {
		fmt.Fprintf(&b, "      %s\n", r)
	}
	b.WriteString("    Effective restrictions:\n      no_wallpaper\n")
	for _, r := range f.restrictions {
		fmt.Fprintf(&b, "      %s\n", r)
	}
	b.WriteString("    Account name: none\n  Device policy global restrictions:\n    null\n  Guest restrictions:\n    no_sms\n")
	return b.String()
}

func (f *fakeAndroid) locker() *apkLocker {
	return &apkLocker{sh: f.shell, hostCmd: f.hostCmd, user: f.user, pkg: f.pkg}
}

func lockFails(err error) []string {
	var re *ApkRefusedError
	if !errors.As(err, &re) || re.Code != "apk_lockdown" {
		return nil
	}
	return deniedNames(re.Items)
}

func TestLockDownHappyPath(t *testing.T) {
	f := newFake(36)
	f.requested = append(f.requested, "android.permission.READ_PHONE_STATE")
	f.runtime["android.permission.READ_PHONE_STATE"] = permState{Granted: false}
	rep, err := f.locker().lockDown(context.Background())
	if err != nil {
		t.Fatalf("lockdown: %v", err)
	}
	if len(rep.Ops) != len(apkDeniedOps) || len(rep.SkippedOps) != 0 {
		t.Fatalf("ops: %v (skipped %v)", rep.Ops, rep.SkippedOps)
	}
	for _, op := range apkDeniedOps {
		if f.opsUid[op.Name] != "deny" || f.opsPkg[op.Name] != "ignore" {
			t.Errorf("%s: UID %q, package %q", op.Name, f.opsUid[op.Name], f.opsPkg[op.Name])
		}
	}
	if !slices.Equal(rep.LockedPermissions, []string{"android.permission.READ_PHONE_STATE"}) || !slices.Equal(rep.PolicyFixed, rep.LockedPermissions) {
		t.Fatalf("permissions: %+v", rep)
	}
	if !slices.Contains(f.runtime["android.permission.READ_PHONE_STATE"].Flags, "USER_FIXED") {
		t.Fatal("Android 13+: user-fixed via the shell")
	}
	if len(rep.Restrictions) != len(apkProfileRestrictions) {
		t.Fatalf("restrictions: %v", rep.Restrictions)
	}
	// with nothing to lock, revoke is not called
	g := newFake(36)
	if _, err := g.locker().lockDown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(g.cmds, func(c string) bool { return strings.Contains(c, "pm revoke") }) {
		t.Fatal("revoked without need")
	}
}

func TestLockDownAndroid12(t *testing.T) {
	// no pm set-permission-flags (Android 13+): the profile owner's POLICY_FIXED is what counts
	f := newFake(31)
	f.requested = append(f.requested, "android.permission.READ_PHONE_STATE", "android.permission.READ_SMS")
	f.runtime["android.permission.READ_PHONE_STATE"] = permState{Granted: true}
	f.runtime["android.permission.READ_SMS"] = permState{Granted: false, Flags: []string{"APPLY_RESTRICTION"}}
	rep, err := f.locker().lockDown(context.Background())
	if err != nil {
		t.Fatalf("Android 12 with the new app: %v", err)
	}
	if !slices.Contains(rep.PolicyFixed, "android.permission.READ_PHONE_STATE") {
		t.Fatalf("POLICY_FIXED by the profile owner: %+v", rep)
	}
	if slices.ContainsFunc(f.cmds, func(c string) bool { return strings.Contains(c, "set-permission-flags") }) {
		t.Fatal("set-permission-flags only exists from Android 13 on")
	}
	// old phone app: READ_PHONE_STATE ends up revoked but not locked → remove
	g := newFake(31)
	g.hostAppNew = false
	g.requested = append(g.requested, "android.permission.READ_PHONE_STATE", "android.permission.READ_SMS")
	g.runtime["android.permission.READ_PHONE_STATE"] = permState{Granted: true}
	g.runtime["android.permission.READ_SMS"] = permState{Granted: false, Flags: []string{"APPLY_RESTRICTION"}}
	_, err = g.locker().lockDown(context.Background())
	fails := lockFails(err)
	if len(fails) != 1 || !strings.HasPrefix(fails[0], "READ_PHONE_STATE: não ficou travada") {
		t.Fatalf("expected only READ_PHONE_STATE unlocked: %v", err)
	}
	// "hard restricted" exempted by the installer (no --restrict-permissions) does not count as locked
	h := newFake(31)
	h.hostAppNew = false
	h.requested = append(h.requested, "android.permission.READ_SMS")
	h.runtime["android.permission.READ_SMS"] = permState{Flags: []string{"APPLY_RESTRICTION", "RESTRICTION_INSTALLER_EXEMPT"}}
	if fails := lockFails(func() error { _, err := h.locker().lockDown(context.Background()); return err }()); len(fails) != 1 {
		t.Fatalf("installer exemption: %v", fails)
	}
}

func TestLockDownOpsBySdk(t *testing.T) {
	f := newFake(29)
	rep, err := f.locker().lockDown(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"MANAGE_ONGOING_CALLS", "MANAGE_EXTERNAL_STORAGE", "ACTIVATE_PLATFORM_VPN"} {
		if !slices.Contains(rep.SkippedOps, op) || slices.Contains(rep.Ops, op) {
			t.Errorf("%s only exists after Android 10: %+v", op, rep)
		}
	}
}

func TestLockDownFailsClosed(t *testing.T) {
	cases := map[string]struct {
		setup func(f *fakeAndroid)
		want  string
	}{
		"restrição faltando": {func(f *fakeAndroid) {
			f.restrictions = slices.DeleteFunc(f.restrictions, func(r string) bool { return r == "no_config_vpn" })
		}, "restrição do perfil no_config_vpn"},
		"app op que não pegou": {func(f *fakeAndroid) { f.stuckOps["SYSTEM_ALERT_WINDOW"] = true }, "app op SYSTEM_ALERT_WINDOW: allow"},
		"app op em default com a permissão pedida": {func(f *fakeAndroid) {
			f.defaultOps["SYSTEM_ALERT_WINDOW"] = true
			f.requested = append(f.requested, "android.permission.SYSTEM_ALERT_WINDOW")
		}, "app op SYSTEM_ALERT_WINDOW: default"},
		"app op liberada no UID": {func(f *fakeAndroid) {
			f.stuckOps["SEND_SMS"] = true
			f.opsUid["SEND_SMS"], f.opsPkg["SEND_SMS"] = "allow", "ignore"
		}, "app op SEND_SMS: allow"},
		"serviço de acessibilidade": {func(f *fakeAndroid) {
			f.services["android.accessibilityservice.AccessibilityService"] = []string{"com.google.android.marvin.talkback/.TalkBackService", "com.example.app/.Spy"}
		}, "com.example.app/.Spy (android.accessibilityservice.AccessibilityService)"},
		"administrador": {func(f *fakeAndroid) {
			f.services["android.app.action.DEVICE_ADMIN_ENABLED"] = []string{"com.example.app/com.example.app.Admin"}
		}, "com.example.app/com.example.app.Admin (android.app.action.DEVICE_ADMIN_ENABLED)"},
		"permissão de instalação que a leitura não viu": {func(f *fakeAndroid) {
			f.requested = append(f.requested, "android.permission.REQUEST_INSTALL_PACKAGES")
		}, "REQUEST_INSTALL_PACKAGES: o Android vê a permissão"},
		"concedida e não revoga": {func(f *fakeAndroid) {
			f.requested = append(f.requested, "android.permission.CALL_PHONE")
			f.runtime["android.permission.CALL_PHONE"] = permState{Granted: true, Flags: []string{"SYSTEM_FIXED"}}
		}, "CALL_PHONE: continua concedida"},
	}
	for name, c := range cases {
		f := newFake(35)
		c.setup(f)
		if name == "concedida e não revoga" {
			// SYSTEM_FIXED: the shell revoke changes nothing
			sh := f.shell
			lk := f.locker()
			lk.sh = func(ctx context.Context, cmd string, t time.Duration) (string, error) {
				out, err := sh(ctx, cmd, t)
				if strings.Contains(cmd, "pm revoke") {
					st := f.runtime["android.permission.CALL_PHONE"]
					st.Granted = true
					f.runtime["android.permission.CALL_PHONE"] = st
				}
				return out, err
			}
			lk.hostCmd = nil
			_, err := lk.lockDown(context.Background())
			if fails := lockFails(err); !containsPrefix(fails, c.want) {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		_, err := f.locker().lockDown(context.Background())
		if fails := lockFails(err); !containsPrefix(fails, c.want) {
			t.Errorf("%s: expected %q in %v", name, c.want, err)
		}
		if errCode(err) != "apk_lockdown" {
			t.Errorf("%s: code %s", name, errCode(err))
		}
	}
}

func TestLockDownRestrictionsFallback(t *testing.T) {
	// dumpsys user without the profile (changed format): falls back to pm get-user-restriction --all (Android 15+)
	f := newFake(35)
	f.getRestrAll = true
	sh := f.shell
	lk := f.locker()
	lk.sh = func(ctx context.Context, cmd string, t time.Duration) (string, error) {
		if cmd == "dumpsys user" {
			return "Users:\n  UserInfo{0:Host:c13} running\n", nil
		}
		return sh(ctx, cmd, t)
	}
	if _, err := lk.lockDown(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.restrictions = f.restrictions[1:]
	if _, err := lk.lockDown(context.Background()); !containsPrefix(lockFails(err), "restrição do perfil no_install_unknown_sources") {
		t.Fatalf("expected the missing restriction: %v", err)
	}
	// Bundle still serialized (no keys) does not count as read: error, not "everything missing"
	if _, ok := parseRestrictions("All restrictions:\nBundle[mParcelledData.dataSize=212]\n", 11); ok {
		t.Fatal("serialized Bundle accepted")
	}
	f.getRestrAll = false
	if _, err := lk.lockDown(context.Background()); err == nil || lockFails(err) != nil {
		t.Fatalf("with no way to read the restrictions it must be a read error: %v", err)
	}
}

func TestParseAppopsGet(t *testing.T) {
	cases := []struct {
		out, mode, from string
	}{
		{"Uid mode: SEND_SMS: ignore\nSEND_SMS: allow; time=+1m ago\n", "ignore", "uid"},
		{"Uid mode: SEND_SMS: allow\nSEND_SMS: ignore\n", "allow", "uid"},
		{"SEND_SMS: ignore; rejectTime=+5s ago\n", "ignore", "package"},
		{"No operations.\nDefault mode: ignore\n", "ignore", "default"},
		{"No operations.\nDefault mode: allow\n", "allow", "default"},
		{"Error: Unknown operation string: SEND_SMS\n", "", ""},
	}
	for _, c := range cases {
		if m, from := parseAppopsGet(c.out, "SEND_SMS"); m != c.mode || from != c.from {
			t.Errorf("%q → %s/%s, expected %s/%s", c.out, m, from, c.mode, c.from)
		}
	}
	// another op with a similar prefix does not count
	if m, _ := parseAppopsGet("SEND_SMS_X: ignore\n", "SEND_SMS"); m != "" {
		t.Errorf("prefix: %s", m)
	}
}

func TestParseRestrictionsAndroid12(t *testing.T) {
	out := `Users:
  UserInfo{0:Host:c13} running
    Restrictions:
      none
    Device policy global restrictions:
      null
    Device policy local restrictions:
      none
    Effective restrictions:
      none
  UserInfo{12:realcloud:1030} running
    Created: +1h
    Restrictions:
      no_wallpaper
    Device policy global restrictions:
      null
    Device policy local restrictions:
      no_config_vpn
      no_outgoing_calls
    Effective restrictions:
      no_wallpaper
      no_config_vpn
      no_outgoing_calls
    Has profile owner: true
      notarestriction
  Device policy global restrictions:
    null
`
	set, ok := parseRestrictions(out, 12)
	if !ok || !set["no_config_vpn"] || !set["no_outgoing_calls"] || set["none"] || set["notarestriction"] || len(set) != 3 {
		t.Fatalf("restrictions of profile 12: %v", set)
	}
	if _, ok := parseRestrictions(out, 13); ok {
		t.Fatal("nonexistent profile")
	}
}

func TestParseDumpsysPackageStopsAtOtherPackage(t *testing.T) {
	out := `Packages:
  Package [com.example.app] (1):
    requested permissions:
      android.permission.CAMERA
      android.permission.READ_CALL_LOG: restricted=true
    User 11: installed=true
      runtime permissions:
        android.permission.CAMERA: granted=true, flags=[ USER_SET ]
        android.permission.READ_CALL_LOG: granted=false, flags=[ USER_FIXED|APPLY_RESTRICTION]
  Package [com.example.app.other] (2):
    requested permissions:
      android.permission.SEND_SMS
Hidden system packages:
  Package [com.example.app] (3):
    requested permissions:
      android.permission.CALL_PHONE
`
	st := parseDumpsysPackage(out, "com.example.app")
	if !st.Found || !st.Requested["android.permission.READ_CALL_LOG"] || st.Requested["android.permission.SEND_SMS"] || st.Requested["android.permission.CALL_PHONE"] {
		t.Fatalf("requested: %v", st.Requested)
	}
	rc := st.Runtime[11]["android.permission.READ_CALL_LOG"]
	if rc.Granted || !rc.fixed() || !st.Runtime[11]["android.permission.CAMERA"].Granted {
		t.Fatalf("state: %+v", st.Runtime)
	}
}

// Android 16 (A06): "appop" permission ops the app does not request stay at "default" and the set does
// not stick; that is effectively denied and must not fail the install.
func TestLockDownAcceptsDefaultWhenPermissionNotRequested(t *testing.T) {
	f := newFake(36)
	for op := range apkOpPermission {
		f.defaultOps[op] = true
	}
	if _, err := f.locker().lockDown(context.Background()); err != nil {
		t.Fatalf("should not refuse: %v", err)
	}
}
