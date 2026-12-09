package main

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestExtractADB(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"platform-tools/adb":        "ADB",
		"platform-tools/fastboot":   "FB",
		"platform-tools/../evil":    "X",
		"../platform-tools/adb.bad": "X",
	} {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	dir := t.TempDir()
	got, err := extractADB(buf.Bytes(), dir, "darwin")
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(dir, "platform-tools", "adb") {
		t.Errorf("caminho %s", got)
	}
	b, _ := os.ReadFile(got)
	if string(b) != "ADB" {
		t.Errorf("conteúdo %q", b)
	}
	if st, _ := os.Stat(got); st.Mode()&0o100 == 0 {
		t.Error("adb sem permissão de execução")
	}
	// só o adb sai do zip
	entries, _ := os.ReadDir(filepath.Join(dir, "platform-tools"))
	if len(entries) != 1 {
		t.Errorf("extraiu %d arquivos", len(entries))
	}
	if _, err := os.Stat(filepath.Join(dir, "evil")); err == nil {
		t.Error("extraiu fora da pasta")
	}
	if _, err := extractADB(buf.Bytes(), dir, "windows"); err == nil {
		t.Error("zip sem adb.exe deveria dar erro")
	}

	// Windows: o adb.exe só roda com as DLLs do WinUSB ao lado
	buf.Reset()
	zw = zip.NewWriter(&buf)
	for _, name := range []string{"platform-tools/adb.exe", "platform-tools/AdbWinApi.dll", "platform-tools/AdbWinUsbApi.dll", "platform-tools/fastboot.exe"} {
		w, _ := zw.Create(name)
		w.Write([]byte(name))
	}
	zw.Close()
	wdir := t.TempDir()
	got, err = extractADB(buf.Bytes(), wdir, "windows")
	if err != nil || got != filepath.Join(wdir, "platform-tools", "adb.exe") {
		t.Fatalf("windows: %s %v", got, err)
	}
	entries, _ = os.ReadDir(filepath.Join(wdir, "platform-tools"))
	if len(entries) != 3 {
		t.Errorf("windows: extraiu %d arquivos, queria adb.exe + 2 DLLs", len(entries))
	}
}

// baixa de verdade do Google (só com REALCLOUD_LIVE=1): o adb extraído roda
func TestFetchADBLive(t *testing.T) {
	if os.Getenv("REALCLOUD_LIVE") == "" {
		t.Skip("REALCLOUD_LIVE=1 para baixar o platform-tools")
	}
	adb, err := fetchADB(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(adb, "version").CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	t.Logf("%s", bytes.SplitN(out, []byte("\n"), 2)[0])
}
