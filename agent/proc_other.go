//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// noWindow: no Windows esconde a janela de console dos processos filhos (adb); aqui não faz nada.
func noWindow(cmd *exec.Cmd) *exec.Cmd { return cmd }

// attachParentConsole: só no Windows (binário sem console próprio).
func attachParentConsole() {}

// redirectStderr: no macOS/Linux o serviço (launchd/systemd) já manda a saída para o agent.log.
func redirectStderr(f *os.File) {}

// relaunch troca o processo atual pelo binário novo (mesmo PID: o launchd e o systemd continuam
// acompanhando o mesmo processo; fora deles também funciona).
func relaunch(exe string, args []string) error {
	return syscall.Exec(exe, append([]string{exe}, args...), os.Environ())
}

// relaunchHelperCLI: só existe no Windows.
func relaunchHelperCLI(args []string) int { return 2 }
