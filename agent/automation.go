package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// Automações de quem aluga (v1: gravar fazendo). O app grava o que a pessoa faz na sessão e manda
// os passos pelo canal de controle; o agente reproduz na tela virtual, com as mesmas esperas, e
// avisa o progresso ({"type":"automation",...}). O toque vai pela posição na tela (0..1) e, quando
// o passo tem seletor (sel: id, texto ou descrição do botão, gravado junto ou mandado pela IA),
// pelo elemento: o agente lê a tela da sessão (uitree.go), espera o botão aparecer e toca no meio
// dele. Se o botão não aparece, a automação para com erro em vez de tocar no lugar errado.

// AutoStep é um passo (mesmo formato de platform/src/automations.ts).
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
	// tap: o botão pelo que ele é; a posição fica de reserva se a tela não puder ser lida
	Sel *Selector `json:"sel,omitempty"`
	// fluxo (flow.go): id do nó e para onde vai depois; if_element → yes/no; loop → body, times
	ID    string `json:"id,omitempty"`
	Next  string `json:"next,omitempty"`
	Yes   string `json:"yes,omitempty"`
	No    string `json:"no,omitempty"`
	Body  string `json:"body,omitempty"`
	Times int    `json:"times,omitempty"`
	Fail  string `json:"fail,omitempty"` // wait_element: "stop" (padrão) ou "continue"
}

// quanto um toque por seletor espera o botão aparecer (o app pode estar carregando)
const selWait = 20 * time.Second

const autoMaxSteps = 300

var autoKeys = map[int32]bool{4: true, 66: true, 67: true, 61: true, 19: true, 20: true, 21: true, 22: true, 3: true, 187: true}

// autoRun: a automação rodando num celular (ponteiro: dá para comparar no sync.Map, função não)
type autoRun struct{ cancel context.CancelFunc }

var autoRuns sync.Map // serial → *autoRun

// RunAutomation reproduz os passos na sessão. Uma por celular: começar outra para a anterior.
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
		// sessão recém-aberta (agendamento, API): o vídeo ainda pode estar subindo e o toque precisa
		// do tamanho da tela; espera até 15 s antes do 1º passo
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

// flowStep roda um passo do programa: if_element e wait_element olham a tela (devolvem se o
// elemento apareceu); os demais mexem no celular como sempre.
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

// waitElement lê a tela da sessão até o elemento aparecer ou o tempo acabar (0 = olha uma vez).
// Se a tela não pode ser lida até o fim do prazo, é erro: não dá para decidir o caminho às cegas.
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

// StopAutomation para a automação do celular, se houver.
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
		// espera o app ficar na frente da tela virtual (abre devagar com o celular quente ou num
		// perfil novo): no lugar de uma espera fixa que às vezes é pouca
		if s.MS <= 0 || s.MS > 60_000 || s.Package == "" {
			return errors.New("esperar app: pacote e até 60 s")
		}
		deadline := time.Now().Add(time.Duration(s.MS) * time.Millisecond)
		for {
			if foregroundApp(a.reg, serial) == s.Package {
				return sleepCtx(ctx, 800*time.Millisecond) // primeira tela desenhada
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
		if p == nil || !(p.allowed(s.Package, "") || a.reg.sessionApp(serial, s.Package)) || systemPassThrough[s.Package] {
			return fmt.Errorf("app %s não liberado pelo host", s.Package)
		}
		if err := a.reg.launchApp(ctx, serial, st, s.Package); err != nil {
			return err
		}
		return sleepCtx(ctx, 1500*time.Millisecond) // o app abrir antes do próximo toque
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
		if virtual, _ := st.Display(); virtual && (s.Key == keyHome || s.Key == keyAppSwitch) {
			return nil // tela virtual sem tela inicial: nada a fazer
		}
		return st.Press(s.Key)
	}
	return fmt.Errorf("passo desconhecido %q", s.T)
}

// findSelector espera o botão do seletor aparecer na tela da sessão e devolve o meio dele (0..1).
// Se a tela não pode ser lida (erro do Android) e o passo tem posição, devolve -1: usa a posição.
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

// foregroundApp: o app na frente da tela virtual da sessão (o vigia da política atualiza).
func foregroundApp(r *Registry, serial string) (pkg string) {
	r.with(serial, func(d *Device) {
		if d.Activity != nil && d.Activity.Foreground != nil {
			pkg = d.Activity.Foreground.Package
		}
	})
	return
}
