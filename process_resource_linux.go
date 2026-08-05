//go:build linux

package main

import "syscall"

// Linux 的 syscall 包未导出 RLIMIT_NPROC，但内核 UAPI 定义该值为 6。
const linuxRlimitNproc = 6

func resourceLimitSpecs(limits ResourceLimits) []resourceLimitSpec {
	return []resourceLimitSpec{
		{name: "CPU", resource: syscall.RLIMIT_CPU, value: uint64(limits.CPUSeconds)},
		{name: "address space", resource: syscall.RLIMIT_AS, value: uint64(limits.MemoryBytes)},
		{name: "process count", resource: linuxRlimitNproc, value: uint64(limits.Processes)},
		{name: "file size", resource: syscall.RLIMIT_FSIZE, value: uint64(limits.FileSizeBytes)},
	}
}
