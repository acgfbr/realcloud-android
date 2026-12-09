package main

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// O instalador baixa o adb quando o host não tem (Fase 2): o platform-tools oficial do Google,
// pelo endereço fixo de "última versão" (HTTPS do dl.google.com; o Google não publica hash para
// esse endereço). Só o binário do adb (no Windows, com as DLLs dele) sai do zip, para
// <pasta do agente>/platform-tools/.

const adbMaxZip = 64 << 20

func platformToolsURL(goos string) (string, error) {
	switch goos {
	case "darwin", "linux", "windows":
		return "https://dl.google.com/android/repository/platform-tools-latest-" + goos + ".zip", nil
	}
	return "", fmt.Errorf("platform-tools não existe para %s", goos)
}

func adbName(goos string) string {
	if goos == "windows" {
		return "adb.exe"
	}
	return "adb"
}

// fetchADB baixa e extrai o adb em dir/platform-tools; devolve o caminho do binário.
func fetchADB(ctx context.Context, dir string) (string, error) {
	url, err := platformToolsURL(runtime.GOOS)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	req.Header.Set("User-Agent", "realagent-installer")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("baixar o platform-tools: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("baixar o platform-tools: HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, adbMaxZip+1))
	if err != nil {
		return "", err
	}
	if len(body) > adbMaxZip {
		return "", fmt.Errorf("platform-tools maior que o esperado")
	}
	return extractADB(body, dir, runtime.GOOS)
}

// adbFiles: o que sai do zip. No Windows o adb.exe precisa das duas DLLs do WinUSB ao lado.
func adbFiles(goos string) []string {
	if goos == "windows" {
		return []string{"adb.exe", "AdbWinApi.dll", "AdbWinUsbApi.dll"}
	}
	return []string{"adb"}
}

// extractADB tira só o adb (e, no Windows, as DLLs dele) do zip (nome exato: nada de caminho com "..").
func extractADB(zipBytes []byte, dir, goos string) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return "", fmt.Errorf("zip do platform-tools: %w", err)
	}
	byName := map[string]*zip.File{}
	for _, f := range zr.File {
		byName[f.Name] = f
	}
	for _, name := range adbFiles(goos) {
		f := byName["platform-tools/"+name]
		if f == nil {
			return "", fmt.Errorf("%s não está no zip do platform-tools", name)
		}
		if err := extractOne(f, filepath.Join(dir, "platform-tools", name)); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, "platform-tools", adbName(goos)), nil
}

func extractOne(f *zip.File, dst string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(rc, adbMaxZip)); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
