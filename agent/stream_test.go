package main

import (
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// streamWithPipe devolve um Stream cujo socket de controle é um net.Pipe,
// para inspecionar os bytes exatos enviados ao scrcpy-server.
func streamWithPipe(t *testing.T, w, h int) (*Stream, net.Conn) {
	t.Helper()
	agentSide, deviceSide := net.Pipe()
	s := &Stream{serial: "test", subs: map[*Sub]struct{}{}, width: w, height: h, ctrl: agentSide}
	t.Cleanup(func() { agentSide.Close(); deviceSide.Close() })
	return s, deviceSide
}

func readN(t *testing.T, c net.Conn, n int) []byte {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	b := make([]byte, n)
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatalf("ler %d bytes: %v", n, err)
	}
	return b
}

// Formato do scrcpy 5.0.1 (ControlMessageReader.parseInjectTouchEvent):
// tipo(1) ação(1) ponteiro(8) x(4) y(4) largura(2) altura(2) pressão(2) actionButton(4) buttons(4) = 32 bytes
func TestTouchMessage(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.Touch(0, -2, 0.5, 0.25)
	b := readN(t, dev, 32)
	if b[0] != ctrlTouch || b[1] != 0 {
		t.Fatalf("tipo/ação errados: %v", b[:2])
	}
	if id := int64(binary.BigEndian.Uint64(b[2:10])); id != -2 {
		t.Fatalf("ponteiro = %d, quer -2", id)
	}
	if x, y := binary.BigEndian.Uint32(b[10:14]), binary.BigEndian.Uint32(b[14:18]); x != 224 || y != 256 {
		t.Fatalf("x,y = %d,%d, quer 224,256 (coordenadas normalizadas × tamanho do vídeo)", x, y)
	}
	if w, h := binary.BigEndian.Uint16(b[18:20]), binary.BigEndian.Uint16(b[20:22]); w != 448 || h != 1024 {
		t.Fatalf("tamanho = %dx%d", w, h)
	}
	if p := binary.BigEndian.Uint16(b[22:24]); p != 0xffff {
		t.Fatalf("pressão no DOWN = %#x, quer 0xffff", p)
	}

	go s.Touch(1, -2, 0.5, 0.25)
	if up := readN(t, dev, 32); binary.BigEndian.Uint16(up[22:24]) != 0 {
		t.Fatalf("pressão no UP deveria ser 0")
	}
}

func TestTouchClampsOutOfRange(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.Touch(2, 1, 1.7, -0.3)
	b := readN(t, dev, 32)
	if x, y := binary.BigEndian.Uint32(b[10:14]), binary.BigEndian.Uint32(b[14:18]); x != 448 || y != 0 {
		t.Fatalf("x,y = %d,%d, quer 448,0", x, y)
	}
}

func TestTouchBeforeVideoFails(t *testing.T) {
	s, _ := streamWithPipe(t, 0, 0)
	if err := s.Touch(0, -2, 0.5, 0.5); err == nil {
		t.Fatal("toque sem tamanho de vídeo deveria falhar, não enviar coordenadas erradas")
	}
}

// tipo(1) ação(1) keycode(4) repeat(4) metaState(4) = 14 bytes; Press manda DOWN e UP
func TestPressSendsDownAndUp(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.Press(3) // HOME
	down := readN(t, dev, 14)
	up := readN(t, dev, 14)
	if down[0] != ctrlKey || down[1] != 0 || up[1] != 1 {
		t.Fatalf("esperava DOWN e UP, veio ação %d e %d", down[1], up[1])
	}
	if k := binary.BigEndian.Uint32(down[2:6]); k != 3 {
		t.Fatalf("keycode = %d", k)
	}
}

func TestTextMessage(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.Text("olá")
	hdr := readN(t, dev, 5)
	n := binary.BigEndian.Uint32(hdr[1:5])
	if hdr[0] != ctrlText || n != uint32(len("olá")) {
		t.Fatalf("cabeçalho de texto errado: %v", hdr)
	}
	if body := readN(t, dev, int(n)); string(body) != "olá" {
		t.Fatalf("texto = %q", body)
	}
}

// tipo(1) x(4) y(4) w(2) h(2) hscroll(2) vscroll(2) buttons(4) = 21 bytes
func TestScrollMessage(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.Scroll(0.5, 0.5, -2)
	b := readN(t, dev, 21)
	if b[0] != ctrlScroll {
		t.Fatalf("tipo = %d", b[0])
	}
	if v := int16(binary.BigEndian.Uint16(b[15:17])); v >= 0 {
		t.Fatalf("rolagem para baixo deveria ser negativa, veio %d", v)
	}
}

func TestResetVideoMessage(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.ResetVideo()
	if b := readN(t, dev, 1); b[0] != ctrlResetVideo {
		t.Fatalf("tipo = %d, quer %d", b[0], ctrlResetVideo)
	}
}

// Quem entra num stream com GOP longo recebe o cache e o agente pede um keyframe novo
// (antes, o navegador ficava preso decodificando centenas de quadros e o vídeo congelava).
func TestLateJoinerGetsCacheAndRequestsKeyframe(t *testing.T) {
	agentSide, deviceSide := net.Pipe()
	defer agentSide.Close()
	defer deviceSide.Close()
	m := &StreamManager{stream: map[string]*Stream{}}
	s := &Stream{serial: "x", mgr: m, subs: map[*Sub]struct{}{}, running: true, name: "moto", width: 448, height: 1024, ctrl: agentSide}
	s.config = []byte{1}
	for i := 0; i < 40; i++ {
		s.gop = append(s.gop, []byte{2})
	}
	m.stream["x"] = s

	sub := m.Subscribe("x")
	if got := len(sub.C); got != 2+1+40 { // meta + session + config + GOP
		t.Fatalf("assinatura recebeu %d mensagens, quer 43", got)
	}
	if b := readN(t, deviceSide, 1); b[0] != ctrlResetVideo {
		t.Fatalf("esperava pedido de keyframe (RESET_VIDEO), veio %d", b[0])
	}
}

// Regressão do crash nos Samsung: a linha de comando do servidor precisa caber no buffer de ~255 bytes.
func TestServerCmdlineFitsSamsungLimit(t *testing.T) {
	for _, cfg := range []Config{
		{MaxSize: 1024, BitRate: 3_000_000},
		{MaxSize: 4096, BitRate: 100_000_000, MaxFPS: 120}, // valores máximos razoáveis
	} {
		for _, virtual := range []bool{false, true} {
			if virtual { // preparo do perfil: tela virtual sem áudio também precisa caber
				if l := strings.Join(serverArgs(0x7fffffff, cfg, true, false), " "); len(l) > maxServerCmdline {
					t.Fatalf("cmdline do preparo com %d bytes (limite %d): %s", len(l), maxServerCmdline, l)
				}
			}
			line := strings.Join(serverArgs(0x7fffffff, cfg, virtual, virtual), " ")
			if len(line) > maxServerCmdline {
				t.Fatalf("cmdline com %d bytes (limite %d): %s", len(line), maxServerCmdline, line)
			}
			for _, banned := range []string{"CLASSPATH", "video_encoder", "send_", "log_level", "cleanup=", "power_on=", "control="} {
				if strings.Contains(line, banned) {
					t.Fatalf("opção redundante %q na linha: %s", banned, line)
				}
			}
		}
	}
}

func TestServerArgsAudioOnlyInSession(t *testing.T) {
	cfg := Config{MaxSize: 1024, BitRate: 3_000_000}
	has := func(args []string, a string) bool {
		for _, x := range args {
			if x == a {
				return true
			}
		}
		return false
	}
	if !has(serverArgs(1, cfg, false, false), "audio=false") {
		t.Error("laboratório deveria ir sem áudio")
	}
	if has(serverArgs(1, cfg, true, true), "audio=false") {
		t.Error("sessão (tela virtual) deveria ter áudio")
	}
}
