package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// ADB is a thin wrapper around the `adb` binary. In the POC this is simpler and
// more robust than speaking the adb server protocol directly; it can be swapped later.
type ADB struct {
	Bin string
}

// Run executes `adb -s serial args...` with a timeout and returns stdout.
func (a *ADB) Run(ctx context.Context, serial string, timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	full := args
	if serial != "" {
		full = append([]string{"-s", serial}, args...)
	}
	cmd := noWindow(exec.CommandContext(ctx, a.Bin, full...))
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if ctx.Err() == context.DeadlineExceeded {
			msg = "timeout: " + msg
		}
		return out.Bytes(), fmt.Errorf("adb %s: %s", strings.Join(args, " "), msg)
	}
	return out.Bytes(), nil
}

// Shell runs a command on the device and returns the output as text.
func (a *ADB) Shell(ctx context.Context, serial, command string, timeout time.Duration) (string, error) {
	out, err := a.Run(ctx, serial, timeout, "shell", command)
	return string(out), err
}

// AdbDevice is one line of `adb devices -l`.
type AdbDevice struct {
	Serial string
	State  string // device, unauthorized, offline, no permissions, ...
	Model  string
	USB    string
}

func (a *ADB) Devices(ctx context.Context) ([]AdbDevice, error) {
	out, err := a.Run(ctx, "", 8*time.Second, "devices", "-l")
	if err != nil {
		return nil, err
	}
	var list []AdbDevice
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "List of devices") || strings.HasPrefix(line, "*") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		d := AdbDevice{Serial: f[0], State: f[1]}
		// "no permissions" takes up two fields
		if f[1] == "no" && len(f) > 2 {
			d.State = "no permissions"
		}
		for _, kv := range f[2:] {
			k, v, ok := strings.Cut(kv, ":")
			if !ok {
				continue
			}
			switch k {
			case "model":
				d.Model = strings.ReplaceAll(v, "_", " ")
			case "usb":
				d.USB = v
			}
		}
		list = append(list, d)
	}
	return list, nil
}
