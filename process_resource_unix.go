//go:build darwin || linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

const resourceLimitHelperArg = "__nanocode_internal_resource_limits__"

type resourceLimitSpec struct {
	name     string
	resource int
	value    uint64
}

// init 在独立子进程中应用限制，避免修改多线程父进程的进程级 rlimit。
func init() {
	if len(os.Args) < 7 || os.Args[1] != resourceLimitHelperArg {
		return
	}
	if err := runResourceLimitHelper(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "nanocode resource limit helper:", err)
		os.Exit(125)
	}
	panic("resource limit helper returned after exec")
}

func wrapCommandWithResourceLimits(argv []string, limits ResourceLimits) ([]string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, newResourceLimitUnavailable("cannot apply resource limits to an empty command")
	}
	if limits == (ResourceLimits{}) {
		return append([]string(nil), argv...), nil
	}
	if err := validateResourceLimits(limits); err != nil {
		return nil, err
	}
	target, err := exec.LookPath(argv[0])
	if err != nil {
		return nil, err
	}
	helper, err := os.Executable()
	if err != nil {
		return nil, newResourceLimitUnavailable("locating resource limit helper: " + err.Error())
	}
	wrapped := []string{
		helper,
		resourceLimitHelperArg,
		strconv.Itoa(limits.CPUSeconds),
		strconv.FormatInt(limits.MemoryBytes, 10),
		strconv.Itoa(limits.Processes),
		strconv.FormatInt(limits.FileSizeBytes, 10),
		target,
	}
	return append(wrapped, argv[1:]...), nil
}

func validateResourceLimits(limits ResourceLimits) error {
	if limits.CPUSeconds < 0 || limits.MemoryBytes < 0 || limits.Processes < 0 || limits.FileSizeBytes < 0 {
		return newResourceLimitUnavailable("resource limits must not be negative")
	}
	for _, spec := range resourceLimitSpecs(limits) {
		if spec.value == 0 {
			continue
		}
		var current syscall.Rlimit
		if err := syscall.Getrlimit(spec.resource, &current); err != nil {
			return newResourceLimitUnavailable(fmt.Sprintf("reading %s hard limit: %v", spec.name, err))
		}
		if current.Max != ^uint64(0) && spec.value > current.Max {
			return newResourceLimitUnavailable(fmt.Sprintf(
				"requested %s limit %d exceeds permitted hard limit %d", spec.name, spec.value, current.Max,
			))
		}
	}
	return nil
}

func runResourceLimitHelper(args []string) error {
	return runResourceLimitHelperWith(args, syscall.Setrlimit, syscall.Exec)
}

func runResourceLimitHelperWith(
	args []string,
	setLimit func(int, *syscall.Rlimit) error,
	execTarget func(string, []string, []string) error,
) error {
	if len(args) < 5 {
		return fmt.Errorf("invalid helper arguments")
	}
	limits, err := parseResourceLimits(args[:4])
	if err != nil {
		return err
	}
	for _, spec := range resourceLimitSpecs(limits) {
		if spec.value == 0 {
			continue
		}
		limit := syscall.Rlimit{Cur: spec.value, Max: spec.value}
		if err := setLimit(spec.resource, &limit); err != nil {
			return fmt.Errorf("applying %s limit %d: %w", spec.name, spec.value, err)
		}
	}
	target := args[4:]
	if len(target) == 0 || target[0] == "" {
		return fmt.Errorf("missing target command")
	}
	return execTarget(target[0], target, os.Environ())
}

func parseResourceLimits(values []string) (ResourceLimits, error) {
	if len(values) != 4 {
		return ResourceLimits{}, fmt.Errorf("invalid resource limit count")
	}
	parsed := make([]uint64, len(values))
	for index, value := range values {
		limit, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return ResourceLimits{}, fmt.Errorf("invalid resource limit %q: %w", value, err)
		}
		parsed[index] = limit
	}
	if parsed[0] > uint64(^uint(0)>>1) || parsed[2] > uint64(^uint(0)>>1) || parsed[1] > uint64(^uint64(0)>>1) || parsed[3] > uint64(^uint64(0)>>1) {
		return ResourceLimits{}, fmt.Errorf("resource limit overflows platform integer")
	}
	return ResourceLimits{
		CPUSeconds: int(parsed[0]), MemoryBytes: int64(parsed[1]),
		Processes: int(parsed[2]), FileSizeBytes: int64(parsed[3]),
	}, nil
}
