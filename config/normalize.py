"""Cross-tool normalized config models (Cursor / Claude Code / Codex)."""

from __future__ import annotations

from dataclasses import dataclass, field


@dataclass
class NormalizedSkill:
    id: str
    name: str
    description: str
    path: str
    source: str


@dataclass
class NormalizedHook:
    event: str
    command: str
    matcher: str | None = None
    timeout: int | None = None
    fail_closed: bool = False
    source: str = ""
    cwd: str | None = None


@dataclass
class NormalizedMCPServer:
    name: str
    command: str | None = None
    args: list[str] = field(default_factory=list)
    env: dict[str, str] = field(default_factory=dict)
    url: str | None = None
    headers: dict[str, str] = field(default_factory=dict)
    timeout: float = 30.0
    source: str = ""
