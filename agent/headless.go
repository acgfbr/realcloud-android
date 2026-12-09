package main

import (
	"errors"
	"sync"
	"time"
)

// Session used through the API/MCP, with nobody watching over WebRTC: the session video (and with it the
// virtual display, where the apps open) only exists while someone is subscribed to the stream. On the first
// API action the agent subscribes on its own and counts the session as "tab open" (billing runs); after
// 5 min without a call, it leaves, and the usual rule applies (pause without a tab, end after IdleEnd).

const headlessIdle = 5 * time.Minute

type headlessSub struct {
	session string
	sub     *Sub
	last    time.Time
	stop    chan struct{}
}

var (
	headlessMu sync.Mutex
	headless   = map[string]*headlessSub{} // serial → subscription without a viewer
)

// ensureHeadless ensures the session video is running for an API action and waits for the virtual display.
func (a *API) ensureHeadless(serial, sessionID string) error {
	if d, ok := a.reg.Get(serial); !ok || d.Session == nil || d.Session.ID != sessionID {
		return ErrNoSession
	}
	headlessMu.Lock()
	h := headless[serial]
	if h != nil && h.session != sessionID {
		close(h.stop) // previous session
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

	// the session's virtual display (the video just started, or was already running)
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
		case _, ok := <-h.sub.C: // nobody is watching: just drain
			if !ok {
				return
			}
		case <-tick.C:
			headlessMu.Lock()
			idle := time.Since(h.last) > headlessIdle
			headlessMu.Unlock()
			if _, running := autoRuns.Load(serial); running {
				idle = false // automation running through the API: the video (and the virtual display) must keep going
			}
			d, _ := a.reg.Get(serial)
			if idle || d.Session == nil || d.Session.ID != h.session {
				return
			}
		}
	}
}
