package main

import "testing"

func TestUsbGone(t *testing.T) {
	if !usbGone("apagar o perfil 49: continua no celular depois de várias tentativas ( adb shell pm remove-user 49: adb: device '23f53354b91e7ece' not found)") {
		t.Error("phone off USB treated as cleanup failure")
	}
	if usbGone("apps continuam suspensos: F com.instagram.android") {
		t.Error("real cleanup failure treated as USB loss")
	}
}
