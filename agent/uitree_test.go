package main

import "testing"

// a read with two displays: the physical one (0, the host's) and the session's (9); only 9 may come out
const dumpTwoDisplays = `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><displays>` +
	`<display id="0"><window index="0" title="Host" bounds="[0,0][720,1600]"><hierarchy rotation="0">` +
	`<node index="0" text="segredo do host" resource-id="host:id/x" class="android.widget.TextView" package="host" content-desc="" clickable="true" enabled="true" bounds="[0,0][720,100]" /></hierarchy></window></display>` +
	`<display id="9"><window index="0" title="TikTok" bounds="[0,0][720,1600]"><hierarchy rotation="0">` +
	`<node index="0" text="" resource-id="" class="android.widget.FrameLayout" package="com.zhiliaoapp.musically" content-desc="" clickable="false" enabled="true" bounds="[0,0][720,1600]">` +
	`<node index="0" text="" resource-id="app:id/dialog" class="android.widget.FrameLayout" package="com.zhiliaoapp.musically" content-desc="Dialog" clickable="false" enabled="true" bounds="[30,611][690,989]">` +
	`<node index="0" text="Agree and continue" resource-id="" class="android.widget.Button" package="com.zhiliaoapp.musically" content-desc="" clickable="true" enabled="true" bounds="[30,900][690,989]" />` +
	`<node index="1" text="Agree and continue" resource-id="" class="android.widget.Button" package="com.zhiliaoapp.musically" content-desc="" clickable="true" enabled="true" bounds="[30,1000][690,1089]" />` +
	`</node></node></hierarchy></window></display></displays>UI hierchary dumped to: /dev/tty`

func TestParseUIDumpOnlySessionDisplay(t *testing.T) {
	tree, found, err := parseUIDump([]byte(dumpTwoDisplays), 9)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if tree.Width != 720 || tree.Height != 1600 {
		t.Fatalf("size %dx%d", tree.Width, tree.Height)
	}
	for _, e := range tree.Elements {
		if e.Text == "segredo do host" || e.Package == "host" {
			t.Fatal("element from the host's display leaked")
		}
	}
	if len(tree.Elements) != 3 { // dialog (description + id) and the two buttons; the empty FrameLayout is left out
		t.Fatalf("elements: %+v", tree.Elements)
	}
	if _, found, _ := parseUIDump([]byte(dumpTwoDisplays), 5); found {
		t.Fatal("found a display that does not exist")
	}
}

func TestFindAndSelectorFor(t *testing.T) {
	tree, _, _ := parseUIDump([]byte(dumpTwoDisplays), 9)
	e := tree.Find(Selector{Text: "agree and continue"})
	if e == nil || e.Y != 900 {
		t.Fatalf("first button: %+v", e)
	}
	second := tree.Find(Selector{Text: "Agree and continue", Index: 1})
	if second == nil || second.Y != 1000 {
		t.Fatalf("second button: %+v", second)
	}
	if tree.Find(Selector{Text: "Agree"}) == nil {
		t.Fatal("the start of the text should match")
	}
	if tree.Find(Selector{Text: "Recusar"}) != nil {
		t.Fatal("found a button that does not exist")
	}
	at := tree.ElementAt(360, 1040)
	if at == nil || at.Y != 1000 {
		t.Fatalf("element under the point: %+v", at)
	}
	sel := tree.SelectorFor(at)
	if sel == nil || sel.Text != "Agree and continue" || sel.Index != 1 {
		t.Fatalf("selector: %+v", sel)
	}
	if got := tree.Find(*sel); got != at {
		t.Fatal("the selector does not find the same element")
	}
}
