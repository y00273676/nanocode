//go:build darwin || linux

package main

import (
	"os"
	"syscall"
	"testing"
	"time"
)

func TestCaptureProcessStdoutRestoreDoesNotWaitForInheritedDescriptor(t *testing.T) {
	restore, err := captureProcessStdout()
	if err != nil {
		t.Fatal(err)
	}
	inherited, err := syscall.Dup(int(os.Stdout.Fd()))
	if err != nil {
		_ = restore()
		t.Fatal(err)
	}
	defer syscall.Close(inherited)
	done := make(chan error, 1)
	go func() { done <- restore() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("stdout restore waited for an inherited descriptor")
	}
}
