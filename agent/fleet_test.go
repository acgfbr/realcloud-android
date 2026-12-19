package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLoadProfile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "fleet.json")
	os.WriteFile(f, []byte(`{"apps":[
		{"name":"TikTok","package":"com.zhiliaoapp.musically","clearDataEachSession":true},
		{"name":"Instagram","package":"com.instagram.android","clearDataEachSession":true}],
		"settings":{"muteAudio":true}}`), 0o644)
	p, err := LoadProfile(f)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Packages(), []string{"com.zhiliaoapp.musically", "com.instagram.android"}) {
		t.Fatalf("profile packages: %v", p.Packages())
	}
	if !p.Settings.MuteAudio {
		t.Fatal("the profile should mute the devices")
	}
	if len(p.ClearOnSession()) != 2 {
		t.Fatal("TikTok and Instagram should have their data wiped every session")
	}
	if p, err := LoadProfile(filepath.Join(t.TempDir(), "nao-existe.json")); err != nil || len(p.Apps) != 0 {
		t.Fatal("without a file it should be an empty profile, no error")
	}
}

func TestLoadProfileRejectsBadInput(t *testing.T) {
	for name, body := range map[string]string{
		"pacote inválido": `{"apps":[{"name":"x","package":"rm -rf /"}]}`,
		"pacote repetido": `{"apps":[{"package":"a.b"},{"package":"a.b"}]}`,
		"json quebrado":   `{"apps":[`,
	} {
		f := filepath.Join(t.TempDir(), "p.json")
		os.WriteFile(f, []byte(body), 0o644)
		if _, err := LoadProfile(f); err == nil {
			t.Errorf("%s: should fail", name)
		}
	}
}

func TestProfileMissing(t *testing.T) {
	p := &Profile{Apps: []ProfileApp{{Name: "TikTok", Package: "com.zhiliaoapp.musically"}, {Name: "Instagram", Package: "com.instagram.android"}}}
	m := p.Missing(map[string]bool{"com.zhiliaoapp.musically": true})
	if len(m) != 1 || m[0].Name != "Instagram" {
		t.Fatalf("missing: %+v", m)
	}
}

func TestParseVersionCode(t *testing.T) {
	if v := parseVersionCode("    versionCode=2024709030 minSdk=23 targetSdk=36"); v != 2024709030 {
		t.Fatalf("v=%d", v)
	}
	if v := parseVersionCode(""); v != -1 {
		t.Fatalf("empty should be -1, got %d", v)
	}
}

// cachedApp writes a cache folder: a base.apk with no native code (minSdk 24) plus one split per abi.
func cachedApp(t *testing.T, dir string, abis ...string) {
	t.Helper()
	os.MkdirAll(dir, 0o755)
	base, err := os.ReadFile(apkFromManifest(t, buildAXML(manifestElems())))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "base.apk"), base, 0o644)
	for _, abi := range abis {
		f, _ := os.Create(filepath.Join(dir, "split_config."+abi+".apk"))
		z := zip.NewWriter(f)
		w, _ := z.Create("lib/" + abi + "/libx.so")
		w.Write([]byte("x"))
		z.Close()
		f.Close()
	}
}

var (
	phone64   = apkPhone{Abis: []string{"arm64-v8a", "armeabi-v7a", "armeabi"}, SDK: 34}
	phone32   = apkPhone{Abis: []string{"armeabi-v7a", "armeabi"}, SDK: 33}
	phoneOnly = apkPhone{Abis: []string{"arm64-v8a"}, SDK: 36}
)

func TestApkPhoneClass(t *testing.T) {
	if phone64.class() != "arm64" || phone32.class() != "arm" || phoneOnly.class() != "arm64" {
		t.Fatal("class")
	}
	if !phone64.runs32() || phoneOnly.runs32() {
		t.Fatal("runs32")
	}
}

// The Facebook case of 18/12/2026: the newest version code was the 32-bit build and it went to every
// phone. A 64-bit phone only takes a 32-bit-only copy when the app has no other (Twitch).
func TestDirFits(t *testing.T) {
	root := t.TempDir()
	only32, only64, both, plain := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c"), filepath.Join(root, "d")
	cachedApp(t, only32, "armeabi-v7a")
	cachedApp(t, only64, "arm64-v8a")
	cachedApp(t, both, "arm64-v8a", "armeabi-v7a")
	cachedApp(t, plain)
	for _, c := range []struct {
		dir     string
		phone   apkPhone
		allow32 bool
		want    bool
	}{
		{only32, phone64, false, false},
		{only32, phone64, true, true},
		{only32, phoneOnly, true, false}, // a phone that runs no 32-bit code at all
		{only32, phone32, false, true},
		{only64, phone64, false, true},
		{only64, phone32, false, false},
		{both, phone64, false, true},
		{both, phone32, false, true},
		{plain, phone64, false, true}, // no native code: runs anywhere
		{plain, phone32, false, true},
		{only64, apkPhone{Abis: phone64.Abis, SDK: 23}, false, false}, // the app asks for a newer Android
		{only64, apkPhone{Abis: phone64.Abis}, false, true},           // Android unknown: Android decides
		{filepath.Join(root, "nada"), phone64, false, false},
	} {
		if got := dirFits(c.dir, c.phone, c.allow32); got != c.want {
			t.Errorf("dirFits(%s, %v, allow32=%v) = %v, want %v", filepath.Base(c.dir), c.phone.Abis, c.allow32, got, c.want)
		}
	}
}

func TestLatestFittingSkipsWrongProcessorAndBrokenCopies(t *testing.T) {
	dir := t.TempDir()
	cachedApp(t, filepath.Join(dir, "100"), "arm64-v8a")
	cachedApp(t, filepath.Join(dir, "300"), "armeabi-v7a") // newer, but 32-bit only
	os.MkdirAll(filepath.Join(dir, "400"), 0o755)          // interrupted copy: no APK
	os.MkdirAll(filepath.Join(dir, "500"), 0o755)          // copy that stopped after a split
	os.WriteFile(filepath.Join(dir, "500", "split_config.xxhdpi.apk"), []byte("x"), 0o644)
	if v := latestFitting(dir, phone64, false); v != 100 {
		t.Fatalf("64-bit phone: expected 100, got %d", v)
	}
	if v := latestFitting(dir, phone64, true); v != 300 {
		t.Fatalf("app with no 64-bit build: expected 300, got %d", v)
	}
	if v := latestFitting(dir, phone32, false); v != 300 {
		t.Fatalf("32-bit phone: expected 300, got %d", v)
	}
	if v := latestFitting(filepath.Join(dir, "nada"), phone64, false); v != -1 {
		t.Fatalf("without a cache it should be -1, got %d", v)
	}
}

func TestDropLegacyCache(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"com.facebook.katana/708120117", "arm64/com.facebook.katana/708120039", "arm/x/1"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	dropLegacyCache(dir)
	for d, want := range map[string]bool{"com.facebook.katana": false, "arm64/com.facebook.katana/708120039": true, "arm/x/1": true} {
		if _, err := os.Stat(filepath.Join(dir, d)); (err == nil) != want {
			t.Errorf("%s: kept=%v", d, err == nil)
		}
	}
}

func TestCleanupListsIncludeProfile(t *testing.T) {
	prof := &Profile{Apps: []ProfileApp{
		{Package: "com.instagram.android", ClearDataEachSession: true},
		{Package: "com.dedicado.app", ClearDataEachSession: false},
	}}
	keep, clear := cleanupLists(&Baseline{Packages: []string{"com.fabricante.app"}}, prof)
	for _, p := range []string{"com.fabricante.app", "com.instagram.android", "com.dedicado.app"} {
		if !keep[p] {
			t.Errorf("%s should be kept", p)
		}
	}
	if !slices.Contains(clear, "com.instagram.android") || !slices.Contains(clear, "com.android.chrome") {
		t.Errorf("should clear Instagram and Chrome: %v", clear)
	}
	if slices.Contains(clear, "com.dedicado.app") {
		t.Error("an app with clearDataEachSession=false must not have its data wiped")
	}
}
