package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"
)

// `realagent install` / `realagent uninstall`: deixa o agente rodando como serviço que sobe sozinho
// (Fase 2, hosts de fora). Copia o binário (que já leva o app do host e o scrcpy-server) para uma
// pasta fixa do usuário e cria o serviço: launchd no macOS, systemd do usuário no Linux e, no
// Windows, uma tarefa agendada do próprio usuário (sem administrador; install_windows abaixo).
//
//	realagent pair                                  # liga o computador à conta (grava o token)
//	realagent install [-token-file state/platform.token] [-dry-run]
//	realagent uninstall
//
// No macOS a pasta é ~/Library/Application Support/RealCloud (o launchd não lê Documentos); no
// Windows, %LOCALAPPDATA%\RealCloud.
// Usa o adb que já estiver instalado; sem ele, baixa o platform-tools oficial do Google (adbfetch.go).

const (
	serviceLabel    = "cloud.real.agent"
	windowsTaskName = "RealCloudAgent" // tarefa agendada do usuário (Agendador de Tarefas)
	windowsRunKey   = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
)

type installPlan struct {
	goos                                      string
	dir, bin, stateDir, token, unitPath, unit string
	args                                      []string // linha de comando do agente instalado
	load, unload                              [][]string
	remove                                    [][]string // só no `uninstall`, depois do unload
}

// installDirFor é a pasta fixa do agente instalado (o auto-update só troca o binário que está nela).
func installDirFor(goos, home, localAppData string) (string, error) {
	switch goos {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "RealCloud"), nil
	case "linux":
		return filepath.Join(home, ".local", "share", "realcloud"), nil
	case "windows":
		if localAppData == "" {
			localAppData = strings.TrimRight(home, `\/`) + `\AppData\Local`
		}
		return strings.TrimRight(localAppData, `\/`) + `\RealCloud`, nil
	}
	return "", fmt.Errorf("instalador ainda não suporta %s", goos)
}

func installDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return installDirFor(runtime.GOOS, home, os.Getenv("LOCALAPPDATA"))
}

func exeName(goos string) string {
	if goos == "windows" {
		return "realagent.exe"
	}
	return "realagent"
}

func planInstall(tokenFile, adbPath string) (installPlan, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return installPlan{}, err
	}
	uid := fmt.Sprint(os.Getuid())
	if runtime.GOOS == "windows" {
		// SID do usuário: a tarefa roda só na sessão dele, sem senha guardada
		if u, err := user.Current(); err == nil {
			uid = u.Uid
		}
	}
	return planInstallFor(runtime.GOOS, home, os.Getenv("LOCALAPPDATA"), uid, tokenFile, adbPath)
}

func planInstallFor(goos, home, localAppData, uid, tokenFile, adbPath string) (installPlan, error) {
	p := installPlan{goos: goos}
	var err error
	if p.dir, err = installDirFor(goos, home, localAppData); err != nil {
		return p, err
	}
	join := filepath.Join
	if goos == "windows" {
		join = func(el ...string) string { return strings.Join(el, `\`) } // igual no Windows; nos testes, fora dele
	}
	p.bin = join(p.dir, exeName(goos))
	p.stateDir = join(p.dir, "state")
	p.token = join(p.stateDir, "platform.token")
	args := []string{p.bin, "-state", p.stateDir, "-platform-url", "wss://api.real.cloud/v1/agent/connect", "-platform-token-file", p.token}
	if adbPath != "" {
		args = append(args, "-adb", adbPath)
	}
	logFile := join(p.dir, "agent.log")
	if goos == "windows" {
		// sem console: o próprio agente grava o log (e os panics) no arquivo
		args = append(args, "-log-file", logFile)
	}
	p.args = args
	switch goos {
	case "darwin":
		p.unitPath = filepath.Join(home, "Library", "LaunchAgents", serviceLabel+".plist")
		var xs []string
		for _, a := range args {
			xs = append(xs, "<string>"+xmlEscape(a)+"</string>")
		}
		p.unit = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>` + serviceLabel + `</string>
  <key>ProgramArguments</key><array>` + strings.Join(xs, "") + `</array>
  <key>WorkingDirectory</key><string>` + xmlEscape(p.dir) + `</string>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>EnvironmentVariables</key><dict><key>PATH</key><string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string></dict>
  <key>StandardOutPath</key><string>` + xmlEscape(logFile) + `</string>
  <key>StandardErrorPath</key><string>` + xmlEscape(logFile) + `</string>
</dict>
</plist>
`
		p.unload = [][]string{{"launchctl", "bootout", "gui/" + uid + "/" + serviceLabel}}
		p.load = [][]string{{"launchctl", "bootstrap", "gui/" + uid, p.unitPath}}
	case "linux":
		p.unitPath = filepath.Join(home, ".config", "systemd", "user", "realcloud-agent.service")
		p.unit = "[Unit]\nDescription=Real Cloud agent\nAfter=network-online.target\n\n[Service]\nWorkingDirectory=" + p.dir +
			"\nExecStart=" + strings.Join(args, " ") + "\nRestart=always\nRestartSec=5\nStandardOutput=append:" + logFile +
			"\nStandardError=append:" + logFile + "\n\n[Install]\nWantedBy=default.target\n"
		p.unload = [][]string{{"systemctl", "--user", "disable", "--now", "realcloud-agent.service"}}
		p.load = [][]string{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", "--now", "realcloud-agent.service"}}
	case "windows":
		p.unitPath = join(p.dir, "realcloud-agent-task.xml")
		p.unit = windowsTaskXML(uid, args, p.dir)
		p.unload = [][]string{{"schtasks", "/End", "/TN", windowsTaskName}}
		p.load = [][]string{{"schtasks", "/Create", "/TN", windowsTaskName, "/XML", p.unitPath, "/F"}, {"schtasks", "/Run", "/TN", windowsTaskName}}
		p.remove = [][]string{{"schtasks", "/Delete", "/TN", windowsTaskName, "/F"}, {"reg", "delete", windowsRunKey, "/v", windowsTaskName, "/f"}}
	}
	return p, nil
}

// windowsTaskXML: tarefa do Agendador só deste usuário (sem administrador, sem senha guardada).
// Escolhida no lugar da chave Run do registro porque (1) dá para parar e subir de novo
// (`schtasks /End` e `/Run`: instalador e auto-update), (2) o gatilho a cada 5 minutos com
// "ignorar nova instância" faz o papel do KeepAlive do launchd: se o agente cair, volta sozinho
// (o "reiniciar se falhar" do Agendador não olha o código de saída), (3) sem limite de tempo e
// rodando na bateria. Se o Windows recusar a tarefa (política da empresa), o install cai para a chave Run.
func windowsTaskXML(uid string, args []string, dir string) string {
	esc := xmlEscape // aspas podem ficar literais dentro do texto de um elemento
	var a []string
	for _, x := range args[1:] {
		a = append(a, winQuote(x))
	}
	return `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Real Cloud: agente dos celulares (real.cloud/app/host)</Description><URI>\` + windowsTaskName + `</URI></RegistrationInfo>
  <Triggers>
    <LogonTrigger><Enabled>true</Enabled><UserId>` + esc(uid) + `</UserId></LogonTrigger>
    <TimeTrigger><Enabled>true</Enabled><StartBoundary>2026-01-01T00:00:00</StartBoundary><Repetition><Interval>PT5M</Interval><StopAtDurationEnd>false</StopAtDurationEnd></Repetition></TimeTrigger>
  </Triggers>
  <Principals><Principal id="Author"><UserId>` + esc(uid) + `</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <IdleSettings><StopOnIdleEnd>false</StopOnIdleEnd><RestartOnIdle>false</RestartOnIdle></IdleSettings>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>5</Priority>
    <RestartOnFailure><Interval>PT1M</Interval><Count>999</Count></RestartOnFailure>
  </Settings>
  <Actions Context="Author"><Exec><Command>` + esc(args[0]) + `</Command><Arguments>` + esc(strings.Join(a, " ")) + `</Arguments><WorkingDirectory>` + esc(dir) + `</WorkingDirectory></Exec></Actions>
</Task>
`
}

// winQuote põe aspas num argumento do jeito que o Windows separa a linha de comando (CommandLineToArgvW).
func winQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for _, c := range s {
		switch c {
		case '\\':
			slashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes+1))
			slashes = 0
		default:
			slashes = 0
		}
		b.WriteRune(c)
	}
	b.WriteString(strings.Repeat(`\`, slashes))
	b.WriteByte('"')
	return b.String()
}

// unitBytes: o schtasks lê o XML em UTF-16 (com BOM); os outros em UTF-8.
func (p installPlan) unitBytes() []byte {
	if p.goos != "windows" {
		return []byte(p.unit)
	}
	u := utf16.Encode([]rune(strings.ReplaceAll(p.unit, "\n", "\r\n")))
	b := []byte{0xFF, 0xFE}
	for _, c := range u {
		b = append(b, byte(c), byte(c>>8))
	}
	return b
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func installCLI(args []string) int {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	tokenFile := fs.String("token-file", "state/platform.token", "token do agente (de `realagent pair`)")
	dry := fs.Bool("dry-run", false, "só mostra o que faria")
	fs.Parse(args)
	if _, err := os.Stat(*tokenFile); err != nil && !*dry {
		fmt.Fprintf(os.Stderr, "sem token em %s: rode `realagent pair` antes\n", *tokenFile)
		return 1
	}
	// adb: o que já estiver instalado; sem ele, o platform-tools oficial do Google (adbfetch.go)
	base, err := planInstall(*tokenFile, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	adb, err := exec.LookPath("adb")
	switch {
	case err == nil:
		adb, _ = filepath.Abs(adb)
	case *dry:
		adb = filepath.Join(base.dir, "platform-tools", adbName(runtime.GOOS))
		fmt.Println("adb não encontrado: baixaria o platform-tools do Google para", adb)
	default:
		fmt.Println("adb não encontrado: baixando o platform-tools oficial do Google…")
		if adb, err = fetchADB(context.Background(), base.dir); err != nil {
			fmt.Fprintln(os.Stderr, err, "\nInstale o Android platform-tools à mão (macOS: brew install android-platform-tools) e rode de novo.")
			return 1
		}
	}
	p, err := planInstall(*tokenFile, adb)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("pasta:    %s\nbinário:  %s → %s\ntoken:    %s → %s\nadb:      %s\nserviço:  %s\n", p.dir, self, p.bin, *tokenFile, p.token, adb, p.unitPath)
	if *dry {
		fmt.Printf("\n--- %s ---\n%s", filepath.Base(p.unitPath), p.unit)
		for _, c := range append(p.unload, p.load...) {
			fmt.Println("$", strings.Join(c, " "))
		}
		return 0
	}
	if err := os.MkdirAll(p.stateDir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// para o agente que estiver rodando antes de trocar o binário (no Windows o .exe em uso não
	// pode ser sobrescrito)
	for _, c := range p.unload {
		noWindow(exec.Command(c[0], c[1:]...)).Run() // pode não estar rodando
	}
	var cerr error
	for try := 0; try < 10; try++ {
		if cerr = copyFile(self, p.bin, 0o755); cerr == nil || runtime.GOOS != "windows" {
			break
		}
		time.Sleep(time.Second) // o Windows solta o arquivo um instante depois do processo sair
	}
	if cerr != nil {
		fmt.Fprintln(os.Stderr, "copiar o binário:", cerr)
		return 1
	}
	if err := copyFile(*tokenFile, p.token, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "copiar o token:", err)
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(p.unitPath), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.WriteFile(p.unitPath, p.unitBytes(), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, c := range p.load {
		if out, err := noWindow(exec.Command(c[0], c[1:]...)).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v %s\n", strings.Join(c, " "), err, out)
			if runtime.GOOS == "windows" && c[1] == "/Create" {
				return installRunKey(p)
			}
			return 1
		}
	}
	fmt.Println("\nInstalado: o agente sobe sozinho ao entrar no computador. Log em", filepath.Join(p.dir, "agent.log"))
	return 0
}

// installRunKey: plano B do Windows quando o Agendador recusa a tarefa (política da empresa):
// a chave Run do usuário sobe o agente no logon; sobe agora também.
func installRunKey(p installPlan) int {
	var q []string
	for _, a := range p.args {
		q = append(q, winQuote(a))
	}
	line := strings.Join(q, " ")
	if out, err := noWindow(exec.Command("reg", "add", windowsRunKey, "/v", windowsTaskName, "/t", "REG_SZ", "/d", line, "/f")).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "autoinício pelo registro: %v %s\n", err, out)
		return 1
	}
	cmd := noWindow(exec.Command(p.args[0], p.args[1:]...))
	cmd.Dir = p.dir
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "iniciar o agente:", err)
		return 1
	}
	cmd.Process.Release()
	fmt.Println("\nInstalado (autoinício pela chave Run do usuário): o agente sobe sozinho ao entrar no Windows. Log em", filepath.Join(p.dir, "agent.log"))
	return 0
}

func uninstallCLI(args []string) int {
	p, err := planInstall("", "")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, c := range append(p.unload, p.remove...) {
		noWindow(exec.Command(c[0], c[1:]...)).Run()
	}
	if err := os.Remove(p.unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("Serviço removido. A pasta %s (estado e token) ficou; apague à mão se quiser sair de vez.\n", p.dir)
	return 0
}
