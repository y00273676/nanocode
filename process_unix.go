//go:build unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// configureProcessGroup 让子进程成为独立进程组，便于取消整个进程树。
func configureProcessGroup(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func terminateProcessGroup(process *os.Process) error {
	if process == nil {
		return nil
	}
	if err := syscall.Kill(-process.Pid, syscall.SIGKILL); err == nil || errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return process.Kill()
}

func processExitCode(state *os.ProcessState) int {
	if state == nil {
		return 0
	}
	if code := state.ExitCode(); code >= 0 {
		return code
	}
	status, ok := state.Sys().(syscall.WaitStatus)
	if ok && status.Signaled() {
		return -int(status.Signal())
	}
	return state.ExitCode()
}
