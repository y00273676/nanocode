//go:build darwin || linux

package main

import (
	"errors"
	"syscall"
	"testing"
)

func TestResourceLimitHelperNeverExecutesAfterLimitFailure(t *testing.T) {
	want := errors.New("setrlimit failed")
	executed := false
	err := runResourceLimitHelperWith(
		[]string{"1", "0", "0", "0", "/bin/true"},
		func(int, *syscall.Rlimit) error { return want },
		func(string, []string, []string) error {
			executed = true
			return nil
		},
	)
	if !errors.Is(err, want) || executed {
		t.Fatalf("helper error/executed = %v/%v, want setrlimit error and no exec", err, executed)
	}
}

func TestParseResourceLimitsRejectsInvalidValues(t *testing.T) {
	for _, values := range [][]string{
		{"-1", "0", "0", "0"},
		{"1", "2", "3"},
		{"1", "9223372036854775808", "3", "4"},
	} {
		if _, err := parseResourceLimits(values); err == nil {
			t.Fatalf("parseResourceLimits(%q) succeeded", values)
		}
	}
	zero, err := parseResourceLimits([]string{"0", "0", "0", "0"})
	if err != nil || zero != (ResourceLimits{}) {
		t.Fatalf("zero limits = %#v, %v", zero, err)
	}
}
