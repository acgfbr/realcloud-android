package main

import (
	_ "embed"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// App do celular (android/host-splash) embutido no agente (P0.8): atualizar o agente atualiza o
// app de todos os celulares do host, sem nada para baixar à parte. O APK é assinado com a chave
// de produção da Real Cloud (rotação a partir da de depuração, APK Signature Scheme v3), gerado
// por android/host-splash/build.sh, que também grava a versão.

//go:embed hostapk/real-cloud-host.apk
var hostAPK []byte

//go:embed hostapk/VERSION
var hostAPKVersionRaw string

// hostAPKVersion: versionCode do app embutido; celular com versão menor recebe a atualização.
var hostAPKVersion = func() int {
	v, err := strconv.Atoi(strings.TrimSpace(hostAPKVersionRaw))
	if err != nil || v <= 0 {
		panic("hostapk/VERSION inválido: rode android/host-splash/build.sh")
	}
	return v
}()

// hostAPKFile grava o APK embutido no diretório de estado (uma vez por versão) para o adb install.
func hostAPKFile(stateDir string) (string, error) {
	p := filepath.Join(stateDir, "real-cloud-host-"+strconv.Itoa(hostAPKVersion)+".apk")
	if st, err := os.Stat(p); err == nil && st.Size() == int64(len(hostAPK)) {
		return p, nil
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, hostAPK, 0o644); err != nil {
		return "", err
	}
	return p, os.Rename(tmp, p)
}
