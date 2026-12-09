// rtcprobe plays the role of the renter's browser: negotiates WebRTC with the agent (or through the
// platform), receives video and audio, opens an app and taps the screen over the DataChannel, and shows what
// arrived. Usage: go run ./tools/rtcprobe -serial X -session S
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
)

func main() {
	agent := flag.String("agent", "http://127.0.0.1:7070", "agente (sinalização local)")
	serial := flag.String("serial", "", "celular")
	session := flag.String("session", "", "sessão aberta")
	app := flag.String("app", "com.instagram.android", "app para abrir pelo DataChannel")
	secs := flag.Int("secs", 15, "quanto tempo receber")
	platform := flag.String("platform", "", "sinalizar pela plataforma (ex.: https://api.real.cloud) em vez do agente local")
	keyFile := flag.String("key-file", "", "arquivo com a chave de API da conta (com -platform)")
	turnURL := flag.String("turn", "", "relay TURN para testar (ex.: turn:192.168.1.166:3478)")
	turnSecretFile := flag.String("turn-secret-file", "", "arquivo com o segredo do relay (gera a credencial como a plataforma)")
	relayOnly := flag.Bool("relay-only", false, "obriga a conexão a passar pelo relay (simula CGNAT dos dois lados)")
	rate := flag.Bool("rate", false, "mostra a taxa do vídeo recebido a cada segundo")
	copyAfter := flag.Int("copy-after", 0, "pede a área de transferência do celular depois de N segundos (celular → computador)")
	flag.Parse()
	if *serial == "" || *session == "" {
		fmt.Fprintln(os.Stderr, "uso: rtcprobe -serial X -session S")
		os.Exit(2)
	}
	conf := webrtc.Configuration{ICEServers: []webrtc.ICEServer{{URLs: []string{"stun:stun.cloudflare.com:3478"}}}}
	if *turnURL != "" {
		secret, err := os.ReadFile(*turnSecretFile)
		must(err)
		user := fmt.Sprintf("%d:%s", time.Now().Add(time.Hour).Unix(), *session)
		mac := hmac.New(sha1.New, bytes.TrimSpace(secret))
		mac.Write([]byte(user))
		conf.ICEServers = append(conf.ICEServers, webrtc.ICEServer{URLs: []string{*turnURL}, Username: user, Credential: base64.StdEncoding.EncodeToString(mac.Sum(nil))})
	}
	if *platform != "" && *turnURL == "" {
		// like the browser: the session's ICE servers via the platform (STUN + relay with credentials)
		key, err := os.ReadFile(*keyFile)
		must(err)
		req, _ := http.NewRequest("GET", *platform+"/v1/sessions/"+*session+"/ice", nil)
		req.Header.Set("Authorization", "Bearer "+string(bytes.TrimSpace(key)))
		resp, err := http.DefaultClient.Do(req)
		must(err)
		var ice struct {
			IceServers []struct {
				URLs       json.RawMessage `json:"urls"`
				Username   string          `json:"username"`
				Credential string          `json:"credential"`
			} `json:"iceServers"`
		}
		must(json.NewDecoder(resp.Body).Decode(&ice))
		resp.Body.Close()
		conf.ICEServers = nil
		for _, srv := range ice.IceServers {
			var urls []string
			if json.Unmarshal(srv.URLs, &urls) != nil {
				var one string
				must(json.Unmarshal(srv.URLs, &one))
				urls = []string{one}
			}
			conf.ICEServers = append(conf.ICEServers, webrtc.ICEServer{URLs: urls, Username: srv.Username, Credential: srv.Credential})
			fmt.Printf("ICE da plataforma: %v (credencial: %v)\n", urls, srv.Credential != "")
		}
	}
	if *relayOnly {
		conf.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	pc, err := webrtc.NewPeerConnection(conf)
	must(err)
	defer pc.Close()
	_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	must(err)
	_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	must(err)

	var vPkts, vFrames, vKeys, vBytes, aPkts, dcMsgs atomic.Int64
	var profile atomic.Value
	t0 := time.Now()
	var connectedAt, firstFrameAt atomic.Int64
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		fmt.Printf("trilha %s: %s\n", tr.Kind(), tr.Codec().MimeType+" "+tr.Codec().SDPFmtpLine)
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			if tr.Kind() == webrtc.RTPCodecTypeAudio {
				aPkts.Add(1)
				continue
			}
			vPkts.Add(1)
			vBytes.Add(int64(len(p.Payload)))
			if len(p.Payload) > 0 {
				nal := p.Payload[0] & 0x1f
				if nal == 24 && len(p.Payload) > 3 { // STAP-A: first NAL inside
					nal = p.Payload[3] & 0x1f
					if nal == 7 && len(p.Payload) > 6 && profile.Load() == nil {
						profile.Store(fmt.Sprintf("profile_idc=%d constraints=%02x level=%d", p.Payload[4], p.Payload[5], p.Payload[6]))
					}
				}
				if nal == 28 && len(p.Payload) > 1 { // FU-A
					nal = p.Payload[1] & 0x1f
				}
				if nal == 5 || nal == 7 {
					vKeys.Add(1)
				}
			}
			if p.Marker {
				if vFrames.Add(1) == 1 {
					firstFrameAt.Store(time.Since(t0).Milliseconds())
				}
			}
		}
	})
	dc, err := pc.CreateDataChannel("control", nil)
	must(err)
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		dcMsgs.Add(1)
		if dcMsgs.Load() <= 4 {
			fmt.Printf("datachannel ← %s\n", truncate(string(m.Data), 120))
		}
	})
	dc.OnOpen(func() {
		fmt.Printf("datachannel aberto em %dms; abrindo %s\n", time.Since(t0).Milliseconds(), *app)
		b, _ := json.Marshal(map[string]any{"t": "app", "s": *app})
		dc.SendText(string(b))
		go func() {
			time.Sleep(6 * time.Second)
			for _, a := range []int{0, 1} {
				b, _ := json.Marshal(map[string]any{"t": "touch", "a": a, "p": -2, "x": 0.5, "y": 0.5})
				dc.SendText(string(b))
			}
			fmt.Println("datachannel → toque em (0.5, 0.5)")
			if *copyAfter > 0 {
				time.Sleep(time.Duration(*copyAfter) * time.Second)
				b, _ := json.Marshal(map[string]any{"t": "copy", "b": false})
				dc.SendText(string(b))
				fmt.Println("datachannel → copy")
			}
		}()
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		fmt.Printf("conexão: %s (%dms)\n", s, time.Since(t0).Milliseconds())
		if s == webrtc.PeerConnectionStateConnected {
			connectedAt.Store(time.Since(t0).Milliseconds())
		}
	})

	offer, err := pc.CreateOffer(nil)
	must(err)
	gathered := webrtc.GatheringCompletePromise(pc)
	must(pc.SetLocalDescription(offer))
	<-gathered
	body, _ := json.Marshal(map[string]string{"sdp": pc.LocalDescription().SDP})
	req, _ := http.NewRequest("POST", *agent+"/api/devices/"+*serial+"/webrtc", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session", *session)
	if *platform != "" {
		key, err := os.ReadFile(*keyFile)
		must(err)
		req, _ = http.NewRequest("POST", *platform+"/v1/sessions/"+*session+"/webrtc", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+string(bytes.TrimSpace(key)))
	}
	resp, err := http.DefaultClient.Do(req)
	must(err)
	rb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		fmt.Fprintf(os.Stderr, "sinalização: %d %s\n", resp.StatusCode, rb)
		os.Exit(1)
	}
	var ans struct{ SDP string }
	must(json.Unmarshal(rb, &ans))
	fmt.Printf("resposta recebida em %dms\n", time.Since(t0).Milliseconds())
	must(pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: ans.SDP}))

	if *rate {
		var last int64
		for i := 0; i < *secs; i++ {
			time.Sleep(time.Second)
			now := vBytes.Load()
			fmt.Printf("%3ds vídeo %5d kbps\n", i+1, (now-last)*8/1000)
			last = now
		}
	} else {
		time.Sleep(time.Duration(*secs) * time.Second)
	}
	if st, ok := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair(); ok == nil && st != nil {
		fmt.Printf("caminho: %s %s %s:%d ⇄ %s %s:%d\n", st.Local.Protocol, st.Local.Typ, st.Local.Address, st.Local.Port, st.Remote.Typ, st.Remote.Address, st.Remote.Port)
	}
	p, _ := profile.Load().(string)
	fmt.Printf("\nconectou em %dms · 1º quadro em %dms\n", connectedAt.Load(), firstFrameAt.Load())
	fmt.Printf("vídeo: %d quadros, %d pacotes, %d com keyframe, %.0f kB · %s\n", vFrames.Load(), vPkts.Load(), vKeys.Load(), float64(vBytes.Load())/1024, p)
	fmt.Printf("áudio: %d pacotes · datachannel: %d mensagens\n", aPkts.Load(), dcMsgs.Load())
	if vFrames.Load() == 0 {
		os.Exit(1)
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
