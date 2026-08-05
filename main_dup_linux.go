//go:build linux

package main

import "syscall"

func duplicateFileDescriptorPlatform(source, target int) error {
	return syscall.Dup3(source, target, 0)
}
