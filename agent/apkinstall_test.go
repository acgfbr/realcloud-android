package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func TestReadApkMetaHostApk(t *testing.T) {
	// the phone app embedded in the agent (hostapk): known package
	m, err := readApkMeta(filepath.Join("hostapk", "real-cloud-host.apk"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Package != splashPkg {
		t.Fatalf("package %q, expected %q", m.Package, splashPkg)
	}
	if m.VersionCode <= 0 {
		t.Fatalf("versionCode %d", m.VersionCode)
	}
}

func TestReadApkMetaInvalid(t *testing.T) {
	dir := t.TempDir()
	// not a zip
	bad := filepath.Join(dir, "bad.apk")
	os.WriteFile(bad, []byte("not a zip"), 0o644)
	if _, err := readApkMeta(bad); err == nil {
		t.Fatal("accepted a file that is not a zip")
	}
	// zip without a manifest
	noman := filepath.Join(dir, "noman.apk")
	f, _ := os.Create(noman)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("classes.dex")
	w.Write([]byte("dex"))
	zw.Close()
	f.Close()
	if _, err := readApkMeta(noman); err == nil {
		t.Fatal("accepted a zip without AndroidManifest.xml")
	}
	// text manifest (not compiled)
	txt := filepath.Join(dir, "txt.apk")
	f, _ = os.Create(txt)
	zw = zip.NewWriter(f)
	w, _ = zw.Create("AndroidManifest.xml")
	w.Write([]byte(`<manifest package="com.evil"/>`))
	zw.Close()
	f.Close()
	if _, err := readApkMeta(txt); err == nil {
		t.Fatal("accepted a text manifest")
	}
}

func TestApkDenied(t *testing.T) {
	deny := []string{"com.nordvpn.android", "com.teamviewer.", "com.nu."}
	cases := map[string]bool{
		"cloud.real.host":                    true, // our own app
		"com.android.settings":               true, // neverAllowed
		"com.google.android.gms":             true,
		"com.nordvpn.android":                true, // exact
		"com.nordvpn.android.extra":          false,
		"com.teamviewer.quicksupport.market": true, // prefix
		"com.teamviewerx":                    false,
		"com.nu.production":                  true,
		"com.example.myapp":                  false,
		"android":                            true,
	}
	for pkg, want := range cases {
		if got := apkDenied(pkg, deny); got != want {
			t.Errorf("apkDenied(%q) = %v, expected %v", pkg, got, want)
		}
	}
}

func TestListedFor(t *testing.T) {
	out := "package:com.foo.bar\npackage:com.foo\n"
	if !listedFor(out, "com.foo") || !listedFor(out, "com.foo.bar") || listedFor(out, "com.fo") {
		t.Fatal("listedFor must compare the whole line")
	}
}

func TestSessionAppList(t *testing.T) {
	p := &HostPolicy{AllowedApps: []string{"com.instagram.android"}}
	apps := sessionAppList(p, []string{"com.example.mine", "com.instagram.android"})
	if len(apps) != 2 || apps[1].Package != "com.example.mine" {
		t.Fatalf("picker list: %+v", apps)
	}
}
