package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// OSIsolationOptions 描述隔离后端包装命令所需的策略数据。
type OSIsolationOptions struct {
	WorkspaceRoot string
	AllowedPaths  []string
	CWD           string
	Env           []string
	NetworkMode   string
	MaxProcesses  int
}

// OSIsolationBackend 将子进程参数包装为宿主 OS 隔离命令。
type OSIsolationBackend interface {
	Name() string
	Wrap(argv []string, options OSIsolationOptions) []string
}

// IsolationSelection 是一次后端选择结果。
type IsolationSelection struct {
	Requested string
	Backend   OSIsolationBackend
	Detail    string
}

// Active 报告是否选中了可用后端。
func (s IsolationSelection) Active() bool { return s.Backend != nil }

// SandboxExecBackend 是 macOS sandbox-exec 后端。
type SandboxExecBackend struct{ Executable string }

func (b SandboxExecBackend) Name() string { return "sandbox-exec" }

// Wrap 生成 sandbox-exec 命令。
func (b SandboxExecBackend) Wrap(argv []string, options OSIsolationOptions) []string {
	writePaths := append(append([]string(nil), options.AllowedPaths...), os.TempDir())
	profile := []string{
		"(version 1)",
		"(deny default)",
		"(allow process*)",
		"(allow file-read*)",
		subpathRule("allow file-write*", uniqueStrings(writePaths)),
	}
	if options.NetworkMode == "allow" {
		profile = append(profile, "(allow network*)")
	}
	wrapped := []string{b.Executable, "-p", strings.Join(profile, "\n"), "--"}
	return append(wrapped, argv...)
}

// BubblewrapBackend 是 Linux bwrap 后端。
type BubblewrapBackend struct{ Executable string }

func (b BubblewrapBackend) Name() string { return "bubblewrap" }

// Wrap 生成 bwrap 命令。
func (b BubblewrapBackend) Wrap(argv []string, options OSIsolationOptions) []string {
	wrapped := []string{
		b.Executable, "--die-with-parent", "--new-session", "--unshare-user",
		"--uid", "0", "--gid", "0", "--unshare-pid", "--unshare-ipc",
		"--unshare-uts", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp",
	}
	if options.NetworkMode == "deny" {
		wrapped = append(wrapped, "--unshare-net")
	}
	for _, path := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc", "/opt"} {
		if _, err := os.Stat(path); err == nil {
			wrapped = append(wrapped, "--ro-bind", path, path)
		}
	}
	for _, path := range uniqueStrings(options.AllowedPaths) {
		wrapped = append(wrapped, "--bind", path, path)
	}
	wrapped = append(wrapped, "--chdir", options.CWD, "--")
	return append(wrapped, argv...)
}

// DockerBackend 是显式镜像配置的 Docker 隔离后端。
type DockerBackend struct {
	Executable string
	Image      string
}

func (b DockerBackend) Name() string { return "docker" }

// Wrap 生成 docker run 命令。
func (b DockerBackend) Wrap(argv []string, options OSIsolationOptions) []string {
	network := "bridge"
	if options.NetworkMode == "deny" {
		network = "none"
	}
	wrapped := []string{
		b.Executable, "run", "--rm", "--read-only", "--cap-drop=ALL",
		"--security-opt=no-new-privileges", "--tmpfs",
		"/tmp:rw,nosuid,nodev,noexec,size=64m", "--workdir", options.CWD,
		"--network", network,
	}
	if options.MaxProcesses > 0 {
		wrapped = append(wrapped, "--pids-limit", fmt.Sprint(options.MaxProcesses))
	}
	seenEnv := make(map[string]bool)
	for _, item := range options.Env {
		key, _, _ := strings.Cut(item, "=")
		if key == "" || seenEnv[key] {
			continue
		}
		seenEnv[key] = true
		wrapped = append(wrapped, "--env", key)
	}
	for _, path := range uniqueStrings(options.AllowedPaths) {
		wrapped = append(wrapped, "--mount", "type=bind,src="+path+",dst="+path)
	}
	wrapped = append(wrapped, b.Image)
	return append(wrapped, argv...)
}

// SelectOSIsolation 选择当前主机可用的隔离后端。
func SelectOSIsolation(requested, dockerImage string) IsolationSelection {
	return selectOSIsolation(requested, dockerImage, runtime.GOOS, exec.LookPath)
}

type isolationCandidate struct {
	name    string
	backend OSIsolationBackend
	detail  string
}

func selectOSIsolation(requested, dockerImage, goos string, lookPath func(string) (string, error)) IsolationSelection {
	normalized := strings.ToLower(strings.TrimSpace(requested))
	if normalized == "bwrap" {
		normalized = "bubblewrap"
	}
	if normalized == "none" {
		return IsolationSelection{Requested: normalized, Detail: "disabled"}
	}
	if normalized != "auto" && normalized != "sandbox-exec" && normalized != "bubblewrap" && normalized != "docker" {
		return IsolationSelection{Requested: normalized, Detail: "unknown backend: " + requested}
	}

	candidates := make([]isolationCandidate, 0, 2)
	if goos == "darwin" {
		path, err := lookPath("sandbox-exec")
		candidate := isolationCandidate{name: "sandbox-exec", detail: "sandbox-exec not found"}
		if err == nil && path != "" {
			candidate.backend = SandboxExecBackend{Executable: path}
		}
		candidates = append(candidates, candidate)
	}
	if goos == "linux" {
		path, err := lookPath("bwrap")
		candidate := isolationCandidate{name: "bubblewrap", detail: "bwrap not found"}
		if err == nil && path != "" {
			candidate.backend = BubblewrapBackend{Executable: path}
		}
		candidates = append(candidates, candidate)
	}
	dockerPath, dockerErr := lookPath("docker")
	dockerCandidate := isolationCandidate{name: "docker"}
	switch {
	case dockerErr != nil || dockerPath == "":
		dockerCandidate.detail = "docker not found"
	case dockerImage == "":
		dockerCandidate.detail = "NANOCODE_OS_SANDBOX_DOCKER_IMAGE is not set"
	default:
		dockerCandidate.backend = DockerBackend{Executable: dockerPath, Image: dockerImage}
	}
	candidates = append(candidates, dockerCandidate)

	if normalized == "auto" {
		for _, candidate := range candidates {
			if candidate.backend != nil {
				return IsolationSelection{Requested: normalized, Backend: candidate.backend, Detail: "active: " + candidate.name}
			}
		}
		details := make([]string, 0, len(candidates))
		for _, candidate := range candidates {
			details = append(details, candidate.detail)
		}
		return IsolationSelection{Requested: normalized, Detail: "unavailable: " + strings.Join(details, "; ")}
	}
	for _, candidate := range candidates {
		if candidate.name == normalized {
			detail := "unavailable: " + candidate.detail
			if candidate.backend != nil {
				detail = "active: " + candidate.name
			}
			return IsolationSelection{Requested: normalized, Backend: candidate.backend, Detail: detail}
		}
	}
	return IsolationSelection{
		Requested: normalized,
		Detail:    "unavailable: " + normalized + " is not supported on " + goos,
	}
}

func profileString(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	return strings.ReplaceAll(value, `"`, `\"`)
}

func subpathRule(action string, paths []string) string {
	clauses := make([]string, 0, len(paths))
	for _, path := range paths {
		clauses = append(clauses, `(subpath "`+profileString(path)+`")`)
	}
	return "(" + action + " " + strings.Join(clauses, " ") + ")"
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, filepath.Clean(value))
	}
	return result
}
