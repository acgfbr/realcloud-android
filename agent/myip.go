package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"sync"
)

// "Meu IP" (My IP): a screen of the phone app (android/host-splash, MyIpActivity) offered in every
// session, next to the apps the host allowed. It shows the exit IP the renter's apps see (through the
// renter's proxy) and the approximate place on a map. The picker lists it under the app's package.
const (
	myIPName     = "Meu IP"
	myIPActivity = splashPkg + "/.MyIpActivity"
)

var myIPApp = CatalogApp{Name: myIPName, Package: splashPkg, Category: "tools"}

var myIPIconPNG = sync.OnceValue(drawMyIPIcon)

// drawMyIPIcon: 96 px icon drawn here (no asset to ship): blue rounded square with a white map pin.
func drawMyIPIcon() []byte {
	const n = 96
	img := image.NewRGBA(image.Rect(0, 0, n, n))
	blue := color.RGBA{0x3B, 0x82, 0xF6, 0xFF}
	white := color.RGBA{0xFF, 0xFF, 0xFF, 0xFF}
	const r = 22.0                 // corner radius
	cx, cy, pr := 48.0, 40.0, 20.0 // pin head
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			fx, fy := float64(x)+0.5, float64(y)+0.5
			// rounded square
			dx := math.Max(math.Max(r-fx, fx-(n-r)), 0)
			dy := math.Max(math.Max(r-fy, fy-(n-r)), 0)
			if dx*dx+dy*dy > r*r {
				continue
			}
			c := blue
			d := math.Hypot(fx-cx, fy-cy)
			// pin: circle plus a triangle down to the tip at y=76
			inTip := fy >= cy && fy <= 76 && math.Abs(fx-cx) <= pr*(76-fy)/(76-cy)*0.85
			if (d <= pr || inTip) && d > 8 {
				c = white
			}
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}
