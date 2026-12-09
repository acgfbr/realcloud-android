package main

import (
	"context"
	"errors"
	"fmt"
)

// Automações em fluxo (o editor em canvas do app: nós ligados por setas). A plataforma valida o
// desenho e manda um programa: cada passo tem id e diz para onde vai depois (next); os passos de
// controle escolhem o caminho:
//
//	if_element   sel, ms        → yes (o elemento apareceu em até ms) ou no
//	wait_element sel, ms, fail  → next; sem o elemento em ms, para com erro (ou segue, fail "continue")
//	loop         times          → body enquanto não repetiu times vezes; depois next (zera a contagem)
//	end                         → acaba
//
// Sem next o programa acaba. Lista sem id nem next (as automações gravadas antes) continua linear:
// um passo depois do outro. O agente roda como máquina de estados, com no máximo flowMaxExec passos
// executados por vez (um laço errado não prende o celular), e cada passo segue as regras de sempre
// (apps liberados, teclas permitidas, sessão aberta, parar).

const (
	flowMaxExec  = 2000 // passos executados numa rodada, contando repetições
	flowMaxTimes = 100  // repetições de um loop
)

// isFlow: o programa usa caminhos (next/yes/no/body) ou passos de controle.
func isFlow(steps []AutoStep) bool {
	for _, s := range steps {
		if s.Next != "" || s.Yes != "" || s.No != "" || s.Body != "" {
			return true
		}
		switch s.T {
		case "if_element", "wait_element", "loop", "end":
			return true
		}
	}
	return false
}

// flowIndex confere o programa e devolve id → posição. Linear: não precisa de id.
func flowIndex(steps []AutoStep) (map[string]int, error) {
	idx := map[string]int{}
	if !isFlow(steps) {
		return idx, nil
	}
	for i, s := range steps {
		if s.ID == "" {
			return nil, fmt.Errorf("passo %d sem id", i+1)
		}
		if _, dup := idx[s.ID]; dup {
			return nil, fmt.Errorf("id repetido %q", s.ID)
		}
		idx[s.ID] = i
	}
	for _, s := range steps {
		for _, to := range []string{s.Next, s.Yes, s.No, s.Body} {
			if _, ok := idx[to]; to != "" && !ok {
				return nil, fmt.Errorf("passo %q aponta para %q, que não existe", s.ID, to)
			}
		}
		switch s.T {
		case "loop":
			if s.Times < 1 || s.Times > flowMaxTimes {
				return nil, fmt.Errorf("repetir de 1 a %d vezes", flowMaxTimes)
			}
			if s.Body == "" {
				return nil, errors.New("repetir sem passos dentro")
			}
		case "if_element", "wait_element":
			if s.Sel.empty() {
				return nil, fmt.Errorf("%s sem elemento (texto, descrição ou id)", s.T)
			}
			if s.MS < 0 || s.MS > 60_000 {
				return nil, errors.New("espera do elemento de até 60 s")
			}
		}
	}
	return idx, nil
}

// flowExec executa um passo que mexe no celular; em if_element/wait_element devolve se o elemento
// apareceu. Os passos de controle (loop, end) a máquina resolve sozinha.
type flowExec func(ctx context.Context, s AutoStep) (found bool, err error)

// flowProgress avisa o passo que vai rodar (executados até agora, posição no programa); erro para.
type flowProgress func(executed, i int) error

// runFlow roda o programa (fluxo ou lista linear) e devolve quantos passos executou.
func runFlow(ctx context.Context, steps []AutoStep, exec flowExec, progress flowProgress) (int, error) {
	idx, err := flowIndex(steps)
	if err != nil {
		return 0, err
	}
	graph := isFlow(steps)
	target := func(i int, id string) int {
		if !graph {
			if i+1 < len(steps) {
				return i + 1
			}
			return -1
		}
		if id == "" {
			return -1
		}
		return idx[id]
	}
	counts := map[int]int{} // voltas de cada loop nesta rodada
	executed := 0
	for i := 0; i >= 0 && i < len(steps); {
		if err := ctx.Err(); err != nil {
			return executed, err
		}
		if executed >= flowMaxExec {
			return executed, fmt.Errorf("passou de %d passos executados (um Repetir sem fim?)", flowMaxExec)
		}
		s := steps[i]
		if err := progress(executed, i); err != nil {
			return executed, err
		}
		executed++
		switch s.T {
		case "end":
			return executed, nil
		case "loop":
			if counts[i] < s.Times {
				counts[i]++
				i = idx[s.Body]
			} else {
				counts[i] = 0 // um loop dentro de outro recomeça a contagem na próxima volta de fora
				i = target(i, s.Next)
			}
			continue
		}
		found, err := exec(ctx, s)
		if err != nil {
			return executed, &flowStepErr{i: i, s: s, err: err}
		}
		switch s.T {
		case "if_element":
			if found {
				i = target(i, s.Yes)
			} else {
				i = target(i, s.No)
			}
		case "wait_element":
			if !found && s.Fail != "continue" {
				return executed, &flowStepErr{i: i, s: s, err: fmt.Errorf("não achei %s na tela em %d s", *s.Sel, s.MS/1000)}
			}
			i = target(i, s.Next)
		default:
			i = target(i, s.Next)
		}
	}
	return executed, nil
}

// flowStepErr: o passo que falhou (para a mensagem dizer qual).
type flowStepErr struct {
	i   int
	s   AutoStep
	err error
}

func (e *flowStepErr) Error() string { return e.err.Error() }
func (e *flowStepErr) Unwrap() error { return e.err }
