package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
)

// Arquivos pelo WebRTC: um DataChannel por arquivo, aberto pelo navegador de quem aluga. Vai
// pelo mesmo caminho do vídeo (direto ou relay), sem passar pela plataforma.
//
//   file-up:   navegador → {"name","size","type"} (texto), pedaços binários, {"done":true}
//              agente    → {"ok":true,"file":FileInfo} ou {"error":"..."}
//   file-down: navegador → {"collection","id"} (texto)
//              agente    → {"name","size","type"}, pedaços binários, {"done":true} (ou {"error"})

const (
	fileChunk      = 16 << 10 // tamanho seguro de mensagem SCTP entre navegadores
	fileBufferHigh = 4 << 20  // acima disso espera o navegador consumir
	fileBufferLow  = 1 << 20
)

func (r *RTC) fileChannel(c *webrtc.DataChannel, serial, sessionID string) {
	switch c.Label() {
	case "file-up":
		r.fileUpload(c, serial, sessionID)
	case "file-down":
		r.fileDownload(c, serial, sessionID)
	}
}

func sendJSON(c *webrtc.DataChannel, v any) {
	b, _ := json.Marshal(v)
	c.SendText(string(b))
}

func (r *RTC) fileUpload(c *webrtc.DataChannel, serial, sessionID string) {
	const (
		waitHeader = iota
		receiving
		finished
	)
	var (
		mu     sync.Mutex
		state  = waitHeader
		pw     *io.PipeWriter
		result = make(chan error, 1)
		file   FileInfo
	)
	c.OnMessage(func(m webrtc.DataChannelMessage) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case state == waitHeader && m.IsString:
			var h struct {
				Name string `json:"name"`
				Size int64  `json:"size"`
				Type string `json:"type"`
			}
			if json.Unmarshal(m.Data, &h) != nil || h.Size < 0 {
				state = finished
				sendJSON(c, map[string]string{"error": "cabeçalho do arquivo inválido"})
				go c.Close()
				return
			}
			pr, w := io.Pipe()
			pw, state = w, receiving
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
				defer cancel()
				f, err := r.api.reg.UploadFile(ctx, serial, sessionID, h.Name, h.Type, h.Size, pr)
				pr.CloseWithError(err) // se falhou no meio, as próximas escritas voltam com erro
				file = f
				result <- err
			}()
		case state == receiving && !m.IsString:
			// só este canal espera enquanto o adb grava: controle de fluxo natural. Erro aqui é
			// o envio que já falhou; o motivo sai no fim, pelo result.
			pw.Write(m.Data)
		case state == receiving && m.IsString: // {"done":true}
			state = finished
			pw.Close()
			go func() {
				if err := <-result; err != nil {
					log.Printf("%s: envio de arquivo: %v", serial, err)
					sendJSON(c, map[string]string{"error": err.Error()})
				} else {
					sendJSON(c, map[string]any{"ok": true, "file": file})
				}
				time.Sleep(500 * time.Millisecond) // deixa a resposta sair antes de fechar
				c.Close()
			}()
		}
	})
	c.OnClose(func() {
		mu.Lock()
		defer mu.Unlock()
		if state == receiving {
			state = finished
			pw.CloseWithError(io.ErrUnexpectedEOF) // aba fechou no meio: o arquivo parcial é apagado
		}
	})
}

func (r *RTC) fileDownload(c *webrtc.DataChannel, serial, sessionID string) {
	low := make(chan struct{}, 1)
	c.SetBufferedAmountLowThreshold(fileBufferLow)
	c.OnBufferedAmountLow(func() {
		select {
		case low <- struct{}{}:
		default:
		}
	})
	c.OnMessage(func(m webrtc.DataChannelMessage) {
		var q struct {
			Collection string `json:"collection"`
			ID         int64  `json:"id"`
		}
		if !m.IsString || json.Unmarshal(m.Data, &q) != nil {
			return
		}
		go func() {
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()
			f, rc, err := r.api.reg.OpenFile(ctx, serial, sessionID, q.Collection, q.ID)
			if err != nil {
				sendJSON(c, map[string]string{"error": err.Error()})
				return
			}
			defer rc.Close()
			sendJSON(c, map[string]any{"name": f.Name, "size": f.Size, "type": f.Mime})
			buf := make([]byte, fileChunk)
			for {
				n, err := io.ReadFull(rc, buf)
				if n > 0 {
					for c.BufferedAmount() > fileBufferHigh {
						select {
						case <-low:
						case <-time.After(5 * time.Second):
						case <-ctx.Done():
							return
						}
					}
					if c.Send(buf[:n]) != nil {
						return
					}
				}
				if err != nil {
					break
				}
			}
			sendJSON(c, map[string]bool{"done": true})
			for c.BufferedAmount() > 0 && ctx.Err() == nil { // fecha só depois de tudo sair
				time.Sleep(100 * time.Millisecond)
			}
		}()
	})
}
