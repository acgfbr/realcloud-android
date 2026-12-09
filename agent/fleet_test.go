package main

import (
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

func TestLatestCachedVersionIgnoresEmptyDirs(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "100"), 0o755)
	os.WriteFile(filepath.Join(dir, "100", "base.apk"), []byte("x"), 0o644)
	os.MkdirAll(filepath.Join(dir, "200"), 0o755) // interrupted copy: no APK
	if v := latestCachedVersion(dir); v != 100 {
		t.Fatalf("expected 100 (200 is empty), got %d", v)
	}
}

func TestLatestCachedVersionIgnoresSplitsWithoutBase(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "100"), 0o755)
	os.WriteFile(filepath.Join(dir, "100", "base.apk"), []byte("x"), 0o644)
	os.MkdirAll(filepath.Join(dir, "300"), 0o755) // copy that stopped after a split
	os.WriteFile(filepath.Join(dir, "300", "split_config.xxhdpi.apk"), []byte("x"), 0o644)
	if v := latestCachedVersion(dir); v != 100 {
		t.Fatalf("expected 100 (300 has no base.apk), got %d", v)
	}
	if v := latestCachedVersion(filepath.Join(dir, "nada")); v != -1 {
		t.Fatalf("without a cache it should be -1, got %d", v)
	}
}

// profile apps are never uninstalled by the cleanup, even outside the baseline,
// and those marked with clearDataEachSession have their data wiped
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
