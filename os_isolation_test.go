package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestSelectOSIsolation(t *testing.T) {
	lookup := func(available map[string]string) func(string) (string, error) {
		return func(name string) (string, error) {
			if path := available[name]; path != "" {
				return path, nil
			}
			return "", errors.New("not found")
		}
	}
	tests := []struct {
		name       string
		requested  string
		image      string
		goos       string
		available  map[string]string
		wantName   string
		wantDetail string
	}{
		{"none", "none", "", "linux", nil, "", "disabled"},
		{"bwrap alias", "bwrap", "", "linux", map[string]string{"bwrap": "/mock/bwrap"}, "bubblewrap", "active: bubblewrap"},
		{"darwin auto", "auto", "", "darwin", map[string]string{"sandbox-exec": "/usr/bin/sandbox-exec"}, "sandbox-exec", "active: sandbox-exec"},
		{"docker fallback", "auto", "fixture:latest", "linux", map[string]string{"docker": "/mock/docker"}, "docker", "active: docker"},
		{"docker needs image", "docker", "", "linux", map[string]string{"docker": "/mock/docker"}, "", "unavailable: NANOCODE_OS_SANDBOX_DOCKER_IMAGE is not set"},
		{"unsupported platform", "bubblewrap", "", "darwin", nil, "", "unavailable: bubblewrap is not supported on darwin"},
		{"unknown", "fixture", "", "linux", nil, "", "unknown backend: fixture"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			selection := selectOSIsolation(test.requested, test.image, test.goos, lookup(test.available))
			gotName := ""
			if selection.Backend != nil {
				gotName = selection.Backend.Name()
			}
			if gotName != test.wantName || selection.Detail != test.wantDetail {
				t.Fatalf("selection = (%q, %q), want (%q, %q)", gotName, selection.Detail, test.wantName, test.wantDetail)
			}
		})
	}
}

func TestIsolationBackendWrap(t *testing.T) {
	root := t.TempDir()
	options := OSIsolationOptions{
		AllowedPaths: []string{root, root}, CWD: root, Env: []string{"PATH=/bin", "TOKEN=secret"},
		NetworkMode: NetworkDeny, MaxProcesses: 7,
	}
	tests := []struct {
		name    string
		backend OSIsolationBackend
		checks  func(*testing.T, []string)
	}{
		{"sandbox-exec", SandboxExecBackend{Executable: "/mock/sandbox-exec"}, func(t *testing.T, got []string) {
			if got[0] != "/mock/sandbox-exec" || strings.Contains(got[2], "(allow network*)") || strings.Count(got[2], `(subpath "`+root+`")`) != 1 {
				t.Fatalf("unexpected sandbox-exec command: %q", got)
			}
		}},
		{"bubblewrap", BubblewrapBackend{Executable: "/mock/bwrap"}, func(t *testing.T, got []string) {
			if got[0] != "/mock/bwrap" || !slices.Contains(got, "--unshare-net") || strings.Count(strings.Join(got, "\x00"), root) != 3 {
				t.Fatalf("unexpected bubblewrap command: %q", got)
			}
		}},
		{"docker", DockerBackend{Executable: "/mock/docker", Image: "fixture:latest"}, func(t *testing.T, got []string) {
			joined := strings.Join(got, " ")
			for _, want := range []string{"--network none", "--pids-limit 7", "--env PATH", "fixture:latest /bin/sh -lc true"} {
				if !strings.Contains(joined, want) {
					t.Fatalf("docker command %q missing %q", got, want)
				}
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.checks(t, test.backend.Wrap([]string{"/bin/sh", "-lc", "true"}, options))
		})
	}
}
