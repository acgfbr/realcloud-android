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

// Fast reader of the session screen (android/ui-server): a Java process via app_process, like
// scrcpy, with UiAutomation always connected. Each read takes 15–200 ms (`uiautomator dump`
// takes 4–6 s because it starts and connects everything every time). The process starts when the session opens
// (PrestartUI: the JVM is slow on a busy phone) and accessibility is only turned on at the first read,
// turning off after 1 min idle. If it does not start (different Android), uitree.go uses `uiautomator dump`.
// Only the requested display is walked on the phone: the owner's physical screen is not even read.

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
	failed time.Time // could not start: try again only after a while
}

var uiServers sync.Map // serial → *uiServer

// readFast reads display `display` through the fast reader. Error = use the old path.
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
		// the first read connects accessibility and waits for the screen to settle: up to about 10 s
		line, err := s.request(fmt.Sprintf("dump %d", display), 20*time.Second)
		if err != nil {
			s.stop() // it died (exited from inactivity, phone disconnected): start it again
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
	// pushes the jar once per version (the name carries the hash)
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

// PrestartUI starts the reader process (without turning on accessibility) so the first read does not
// wait for the JVM. An error is only logged: the read starts it again when needed.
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

// ConnectUI turns on the reader's accessibility right away (recording starting: the first read comes out fast).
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

// StopUIServer stops the phone's reader (end of session: UiAutomation does not stay connected for nothing).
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
