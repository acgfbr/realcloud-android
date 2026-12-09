package main

import (
	"context"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
)

// Contador de banda por sessão. Separa por onde o tráfego passou, porque o custo é de quem paga:
//   - Direct: WebRTC direto entre o host e quem aluga (sai da internet do host; custo zero para nós)
//   - Relay:  WebRTC pelo relay TURN (egress do relay: custo da Real Cloud, vai para o backoffice)
//   - Local:  WebSocket do painel local (rede de casa)
//
// Bytes enviados + recebidos. No relay, o que o agente manda por ele é o que o relay manda para
// o navegador (e vice-versa), então a soma é o egress do relay atribuível à sessão.

const trafficEvery = 5 * time.Second

type Traffic struct {
	Direct uint64 `json:"direct"`
	Relay  uint64 `json:"relay"`
	Local  uint64 `json:"local"`
}

// AddTraffic soma bytes à sessão aberta (ignora se a sessão já é outra ou acabou).
func (r *Registry) AddTraffic(serial, sessionID string, t Traffic) {
	if t == (Traffic{}) || sessionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if d, ok := r.devices[serial]; ok && d.Session != nil && d.Session.ID == sessionID {
		d.Session.Traffic.Direct += t.Direct
		d.Session.Traffic.Relay += t.Relay
		d.Session.Traffic.Local += t.Local
	}
}

// localMeter acumula os bytes do WebSocket e repassa à sessão a cada poucos segundos (o vídeo
// manda dezenas de mensagens por segundo; não vale travar o registro a cada uma).
type localMeter struct {
	reg             *Registry
	serial, session string
	mu              sync.Mutex
	n               uint64
	last            time.Time
}

func (m *localMeter) add(n int) {
	if m == nil || n <= 0 {
		return
	}
	m.mu.Lock()
	m.n += uint64(n)
	flush := time.Since(m.last) >= trafficEvery
	var v uint64
	if flush {
		v, m.n, m.last = m.n, 0, time.Now()
	}
	m.mu.Unlock()
	if flush {
		m.reg.AddTraffic(m.serial, m.session, Traffic{Local: v})
	}
}

func (m *localMeter) close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	v := m.n
	m.n = 0
	m.mu.Unlock()
	m.reg.AddTraffic(m.serial, m.session, Traffic{Local: v})
}

// rtcMeter lê as estatísticas do Pion: bytes de cada par de candidatos ICE, classificando como
// relay quando um dos lados é candidato "relay" (o navegador conectou pelo TURN).
type rtcMeter struct {
	pc              *webrtc.PeerConnection
	serial, session string
	mu              sync.Mutex
	seen            map[string]uint64 // par → bytes já contados
}

func newRTCMeter(pc *webrtc.PeerConnection, serial, session string) *rtcMeter {
	return &rtcMeter{pc: pc, serial: serial, session: session, seen: map[string]uint64{}}
}

// sample devolve o que passou desde a última leitura.
func (m *rtcMeter) sample() (t Traffic, path string) {
	rep := m.pc.GetStats()
	types := map[string]webrtc.ICECandidateType{}
	for _, s := range rep {
		if c, ok := s.(webrtc.ICECandidateStats); ok {
			types[c.ID] = c.CandidateType
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range rep {
		p, ok := s.(webrtc.ICECandidatePairStats)
		if !ok {
			continue
		}
		total := p.BytesSent + p.BytesReceived
		delta := total - m.seen[p.ID]
		if total < m.seen[p.ID] {
			delta = total // contador recomeçou (par substituído)
		}
		m.seen[p.ID] = total
		relay := types[p.LocalCandidateID] == webrtc.ICECandidateTypeRelay || types[p.RemoteCandidateID] == webrtc.ICECandidateTypeRelay
		if relay {
			t.Relay += delta
		} else {
			t.Direct += delta
		}
		if p.Nominated && p.State == webrtc.StatsICECandidatePairStateSucceeded {
			path = "direct"
			if relay {
				path = "relay"
			}
		}
	}
	return t, path
}

// run conta até ctx acabar; flush final no fim.
func (m *rtcMeter) run(ctx context.Context, reg *Registry) {
	tick := time.NewTicker(trafficEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.flush(reg)
		}
	}
}

func (m *rtcMeter) flush(reg *Registry) {
	t, path := m.sample()
	reg.AddTraffic(m.serial, m.session, t)
	if path == "" {
		return
	}
	changed := false
	reg.with(m.serial, func(d *Device) {
		if d.Session != nil && d.Session.ID == m.session && d.Session.Path != path {
			d.Session.Path, changed = path, true
		}
	})
	if changed {
		reg.store.Audit("webrtc_path", m.serial, map[string]any{"session": m.session, "path": path})
	}
}
