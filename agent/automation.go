package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// Renter automations (v1: record by doing). The app records what the person does in the session and
// sends the steps over the control channel; the agent replays them on the virtual display, with the
// same waits, and reports progress ({"type":"automation",...}). The tap goes by screen position (0..1)
// and, when the step has a selector (sel: the button's id, text or description, recorded along with it
// or sent by the AI), by element: the agent reads the session screen (uitree.go), waits for the button
// to appear and taps its center. If the button does not appear, the automation stops with an error
// instead of tapping in the wrong place.

// AutoStep is one step (same format as platform/src/automations.ts).
type AutoStep struct {
	T       string  `json:"t"` // app | tap | swipe | text | key | wait | wait_app
	Package string  `json:"package,omitempty"`
	X       float64 `json:"x,omitempty"`
	Y       float64 `json:"y,omitempty"`
	X1      float64 `json:"x1,omitempty"`
	Y1      float64 `json:"y1,omitempty"`
	X2      float64 `json:"x2,omitempty"`
	Y2      float64 `json:"y2,omitempty"`
	MS      int     `json:"ms,omitempty"`
	Text    string  `json:"text,omitempty"`
	Paste   bool    `json:"paste,omitempty"`
	Key     int32   `json:"key,omitempty"`
	// tap: the button by what it is; the position is a fallback if the screen cannot be read
	Sel *Selector `json:"sel,omitempty"`
	// flow (flow.go): node id and where it goes next; if_element → yes/no; loop → body, times
	ID    string `json:"id,omitempty"`
	Next  string `json:"next,omitempty"`
	Yes   string `json:"yes,omitempty"`
	No    string `json:"no,omitempty"`
	Body  string `json:"body,omitempty"`
	Times int    `json:"times,omitempty"`
	Fail  string `json:"fail,omitempty"` // wait_element: "stop" (default) or "continue"
}

// how long a selector tap waits for the button to appear (the app may be loading)
const selWait = 20 * time.Second

const autoMaxSteps = 300

var autoKeys = map[int32]bool{4: true, 66: true, 67: true, 61: true, 19: true, 20: true, 21: true, 22: true, 3: true, 187: true}

// autoRun: the automation running on a phone (a pointer can be compared in sync.Map, a function cannot)
type autoRun struct{ cancel context.CancelFunc }

var autoRuns sync.Map // serial → *autoRun

// RunAutomation replays the steps in the session. One per phone: starting another stops the previous one.
func (a *API) RunAutomation(serial, sessionID string, steps []AutoStep, reply func([]byte)) error {
	if len(steps) == 0 || len(steps) > autoMaxSteps {
		return fmt.Errorf("de 1 a %d passos", autoMaxSteps)
	}
	if _, err := flowIndex(steps); err != nil {
		return err
	}
	if _, err := a.reg.sessionProfile(serial, sessionID); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &autoRun{cancel: cancel}
	if old, ok := autoRuns.Swap(serial, run); ok {
		old.(*autoRun).cancel()
	}
	a.store.Audit("automation_start", serial, map[string]any{"session": sessionID, "steps": len(steps)})
	go func() {
		defer func() {
			autoRuns.CompareAndDelete(serial, run)
			cancel()
		}()
		state, errMsg, done, node := "done", "", 0, ""
		// freshly opened session (schedule, API): the video may still be starting and the tap needs
		// the screen size; wait up to 15 s before the 1st step
		for i := 0; i < 60; i++ {
			if st := a.streams.Get(serial); st != nil {
				if w, _ := st.size(); w > 0 {
					break
				}
			}
			select {
			case <-ctx.Done():
			case <-time.After(250 * time.Millisecond):
			}
		}
		executed, err := runFlow(ctx, steps, func(ctx context.Context, s AutoStep) (bool, error) {
			return a.flowStep(ctx, serial, sessionID, s)
		}, func(n, i int) error {
			if d, _ := a.reg.Get(serial); d.Session == nil || d.Session.ID != sessionID {
				return errSessionGone
			}
			reply(jsonMsg(map[string]any{"type": "automation", "state": "running", "i": n, "n": len(steps), "node": steps[i].ID}))
			return nil
		})
		done = executed
		var se *flowStepErr
		switch {
		case err == nil:
		case errors.Is(err, errSessionGone):
			state, errMsg = "stopped", "a sessão acabou"
		case errors.Is(err, context.Canceled):
			state = "stopped"
		case errors.As(err, &se):
			state, errMsg, done = "error", fmt.Sprintf("passo %d (%s): %v", se.i+1, se.s.T, se.err), max(executed-1, 0)
			node = se.s.ID
		default:
			state, errMsg = "error", err.Error()
		}
		reply(jsonMsg(map[string]any{"type": "automation", "state": state, "i": done, "n": len(steps), "error": errMsg, "node": node}))
		a.store.Audit("automation_end", serial, map[string]any{"session": sessionID, "state": state, "done": done, "steps": len(steps), "error": errMsg})
		if errMsg != "" {
			log.Printf("%s: automação parou: %s", serial, errMsg)
		}
	}()
	return nil
}

var errSessionGone = errors.New("a sessão acabou")

// flowStep runs one program step: if_element and wait_element look at the screen (they return whether
// the element appeared); the others act on the phone as usual.
func (a *API) flowStep(ctx context.Context, serial, sessionID string, s AutoStep) (bool, error) {
	switch s.T {
	case "if_element", "wait_element":
		if s.Sel.empty() || s.MS < 0 || s.MS > 60_000 {
			return false, errors.New("elemento (texto, descrição ou id) e espera de até 60 s")
		}
		return a.waitElement(ctx, serial, sessionID, *s.Sel, time.Duration(s.MS)*time.Millisecond)
	}
	return false, a.autoStep(ctx, serial, sessionID, s)
}

// waitElement reads the session screen until the element appears or time runs out (0 = look once).
// If the screen cannot be read by the deadline, it is an error: the path cannot be chosen blindly.
func (a *API) waitElement(ctx context.Context, serial, sessionID string, sel Selector, wait time.Duration) (bool, error) {
	deadline := time.Now().Add(wait)
	for {
		t, err := a.reg.UITree(ctx, serial, sessionID)
		if err != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err == nil && t.Find(sel) != nil {
			return true, nil
		}
		if !time.Now().Before(deadline) {
			if err != nil {
				return false, fmt.Errorf("não consegui ler a tela: %v", err)
			}
			return false, nil
		}
		if err := sleepCtx(ctx, 400*time.Millisecond); err != nil {
			return false, err
		}
	}
}

// StopAutomation stops the phone's automation, if any.
func StopAutomation(serial string) {
	if r, ok := autoRuns.LoadAndDelete(serial); ok {
		r.(*autoRun).cancel()
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func unitOK(v ...float64) bool {
	for _, x := range v {
		if x < 0 || x > 1 {
			return false
		}
	}
	return true
}

func (a *API) autoStep(ctx context.Context, serial, sessionID string, s AutoStep) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	st := a.streams.Get(serial)
	if st == nil {
		return errors.New("o vídeo da sessão não está rodando")
	}
	switch s.T {
	case "wait":
		if s.MS < 0 || s.MS > 60_000 {
			return errors.New("espera de até 60 s")
		}
		return sleepCtx(ctx, time.Duration(s.MS)*time.Millisecond)
	case "wait_app":
		// wait for the app to be in front on the virtual display (it opens slowly with a hot phone or in a
		// new profile): instead of a fixed wait that is sometimes too short
		if s.MS <= 0 || s.MS > 60_000 || s.Package == "" {
			return errors.New("esperar app: pacote e até 60 s")
		}
		deadline := time.Now().Add(time.Duration(s.MS) * time.Millisecond)
		for {
			if foregroundApp(a.reg, serial) == s.Package {
				return sleepCtx(ctx, 800*time.Millisecond) // first screen drawn
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%s não ficou na frente em %d s", appName(s.Package), s.MS/1000)
			}
			if err := sleepCtx(ctx, 300*time.Millisecond); err != nil {
				return err
			}
		}
	case "app":
		p := a.reg.Policy(serial)
		if p == nil || (s.Package != splashPkg && (!(p.allowed(s.Package, "") || a.reg.sessionApp(serial, s.Package)) || systemPassThrough[s.Package])) { // splashPkg: "Meu IP"
			return fmt.Errorf("app %s não liberado pelo host", s.Package)
		}
		if err := a.reg.launchApp(ctx, serial, st, s.Package); err != nil {
			return err
		}
		return sleepCtx(ctx, 1500*time.Millisecond) // let the app open before the next tap
	case "tap":
		if !unitOK(s.X, s.Y) {
			return errors.New("posição fora da tela")
		}
		if !s.Sel.empty() {
			x, y, err := a.findSelector(ctx, serial, sessionID, *s.Sel, s.X != 0 || s.Y != 0)
			if err != nil {
				return err
			}
			if x >= 0 {
				s.X, s.Y = x, y
			}
		}
		if err := st.Touch(0, -2, s.X, s.Y); err != nil {
			return err
		}
		if err := sleepCtx(ctx, 60*time.Millisecond); err != nil {
			st.Touch(1, -2, s.X, s.Y)
			return err
		}
		return st.Touch(1, -2, s.X, s.Y)
	case "swipe":
		if !unitOK(s.X1, s.Y1, s.X2, s.Y2) || s.MS < 0 || s.MS > 10_000 {
			return errors.New("deslize inválido")
		}
		dur := max(s.MS, 80)
		frames := max(dur/16, 2)
		if err := st.Touch(0, -2, s.X1, s.Y1); err != nil {
			return err
		}
		for f := 1; f <= frames; f++ {
			k := float64(f) / float64(frames)
			time.Sleep(time.Duration(dur/frames) * time.Millisecond)
			if err := st.Touch(2, -2, s.X1+(s.X2-s.X1)*k, s.Y1+(s.Y2-s.Y1)*k); err != nil {
				return err
			}
		}
		return st.Touch(1, -2, s.X2, s.Y2)
	case "text":
		if s.Text == "" || len([]rune(s.Text)) > 2000 {
			return errors.New("texto de 1 a 2000 caracteres")
		}
		if s.Paste {
			return a.reg.PasteText(ctx, st, serial, sessionID, s.Text)
		}
		return st.Text(s.Text)
	case "key":
		if !autoKeys[s.Key] {
			return errors.New("tecla não permitida")
		}
		if _, ok := st.SessionScreen(); ok && (s.Key == keyHome || s.Key == keyAppSwitch) {
			return nil // session screen without the phone's home screen: nothing to do
		}
		return st.Press(s.Key)
	}
	return fmt.Errorf("passo desconhecido %q", s.T)
}

// findSelector waits for the selector's button to appear on the session screen and returns its center
// (0..1). If the screen cannot be read (Android error) and the step has a position, it returns -1: use
// the position.
func (a *API) findSelector(ctx context.Context, serial, sessionID string, sel Selector, hasPos bool) (float64, float64, error) {
	deadline := time.Now().Add(selWait)
	var readErr error
	for {
		t, err := a.reg.UITree(ctx, serial, sessionID)
		if err != nil {
			if ctx.Err() != nil {
				return 0, 0, ctx.Err()
			}
			readErr = err
		} else if e := t.Find(sel); e != nil && t.Width > 0 && t.Height > 0 {
			return (float64(e.X) + float64(e.W)/2) / float64(t.Width), (float64(e.Y) + float64(e.H)/2) / float64(t.Height), nil
		} else {
			readErr = nil
		}
		if time.Now().After(deadline) {
			if readErr != nil && hasPos {
				log.Printf("%s: não li a tela (%v): toque pela posição gravada", serial, readErr)
				return -1, -1, nil
			}
			if readErr != nil {
				return 0, 0, fmt.Errorf("não consegui ler a tela: %v", readErr)
			}
			return 0, 0, fmt.Errorf("não achei %s na tela em %d s", sel, int(selWait.Seconds()))
		}
		if err := sleepCtx(ctx, 400*time.Millisecond); err != nil {
			return 0, 0, err
		}
	}
}

// foregroundApp: the app in front on the session's virtual display (updated by the policy watcher).
func foregroundApp(r *Registry, serial string) (pkg string) {
	r.with(serial, func(d *Device) {
		if d.Activity != nil && d.Activity.Foreground != nil {
			pkg = d.Activity.Foreground.Package
		}
	})
	return
}
