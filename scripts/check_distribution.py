#!/usr/bin/env python3
"""验证发行包可在源码目录外的干净环境中运行。"""

from __future__ import annotations

import argparse
import os
import subprocess
import tempfile
import venv
from pathlib import Path


def run(command: list[str], cwd: Path) -> subprocess.CompletedProcess[str]:
    """在指定目录运行命令，失败时保留输出。"""
    return subprocess.run(command, cwd=cwd, text=True, check=True)


def check_artifact(artifact: Path) -> None:
    """安装一个发行包并检查导入、MCP 版本和 CLI。"""
    artifact = artifact.resolve()
    if not artifact.is_file():
        raise SystemExit(f"distribution artifact not found: {artifact}")

    with tempfile.TemporaryDirectory(prefix="nanocode-smoke-") as temp_dir:
        workdir = Path(temp_dir)
        environment = workdir / "venv"
        venv.EnvBuilder(with_pip=True).create(environment)
        bin_dir = environment / ("Scripts" if os.name == "nt" else "bin")
        python = bin_dir / ("python.exe" if os.name == "nt" else "python")
        cli = bin_dir / ("nanocode.exe" if os.name == "nt" else "nanocode")

        run(
            [
                str(python),
                "-m",
                "pip",
                "install",
                "--disable-pip-version-check",
                "--no-deps",
                str(artifact),
            ],
            workdir,
        )
        imported = subprocess.run(
            [
                str(python),
                "-c",
                (
                    "import mcp_client, nanocode, nanocode_version; "
                    "assert nanocode.__version__ == mcp_client.NANOCODE_VERSION "
                    "== nanocode_version.__version__; "
                    "print(nanocode.__version__)"
                ),
            ],
            cwd=workdir,
            text=True,
            capture_output=True,
            check=True,
        )
        expected_version = imported.stdout.strip()
        version = subprocess.run(
            [str(cli), "--version"],
            cwd=workdir,
            text=True,
            capture_output=True,
            check=True,
        ).stdout.strip()
        if version != expected_version:
            raise SystemExit(
                f"CLI version {version!r} does not match {expected_version!r}"
            )
        evaluation = subprocess.run(
            [str(python), "-m", "evals"],
            cwd=workdir,
            text=True,
            capture_output=True,
            check=True,
        )
        if "gate PASS" not in evaluation.stdout:
            raise SystemExit("installed evaluation gate did not pass")


def main() -> None:
    """分别验证传入的 wheel 和 sdist。"""
    parser = argparse.ArgumentParser()
    parser.add_argument("artifacts", nargs="+", type=Path)
    args = parser.parse_args()
    for artifact in args.artifacts:
        check_artifact(artifact)


if __name__ == "__main__":
    main()
