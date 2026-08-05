//go:build !darwin && !linux

package main

import "errors"

// captureProcessStdout 拒绝在无法安全重定向 fd 1 的平台声称 JSON 隔离成功。
func captureProcessStdout() (func() error, error) {
	return nil, errors.New("non-interactive stdout isolation is unavailable on this platform")
}

func duplicateFileDescriptor(int, int) error {
	return errors.New("file descriptor duplication is unavailable on this platform")
}
