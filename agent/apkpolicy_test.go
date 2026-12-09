package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

/*
Real fixtures (only the compiled AndroidManifest.xml, so as not to put large APKs in the repository),
taken from the APKs published on F-Droid on 09/12/2026:

  org.fossify.messages_27.apk (SMS app, 6.8 MB)
    sha256 76cb0756d22fae9b8b24683d550d7391963b9b856d331dd536f74de8bf628674
  de.markusfisch.android.binaryeye_184.apk (QR reader, 7.5 MB)
    sha256 6995b9a4242ea54141ac0a31a8b933a764c84d64e45d6082a33d7d808fdabedb

The test builds an APK (zip) with the manifest and runs it through the same path as installation.
*/

func apkFromManifest(t *testing.T, manifest []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "app.apk")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("AndroidManifest.xml")
	w.Write(manifest)
	w, _ = zw.Create("classes.dex")
	w.Write([]byte("dex\n035\x00"))
	zw.Close()
	f.Close()
	return p
}

func fixtureMeta(t *testing.T, name string) apkMeta {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "apk", name))
	if err != nil {
		t.Fatal(err)
	}
	m, err := readApkMeta(apkFromManifest(t, b))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func deniedItems(err error) []string {
	var re *ApkRefusedError
	if !errors.As(err, &re) {
		return nil
	}
	return deniedNames(re.Items)
}

func containsPrefix(list []string, prefix string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.HasPrefix(s, prefix) })
}

func TestApkStaticRefusesSmsApp(t *testing.T) {
	m := fixtureMeta(t, "org.fossify.messages-27.AndroidManifest.xml")
	if m.Package != "org.fossify.messages" || m.TargetSdk != 36 {
		t.Fatalf("parse: %+v", m)
	}
	err := checkApkStatic(m)
	if !errors.Is(err, ErrApkPermissions) || errCode(err) != "apk_permissions" {
		t.Fatalf("SMS app should have been rejected with apk_permissions: %v", err)
	}
	items := deniedItems(err)
	for _, want := range []string{"SEND_SMS", "READ_SMS", "RECEIVE_SMS", "RECEIVE_MMS", "WRITE_SMS", "CALL_PHONE"} {
		if !slices.Contains(items, want) {
			t.Errorf("%s missing from the list: %v", want, items)
		}
	}
	// components protected by a system permission (SMS receiver, respond-via-message)
	for _, want := range []string{"BROADCAST_SMS (receiver ", "BROADCAST_WAP_PUSH (receiver ", "SEND_RESPOND_VIA_MESSAGE (service "} {
		if !containsPrefix(items, want) {
			t.Errorf("component %q missing: %v", want, items)
		}
	}
	// what is common and doesn't reject (READ_PHONE_STATE is locked at runtime)
	for _, no := range []string{"READ_PHONE_STATE", "READ_CONTACTS", "POST_NOTIFICATIONS"} {
		if slices.Contains(items, no) {
			t.Errorf("%s should not reject: %v", no, items)
		}
	}
	if !strings.Contains(err.Error(), "SEND_SMS") {
		t.Errorf("the message must list what was requested: %v", err)
	}
}

func TestApkStaticAcceptsQrReader(t *testing.T) {
	m := fixtureMeta(t, "de.markusfisch.android.binaryeye-184.AndroidManifest.xml")
	if m.Package != "de.markusfisch.android.binaryeye" || m.TargetSdk != 37 || m.MinSdk != 21 || m.VersionCode != 184 {
		t.Fatalf("parse: %+v", m)
	}
	if !slices.Contains(m.Permissions, "android.permission.CAMERA") {
		t.Fatalf("permissions: %v", m.Permissions)
	}
	if err := checkApkStatic(m); err != nil {
		t.Fatalf("QR reader should have passed: %v", err)
	}
}

func TestApkStaticHostApp(t *testing.T) {
	// our own app requests MANAGE_EXTERNAL_STORAGE and has an administrator receiver: the check catches it
	m, err := readApkMeta(filepath.Join("hostapk", "real-cloud-host.apk"))
	if err != nil {
		t.Fatal(err)
	}
	items := deniedItems(checkApkStatic(m))
	if !slices.Contains(items, "MANAGE_EXTERNAL_STORAGE") || !containsPrefix(items, "BIND_DEVICE_ADMIN (receiver ") {
		t.Fatalf("phone app: %v", items)
	}
}

/* ---------- synthetic binary XML (cases aapt2 doesn't generate) ---------- */

type tAttr struct {
	name  string
	resID uint32 // 0 = no ID in the resource map
	str   string // text value (typ string)
	typ   byte   // 0 = text
	data  uint32
}

type tElem struct {
	tag   string
	attrs []tAttr
}

func sAttr(name string, id uint32, v string) tAttr { return tAttr{name: name, resID: id, str: v} }
func iAttr(name string, id uint32, typ byte, v uint32) tAttr {
	return tAttr{name: name, resID: id, typ: typ, data: v}
}

// buildAXML builds a compiled AndroidManifest.xml (elements in sequence, not nested: the parser
// doesn't depend on the tree).
func buildAXML(elems []tElem) []byte {
	le := binary.LittleEndian
	// strings with an ID first (the resource map covers the first indices)
	var pool []string
	idx := map[string]uint32{}
	var resIDs []uint32
	add := func(s string) uint32 {
		if i, ok := idx[s]; ok {
			return i
		}
		idx[s] = uint32(len(pool))
		pool = append(pool, s)
		return idx[s]
	}
	type key struct {
		n  string
		id uint32
	}
	withID := map[key]uint32{}
	for _, e := range elems {
		for _, a := range e.attrs {
			if a.resID != 0 {
				k := key{a.name, a.resID}
				if _, ok := withID[k]; !ok {
					// a repeated name with different IDs becomes another entry (invisible suffix in the test)
					n := a.name
					for {
						if _, dup := idx[n]; !dup {
							break
						}
						n += "​"
					}
					withID[k] = add(n)
					resIDs = append(resIDs, a.resID)
				}
			}
		}
	}
	for _, e := range elems {
		add(e.tag)
		for _, a := range e.attrs {
			if a.resID == 0 {
				add(a.name)
			}
			if a.typ == 0 {
				add(a.str)
			}
		}
	}
	// string pool (UTF-16)
	var data bytes.Buffer
	offs := make([]uint32, len(pool))
	for i, s := range pool {
		offs[i] = uint32(data.Len())
		u := utf16.Encode([]rune(s))
		binary.Write(&data, le, uint16(len(u)))
		binary.Write(&data, le, u)
		binary.Write(&data, le, uint16(0))
	}
	for data.Len()%4 != 0 {
		data.WriteByte(0)
	}
	var sp bytes.Buffer
	start := 28 + 4*len(pool)
	binary.Write(&sp, le, []uint16{axmlTypeStringPool, 28})
	binary.Write(&sp, le, []uint32{uint32(start + data.Len()), uint32(len(pool)), 0, 0, uint32(start), 0})
	binary.Write(&sp, le, offs)
	sp.Write(data.Bytes())
	var rm bytes.Buffer
	binary.Write(&rm, le, []uint16{axmlTypeResMap, 8})
	binary.Write(&rm, le, uint32(8+4*len(resIDs)))
	binary.Write(&rm, le, resIDs)
	var body bytes.Buffer
	for _, e := range elems {
		var c bytes.Buffer
		binary.Write(&c, le, []uint16{axmlTypeStartElem, 16})
		binary.Write(&c, le, uint32(16+20+20*len(e.attrs)))
		binary.Write(&c, le, []uint32{1, 0xFFFFFFFF, 0xFFFFFFFF, idx[e.tag]})
		binary.Write(&c, le, []uint16{20, 20, uint16(len(e.attrs)), 0, 0, 0})
		for _, a := range e.attrs {
			name := idx[a.name]
			if a.resID != 0 {
				name = withID[key{a.name, a.resID}]
			}
			raw, typ, d := uint32(0xFFFFFFFF), a.typ, a.data
			if a.typ == 0 {
				raw, typ, d = idx[a.str], axmlTypeString, idx[a.str]
			}
			binary.Write(&c, le, []uint32{0xFFFFFFFF, name, raw})
			binary.Write(&c, le, []uint16{8})
			c.Write([]byte{0, typ})
			binary.Write(&c, le, d)
		}
		body.Write(c.Bytes())
	}
	var out bytes.Buffer
	binary.Write(&out, le, []uint16{axmlTypeXML, 8})
	binary.Write(&out, le, uint32(8+sp.Len()+rm.Len()+body.Len()))
	out.Write(sp.Bytes())
	out.Write(rm.Bytes())
	out.Write(body.Bytes())
	return out.Bytes()
}

func manifestElems(extra ...tElem) []tElem {
	return append([]tElem{
		{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test"), iAttr("versionCode", attrVersionCode, axmlTypeIntDec, 7)}},
		{tag: "uses-sdk", attrs: []tAttr{iAttr("minSdkVersion", attrMinSdkVersion, axmlTypeIntDec, 24), iAttr("targetSdkVersion", attrTargetSdkVersion, axmlTypeIntDec, 34)}},
	}, extra...)
}

func parseSynthetic(t *testing.T, elems []tElem) apkMeta {
	t.Helper()
	m, err := readApkMeta(apkFromManifest(t, buildAXML(elems)))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestApkStaticSyntheticClean(t *testing.T) {
	m := parseSynthetic(t, manifestElems(
		tElem{tag: "uses-permission", attrs: []tAttr{sAttr("name", attrName, "android.permission.INTERNET")}},
		tElem{tag: "uses-permission", attrs: []tAttr{sAttr("name", attrName, "android.permission.QUERY_ALL_PACKAGES")}},
		tElem{tag: "application"},
		tElem{tag: "service", attrs: []tAttr{sAttr("name", attrName, ".Job"), sAttr("permission", attrPermission, "android.permission.BIND_JOB_SERVICE")}},
	))
	if m.Package != "com.example.test" || m.VersionCode != 7 || m.TargetSdk != 34 {
		t.Fatalf("parse: %+v", m)
	}
	if err := checkApkStatic(m); err != nil {
		t.Fatalf("clean app rejected: %v", err)
	}
}

func TestApkStaticAttributeByResourceID(t *testing.T) {
	// Android reads android:name by resource ID: changing the name's text doesn't fool the check
	m := parseSynthetic(t, manifestElems(
		tElem{tag: "uses-permission", attrs: []tAttr{sAttr("x", attrName, "android.permission.SEND_SMS")}},
		tElem{tag: "uses-permission-sdk-23", attrs: []tAttr{sAttr("name", attrName, "android.permission.READ_PHONE_NUMBERS")}},
	))
	items := deniedItems(checkApkStatic(m))
	if !slices.Contains(items, "SEND_SMS") || !slices.Contains(items, "READ_PHONE_NUMBERS") {
		t.Fatalf("obfuscated name / sdk-23: %v", items)
	}
	// and a "name" attribute without the ID (Android ignores it) doesn't hide the real one
	m = parseSynthetic(t, manifestElems(
		tElem{tag: "service", attrs: []tAttr{
			sAttr("name", attrName, ".A11y"),
			sAttr("permission", 0, "android.permission.BIND_JOB_SERVICE"),
			sAttr("p", attrPermission, "android.permission.BIND_ACCESSIBILITY_SERVICE"),
		}},
	))
	if items := deniedItems(checkApkStatic(m)); !containsPrefix(items, "BIND_ACCESSIBILITY_SERVICE (service .A11y)") {
		t.Fatalf("hidden accessibility: %v", items)
	}
}

func TestApkStaticComponentsAndApplication(t *testing.T) {
	cases := map[string]tElem{
		"BIND_VPN_SERVICE (service":                   {tag: "service", attrs: []tAttr{sAttr("name", attrName, ".Vpn"), sAttr("permission", attrPermission, "android.permission.BIND_VPN_SERVICE")}},
		"BIND_DEVICE_ADMIN (receiver":                 {tag: "receiver", attrs: []tAttr{sAttr("name", attrName, ".Admin"), sAttr("permission", attrPermission, "android.permission.BIND_DEVICE_ADMIN")}},
		"BIND_NOTIFICATION_LISTENER_SERVICE (service": {tag: "service", attrs: []tAttr{sAttr("name", attrName, ".N"), sAttr("permission", attrPermission, "android.permission.BIND_NOTIFICATION_LISTENER_SERVICE")}},
		"BIND_INPUT_METHOD (service":                  {tag: "service", attrs: []tAttr{sAttr("name", attrName, ".Ime"), sAttr("permission", attrPermission, "android.permission.BIND_INPUT_METHOD")}},
		"BIND_ACCESSIBILITY_SERVICE (application)":    {tag: "application", attrs: []tAttr{sAttr("permission", attrPermission, "android.permission.BIND_ACCESSIBILITY_SERVICE")}},
		"service android:permission → recurso":        {tag: "service", attrs: []tAttr{sAttr("name", attrName, ".R"), iAttr("permission", attrPermission, axmlTypeReference, 0x7f0d0001)}},
		"REQUEST_INSTALL_PACKAGES":                    {tag: "uses-permission", attrs: []tAttr{sAttr("name", attrName, "android.permission.REQUEST_INSTALL_PACKAGES")}},
		"WRITE_SECURE_SETTINGS":                       {tag: "uses-permission", attrs: []tAttr{sAttr("name", attrName, "android.permission.WRITE_SECURE_SETTINGS")}},
		"ANSWER_PHONE_CALLS":                          {tag: "uses-permission-sdk-m", attrs: []tAttr{sAttr("name", attrName, "android.permission.ANSWER_PHONE_CALLS")}},
	}
	for want, el := range cases {
		m := parseSynthetic(t, manifestElems(el))
		err := checkApkStatic(m)
		if errCode(err) != "apk_permissions" || !containsPrefix(deniedItems(err), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

func TestApkStaticSplitAndLegacy(t *testing.T) {
	split := map[string][]tElem{
		"split=config.arm64_v8a": {{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test"), sAttr("split", 0, "config.arm64_v8a")}}},
		"isSplitRequired":        manifestElems(tElem{tag: "application", attrs: []tAttr{iAttr("isSplitRequired", attrIsSplitRequired, axmlTypeIntBoolean, 0xFFFFFFFF)}}),
		"requiredSplitTypes=":    manifestElems()[:0],
		"uses-split":             manifestElems(tElem{tag: "uses-split", attrs: []tAttr{sAttr("name", attrName, "feature")}}),
		"isFeatureSplit":         {{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test"), iAttr("isFeatureSplit", attrIsFeatureSplit, axmlTypeIntBoolean, 1)}}},
	}
	split["requiredSplitTypes="] = []tElem{{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test"), sAttr("requiredSplitTypes", attrRequiredSplitTypes, "base__abi")}}}
	for want, els := range split {
		err := checkApkStatic(parseSynthetic(t, els))
		if !errors.Is(err, ErrApkSplit) || errCode(err) != "apk_split" || !containsPrefix(deniedItems(err), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	// isSplitRequired=false doesn't reject
	if err := checkApkStatic(parseSynthetic(t, manifestElems(tElem{tag: "application", attrs: []tAttr{iAttr("isSplitRequired", attrIsSplitRequired, axmlTypeIntBoolean, 0)}}))); err != nil {
		t.Errorf("isSplitRequired=false: %v", err)
	}
	// old target (all dangerous permissions granted at install) and no uses-sdk
	old := []tElem{{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test")}}, {tag: "uses-sdk", attrs: []tAttr{iAttr("targetSdkVersion", attrTargetSdkVersion, axmlTypeIntDec, 22)}}}
	if items := deniedItems(checkApkStatic(parseSynthetic(t, old))); !slices.Contains(items, "targetSdkVersion 22") {
		t.Errorf("targetSdk 22: %v", items)
	}
	none := []tElem{{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test")}}}
	if items := deniedItems(checkApkStatic(parseSynthetic(t, none))); !slices.Contains(items, "targetSdkVersion 1") {
		t.Errorf("no uses-sdk: %v", items)
	}
	// a pre-release version codename counts as the newest
	code := []tElem{{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test")}}, {tag: "uses-sdk", attrs: []tAttr{sAttr("targetSdkVersion", attrTargetSdkVersion, "Baklava")}}}
	if err := checkApkStatic(parseSynthetic(t, code)); err != nil {
		t.Errorf("codename: %v", err)
	}
}

func TestApkMetaRejectsBrokenXML(t *testing.T) {
	b := buildAXML(manifestElems(tElem{tag: "uses-permission", attrs: []tAttr{sAttr("name", attrName, "android.permission.SEND_SMS")}}))
	// truncates the last attribute: Android would read something the agent didn't see
	if _, err := parseAXMLManifest(b[:len(b)-10]); err == nil {
		t.Fatal("accepted truncated XML")
	}
	// two AndroidManifest.xml in the same zip
	p := filepath.Join(t.TempDir(), "dup.apk")
	f, _ := os.Create(p)
	zw := zip.NewWriter(f)
	for i := 0; i < 2; i++ {
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: "AndroidManifest.xml", Method: zip.Store})
		w.Write(b)
	}
	zw.Close()
	f.Close()
	if _, err := readApkMeta(p); err == nil {
		t.Fatal("accepted duplicate manifest")
	}
}

func TestApkErrCodes(t *testing.T) {
	cases := map[string]error{
		"apk_permissions": &ApkRefusedError{Code: "apk_permissions"},
		"apk_split":       &ApkRefusedError{Code: "apk_split"},
		"apk_lockdown":    &ApkRefusedError{Code: "apk_lockdown"},
	}
	for want, err := range cases {
		if got := errCode(err); got != want {
			t.Errorf("errCode = %s, expected %s", got, want)
		}
	}
	if !errors.Is(&ApkRefusedError{Code: "apk_lockdown"}, ErrApkLockdown) || errors.Is(&ApkRefusedError{Code: "apk_split"}, ErrApkPermissions) {
		t.Fatal("errors.Is")
	}
}
