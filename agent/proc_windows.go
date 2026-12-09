//go:build windows

package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// No Windows o agente é compilado sem console (-H=windowsgui, agent/release.sh): o Agendador de
// Tarefas abre o agente no logon sem janela preta. Por isso:
//   - todo processo filho (adb) sai com CREATE_NO_WINDOW, senão cada chamada do adb piscaria uma janela;
//   - os comandos de terminal (pair, install, version) se ligam ao console de quem chamou;
//   - o log e os panics vão para o agent.log (-log-file).

const (
	createNoWindow         = 0x08000000
	detachedProcess        = 0x00000008
	createNewProcessGroup  = 0x00000200
	createBreakawayFromJob = 0x01000000
	attachParentProcess    = ^uint32(0)  // ATTACH_PARENT_PROCESS (-1)
	stdOutputHandle        = ^uint32(10) // STD_OUTPUT_HANDLE (-11)
	stdErrorHandle         = ^uint32(11) // STD_ERROR_HANDLE (-12)
)

var (
	kernel32          = syscall.NewLazyDLL("kernel32.dll")
	procAttachConsole = kernel32.NewProc("AttachConsole")
	procGetStdHandle  = kernel32.NewProc("GetStdHandle")
	procSetStdHandle  = kernel32.NewProc("SetStdHandle")
)

func noWindow(cmd *exec.Cmd) *exec.Cmd {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow
	return cmd
}

// attachParentConsole: rodando de um terminal (PowerShell, cmd, Start-Process -NoNewWindow), escreve
// no console de quem chamou. Saída redirecionada para pipe ou arquivo fica como está; aberto pelo
// Agendador (sem console pai) não faz nada.
func attachParentConsole() {
	h, _, _ := procGetStdHandle.Call(uintptr(stdOutputHandle))
	if h != 0 && h != uintptr(syscall.InvalidHandle) {
		if t, _ := syscall.GetFileType(syscall.Handle(h)); t == syscall.FILE_TYPE_PIPE || t == syscall.FILE_TYPE_DISK {
			return
		}
	}
	if ok, _, _ := procAttachConsole.Call(uintptr(attachParentProcess)); ok == 0 {
		return
	}
	f, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err != nil {
		return
	}
	os.Stdout, os.Stderr = f, f
	procSetStdHandle.Call(uintptr(stdOutputHandle), f.Fd())
	procSetStdHandle.Call(uintptr(stdErrorHandle), f.Fd())
	log.SetOutput(f)
}

// redirectStderr manda o stderr do processo (inclusive panic do runtime) para o arquivo de log.
func redirectStderr(f *os.File) {
	procSetStdHandle.Call(uintptr(stdErrorHandle), f.Fd())
	os.Stderr = f
}

// relaunch: o Windows não troca o processo no lugar. Abre um ajudante destacado (o binário novo,
// `realagent relaunch-helper`) que espera este processo sair e sobe a tarefa agendada de novo
// (ou, sem tarefa, o próprio agente). O chamador sai logo em seguida.
func relaunch(exe string, args []string) error {
	hargs := append([]string{"relaunch-helper", "-pid", fmt.Sprint(os.Getpid()), "-task", windowsTaskName, "--"}, args...)
	start := func(flags uint32) error {
		cmd := exec.Command(exe, hargs...)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: flags}
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	// sai do job da tarefa agendada (se o Agendador fechar o job, o ajudante sobrevive)
	if err := start(detachedProcess | createNewProcessGroup | createBreakawayFromJob); err == nil {
		return nil
	}
	return start(detachedProcess | createNewProcessGroup)
}

// relaunchHelperCLI: `realagent relaunch-helper -pid N -task Nome -- <argumentos do agente>`.
func relaunchHelperCLI(args []string) int {
	fs := flag.NewFlagSet("relaunch-helper", flag.ContinueOnError)
	pid := fs.Int("pid", 0, "processo antigo")
	task := fs.String("task", windowsTaskName, "tarefa agendada")
	if fs.Parse(args) != nil {
		return 2
	}
	agentArgs := fs.Args()
	if lf := argValue(agentArgs, "log-file"); lf != "" {
		if f, err := os.OpenFile(lf, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			log.SetOutput(f)
			defer f.Close()
		}
	}
	if p, err := os.FindProcess(*pid); err == nil && *pid > 0 {
		done := make(chan struct{})
		go func() { p.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Minute):
			log.Printf("atualização: o agente antigo (pid %d) não saiu em 2 min; subindo assim mesmo", *pid)
		}
	}
	time.Sleep(2 * time.Second) // o Agendador marca a tarefa como encerrada
	addr := argValue(agentArgs, "addr")
	if addr == "" {
		addr = "127.0.0.1:7070"
	}
	up := func() bool {
		for i := 0; i < 20; i++ {
			if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				c.Close()
				return true
			}
			time.Sleep(time.Second)
		}
		return false
	}
	for try := 0; try < 3; try++ {
		out, err := noWindow(exec.Command("schtasks", "/Run", "/TN", *task)).CombinedOutput()
		if err != nil {
			log.Printf("atualização: schtasks /Run %s: %v %s", *task, err, strings.TrimSpace(string(out)))
			break // sem tarefa (autoinício pelo registro): sobe direto
		}
		if up() {
			log.Printf("atualização: agente de volta pela tarefa agendada %s", *task)
			return 0
		}
	}
	exe, _ := os.Executable()
	cmd := exec.Command(exe, agentArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: detachedProcess | createNewProcessGroup}
	if err := cmd.Start(); err != nil {
		log.Printf("atualização: subir %s: %v", exe, err)
		return 1
	}
	log.Printf("atualização: agente iniciado direto (pid %d)", cmd.Process.Pid)
	cmd.Process.Release()
	return 0
}
