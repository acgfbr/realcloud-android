package main

import (
	"runtime"
	"strings"
	"testing"
)

// o serviço aponta para a pasta fixa do usuário, com token e estado fora de Documentos
func TestPlanInstall(t *testing.T) {
	p, err := planInstall("state/platform.token", "/opt/adb/adb")
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		if err == nil {
			t.Fatal("sistema sem suporte deveria dar erro")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p.dir, "Documents") {
		t.Errorf("pasta dentro de Documentos (o launchd não lê): %s", p.dir)
	}
	for _, want := range []string{p.bin, p.token, "wss://api.real.cloud/v1/agent/connect", "/opt/adb/adb"} {
		if !strings.Contains(p.unit, want) {
			t.Errorf("serviço sem %q", want)
		}
	}
	if len(p.load) == 0 || len(p.unload) == 0 {
		t.Error("sem comandos de carregar/descarregar")
	}
}

// Windows: tarefa agendada do usuário, sem administrador, com o log em arquivo e aspas nos caminhos
func TestPlanInstallWindows(t *testing.T) {
	p, err := planInstallFor("windows", `C:\Users\Ana Maria`, `C:\Users\Ana Maria\AppData\Local`, "S-1-5-21-1-2-3-1001", "state/platform.token", `C:\Users\Ana Maria\AppData\Local\RealCloud\platform-tools\adb.exe`)
	if err != nil {
		t.Fatal(err)
	}
	if p.dir != `C:\Users\Ana Maria\AppData\Local\RealCloud` || p.bin != p.dir+`\realagent.exe` {
		t.Errorf("pasta %s binário %s", p.dir, p.bin)
	}
	for _, want := range []string{"<LogonType>InteractiveToken</LogonType>", "<RunLevel>LeastPrivilege</RunLevel>", "S-1-5-21-1-2-3-1001",
		"<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>", "<MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>",
		"<Command>" + p.bin + "</Command>", `-log-file "C:\Users\Ana Maria\AppData\Local\RealCloud\agent.log"`,
		`-state "C:\Users\Ana Maria\AppData\Local\RealCloud\state"`, "wss://api.real.cloud/v1/agent/connect"} {
		if !strings.Contains(p.unit, want) {
			t.Errorf("tarefa sem %q", want)
		}
	}
	b := p.unitBytes()
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xFE || b[2] != '<' || b[3] != 0 {
		t.Error("XML da tarefa deveria ir em UTF-16 LE com BOM")
	}
	if len(p.load) != 2 || p.load[0][0] != "schtasks" || len(p.remove) == 0 {
		t.Errorf("comandos %v %v", p.load, p.remove)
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
			t.Errorf("winQuote(%q) = %q, quer %q", in, got, want)
		}
	}
}
