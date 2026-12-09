package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

/*
Static check of the renter's APK, before installing (1st layer; the 2nd is the runtime lockdown,
apklockdown.go).

The host rules promise that renters never place calls, never send SMS, never install other apps,
never change settings and never open the host's files. The work profile isolates data and
accounts, but does NOT isolate the SIM or the network: an app in the profile with SEND_SMS and
"Allow" tapped in there sends SMS through the host's SIM. That is why the APK is refused, with the
list of what it requested, when it declares any item below. The list is of exact names (Android
also compares exact names).

Left out on purpose (common in normal apps and harmless to the host inside the profile):
QUERY_ALL_PACKAGES (only sees the profile's apps), INTERNET, CAMERA, RECORD_AUDIO, location,
contacts/calendar (the profile's, empty), POST_NOTIFICATIONS, FOREGROUND_SERVICE, SYSTEM_ALERT_WINDOW
and READ_PHONE_STATE (these two are common, so they don't cause refusal: they are locked down at
runtime, apklockdown.go).
*/

// apkDeniedPermissions: <uses-permission> entries that get the APK refused, with the category (goes
// into the renter's message and into the audit log).
var apkDeniedPermissions = map[string]string{
	// SMS and MMS through the host's SIM (they cost money and receive the host's verification codes)
	"android.permission.SEND_SMS":                   "sms",
	"android.permission.RECEIVE_SMS":                "sms",
	"android.permission.READ_SMS":                   "sms",
	"android.permission.WRITE_SMS":                  "sms", // old, but still has an app op
	"android.permission.RECEIVE_MMS":                "sms",
	"android.permission.RECEIVE_WAP_PUSH":           "sms",
	"android.permission.BROADCAST_SMS":              "sms",
	"android.permission.BROADCAST_WAP_PUSH":         "sms",
	"android.permission.SMS_FINANCIAL_TRANSACTIONS": "sms",
	"android.permission.SEND_RESPOND_VIA_MESSAGE":   "sms",
	// calls through the host's SIM, call log and voicemail
	"android.permission.CALL_PHONE":                      "calls",
	"android.permission.CALL_PRIVILEGED":                 "calls",
	"android.permission.ANSWER_PHONE_CALLS":              "calls",
	"android.permission.PROCESS_OUTGOING_CALLS":          "calls",
	"android.permission.READ_CALL_LOG":                   "calls",
	"android.permission.WRITE_CALL_LOG":                  "calls",
	"android.permission.MANAGE_OWN_CALLS":                "calls",
	"android.permission.USE_SIP":                         "calls",
	"android.permission.ACCEPT_HANDOVER":                 "calls",
	"android.permission.MODIFY_PHONE_STATE":              "calls",
	"com.android.voicemail.permission.ADD_VOICEMAIL":     "calls",
	"com.android.voicemail.permission.READ_VOICEMAIL":    "calls",
	"com.android.voicemail.permission.WRITE_VOICEMAIL":   "calls",
	"android.permission.BIND_INCALL_SERVICE":             "calls",
	"android.permission.BIND_SCREENING_SERVICE":          "calls",
	"android.permission.BIND_CALL_REDIRECTION_SERVICE":   "calls",
	"android.permission.BIND_TELECOM_CONNECTION_SERVICE": "calls",
	// number and identity of the host's SIM
	"android.permission.READ_PHONE_NUMBERS":          "phone_number",
	"android.permission.READ_PRIVILEGED_PHONE_STATE": "phone_number",
	// installing and removing apps (the promise is: only the APK that went through here)
	"android.permission.REQUEST_INSTALL_PACKAGES":            "install",
	"android.permission.INSTALL_PACKAGES":                    "install",
	"android.permission.DELETE_PACKAGES":                     "install",
	"android.permission.REQUEST_DELETE_PACKAGES":             "install",
	"android.permission.UPDATE_PACKAGES_WITHOUT_USER_ACTION": "install",
	"android.permission.INSTALL_SELF_UPDATES":                "install",
	// device settings
	"android.permission.WRITE_SECURE_SETTINGS": "settings",
	"android.permission.WRITE_SETTINGS":        "settings",
	"android.permission.CHANGE_CONFIGURATION":  "settings",
	"android.permission.MANAGE_DEVICE_ADMINS":  "device_admin",
	// all files (in the profile they are only the renter's, but broad access has no reason here)
	"android.permission.MANAGE_EXTERNAL_STORAGE": "files",
}

// apkDeniedComponentPermissions: android:permission of service/receiver/activity (or of
// <application>, which applies to all of them) that makes the app a system service: accessibility
// (reads and taps everything), device administrator, VPN (all traffic), notification listener,
// keyboard (everything typed), default phone/SMS app and carrier services.
var apkDeniedComponentPermissions = map[string]string{
	"android.permission.BIND_ACCESSIBILITY_SERVICE":            "accessibility",
	"android.permission.BIND_DEVICE_ADMIN":                     "device_admin",
	"android.permission.BIND_VPN_SERVICE":                      "vpn",
	"android.permission.BIND_NOTIFICATION_LISTENER_SERVICE":    "notification_listener",
	"android.permission.BIND_NOTIFICATION_ASSISTANT_SERVICE":   "notification_listener",
	"android.permission.BIND_INPUT_METHOD":                     "input_method",
	"android.permission.BIND_INCALL_SERVICE":                   "calls",
	"android.permission.BIND_SCREENING_SERVICE":                "calls",
	"android.permission.BIND_CALL_REDIRECTION_SERVICE":         "calls",
	"android.permission.BIND_TELECOM_CONNECTION_SERVICE":       "calls",
	"android.permission.BIND_VISUAL_VOICEMAIL_SERVICE":         "calls",
	"android.permission.BROADCAST_SMS":                         "sms",
	"android.permission.BROADCAST_WAP_PUSH":                    "sms",
	"android.permission.SEND_RESPOND_VIA_MESSAGE":              "sms",
	"android.permission.BIND_CARRIER_SERVICES":                 "sms",
	"android.permission.BIND_CARRIER_MESSAGING_SERVICE":        "sms",
	"android.permission.BIND_CARRIER_MESSAGING_CLIENT_SERVICE": "sms",
}

// apkMinTargetSdk: an app with targetSdkVersion < 23 (Android 5 or earlier) gets every dangerous
// permission it requests at install time, without prompting (old model). Refused. Android 14+
// already refuses to install these apps; on 12 and 13 the agent is the one refusing.
const apkMinTargetSdk = 23

// ApkDeniedItem: one refusal reason (technical item + category).
type ApkDeniedItem struct {
	Item     string `json:"item"`
	Category string `json:"category"`
}

// ApkRefusedError: APK refused by the static check or by the lockdown. Code is the stable API code
// (apk_permissions, apk_split, apk_lockdown).
type ApkRefusedError struct {
	Code  string
	Items []ApkDeniedItem
	Note  string
}

var (
	ErrApkPermissions = errors.New("o APK pede o que nunca é liberado num celular alugado")
	ErrApkSplit       = errors.New("APK dividido (split) não pode ser conferido inteiro")
	ErrApkLockdown    = errors.New("o celular não conseguiu travar as permissões do app; ele foi removido")
)

func (e *ApkRefusedError) sentinel() error {
	switch e.Code {
	case "apk_split":
		return ErrApkSplit
	case "apk_lockdown":
		return ErrApkLockdown
	}
	return ErrApkPermissions
}

func (e *ApkRefusedError) Error() string {
	var b strings.Builder
	b.WriteString(e.sentinel().Error())
	if len(e.Items) > 0 {
		b.WriteString(": ")
		b.WriteString(strings.Join(deniedNames(e.Items), ", "))
	}
	if e.Note != "" {
		b.WriteString(" (" + e.Note + ")")
	}
	return b.String()
}

func (e *ApkRefusedError) Is(t error) bool { return t == e.sentinel() }

func deniedNames(items []ApkDeniedItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Item
	}
	return out
}

// shortPerm: "android.permission.SEND_SMS" → "SEND_SMS" (others stay whole).
func shortPerm(p string) string { return strings.TrimPrefix(p, "android.permission.") }

// apkViolations: everything that gets the APK refused in the static check (empty list = may install).
// Split comes separately: it changes the error code.
func apkViolations(m apkMeta) (perms, split []ApkDeniedItem) {
	seen := map[string]bool{}
	add := func(list *[]ApkDeniedItem, item, cat string) {
		if !seen[item] {
			seen[item] = true
			*list = append(*list, ApkDeniedItem{Item: item, Category: cat})
		}
	}
	for _, p := range m.Permissions {
		if cat, ok := apkDeniedPermissions[p]; ok {
			add(&perms, shortPerm(p), cat)
		}
	}
	for _, p := range m.AppPermissions {
		if cat, ok := apkDeniedComponentPermissions[p]; ok {
			add(&perms, shortPerm(p)+" (application)", cat)
		}
	}
	for _, c := range m.Components {
		if cat, ok := apkDeniedComponentPermissions[c.Permission]; ok {
			add(&perms, fmt.Sprintf("%s (%s %s)", shortPerm(c.Permission), c.Kind, c.Name), cat)
		}
	}
	for _, u := range m.Unresolved {
		add(&perms, u+" → recurso", "unresolved")
	}
	target := m.TargetSdk
	if target == 0 {
		target = max(m.MinSdk, 1) // without targetSdkVersion, Android uses minSdkVersion
	}
	if target < apkMinTargetSdk {
		add(&perms, fmt.Sprintf("targetSdkVersion %d", target), "legacy_target")
	}
	if m.Split != "" {
		add(&split, "split="+m.Split, "split")
	}
	if m.FeatureSplit {
		add(&split, "isFeatureSplit", "split")
	}
	if m.SplitRequired {
		add(&split, "isSplitRequired", "split")
	}
	if m.RequiredSplitTypes != "" {
		add(&split, "requiredSplitTypes="+m.RequiredSplitTypes, "split")
	}
	if m.UsesSplit {
		add(&split, "uses-split", "split")
	}
	return perms, split
}

// checkApkStatic: *ApkRefusedError error if the APK is not allowed in.
func checkApkStatic(m apkMeta) error {
	perms, split := apkViolations(m)
	if len(split) > 0 {
		return &ApkRefusedError{Code: "apk_split", Items: split}
	}
	if len(perms) > 0 {
		return &ApkRefusedError{Code: "apk_permissions", Items: perms}
	}
	return nil
}

// apkLockPermissions: permissions that, if Android says the app requests them, are revoked and
// locked at runtime. Includes READ_PHONE_STATE (common, does not get the APK refused; with it an app
// with targetSdk ≤ 29 reads the host SIM's number).
func apkLockPermissions() []string {
	out := []string{"android.permission.READ_PHONE_STATE"}
	for p := range apkDeniedPermissions {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}
