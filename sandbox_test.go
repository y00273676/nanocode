package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func testSandboxPolicy(t *testing.T, mode, root string) SandboxPolicy {
	t.Helper()
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{Mode: mode, WorkspaceRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func TestSandboxPolicyModes(t *testing.T) {
	root := t.TempDir()
	tests := []struct {
		name    string
		mode    string
		enabled bool
		wantErr bool
	}{
		{"off", SandboxModeOff, false, false},
		{"workspace", SandboxModeWorkspace, true, false},
		{"strict", SandboxModeStrict, true, false},
		{"unknown", "fixture", false, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policy, err := NewSandboxPolicy(SandboxPolicyConfig{Mode: test.mode, WorkspaceRoot: root})
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, test.wantErr)
			}
			if err == nil && policy.Enabled() != test.enabled {
				t.Fatalf("Enabled() = %v, want %v", policy.Enabled(), test.enabled)
			}
		})
	}
}

func TestSandboxRejectsNegativeResourceLimits(t *testing.T) {
	_, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeWorkspace, WorkspaceRoot: t.TempDir(), MaxMemoryBytes: -1,
	})
	if err == nil || !strings.Contains(err.Error(), "must not be negative") {
		t.Fatalf("NewSandboxPolicy() error = %v", err)
	}
}

func TestResourceLimitErrorsAreClassified(t *testing.T) {
	_, err := (ChildProcessConfig{Limits: ResourceLimits{FileSizeBytes: -1}}).WrapCommand([]string{"true"})
	var unavailable *ResourceLimitUnavailable
	var classified ClassifiedError
	if !errors.As(err, &unavailable) || !errors.As(err, &classified) || classified.ToolErrorType() != "resource_limit_unavailable" {
		t.Fatalf("WrapCommand() error = %T %v", err, err)
	}
}

func TestSandboxResolvePath(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	policy := testSandboxPolicy(t, SandboxModeWorkspace, root)
	tests := []struct {
		name    string
		path    string
		write   bool
		wantErr bool
	}{
		{"workspace relative", "demo.txt", true, false},
		{"outside absolute", filepath.Join(outside, "secret.txt"), false, true},
		{"existing symlink escape", link, false, true},
		{"missing child below symlink", filepath.Join(link, "new", "file.txt"), true, true},
		{"empty", "", false, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := policy.ResolvePath(test.path, test.write)
			if (err != nil) != test.wantErr {
				t.Fatalf("ResolvePath() error = %v, wantErr %v", err, test.wantErr)
			}
			if test.wantErr {
				var violation *SandboxViolation
				if !errors.As(err, &violation) {
					t.Fatalf("error type = %T, want SandboxViolation", err)
				}
			}
		})
	}
}

func TestSandboxResolveGlobPattern(t *testing.T) {
	root := t.TempDir()
	policy := testSandboxPolicy(t, SandboxModeWorkspace, root)
	tests := []struct {
		name    string
		pattern string
		wantErr bool
	}{
		{"inside", "**/*.go", false},
		{"parent escape", "../*", true},
		{"absolute escape", filepath.Join(t.TempDir(), "*"), true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := policy.ResolveGlobPattern(root, test.pattern)
			if (err != nil) != test.wantErr {
				t.Fatalf("ResolveGlobPattern() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestSandboxCheckCommand(t *testing.T) {
	root := t.TempDir()
	strict, err := NewSandboxPolicy(SandboxPolicyConfig{Mode: SandboxModeStrict, WorkspaceRoot: root, NetworkMode: NetworkDeny})
	if err != nil {
		t.Fatal(err)
	}
	workspace := testSandboxPolicy(t, SandboxModeWorkspace, root)
	tests := []struct {
		name    string
		policy  SandboxPolicy
		command string
		wantErr bool
	}{
		{"workspace permits policy command", workspace, "sudo echo ok", false},
		{"privilege", strict, "true; sudo echo bad", true},
		{"administration", strict, "mount /dev/a /mnt", true},
		{"root deletion", strict, "rm -rf /", true},
		{"device write", strict, "dd if=x of=/dev/disk1", true},
		{"network", strict, "curl example.test", true},
		{"git clone", strict, "git clone https://example.test/repo", true},
		{"ordinary", strict, "go test ./...", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.policy.CheckCommand(test.command)
			if (err != nil) != test.wantErr {
				t.Fatalf("CheckCommand() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestSandboxNetworkAndChildEnvironment(t *testing.T) {
	root := t.TempDir()
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{
		Mode: SandboxModeStrict, WorkspaceRoot: root, NetworkMode: NetworkDeny,
		ChildEnvAllowlist: []string{"PATH"}, MaxCPUSeconds: 2, MaxProcesses: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.CheckNetwork("https://example.test/mcp"); err == nil {
		t.Fatal("CheckNetwork() unexpectedly allowed endpoint")
	}
	config, err := policy.ChildProcessConfig("", []string{"PATH=/bin", "ANTHROPIC_API_KEY=secret", "EXPLICIT=ok"}, []string{"EXPLICIT"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(config.Env, "PATH=/bin") || !slices.Contains(config.Env, "EXPLICIT=ok") || slices.Contains(config.Env, "ANTHROPIC_API_KEY=secret") {
		t.Fatalf("filtered env = %q", config.Env)
	}
	if !slices.Contains(config.Env, "NANOCODE_SANDBOX_ACTIVE=1") || config.Limits.CPUSeconds != 2 || config.Limits.Processes != 3 {
		t.Fatalf("child config = %+v", config)
	}
}

func TestSandboxPolicyFromEnv(t *testing.T) {
	root := t.TempDir()
	values := map[string]string{
		"NANOCODE_SANDBOX":                 "strict",
		"NANOCODE_SANDBOX_TIMEOUT":         "1.5",
		"NANOCODE_SANDBOX_MAX_MEMORY_MB":   "4",
		"NANOCODE_SANDBOX_ENV_ALLOW":       "EXPLICIT,PATH",
		"NANOCODE_OS_SANDBOX":              "docker",
		"NANOCODE_OS_SANDBOX_DOCKER_IMAGE": "fixture:latest",
	}
	policy, err := sandboxPolicyFromEnv(root, func(key string) string { return values[key] })
	if err != nil {
		t.Fatal(err)
	}
	if policy.Mode != SandboxModeStrict || policy.NetworkMode != NetworkDeny || policy.CommandTimeout != 1500*time.Millisecond || policy.MaxMemoryBytes != 4*1024*1024 {
		t.Fatalf("policy = %+v", policy)
	}
	if policy.OSIsolation != "docker" || policy.OSSandboxDockerImage != "fixture:latest" || !slices.Contains(policy.ChildEnvAllowlist, "EXPLICIT") {
		t.Fatalf("policy isolation/env = %+v", policy)
	}
}

func TestExplicitOSIsolationFailsClosed(t *testing.T) {
	policy, err := NewSandboxPolicy(SandboxPolicyConfig{Mode: SandboxModeWorkspace, WorkspaceRoot: t.TempDir(), OSIsolation: "unknown-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	_, active, err := policy.WrapOSCommand([]string{"true"}, "", nil)
	if err == nil || active {
		t.Fatalf("WrapOSCommand() = active %v, error %v", active, err)
	}
	var unavailable *OSIsolationUnavailable
	if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("error = %T %v", err, err)
	}
}
