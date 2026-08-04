"""可选的 OS 级子进程隔离后端。"""

from __future__ import annotations

import os
import shutil
import sys
import tempfile
from collections.abc import Mapping
from dataclasses import dataclass
from typing import Protocol


class OSIsolationBackend(Protocol):
    """将子进程 argv 包装为宿主 OS 隔离命令。"""

    @property
    def name(self) -> str: ...

    def wrap(
        self,
        argv: list[str],
        *,
        workspace_root: str,
        allowed_paths: tuple[str, ...],
        cwd: str,
        env: Mapping[str, str],
        network_mode: str,
        max_processes: int | None,
    ) -> list[str]: ...


@dataclass(frozen=True)
class IsolationSelection:
    """一次后端选择的结果，供策略层决定是否拒绝执行。"""

    requested: str
    backend: OSIsolationBackend | None
    detail: str

    @property
    def active(self) -> bool:
        return self.backend is not None


def _profile_string(value: str) -> str:
    return value.replace("\\", "\\\\").replace('"', '\\"')


def _subpath_rule(action: str, paths: tuple[str, ...]) -> str:
    clauses = " ".join(f'(subpath "{_profile_string(path)}")' for path in paths)
    return f"({action} {clauses})"


@dataclass(frozen=True)
class SandboxExecBackend:
    """macOS `sandbox-exec` 后端。"""

    executable: str
    name: str = "sandbox-exec"

    def wrap(
        self,
        argv: list[str],
        *,
        workspace_root: str,
        allowed_paths: tuple[str, ...],
        cwd: str,
        env: Mapping[str, str],
        network_mode: str,
        max_processes: int | None,
    ) -> list[str]:
        del workspace_root, cwd, env, max_processes
        # macOS 的动态加载器和共享缓存位于多个内部目录，读取需保持开放；写入仍严格受限。
        write_paths = (*allowed_paths, tempfile.gettempdir())
        profile = [
            "(version 1)",
            "(deny default)",
            "(allow process*)",
            "(allow file-read*)",
            _subpath_rule("allow file-write*", tuple(dict.fromkeys(write_paths))),
        ]
        if network_mode == "allow":
            profile.append("(allow network*)")
        return [self.executable, "-p", "\n".join(profile), "--", *argv]


@dataclass(frozen=True)
class BubblewrapBackend:
    """Linux `bwrap` 后端。"""

    executable: str
    name: str = "bubblewrap"

    def wrap(
        self,
        argv: list[str],
        *,
        workspace_root: str,
        allowed_paths: tuple[str, ...],
        cwd: str,
        env: Mapping[str, str],
        network_mode: str,
        max_processes: int | None,
    ) -> list[str]:
        del workspace_root, env, max_processes
        wrapped = [
            self.executable,
            "--die-with-parent",
            "--new-session",
            "--unshare-user",
            "--uid",
            "0",
            "--gid",
            "0",
            "--unshare-pid",
            "--unshare-ipc",
            "--unshare-uts",
            "--proc",
            "/proc",
            "--dev",
            "/dev",
            "--tmpfs",
            "/tmp",
        ]
        if network_mode == "deny":
            wrapped.append("--unshare-net")
        for path in ("/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc", "/opt"):
            if os.path.exists(path):
                wrapped.extend(("--ro-bind", path, path))
        for path in dict.fromkeys(allowed_paths):
            wrapped.extend(("--bind", path, path))
        wrapped.extend(("--chdir", cwd, "--", *argv))
        return wrapped


@dataclass(frozen=True)
class DockerBackend:
    """Docker 容器后端，镜像由用户显式配置。"""

    executable: str
    image: str
    name: str = "docker"

    def wrap(
        self,
        argv: list[str],
        *,
        workspace_root: str,
        allowed_paths: tuple[str, ...],
        cwd: str,
        env: Mapping[str, str],
        network_mode: str,
        max_processes: int | None,
    ) -> list[str]:
        del workspace_root
        wrapped = [
            self.executable,
            "run",
            "--rm",
            "--read-only",
            "--cap-drop=ALL",
            "--security-opt=no-new-privileges",
            "--tmpfs",
            "/tmp:rw,nosuid,nodev,noexec,size=64m",
            "--workdir",
            cwd,
            "--network",
            "none" if network_mode == "deny" else "bridge",
        ]
        if max_processes is not None:
            wrapped.extend(("--pids-limit", str(max_processes)))
        for key in env:
            wrapped.extend(("--env", key))
        for path in dict.fromkeys(allowed_paths):
            wrapped.extend(("--mount", f"type=bind,src={path},dst={path}"))
        wrapped.extend((self.image, *argv))
        return wrapped


def select_os_isolation(
    requested: str,
    *,
    docker_image: str | None = None,
) -> IsolationSelection:
    """选择可用后端；auto 仅在可用时启用隔离。"""
    normalized = requested.strip().lower()
    if normalized == "bwrap":
        normalized = "bubblewrap"
    if normalized == "none":
        return IsolationSelection(normalized, None, "disabled")
    if normalized not in {"auto", "sandbox-exec", "bubblewrap", "docker"}:
        return IsolationSelection(normalized, None, f"unknown backend: {requested}")

    candidates: list[tuple[str, OSIsolationBackend | None, str]] = []
    if sys.platform == "darwin":
        executable = shutil.which("sandbox-exec")
        candidates.append(
            (
                "sandbox-exec",
                SandboxExecBackend(executable) if executable else None,
                "sandbox-exec not found",
            )
        )
    if sys.platform.startswith("linux"):
        executable = shutil.which("bwrap")
        candidates.append(
            (
                "bubblewrap",
                BubblewrapBackend(executable) if executable else None,
                "bwrap not found",
            )
        )
    docker = shutil.which("docker")
    candidates.append(
        (
            "docker",
            DockerBackend(docker, docker_image) if docker and docker_image else None,
            "docker not found"
            if not docker
            else "NANOCODE_OS_SANDBOX_DOCKER_IMAGE is not set",
        )
    )

    if normalized == "auto":
        for name, backend, _detail in candidates:
            if backend:
                return IsolationSelection(normalized, backend, f"active: {name}")
        return IsolationSelection(
            normalized,
            None,
            "unavailable: "
            + "; ".join(detail for _name, _backend, detail in candidates),
        )
    for name, backend, detail in candidates:
        if name == normalized:
            return IsolationSelection(
                normalized,
                backend,
                f"active: {name}" if backend else f"unavailable: {detail}",
            )
    return IsolationSelection(
        normalized,
        None,
        f"unavailable: {normalized} is not supported on {sys.platform}",
    )
