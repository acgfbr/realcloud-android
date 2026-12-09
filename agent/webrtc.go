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

// Vídeo direto (P0.6): o H.264 e o Opus do scrcpy vão do agente para o navegador por WebRTC, sem
// passar pela plataforma e sem recodificar. Controle (toque, tecla, texto, app) pelo DataChannel,
// com as mesmas regras do WebSocket (API.controlMsg).
//
// Sem TURN pago: o host atende numa porta UDP e numa TCP fixas (-webrtc-port), com candidatos IPv4,
// IPv6 e o endereço público descoberto por STUN pela própria porta UDP. Quem aluga de rede que
// bloqueia UDP conecta por ICE-TCP.

var stunServers = []string{"stun:stun.cloudflare.com:3478", "stun:stun.l.google.com:19302"}

type RTC struct {
	api   *API
	webrt *webrtc.API
	port  int

	mu    sync.Mutex
	peers map[*webrtc.PeerConnection]*rtcMeter // peer → aparelho, sessão e contador de banda

	bwe *bwe // bitrate do vídeo pela banda de quem assiste (bitrate.go)
}

func NewRTC(a *API, port int) (*RTC, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}
	reg := &interceptor.Registry{}
	cfg := a.reg.cfg
	b := newBWE(bweLimits{start: cfg.BitRate, min: cfg.MinBitRate, max: cfg.MaxBitRate})
	if err := b.register(m, reg); err != nil { // antes do NACK: estimativa de banda (GCC) e transport-cc
		return nil, err
	}
	if err := webrtc.RegisterDefaultInterceptors(m, reg); err != nil { // NACK, relatórios RTCP, TWCC
		return nil, err
	}
	se := webrtc.SettingEngine{}
	udp, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
	if err != nil {
		return nil, fmt.Errorf("porta UDP %d do WebRTC: %w", port, err)
	}
	// mux universal: muitas conexões na mesma porta e o STUN (endereço público) por ela também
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

// Answer recebe a oferta SDP do navegador (com os candidatos já reunidos) e devolve a resposta
// completa. Ver o vídeo exige ser o dono da sessão (o vídeo da sessão é do locatário).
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
	// o encoder do celular manda H.264 High (A06: profile_idc=100): pede High na negociação; se o
	// navegador não oferecer, o Pion cai no H.264 que houver (os decodificadores aceitam)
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
			r.api.reg.ControllerJoined(serial, sessionID) // cobrança corre com a aba conectada
			r.api.greet(serial, sessionID, send)
			if st := r.api.streams.Get(serial); st != nil {
				st.ResetVideo() // keyframe na hora para o vídeo aparecer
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
	case <-time.After(5 * time.Second): // manda o que tiver: os candidatos locais já bastam na rede de casa
	case <-ctx.Done():
		cancel()
		return fail(ctx.Err())
	}

	meter := newRTCMeter(pc, serial, sessionID)
	r.mu.Lock()
	// o navegador só reconecta quando a conexão anterior morreu do lado dele: fecha a antiga já,
	// em vez de esperar os ~25 s do ICE, para não mandar vídeo em dobro numa rede que já engasgou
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

// rtcpLoop lê os RTCP do navegador; perda de quadro (PLI/FIR) pede um keyframe ao scrcpy.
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

// pump repassa o stream do aparelho para as trilhas WebRTC até a sessão acabar ou o peer cair.
func (r *RTC) pump(ctx context.Context, cancel context.CancelFunc, pc *webrtc.PeerConnection, serial, sessionID string, video, audio *webrtc.TrackLocalStaticSample, send func([]byte)) {
	defer func() {
		cancel()
		r.mu.Lock()
		meter := r.peers[pc]
		delete(r.peers, pc)
		r.mu.Unlock()
		if meter != nil {
			meter.flush(r.api.reg) // o que passou desde a última leitura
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
					return // sessão acabou: fecha o vídeo
				}
			case m, ok := <-sub.C:
				if !ok {
					ended = true // stream reiniciou: assina de novo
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
						continue // OpusHead: o WebRTC não precisa
					}
					audio.WriteSample(media.Sample{Data: payload, Duration: ptsDelta(&lastAudio, pts, 20*time.Millisecond)})
				case flags&1 != 0:
					config = append([]byte(nil), payload...) // SPS/PPS: vai junto do próximo keyframe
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

// ptsDelta: duração da amostra a partir do pts do scrcpy (µs), com limites para não travar o
// relógio do RTP quando a tela fica parada (o Android não manda quadro sem mudança).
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

// CloseSerial fecha os peers de um aparelho (sessão encerrada).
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

// flushSerial conta agora o tráfego pendente dos peers do aparelho (antes do session_end).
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
