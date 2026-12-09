package main

import "testing"

func TestSafeNameStripsShellAndPaths(t *testing.T) {
	cases := map[string]string{
		"../../etc/passwd":         "passwd",
		`C:\fotos\férias 2026.jpg`: "férias 2026.jpg",
		"a'; rm -rf /; echo '.png": "echo .png",
		"$(reboot).mp4":            "(reboot).mp4",
		"...":                      "arquivo",
		"":                         "arquivo",
	}
	for in, want := range cases {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, esperado %q", in, got, want)
		}
	}
}

func TestFileDest(t *testing.T) {
	for mime, want := range map[string]string{"image/jpeg": "images", "video/mp4": "video", "application/pdf": "downloads", "text/plain": "downloads"} {
		if c, _ := fileDest(mime); c != want {
			t.Errorf("%s foi para %s, esperado %s", mime, c, want)
		}
	}
}

func TestFilesNeedTheSessionProfile(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "a", 30)
	s, err := r.Reserve("a", "ana")
	if err != nil {
		t.Fatal(err)
	}
	// sessão sem perfil de trabalho: nunca mexe no usuário 0 (o do host)
	if _, err := r.sessionProfile("a", s.ID); err != ErrNoProfile {
		t.Fatalf("sem perfil deveria dar ErrNoProfile, deu %v", err)
	}
	if _, err := r.sessionProfile("a", "outra"); err != ErrNoSession {
		t.Fatalf("sessão errada deveria dar ErrNoSession, deu %v", err)
	}
	r.with("a", func(d *Device) { d.profileUser = 24 })
	if u, err := r.sessionProfile("a", s.ID); err != nil || u != 24 {
		t.Fatalf("perfil da sessão = %d, %v", u, err)
	}
}

func TestProviderErrorDetection(t *testing.T) {
	out := []byte("Error while accessing provider:media\njava.io.FileNotFoundException: open failed: ENOENT\n\tat android...")
	if !providerError(out) || providerError([]byte("\x89PNG\r\n")) {
		t.Fatal("detecção do erro do content errada")
	}
	if got := firstLines(out, 2); got != "Error while accessing provider:media · java.io.FileNotFoundException: open failed: ENOENT" {
		t.Fatalf("firstLines = %q", got)
	}
}
