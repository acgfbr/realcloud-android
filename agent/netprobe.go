package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
)

// Network step of the smoke test: a WebRTC client inside the agent itself plays the role of the
// renter's browser behind CGNAT (it only accepts the path through the TURN relay) and measures the
// connection and the 1st video frame. It validates the whole round trip: platform credential, relay,
// the host's WebRTC port and the session video.
//
// The relay secret never reaches the host: the platform returns a 10-minute credential
// (message ice_req → ice).

const (
	iceReqTimeout      = 10 * time.Second
	probeGatherWait    = 10 * time.Second
	probeConnectWait   = 20 * time.Second
	probeFirstFrame    = 20 * time.Second
	errProbeNoRelay    = probeError("relay indisponível")
	errProbeNoPlatform = probeError("agente sem plataforma: sem credencial do relay")
)

type probeError string

func (e probeError) Error() string { return string(e) }

// iceWaiter holds the credential requests waiting for the platform's reply.
type iceWaiter struct {
	mu      sync.Mutex
	send    func(any) error // current connection to the platform (nil = disconnected)
	waiting map[string]chan []iceServerJSON
}

type iceServerJSON struct {
	URLs       json.RawMessage `json:"urls"`
	Username   string          `json:"username"`
	Credential string          `json:"credential"`
}

func (w *iceWaiter) attach(send func(any) error) {
	w.mu.Lock()
	w.send = send
	if w.waiting == nil {
		w.waiting = map[string]chan []iceServerJSON{}
	}
	w.mu.Unlock()
}

func (w *iceWaiter) detach() {
	w.mu.Lock()
	w.send = nil
	w.mu.Unlock()
}

func (w *iceWaiter) deliver(id string, servers []iceServerJSON) {
	w.mu.Lock()
	ch := w.waiting[id]
	delete(w.waiting, id)
	w.mu.Unlock()
	if ch != nil {
		ch <- servers
	}
}

// ICEServers asks the platform for the ICE servers (STUN + relay with a short-lived credential).
func (p *Platform) ICEServers(ctx context.Context) ([]webrtc.ICEServer, error) {
	b := make([]byte, 8)
	rand.Read(b)
	id := hex.EncodeToString(b)
	ch := make(chan []iceServerJSON, 1)
	p.ice.mu.Lock()
	send := p.ice.send
	if send != nil {
		p.ice.waiting[id] = ch
	}
	p.ice.mu.Unlock()
	if send == nil {
		return nil, errProbeNoPlatform
	}
	if err := send(map[string]string{"t": "ice_req", "id": id}); err != nil {
		p.ice.deliver(id, nil)
		return nil, err
	}
	select {
	case raw := <-ch:
		var out []webrtc.ICEServer
		for _, s := range raw {
			var urls []string
			if json.Unmarshal(s.URLs, &urls) != nil {
				var one string
				if json.Unmarshal(s.URLs, &one) != nil {
					continue
				}
				urls = []string{one}
			}
			out = append(out, webrtc.ICEServer{URLs: urls, Username: s.Username, Credential: s.Credential})
		}
		return out, nil
	case <-time.After(iceReqTimeout):
		p.ice.deliver(id, nil)
		return nil, errors.New("plataforma não mandou a credencial do relay a tempo")
	case <-ctx.Done():
		p.ice.deliver(id, nil)
		return nil, ctx.Err()
	}
}

// ProbeRelay connects to the open session as a renter, through the relay only, and measures the video.
func (r *RTC) ProbeRelay(ctx context.Context, serial, sessionID string, servers []webrtc.ICEServer) (string, error) {
	var relayURL string
	for _, s := range servers {
		for _, u := range s.URLs {
			if strings.HasPrefix(u, "turn:") && s.Credential != "" && relayURL == "" {
				relayURL = u
			}
		}
	}
	if relayURL == "" {
		return "", probeError("plataforma sem relay configurado (TURN_URLS/TURN_SECRET)")
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{ICEServers: servers, ICETransportPolicy: webrtc.ICETransportPolicyRelay})
	if err != nil {
		return "", err
	}
	defer pc.Close()
	for _, k := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := pc.AddTransceiverFromKind(k, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			return "", err
		}
	}
	if _, err := pc.CreateDataChannel("control", nil); err != nil {
		return "", err
	}
	t0 := time.Now()
	var connectedAt, firstFrameAt atomic.Int64
	var videoBytes atomic.Int64
	connected := make(chan struct{})
	var once sync.Once
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			connectedAt.Store(int64(time.Since(t0)))
			once.Do(func() { close(connected) })
		}
	})
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			if tr.Kind() != webrtc.RTPCodecTypeVideo {
				continue
			}
			videoBytes.Add(int64(len(p.Payload)))
			if p.Marker && firstFrameAt.Load() == 0 { // end of a whole frame
				firstFrameAt.Store(int64(time.Since(t0)))
			}
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return "", err
	}
	select {
	case <-gathered:
	case <-time.After(probeGatherWait):
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if !strings.Contains(pc.LocalDescription().SDP, "typ relay") {
		// no relay candidate: relay down or credential refused (our problem,
		// not the phone's)
		return "", fmt.Errorf("%w: %s não deu endereço de retransmissão", errProbeNoRelay, relayURL)
	}
	answer, err := r.Answer(ctx, serial, sessionID, pc.LocalDescription().SDP)
	if err != nil {
		return "", fmt.Errorf("o agente recusou a conexão: %w", err)
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		return "", err
	}
	select {
	case <-connected:
	case <-time.After(probeConnectWait):
		return "", fmt.Errorf("não conectou pelo relay em %s (a porta UDP %d do WebRTC sai para a internet?)", probeConnectWait, r.port)
	case <-ctx.Done():
		return "", ctx.Err()
	}
	deadline := time.Now().Add(probeFirstFrame)
	for firstFrameAt.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	if firstFrameAt.Load() == 0 {
		return "", fmt.Errorf("conectou pelo relay em %.1fs, mas nenhum quadro de vídeo em %s", time.Duration(connectedAt.Load()).Seconds(), probeFirstFrame)
	}
	time.Sleep(time.Second) // a bit of video for the counter
	path := "?"
	if p, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair(); err == nil && p != nil {
		path = fmt.Sprintf("%s %s:%d ⇄ %s", p.Local.Typ, p.Local.Address, p.Local.Port, p.Remote.Typ)
		if p.Local.Typ != webrtc.ICECandidateTypeRelay {
			return "", fmt.Errorf("conectou, mas não pelo relay (%s)", path)
		}
	}
	return fmt.Sprintf("pelo relay (%s): conectou em %.1fs, 1º quadro em %.1fs, %d kB de vídeo",
		path, time.Duration(connectedAt.Load()).Seconds(), time.Duration(firstFrameAt.Load()).Seconds(), videoBytes.Load()/1000), nil
}
