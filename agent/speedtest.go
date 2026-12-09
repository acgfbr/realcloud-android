package main

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Teste de velocidade de envio do host (Fase 2): cada sessão manda ~2 Mbps de vídeo, então o
// envio da internet do host limita quantos celulares dá para alugar ao mesmo tempo. O agente manda
// 8 MB à plataforma ao subir e a cada 12 h e informa junto com o alcance (Reach).

const (
	speedTestBytes = 8 << 20
	speedTestEvery = 12 * time.Hour
)

type speedResult struct {
	mu   sync.Mutex
	mbps float64
	at   int64
}

func (s *speedResult) get() (float64, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mbps, s.at
}

// speedTestURL: https://…/v1/agent/speedtest a partir do endereço WebSocket da plataforma.
func speedTestURL(wsURL string) string {
	u := strings.Replace(strings.Replace(wsURL, "wss://", "https://", 1), "ws://", "http://", 1)
	if i := strings.Index(u, "/v1/"); i >= 0 {
		u = u[:i]
	}
	return u + "/v1/agent/speedtest"
}

func (p *Platform) speedTest() (float64, error) {
	body := make([]byte, speedTestBytes)
	rand.Read(body) // aleatório: nada comprime no caminho
	req, err := http.NewRequest("POST", speedTestURL(p.url), bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", "realagent/"+agentVersion)
	t0 := time.Now()
	res, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		return 0, err
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return 0, fmt.Errorf("plataforma respondeu %d", res.StatusCode)
	}
	return float64(speedTestBytes*8) / time.Since(t0).Seconds() / 1e6, nil
}

// runSpeedTests mede ao subir (depois de 90 s, para não disputar com a primeira sessão) e a cada 12 h.
func (p *Platform) runSpeedTests() {
	time.Sleep(90 * time.Second)
	for {
		mbps, err := p.speedTest()
		if err != nil {
			log.Printf("teste de envio: %v", err)
		} else {
			p.speed.mu.Lock()
			p.speed.mbps, p.speed.at = mbps, time.Now().UnixMilli()
			p.speed.mu.Unlock()
			log.Printf("teste de envio: %.1f Mbps (~%d celulares a 2 Mbps ao mesmo tempo)", mbps, int(mbps/2.5))
		}
		time.Sleep(speedTestEvery)
	}
}
