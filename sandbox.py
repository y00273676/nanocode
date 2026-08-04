"""本地执行沙箱策略：路径边界、命令策略和子进程资源限制。"""

from __future__ import annotations

import os
import re
from collections.abc import Callable
from dataclasses import dataclass

from errors import FatalError
from os_isolation import select_os_isolation

DEFAULT_CHILD_ENV = (
    "PATH",
    "HOME",
    "USER",
    "LOGNAME",
    "SHELL",
    "TMPDIR",
    "TEMP",
    "TMP",
    "LANG",
    "LC_ALL",
    "TERM",
    "COLORTERM",
    "PYTHONPATH",
    "VIRTUAL_ENV",
)


class SandboxViolation(FatalError):
    """表示一次工具或子进程操作越过了沙箱策略。"""

    def __init__(self, message: str, *, suggestion: str = ""):
        super().__init__(message, error_type="sandbox_denied", suggestion=suggestion)


class OSIsolationUnavailable(FatalError):
    """显式请求的 OS 隔离后端在当前主机不可用。"""

    def __init__(self, message: str):
        super().__init__(
            message,
            error_type="os_sandbox_unavailable",
            suggestion="Install the requested backend or set NANOCODE_OS_SANDBOX=none",
        )


def _env_int(name: str, default: int | None) -> int | None:
    value = os.environ.get(name)
    if value is None or not value.strip():
        return default
    try:
        parsed = int(value)
    except ValueError:
        return default
    return parsed if parsed > 0 else None


def _env_float(name: str, default: float) -> float:
    value = os.environ.get(name)
    if value is None or not value.strip():
        return default
    try:
        parsed = float(value)
    except ValueError:
        return default
    return parsed if parsed > 0 else default


def _env_paths(name: str) -> tuple[str, ...]:
    raw = os.environ.get(name, "")
    return tuple(
        os.path.expanduser(item.strip())
        for item in raw.split(os.pathsep)
        if item.strip()
    )


def _env_csv(name: str) -> tuple[str, ...]:
    """读取逗号分隔的环境变量名白名单。"""
    return tuple(
        item.strip() for item in os.environ.get(name, "").split(",") if item.strip()
    )


@dataclass(frozen=True)
class SandboxPolicy:
    """描述一次 nanocode 会话允许使用的本地执行边界。"""

    mode: str = "off"
    workspace_root: str = "."
    allowed_paths: tuple[str, ...] = ()
    command_timeout: float = 30.0
    max_output_chars: int = 100_000
    max_cpu_seconds: int | None = None
    max_memory_bytes: int | None = None
    max_processes: int | None = None
    max_file_size_bytes: int | None = None
    network_mode: str = "allow"
    child_env_allowlist: tuple[str, ...] = DEFAULT_CHILD_ENV
    os_isolation: str = "none"
    os_sandbox_docker_image: str | None = None

    def __post_init__(self) -> None:
        if self.mode not in {"off", "workspace", "strict"}:
            raise ValueError(f"unknown sandbox mode: {self.mode}")
        if self.network_mode not in {"allow", "deny"}:
            raise ValueError(f"unknown sandbox network mode: {self.network_mode}")
        if not self.os_isolation.strip():
            raise ValueError("os isolation backend must not be empty")

        root = os.path.realpath(
            os.path.abspath(os.path.expanduser(self.workspace_root))
        )
        extras = tuple(
            os.path.realpath(os.path.abspath(os.path.expanduser(path)))
            for path in self.allowed_paths
        )
        object.__setattr__(self, "workspace_root", root)
        object.__setattr__(self, "allowed_paths", (root, *extras))

    @classmethod
    def from_env(cls, cwd: str) -> SandboxPolicy:
        """从环境变量创建会话策略，默认限制工作区并优先使用 OS 隔离。"""
        mode = os.environ.get("NANOCODE_SANDBOX", "workspace").strip().lower()
        if mode == "on":
            mode = "workspace"
        root = os.environ.get("NANOCODE_SANDBOX_ROOT", cwd)
        network_mode = (
            os.environ.get(
                "NANOCODE_SANDBOX_NETWORK",
                "deny" if mode == "strict" else "allow",
            )
            .strip()
            .lower()
        )
        memory_mb = _env_int("NANOCODE_SANDBOX_MAX_MEMORY_MB", None)
        file_mb = _env_int("NANOCODE_SANDBOX_MAX_FILE_MB", None)
        return cls(
            mode=mode,
            workspace_root=root,
            allowed_paths=_env_paths("NANOCODE_SANDBOX_EXTRA_PATHS"),
            command_timeout=_env_float("NANOCODE_SANDBOX_TIMEOUT", 30.0),
            max_output_chars=_env_int("NANOCODE_SANDBOX_MAX_OUTPUT", 100_000)
            or 100_000,
            max_cpu_seconds=_env_int("NANOCODE_SANDBOX_MAX_CPU_SECONDS", None),
            max_memory_bytes=memory_mb * 1024 * 1024 if memory_mb else None,
            max_processes=_env_int("NANOCODE_SANDBOX_MAX_PROCESSES", None),
            max_file_size_bytes=file_mb * 1024 * 1024 if file_mb else None,
            network_mode=network_mode,
            child_env_allowlist=tuple(
                dict.fromkeys(
                    (*DEFAULT_CHILD_ENV, *_env_csv("NANOCODE_SANDBOX_ENV_ALLOW"))
                )
            ),
            os_isolation=os.environ.get("NANOCODE_OS_SANDBOX", "auto"),
            os_sandbox_docker_image=os.environ.get("NANOCODE_OS_SANDBOX_DOCKER_IMAGE")
            or None,
        )

    @property
    def enabled(self) -> bool:
        return self.mode != "off"

    def __bool__(self) -> bool:
        """让 off 策略在各执行入口表现为未启用。"""
        return self.enabled

    @property
    def os_isolation_status(self) -> str:
        """返回 UI 可展示的 OS 隔离选择状态。"""
        selection = select_os_isolation(
            self.os_isolation, docker_image=self.os_sandbox_docker_image
        )
        return f"{selection.requested} ({selection.detail})"

    def wrap_os_command(
        self,
        argv: list[str],
        *,
        cwd: str | None = None,
        env: dict[str, str] | None = None,
    ) -> list[str] | None:
        """按配置包装 argv；显式不可用后端拒绝降级执行。"""
        selection = select_os_isolation(
            self.os_isolation, docker_image=self.os_sandbox_docker_image
        )
        if not selection.active:
            if selection.requested != "none" and selection.requested != "auto":
                raise OSIsolationUnavailable(
                    f"requested OS isolation backend '{selection.requested}' is unavailable: "
                    f"{selection.detail}"
                )
            return None
        backend = selection.backend
        if backend is None:
            return None
        command_cwd = self.resolve_path(cwd or self.workspace_root)
        return backend.wrap(
            argv,
            workspace_root=self.workspace_root,
            allowed_paths=self.allowed_paths,
            cwd=command_cwd,
            env=env or dict(os.environ),
            network_mode=self.network_mode,
            max_processes=self.max_processes,
        )

    def _candidate(self, path: str, *, base: str | None = None) -> str:
        if not isinstance(path, str) or not path:
            raise SandboxViolation("path must not be empty")
        expanded = os.path.expanduser(path)
        if not os.path.isabs(expanded):
            expanded = os.path.join(base or self.workspace_root, expanded)
        return os.path.realpath(os.path.abspath(expanded))

    def _allowed(self, path: str) -> bool:
        try:
            return any(
                os.path.commonpath((path, root)) == root for root in self.allowed_paths
            )
        except ValueError:
            return False

    def resolve_path(self, path: str, *, write: bool = False) -> str:
        """解析并校验文件路径，防止越过工作区或显式授权目录。"""
        if not self.enabled:
            return path
        candidate = self._candidate(path)
        if not self._allowed(candidate):
            action = "write" if write else "read"
            raise SandboxViolation(
                f"sandbox denied {action} path: {path}",
                suggestion="Use a path inside the sandbox workspace or configure NANOCODE_SANDBOX_EXTRA_PATHS",
            )
        return candidate

    def resolve_glob_pattern(self, base: str, pattern: str) -> str:
        """校验 glob 的词法范围；实际命中结果还需要再次校验。"""
        if not self.enabled:
            return os.path.join(base, pattern).replace("//", "/")
        base_path = self.resolve_path(base)
        expanded_pattern = os.path.expanduser(pattern)
        candidate = (
            expanded_pattern
            if os.path.isabs(expanded_pattern)
            else os.path.join(base_path, expanded_pattern)
        )
        candidate = os.path.normpath(os.path.abspath(candidate))
        if not self._allowed(candidate):
            raise SandboxViolation(
                f"sandbox denied glob pattern: {pattern}",
                suggestion="Search only inside the sandbox workspace",
            )
        return candidate

    def check_command(self, command: str) -> None:
        """拦截明显的提权、主机破坏和网络命令。"""
        if not self.enabled or self.mode != "strict":
            return

        blocked = (
            (r"(?:^|[;&|]\s*)(?:sudo|su|doas|pkexec)\b", "privilege escalation"),
            (r"\b(?:mkfs|mount|umount|shutdown|reboot|halt)\b", "host administration"),
            (
                r"\brm\s+(?:-[^\s]*r[^\s]*\s+)?(?:/|~|\.)(?:\s|$)",
                "destructive root deletion",
            ),
            (r"\bdd\b[^;&|]*\bof=/dev/", "raw device write"),
            (r"\bkill\s+(?:-[^\s]+\s+)?1\b", "init process termination"),
        )
        if self.network_mode == "deny":
            blocked += (
                (
                    r"\b(?:curl|wget|nc|netcat|ssh|scp|sftp|ftp|telnet)\b",
                    "network access",
                ),
                (r"\bgit\s+clone\b", "network access"),
            )

        for pattern, reason in blocked:
            if re.search(pattern, command, flags=re.IGNORECASE):
                raise SandboxViolation(
                    f"sandbox denied command ({reason}): {command}",
                    suggestion="Use an allowed command or change NANOCODE_SANDBOX mode explicitly",
                )

    def check_network(self, target: str) -> None:
        """拒绝显式配置的远程 MCP；普通 HTTP 进程隔离暂不由标准库强制。"""
        if self.enabled and self.network_mode == "deny":
            raise SandboxViolation(
                f"sandbox denied network endpoint: {target}",
                suggestion="Set NANOCODE_SANDBOX_NETWORK=allow for remote MCP",
            )

    def child_process_kwargs(
        self,
        *,
        cwd: str | None = None,
        env: dict[str, str] | None = None,
        extra_env_keys: tuple[str, ...] = (),
        start_new_session: bool = True,
    ) -> dict:
        """生成受策略约束的 subprocess 参数。"""
        if not self.enabled:
            return {}

        source_env = env or os.environ
        allowed_env = {
            key: source_env[key]
            for key in (*self.child_env_allowlist, *extra_env_keys)
            if key in source_env
        }
        kwargs: dict = {
            "cwd": self.resolve_path(cwd or self.workspace_root),
            "env": allowed_env,
            "start_new_session": start_new_session,
        }
        kwargs["env"]["NANOCODE_SANDBOX_ACTIVE"] = "1"
        preexec = self._make_preexec_fn()
        if preexec:
            kwargs["preexec_fn"] = preexec
        return kwargs

    def _make_preexec_fn(self) -> Callable[[], None] | None:
        """在 POSIX 子进程启动前设置可选资源上限。"""
        if os.name != "posix":
            return None
        if not any(
            value is not None
            for value in (
                self.max_cpu_seconds,
                self.max_memory_bytes,
                self.max_processes,
                self.max_file_size_bytes,
            )
        ):
            return None

        def set_limits() -> None:
            import resource

            limits = (
                ("RLIMIT_CPU", self.max_cpu_seconds),
                ("RLIMIT_AS", self.max_memory_bytes),
                ("RLIMIT_NPROC", self.max_processes),
                ("RLIMIT_FSIZE", self.max_file_size_bytes),
            )
            for name, value in limits:
                if value is None or not hasattr(resource, name):
                    continue
                limit = getattr(resource, name)
                resource.setrlimit(limit, (value, value))

        return set_limits
