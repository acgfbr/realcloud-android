package main

import (
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// streamWithPipe returns a Stream whose control socket is a net.Pipe,
// to inspect the exact bytes sent to scrcpy-server.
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
		t.Fatalf("read %d bytes: %v", n, err)
	}
	return b
}

// scrcpy 5.0.1 format (ControlMessageReader.parseInjectTouchEvent):
// type(1) action(1) pointer(8) x(4) y(4) width(2) height(2) pressure(2) actionButton(4) buttons(4) = 32 bytes
func TestTouchMessage(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.Touch(0, -2, 0.5, 0.25)
	b := readN(t, dev, 32)
	if b[0] != ctrlTouch || b[1] != 0 {
		t.Fatalf("wrong type/action: %v", b[:2])
	}
	if id := int64(binary.BigEndian.Uint64(b[2:10])); id != -2 {
		t.Fatalf("pointer = %d, want -2", id)
	}
	if x, y := binary.BigEndian.Uint32(b[10:14]), binary.BigEndian.Uint32(b[14:18]); x != 224 || y != 256 {
		t.Fatalf("x,y = %d,%d, want 224,256 (normalized coordinates × video size)", x, y)
	}
	if w, h := binary.BigEndian.Uint16(b[18:20]), binary.BigEndian.Uint16(b[20:22]); w != 448 || h != 1024 {
		t.Fatalf("size = %dx%d", w, h)
	}
	if p := binary.BigEndian.Uint16(b[22:24]); p != 0xffff {
		t.Fatalf("pressure on DOWN = %#x, want 0xffff", p)
	}

	go s.Touch(1, -2, 0.5, 0.25)
	if up := readN(t, dev, 32); binary.BigEndian.Uint16(up[22:24]) != 0 {
		t.Fatalf("pressure on UP should be 0")
	}
}

func TestTouchClampsOutOfRange(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.Touch(2, 1, 1.7, -0.3)
	b := readN(t, dev, 32)
	if x, y := binary.BigEndian.Uint32(b[10:14]), binary.BigEndian.Uint32(b[14:18]); x != 448 || y != 0 {
		t.Fatalf("x,y = %d,%d, want 448,0", x, y)
	}
}

func TestTouchBeforeVideoFails(t *testing.T) {
	s, _ := streamWithPipe(t, 0, 0)
	if err := s.Touch(0, -2, 0.5, 0.5); err == nil {
		t.Fatal("a touch without a video size should fail, not send wrong coordinates")
	}
}

// type(1) action(1) keycode(4) repeat(4) metaState(4) = 14 bytes; Press sends DOWN and UP
func TestPressSendsDownAndUp(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.Press(3) // HOME
	down := readN(t, dev, 14)
	up := readN(t, dev, 14)
	if down[0] != ctrlKey || down[1] != 0 || up[1] != 1 {
		t.Fatalf("expected DOWN and UP, got action %d and %d", down[1], up[1])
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
		t.Fatalf("wrong text header: %v", hdr)
	}
	if body := readN(t, dev, int(n)); string(body) != "olá" {
		t.Fatalf("text = %q", body)
	}
}

// type(1) x(4) y(4) w(2) h(2) hscroll(2) vscroll(2) buttons(4) = 21 bytes
func TestScrollMessage(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.Scroll(0.5, 0.5, -2)
	b := readN(t, dev, 21)
	if b[0] != ctrlScroll {
		t.Fatalf("type = %d", b[0])
	}
	if v := int16(binary.BigEndian.Uint16(b[15:17])); v >= 0 {
		t.Fatalf("scrolling down should be negative, got %d", v)
	}
}

func TestResetVideoMessage(t *testing.T) {
	s, dev := streamWithPipe(t, 448, 1024)
	go s.ResetVideo()
	if b := readN(t, dev, 1); b[0] != ctrlResetVideo {
		t.Fatalf("type = %d, want %d", b[0], ctrlResetVideo)
	}
}

// Whoever joins a stream with a long GOP receives the cache and the agent requests a new keyframe
// (before, the browser got stuck decoding hundreds of frames and the video froze).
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
		t.Fatalf("subscription received %d messages, want 43", got)
	}
	if b := readN(t, deviceSide, 1); b[0] != ctrlResetVideo {
		t.Fatalf("expected a keyframe request (RESET_VIDEO), got %d", b[0])
	}
}

// Regression for the Samsung crash: the server command line must fit in the ~255-byte buffer.
func TestServerCmdlineFitsSamsungLimit(t *testing.T) {
	for _, cfg := range []Config{
		{MaxSize: 1024, BitRate: 3_000_000},
		{MaxSize: 4096, BitRate: 100_000_000, MaxFPS: 120}, // reasonable maximum values
	} {
		for _, virtual := range []bool{false, true} {
			if virtual { // profile preparation: a virtual display without audio must fit too
				if l := strings.Join(serverArgs(0x7fffffff, cfg, true, false, false), " "); len(l) > maxServerCmdline {
					t.Fatalf("preparation cmdline with %d bytes (limit %d): %s", len(l), maxServerCmdline, l)
				}
			}
			line := strings.Join(serverArgs(0x7fffffff, cfg, virtual, false, virtual), " ")
			if len(line) > maxServerCmdline {
				t.Fatalf("cmdline with %d bytes (limit %d): %s", len(line), maxServerCmdline, line)
			}
			for _, banned := range []string{"CLASSPATH", "video_encoder", "send_", "log_level", "cleanup=", "power_on=", "control="} {
				if strings.Contains(line, banned) {
					t.Fatalf("redundant option %q in the line: %s", banned, line)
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
	if !has(serverArgs(1, cfg, false, false, false), "audio=false") {
		t.Error("lab should run without audio")
	}
	if has(serverArgs(1, cfg, true, false, true), "audio=false") {
		t.Error("session (virtual display) should have audio")
	}
	main := serverArgs(1, cfg, false, true, true)
	if has(main, "audio=false") || !has(main, "stay_awake=true") || has(main, "new_display=") {
		t.Errorf("dedicated phone session: main display, with audio, screen kept on: %v", main)
	}
	if l := strings.Join(serverArgs(0x7fffffff, Config{MaxSize: 4096, BitRate: 100_000_000, MaxFPS: 120}, false, true, true), " "); len(l) > maxServerCmdline {
		t.Fatalf("dedicated cmdline with %d bytes (limit %d): %s", len(l), maxServerCmdline, l)
	}
}
