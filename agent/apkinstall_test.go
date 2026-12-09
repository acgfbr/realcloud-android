package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func TestReadApkMetaHostApk(t *testing.T) {
	// o app do celular que vai embutido no agente (hostapk): pacote conhecido
	m, err := readApkMeta(filepath.Join("hostapk", "real-cloud-host.apk"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Package != splashPkg {
		t.Fatalf("pacote %q, esperado %q", m.Package, splashPkg)
	}
	if m.VersionCode <= 0 {
		t.Fatalf("versionCode %d", m.VersionCode)
	}
}

func TestReadApkMetaInvalid(t *testing.T) {
	dir := t.TempDir()
	// não é zip
	bad := filepath.Join(dir, "bad.apk")
	os.WriteFile(bad, []byte("not a zip"), 0o644)
	if _, err := readApkMeta(bad); err == nil {
		t.Fatal("aceitou arquivo que não é zip")
	}
	// zip sem manifesto
	noman := filepath.Join(dir, "noman.apk")
	f, _ := os.Create(noman)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("classes.dex")
	w.Write([]byte("dex"))
	zw.Close()
	f.Close()
	if _, err := readApkMeta(noman); err == nil {
		t.Fatal("aceitou zip sem AndroidManifest.xml")
	}
	// manifesto de texto (não compilado)
	txt := filepath.Join(dir, "txt.apk")
	f, _ = os.Create(txt)
	zw = zip.NewWriter(f)
	w, _ = zw.Create("AndroidManifest.xml")
	w.Write([]byte(`<manifest package="com.evil"/>`))
	zw.Close()
	f.Close()
	if _, err := readApkMeta(txt); err == nil {
		t.Fatal("aceitou manifesto em texto")
	}
}

func TestApkDenied(t *testing.T) {
	deny := []string{"com.nordvpn.android", "com.teamviewer.", "com.nu."}
	cases := map[string]bool{
		"cloud.real.host":                    true, // o nosso app
		"com.android.settings":               true, // neverAllowed
		"com.google.android.gms":             true,
		"com.nordvpn.android":                true, // exato
		"com.nordvpn.android.extra":          false,
		"com.teamviewer.quicksupport.market": true, // prefixo
		"com.teamviewerx":                    false,
		"com.nu.production":                  true,
		"com.example.myapp":                  false,
		"android":                            true,
	}
	for pkg, want := range cases {
		if got := apkDenied(pkg, deny); got != want {
			t.Errorf("apkDenied(%q) = %v, esperado %v", pkg, got, want)
		}
	}
}

func TestListedFor(t *testing.T) {
	out := "package:com.foo.bar\npackage:com.foo\n"
	if !listedFor(out, "com.foo") || !listedFor(out, "com.foo.bar") || listedFor(out, "com.fo") {
		t.Fatal("listedFor tem que comparar a linha inteira")
	}
}

func TestSessionAppList(t *testing.T) {
	p := &HostPolicy{AllowedApps: []string{"com.instagram.android"}}
	apps := sessionAppList(p, []string{"com.example.mine", "com.instagram.android"})
	if len(apps) != 2 || apps[1].Package != "com.example.mine" {
		t.Fatalf("lista do seletor: %+v", apps)
	}
}
