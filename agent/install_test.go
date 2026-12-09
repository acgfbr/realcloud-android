package main

import (
	"runtime"
	"strings"
	"testing"
)

// the service points to the user's fixed folder, with token and state outside Documents
func TestPlanInstall(t *testing.T) {
	p, err := planInstall("state/platform.token", "/opt/adb/adb")
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		if err == nil {
			t.Fatal("unsupported system should return an error")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p.dir, "Documents") {
		t.Errorf("folder inside Documents (launchd cannot read it): %s", p.dir)
	}
	for _, want := range []string{p.bin, p.token, "wss://api.real.cloud/v1/agent/connect", "/opt/adb/adb"} {
		if !strings.Contains(p.unit, want) {
			t.Errorf("service missing %q", want)
		}
	}
	if len(p.load) == 0 || len(p.unload) == 0 {
		t.Error("missing load/unload commands")
	}
}

// Windows: user scheduled task, without administrator, with the log in a file and quotes in the paths
func TestPlanInstallWindows(t *testing.T) {
	p, err := planInstallFor("windows", `C:\Users\Ana Maria`, `C:\Users\Ana Maria\AppData\Local`, "S-1-5-21-1-2-3-1001", "state/platform.token", `C:\Users\Ana Maria\AppData\Local\RealCloud\platform-tools\adb.exe`)
	if err != nil {
		t.Fatal(err)
	}
	if p.dir != `C:\Users\Ana Maria\AppData\Local\RealCloud` || p.bin != p.dir+`\realagent.exe` {
		t.Errorf("folder %s binary %s", p.dir, p.bin)
	}
	for _, want := range []string{"<LogonType>InteractiveToken</LogonType>", "<RunLevel>LeastPrivilege</RunLevel>", "S-1-5-21-1-2-3-1001",
		"<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>", "<MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>",
		"<Command>" + p.bin + "</Command>", `-log-file "C:\Users\Ana Maria\AppData\Local\RealCloud\agent.log"`,
		`-state "C:\Users\Ana Maria\AppData\Local\RealCloud\state"`, "wss://api.real.cloud/v1/agent/connect"} {
		if !strings.Contains(p.unit, want) {
			t.Errorf("task missing %q", want)
		}
	}
	b := p.unitBytes()
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xFE || b[2] != '<' || b[3] != 0 {
		t.Error("task XML should be UTF-16 LE with BOM")
	}
	if len(p.load) != 2 || p.load[0][0] != "schtasks" || len(p.remove) == 0 {
		t.Errorf("commands %v %v", p.load, p.remove)
	}
}

func TestWinQuote(t *testing.T) {
	for in, want := range map[string]string{
		`C:\x\a.exe`:         `C:\x\a.exe`,
		`C:\Program Files\x`: `"C:\Program Files\x"`,
		`C:\dir with space\`: `"C:\dir with space\\"`,
		`a"b`:                `"a\"b"`,
		``:                   `""`,
	} {
		if got := winQuote(in); got != want {
			t.Errorf("winQuote(%q) = %q, want %q", in, got, want)
		}
	}
}
