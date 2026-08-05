package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	SandboxModeOff       = "off"
	SandboxModeWorkspace = "workspace"
	SandboxModeStrict    = "strict"
	NetworkAllow         = "allow"
	NetworkDeny          = "deny"
)

var defaultChildEnv = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TEMP", "TMP",
	"LANG", "LC_ALL", "TERM", "COLORTERM", "PYTHONPATH", "VIRTUAL_ENV",
}

// SandboxViolation 表示一次操作越过了沙箱策略。
type SandboxViolation struct{ Cause error }

func (e *SandboxViolation) Error() string { return e.Cause.Error() }
func (e *SandboxViolation) Unwrap() error { return e.Cause }

// OSIsolationUnavailable 表示显式请求的隔离后端不可用。
type OSIsolationUnavailable struct{ Cause error }

func (e *OSIsolationUnavailable) Error() string { return e.Cause.Error() }
func (e *OSIsolationUnavailable) Unwrap() error { return e.Cause }

// ResourceLimitUnavailable 表示配置的子进程资源上限无法安全应用。
type ResourceLimitUnavailable struct{ Cause error }

func (e *ResourceLimitUnavailable) Error() string { return e.Cause.Error() }
func (e *ResourceLimitUnavailable) Unwrap() error { return e.Cause }

// SandboxPolicyConfig 是创建沙箱策略的输入。
type SandboxPolicyConfig struct {
	Mode                 string
	WorkspaceRoot        string
	AllowedPaths         []string
	CommandTimeout       time.Duration
	MaxOutputChars       int
	MaxCPUSeconds        int
	MaxMemoryBytes       int64
	MaxProcesses         int
	MaxFileSizeBytes     int64
	NetworkMode          string
	ChildEnvAllowlist    []string
	OSIsolation          string
	OSSandboxDockerImage string
}

// SandboxPolicy 描述一次会话允许使用的本地执行边界。
type SandboxPolicy struct {
	Mode                 string
	WorkspaceRoot        string
	AllowedPaths         []string
	CommandTimeout       time.Duration
	MaxOutputChars       int
	MaxCPUSeconds        int
	MaxMemoryBytes       int64
	MaxProcesses         int
	MaxFileSizeBytes     int64
	NetworkMode          string
	ChildEnvAllowlist    []string
	OSIsolation          string
	OSSandboxDockerImage string
}

// ChildProcessConfig 是执行层可直接消费的子进程策略。
type ChildProcessConfig struct {
	CWD             string
	Env             []string
	StartNewSession bool
	Limits          ResourceLimits
}

// ResourceLimits 保留源实现的可选子进程资源上限。
type ResourceLimits struct {
	CPUSeconds    int
	MemoryBytes   int64
	Processes     int
	FileSizeBytes int64
}

// WrapCommand 为命令应用子进程资源上限。
func (c ChildProcessConfig) WrapCommand(argv []string) ([]string, error) {
	return wrapCommandWithResourceLimits(argv, c.Limits)
}

// NewSandboxPolicy 规范化并校验沙箱策略。
func NewSandboxPolicy(config SandboxPolicyConfig) (SandboxPolicy, error) {
	if config.Mode == "" {
		config.Mode = SandboxModeOff
	}
	if config.NetworkMode == "" {
		config.NetworkMode = NetworkAllow
	}
	if config.OSIsolation == "" {
		config.OSIsolation = "none"
	}
	if config.CommandTimeout == 0 {
		config.CommandTimeout = 30 * time.Second
	}
	if config.MaxOutputChars == 0 {
		config.MaxOutputChars = 100_000
	}
	if config.MaxCPUSeconds < 0 || config.MaxMemoryBytes < 0 || config.MaxProcesses < 0 || config.MaxFileSizeBytes < 0 {
		return SandboxPolicy{}, errors.New("sandbox resource limits must not be negative")
	}
	if len(config.ChildEnvAllowlist) == 0 {
		config.ChildEnvAllowlist = append([]string(nil), defaultChildEnv...)
	}
	if config.Mode != SandboxModeOff && config.Mode != SandboxModeWorkspace && config.Mode != SandboxModeStrict {
		return SandboxPolicy{}, fmt.Errorf("unknown sandbox mode: %s", config.Mode)
	}
	if config.NetworkMode != NetworkAllow && config.NetworkMode != NetworkDeny {
		return SandboxPolicy{}, fmt.Errorf("unknown sandbox network mode: %s", config.NetworkMode)
	}
	if strings.TrimSpace(config.OSIsolation) == "" {
		return SandboxPolicy{}, errors.New("os isolation backend must not be empty")
	}
	root := config.WorkspaceRoot
	if root == "" {
		root = "."
	}
	root, err := canonicalPath(root)
	if err != nil {
		return SandboxPolicy{}, fmt.Errorf("resolving sandbox workspace: %w", err)
	}
	allowed := []string{root}
	for _, path := range config.AllowedPaths {
		resolved, err := canonicalPath(path)
		if err != nil {
			return SandboxPolicy{}, fmt.Errorf("resolving allowed sandbox path %q: %w", path, err)
		}
		allowed = append(allowed, resolved)
	}
	return SandboxPolicy{
		Mode: config.Mode, WorkspaceRoot: root, AllowedPaths: allowed,
		CommandTimeout: config.CommandTimeout, MaxOutputChars: config.MaxOutputChars,
		MaxCPUSeconds: config.MaxCPUSeconds, MaxMemoryBytes: config.MaxMemoryBytes,
		MaxProcesses: config.MaxProcesses, MaxFileSizeBytes: config.MaxFileSizeBytes,
		NetworkMode: config.NetworkMode, ChildEnvAllowlist: append([]string(nil), config.ChildEnvAllowlist...),
		OSIsolation: config.OSIsolation, OSSandboxDockerImage: config.OSSandboxDockerImage,
	}, nil
}

// SandboxPolicyFromEnv 从环境变量创建会话策略。
func SandboxPolicyFromEnv(cwd string) (SandboxPolicy, error) {
	return sandboxPolicyFromEnv(cwd, os.Getenv)
}

func sandboxPolicyFromEnv(cwd string, getenv func(string) string) (SandboxPolicy, error) {
	mode := strings.ToLower(strings.TrimSpace(envDefault(getenv, "NANOCODE_SANDBOX", "workspace")))
	if mode == "on" {
		mode = SandboxModeWorkspace
	}
	networkDefault := NetworkAllow
	if mode == SandboxModeStrict {
		networkDefault = NetworkDeny
	}
	memoryMB := envPositiveInt(getenv("NANOCODE_SANDBOX_MAX_MEMORY_MB"), 0)
	fileMB := envPositiveInt(getenv("NANOCODE_SANDBOX_MAX_FILE_MB"), 0)
	return NewSandboxPolicy(SandboxPolicyConfig{
		Mode: mode, WorkspaceRoot: envDefault(getenv, "NANOCODE_SANDBOX_ROOT", cwd),
		AllowedPaths:   splitEnvPaths(getenv("NANOCODE_SANDBOX_EXTRA_PATHS")),
		CommandTimeout: envPositiveDuration(getenv("NANOCODE_SANDBOX_TIMEOUT"), 30*time.Second),
		MaxOutputChars: envPositiveInt(getenv("NANOCODE_SANDBOX_MAX_OUTPUT"), 100_000),
		MaxCPUSeconds:  envPositiveInt(getenv("NANOCODE_SANDBOX_MAX_CPU_SECONDS"), 0),
		MaxMemoryBytes: int64(memoryMB) * 1024 * 1024, MaxProcesses: envPositiveInt(getenv("NANOCODE_SANDBOX_MAX_PROCESSES"), 0),
		MaxFileSizeBytes:  int64(fileMB) * 1024 * 1024,
		NetworkMode:       strings.ToLower(strings.TrimSpace(envDefault(getenv, "NANOCODE_SANDBOX_NETWORK", networkDefault))),
		ChildEnvAllowlist: uniqueStrings(append(append([]string(nil), defaultChildEnv...), splitCSV(getenv("NANOCODE_SANDBOX_ENV_ALLOW"))...)),
		OSIsolation:       envDefault(getenv, "NANOCODE_OS_SANDBOX", "auto"), OSSandboxDockerImage: getenv("NANOCODE_OS_SANDBOX_DOCKER_IMAGE"),
	})
}

// Enabled 报告沙箱路径和执行策略是否启用。
func (p SandboxPolicy) Enabled() bool { return p.Mode != SandboxModeOff }

// OSIsolationStatus 返回可展示的隔离后端状态。
func (p SandboxPolicy) OSIsolationStatus() string {
	selection := SelectOSIsolation(p.OSIsolation, p.OSSandboxDockerImage)
	return selection.Requested + " (" + selection.Detail + ")"
}

// WrapOSCommand 按策略包装命令；显式后端不可用时拒绝降级。
func (p SandboxPolicy) WrapOSCommand(argv []string, cwd string, env []string) ([]string, bool, error) {
	selection := SelectOSIsolation(p.OSIsolation, p.OSSandboxDockerImage)
	if !selection.Active() {
		if selection.Requested != "none" && selection.Requested != "auto" {
			message := fmt.Sprintf("requested OS isolation backend '%s' is unavailable: %s", selection.Requested, selection.Detail)
			return nil, false, &OSIsolationUnavailable{Cause: NewFatalError(message, "os_sandbox_unavailable", "Install the requested backend or set NANOCODE_OS_SANDBOX=none")}
		}
		return nil, false, nil
	}
	if cwd == "" {
		cwd = p.WorkspaceRoot
	}
	if len(env) == 0 {
		env = os.Environ()
	}
	resolved, err := p.ResolvePath(cwd, false)
	if err != nil {
		return nil, false, err
	}
	return selection.Backend.Wrap(argv, OSIsolationOptions{
		WorkspaceRoot: p.WorkspaceRoot, AllowedPaths: p.AllowedPaths, CWD: resolved,
		Env: env, NetworkMode: p.NetworkMode, MaxProcesses: p.MaxProcesses,
	}), true, nil
}

// ResolvePath 解析并校验路径，包含最近存在祖先中的 symlink。
func (p SandboxPolicy) ResolvePath(path string, write bool) (string, error) {
	if !p.Enabled() {
		return path, nil
	}
	if path == "" {
		return "", newSandboxViolation("path must not be empty", "")
	}
	candidate := path
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(p.WorkspaceRoot, candidate)
	}
	resolved, err := canonicalPath(candidate)
	if err != nil {
		return "", newSandboxViolation("sandbox denied path: "+path, "Use a path inside the sandbox workspace or configure NANOCODE_SANDBOX_EXTRA_PATHS")
	}
	if !p.allowed(resolved) {
		action := "read"
		if write {
			action = "write"
		}
		return "", newSandboxViolation("sandbox denied "+action+" path: "+path, "Use a path inside the sandbox workspace or configure NANOCODE_SANDBOX_EXTRA_PATHS")
	}
	return resolved, nil
}

// ResolveGlobPattern 校验 glob 的词法范围。
func (p SandboxPolicy) ResolveGlobPattern(base, pattern string) (string, error) {
	if !p.Enabled() {
		return filepath.Join(base, pattern), nil
	}
	basePath, err := p.ResolvePath(base, false)
	if err != nil {
		return "", err
	}
	pattern = expandUser(pattern)
	candidate := pattern
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(basePath, candidate)
	}
	candidate, err = filepath.Abs(candidate)
	if err != nil || !p.allowed(filepath.Clean(candidate)) {
		return "", newSandboxViolation("sandbox denied glob pattern: "+pattern, "Search only inside the sandbox workspace")
	}
	return filepath.Clean(candidate), nil
}

// CheckCommand 拦截 strict 模式下的危险命令。
func (p SandboxPolicy) CheckCommand(command string) error {
	if !p.Enabled() || p.Mode != SandboxModeStrict {
		return nil
	}
	blocked := commandRules
	if p.NetworkMode == NetworkDeny {
		blocked = append(blocked, networkCommandRules...)
	}
	for _, rule := range blocked {
		if rule.pattern.MatchString(command) {
			return newSandboxViolation(fmt.Sprintf("sandbox denied command (%s): %s", rule.reason, command), "Use an allowed command or change NANOCODE_SANDBOX mode explicitly")
		}
	}
	return nil
}

// CheckNetwork 拒绝显式配置的远程访问。
func (p SandboxPolicy) CheckNetwork(target string) error {
	if p.Enabled() && p.NetworkMode == NetworkDeny {
		return newSandboxViolation("sandbox denied network endpoint: "+target, "Set NANOCODE_SANDBOX_NETWORK=allow for remote MCP")
	}
	return nil
}

// ChildProcessConfig 生成受策略约束的子进程配置。
func (p SandboxPolicy) ChildProcessConfig(cwd string, env []string, extraEnvKeys []string, startNewSession bool) (ChildProcessConfig, error) {
	if !p.Enabled() {
		return ChildProcessConfig{}, nil
	}
	if cwd == "" {
		cwd = p.WorkspaceRoot
	}
	resolved, err := p.ResolvePath(cwd, false)
	if err != nil {
		return ChildProcessConfig{}, err
	}
	if len(env) == 0 {
		env = os.Environ()
	}
	values := envMap(env)
	keys := uniqueStrings(append(append([]string(nil), p.ChildEnvAllowlist...), extraEnvKeys...))
	filtered := make([]string, 0, len(keys)+1)
	for _, key := range keys {
		if value, ok := values[key]; ok {
			filtered = append(filtered, key+"="+value)
		}
	}
	filtered = append(filtered, "NANOCODE_SANDBOX_ACTIVE=1")
	return ChildProcessConfig{CWD: resolved, Env: filtered, StartNewSession: startNewSession, Limits: ResourceLimits{
		CPUSeconds: p.MaxCPUSeconds, MemoryBytes: p.MaxMemoryBytes, Processes: p.MaxProcesses, FileSizeBytes: p.MaxFileSizeBytes,
	}}, nil
}

func newResourceLimitUnavailable(message string) error {
	return &ResourceLimitUnavailable{Cause: NewFatalError(
		message,
		"resource_limit_unavailable",
		"Disable the unsupported resource limit or run on macOS/Linux with a permitted hard limit",
	)}
}

func (p SandboxPolicy) allowed(path string) bool {
	for _, root := range p.AllowedPaths {
		rel, err := filepath.Rel(root, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

type commandRule struct {
	pattern *regexp.Regexp
	reason  string
}

var commandRules = []commandRule{
	{regexp.MustCompile(`(?i)(^|[;&|]\s*)(sudo|su|doas|pkexec)\b`), "privilege escalation"},
	{regexp.MustCompile(`(?i)\b(mkfs|mount|umount|shutdown|reboot|halt)\b`), "host administration"},
	{regexp.MustCompile(`(?i)\brm\s+(-[^\s]*r[^\s]*\s+)?(/|~|\.)(\s|$)`), "destructive root deletion"},
	{regexp.MustCompile(`(?i)\bdd\b[^;&|]*\bof=/dev/`), "raw device write"},
	{regexp.MustCompile(`(?i)\bkill\s+(-[^\s]+\s+)?1\b`), "init process termination"},
}

var networkCommandRules = []commandRule{
	{regexp.MustCompile(`(?i)\b(curl|wget|nc|netcat|ssh|scp|sftp|ftp|telnet)\b`), "network access"},
	{regexp.MustCompile(`(?i)\bgit\s+clone\b`), "network access"},
}

func newSandboxViolation(message, suggestion string) error {
	return &SandboxViolation{Cause: NewFatalError(message, "sandbox_denied", suggestion)}
}

func canonicalPath(path string) (string, error) {
	path = expandUser(path)
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return resolveSymlinksAllowMissing(filepath.Clean(abs), 0)
}

func resolveSymlinksAllowMissing(path string, depth int) (string, error) {
	if depth > 255 {
		return "", errors.New("too many symbolic links")
	}
	volume := filepath.VolumeName(path)
	rest := strings.TrimPrefix(path, volume)
	rest = strings.TrimPrefix(rest, string(filepath.Separator))
	current := volume + string(filepath.Separator)
	parts := strings.Split(rest, string(filepath.Separator))
	for index, part := range parts {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return filepath.Clean(filepath.Join(append([]string{current}, parts[index+1:]...)...)), nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := os.Readlink(current)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(current), target)
		}
		remaining := append([]string{target}, parts[index+1:]...)
		return resolveSymlinksAllowMissing(filepath.Join(remaining...), depth+1)
	}
	return filepath.Clean(current), nil
}

func expandUser(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		if current, lookupErr := user.Current(); lookupErr == nil {
			home = current.HomeDir
		}
	}
	if home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~"+string(filepath.Separator)))
}

func envDefault(getenv func(string) string, key, fallback string) string {
	if value := getenv(key); value != "" {
		return value
	}
	return fallback
}

func envPositiveInt(value string, fallback int) int {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func envPositiveDuration(value string, fallback time.Duration) time.Duration {
	parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return time.Duration(parsed * float64(time.Second))
}

func splitEnvPaths(value string) []string {
	var result []string
	for _, item := range filepath.SplitList(value) {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, item)
		}
	}
	return result
}

func splitCSV(value string) []string {
	var result []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, item)
		}
	}
	return result
}

func envMap(env []string) map[string]string {
	values := make(map[string]string, len(env))
	for _, item := range env {
		key, value, ok := strings.Cut(item, "=")
		if ok {
			values[key] = value
		}
	}
	return values
}
