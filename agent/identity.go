package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Session identity: what an app inside the profile sees as "this device". Each session
// has a new work profile, so the Android ID (the base from which each app derives its own, by signing
// key) is new every session and different from the host's side. It goes into the audit as proof.
//
// What does NOT change between sessions (it's hardware): model, system fingerprint, serial and
// IMEI. Regular apps can't read the serial or IMEI since Android 10 (they need a system permission);
// the MAC an app sees is randomized per network. We record the serial only for the internal audit.

type SessionIdentity struct {
	ProfileUser   int    `json:"profileUser"`
	AndroidID     string `json:"androidId"`     // from the profile (changes every session)
	HostAndroidID string `json:"hostAndroidId"` // from user 0 (the host); must never match
	Serial        string `json:"serial"`        // hardware; doesn't change
	Fingerprint   string `json:"fingerprint"`   // system; doesn't change
	Model         string `json:"model"`
	CapturedAt    int64  `json:"capturedAt"`
}

// readIdentity reads the identifiers with the profile already started.
func (r *Registry) readIdentity(ctx context.Context, serial string, user int) *SessionIdentity {
	get := func(cmd string) string {
		out, err := r.adb.Shell(ctx, serial, cmd, 10*time.Second)
		if err != nil {
			return ""
		}
		v := strings.TrimSpace(out)
		if v == "null" {
			return ""
		}
		return v
	}
	return &SessionIdentity{
		ProfileUser:   user,
		AndroidID:     get(fmt.Sprintf("settings get --user %d secure android_id", user)),
		HostAndroidID: get("settings get --user 0 secure android_id"),
		Serial:        get("getprop ro.serialno"),
		Fingerprint:   get("getprop ro.build.fingerprint"),
		Model:         get("getprop ro.product.model"),
		CapturedAt:    time.Now().UnixMilli(),
	}
}

// lastIdentity keeps the Android ID of each phone's last session (so the smoke test can prove it changed).
func (s *Store) SaveLastIdentity(serial string, id *SessionIdentity) {
	b, _ := json.Marshal(id)
	os.WriteFile(s.jsonPath("identity", serial), b, 0o600)
}

func (s *Store) LoadLastIdentity(serial string) *SessionIdentity {
	b, err := os.ReadFile(s.jsonPath("identity", serial))
	if err != nil {
		return nil
	}
	var id SessionIdentity
	if json.Unmarshal(b, &id) != nil {
		return nil
	}
	return &id
}
