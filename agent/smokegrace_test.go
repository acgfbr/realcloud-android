package main

import "testing"

func TestOnlyTransient(t *testing.T) {
	if !onlyTransient([]string{"network"}) || !onlyTransient([]string{"keyboard", "text"}) {
		t.Error("network/keyboard failures should be transient")
	}
	if onlyTransient([]string{"network", "physical_screen"}) || onlyTransient([]string{"session_end"}) || onlyTransient(nil) {
		t.Error("privacy/cleanup failures must take the phone out right away")
	}
}
