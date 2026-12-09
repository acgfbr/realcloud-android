package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mcpPost(t *testing.T, m *localMCP, body string, mod func(*http.Request)) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", "http://127.0.0.1:7070/mcp", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:50000"
	if mod != nil {
		mod(req)
	}
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestLocalMCPProtocol(t *testing.T) {
	m := newLocalMCP(nil, nil, false)
	_, out := mcpPost(t, m, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`, nil)
	res, _ := out["result"].(map[string]any)
	if res["protocolVersion"] != "2025-03-26" || res["serverInfo"] == nil {
		t.Fatalf("initialize: %v", out)
	}
	_, out = mcpPost(t, m, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, nil)
	tools := out["result"].(map[string]any)["tools"].([]any)
	if len(tools) != len(localTools) || tools[0].(map[string]any)["name"] != "mobile_list_available_devices" {
		t.Fatalf("tools/list: %d", len(tools))
	}
	rec, _ := mcpPost(t, m, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("notification: %d", rec.Code)
	}
	_, out = mcpPost(t, m, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rm_rf"}}`, nil)
	if out["error"] == nil {
		t.Fatal("unknown tool should fail")
	}
}

func TestLocalMCPRejectsBrowsersAndRemote(t *testing.T) {
	m := newLocalMCP(nil, nil, false)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	cases := map[string]func(*http.Request){
		"site no navegador":   func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"DNS rebinding":       func(r *http.Request) { r.Host = "evil.example:7070" },
		"outro computador":    func(r *http.Request) { r.RemoteAddr = "192.168.1.20:5000" },
		"origin de localhost": func(r *http.Request) { r.Header.Set("Origin", "http://localhost:5173") },
	}
	for name, mod := range cases {
		if rec, _ := mcpPost(t, m, body, mod); rec.Code != http.StatusForbidden {
			t.Errorf("%s: expected 403, got %d", name, rec.Code)
		}
	}
	for _, h := range []string{"localhost:7070", "127.0.0.1:7070", "[::1]:7070"} {
		if rec, _ := mcpPost(t, m, body, func(r *http.Request) { r.Host = h }); rec.Code != http.StatusOK {
			t.Errorf("Host %s should pass, got %d", h, rec.Code)
		}
	}
}

func TestLocalMCPAllowed(t *testing.T) {
	ready := Device{Serial: "a", AdbState: "device"}
	if why := newLocalMCP(nil, nil, false).allowed(ready); why != "" {
		t.Fatalf("without the platform it should be allowed: %s", why)
	}
	if why := newLocalMCP(nil, nil, true).allowed(ready); why == "" {
		t.Fatal("with the platform, a rented phone must be refused")
	}
	dbg := ready
	dbg.Debug = true
	if why := newLocalMCP(nil, nil, true).allowed(dbg); why != "" {
		t.Fatalf("debug mode should be allowed: %s", why)
	}
	rented := ready
	rented.Session = &Session{ID: "ses_x"}
	if why := newLocalMCP(nil, nil, false).allowed(rented); why == "" {
		t.Fatal("a phone with a renter session must never be allowed")
	}
	unauth := Device{Serial: "b", AdbState: "unauthorized"}
	if why := newLocalMCP(nil, nil, false).allowed(unauth); !strings.Contains(why, "allow USB debugging") {
		t.Fatalf("unauthorized: %q", why)
	}
}

func TestInputTextArg(t *testing.T) {
	if a, err := inputTextArg("oi tudo bem?"); err != nil || a != shellQuote("oi%studo%sbem?") {
		t.Fatalf("%q %v", a, err)
	}
	for _, bad := range []string{"", "açaí", "linha\nnova", "emoji 😀"} {
		if _, err := inputTextArg(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestSwipeLine(t *testing.T) {
	x1, y1, x2, y2, err := swipeLine("up", 1080, 2400, map[string]any{})
	if err != nil || x1 != 540 || x2 != 540 || !(y1 > y2) || y1-y2 != 960 {
		t.Fatalf("up: %d,%d → %d,%d %v", x1, y1, x2, y2, err)
	}
	_, _, x2, _, _ = swipeLine("right", 1080, 2400, map[string]any{"x": float64(1000), "distance": float64(900)})
	if x2 != 1079 {
		t.Fatalf("right should stop at the edge, got %d", x2)
	}
	if _, _, _, _, err := swipeLine("diagonal", 1080, 2400, nil); err == nil {
		t.Fatal("invalid direction")
	}
}

func TestWrapSingleDump(t *testing.T) {
	raw := []byte(`<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0"><node text="Entrar" resource-id="btn" class="android.widget.Button" clickable="true" enabled="true" bounds="[100,200][300,260]"/></hierarchy>UI hierchary dumped to: /dev/tty`)
	tr, found, err := parseUIDump(wrapSingleDump(raw), 0)
	if err != nil || !found || len(tr.Elements) != 1 || tr.Elements[0].Text != "Entrar" {
		t.Fatalf("%v %v %+v", err, found, tr)
	}
}

func TestServeMCPStdio(t *testing.T) {
	m := newLocalMCP(nil, nil, false)
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n")
	var out strings.Builder
	if err := serveMCPStdio(t.Context(), in, &out, m.handle); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 { // the notification has no response
		t.Fatalf("expected 2 responses, got %d: %q", len(lines), out.String())
	}
	ids := map[float64]bool{}
	for _, l := range lines {
		var r map[string]any
		if err := json.Unmarshal([]byte(l), &r); err != nil || r["result"] == nil {
			t.Fatalf("invalid response: %s", l)
		}
		ids[r["id"].(float64)] = true
	}
	if !ids[1] || !ids[2] {
		t.Fatalf("ids %v", ids)
	}
}

func TestProxyMCP(t *testing.T) {
	m := newLocalMCP(nil, nil, false)
	srv := httptest.NewServer(m)
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	h := proxyMCP(addr)
	var r map[string]any
	json.Unmarshal(h(t.Context(), []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`)), &r)
	if r["id"].(float64) != 7 || r["result"] == nil {
		t.Fatalf("proxy: %v", r)
	}
	if out := h(t.Context(), []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); out != nil {
		t.Fatalf("a notification has no response: %s", out)
	}
	if out := proxyMCP("127.0.0.1:1")(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)); !strings.Contains(string(out), "did not respond") {
		t.Fatalf("agente fora: %s", out)
	}
}
