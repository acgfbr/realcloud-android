package main

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"
)

// scrcpy-server da Real Cloud embutido no agente: o oficial com o bitrate do vídeo ajustável com o
// encoder rodando (android/scrcpy-server: realcloud.patch + build.sh). Não depende mais do scrcpy
// do Homebrew; -scrcpy-server ainda permite apontar para outro (com a mesma versão).

//go:embed scrcpyserver/scrcpy-server
var scrcpyServerJar []byte

//go:embed scrcpyserver/VERSION
var scrcpyVersionRaw string

// scrcpyVersion: o servidor só aceita cliente da mesma versão.
var scrcpyVersion = strings.TrimSpace(scrcpyVersionRaw)

// scrcpyServerFile grava o servidor embutido no diretório de estado (uma vez por versão).
func scrcpyServerFile(stateDir string) (string, error) {
	p := filepath.Join(stateDir, "scrcpy-server-"+scrcpyVersion)
	if st, err := os.Stat(p); err == nil && st.Size() == int64(len(scrcpyServerJar)) {
		return p, nil
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, scrcpyServerJar, 0o644); err != nil {
		return "", err
	}
	return p, os.Rename(tmp, p)
}
