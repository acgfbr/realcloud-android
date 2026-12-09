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

// The session screen as text: the elements (buttons, fields, texts) of scrcpy's virtual display, so the
// AI can tap by element and automations can find the button even if the app moves it around.
//
// `uiautomator dump --windows` (an option not in the help, present from Android 11 to 16) uses the
// shell's UiAutomation with getWindowsOnAllDisplays(): it returns the windows of each display, including
// scrcpy's virtual one and the work profile apps. Tested on the A06 (Android 16, One UI) on
// 08/12/2026: ~3 s per read; the first one after a while sometimes comes without the virtual display
// (Android starts tracking the windows at that moment), so it retries.
//
// Host privacy: the read also brings the physical display (user 0); only the session display leaves
// here, the rest is discarded in memory. Nothing is written on the phone (output to /dev/tty).

// UIElement is a screen element, in session-display pixels (the same as the screenshot's).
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

// UITree is the session screen: size and elements, in tree order.
type UITree struct {
	Width    int         `json:"width"`
	Height   int         `json:"height"`
	Elements []UIElement `json:"elements"`
	At       time.Time   `json:"-"`
}

// Selector finds an element by what it is, not by position (automation step, AI tap).
// Empty fields do not count; Index picks among several identical ones (0 = the first).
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

// uiautomator's xml: <displays><display id><window …><hierarchy><node …><node …>…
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

// parseUIDump extracts only the `display` screen from the read (the others, like the host's physical one, are discarded).
func parseUIDump(raw []byte, display int) (*UITree, bool, error) {
	// uiautomator writes "UI hierchary dumped to: /dev/tty" after the xml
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
		// only what is useful for finding or tapping (like mobile-mcp): text, description, id or tappable
		if e.Text != "" || e.Desc != "" || e.Hint != "" || e.ID != "" || e.Clickable || e.Scrollable || e.Checkable || e.Editable {
			t.Elements = append(t.Elements, e)
		}
	}
	for _, c := range n.Nodes {
		collectNodes(c, t)
	}
}

// uiLocks: one UiAutomation at a time on the phone (Android only accepts one connected)
var uiLocks sync.Map // serial → *sync.Mutex

// UITree reads the session screen. Error if the session does not match or the video is not on the virtual display.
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
	// fast reader (uiserver.go): 15–200 ms; if it fails, the `uiautomator dump` below (4–6 s)
	if t, err := r.readFast(ctx, serial, display); err == nil {
		if w, h := st.size(); t.Width == 0 && w > 0 {
			t.Width, t.Height = w, h
		}
		return t, nil
	} else if !strings.Contains(err.Error(), "indisponível") {
		log.Printf("%s: leitor rápido: %v (usando o uiautomator)", serial, err)
	}
	StopUIServer(serial) // uiautomator and the fast reader cannot be connected at the same time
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

// Find finds the selector's element (nil if not found). Text and description: exact match,
// case-insensitive; if none matches, one that starts with the text (the app may append a counter).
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

// ElementAt returns the most specific (smallest) element under the point, preferring tappable ones.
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

// SelectorFor builds an element's selector: whatever id, text and description it has; Index if there are
// identical ones before it. nil if it cannot be found again by what it is.
func (t *UITree) SelectorFor(e *UIElement) *Selector {
	if e == nil {
		return nil
	}
	s := &Selector{ID: e.ID, Text: e.Text, Desc: e.Desc}
	// text that changes every time (counter, time, number of likes) gets in the way: only keep short text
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
