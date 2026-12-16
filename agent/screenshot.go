package main

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"image/png"
	"regexp"
	"time"
)

// Session screen capture (for the API and the MCP server: an AI agent does not speak WebRTC and
// needs to see the phone). Only scrcpy's virtual display, which exists during the session: never the
// physical one, belonging to the phone's owner. screencap uses the SurfaceFlinger id, not the logical display id.

var sfScrcpyRe = regexp.MustCompile(`(?m)^Display (\d+) \(Virtual display\): displayName="scrcpy"`)

// sfScrcpyAltRe: Android 13 on Samsung (M62) leaves virtual displays out of --display-id; --displays
// lists them as `Display <id> (virtual, "scrcpy")`.
var sfScrcpyAltRe = regexp.MustCompile(`(?m)^Display (\d+) \(virtual, "scrcpy"\)`)

// Screenshot returns the session screen as JPEG (fits in one platform WebSocket message).
func (r *Registry) Screenshot(ctx context.Context, serial, sessionID string) ([]byte, int, int, error) {
	if _, err := r.sessionProfile(serial, sessionID); err != nil {
		return nil, 0, 0, err
	}
	var st *Stream
	if r.streams != nil {
		st = r.streams.Get(serial)
	}
	if st == nil {
		return nil, 0, 0, errors.New("o vídeo da sessão não está rodando")
	}
	display, ok := st.SessionScreen()
	if !ok {
		return nil, 0, 0, errors.New("a tela da sessão ainda não abriu")
	}
	capArgs := []string{"exec-out", "screencap", "-p"} // dedicated phone: the main display is the session
	if display > 0 {
		out, err := r.adb.Shell(ctx, serial, "dumpsys SurfaceFlinger --display-id", 10*time.Second)
		if err != nil {
			return nil, 0, 0, err
		}
		ids := sfScrcpyRe.FindAllStringSubmatch(out, -1)
		if len(ids) == 0 {
			if alt, err := r.adb.Shell(ctx, serial, "dumpsys SurfaceFlinger --displays", 10*time.Second); err == nil {
				ids = uniqueIDs(sfScrcpyAltRe.FindAllStringSubmatch(alt, -1)) // the same display can be listed twice
			}
		}
		if len(ids) != 1 {
			return nil, 0, 0, errors.New("não achei a tela da sessão para capturar")
		}
		capArgs = []string{"exec-out", "screencap", "-d", ids[0][1], "-p"}
	}
	raw, err := r.adb.Run(ctx, serial, 20*time.Second, capArgs...)
	if err != nil {
		return nil, 0, 0, err
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, 0, 0, errors.New("captura inválida")
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		return nil, 0, 0, err
	}
	b := img.Bounds()
	return buf.Bytes(), b.Dx(), b.Dy(), nil
}

// uniqueIDs drops repeated matches of the same display id.
func uniqueIDs(m [][]string) [][]string {
	var out [][]string
	seen := map[string]bool{}
	for _, x := range m {
		if !seen[x[1]] {
			seen[x[1]] = true
			out = append(out, x)
		}
	}
	return out
}
