package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	mrand "math/rand/v2"
	"net"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Integração com o scrcpy-server (Apache 2.0), protocolo da versão 5.0.1:
// https://github.com/Genymobile/scrcpy/blob/v5.0.1/doc/develop.md#protocol
// O servidor roda no aparelho, captura a tela com MediaCodec (H.264) e injeta toques.
// O agente lê o stream bruto e repassa por WebSocket para os navegadores.

const (
	remoteJar      = "/data/local/tmp/realcloud-scrcpy.jar"
	flagSession    = uint64(1) << 63
	flagConfig     = uint64(1) << 62
	flagKeyFrame   = uint64(1) << 61
	ptsMask        = flagKeyFrame - 1
	maxGOPPackets  = 900
	stopGrace      = 15 * time.Second
	subBufferMsgs  = 1024
	ctrlTouch      = 2
	ctrlKey        = 0
	ctrlText       = 1
	ctrlScroll     = 3
	ctrlBackOrOn   = 4
	ctrlStartApp   = 16
	ctrlResetVideo = 17
	ctrlSetBitRate = 200 // Real Cloud (android/scrcpy-server): [200][bps u32] muda o bitrate com o encoder rodando
	ctrlSetClip    = 9   // SET_CLIPBOARD: [9][seq u64][paste u8][len u32][texto]
	devMsgClip     = 0   // do aparelho: área de transferência mudou [0][len u32][texto]
	devMsgClipAck  = 1   // [1][seq u64]
	devMsgUHID     = 2   // [2][id u16][len u16][dados]
	clipMax        = 64 << 10
)

// Msg vai para o navegador: texto (JSON) ou binário (pacote de vídeo).
type Msg struct {
	Text   []byte
	Binary []byte
}

type Sub struct {
	C      chan Msg
	closed bool
}

type Stream struct {
	serial string
	mgr    *StreamManager

	mu      sync.Mutex
	subs    map[*Sub]struct{}
	name    string
	width   int
	height  int
	config  []byte      // último pacote de configuração (SPS/PPS)
	kicking atomic.Bool // KickIfIdle rodando (um por stream)
	aconfig []byte      // configuração do áudio (OpusHead), já no formato do WS
	acodec  string      // "opus" quando o aparelho manda áudio
	gop     [][]byte    // pacotes desde o último keyframe, já no formato do WS
	running bool
	stopT   *time.Timer

	stopCh chan struct{} // fechado quando alguém pede para parar o stream

	ctrlMu sync.Mutex
	ctrl   net.Conn
	cancel context.CancelFunc

	// tela virtual (aparelho de host em sessão): o locatário usa uma tela que só existe no vídeo
	virtual   bool
	displayID int // id da tela virtual no Android, lido do log do servidor
}

type StreamManager struct {
	adb    *ADB
	cfg    Config
	mu     sync.Mutex
	stream map[string]*Stream

	// Virtual decide, a cada início do servidor, se o vídeo vem de uma tela virtual.
	Virtual func(serial string) bool
	// Audio decide se a tela virtual leva som (só a sessão; o preparo do perfil não, para não
	// silenciar o alto-falante do host). nil = sempre que for tela virtual.
	Audio func(serial string) bool
	// OnReady roda quando o controle conecta (abre o primeiro app na tela virtual).
	OnReady func(serial string, s *Stream)
}

var newDisplayRe = regexp.MustCompile(`New display: .*\(id=(\d+)\)`)

// Restart derruba o stream atual; os navegadores reconectam e o próximo início escolhe o modo
// de novo (tela principal ou virtual). Usado ao abrir e ao fechar sessão em aparelho de host.
func (m *StreamManager) Restart(serial string) {
	if s := m.Get(serial); s != nil {
		s.stop()
	}
}

// Display devolve se o stream usa tela virtual e o id dela (0 = ainda não criada).
func (s *Stream) Display() (virtual bool, id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.virtual, s.displayID
}

func NewStreamManager(adb *ADB, cfg Config) *StreamManager {
	return &StreamManager{adb: adb, cfg: cfg, stream: map[string]*Stream{}}
}

func (m *StreamManager) Info(serial string) (running bool, viewers int) {
	m.mu.Lock()
	s := m.stream[serial]
	m.mu.Unlock()
	if s == nil {
		return false, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running, len(s.subs)
}

// Subscribe devolve uma assinatura do vídeo do aparelho, iniciando o scrcpy se preciso.
func (m *StreamManager) Subscribe(serial string) *Sub {
	m.mu.Lock()
	s, ok := m.stream[serial]
	if !ok {
		s = &Stream{serial: serial, mgr: m, subs: map[*Sub]struct{}{}}
		m.stream[serial] = s
	}
	m.mu.Unlock()

	sub := &Sub{C: make(chan Msg, subBufferMsgs)}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	if s.stopT != nil {
		s.stopT.Stop()
		s.stopT = nil
	}
	// quem chega depois recebe o estado atual e o GOP em cache, pra imagem aparecer na hora
	if s.running {
		if s.name != "" {
			sub.C <- Msg{Text: jsonMsg(map[string]any{"type": "meta", "name": s.name, "codec": "h264"})}
		}
		if s.width > 0 {
			sub.C <- Msg{Text: jsonMsg(map[string]any{"type": "session", "width": s.width, "height": s.height})}
		}
		if s.config != nil {
			sub.C <- Msg{Binary: s.config}
		}
		if s.aconfig != nil {
			sub.C <- Msg{Text: jsonMsg(map[string]any{"type": "audio", "codec": s.acodec})}
			sub.C <- Msg{Binary: s.aconfig}
		}
		for _, p := range s.gop {
			if len(sub.C) < cap(sub.C)-1 {
				sub.C <- Msg{Binary: p}
			}
		}
		// GOP longo (tela parada há tempo) faz o navegador decodificar centenas de quadros pra
		// chegar na imagem atual. Pede um keyframe novo ao aparelho: quem entra vê a tela na hora.
		if len(s.gop) > 30 {
			go s.ResetVideo()
		}
	}
	start := !s.running
	if start {
		s.running = true
		s.stopCh = make(chan struct{})
	}
	s.mu.Unlock()

	if start {
		go s.run()
	}
	return sub
}

func (m *StreamManager) Unsubscribe(serial string, sub *Sub) {
	m.mu.Lock()
	s := m.stream[serial]
	m.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.subs[sub]; !ok {
		return
	}
	delete(s.subs, sub)
	if !sub.closed {
		sub.closed = true
		close(sub.C)
	}
	if len(s.subs) == 0 && s.running && s.stopT == nil {
		s.stopT = time.AfterFunc(stopGrace, func() {
			s.mu.Lock()
			idle := len(s.subs) == 0
			s.mu.Unlock()
			if idle {
				s.stop()
			}
		})
	}
}

// StopAll encerra todos os streams (desligamento do agente).
func (m *StreamManager) StopAll() {
	m.mu.Lock()
	list := make([]*Stream, 0, len(m.stream))
	for _, s := range m.stream {
		list = append(list, s)
	}
	m.mu.Unlock()
	for _, s := range list {
		s.stop()
	}
}

func jsonMsg(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (s *Stream) broadcast(msg Msg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		if sub.closed {
			continue
		}
		select {
		case sub.C <- msg:
		default:
			// cliente lento: derruba a assinatura; o navegador reconecta e recebe um GOP novo
			sub.closed = true
			close(sub.C)
			delete(s.subs, sub)
		}
	}
}

func (s *Stream) stopped() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopCh == nil {
		s.stopCh = make(chan struct{})
	}
	return s.stopCh
}

func (s *Stream) isStopping() bool {
	select {
	case <-s.stopped():
		return true
	default:
		return false
	}
}

func (s *Stream) stop() {
	s.mu.Lock()
	cancel := s.cancel
	if s.stopCh == nil {
		s.stopCh = make(chan struct{})
	}
	select {
	case <-s.stopCh:
	default:
		close(s.stopCh)
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Stream) run() {
	// até 3 tentativas para falhas transitórias no início (aparelho reconectando, encoder ocupado)
	var got bool
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			log.Printf("%s: tentativa %d falhou (%v); tentando de novo", s.serial, attempt, err)
			select {
			case <-time.After(time.Duration(1500*attempt) * time.Millisecond):
			case <-s.stopped():
				attempt = 3
				continue
			}
		}
		got, err = s.session()
		if got || s.isStopping() {
			break
		}
		if err != nil && (strings.Contains(err.Error(), "enviar scrcpy-server") || strings.Contains(err.Error(), "adb forward")) {
			break // problema de USB/adb: o navegador reconecta quando o aparelho voltar
		}
	}
	if err != nil {
		log.Printf("%s: stream encerrado: %v", s.serial, err)
	}
	reason := "encerrado"
	if err != nil {
		reason = err.Error()
	}
	s.broadcast(Msg{Text: jsonMsg(map[string]any{"type": "ended", "reason": reason})})
	s.mu.Lock()
	s.running = false
	s.config, s.gop, s.width, s.height = nil, nil, 0, 0
	s.virtual, s.displayID = false, 0 // a tela virtual morreu com o servidor: ninguém abre app nela
	s.aconfig, s.acodec = nil, ""
	for sub := range s.subs {
		if !sub.closed {
			sub.closed = true
			close(sub.C)
		}
		delete(s.subs, sub)
	}
	s.mu.Unlock()
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// session roda um scrcpy-server até ele cair. got indica se algum quadro chegou.
func (s *Stream) session() (got bool, err error) {
	m := s.mgr
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancel = cancel
	s.mu.Unlock()
	defer cancel()

	// envia o .jar a cada início: com cleanup=true o próprio servidor apaga o arquivo ao sair
	if _, err := m.adb.Run(ctx, s.serial, 60*time.Second, "push", m.cfg.ScrcpyServer, remoteJar); err != nil {
		return got, fmt.Errorf("enviar scrcpy-server: %w", err)
	}

	scid := mrand.Int32N(math.MaxInt32)
	socket := fmt.Sprintf("scrcpy_%08x", scid)
	port, err := freePort()
	if err != nil {
		return got, err
	}
	if _, err := m.adb.Run(ctx, s.serial, 10*time.Second, "forward", fmt.Sprintf("tcp:%d", port), "localabstract:"+socket); err != nil {
		return got, fmt.Errorf("adb forward: %w", err)
	}
	defer m.adb.Run(context.Background(), s.serial, 5*time.Second, "forward", "--remove", fmt.Sprintf("tcp:%d", port))

	virtual := m.Virtual != nil && m.Virtual(s.serial)
	withAudio := virtual && (m.Audio == nil || m.Audio(s.serial))
	s.mu.Lock()
	s.virtual, s.displayID = virtual, 0
	s.mu.Unlock()
	args := serverArgs(scid, m.cfg, virtual, withAudio)
	cmd := noWindow(exec.CommandContext(ctx, m.adb.Bin, "-s", s.serial, "shell", "CLASSPATH="+remoteJar+" "+strings.Join(args, " ")))
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return got, fmt.Errorf("iniciar scrcpy-server: %w", err)
	}
	serverDone := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			line := sc.Text()
			if mm := newDisplayRe.FindStringSubmatch(line); mm != nil {
				id, _ := strconv.Atoi(mm[1])
				s.mu.Lock()
				s.displayID = id
				s.mu.Unlock()
			}
			log.Printf("%s [scrcpy] %s", s.serial, line)
		}
		serverDone <- cmd.Wait()
	}()
	defer func() {
		cancel()
		select {
		case <-serverDone:
		case <-time.After(3 * time.Second):
		}
	}()

	video, err := connectWithDummy(ctx, port, serverDone)
	if err != nil {
		return got, err
	}
	defer video.Close()
	// ordem dos sockets no scrcpy: vídeo, áudio (se ligado), controle
	var audio net.Conn
	if withAudio {
		audio, err = net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
		if err != nil {
			return got, fmt.Errorf("socket de áudio: %w", err)
		}
		defer audio.Close()
	}
	ctrl, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		return got, fmt.Errorf("socket de controle: %w", err)
	}
	defer ctrl.Close()
	s.ctrlMu.Lock()
	s.ctrl = ctrl
	s.ctrlMu.Unlock()
	defer func() {
		s.ctrlMu.Lock()
		s.ctrl = nil
		s.ctrlMu.Unlock()
	}()
	// mensagens do aparelho (área de transferência do usuário 0 etc.): lidas e descartadas
	go s.readDeviceMsgs(ctrl)
	go func() {
		<-ctx.Done()
		video.Close()
		ctrl.Close()
		if audio != nil {
			audio.Close()
		}
	}()
	if audio != nil {
		go s.readAudio(ctx, audio)
	}

	r := bufio.NewReaderSize(video, 1<<20)
	nameBuf := make([]byte, 64)
	if _, err := io.ReadFull(r, nameBuf); err != nil {
		return got, fmt.Errorf("ler nome do aparelho: %w", err)
	}
	name := strings.TrimRight(string(nameBuf), "\x00")
	codec := make([]byte, 4)
	if _, err := io.ReadFull(r, codec); err != nil {
		return got, fmt.Errorf("ler codec: %w", err)
	}
	if string(codec) != "h264" {
		return got, fmt.Errorf("codec inesperado: %q", codec)
	}
	s.mu.Lock()
	s.name = name
	s.mu.Unlock()
	s.broadcast(Msg{Text: jsonMsg(map[string]any{"type": "meta", "name": name, "codec": "h264"})})
	log.Printf("%s: stream iniciado (%s) na porta %d%s", s.serial, name, port, map[bool]string{true: " · tela virtual"}[virtual])
	if m.OnReady != nil {
		go m.OnReady(s.serial, s)
	}

	hdr := make([]byte, 12)
	for {
		if _, err := io.ReadFull(r, hdr); err != nil {
			if ctx.Err() != nil {
				return got, nil
			}
			return got, fmt.Errorf("ler cabeçalho: %w", err)
		}
		ptsFlags := binary.BigEndian.Uint64(hdr[0:8])
		if ptsFlags&flagSession != 0 {
			w := int(binary.BigEndian.Uint32(hdr[4:8]))
			h := int(binary.BigEndian.Uint32(hdr[8:12]))
			s.mu.Lock()
			s.width, s.height = w, h
			s.config, s.gop = nil, nil
			s.mu.Unlock()
			s.broadcast(Msg{Text: jsonMsg(map[string]any{"type": "session", "width": w, "height": h})})
			continue
		}
		size := binary.BigEndian.Uint32(hdr[8:12])
		if size > 16<<20 {
			return got, fmt.Errorf("pacote grande demais: %d", size)
		}
		// formato no WS: [flags 1B][pts 8B][payload]; flags: 1 = config, 2 = keyframe
		pkt := make([]byte, 9+size)
		if _, err := io.ReadFull(r, pkt[9:]); err != nil {
			return got, fmt.Errorf("ler pacote: %w", err)
		}
		var flags byte
		if ptsFlags&flagConfig != 0 {
			flags |= 1
		}
		if ptsFlags&flagKeyFrame != 0 {
			flags |= 2
		}
		pkt[0] = flags
		binary.BigEndian.PutUint64(pkt[1:9], ptsFlags&ptsMask)

		s.mu.Lock()
		switch {
		case flags&1 != 0:
			s.config = pkt
			s.gop = nil
		case flags&2 != 0:
			s.gop = [][]byte{pkt}
		case len(s.gop) > 0 && len(s.gop) < maxGOPPackets:
			s.gop = append(s.gop, pkt)
		}
		s.mu.Unlock()
		got = true
		s.broadcast(Msg{Binary: pkt})
	}
}

const (
	audioDisabled = 0 // aparelho sem captura de áudio (Android < 11)
	audioError    = 1 // a captura falhou no aparelho
	wsAudio       = 4 // flag do pacote de áudio no WS (somada a 1 quando é a configuração)
)

// readAudio lê o socket de áudio do scrcpy-server: id do codec (u32) e depois pacotes com o mesmo
// cabeçalho de 12 bytes do vídeo. Falha no áudio não derruba o vídeo.
func (s *Stream) readAudio(ctx context.Context, conn net.Conn) {
	r := bufio.NewReaderSize(conn, 64<<10)
	id := make([]byte, 4)
	if _, err := io.ReadFull(r, id); err != nil {
		if ctx.Err() == nil {
			log.Printf("%s: áudio: ler codec: %v", s.serial, err)
		}
		return
	}
	switch v := binary.BigEndian.Uint32(id); {
	case v == audioDisabled:
		log.Printf("%s: áudio indisponível neste aparelho (Android 11+ é necessário)", s.serial)
		return
	case v == audioError:
		log.Printf("%s: áudio: a captura falhou no aparelho", s.serial)
		return
	case string(id) != "opus":
		log.Printf("%s: áudio: codec inesperado %q", s.serial, id)
		return
	}
	log.Printf("%s: áudio ligado (opus)", s.serial)
	s.mu.Lock()
	s.acodec = "opus"
	s.mu.Unlock()
	s.broadcast(Msg{Text: jsonMsg(map[string]any{"type": "audio", "codec": "opus"})})

	hdr := make([]byte, 12)
	for {
		if _, err := io.ReadFull(r, hdr); err != nil {
			if ctx.Err() == nil {
				log.Printf("%s: áudio encerrado: %v", s.serial, err)
			}
			return
		}
		ptsFlags := binary.BigEndian.Uint64(hdr[0:8])
		size := binary.BigEndian.Uint32(hdr[8:12])
		if size > 1<<20 {
			log.Printf("%s: áudio: pacote grande demais: %d", s.serial, size)
			return
		}
		pkt := make([]byte, 9+size)
		if _, err := io.ReadFull(r, pkt[9:]); err != nil {
			return
		}
		pkt[0] = wsAudio
		if ptsFlags&flagConfig != 0 {
			pkt[0] |= 1
		}
		binary.BigEndian.PutUint64(pkt[1:9], ptsFlags&ptsMask)
		if pkt[0]&1 != 0 {
			s.mu.Lock()
			s.aconfig = pkt
			s.mu.Unlock()
		}
		s.broadcast(Msg{Binary: pkt})
	}
}

// connectWithDummy conecta no túnel e espera o byte de confirmação do servidor.
// Com adb forward a conexão TCP abre mesmo sem servidor do outro lado, por isso o byte.
func connectWithDummy(ctx context.Context, port int, serverDone <-chan error) (net.Conn, error) {
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-serverDone:
			return nil, fmt.Errorf("scrcpy-server saiu antes de conectar: %v", err)
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err == nil {
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			b := make([]byte, 1)
			if _, err = io.ReadFull(c, b); err == nil {
				c.SetReadDeadline(time.Time{})
				return c, nil
			}
			c.Close()
		}
		time.Sleep(150 * time.Millisecond)
	}
	return nil, errors.New("scrcpy-server não respondeu no túnel")
}

/* ---------- mensagens de controle ---------- */

func (s *Stream) sendCtrl(b []byte) error {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.ctrl == nil {
		return errors.New("controle indisponível")
	}
	s.ctrl.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err := s.ctrl.Write(b)
	return err
}

func (s *Stream) size() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.width, s.height
}

// Touch recebe coordenadas normalizadas (0..1) e converte pro tamanho atual do vídeo.
func (s *Stream) Touch(action byte, pointerID int64, nx, ny float64) error {
	w, h := s.size()
	if w == 0 {
		return errors.New("vídeo ainda não iniciou")
	}
	b := make([]byte, 32)
	b[0] = ctrlTouch
	b[1] = action
	binary.BigEndian.PutUint64(b[2:10], uint64(pointerID))
	binary.BigEndian.PutUint32(b[10:14], uint32(int32(clamp01(nx)*float64(w))))
	binary.BigEndian.PutUint32(b[14:18], uint32(int32(clamp01(ny)*float64(h))))
	binary.BigEndian.PutUint16(b[18:20], uint16(w))
	binary.BigEndian.PutUint16(b[20:22], uint16(h))
	var pressure uint16 = 0xffff
	if action == 1 { // ACTION_UP
		pressure = 0
	}
	binary.BigEndian.PutUint16(b[22:24], pressure)
	// action_button e buttons = 0: evento de dedo, não de mouse
	return s.sendCtrl(b)
}

func (s *Stream) Key(action byte, keycode int32) error {
	b := make([]byte, 14)
	b[0] = ctrlKey
	b[1] = action
	binary.BigEndian.PutUint32(b[2:6], uint32(keycode))
	return s.sendCtrl(b)
}

// KeyMeta manda a tecla com modificadores (ex.: Ctrl+C = KEYCODE_C com metaCtrl).
func (s *Stream) KeyMeta(action byte, keycode int32, meta uint32) error {
	b := make([]byte, 14)
	b[0] = ctrlKey
	b[1] = action
	binary.BigEndian.PutUint32(b[2:6], uint32(keycode))
	binary.BigEndian.PutUint32(b[10:14], meta)
	return s.sendCtrl(b)
}

// metaCtrl: META_CTRL_ON | META_CTRL_LEFT_ON (android.view.KeyEvent)
const metaCtrl = 0x1000 | 0x2000

// Press envia DOWN + UP.
func (s *Stream) Press(keycode int32) error {
	if err := s.Key(0, keycode); err != nil {
		return err
	}
	return s.Key(1, keycode)
}

func (s *Stream) Text(text string) error {
	if len(text) > 300 {
		text = text[:300]
	}
	b := make([]byte, 5+len(text))
	b[0] = ctrlText
	binary.BigEndian.PutUint32(b[1:5], uint32(len(text)))
	copy(b[5:], text)
	return s.sendCtrl(b)
}

func (s *Stream) Scroll(nx, ny, vscroll float64) error {
	w, h := s.size()
	if w == 0 {
		return errors.New("vídeo ainda não iniciou")
	}
	b := make([]byte, 21)
	b[0] = ctrlScroll
	binary.BigEndian.PutUint32(b[1:5], uint32(int32(clamp01(nx)*float64(w))))
	binary.BigEndian.PutUint32(b[5:9], uint32(int32(clamp01(ny)*float64(h))))
	binary.BigEndian.PutUint16(b[9:11], uint16(w))
	binary.BigEndian.PutUint16(b[11:13], uint16(h))
	// i16 em ponto fixo, faixa real [-16, 16]
	v := math.Max(-16, math.Min(16, vscroll)) / 16
	binary.BigEndian.PutUint16(b[15:17], uint16(int16(math.Max(-32768, math.Min(32767, v*32768)))))
	return s.sendCtrl(b)
}

func (s *Stream) ResetVideo() error { return s.sendCtrl([]byte{ctrlResetVideo}) }

// SetBitRate muda o bitrate do vídeo sem reiniciar a captura (scrcpy-server da Real Cloud).
func (s *Stream) SetBitRate(bps int) error {
	b := make([]byte, 5)
	b[0] = ctrlSetBitRate
	binary.BigEndian.PutUint32(b[1:], uint32(bps))
	return s.sendCtrl(b)
}

// Paste põe o texto na área de transferência do celular e cola onde estiver o foco (Unicode
// completo, ao contrário de Text, que digita tecla por tecla e só entende o que o teclado tem).
func (s *Stream) Paste(text string) error {
	if len(text) > clipMax {
		return fmt.Errorf("texto grande demais para colar (%d KB, máximo %d KB)", len(text)>>10, clipMax>>10)
	}
	b := make([]byte, 14+len(text))
	b[0] = ctrlSetClip
	// b[1:9] sequência 0: sem confirmação
	b[9] = 1 // cola depois de pôr na área de transferência
	binary.BigEndian.PutUint32(b[10:14], uint32(len(text)))
	copy(b[14:], text)
	return s.sendCtrl(b)
}

// readDeviceMsgs lê (e descarta) o que o scrcpy-server manda pelo canal de controle. A área de
// transferência nunca vai para o navegador: seria a do usuário 0, a do host.
func (s *Stream) readDeviceMsgs(ctrl io.Reader) {
	r := bufio.NewReader(ctrl)
	for {
		t, err := r.ReadByte()
		if err != nil {
			return
		}
		switch t {
		case devMsgClip:
			var n uint32
			if binary.Read(r, binary.BigEndian, &n) != nil || n > 1<<20 {
				return
			}
			if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
				return
			}
		case devMsgClipAck:
			if _, err := io.ReadFull(r, make([]byte, 8)); err != nil {
				return
			}
		case devMsgUHID:
			var hdr [4]byte
			if _, err := io.ReadFull(r, hdr[:]); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, r, int64(binary.BigEndian.Uint16(hdr[2:4]))); err != nil {
				return
			}
		default:
			io.Copy(io.Discard, r) // tipo desconhecido: não dá para saber o tamanho; só esvazia
			return
		}
	}
}

// KickIfIdle: no A06 (encoder MediaTek) a tela virtual às vezes não gera quadro nenhum depois que
// o app abre (achado pelo smoke test: ~metade das vezes) e o locatário ficaria em "Conectando".
// Se até `after` nenhum quadro chegou, reinicia a captura (RESET_VIDEO), até 3 vezes. Um por stream:
// abrir dois apps seguidos não dobra os reinícios. (Mais tentativas não ajudaram: com o celular sem
// memória, o app demora a desenhar e reiniciar a captura não adianta; 08/12/2026.)
func (s *Stream) KickIfIdle(after time.Duration) {
	if !s.kicking.CompareAndSwap(false, true) {
		return
	}
	defer s.kicking.Store(false)
	for i := 0; i < 3; i++ {
		time.Sleep(after)
		s.mu.Lock()
		got, running := s.config != nil, s.running
		s.mu.Unlock()
		if got || !running {
			return
		}
		log.Printf("%s: tela virtual sem quadros; reiniciando a captura (%d)", s.serial, i+1)
		if err := s.ResetVideo(); err != nil {
			return
		}
	}
}

// StartApp abre um app pelo pacote. Na tela virtual é o único jeito de abrir algo: ela não tem
// tela inicial.
func (s *Stream) StartApp(pkg string) error {
	if !packageRe.MatchString(pkg) || len(pkg) > 255 {
		return fmt.Errorf("pacote inválido %q", pkg)
	}
	b := make([]byte, 2+len(pkg))
	b[0] = ctrlStartApp
	b[1] = byte(len(pkg))
	copy(b[2:], pkg)
	return s.sendCtrl(b)
}

func clamp01(v float64) float64 { return math.Max(0, math.Min(1, v)) }

// Get devolve o stream ativo do aparelho, se houver.
func (m *StreamManager) Get(serial string) *Stream {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stream[serial]
}

// maxServerCmdline: em aparelhos Samsung, o libsfplugin_ccodec copia /proc/<pid>/cmdline para um
// buffer de ~255 bytes na pilha ao configurar o encoder; acima disso o processo aborta com
// "stack corruption detected (-fstack-protector)". Relatos e correções em outros projetos:
// https://github.com/expo/expo-device-hub/issues/380 · https://github.com/XRSec/Screen-Remote/issues/24
const maxServerCmdline = 240

// serverArgs monta a linha do app_process só com o que difere do padrão do scrcpy-server 5.0.1
// (padrões: log_level=info, video_codec=h264, control=true, cleanup=true, power_on=true, send_*=true).
// O CLASSPATH vai como variável de ambiente e não conta no cmdline.
func serverArgs(scid int32, cfg Config, virtual, withAudio bool) []string {
	args := []string{
		"app_process", "/", "com.genymobile.scrcpy.Server", scrcpyVersion,
		fmt.Sprintf("scid=%08x", scid), "tunnel_forward=true",
		fmt.Sprintf("max_size=%d", cfg.MaxSize), fmt.Sprintf("video_bit_rate=%d", cfg.BitRate),
		// nunca sincroniza: o scrcpy só enxerga a área de transferência do usuário 0 (a do host);
		// a do perfil da sessão não chega a ele (copiar do celular: pendente, ver ROADMAP)
		"clipboard_autosync=false",
	}
	if !virtual {
		// laboratório: sem áudio. Na sessão (tela virtual) o áudio fica no padrão do scrcpy:
		// Opus, fonte "output", que também tira o som do alto-falante do celular do host.
		// Na tela virtual quem mantém a tela acesa é a splash (FLAG_KEEP_SCREEN_ON); economiza
		// bytes da linha de comando para o teclado na tela virtual caber no limite dos Samsung.
		args = append(args, "audio=false", "stay_awake=true")
	}
	if cfg.VideoCodecOpts != "" {
		args = append(args, "video_codec_options="+cfg.VideoCodecOpts)
	}
	// max_fps vira uma opção extra do encoder (KEY_MAX_FPS_TO_ENCODER); só manda se configurado
	if cfg.MaxFPS > 0 {
		args = append(args, fmt.Sprintf("max_fps=%d", cfg.MaxFPS))
	}
	if virtual && !withAudio {
		args = append(args, "audio=false") // preparo do perfil: sem tirar o som do host
	}
	if virtual {
		// tela virtual do tamanho e densidade da principal, sem barra de status nem tela inicial;
		// ao fechar, o conteúdo dela é destruído (padrão), nada vai para a tela do host.
		// Teclado na própria tela virtual: sem isso o Android abre o teclado na tela física, por
		// cima da splash (o host veria o que o locatário digita nas sugestões do teclado).
		args = append(args, "new_display=", "vd_system_decorations=false", "display_ime_policy=local")
	}
	return args
}
