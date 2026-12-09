package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// MCP local (http://127.0.0.1:7070/mcp): o Claude (ou outro cliente MCP) de quem roda o agente no
// próprio computador controla os PRÓPRIOS celulares, direto na tela de verdade, sem conta e sem
// plataforma. Ferramentas com os nomes do mobile-mcp (mobile_*), posições em pixels da tela.
//
// Só vale em celular que não é de aluguel: agente sem plataforma (`realagent mcp` ou sem
// -platform-url) ou celular em modo depuração. Celular com sessão de quem aluga nunca.
//
// Segurança: só conexões do próprio computador (loopback), Host de localhost (contra DNS
// rebinding) e sem Origin de site (um site aberto no navegador não consegue mandar comandos).

const mcpProtocol = "2025-06-18"

type localMCP struct {
	reg      *Registry
	adb      *ADB
	platform bool // agente ligado à plataforma: só celulares em modo depuração
}

func newLocalMCP(reg *Registry, adb *ADB, platform bool) *localMCP {
	return &localMCP{reg: reg, adb: adb, platform: platform}
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

var (
	propDevice = map[string]any{"type": "string", "description": "Device serial from mobile_list_available_devices (optional when only one device is available)"}
	propX      = map[string]any{"type": "number", "description": "X in screen pixels"}
	propY      = map[string]any{"type": "number", "description": "Y in screen pixels"}
)

var localTools = []mcpTool{
	{"mobile_list_available_devices", "List the Android phones plugged into this computer and whether they can be controlled.", schema(map[string]any{})},
	{"mobile_get_screen_size", "Screen size of the device in pixels.", schema(map[string]any{"device": propDevice})},
	{"mobile_take_screenshot", "Screenshot of the device screen (JPEG). Coordinates for taps are in screen pixels; mobile_list_elements_on_screen gives exact ones.", schema(map[string]any{"device": propDevice})},
	{"mobile_list_elements_on_screen", "Elements on screen (text, description, id) with the center coordinates to tap. Takes 1–5 s.", schema(map[string]any{"device": propDevice})},
	{"mobile_list_apps", "Apps that can be launched (package names).", schema(map[string]any{"device": propDevice})},
	{"mobile_launch_app", "Open an app by package name.", schema(map[string]any{"device": propDevice, "packageName": map[string]any{"type": "string"}}, "packageName")},
	{"mobile_open_url", "Open an http(s) URL on the device.", schema(map[string]any{"device": propDevice, "url": map[string]any{"type": "string"}}, "url")},
	{"mobile_click_on_screen_at_coordinates", "Tap at a point.", schema(map[string]any{"device": propDevice, "x": propX, "y": propY}, "x", "y")},
	{"mobile_double_tap_on_screen", "Double tap at a point.", schema(map[string]any{"device": propDevice, "x": propX, "y": propY}, "x", "y")},
	{"mobile_long_press_on_screen_at_coordinates", "Long press at a point.", schema(map[string]any{"device": propDevice, "x": propX, "y": propY, "duration": map[string]any{"type": "number", "description": "milliseconds, default 800"}}, "x", "y")},
	{"mobile_swipe_on_screen", "Swipe: the finger moves in `direction` (up scrolls the content down).", schema(map[string]any{"device": propDevice, "direction": map[string]any{"type": "string", "enum": []string{"up", "down", "left", "right"}}, "x": propX, "y": propY, "distance": map[string]any{"type": "number", "description": "pixels, default 40% of the screen"}}, "direction")},
	{"mobile_type_keys", "Type text into the focused field (ASCII only: letters, digits, punctuation). submit presses Enter after.", schema(map[string]any{"device": propDevice, "text": map[string]any{"type": "string"}, "submit": map[string]any{"type": "boolean"}}, "text")},
	{"mobile_press_button", "Press a button: BACK, HOME, APP_SWITCH, ENTER, DEL, VOLUME_UP, VOLUME_DOWN, DPAD_UP, DPAD_DOWN, DPAD_LEFT, DPAD_RIGHT, DPAD_CENTER.", schema(map[string]any{"device": propDevice, "button": map[string]any{"type": "string"}}, "button")},
}

var buttonCodes = map[string]int{
	"BACK": 4, "HOME": 3, "APP_SWITCH": 187, "ENTER": 66, "DEL": 67, "VOLUME_UP": 24, "VOLUME_DOWN": 25,
	"DPAD_UP": 19, "DPAD_DOWN": 20, "DPAD_LEFT": 21, "DPAD_RIGHT": 22, "DPAD_CENTER": 23,
}

// localRequestOK: só o próprio computador, Host de localhost e nenhum site de navegador.
func localRequestOK(r *http.Request) error {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("MCP local só aceita conexões deste computador")
	}
	h := r.Host
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	h = strings.Trim(h, "[]")
	if h != "localhost" && !(net.ParseIP(h) != nil && net.ParseIP(h).IsLoopback()) {
		return errors.New("Host inválido para o MCP local")
	}
	if o := r.Header.Get("Origin"); o != "" {
		return errors.New("MCP local não aceita pedidos de sites (Origin)")
	}
	return nil
}

type rpcReq struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (m *localMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := localRequestOK(r); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "MCP: use POST (Streamable HTTP, respostas JSON)", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "corpo inválido", http.StatusBadRequest)
		return
	}
	out := m.handle(r.Context(), body)
	if out == nil { // notificação
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

// handle responde uma mensagem JSON-RPC (nil = notificação, sem resposta). Usado pelo HTTP e pelo stdio.
func (m *localMCP) handle(ctx context.Context, body []byte) []byte {
	var req rpcReq
	if err := json.Unmarshal(body, &req); err != nil {
		return rpcBytes(nil, nil, &rpcError{-32700, "parse error"})
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return nil
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		v := p.ProtocolVersion
		if v == "" {
			v = mcpProtocol
		}
		return rpcBytes(req.ID, map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "realagent", "version": agentVersion},
			"instructions":    "Controls the Android phones plugged into this computer over USB (adb), on the real screen. Start with mobile_list_available_devices, then mobile_take_screenshot or mobile_list_elements_on_screen, and tap/swipe/type in screen pixels. Do not use it for fake engagement or mass account creation.",
		}, nil)
	case "ping":
		return rpcBytes(req.ID, map[string]any{}, nil)
	case "tools/list":
		return rpcBytes(req.ID, map[string]any{"tools": localTools}, nil)
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return rpcBytes(req.ID, nil, &rpcError{-32602, "invalid params"})
		}
		known := false
		for _, t := range localTools {
			known = known || t.Name == p.Name
		}
		if !known {
			return rpcBytes(req.ID, nil, &rpcError{-32602, "unknown tool " + p.Name})
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		content, err := m.call(cctx, p.Name, p.Arguments)
		if err != nil {
			// erro da ferramenta volta como resultado (o modelo lê e corrige)
			return rpcBytes(req.ID, map[string]any{"content": []any{textContent(err.Error())}, "isError": true}, nil)
		}
		return rpcBytes(req.ID, map[string]any{"content": content}, nil)
	}
	return rpcBytes(req.ID, nil, &rpcError{-32601, "method not found: " + req.Method})
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func rpcBytes(id json.RawMessage, result any, e *rpcError) []byte {
	out := map[string]any{"jsonrpc": "2.0", "id": id}
	if id == nil {
		out["id"] = nil
	}
	if e != nil {
		out["error"] = e
	} else {
		out["result"] = result
	}
	b, _ := json.Marshal(out)
	return b
}

// serveMCPStdio: MCP por stdio (o Claude Code abre o agente: `claude mcp add realagent -- realagent
// mcp -stdio`). Uma mensagem JSON por linha; o log vai para o stderr. Termina quando o stdin fecha.
func serveMCPStdio(ctx context.Context, in io.Reader, out io.Writer, handle func(context.Context, []byte) []byte) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		msg := append([]byte(nil), line...)
		wg.Add(1)
		go func() { // ferramentas lentas (leitura da tela) não seguram o ping
			defer wg.Done()
			if resp := handle(ctx, msg); resp != nil {
				mu.Lock()
				out.Write(append(resp, '\n'))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return sc.Err()
}

// proxyMCP repassa ao MCP de um agente que já está rodando (a porta estava ocupada).
func proxyMCP(addr string) func(context.Context, []byte) []byte {
	client := &http.Client{Timeout: 90 * time.Second}
	return func(ctx context.Context, body []byte) []byte {
		req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/mcp", bytes.NewReader(body))
		if err != nil {
			return rpcBytes(nil, nil, &rpcError{-32603, err.Error()})
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return rpcBytes(nil, nil, &rpcError{-32603, "agente em " + addr + " não respondeu: " + err.Error()})
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<20))
		if res.StatusCode == http.StatusAccepted {
			return nil
		}
		if res.StatusCode != http.StatusOK {
			return rpcBytes(nil, nil, &rpcError{-32603, fmt.Sprintf("agente em %s: %d %s", addr, res.StatusCode, strings.TrimSpace(string(b)))})
		}
		return b
	}
}

func textContent(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

// allowed diz se o MCP local pode mexer neste celular (e por que não).
func (m *localMCP) allowed(d Device) string {
	switch {
	case d.AdbState != "device":
		return "o celular não está pronto no adb (" + d.AdbState + "): autorize a depuração USB na tela dele"
	case d.Session != nil && !d.Session.Debug:
		return "o celular está em uso numa sessão (aluguel ou teste automático)"
	case m.platform && !d.Debug:
		return "o celular é de aluguel (agente ligado à Real Cloud): ligue o modo depuração dele no painel para usar aqui"
	}
	return ""
}

func (m *localMCP) device(args map[string]any) (Device, error) {
	serial, _ := args["device"].(string)
	var ok []Device
	for _, d := range m.reg.Snapshot() {
		if serial != "" && d.Serial == serial {
			if why := m.allowed(d); why != "" {
				return Device{}, errors.New(why)
			}
			return d, nil
		}
		if m.allowed(d) == "" {
			ok = append(ok, d)
		}
	}
	if serial != "" {
		return Device{}, fmt.Errorf("celular %s não encontrado (veja mobile_list_available_devices)", serial)
	}
	switch len(ok) {
	case 0:
		return Device{}, errors.New("nenhum celular disponível: plugue um Android com a depuração USB ligada")
	case 1:
		return ok[0], nil
	}
	return Device{}, errors.New("há mais de um celular: diga qual em `device` (veja mobile_list_available_devices)")
}

func num(args map[string]any, k string) (int, bool) {
	switch v := args[k].(type) {
	case float64:
		return int(v), true
	case string:
		n, err := strconv.Atoi(v)
		return n, err == nil
	}
	return 0, false
}

func (m *localMCP) shell(ctx context.Context, serial, cmd string) (string, error) {
	return m.adb.Shell(ctx, serial, cmd, 20*time.Second)
}

func (m *localMCP) call(ctx context.Context, name string, args map[string]any) ([]any, error) {
	if args == nil {
		args = map[string]any{}
	}
	if name == "mobile_list_available_devices" {
		return m.listDevices(), nil
	}
	d, err := m.device(args)
	if err != nil {
		return nil, err
	}
	s := d.Serial
	ok := func(msg string) ([]any, error) { return []any{textContent(msg)}, nil }
	switch name {
	case "mobile_get_screen_size":
		w, h, err := m.screenSize(ctx, s)
		if err != nil {
			return nil, err
		}
		return ok(fmt.Sprintf("%dx%d pixels", w, h))
	case "mobile_take_screenshot":
		return m.screenshot(ctx, s)
	case "mobile_list_elements_on_screen":
		return m.elements(ctx, s)
	case "mobile_list_apps":
		out, err := m.shell(ctx, s, "cmd package query-activities --brief --user 0 -a android.intent.action.MAIN -c android.intent.category.LAUNCHER")
		if err != nil {
			return nil, err
		}
		set := map[string]bool{}
		for _, l := range strings.Split(out, "\n") {
			if i := strings.Index(strings.TrimSpace(l), "/"); i > 0 {
				set[strings.TrimSpace(l)[:i]] = true
			}
		}
		pk := make([]string, 0, len(set))
		for p := range set {
			pk = append(pk, p)
		}
		sort.Strings(pk)
		return ok(strings.Join(pk, "\n"))
	case "mobile_launch_app":
		pkg, _ := args["packageName"].(string)
		if !pkgRe.MatchString(pkg) {
			return nil, errors.New("packageName inválido")
		}
		out, err := m.shell(ctx, s, "cmd package resolve-activity --brief --user 0 -a android.intent.action.MAIN -c android.intent.category.LAUNCHER "+shellQuote(pkg))
		f := strings.Fields(strings.TrimSpace(out))
		if err != nil || len(f) == 0 || !strings.Contains(f[len(f)-1], "/") {
			return nil, fmt.Errorf("%s não está instalado ou não abre pela tela inicial", pkg)
		}
		if _, err := m.shell(ctx, s, "am start --user 0 -n "+shellQuote(f[len(f)-1])); err != nil {
			return nil, err
		}
		return ok("opened " + pkg)
	case "mobile_open_url":
		u, _ := args["url"].(string)
		if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
			return nil, errors.New("só URLs http(s)")
		}
		if _, err := m.shell(ctx, s, "am start --user 0 -a android.intent.action.VIEW -d "+shellQuote(u)); err != nil {
			return nil, err
		}
		return ok("opened " + u)
	case "mobile_click_on_screen_at_coordinates", "mobile_double_tap_on_screen":
		x, okx := num(args, "x")
		y, oky := num(args, "y")
		if !okx || !oky {
			return nil, errors.New("x e y são obrigatórios")
		}
		cmd := fmt.Sprintf("input tap %d %d", x, y)
		if name == "mobile_double_tap_on_screen" {
			cmd += "; " + cmd
		}
		if _, err := m.shell(ctx, s, cmd); err != nil {
			return nil, err
		}
		return ok(fmt.Sprintf("tapped %d,%d", x, y))
	case "mobile_long_press_on_screen_at_coordinates":
		x, okx := num(args, "x")
		y, oky := num(args, "y")
		if !okx || !oky {
			return nil, errors.New("x e y são obrigatórios")
		}
		ms, _ := num(args, "duration")
		if ms <= 0 || ms > 10_000 {
			ms = 800
		}
		if _, err := m.shell(ctx, s, fmt.Sprintf("input swipe %d %d %d %d %d", x, y, x, y, ms)); err != nil {
			return nil, err
		}
		return ok(fmt.Sprintf("long-pressed %d,%d", x, y))
	case "mobile_swipe_on_screen":
		w, h, err := m.screenSize(ctx, s)
		if err != nil {
			return nil, err
		}
		dir, _ := args["direction"].(string)
		x1, y1, x2, y2, err := swipeLine(dir, w, h, args)
		if err != nil {
			return nil, err
		}
		if _, err := m.shell(ctx, s, fmt.Sprintf("input swipe %d %d %d %d 300", x1, y1, x2, y2)); err != nil {
			return nil, err
		}
		return ok(fmt.Sprintf("swiped %s", dir))
	case "mobile_type_keys":
		text, _ := args["text"].(string)
		arg, err := inputTextArg(text)
		if err != nil {
			return nil, err
		}
		cmd := "input text " + arg
		if b, _ := args["submit"].(bool); b {
			cmd += "; input keyevent 66"
		}
		if _, err := m.shell(ctx, s, cmd); err != nil {
			return nil, err
		}
		return ok("typed")
	case "mobile_press_button":
		b, _ := args["button"].(string)
		code, known := buttonCodes[strings.ToUpper(strings.TrimPrefix(strings.ToUpper(b), "KEYCODE_"))]
		if !known {
			return nil, fmt.Errorf("botão %q desconhecido", b)
		}
		if _, err := m.shell(ctx, s, fmt.Sprintf("input keyevent %d", code)); err != nil {
			return nil, err
		}
		return ok("pressed " + strings.ToUpper(b))
	}
	return nil, errors.New("ferramenta não implementada")
}

var pkgRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z0-9_]+)+$`)

func (m *localMCP) listDevices() []any {
	type row struct {
		Serial    string `json:"device"`
		Model     string `json:"model"`
		Android   string `json:"android,omitempty"`
		Available bool   `json:"available"`
		Reason    string `json:"reason,omitempty"`
	}
	var rows []row
	for _, d := range m.reg.Snapshot() {
		r := row{Serial: d.Serial, Model: d.Model}
		if d.Health != nil {
			r.Android = d.Health.Android
		}
		r.Reason = m.allowed(d)
		r.Available = r.Reason == ""
		rows = append(rows, r)
	}
	if len(rows) == 0 {
		return []any{textContent("No phones found. Plug an Android phone over USB with USB debugging on and accept the prompt on its screen.")}
	}
	b, _ := json.MarshalIndent(rows, "", "  ")
	return []any{textContent(string(b))}
}

var sizeRe = regexp.MustCompile(`(\d+)x(\d+)`)

func (m *localMCP) screenSize(ctx context.Context, serial string) (int, int, error) {
	out, err := m.shell(ctx, serial, "wm size")
	if err != nil {
		return 0, 0, err
	}
	// "Override size" vale mais que "Physical size" quando existe (é a última linha)
	all := sizeRe.FindAllStringSubmatch(out, -1)
	if len(all) == 0 {
		return 0, 0, errors.New("não deu para ler o tamanho da tela")
	}
	last := all[len(all)-1]
	w, _ := strconv.Atoi(last[1])
	h, _ := strconv.Atoi(last[2])
	return w, h, nil
}

func (m *localMCP) screenshot(ctx context.Context, serial string) ([]any, error) {
	raw, err := m.adb.Run(ctx, serial, 20*time.Second, "exec-out", "screencap", "-p")
	if err != nil {
		return nil, err
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("captura inválida (tela protegida ou celular bloqueado?): %w", err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		return nil, err
	}
	b := img.Bounds()
	return []any{
		map[string]any{"type": "image", "mimeType": "image/jpeg", "data": base64.StdEncoding.EncodeToString(buf.Bytes())},
		textContent(fmt.Sprintf("Screen %dx%d pixels (the image is the full screen at this size).", b.Dx(), b.Dy())),
	}, nil
}

func (m *localMCP) elements(ctx context.Context, serial string) ([]any, error) {
	StopUIServer(serial) // o uiautomator e o leitor rápido não podem estar conectados juntos
	mu, _ := uiLocks.LoadOrStore(serial, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	raw, err := m.adb.Run(ctx, serial, 30*time.Second, "exec-out", "uiautomator", "dump", "--windows", "/dev/tty")
	t, found, perr := parseUIDump(raw, 0)
	if err != nil || perr != nil || !found {
		// Android sem --windows: leitura simples só da tela principal
		raw, err = m.adb.Run(ctx, serial, 30*time.Second, "exec-out", "uiautomator", "dump", "/dev/tty")
		if err != nil {
			return nil, err
		}
		t, found, perr = parseUIDump(wrapSingleDump(raw), 0)
		if perr != nil || !found {
			return nil, errors.New("não deu para ler a tela (tente de novo)")
		}
	}
	type el struct {
		Text      string `json:"text,omitempty"`
		Desc      string `json:"desc,omitempty"`
		ID        string `json:"id,omitempty"`
		Class     string `json:"class,omitempty"`
		X         int    `json:"x"`
		Y         int    `json:"y"`
		Clickable bool   `json:"clickable,omitempty"`
		Editable  bool   `json:"editable,omitempty"`
	}
	var out []el
	for _, e := range t.Elements {
		// caixa de layout só com id não ajuda a IA: fica o que tem texto, descrição ou se toca/digita
		if e.Text == "" && e.Desc == "" && !e.Clickable && !e.Editable {
			continue
		}
		if e.W <= 0 || e.H <= 0 {
			continue
		}
		cls := e.Class
		if i := strings.LastIndex(cls, "."); i >= 0 {
			cls = cls[i+1:]
		}
		out = append(out, el{Text: e.Text, Desc: e.Desc, ID: e.ID, Class: cls, X: e.X + e.W/2, Y: e.Y + e.H/2, Clickable: e.Clickable, Editable: e.Editable})
	}
	b, _ := json.Marshal(map[string]any{"width": t.Width, "height": t.Height, "elements": out})
	return []any{textContent(string(b))}, nil
}

// wrapSingleDump põe a saída do `uiautomator dump` simples (<hierarchy>) no formato do --windows.
func wrapSingleDump(raw []byte) []byte {
	i := bytes.Index(raw, []byte("<hierarchy"))
	j := bytes.LastIndex(raw, []byte("</hierarchy>"))
	if i < 0 || j < i {
		return raw
	}
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><displays><display id="0"><window>`)
	b.Write(raw[i : j+len("</hierarchy>")])
	b.WriteString(`</window></display></displays>`)
	return b.Bytes()
}

func swipeLine(dir string, w, h int, args map[string]any) (x1, y1, x2, y2 int, err error) {
	x, okx := num(args, "x")
	y, oky := num(args, "y")
	if !okx {
		x = w / 2
	}
	if !oky {
		y = h / 2
	}
	dist, _ := num(args, "distance")
	switch dir {
	case "up", "down":
		if dist <= 0 {
			dist = h * 2 / 5
		}
	case "left", "right":
		if dist <= 0 {
			dist = w * 2 / 5
		}
	default:
		return 0, 0, 0, 0, errors.New("direction deve ser up, down, left ou right")
	}
	clamp := func(v, hi int) int { return min(max(v, 1), hi-1) }
	switch dir {
	case "up":
		return x, clamp(y+dist/2, h), x, clamp(y-dist/2, h), nil
	case "down":
		return x, clamp(y-dist/2, h), x, clamp(y+dist/2, h), nil
	case "left":
		return clamp(x+dist/2, w), y, clamp(x-dist/2, w), y, nil
	}
	return clamp(x-dist/2, w), y, clamp(x+dist/2, w), y, nil
}

// inputTextArg prepara o texto para `input text` (só ASCII; espaço vira %s; o resto vai entre aspas).
func inputTextArg(text string) (string, error) {
	if text == "" {
		return "", errors.New("text vazio")
	}
	if len(text) > 2000 {
		return "", errors.New("texto longo demais (até 2000 caracteres)")
	}
	for _, r := range text {
		if r > unicode.MaxASCII || (r < 0x20 && r != ' ') {
			return "", errors.New("mobile_type_keys só digita ASCII (sem acento, emoji ou quebra de linha): o `input text` do Android não aceita; troque os acentos ou digite por partes")
		}
	}
	// %s é o espaço do `input text` (o Android não tem escape para um "%s" literal)
	t := strings.ReplaceAll(text, " ", "%s")
	return shellQuote(t), nil
}
