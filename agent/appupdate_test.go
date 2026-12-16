package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOutdatedPlaceholdersFirst(t *testing.T) {
	have := parsePackageVersions("package:com.a versionCode:10\npackage:com.b versionCode:1\r\npackage:com.c versionCode:30\npackage:com.d versionCode:5,5\njunk\n")
	if have["com.a"] != 10 || have["com.b"] != 1 || have["com.d"] != 5 || len(have) != 4 {
		t.Fatalf("parsed %v", have)
	}
	latest := map[string]int64{"com.a": 11, "com.b": 20, "com.c": 30, "com.missing": 9}
	apps := []ProfileApp{{Package: "com.a"}, {Package: "com.b"}, {Package: "com.c"}, {Package: "com.d"}, {Package: "com.missing"}}
	got := outdated(apps, have, func(p string) int64 { return latest[p] })
	// com.c is current, com.d has no known version, com.missing is not installed
	if len(got) != 2 || got[0].Package != "com.b" || got[1].Package != "com.a" {
		t.Fatalf("got %v", got)
	}
}

func TestInstallFailureWaits(t *testing.T) {
	p := NewProvisioner(nil, &Profile{}, t.TempDir())
	msg := p.noteFailure("s/a", "Pinterest", errors.New("adb x: Failure [INSTALL_FAILED_NO_MATCHING_ABIS: Failed to extract native libraries, res=-113]"), time.Minute)
	if f := p.failed["s/a"]; f.wait != appNeverFitsRetry || !p.waiting("s/a") || msg != "Pinterest: este celular só roda apps de 64 bits e este app só tem versão de 32 bits" {
		t.Fatalf("%+v %q", f, msg)
	}
	p.noteFailure("s/b", "X", errors.New("other"), time.Minute)
	if p.failed["s/b"].wait != time.Minute {
		t.Fatal("an ordinary failure keeps the short wait")
	}
	p.noteFailure("s/a", "Pinterest", nil, time.Minute)
	if p.waiting("s/a") {
		t.Fatal("success forgets the failure")
	}
}

func TestPruneCacheKeepsTwo(t *testing.T) {
	dir := t.TempDir()
	for _, v := range []string{"9", "10", "11", "12.partial"} {
		os.MkdirAll(filepath.Join(dir, v), 0o755)
	}
	pruneCache(dir)
	for v, want := range map[string]bool{"9": false, "10": true, "11": true, "12.partial": true} {
		if _, err := os.Stat(filepath.Join(dir, v)); (err == nil) != want {
			t.Errorf("%s: kept=%v", v, err == nil)
		}
	}
}
