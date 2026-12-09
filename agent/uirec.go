package main

import (
	"context"
	"log"
	"sync"
	"time"
)

// Recording with the button's name: while the app records an automation ({"t":"rec","on":true}), the
// agent reads the session screen when it stops changing (0.6 s without a tap) and, on each tap, tells the
// recorder which button was there ({"type":"rec_sel","x","y","sel"}). The recorded step carries the
// selector along with the position; on playback, the button is found even if the app moves it around.
// A tap that is too fast (before the read finishes) keeps only the position.

const recIdle = 600 * time.Millisecond

type recState struct {
	mu      sync.Mutex
	session string
	reply   func([]byte) // the app's control channel: notifies when the screen has been read (rec_ready)
	ready   bool
	gen     int // changes on every tap, key or text
	tree    *UITree
	treeGen int
	timer   *time.Timer
}

var recStates sync.Map // serial → *recState

func (a *API) recSet(serial, sessionID string, on bool, reply func([]byte)) {
	if !on {
		if v, ok := recStates.LoadAndDelete(serial); ok {
			r := v.(*recState)
			r.mu.Lock()
			if r.timer != nil {
				r.timer.Stop()
			}
			r.mu.Unlock()
		}
		return
	}
	log.Printf("%s: gravação de automação: lendo a tela para achar os botões tocados", serial)
	r := &recState{session: sessionID, treeGen: -1, reply: reply}
	go a.reg.ConnectUI(serial) // turn on accessibility right away: the first read is the slowest
	if old, ok := recStates.Swap(serial, r); ok {
		o := old.(*recState)
		o.mu.Lock()
		if o.timer != nil {
			o.timer.Stop()
		}
		o.mu.Unlock()
	}
	a.recSchedule(serial, r)
}

// recSchedule: reads the screen once it is still (after the last tap).
func (a *API) recSchedule(serial string, r *recState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timer != nil {
		r.timer.Stop()
	}
	gen := r.gen
	r.timer = time.AfterFunc(recIdle, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		start := time.Now()
		t, err := a.reg.UITree(ctx, serial, r.session)
		if err != nil {
			log.Printf("%s: gravação: não li a tela: %v", serial, err)
			return
		}
		r.mu.Lock()
		valid := r.gen == gen // nobody touched anything while reading: the read is valid
		if valid {
			r.tree, r.treeGen = t, gen
		}
		first := !r.ready && len(t.Elements) > 0
		if first {
			r.ready = true
		}
		r.mu.Unlock()
		if first && r.reply != nil {
			r.reply(jsonMsg(map[string]any{"type": "rec_ready"})) // the app switches "Preparando…" (Preparing) to "Gravando" (Recording)
		}
		log.Printf("%s: gravação: tela lida em %v (%d elementos, vale: %v)", serial, time.Since(start).Round(100*time.Millisecond), len(t.Elements), valid)
	})
}

// recInput: there was input in the recording session. On a tap (down), replies which button was there.
func (a *API) recInput(serial, sessionID string, m ctrlMsg, reply func([]byte)) {
	v, ok := recStates.Load(serial)
	if !ok {
		return
	}
	r := v.(*recState)
	if r.session != sessionID {
		return
	}
	if m.T == "touch" && m.A == 2 {
		return // finger moving: wait for release
	}
	r.mu.Lock()
	if m.T == "touch" && m.A == 0 && r.tree != nil && r.treeGen == r.gen && r.tree.Width > 0 {
		t := r.tree
		e := t.ElementAt(int(m.X*float64(t.Width)), int(m.Y*float64(t.Height)))
		sel := t.SelectorFor(e)
		log.Printf("%s: gravação: toque em %v → %v", serial, e != nil, sel)
		if sel != nil {
			reply(jsonMsg(map[string]any{"type": "rec_sel", "x": m.X, "y": m.Y, "sel": sel}))
		}
	}
	r.gen++
	r.mu.Unlock()
	a.recSchedule(serial, r)
}
