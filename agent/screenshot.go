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

// Captura da tela da sessão (para a API e o servidor MCP: um agente de IA não fala WebRTC e
// precisa enxergar o celular). Só a tela virtual do scrcpy, que existe na sessão: a física, do
// dono do celular, nunca. O screencap usa o id do SurfaceFlinger, não o id lógico da tela.

var sfScrcpyRe = regexp.MustCompile(`(?m)^Display (\d+) \(Virtual display\): displayName="scrcpy"`)

// Screenshot devolve a tela da sessão em JPEG (cabe numa mensagem do WebSocket da plataforma).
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
	if virtual, display := st.Display(); !virtual || display <= 0 {
		return nil, 0, 0, errors.New("a tela da sessão ainda não abriu")
	}
	out, err := r.adb.Shell(ctx, serial, "dumpsys SurfaceFlinger --display-id", 10*time.Second)
	if err != nil {
		return nil, 0, 0, err
	}
	ids := sfScrcpyRe.FindAllStringSubmatch(out, -1)
	if len(ids) != 1 {
		return nil, 0, 0, errors.New("não achei a tela da sessão para capturar")
	}
	raw, err := r.adb.Run(ctx, serial, 20*time.Second, "exec-out", "screencap", "-d", ids[0][1], "-p")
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
