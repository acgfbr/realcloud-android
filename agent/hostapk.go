package main

import (
	_ "embed"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Phone app (android/host-splash) embedded in the agent (P0.8): updating the agent updates the app
// on all of the host's phones, with nothing to download separately. The APK is signed with Real
// Cloud's production key (rotated from the debug key, APK Signature Scheme v3), built by
// android/host-splash/build.sh, which also writes the version.

//go:embed hostapk/real-cloud-host.apk
var hostAPK []byte

//go:embed hostapk/VERSION
var hostAPKVersionRaw string

// hostAPKVersion: versionCode of the embedded app; a phone with a lower version gets the update.
var hostAPKVersion = func() int {
	v, err := strconv.Atoi(strings.TrimSpace(hostAPKVersionRaw))
	if err != nil || v <= 0 {
		panic("hostapk/VERSION inválido: rode android/host-splash/build.sh")
	}
	return v
}()

// hostAPKFile writes the embedded APK to the state directory (once per version) for adb install.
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
