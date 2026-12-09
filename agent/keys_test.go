package main

import "testing"

func TestRenterKeys(t *testing.T) {
	for _, k := range []int32{26, 223, 224, 24, 25, 164, 27, 176, 219, 231, 220, 221, 5, 6, 83, 84, 284} {
		if keyAllowed(false, k) {
			t.Errorf("tecla de sistema %d liberada para quem aluga", k)
		}
		if !keyAllowed(true, k) {
			t.Errorf("tecla %d bloqueada no painel do host", k)
		}
	}
	// o que o app manda: navegação, Enter/Apagar/setas/Tab/Esc e Ctrl+A/C/X/Y/Z
	for _, k := range []int32{3, 4, 187, 66, 67, 19, 20, 21, 22, 61, 29, 31, 52, 53, 54} {
		if !keyAllowed(false, k) {
			t.Errorf("tecla %d do app bloqueada", k)
		}
	}
	// as automações só usam teclas que quem aluga pode mandar
	for k := range autoKeys {
		if !renterKeys[k] {
			t.Errorf("tecla de automação %d fora da lista de quem aluga", k)
		}
	}
}
