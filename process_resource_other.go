//go:build !darwin && !linux

package main

func wrapCommandWithResourceLimits(argv []string, limits ResourceLimits) ([]string, error) {
	if limits != (ResourceLimits{}) {
		return nil, newResourceLimitUnavailable("child process resource limits are unsupported on this operating system")
	}
	return append([]string(nil), argv...), nil
}
