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

// Video bitrate that follows the viewer's internet (P0.6). Pion estimates the bandwidth of each
// WebRTC connection with GCC (the same congestion control as Chrome/Meet), from the
// transport-cc the browser sends; every second the agent adjusts the phone's encoder to
// fit that bandwidth, with the encoder running (Real Cloud's scrcpy-server, SetBitRate): without
// restarting the video, which would destroy the virtual display with the apps.
//
// Measured on the A06 (08/12/2026, test screen in motion): the encoder follows the request in ~2 s
// (500 kbps → ~550, 1 Mbps → ~1.0, 4 Mbps → ~4.0). With a very complex image it does not go
// below ~2 Mbps (QP limit of the MediaTek encoder; CBR and video-qp-max bring the encoder down).

const (
	bweAudioBps   = 130_000 // scrcpy's Opus (128 kbps) + headers
	bweHeadroom   = 0.85    // margin over the estimated bandwidth (RTP/SRTP headers, retransmissions)
	bweChangeFrac = 0.10    // only changes the encoder if the difference exceeds 10%
	bweEvery      = time.Second
)

// bweLimits: range of the video bitrate. start is the encoder's when the video opens (-bitrate).
type bweLimits struct{ start, min, max int }

// bwe ties each PeerConnection to its estimator and adjusts each phone's encoder by the lowest
// bandwidth among the connections watching it.
type bwe struct {
	limits bweLimits
	rtc    *RTC

	mu        sync.Mutex
	estimator map[string]cc.BandwidthEstimator // PeerConnection id → estimator
	target    map[string]map[string]int        // serial → peer → video bitrate that fits
	applied   map[string]int                   // serial → last bitrate sent to the encoder
}

func newBWE(limits bweLimits) *bwe {
	return &bwe{limits: limits, estimator: map[string]cc.BandwidthEstimator{}, target: map[string]map[string]int{}, applied: map[string]int{}}
}

// register puts congestion control in the interceptor registry (before NACK, as
// Pion requires) and the transport-cc header in the negotiation.
func (b *bwe) register(m *webrtc.MediaEngine, reg *interceptor.Registry) error {
	ccf, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		// no pacer: the encoder already outputs at the right pace, and the pacer would only add delay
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

// follow adjusts the phone's encoder to this connection's bandwidth until it ends.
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

// videoFor: video bitrate that fits in an estimated bandwidth (bps, with audio).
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
