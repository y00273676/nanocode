//go:build darwin

package main

import "syscall"

func duplicateFileDescriptorPlatform(source, target int) error {
	return syscall.Dup2(source, target)
}
