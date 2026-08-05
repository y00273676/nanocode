//go:build darwin

package main

import (
	"io"
	"os"
	"syscall"
	"unsafe"
)

// readerIsTerminal 只把真实终端设备视为可交互输入，字符设备（如 /dev/null）不是终端。
func readerIsTerminal(reader io.Reader) bool {
	file, ok := reader.(*os.File)
	if !ok || file == nil {
		return false
	}
	var termios syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), uintptr(syscall.TIOCGETA), uintptr(unsafe.Pointer(&termios)))
	return errno == 0
}
