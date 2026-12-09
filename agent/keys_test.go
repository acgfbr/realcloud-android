package main

import "testing"

func TestRenterKeys(t *testing.T) {
	for _, k := range []int32{26, 223, 224, 24, 25, 164, 27, 176, 219, 231, 220, 221, 5, 6, 83, 84, 284} {
		if keyAllowed(false, k) {
			t.Errorf("system key %d allowed for the renter", k)
		}
		if !keyAllowed(true, k) {
			t.Errorf("key %d blocked on the host dashboard", k)
		}
	}
	// what the app sends: navigation, Enter/Delete/arrows/Tab/Esc and Ctrl+A/C/X/Y/Z
	for _, k := range []int32{3, 4, 187, 66, 67, 19, 20, 21, 22, 61, 29, 31, 52, 53, 54} {
		if !keyAllowed(false, k) {
			t.Errorf("app key %d blocked", k)
		}
	}
	// automations only use keys the renter is allowed to send
	for k := range autoKeys {
		if !renterKeys[k] {
			t.Errorf("automation key %d not on the renter's list", k)
		}
	}
}
