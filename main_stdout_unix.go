//go:build darwin || linux

package main

import (
	"io"
	"os"
	"sync"
	"syscall"
)

var stdoutCaptureMu sync.Mutex

// captureProcessStdout 暂时截获继承 fd 1 的库、hook 和子进程输出。
func captureProcessStdout() (func() error, error) {
	stdoutCaptureMu.Lock()
	original, err := syscall.Dup(int(os.Stdout.Fd()))
	if err != nil {
		stdoutCaptureMu.Unlock()
		return nil, err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		_ = syscall.Close(original)
		stdoutCaptureMu.Unlock()
		return nil, err
	}
	if err := duplicateFileDescriptor(int(writer.Fd()), int(os.Stdout.Fd())); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		_ = syscall.Close(original)
		stdoutCaptureMu.Unlock()
		return nil, err
	}
	drained := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, reader)
		_ = reader.Close()
		close(drained)
	}()
	return func() error {
		err := duplicateFileDescriptor(original, int(os.Stdout.Fd()))
		closeErr := writer.Close()
		_ = syscall.Close(original)
		// 后台后代可能仍持有继承的 fd 1；主动关闭读取端，不能无限等待 EOF。
		_ = reader.Close()
		<-drained
		stdoutCaptureMu.Unlock()
		if err != nil {
			return err
		}
		return closeErr
	}, nil
}

func duplicateFileDescriptor(source, target int) error {
	return duplicateFileDescriptorPlatform(source, target)
}
