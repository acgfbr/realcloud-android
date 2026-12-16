package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

type API struct {
	reg     *Registry
	streams *StreamManager
	adb     *ADB
	store   *Store
	cfg     Config
	rtc     *RTC // direct video (nil = off)
}

func (a *API) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/health", a.health)
	mux.HandleFunc("GET /api/devices", a.list)
	mux.HandleFunc("GET /api/devices/{serial}", a.get)
	mux.HandleFunc("POST /api/devices/{serial}/session", a.reserve)
	mux.HandleFunc("DELETE /api/devices/{serial}/session", a.release)
	mux.HandleFunc("POST /api/devices/{serial}/baseline", a.baseline)
	mux.HandleFunc("POST /api/devices/{serial}/unquarantine", a.unquarantine)
	mux.HandleFunc("PUT /api/devices/{serial}/debug", a.setDebug)
	mux.HandleFunc("PUT /api/devices/{serial}/dedicated", a.setDedicated)
	mux.HandleFunc("POST /api/devices/{serial}/smoke", a.runSmoke)
	mux.HandleFunc("POST /api/devices/{serial}/bitrate", a.setBitRate)
	mux.HandleFunc("GET /api/devices/{serial}/smoke", a.getSmoke)
	mux.HandleFunc("GET /api/devices/{serial}/screenshot", a.screenshot)
	mux.HandleFunc("GET /api/devices/{serial}/logcat", a.logcat)
	mux.HandleFunc("POST /api/devices/{serial}/install", a.install)
	mux.HandleFunc("POST /api/devices/{serial}/reboot", a.reboot)
	mux.HandleFunc("POST /api/devices/{serial}/unlock", a.unlock)
	mux.HandleFunc("GET /api/devices/{serial}/stream", a.stream)
	mux.HandleFunc("POST /api/devices/{serial}/webrtc", a.webrtcOffer)
	mux.HandleFunc("GET /api/devices/{serial}/files", a.listFiles)
	mux.HandleFunc("POST /api/devices/{serial}/files", a.uploadFile)
	mux.HandleFunc("GET /api/devices/{serial}/files/{collection}/{id}", a.downloadFile)
	mux.HandleFunc("GET /api/catalog", a.catalog)
	mux.HandleFunc("GET /api/icons/{pkg}", a.icon)
	mux.HandleFunc("GET /api/devices/{serial}/audit", a.audit)
	mux.HandleFunc("GET /api/devices/{serial}/apps", a.apps)
	mux.HandleFunc("GET /api/devices/{serial}/policy", a.getPolicy)
	mux.HandleFunc("PUT /api/devices/{serial}/policy", a.putPolicy)
	mux.HandleFunc("DELETE /api/devices/{serial}/policy", a.deletePolicy)
	mux.HandleFunc("POST /api/devices/{serial}/enroll", a.enroll)
	mux.HandleFunc("DELETE /api/devices/{serial}/enroll", a.unenroll)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, ErrBusy), errors.Is(err, ErrNotReady), errors.Is(err, ErrHot), errors.Is(err, ErrNoBaseline):
		code = http.StatusConflict
	case errors.Is(err, ErrNoSession):
		code = http.StatusForbidden
	case errors.Is(err, ErrNoProfile):
		code = http.StatusConflict
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	host, _ := os.Hostname()
	writeJSON(w, 200, map[string]any{
		"ok": true, "host": host, "scrcpy": scrcpyVersion,
		"tempNoNewSession": a.cfg.TempNoNewSession, "tempCritical": a.cfg.TempCritical,
		"pricePerMinute": a.cfg.PricePerMinute,
	})
}

func (a *API) list(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.reg.Snapshot())
}

func (a *API) device(w http.ResponseWriter, r *http.Request) (Device, bool) {
	d, ok := a.reg.Get(r.PathValue("serial"))
	if !ok {
		writeErr(w, ErrNotFound)
	}
	return d, ok
}

func (a *API) get(w http.ResponseWriter, r *http.Request) {
	if d, ok := a.device(w, r); ok {
		writeJSON(w, 200, d)
	}
}

// requires the request to carry the active session id (X-Session header or ?session=)
func (a *API) requireSession(w http.ResponseWriter, r *http.Request) (Device, bool) {
	d, ok := a.device(w, r)
	if !ok {
		return d, false
	}
	id := r.Header.Get("X-Session")
	if id == "" {
		id = r.URL.Query().Get("session")
	}
	if d.Session == nil || d.Session.ID != id {
		writeErr(w, ErrNoSession)
		return d, false
	}
	return d, true
}

func (a *API) reserve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		User string `json:"user"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if body.User == "" {
		body.User = "local"
	}
	sess, err := a.reg.Reserve(r.PathValue("serial"), body.User)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, sess)
}

func (a *API) release(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get("X-Session")
	if id == "" {
		id = r.URL.Query().Get("session")
	}
	minutes, err := a.reg.Release(r.Context(), r.PathValue("serial"), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"minutes": minutes, "cost": float64(minutes) * a.cfg.PricePerMinute})
}

func (a *API) baseline(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	if d.Session != nil || d.Status == StatusCleaning {
		writeErr(w, fmt.Errorf("%w: encerre a sessão antes de gravar a linha de base", ErrBusy))
		return
	}
	if err := a.reg.CaptureBaseline(r.Context(), d.Serial); err != nil {
		writeErr(w, err)
		return
	}
	bl, _ := a.store.LoadBaseline(d.Serial)
	writeJSON(w, 200, bl)
}

// setBitRate forces the video bitrate (?bps=; local diagnostics: during a session the WebRTC
// bandwidth estimate decides, and it takes over again at the next adjustment).
func (a *API) setBitRate(w http.ResponseWriter, r *http.Request) {
	bps, err := strconv.Atoi(r.URL.Query().Get("bps"))
	if err != nil || bps < 100_000 || bps > 50_000_000 {
		writeJSON(w, 400, map[string]string{"error": "bps entre 100000 e 50000000"})
		return
	}
	st := a.streams.Get(r.PathValue("serial"))
	if st == nil {
		writeJSON(w, 409, map[string]string{"error": "nenhum vídeo rodando"})
		return
	}
	if err := st.SetBitRate(bps); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]int{"bps": bps})
}

// runSmoke runs the smoke test and returns the report (takes 1 to 3 minutes).
func (a *API) runSmoke(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	rep, err := a.reg.Smoke(context.WithoutCancel(r.Context()), d.Serial, r.URL.Query().Get("full") == "1")
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, rep)
}

func (a *API) getSmoke(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	rep := a.store.LoadSmoke(d.Serial)
	if rep == nil {
		writeJSON(w, 404, map[string]string{"error": "nenhum smoke test ainda"})
		return
	}
	writeJSON(w, 200, rep)
}

// setDedicated marks a fleet phone as dedicated ({"on": true}): session on the main display, which
// lets Android 10–12 be rented. Local API only: whoever runs the agent has the phones in hand.
func (a *API) setDedicated(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	var body struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]string{"error": "JSON inválido: " + err.Error()})
		return
	}
	if err := a.reg.SetDedicated(d.Serial, body.On); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"dedicated": body.On})
}

// setDebug turns debug mode on/off ({"on": true}). For use by the phones' owner.
func (a *API) setDebug(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	var body struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]string{"error": "JSON inválido: " + err.Error()})
		return
	}
	if err := a.reg.SetDebug(d.Serial, body.On); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"debug": body.On})
}

func (a *API) unquarantine(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	a.reg.ClearQuarantine(d.Serial)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *API) screenshot(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	png, err := a.adb.Run(r.Context(), d.Serial, 15*time.Second, "exec-out", "screencap", "-p")
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s-%s.png"`, d.Serial, time.Now().Format("20060102-150405")))
	w.Write(png)
}

func (a *API) logcat(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	out, err := a.adb.Run(r.Context(), d.Serial, 15*time.Second, "logcat", "-d", "-t", "300", "-v", "time")
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(out)
}

// install: the renter's APK through the local panel, with the same rules as the platform command
// (apkinstall.go): only in the session's work profile, only if the host allows it, never in user 0.
func (a *API) install(w http.ResponseWriter, r *http.Request) {
	d, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, apkMaxBytes+(1<<20))
	f, hdr, err := r.FormFile("apk")
	if err != nil {
		writeErr(w, fmt.Errorf("envie o arquivo no campo 'apk': %w", err))
		return
	}
	defer f.Close()
	if !strings.HasSuffix(strings.ToLower(hdr.Filename), ".apk") {
		writeErr(w, errors.New("só arquivos .apk"))
		return
	}
	res, err := a.reg.InstallSessionAPK(r.Context(), d.Serial, d.Session.ID, f, nil)
	if err != nil {
		code := http.StatusUnprocessableEntity
		switch {
		case errors.Is(err, ErrApkBlocked):
			code = http.StatusForbidden
		case errors.Is(err, ErrNoProfile), errors.Is(err, ErrApkExists):
			code = http.StatusConflict
		case errors.Is(err, ErrNoSession), errors.Is(err, ErrNotFound):
			writeErr(w, err)
			return
		}
		body := map[string]any{"error": err.Error(), "code": errCode(err)}
		var re *ApkRefusedError
		if errors.As(err, &re) {
			body["denied"] = re.Items
		}
		writeJSON(w, code, body)
		return
	}
	writeJSON(w, 200, res)
}

func (a *API) unlock(w http.ResponseWriter, r *http.Request) {
	d, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	if err := a.reg.Unlock(r.Context(), d.Serial); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *API) reboot(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	if d.Session != nil {
		writeErr(w, fmt.Errorf("%w: encerre a sessão antes de reiniciar", ErrBusy))
		return
	}
	a.store.Audit("reboot", d.Serial, nil)
	if _, err := a.adb.Run(r.Context(), d.Serial, 15*time.Second, "reboot"); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// Messages the browser sends over the stream WebSocket.
type ctrlMsg struct {
	T  string  `json:"t"`  // touch | key | text | scroll | reset | paste | copy | files | app
	A  int     `json:"a"`  // touch action: 0 down, 1 up, 2 move
	P  int64   `json:"p"`  // pointer id
	X  float64 `json:"x"`  // 0..1
	Y  float64 `json:"y"`  // 0..1
	K  int32   `json:"k"`  // Android keycode
	S  string  `json:"s"`  // text
	DY float64 `json:"dy"` // vertical scroll
	M  uint32  `json:"m"`  // key modifiers (Android metastate; e.g. Ctrl = 0x3000)
	B  bool    `json:"b"`  // copy: press Copy on the phone before reading the clipboard
	On bool    `json:"on"` // rec: automation recording on (uirec.go)
	// automation: steps to replay (automation.go)
	Steps []AutoStep `json:"steps,omitempty"`
}

// webrtcOffer: {"sdp": offer} + X-Session → {"sdp": answer}. Local signaling (panel); renters
// from outside go through the platform (webrtc_offer command).
func (a *API) webrtcOffer(w http.ResponseWriter, r *http.Request) {
	if a.rtc == nil {
		writeJSON(w, 503, map[string]string{"error": errNoRTC.Error()})
		return
	}
	var body struct {
		SDP string `json:"sdp"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || body.SDP == "" {
		writeJSON(w, 400, map[string]string{"error": "oferta SDP ausente"})
		return
	}
	ans, err := a.rtc.Answer(r.Context(), r.PathValue("serial"), r.Header.Get("X-Session"), body.SDP)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"sdp": ans})
}

// greet sends the renter the list of allowed apps and, with no app open, the picker (host device).
func (a *API) greet(serial, sessionID string, reply func([]byte)) {
	d, ok := a.reg.Get(serial)
	if p := a.reg.Policy(serial); ok && p != nil && d.Session != nil && d.Session.ID == sessionID && !d.Session.Debug {
		apps := sessionAppList(p, a.reg.SessionApps(serial)) // allowed + APKs the renter installed
		reply(jsonMsg(map[string]any{"type": "apps", "apps": apps}))
		a.sendIcons(apps, reply)
		if opened, cur := a.reg.OpenedApps(serial); len(opened) > 0 {
			reply(openedMsg(opened, cur))
		}
		if a.reg.LastApp(serial) == "" { // no app open yet: start at the picker
			reply(jsonMsg(map[string]string{"type": "picker"}))
		}
	}
}

// maxIconBytes: each icon goes in one control-channel message; below the browsers' 64 KiB
// per-message limit, base64 included.
const maxIconBytes = 40 << 10

// sendIcons sends the stored icons of the allowed apps (generated on the phone itself, icons.go).
// The renter's app cannot reach the agent's /api/icons; without an icon, the picker shows the initial.
func (a *API) sendIcons(apps []CatalogApp, reply func([]byte)) {
	for _, app := range apps {
		if app.Package == splashPkg {
			reply(jsonMsg(map[string]string{"type": "icon", "package": app.Package, "png": base64.StdEncoding.EncodeToString(myIPIconPNG())}))
			continue
		}
		b, err := os.ReadFile(a.reg.iconPath(app.Package))
		if err != nil || len(b) == 0 || len(b) > maxIconBytes {
			continue
		}
		reply(jsonMsg(map[string]string{"type": "icon", "package": app.Package, "png": base64.StdEncoding.EncodeToString(b)}))
	}
}

// controlMsg applies a control command (WebSocket or WebRTC DataChannel). Watching the video is
// open; controlling requires owning the session.
func (a *API) controlMsg(ctx context.Context, serial, sessionID string, data []byte, reply func([]byte)) {
	var m ctrlMsg
	if json.Unmarshal(data, &m) != nil {
		return
	}
	st := a.streams.Get(serial)
	if st == nil {
		return
	}
	if m.T == "reset" {
		st.ResetVideo()
		return
	}
	cur, _ := a.reg.Get(serial)
	if cur.Session == nil || cur.Session.ID != sessionID {
		reply(jsonMsg(map[string]string{"type": "error", "error": "abra uma sessão para controlar o aparelho"}))
		return
	}
	switch m.T {
	case "touch", "key", "text", "paste", "app", "scroll":
		a.recInput(serial, sessionID, m, reply) // recording: which button was tapped
	}
	var err error
	switch m.T {
	case "rec":
		a.recSet(serial, sessionID, m.On, reply)
		return
	case "ui":
		// the session screen as text (REST API and MCP server): elements in pixels
		t, uerr := a.reg.UITree(ctx, serial, sessionID)
		if uerr != nil {
			reply(jsonMsg(map[string]string{"type": "error", "error": uerr.Error()}))
			return
		}
		reply(jsonMsg(map[string]any{"type": "ui", "width": t.Width, "height": t.Height, "elements": t.Elements}))
		return
	case "touch":
		err = st.Touch(byte(m.A), m.P, m.X, m.Y)
	case "key":
		if !keyAllowed(cur.Session.Debug, m.K) {
			a.store.Audit("key_block", serial, map[string]any{"session": sessionID, "key": m.K})
			reply(jsonMsg(map[string]string{"type": "error", "error": "tecla não permitida"}))
			return
		}
		// a virtual display has no home screen or recents: Home and Recents open the picker
		if _, ok := st.SessionScreen(); ok && (m.K == keyHome || m.K == keyAppSwitch) {
			reply(jsonMsg(map[string]string{"type": "picker"}))
			return
		}
		if m.M != 0 {
			if err = st.KeyMeta(0, m.K, m.M); err == nil {
				err = st.KeyMeta(1, m.K, m.M)
			}
			break
		}
		err = st.Press(m.K)
	case "app":
		p := a.reg.Policy(serial)
		if p == nil || (m.S != splashPkg && (!(p.allowed(m.S, "") || a.reg.sessionApp(serial, m.S)) || systemPassThrough[m.S])) { // splashPkg: "Meu IP" (myip.go)
			a.store.Audit("policy_block", serial, map[string]any{"session": sessionID, "package": m.S, "app": appName(m.S), "via": "seletor"})
			reply(jsonMsg(map[string]string{"type": "error", "error": "app não liberado pelo host"}))
			return
		}
		err = a.reg.launchApp(ctx, serial, st, m.S)
		if err == nil {
			a.store.Audit("app_launch", serial, map[string]any{"session": sessionID, "package": m.S, "app": appName(m.S)})
		}
	case "text":
		err = st.Text(m.S)
	case "paste":
		// renter's clipboard → phone, pasting wherever the focus is (Unicode)
		err = a.reg.PasteText(ctx, st, serial, sessionID, m.S)
		if err == nil {
			a.store.Audit("clipboard_paste", serial, map[string]any{"session": sessionID, "chars": len([]rune(m.S))})
		}
	case "automation":
		if aerr := a.RunAutomation(serial, sessionID, m.Steps, reply); aerr != nil {
			reply(jsonMsg(map[string]any{"type": "automation", "state": "error", "error": aerr.Error()}))
		}
	case "automation_stop":
		StopAutomation(serial)
	case "step":
		// a single step, right away (REST API and MCP server): same executor as automations
		if len(m.Steps) != 1 {
			reply(jsonMsg(map[string]string{"type": "error", "error": "mande um passo"}))
			return
		}
		if serr := a.autoStep(ctx, serial, sessionID, m.Steps[0]); serr != nil {
			reply(jsonMsg(map[string]string{"type": "error", "error": serr.Error()}))
			return
		}
		reply(jsonMsg(map[string]any{"type": "step", "ok": true}))
	case "copy":
		// phone → computer: presses Copy on the phone (m.B) and sends what is left in the
		// profile's clipboard
		text, cerr := a.reg.CopyText(ctx, st, serial, sessionID, m.B)
		if cerr != nil {
			reply(jsonMsg(map[string]string{"type": "error", "error": cerr.Error()}))
			return
		}
		a.store.Audit("clipboard_copy", serial, map[string]any{"session": sessionID, "chars": len([]rune(text))})
		reply(jsonMsg(map[string]any{"type": "clipboard", "text": text}))
	case "files":
		files, ferr := a.reg.ListFiles(ctx, serial, sessionID)
		if ferr != nil {
			reply(jsonMsg(map[string]string{"type": "error", "error": ferr.Error()}))
			return
		}
		reply(jsonMsg(map[string]any{"type": "files", "files": files}))
	case "scroll":
		err = st.Scroll(m.X, m.Y, m.DY)
	}
	if err != nil {
		log.Printf("%s: controle %s: %v", serial, m.T, err)
	}
}

// stream: device video for anyone watching; control only with the active session.
func (a *API) stream(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	if d.AdbState != "device" || d.Status == StatusBlocked {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "aparelho indisponível para stream: " + d.Status})
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"localhost:*", "127.0.0.1:*"}})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 10)
	sessionID := r.URL.Query().Get("session")

	sub := a.streams.Subscribe(d.Serial)
	defer a.streams.Unsubscribe(d.Serial, sub)
	var meter *localMeter // session bandwidth through the local panel (bandwidth.go)
	if d.Session != nil && sessionID != "" && d.Session.ID == sessionID {
		a.reg.ControllerJoined(d.Serial, sessionID) // billing runs while the tab is open
		defer a.reg.ControllerLeft(d.Serial, sessionID)
		meter = &localMeter{reg: a.reg, serial: d.Serial, session: sessionID, last: time.Now()}
		defer meter.close()
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	reply := func(b []byte) {
		wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
		defer wcancel()
		if c.Write(wctx, websocket.MessageText, b) == nil {
			meter.add(len(b))
		}
	}
	a.greet(d.Serial, sessionID, reply)

	// read: control commands
	go func() {
		defer cancel()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			meter.add(len(data))
			a.controlMsg(ctx, d.Serial, sessionID, data, reply)
		}
	}()

	// write: video
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-sub.C:
			if !ok {
				c.Close(websocket.StatusTryAgainLater, "stream reiniciando")
				return
			}
			wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
			if msg.Text != nil {
				err = c.Write(wctx, websocket.MessageText, msg.Text)
				meter.add(len(msg.Text))
			} else {
				err = c.Write(wctx, websocket.MessageBinary, msg.Binary)
				meter.add(len(msg.Binary))
			}
			wcancel()
			if err != nil {
				return
			}
		}
	}
}

/* ---------- host policy ---------- */

func (a *API) catalog(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"apps": SocialCatalog})
}

// apps: installed launcher apps, flagging the ones in the catalog.
func (a *API) apps(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	pkgs, err := a.reg.LaunchableApps(r.Context(), d.Serial)
	if err != nil {
		writeErr(w, err)
		return
	}
	go a.reg.fetchIcons(context.Background(), d.Serial, pkgs) // for the host panel
	names := map[string]CatalogApp{}
	for _, c := range SocialCatalog {
		names[c.Package] = c
	}
	type item struct {
		Package  string `json:"package"`
		Name     string `json:"name,omitempty"`
		Category string `json:"category,omitempty"`
	}
	out := make([]item, 0, len(pkgs))
	for _, p := range pkgs {
		c := names[p]
		out = append(out, item{Package: p, Name: c.Name, Category: c.Category})
	}
	writeJSON(w, 200, map[string]any{"apps": out})
}

func (a *API) getPolicy(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	writeJSON(w, 200, map[string]any{"policy": a.reg.Policy(d.Serial)})
}

// the policy only changes while the device is free: a running session keeps the rule it started with
func (a *API) putPolicy(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	if d.Session != nil {
		writeErr(w, fmt.Errorf("%w: a política muda só sem sessão ativa", ErrBusy))
		return
	}
	var p HostPolicy
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&p); err != nil {
		writeJSON(w, 400, map[string]string{"error": "JSON inválido: " + err.Error()})
		return
	}
	if err := a.reg.SetPolicy(d.Serial, &p); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"policy": &p})
}

func (a *API) deletePolicy(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	if d.Session != nil {
		writeErr(w, fmt.Errorf("%w: a política muda só sem sessão ativa", ErrBusy))
		return
	}
	if err := a.reg.SetPolicy(d.Serial, nil); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

const (
	keyHome      = 3
	keyAppSwitch = 187
)

// allowedList returns the allowed apps with names (from the catalog, when present).
// audit returns a device's audit events (only one session's, with ?session=).
func (a *API) audit(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	evs, err := a.store.ReadAudit(r.PathValue("serial"), r.URL.Query().Get("session"), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, evs)
}

func allowedList(p *HostPolicy) []CatalogApp {
	names := map[string]CatalogApp{}
	for _, c := range SocialCatalog {
		names[c.Package] = c
	}
	out := make([]CatalogApp, 0, len(p.AllowedApps))
	for _, pkg := range p.AllowedApps {
		c, ok := names[pkg]
		if !ok {
			c = CatalogApp{Name: pkg, Package: pkg}
		}
		out = append(out, c)
	}
	return out
}

// enroll: registers the host device (installs the app and makes it device administrator).
func (a *API) enroll(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	if d.Session != nil {
		writeErr(w, ErrBusy)
		return
	}
	out, err := a.reg.Enroll(r.Context(), d.Serial)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"output": out})
}

// unenroll: the host leaves the program (removes the administrator and uninstalls the app).
func (a *API) unenroll(w http.ResponseWriter, r *http.Request) {
	d, ok := a.device(w, r)
	if !ok {
		return
	}
	if d.Session != nil {
		writeErr(w, ErrBusy)
		return
	}
	if err := a.reg.Unenroll(r.Context(), d.Serial); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

/* ---------- session files (files.go) ---------- */

// the request's session: X-Session header or ?session= (a download link sends no header)
func reqSession(r *http.Request) string {
	if s := r.Header.Get("X-Session"); s != "" {
		return s
	}
	return r.URL.Query().Get("session")
}

func (a *API) listFiles(w http.ResponseWriter, r *http.Request) {
	files, err := a.reg.ListFiles(r.Context(), r.PathValue("serial"), reqSession(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"files": files})
}

// uploadFile: body = the file; ?name= and Content-Type give the name and type.
func (a *API) uploadFile(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, fileMaxBytes)
	f, err := a.reg.UploadFile(r.Context(), r.PathValue("serial"), reqSession(r), r.URL.Query().Get("name"), r.Header.Get("Content-Type"), r.ContentLength, body)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, f)
}

func (a *API) downloadFile(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	f, rc, err := a.reg.OpenFile(r.Context(), r.PathValue("serial"), reqSession(r), r.PathValue("collection"), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer rc.Close()
	if f.Mime != "" {
		w.Header().Set("Content-Type", f.Mime)
	}
	if f.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}))
	io.Copy(w, rc)
}
