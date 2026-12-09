package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// Aparelho recém-configurado continua instalando apps de fábrica por vários minutos
// (Motorola e Samsung fazem isso). Gravar a linha de base nesse meio-tempo faz a primeira
// limpeza desinstalar apps do fabricante. Por isso a gravação automática espera a lista
// de apps de terceiros ficar idêntica por baselineStableFor.
const (
	baselineStableFor   = 5 * time.Minute
	baselineCheckPeriod = time.Minute
)

type pendingBaseline struct {
	sig       string    // lista de apps, ordenada e juntada
	since     time.Time // desde quando a lista está igual
	lastCheck time.Time
}

var (
	pendingMu sync.Mutex
	pending   = map[string]*pendingBaseline{}
)

// nextBaselineState decide, a cada checagem, se a lista já está estável o bastante.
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
	r.note(serial, "linha de base gravada automaticamente")
}
