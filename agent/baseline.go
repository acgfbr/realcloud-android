package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// A freshly set up device keeps installing factory apps for several minutes
// (Motorola and Samsung do this). Recording the baseline in the meantime makes the first
// cleanup uninstall manufacturer apps. That is why automatic recording waits for the
// third-party app list to stay identical for baselineStableFor.
const (
	baselineStableFor   = 5 * time.Minute
	baselineCheckPeriod = time.Minute
)

type pendingBaseline struct {
	sig       string    // app list, sorted and joined
	since     time.Time // since when the list has been unchanged
	lastCheck time.Time
}

var (
	pendingMu sync.Mutex
	pending   = map[string]*pendingBaseline{}
)

// nextBaselineState decides, on each check, whether the list is already stable enough.
func nextBaselineState(p *pendingBaseline, sig string, now time.Time) (*pendingBaseline, bool) {
	if p == nil || p.sig != sig {
		return &pendingBaseline{sig: sig, since: now, lastCheck: now}, false
	}
	p.lastCheck = now
	return p, now.Sub(p.since) >= baselineStableFor
}

func (r *Registry) maybeAutoBaseline(ctx context.Context, serial string) {
	pendingMu.Lock()
	p := pending[serial]
	due := p == nil || time.Since(p.lastCheck) >= baselineCheckPeriod
	pendingMu.Unlock()
	if !due {
		return
	}
	pkgs, err := r.thirdPartyPackages(ctx, serial)
	if err != nil {
		return
	}
	next, ready := nextBaselineState(p, strings.Join(pkgs, ","), time.Now())
	pendingMu.Lock()
	pending[serial] = next
	pendingMu.Unlock()
	if !ready {
		if r.Policy(serial) != nil {
			return // not needed for the session (Reserve): nothing to tell the host
		}
		left := baselineStableFor - time.Since(next.since)
		r.note(serial, fmt.Sprintf("aguardando apps de fábrica estabilizarem (%d apps); linha de base em ~%d min", len(pkgs), int(left.Minutes())+1))
		return
	}
	if err := r.CaptureBaseline(ctx, serial); err != nil {
		log.Printf("%s: linha de base: %v", serial, err)
		return
	}
	pendingMu.Lock()
	delete(pending, serial)
	pendingMu.Unlock()
	if r.Policy(serial) == nil {
		r.note(serial, "linha de base gravada automaticamente")
	}
}
