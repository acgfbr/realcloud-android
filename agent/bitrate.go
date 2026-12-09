package main

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/webrtc/v4"
)

// Bitrate do vídeo que acompanha a internet de quem assiste (P0.6). O Pion estima a banda de cada
// conexão WebRTC com o GCC (o mesmo controle de congestionamento do Chrome/Meet), a partir do
// transport-cc que o navegador manda; a cada segundo o agente ajusta o encoder do celular para
// caber nessa banda, com o encoder rodando (scrcpy-server da Real Cloud, SetBitRate): sem
// reiniciar o vídeo, que destruiria a tela virtual com os apps.
//
// Medido no A06 (08/12/2026, tela de teste em movimento): o encoder segue o pedido em ~2 s
// (500 kbps → ~550, 1 Mbps → ~1,0, 4 Mbps → ~4,0). Com imagem muito complexa ele não desce
// abaixo de ~2 Mbps (limite de QP do encoder da MediaTek; CBR e video-qp-max derrubam o encoder).

const (
	bweAudioBps   = 130_000 // Opus do scrcpy (128 kbps) + cabeçalhos
	bweHeadroom   = 0.85    // margem sobre a banda estimada (cabeçalhos RTP/SRTP, retransmissões)
	bweChangeFrac = 0.10    // só muda o encoder se a diferença passar de 10%
	bweEvery      = time.Second
)

// bweLimits: faixa do bitrate do vídeo. start é o do encoder ao abrir o vídeo (-bitrate).
type bweLimits struct{ start, min, max int }

// bwe liga cada PeerConnection ao estimador dela e ajusta o encoder de cada celular pela menor
// banda entre as conexões que assistem a ele.
type bwe struct {
	limits bweLimits
	rtc    *RTC

	mu        sync.Mutex
	estimator map[string]cc.BandwidthEstimator // id da PeerConnection → estimador
	target    map[string]map[string]int        // serial → peer → bitrate de vídeo que cabe
	applied   map[string]int                   // serial → último bitrate mandado ao encoder
}

func newBWE(limits bweLimits) *bwe {
	return &bwe{limits: limits, estimator: map[string]cc.BandwidthEstimator{}, target: map[string]map[string]int{}, applied: map[string]int{}}
}

// register põe o controle de congestionamento no registro de interceptores (antes do NACK, como o
// Pion pede) e o cabeçalho transport-cc na negociação.
func (b *bwe) register(m *webrtc.MediaEngine, reg *interceptor.Registry) error {
	ccf, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		// sem pacer: o encoder já sai no ritmo certo, e o pacer só acrescentaria atraso
		return gcc.NewSendSideBWE(
			gcc.SendSideBWEInitialBitrate(b.limits.start+bweAudioBps),
			gcc.SendSideBWEMinBitrate(b.limits.min+bweAudioBps),
			gcc.SendSideBWEMaxBitrate(b.limits.max+bweAudioBps),
			gcc.SendSideBWEPacer(gcc.NewNoOpPacer()),
		)
	})
	if err != nil {
		return err
	}
	ccf.OnNewPeerConnection(func(id string, e cc.BandwidthEstimator) {
		b.mu.Lock()
		b.estimator[id] = e
		b.mu.Unlock()
	})
	reg.Add(ccf)
	return webrtc.ConfigureTWCCHeaderExtensionSender(m, reg)
}

// follow ajusta o encoder do celular pela banda desta conexão até ela acabar.
func (b *bwe) follow(ctx context.Context, pc *webrtc.PeerConnection, serial string) {
	id := pc.ID()
	defer func() {
		b.mu.Lock()
		delete(b.estimator, id)
		if t := b.target[serial]; t != nil {
			delete(t, id)
			if len(t) == 0 {
				delete(b.target, serial)
				delete(b.applied, serial)
			}
		}
		b.mu.Unlock()
	}()
	tick := time.NewTicker(bweEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		b.mu.Lock()
		e := b.estimator[id]
		b.mu.Unlock()
		if e == nil {
			continue
		}
		b.update(serial, id, e.GetTargetBitrate())
	}
}

// videoFor: bitrate do vídeo que cabe numa banda estimada (bps, com áudio).
func (b *bwe) videoFor(estimate int) int {
	v := int(float64(estimate)*bweHeadroom) - bweAudioBps
	return max(b.limits.min, min(b.limits.max, v))
}

func (b *bwe) update(serial, peer string, estimate int) {
	b.mu.Lock()
	if b.target[serial] == nil {
		b.target[serial] = map[string]int{}
	}
	b.target[serial][peer] = b.videoFor(estimate)
	want := b.limits.max
	for _, v := range b.target[serial] {
		want = min(want, v)
	}
	cur := b.applied[serial]
	if cur == 0 {
		cur = b.limits.start
	}
	change := float64(want-cur) / float64(cur)
	if change > -bweChangeFrac && change < bweChangeFrac {
		b.mu.Unlock()
		return
	}
	b.applied[serial] = want
	b.mu.Unlock()

	st := b.rtc.api.streams.Get(serial)
	if st == nil {
		return
	}
	if err := st.SetBitRate(want); err != nil {
		return
	}
	log.Printf("%s: vídeo %.1f → %.1f Mbps (banda estimada %.1f Mbps)", serial, float64(cur)/1e6, float64(want)/1e6, float64(estimate)/1e6)
}
