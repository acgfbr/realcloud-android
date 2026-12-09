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

// On Windows the agent is built without a console (-H=windowsgui, agent/release.sh): Task Scheduler
// starts the agent at logon without a black window. Therefore:
//   - every child process (adb) starts with CREATE_NO_WINDOW, otherwise each adb call would flash a window;
//   - the terminal commands (pair, install, version) attach to the caller's console;
//   - the log and panics go to agent.log (-log-file).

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

// attachParentConsole: when running from a terminal (PowerShell, cmd, Start-Process -NoNewWindow), writes
// to the caller's console. Output redirected to a pipe or file stays as it is; when started by the
// Scheduler (no parent console) it does nothing.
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

// redirectStderr sends the process's stderr (including runtime panics) to the log file.
func redirectStderr(f *os.File) {
	procSetStdHandle.Call(uintptr(stdErrorHandle), f.Fd())
	os.Stderr = f
}

// relaunch: Windows does not replace the process in place. Starts a detached helper (the new binary,
// `realagent relaunch-helper`) that waits for this process to exit and starts the scheduled task again
// (or, without a task, the agent itself). The caller exits right after.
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
	// leave the scheduled task's job (if the Scheduler closes the job, the helper survives)
	if err := start(detachedProcess | createNewProcessGroup | createBreakawayFromJob); err == nil {
		return nil
	}
	return start(detachedProcess | createNewProcessGroup)
}

// relaunchHelperCLI: `realagent relaunch-helper -pid N -task Name -- <agent arguments>`.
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
	time.Sleep(2 * time.Second) // the Scheduler marks the task as finished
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
			break // no task (autostart via the registry): start directly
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
