//go:build unix

package main

import (
	"bufio"
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCancellationTokenKillsProcessGroup(t *testing.T) {
	command := exec.Command("sh", "-c", "sleep 60 & child=$!; echo $child; wait")
	configureProcessGroup(command)
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		_ = command.Process.Kill()
		t.Fatalf("reading grandchild pid: %v", scanner.Err())
	}
	childPID, err := strconv.Atoi(scanner.Text())
	if err != nil {
		_ = command.Process.Kill()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	token := NewCancellationToken(t.Context())
	if !token.RegisterProcess(command.Process) {
		t.Fatal("process was rejected before cancellation")
	}
	token.Cancel()
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	select {
	case <-done:
	case <-ctx.Done():
		_ = command.Process.Kill()
		t.Fatal("process group did not terminate")
	}
	token.UnregisterProcess(command.Process)
	if processIsRunning(childPID) {
		t.Fatalf("grandchild %d is still running", childPID)
	}
}

func processIsRunning(pid int) bool {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false
	}
	if err != nil {
		return false
	}
	output, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	state := strings.TrimSpace(string(output))
	return state != "" && !strings.HasPrefix(state, "Z")
}

func TestProcessExitCodePreservesSignal(t *testing.T) {
	command := exec.Command("sh", "-c", "kill -TERM $$")
	if err := command.Run(); err == nil {
		t.Fatal("signal-terminated command unexpectedly succeeded")
	}
	if got := processExitCode(command.ProcessState); got != -int(syscall.SIGTERM) {
		t.Fatalf("processExitCode() = %d, want %d", got, -int(syscall.SIGTERM))
	}
	result, err := runBuiltinBash("kill -TERM $$", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.ErrorType != ErrorType("command_failed") || result.Metadata["exit_code"] != -int(syscall.SIGTERM) || !strings.Contains(result.Content, "exit code -15") {
		t.Fatalf("signal bash result = %#v", result)
	}
}
