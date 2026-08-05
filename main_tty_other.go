//go:build !darwin && !linux

package main

import "io"

// readerIsTerminal 在未覆盖的平台保守地关闭交互审批，避免把管道当作 TTY。
func readerIsTerminal(io.Reader) bool { return false }
