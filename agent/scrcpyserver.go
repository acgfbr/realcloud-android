package main

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"
)

// Real Cloud's scrcpy-server embedded in the agent: the official one with video bitrate adjustable while the
// encoder is running (android/scrcpy-server: realcloud.patch + build.sh). No longer depends on Homebrew's
// scrcpy; -scrcpy-server still allows pointing to another one (with the same version).

//go:embed scrcpyserver/scrcpy-server
var scrcpyServerJar []byte

//go:embed scrcpyserver/VERSION
var scrcpyVersionRaw string

// scrcpyVersion: the server only accepts a client of the same version.
var scrcpyVersion = strings.TrimSpace(scrcpyVersionRaw)

// scrcpyServerFile writes the embedded server to the state directory (once per version).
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
