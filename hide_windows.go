//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// A program started by this one must not open a black window of its own.
func hideWindow(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}
