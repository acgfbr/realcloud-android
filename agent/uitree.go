package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tela da sessão em texto: os elementos (botões, campos, textos) da tela virtual do scrcpy, para a
// IA tocar pelo elemento e para as automações acharem o botão mesmo se o app mudar de lugar.
//
// `uiautomator dump --windows` (opção fora do help, presente do Android 11 ao 16) usa o
// UiAutomation do shell com getWindowsOnAllDisplays(): devolve as janelas de cada tela, inclusive
// a virtual do scrcpy e os apps do perfil de trabalho. Testado no A06 (Android 16, One UI) em
// 08/12/2026: ~3 s por leitura; a primeira depois de um tempo às vezes vem sem a tela virtual
// (o Android começa a acompanhar as janelas naquela hora), por isso tenta de novo.
//
// Privacidade do host: a leitura traz também a tela física (usuário 0); só a tela da sessão sai
// daqui, o resto é descartado na memória. Nada é gravado no celular (saída em /dev/tty).

// UIElement é um elemento da tela, em pixels da tela da sessão (os mesmos do screenshot).
type UIElement struct {
	Text       string `json:"text,omitempty"`
	Desc       string `json:"desc,omitempty"`
	Hint       string `json:"hint,omitempty"`
	ID         string `json:"id,omitempty"` // resource-id
	Class      string `json:"class,omitempty"`
	Package    string `json:"package,omitempty"`
	X          int    `json:"x"`
	Y          int    `json:"y"`
	W          int    `json:"w"`
	H          int    `json:"h"`
	Clickable  bool   `json:"clickable,omitempty"`
	Scrollable bool   `json:"scrollable,omitempty"`
	Checkable  bool   `json:"checkable,omitempty"`
	Checked    bool   `json:"checked,omitempty"`
	Selected   bool   `json:"selected,omitempty"`
	Focused    bool   `json:"focused,omitempty"`
	Editable   bool   `json:"editable,omitempty"`
	Enabled    bool   `json:"enabled"`
}

// UITree é a tela da sessão: tamanho e elementos, na ordem da árvore.
type UITree struct {
	Width    int         `json:"width"`
	Height   int         `json:"height"`
	Elements []UIElement `json:"elements"`
	At       time.Time   `json:"-"`
}

// Selector acha um elemento pelo que ele é, não pela posição (passo de automação, toque da IA).
// Campos vazios não contam; Index escolhe entre vários iguais (0 = o primeiro).
type Selector struct {
	ID    string `json:"id,omitempty"`
	Text  string `json:"text,omitempty"`
	Desc  string `json:"desc,omitempty"`
	Class string `json:"class,omitempty"`
	Index int    `json:"index,omitempty"`
}

func (s *Selector) empty() bool { return s == nil || (s.ID == "" && s.Text == "" && s.Desc == "") }

func (s Selector) String() string {
	var p []string
	if s.Text != "" {
		p = append(p, fmt.Sprintf("texto %q", s.Text))
	}
	if s.Desc != "" {
		p = append(p, fmt.Sprintf("descrição %q", s.Desc))
	}
	if s.ID != "" {
		p = append(p, "id "+s.ID)
	}
	return strings.Join(p, ", ")
}

// xml do uiautomator: <displays><display id><window …><hierarchy><node …><node …>…
type xmlNode struct {
	Attrs []xml.Attr `xml:",any,attr"`
	Nodes []xmlNode  `xml:"node"`
}
type xmlWindow struct {
	Bounds    string    `xml:"bounds,attr"`
	Hierarchy []xmlNode `xml:"hierarchy>node"`
}
type xmlDisplay struct {
	ID      int         `xml:"id,attr"`
	Windows []xmlWindow `xml:"window"`
}
type xmlDisplays struct {
	Displays []xmlDisplay `xml:"display"`
}

var boundsRe = regexp.MustCompile(`^\[(-?\d+),(-?\d+)\]\[(-?\d+),(-?\d+)\]$`)

func parseBounds(s string) (x1, y1, x2, y2 int, ok bool) {
	m := boundsRe.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, 0, 0, false
	}
	v := make([]int, 4)
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v[0], v[1], v[2], v[3], true
}

// parseUIDump tira da leitura só a tela `display` (as outras, como a física do host, são descartadas).
func parseUIDump(raw []byte, display int) (*UITree, bool, error) {
	// o uiautomator escreve "UI hierchary dumped to: /dev/tty" depois do xml
	if i := bytes.LastIndex(raw, []byte("</displays>")); i >= 0 {
		raw = raw[:i+len("</displays>")]
	}
	if i := bytes.Index(raw, []byte("<?xml")); i > 0 {
		raw = raw[i:]
	}
	var doc xmlDisplays
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil, false, fmt.Errorf("leitura da tela inválida: %w", err)
	}
	for _, d := range doc.Displays {
		if d.ID != display {
			continue
		}
		t := &UITree{At: time.Now()}
		for _, w := range d.Windows {
			if _, _, x2, y2, ok := parseBounds(w.Bounds); ok {
				t.Width, t.Height = max(t.Width, x2), max(t.Height, y2)
			}
			for _, n := range w.Hierarchy {
				collectNodes(n, t)
			}
		}
		return t, true, nil
	}
	return nil, false, nil
}

func collectNodes(n xmlNode, t *UITree) {
	a := map[string]string{}
	for _, at := range n.Attrs {
		a[at.Name.Local] = at.Value
	}
	b := func(k string) bool { return a[k] == "true" }
	x1, y1, x2, y2, ok := parseBounds(a["bounds"])
	if ok && x2 > x1 && y2 > y1 {
		e := UIElement{
			Text: a["text"], Desc: a["content-desc"], Hint: a["hint"], ID: a["resource-id"], Class: a["class"], Package: a["package"],
			X: x1, Y: y1, W: x2 - x1, H: y2 - y1,
			Clickable: b("clickable") || b("long-clickable"), Scrollable: b("scrollable"), Checkable: b("checkable"), Checked: b("checked"),
			Selected: b("selected"), Focused: b("focused"), Enabled: b("enabled"),
			Editable: strings.HasSuffix(a["class"], "EditText"),
		}
		// só o que serve para achar ou tocar (como o mobile-mcp): texto, descrição, id ou tocável
		if e.Text != "" || e.Desc != "" || e.Hint != "" || e.ID != "" || e.Clickable || e.Scrollable || e.Checkable || e.Editable {
			t.Elements = append(t.Elements, e)
		}
	}
	for _, c := range n.Nodes {
		collectNodes(c, t)
	}
}

// uiLocks: um UiAutomation por vez no celular (o Android só aceita um conectado)
var uiLocks sync.Map // serial → *sync.Mutex

// UITree lê a tela da sessão. Erro se a sessão não é essa ou o vídeo não está na tela virtual.
func (r *Registry) UITree(ctx context.Context, serial, sessionID string) (*UITree, error) {
	if _, err := r.sessionProfile(serial, sessionID); err != nil {
		return nil, err
	}
	var st *Stream
	if r.streams != nil {
		st = r.streams.Get(serial)
	}
	if st == nil {
		return nil, errors.New("o vídeo da sessão não está rodando")
	}
	virtual, display := st.Display()
	if !virtual || display <= 0 {
		return nil, errors.New("a tela da sessão ainda não abriu")
	}
	// leitor rápido (uiserver.go): 15–200 ms; se não der, o `uiautomator dump` abaixo (4–6 s)
	if t, err := r.readFast(ctx, serial, display); err == nil {
		if w, h := st.size(); t.Width == 0 && w > 0 {
			t.Width, t.Height = w, h
		}
		return t, nil
	} else if !strings.Contains(err.Error(), "indisponível") {
		log.Printf("%s: leitor rápido: %v (usando o uiautomator)", serial, err)
	}
	StopUIServer(serial) // o uiautomator e o leitor rápido não podem estar conectados juntos
	mu, _ := uiLocks.LoadOrStore(serial, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	var lastErr error = errors.New("a tela da sessão não apareceu na leitura")
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, err := r.adb.Run(ctx, serial, 25*time.Second, "exec-out", "uiautomator", "dump", "--windows", "/dev/tty")
		if err != nil {
			lastErr = err
			continue
		}
		t, found, err := parseUIDump(raw, display)
		if err != nil {
			lastErr = err
			continue
		}
		if found {
			if w, h := st.size(); t.Width == 0 && w > 0 {
				t.Width, t.Height = w, h
			}
			return t, nil
		}
		if err := sleepCtx(ctx, 300*time.Millisecond); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

// Find acha o elemento do seletor (nil se não achou). Texto e descrição: igual, sem diferenciar
// maiúsculas; se nenhum igual, o que começa com o texto (o app pode acrescentar um contador).
func (t *UITree) Find(s Selector) *UIElement {
	match := func(e UIElement, loose bool) bool {
		eq := func(want, got string) bool {
			if want == "" {
				return true
			}
			if strings.EqualFold(strings.TrimSpace(want), strings.TrimSpace(got)) {
				return true
			}
			return loose && got != "" && strings.HasPrefix(strings.ToLower(got), strings.ToLower(want))
		}
		return (s.ID == "" || s.ID == e.ID) && (s.Class == "" || s.Class == e.Class) && eq(s.Text, e.Text) && eq(s.Desc, e.Desc)
	}
	for _, loose := range []bool{false, true} {
		n := 0
		for i := range t.Elements {
			if match(t.Elements[i], loose) {
				if n == s.Index {
					return &t.Elements[i]
				}
				n++
			}
		}
	}
	return nil
}

// ElementAt devolve o elemento mais específico (menor) sob o ponto, preferindo os tocáveis.
func (t *UITree) ElementAt(px, py int) *UIElement {
	var best *UIElement
	for i := range t.Elements {
		e := &t.Elements[i]
		if px < e.X || py < e.Y || px >= e.X+e.W || py >= e.Y+e.H {
			continue
		}
		if best == nil || e.W*e.H < best.W*best.H || (e.Clickable && !best.Clickable && e.W*e.H <= best.W*best.H*4) {
			best = e
		}
	}
	return best
}

// SelectorFor monta o seletor de um elemento: id, texto e descrição que ele tiver; Index se houver
// outros iguais antes dele. nil se não dá para achar de novo pelo que ele é.
func (t *UITree) SelectorFor(e *UIElement) *Selector {
	if e == nil {
		return nil
	}
	s := &Selector{ID: e.ID, Text: e.Text, Desc: e.Desc}
	// texto que muda a cada vez (contador, hora, número de curtidas) atrapalha: só guarda texto curto
	if len([]rune(s.Text)) > 40 {
		s.Text = ""
	}
	if len([]rune(s.Desc)) > 60 {
		s.Desc = ""
	}
	if s.empty() {
		return nil
	}
	for i := 0; i < 50; i++ {
		s.Index = i
		if f := t.Find(*s); f == e {
			return s
		} else if f == nil {
			break
		}
	}
	return nil
}
