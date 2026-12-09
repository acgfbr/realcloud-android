//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// noWindow: on Windows it hides the console window of child processes (adb); here it does nothing.
func noWindow(cmd *exec.Cmd) *exec.Cmd { return cmd }

// attachParentConsole: Windows only (binary without its own console).
func attachParentConsole() {}

// redirectStderr: on macOS/Linux the service (launchd/systemd) already sends the output to agent.log.
func redirectStderr(f *os.File) {}

// relaunch replaces the current process with the new binary (same PID: launchd and systemd keep
// tracking the same process; it also works outside them).
func relaunch(exe string, args []string) error {
	return syscall.Exec(exe, append([]string{exe}, args...), os.Environ())
}

// relaunchHelperCLI: only exists on Windows.
func relaunchHelperCLI(args []string) int { return 2 }
