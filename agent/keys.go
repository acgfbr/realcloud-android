package main

// Keys the renter may send (Phase 2, role-based permissions). The key goes via scrcpy to the
// session's virtual display, but Android handles system keys on the whole device: Power
// turns off the host's screen (holding it opens the power-off menu), volume and mute change the phone's sound,
// camera, assistant, settings, brightness, call... Only the host's local dashboard (debug
// session) sends those. The renter gets navigation and text editing.
var renterKeys = func() map[int32]bool {
	m := map[int32]bool{
		3: true, 4: true, 187: true, // home, back, recents (on the virtual display, home/recents open the picker)
		19: true, 20: true, 21: true, 22: true, // arrows
		61: true, 62: true, 66: true, 67: true, 111: true, 112: true, // tab, space, enter, delete, esc, forward delete
		92: true, 93: true, 122: true, 123: true, // page up/down, line start/end
		277: true, 278: true, 279: true, // cut, copy, paste
	}
	for k := int32(7); k <= 16; k++ { // 0–9
		m[k] = true
	}
	for k := int32(29); k <= 56; k++ { // A–Z, comma, period (Ctrl+A/C/X/Y/Z)
		m[k] = true
	}
	for k := int32(68); k <= 77; k++ { // ` - = [ ] \ ; ' / @
		m[k] = true
	}
	m[81] = true // +
	return m
}()

// keyAllowed: key sent in the session. A debug session (host's local dashboard) may do anything.
func keyAllowed(debug bool, key int32) bool {
	return debug || renterKeys[key]
}
