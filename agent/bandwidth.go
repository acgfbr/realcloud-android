package main

import (
	"context"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
)

// Per-session bandwidth counter. Splits by where the traffic went, because the cost depends on who pays:
//   - Direct: direct WebRTC between the host and the renter (leaves via the host's internet; zero cost for us)
//   - Relay:  WebRTC via the TURN relay (relay egress: Real Cloud's cost, goes to the backoffice)
//   - Local:  local dashboard WebSocket (home network)
//
// Bytes sent + received. On the relay, what the agent sends through it is what the relay sends to
// the browser (and vice versa), so the sum is the relay egress attributable to the session.

const trafficEvery = 5 * time.Second

type Traffic struct {
	Direct uint64 `json:"direct"`
	Relay  uint64 `json:"relay"`
	Local  uint64 `json:"local"`
}

// AddTraffic adds bytes to the open session (ignored if the session is already another one or has ended).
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

// localMeter accumulates the WebSocket bytes and hands them to the session every few seconds (the video
// sends dozens of messages per second; not worth locking the record for each one).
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

// rtcMeter reads Pion's stats: bytes of each ICE candidate pair, classifying as
// relay when one of the sides is a "relay" candidate (the browser connected via TURN).
type rtcMeter struct {
	pc              *webrtc.PeerConnection
	serial, session string
	mu              sync.Mutex
	seen            map[string]uint64 // pair → bytes already counted
}

func newRTCMeter(pc *webrtc.PeerConnection, serial, session string) *rtcMeter {
	return &rtcMeter{pc: pc, serial: serial, session: session, seen: map[string]uint64{}}
}

// sample returns what went through since the last read.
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
			delta = total // counter restarted (pair replaced)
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

// run counts until ctx is done; final flush at the end.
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
