package main

import (
	"errors"
	"sync"
	"time"
)

// Sessão usada pela API/MCP, sem ninguém assistindo pelo WebRTC: o vídeo da sessão (e com ele a
// tela virtual, onde os apps abrem) só existe com alguém inscrito no stream. Na primeira ação pela
// API o agente se inscreve sozinho e conta a sessão como "com aba aberta" (cobrança corre); depois
// de 5 min sem chamada, sai, e vale a regra de sempre (pausa sem aba e encerra depois de IdleEnd).

const headlessIdle = 5 * time.Minute

type headlessSub struct {
	session string
	sub     *Sub
	last    time.Time
	stop    chan struct{}
}

var (
	headlessMu sync.Mutex
	headless   = map[string]*headlessSub{} // serial → inscrição sem espectador
)

// ensureHeadless garante o vídeo da sessão rodando para uma ação da API e espera a tela virtual.
func (a *API) ensureHeadless(serial, sessionID string) error {
	if d, ok := a.reg.Get(serial); !ok || d.Session == nil || d.Session.ID != sessionID {
		return ErrNoSession
	}
	headlessMu.Lock()
	h := headless[serial]
	if h != nil && h.session != sessionID {
		close(h.stop) // sessão anterior
		h = nil
	}
	if h == nil {
		h = &headlessSub{session: sessionID, sub: a.streams.Subscribe(serial), stop: make(chan struct{})}
		headless[serial] = h
		a.reg.ControllerJoined(serial, sessionID)
		go a.runHeadless(serial, h)
	}
	h.last = time.Now()
	headlessMu.Unlock()

	// a tela virtual da sessão (o vídeo acabou de subir, ou já estava rodando)
	for i := 0; i < 60; i++ {
		if st := a.streams.Get(serial); st != nil {
			if virtual, display := st.Display(); virtual && display > 0 {
				return nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("a tela da sessão não abriu a tempo")
}

func (a *API) runHeadless(serial string, h *headlessSub) {
	defer func() {
		a.streams.Unsubscribe(serial, h.sub)
		a.reg.ControllerLeft(serial, h.session)
		headlessMu.Lock()
		if headless[serial] == h {
			delete(headless, serial)
		}
		headlessMu.Unlock()
	}()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-h.stop:
			return
		case _, ok := <-h.sub.C: // ninguém assiste: só esvazia
			if !ok {
				return
			}
		case <-tick.C:
			headlessMu.Lock()
			idle := time.Since(h.last) > headlessIdle
			headlessMu.Unlock()
			if _, running := autoRuns.Load(serial); running {
				idle = false // automação rodando pela API: o vídeo (e a tela virtual) precisam continuar
			}
			d, _ := a.reg.Get(serial)
			if idle || d.Session == nil || d.Session.ID != h.session {
				return
			}
		}
	}
}
