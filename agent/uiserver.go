package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Leitor rápido da tela da sessão (android/ui-server): um processo Java pelo app_process, como o
// scrcpy, com o UiAutomation sempre conectado. Cada leitura leva 15–200 ms (o `uiautomator dump`
// leva 4–6 s porque sobe e conecta tudo a cada vez). O processo sobe quando a sessão abre
// (PrestartUI: a JVM demora no celular ocupado) e a acessibilidade só liga na primeira leitura,
// desligando depois de 1 min parada. Se não subir (Android diferente), uitree.go usa o `uiautomator dump`.
// Só a tela pedida é percorrida no celular: a tela física do dono nem é lida.

//go:embed uiserver/rcui.jar
var rcuiJar []byte

var rcuiRemote = func() string {
	h := sha256.Sum256(rcuiJar)
	return "/data/local/tmp/rcui-" + hex.EncodeToString(h[:6]) + ".jar"
}()

type uiServer struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    *bufio.Reader
	failed time.Time // não conseguiu subir: tenta de novo só depois de um tempo
}

var uiServers sync.Map // serial → *uiServer

// readFast lê a tela `display` pelo leitor rápido. Erro = use o caminho antigo.
func (r *Registry) readFast(ctx context.Context, serial string, display int) (*UITree, error) {
	v, _ := uiServers.LoadOrStore(serial, &uiServer{})
	s := v.(*uiServer)
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.failed) < 10*time.Minute {
		return nil, errors.New("leitor rápido indisponível")
	}
	for attempt := 0; attempt < 2; attempt++ {
		if s.cmd == nil {
			if err := s.start(ctx, r, serial); err != nil {
				s.failed = time.Now()
				return nil, err
			}
		}
		// a primeira leitura conecta a acessibilidade e espera a tela assentar: até uns 10 s
		line, err := s.request(fmt.Sprintf("dump %d", display), 20*time.Second)
		if err != nil {
			s.stop() // morreu (saiu por inatividade, celular desconectou): sobe de novo
			continue
		}
		var res struct {
			W     int         `json:"w"`
			H     int         `json:"h"`
			Els   []UIElement `json:"els"`
			Error string      `json:"error"`
		}
		if err := json.Unmarshal(line, &res); err != nil {
			return nil, fmt.Errorf("leitor rápido: resposta inválida: %w", err)
		}
		if res.Error != "" {
			return nil, errors.New(res.Error)
		}
		return &UITree{Width: res.W, Height: res.H, Elements: res.Els, At: time.Now()}, nil
	}
	return nil, errors.New("leitor rápido não respondeu")
}

func (s *uiServer) start(ctx context.Context, r *Registry, serial string) error {
	// envia o jar uma vez por versão (o nome leva o hash)
	if out, _ := r.adb.Shell(ctx, serial, "ls "+rcuiRemote, 10*time.Second); out == "" || !containsPath(out, rcuiRemote) {
		f, err := writeTemp("rcui-*.jar", rcuiJar)
		if err != nil {
			return err
		}
		if _, err := r.adb.Run(ctx, serial, 30*time.Second, "push", f, rcuiRemote); err != nil {
			return err
		}
	}
	cmd := noWindow(exec.Command(r.adb.Bin, "-s", serial, "shell", "CLASSPATH="+rcuiRemote+" app_process / cloud.real.ui.Main"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	s.cmd, s.stdin, s.out = cmd, stdin, bufio.NewReaderSize(stdout, 1<<20)
	line, err := s.readLine(15 * time.Second)
	if err != nil || !json.Valid(line) || string(line) != `{"ready":true}` {
		s.stop()
		if err == nil {
			err = fmt.Errorf("leitor rápido não subiu: %s", line)
		}
		return err
	}
	go func(c *exec.Cmd) { c.Wait() }(cmd)
	return nil
}

func (s *uiServer) request(cmd string, timeout time.Duration) ([]byte, error) {
	if _, err := io.WriteString(s.stdin, cmd+"\n"); err != nil {
		return nil, err
	}
	return s.readLine(timeout)
}

func (s *uiServer) readLine(timeout time.Duration) ([]byte, error) {
	type res struct {
		b   []byte
		err error
	}
	ch := make(chan res, 1)
	go func() {
		b, err := s.out.ReadBytes('\n')
		ch <- res{b, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		return trimNL(r.b), nil
	case <-time.After(timeout):
		s.stop()
		return nil, errors.New("leitor rápido demorou demais")
	}
}

func (s *uiServer) stop() {
	if s.cmd != nil && s.cmd.Process != nil {
		s.cmd.Process.Kill()
	}
	s.cmd, s.stdin, s.out = nil, nil, nil
}

// PrestartUI sobe o processo do leitor (sem ligar a acessibilidade) para a primeira leitura não
// esperar a JVM. Erro é só registrado: a leitura sobe de novo quando precisar.
func (r *Registry) PrestartUI(serial string) {
	v, _ := uiServers.LoadOrStore(serial, &uiServer{})
	s := v.(*uiServer)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil || time.Since(s.failed) < 10*time.Minute {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.start(ctx, r, serial); err != nil {
		s.failed = time.Now()
		log.Printf("%s: leitor rápido não subiu: %v", serial, err)
	}
}

// ConnectUI liga a acessibilidade do leitor já (gravação começando: a primeira leitura sai rápida).
func (r *Registry) ConnectUI(serial string) error {
	r.PrestartUI(serial)
	v, ok := uiServers.Load(serial)
	if !ok {
		return errors.New("leitor rápido indisponível")
	}
	s := v.(*uiServer)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd == nil {
		return errors.New("leitor rápido indisponível")
	}
	line, err := s.request("connect", 20*time.Second)
	if err != nil {
		s.stop()
		return err
	}
	if string(line) != `{"connected":true}` {
		return fmt.Errorf("leitor rápido: %s", line)
	}
	return nil
}

// StopUIServer encerra o leitor do celular (fim de sessão: o UiAutomation não fica conectado à toa).
func StopUIServer(serial string) {
	if v, ok := uiServers.Load(serial); ok {
		s := v.(*uiServer)
		s.mu.Lock()
		s.stop()
		s.mu.Unlock()
	}
}

func trimNL(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

func containsPath(out, path string) bool {
	return strings.Contains(out, path) && !strings.Contains(out, "No such file")
}

func writeTemp(pattern string, b []byte) (string, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		return "", err
	}
	return f.Name(), nil
}
