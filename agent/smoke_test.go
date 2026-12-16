package main

import (
	"strings"
	"testing"
)

func TestImeWindowShown(t *testing.T) {
	dump := `WINDOW MANAGER WINDOWS (dumpsys window windows)
  Window #0 Window{25c7da0 u17 InputMethod}:
    mDisplayId=10 mSession=Session{ca47d6f 10819:u17a10204} mClient=android.os.BinderProxy@13635d2
    mHasSurface=true isReadyForDisplay()=true mWindowRemovalAllowed=false
      Surface: shown=true layer=0 alpha=1.0 rect=(0.0,0.0)  transform=(1.0, 0.0, 0.0, 1.0)
    isVisible=true
  Window #1 Window{2d3c4e3 u17 cloud.real.host/cloud.real.host.TestActivity}:
    mDisplayId=10 rootTaskId=60
    isVisible=true
`
	if !imeWindowShown(dump, 10) {
		t.Error("teclado visível na tela 10 não detectado")
	}
	if imeWindowShown(dump, 0) {
		t.Error("tela 0 não tem teclado")
	}
	hidden := strings.Replace(dump, "Surface: shown=true", "Surface: shown=false", 1)
	if imeWindowShown(hidden, 10) {
		t.Error("superfície escondida não conta")
	}
}
