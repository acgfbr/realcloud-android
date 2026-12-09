package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// Direct video (P0.6): scrcpy's H.264 and Opus go from the agent to the browser over WebRTC, without
// passing through the platform and without re-encoding. Control (tap, key, text, app) over the DataChannel,
// with the same rules as the WebSocket (API.controlMsg).
//
// No paid TURN: the host listens on a fixed UDP port and a fixed TCP port (-webrtc-port), with IPv4 and IPv6
// candidates and the public address discovered via STUN through the same UDP port. Renters on networks that
// block UDP connect via ICE-TCP.

var stunServers = []string{"stun:stun.cloudflare.com:3478", "stun:stun.l.google.com:19302"}

type RTC struct {
	api   *API
	webrt *webrtc.API
	port  int

	mu    sync.Mutex
	peers map[*webrtc.PeerConnection]*rtcMeter // peer → device, session and bandwidth counter

	bwe *bwe // video bitrate based on the viewer's bandwidth (bitrate.go)
}

func NewRTC(a *API, port int) (*RTC, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}
	reg := &interceptor.Registry{}
	cfg := a.reg.cfg
	b := newBWE(bweLimits{start: cfg.BitRate, min: cfg.MinBitRate, max: cfg.MaxBitRate})
	if err := b.register(m, reg); err != nil { // before NACK: bandwidth estimation (GCC) and transport-cc
		return nil, err
	}
	if err := webrtc.RegisterDefaultInterceptors(m, reg); err != nil { // NACK, RTCP reports, TWCC
		return nil, err
	}
	se := webrtc.SettingEngine{}
	udp, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
	if err != nil {
		return nil, fmt.Errorf("porta UDP %d do WebRTC: %w", port, err)
	}
	// universal mux: many connections on the same port, and STUN (public address) through it too
	se.SetICEUDPMux(ice.NewUniversalUDPMuxDefault(ice.UniversalUDPMuxParams{UDPConn: udp}))
	tcp, err := net.ListenTCP("tcp", &net.TCPAddr{Port: port})
	if err != nil {
		return nil, fmt.Errorf("porta TCP %d do WebRTC: %w", port, err)
	}
	se.SetICETCPMux(webrtc.NewICETCPMux(nil, tcp, 8))
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6, webrtc.NetworkTypeTCP4, webrtc.NetworkTypeTCP6})
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(reg), webrtc.WithSettingEngine(se))
	log.Printf("WebRTC na porta %d (UDP e TCP)", port)
	r := &RTC{api: a, webrt: api, port: port, peers: map[*webrtc.PeerConnection]*rtcMeter{}, bwe: b}
	b.rtc = r
	a.reg.flushTraffic = r.flushSerial
	return r, nil
}

// Answer receives the browser's SDP offer (with candidates already gathered) and returns the complete
// answer. Viewing the video requires owning the session (the session's video belongs to the renter).
func (r *RTC) Answer(ctx context.Context, serial, sessionID, offer string) (string, error) {
	d, ok := r.api.reg.Get(serial)
	if !ok {
		return "", ErrNotFound
	}
	if d.Session == nil || d.Session.ID != sessionID {
		return "", ErrNoSession
	}
	pc, err := r.webrt.NewPeerConnection(webrtc.Configuration{ICEServers: []webrtc.ICEServer{{URLs: stunServers}}})
	if err != nil {
		return "", err
	}
	fail := func(err error) (string, error) {
		pc.Close()
		return "", err
	}
	// the phone's encoder sends H.264 High (A06: profile_idc=100): ask for High in the negotiation; if the
	// browser does not offer it, Pion falls back to whatever H.264 there is (the decoders accept it)
	video, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64001f"}, "video", "realcloud")
	if err != nil {
		return fail(err)
	}
	audio, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "realcloud")
	if err != nil {
		return fail(err)
	}
	vs, err := pc.AddTrack(video)
	if err != nil {
		return fail(err)
	}
	as, err := pc.AddTrack(audio)
	if err != nil {
		return fail(err)
	}

	pctx, cancel := context.WithCancel(context.Background())
	var dcMu sync.Mutex
	var dc *webrtc.DataChannel
	send := func(b []byte) {
		dcMu.Lock()
		c := dc
		dcMu.Unlock()
		if c != nil && c.ReadyState() == webrtc.DataChannelStateOpen {
			c.SendText(string(b))
		}
	}
	pc.OnDataChannel(func(c *webrtc.DataChannel) {
		if c.Label() != "control" {
			r.fileChannel(c, serial, sessionID) // file-up / file-down (files_rtc.go)
			return
		}
		c.OnOpen(func() {
			dcMu.Lock()
			dc = c
			dcMu.Unlock()
			r.api.reg.ControllerJoined(serial, sessionID) // billing runs while the tab is connected
			r.api.greet(serial, sessionID, send)
			if st := r.api.streams.Get(serial); st != nil {
				st.ResetVideo() // immediate keyframe so the video shows up
			}
		})
		c.OnClose(func() {
			r.api.reg.ControllerLeft(serial, sessionID)
			cancel()
		})
		c.OnMessage(func(msg webrtc.DataChannelMessage) {
			r.api.controlMsg(pctx, serial, sessionID, msg.Data, send)
		})
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		log.Printf("%s: WebRTC %s", serial, s)
		if s == webrtc.PeerConnectionStateFailed || s == webrtc.PeerConnectionStateClosed {
			cancel()
		}
	})

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		cancel()
		return fail(fmt.Errorf("oferta inválida: %w", err))
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		cancel()
		return fail(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		cancel()
		return fail(err)
	}
	select {
	case <-gathered:
	case <-time.After(5 * time.Second): // send whatever there is: local candidates are enough on a home network
	case <-ctx.Done():
		cancel()
		return fail(ctx.Err())
	}

	meter := newRTCMeter(pc, serial, sessionID)
	r.mu.Lock()
	// the browser only reconnects when the previous connection died on its side: close the old one now,
	// instead of waiting ICE's ~25 s, so as not to send double video over a network that already choked
	var stale []*webrtc.PeerConnection
	for old, m := range r.peers {
		if m.serial == serial && m.session == sessionID {
			stale = append(stale, old)
		}
	}
	r.peers[pc] = meter
	r.mu.Unlock()
	for _, old := range stale {
		go old.Close()
	}
	go meter.run(pctx, r.api.reg)
	go r.bwe.follow(pctx, pc, serial)
	go r.rtcpLoop(serial, vs)
	go r.rtcpLoop(serial, as)
	go r.pump(pctx, cancel, pc, serial, sessionID, video, audio, send)
	return pc.LocalDescription().SDP, nil
}

// rtcpLoop reads the browser's RTCP; frame loss (PLI/FIR) requests a keyframe from scrcpy.
func (r *RTC) rtcpLoop(serial string, s *webrtc.RTPSender) {
	var last time.Time
	for {
		pkts, _, err := s.ReadRTCP()
		if err != nil {
			return
		}
		for _, p := range pkts {
			switch p.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				if time.Since(last) > time.Second {
					last = time.Now()
					if st := r.api.streams.Get(serial); st != nil {
						st.ResetVideo()
					}
				}
			}
		}
	}
}

// pump forwards the device stream to the WebRTC tracks until the session ends or the peer drops.
func (r *RTC) pump(ctx context.Context, cancel context.CancelFunc, pc *webrtc.PeerConnection, serial, sessionID string, video, audio *webrtc.TrackLocalStaticSample, send func([]byte)) {
	defer func() {
		cancel()
		r.mu.Lock()
		meter := r.peers[pc]
		delete(r.peers, pc)
		r.mu.Unlock()
		if meter != nil {
			meter.flush(r.api.reg) // what went through since the last reading
		}
		pc.Close()
		log.Printf("%s: WebRTC encerrado", serial)
	}()
	check := time.NewTicker(2 * time.Second)
	defer check.Stop()
	for ctx.Err() == nil {
		sub := r.api.streams.Subscribe(serial)
		var config []byte
		var lastVideo, lastAudio uint64
		ended := false
		for !ended {
			select {
			case <-ctx.Done():
				r.api.streams.Unsubscribe(serial, sub)
				return
			case <-check.C:
				if d, ok := r.api.reg.Get(serial); !ok || d.Session == nil || d.Session.ID != sessionID {
					r.api.streams.Unsubscribe(serial, sub)
					return // session ended: close the video
				}
			case m, ok := <-sub.C:
				if !ok {
					ended = true // stream restarted: subscribe again
					break
				}
				if m.Text != nil {
					send(m.Text)
					continue
				}
				if len(m.Binary) < 9 {
					continue
				}
				flags := m.Binary[0]
				pts := binary.BigEndian.Uint64(m.Binary[1:9])
				payload := m.Binary[9:]
				switch {
				case flags&wsAudio != 0:
					if flags&1 != 0 {
						continue // OpusHead: WebRTC does not need it
					}
					audio.WriteSample(media.Sample{Data: payload, Duration: ptsDelta(&lastAudio, pts, 20*time.Millisecond)})
				case flags&1 != 0:
					config = append([]byte(nil), payload...) // SPS/PPS: goes along with the next keyframe
				default:
					data := payload
					if flags&2 != 0 && config != nil {
						data = append(append([]byte(nil), config...), payload...)
					}
					video.WriteSample(media.Sample{Data: data, Duration: ptsDelta(&lastVideo, pts, 16*time.Millisecond)})
				}
			}
		}
		r.api.streams.Unsubscribe(serial, sub)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// ptsDelta: sample duration from scrcpy's pts (µs), with limits so the RTP clock does not stall
// when the screen is still (Android does not send a frame without a change).
func ptsDelta(last *uint64, pts uint64, def time.Duration) time.Duration {
	d := def
	if *last != 0 && pts > *last {
		d = time.Duration(pts-*last) * time.Microsecond
	}
	*last = pts
	if d <= 0 || d > time.Second {
		d = def
	}
	return d
}

// CloseSerial closes a device's peers (session ended).
func (r *RTC) CloseSerial(serial string) {
	r.mu.Lock()
	var list []*webrtc.PeerConnection
	for pc, m := range r.peers {
		if m.serial == serial {
			list = append(list, pc)
		}
	}
	r.mu.Unlock()
	for _, pc := range list {
		pc.Close()
	}
}

// flushSerial counts the pending traffic of the device's peers now (before session_end).
func (r *RTC) flushSerial(serial string) {
	r.mu.Lock()
	var list []*rtcMeter
	for _, m := range r.peers {
		if m.serial == serial {
			list = append(list, m)
		}
	}
	r.mu.Unlock()
	for _, m := range list {
		m.flush(r.api.reg)
	}
}

var errNoRTC = errors.New("WebRTC desligado neste agente")
