//go:build !unix

package main

import (
	"os"
	"os/exec"
)

func configureProcessGroup(command *exec.Cmd) {}

func terminateProcessGroup(process *os.Process) error {
	if process == nil {
		return nil
	}
	return process.Kill()
}

func processExitCode(state *os.ProcessState) int {
	if state == nil {
		return 0
	}
	return state.ExitCode()
}
