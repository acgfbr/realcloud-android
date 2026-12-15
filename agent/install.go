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

// `realagent install` / `realagent uninstall`: leaves the agent running as a service that starts on its own
// (Phase 2, external hosts). Copies the binary (which already bundles the host app and scrcpy-server) to a
// fixed user folder and creates the service: launchd on macOS, a user systemd unit on Linux and, on
// Windows, a scheduled task of the user's own (no administrator; install_windows below).
//
//	realagent pair                                  # links the computer to the account (saves the token)
//	realagent install [-token-file state/platform.token] [-dry-run]
//	realagent uninstall
//
// On macOS the folder is ~/Library/Application Support/RealCloud (launchd does not read Documents); on
// Windows, %LOCALAPPDATA%\RealCloud.
// Uses whatever adb is already installed; without one, downloads Google's official platform-tools (adbfetch.go).

const (
	serviceLabel    = "cloud.real.agent"
	windowsTaskName = "RealCloudAgent" // user's scheduled task (Task Scheduler)
	windowsRunKey   = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
)

type installPlan struct {
	goos                                      string
	dir, bin, stateDir, token, unitPath, unit string
	args                                      []string // command line of the installed agent
	load, unload                              [][]string
	remove                                    [][]string // only on `uninstall`, after the unload
}

// installDirFor is the installed agent's fixed folder (auto-update only replaces the binary that is in it).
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
		// user's SID: the task runs only in their session, with no stored password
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
		join = func(el ...string) string { return strings.Join(el, `\`) } // same on Windows; in tests, outside it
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
		// no console: the agent itself writes the log (and panics) to the file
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

// windowsTaskXML: Task Scheduler task for this user only (no administrator, no stored password).
// Chosen over the registry Run key because (1) it can be stopped and started again
// (`schtasks /End` and `/Run`: installer and auto-update), (2) the every-5-minutes trigger with
// "ignore new instance" plays the role of launchd's KeepAlive: if the agent crashes, it comes back on its own
// (the Scheduler's "restart on failure" does not look at the exit code), (3) no time limit and
// runs on battery. If Windows refuses the task (company policy), install falls back to the Run key.
func windowsTaskXML(uid string, args []string, dir string) string {
	esc := xmlEscape // quotes can stay literal inside an element's text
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

// winQuote quotes an argument the way Windows splits the command line (CommandLineToArgvW).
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

// unitBytes: schtasks reads the XML as UTF-16 (with BOM); the others as UTF-8.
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
	// adb: whatever is already installed; without one, Google's official platform-tools (adbfetch.go)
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
	// stop the running agent before replacing the binary (on Windows the .exe in use cannot
	// be overwritten)
	for _, c := range p.unload {
		noWindow(exec.Command(c[0], c[1:]...)).Run() // may not be running
	}
	var cerr error
	for try := 0; try < 10; try++ {
		if cerr = copyFile(self, p.bin, 0o755); cerr == nil || runtime.GOOS != "windows" {
			break
		}
		time.Sleep(time.Second) // Windows releases the file a moment after the process exits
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
	if runtime.GOOS == "linux" {
		enableLinger()
	}
	fmt.Println("\nInstalado: o agente sobe sozinho ao entrar no computador. Log em", filepath.Join(p.dir, "agent.log"))
	return 0
}

// enableLinger keeps the user's systemd services running without a login session (a server reached
// over SSH: without linger, the agent stops when the session closes). Best effort: without
// permission it only explains what to run.
func enableLinger() {
	u, err := user.Current()
	if err != nil {
		return
	}
	if out, err := exec.Command("loginctl", "enable-linger", u.Username).CombinedOutput(); err != nil {
		fmt.Printf("aviso: não consegui manter o agente rodando sem sessão aberta (%s). Rode: sudo loginctl enable-linger %s\n", strings.TrimSpace(string(out)), u.Username)
	}
}

// installRunKey: Windows fallback when the Task Scheduler refuses the task (company policy):
// the user's Run key starts the agent at logon; it also starts it now.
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
