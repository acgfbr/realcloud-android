package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"0.14.4", "0.14.3", true},
		{"0.15.0", "0.14.9", true},
		{"0.14.10", "0.14.9", true}, // a number, not text
		{"0.14.3", "0.14.3", false},
		{"0.14.2", "0.14.3", false},
		{"1.0", "0.99.99", true},
		{"lixo", "0.1.0", false},
		{"", "0.1.0", false},
		{"0.14.4\n", "0.14.3", true},
	} {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestShouldUpdateSkipsRolledBackVersion(t *testing.T) {
	now := time.Now()
	bad := updateState{Phase: "rolled_back", Bad: "0.14.4", BadAt: now.Add(-time.Hour).UnixMilli()}
	if shouldUpdate("0.14.3", "0.14.4", bad, now) {
		t.Error("a version that was just rolled back should not be tried again")
	}
	if !shouldUpdate("0.14.3", "0.14.5", bad, now) {
		t.Error("a version newer than the bad one should be tried")
	}
	if !shouldUpdate("0.14.3", "0.14.4", bad, now.Add(updateBadFor)) {
		t.Error("after updateBadFor it tries again")
	}
	if shouldUpdate("0.14.3", "0.14.3", updateState{}, now) || shouldUpdate("0.14.3", "0.14.2", updateState{}, now) {
		t.Error("same or older version does not update")
	}
}

func sumsFor(name string, data []byte) []byte {
	h := sha256.Sum256(data)
	return []byte(hex.EncodeToString(h[:]) + "  " + name + "\n")
}

func TestVerifySum(t *testing.T) {
	bin := []byte("binário")
	sums := append([]byte("0000000000000000000000000000000000000000000000000000000000000000  realagent-linux-amd64\n"), sumsFor("realagent-windows-amd64.exe", bin)...)
	if err := verifySum(sums, "realagent-windows-amd64.exe", bin); err != nil {
		t.Errorf("correct hash refused: %v", err)
	}
	if err := verifySum(sums, "realagent-windows-amd64.exe", []byte("adulterado")); err == nil {
		t.Error("a different hash should be refused")
	}
	if err := verifySum(sums, "realagent-darwin-arm64", bin); err == nil {
		t.Error("no line in SHA256SUMS should be refused")
	}
	if err := verifySum([]byte("abc  realagent-darwin-arm64\n"), "realagent-darwin-arm64", bin); err == nil {
		t.Error("an invalid line should be refused")
	}
	if err := verifySum(nil, "realagent-darwin-arm64", bin); err == nil {
		t.Error("an empty SHA256SUMS should be refused")
	}
}

func TestBusyReason(t *testing.T) {
	if why := busyReason(nil); why != "" {
		t.Errorf("with no phones it should be idle: %s", why)
	}
	idle := []Device{{Serial: "a", Status: StatusReady}, {Serial: "b", Status: StatusQuarantine}, {Serial: "c", Status: StatusOffline}}
	if why := busyReason(idle); why != "" {
		t.Errorf("free/quarantine/offline should be idle: %s", why)
	}
	for name, d := range map[string]Device{
		"sessão":     {Serial: "x", Session: &Session{ID: "s"}},
		"limpeza":    {Serial: "x", Status: StatusCleaning},
		"limpeza2":   {Serial: "x", cleaning: true},
		"instalando": {Serial: "x", Profile: &ProfileStatus{Installing: "WhatsApp"}},
		"preparo":    {Serial: "x", warming: true},
		"pré-aquece": {Serial: "x", prewarm: true},
	} {
		if why := busyReason(append(idle, d)); why == "" {
			t.Errorf("%s: should block the swap", name)
		}
	}
}

func TestTrialAction(t *testing.T) {
	now := time.Now()
	st := updateState{Phase: "trial", From: "0.14.3", To: "0.14.4", Deadline: now.Add(5 * time.Minute).UnixMilli(), Starts: 1}
	if a := trialAction(st, "0.14.4", now, true, true); a != "confirm" {
		t.Errorf("connected: %s", a)
	}
	if a := trialAction(st, "0.14.4", now, false, true); a != "wait" {
		t.Errorf("within the deadline: %s", a)
	}
	late := now.Add(10 * time.Minute)
	if a := trialAction(st, "0.14.4", late, false, true); a != "rollback" {
		t.Errorf("past the deadline with internet: %s", a)
	}
	if a := trialAction(st, "0.14.4", late, false, false); a != "wait" {
		t.Errorf("no internet is not the version's fault: %s", a)
	}
	loop := st
	loop.Starts = updateMaxStarts + 1
	if a := trialAction(loop, "0.14.4", now, false, true); a != "rollback" {
		t.Errorf("crash loop on startup: %s", a)
	}
	if a := trialAction(st, "0.14.3", now, false, true); a != "none" {
		t.Errorf("another version running: %s", a)
	}
	if a := trialAction(updateState{Phase: "ok"}, "0.14.4", now, false, true); a != "none" {
		t.Errorf("no test: %s", a)
	}
}

func TestSelfUpdateAllowed(t *testing.T) {
	dir := "/home/u/.local/share/realcloud"
	if ok, _ := selfUpdateAllowed("1", dir+"/realagent", dir, "linux", false); !ok {
		t.Error("a release in the installer folder should update")
	}
	if ok, _ := selfUpdateAllowed("", dir+"/realagent", dir, "linux", false); ok {
		t.Error("a development build must not update itself")
	}
	if ok, _ := selfUpdateAllowed("1", "/Users/dono/real.cloud/agent/bin/realagent", dir, "darwin", false); ok {
		t.Error("a binary outside the installer folder (agent/bin) must not update itself")
	}
	if ok, _ := selfUpdateAllowed("1", dir+"/realagent", dir, "linux", true); ok {
		t.Error("opt-out ignored")
	}
	if ok, _ := selfUpdateAllowed("1", dir+"/realagent.prev", dir, "linux", false); ok {
		t.Error("only the binary with the installer's name")
	}
	if runtime.GOOS == "windows" {
		w := `C:\Users\Ana\AppData\Local\RealCloud`
		if ok, why := selfUpdateAllowed("1", strings.ToLower(w)+`\REALAGENT.EXE`, w, "windows", false); !ok {
			t.Errorf("Windows is case-insensitive: %s", why)
		}
	}
}

func TestArgValue(t *testing.T) {
	args := []string{"-state", "s", "-addr=127.0.0.1:9", "--log-file", `C:\x\agent.log`}
	if argValue(args, "addr") != "127.0.0.1:9" || argValue(args, "log-file") != `C:\x\agent.log` || argValue(args, "nada") != "" {
		t.Error("argValue")
	}
}

// the whole flow against a test server: checks, waits for idleness, swaps and keeps the previous one
func TestUpdaterCheckSwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake binary is a shell script")
	}
	oldIdle, oldPoll := updateIdleFor, updateIdlePoll
	updateIdleFor, updateIdlePoll = 50*time.Millisecond, 10*time.Millisecond
	defer func() { updateIdleFor, updateIdlePoll = oldIdle, oldPoll }()

	newBin := []byte("#!/bin/sh\necho 9.9.9\n")
	asset := "realagent-" + runtime.GOOS + "-" + runtime.GOARCH
	sums := sumsFor(asset, newBin)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/VERSION":
			w.Write([]byte("9.9.9\n"))
		case "/SHA256SUMS":
			w.Write(sums)
		case "/" + asset:
			w.Write(newBin)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	setup := func(t *testing.T) (*Updater, *string) {
		dir := t.TempDir()
		exe := filepath.Join(dir, "realagent")
		os.WriteFile(exe, []byte("antigo"), 0o755)
		var restarted string
		u := &Updater{base: srv.URL, dir: dir, exe: exe, goos: runtime.GOOS, arch: runtime.GOARCH, reg: testRegistry(t),
			client: srv.Client(), kick: make(chan string, 1), upCh: make(chan struct{}),
			restart: func(e string) { restarted = e }}
		return u, &restarted
	}

	t.Run("troca", func(t *testing.T) {
		u, restarted := setup(t)
		if !u.check(context.Background()) {
			t.Fatal("should have updated")
		}
		if b, _ := os.ReadFile(u.exe); string(b) != string(newBin) {
			t.Error("the new binary was not put in place")
		}
		if b, _ := os.ReadFile(u.prevPath()); string(b) != "antigo" {
			t.Error("the previous one was not kept")
		}
		if *restarted != u.exe {
			t.Error("did not ask for a restart")
		}
		st := u.load()
		if st.Phase != "trial" || st.From != agentVersion || st.To != "9.9.9" {
			t.Errorf("state %+v", st)
		}
		if !u.reg.draining.Load() {
			t.Error("should refuse a new session until restart")
		}
	})

	t.Run("espera a sessão acabar", func(t *testing.T) {
		u, restarted := setup(t)
		addDevice(u.reg, "a", 30)
		if _, err := u.reg.Reserve("a", "ana"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		if u.check(ctx) {
			t.Fatal("swapped with a session open")
		}
		if b, _ := os.ReadFile(u.exe); string(b) != "antigo" || *restarted != "" {
			t.Error("touched the binary with a session open")
		}
		if _, err := os.Stat(u.newPath()); err == nil {
			t.Error("the downloaded binary was left over")
		}
	})

	t.Run("hash errado", func(t *testing.T) {
		u, _ := setup(t)
		good := sums
		sums = sumsFor(asset, []byte("outro"))
		defer func() { sums = good }()
		if u.check(context.Background()) {
			t.Fatal("accepted a wrong hash")
		}
		if b, _ := os.ReadFile(u.exe); string(b) != "antigo" {
			t.Error("swapped with a wrong hash")
		}
	})

	t.Run("sem linha no SHA256SUMS", func(t *testing.T) {
		u, _ := setup(t)
		good := sums
		sums = sumsFor("realagent-plan9-mips", newBin)
		defer func() { sums = good }()
		if u.check(context.Background()) {
			t.Fatal("accepted a binary not on the list")
		}
	})

	t.Run("versão diferente da anunciada", func(t *testing.T) {
		u, _ := setup(t)
		good, goodBin := sums, newBin
		newBin = []byte("#!/bin/sh\necho 1.0.0\n")
		sums = sumsFor(asset, newBin)
		defer func() { sums, newBin = good, goodBin }()
		if u.check(context.Background()) {
			t.Fatal("accepted a binary that reports another version")
		}
	})

	t.Run("volta para a anterior", func(t *testing.T) {
		u, restarted := setup(t)
		os.WriteFile(u.prevPath(), []byte("anterior"), 0o755)
		u.save(updateState{Phase: "trial", From: "0.1.0", To: agentVersion, Deadline: time.Now().UnixMilli()})
		if !u.rollback(context.Background(), "teste") {
			t.Fatal("did not roll back")
		}
		if b, _ := os.ReadFile(u.exe); string(b) != "anterior" || *restarted != u.exe {
			t.Error("the previous binary did not come back")
		}
		st := u.load()
		if st.Phase != "rolled_back" || st.Bad != agentVersion {
			t.Errorf("state %+v", st)
		}
		if shouldUpdate("0.1.0", agentVersion, st, time.Now()) {
			t.Error("the rolled-back version would be tried again right away")
		}
	})
}

func TestReserveRefusedWhileDraining(t *testing.T) {
	r := testRegistry(t)
	addDevice(r, "a", 30)
	r.draining.Store(true)
	if _, err := r.Reserve("a", "ana"); !errors.Is(err, ErrBusy) {
		t.Fatalf("should refuse during the update: %v", err)
	}
}
