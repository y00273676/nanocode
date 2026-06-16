from __future__ import annotations

"""工具执行结果的统一协议。"""

import json
from dataclasses import dataclass
from typing import Union


@dataclass
class ToolResult:
    """工具执行结果，内部统一表示，对外序列化为模型可消费的文本。"""

    ok: bool
    content: str = ""
    error_type: str = ""
    retryable: bool = False
    suggestion: str = ""

    def is_failure(self) -> bool:
        return not self.ok

    @classmethod
    def success(cls, content: str) -> ToolResult:
        return cls(ok=True, content=content)

    @classmethod
    def fatal(
        cls,
        error_type: str,
        message: str,
        *,
        suggestion: str = "",
    ) -> ToolResult:
        return cls(
            ok=False,
            content=message,
            error_type=error_type,
            suggestion=suggestion,
        )

    @classmethod
    def retry_exhausted(cls, message: str, attempts: int) -> ToolResult:
        return cls(
            ok=False,
            content=message,
            error_type="retry_exhausted",
            retryable=False,
            suggestion="Check network or try again later",
        )

    def to_model_text(self) -> str:
        if self.ok:
            return self.content
        payload: dict = {
            "error": True,
            "retryable": self.retryable,
            "type": self.error_type,
            "message": self.content,
        }
        if self.suggestion:
            payload["suggestion"] = self.suggestion
        if self.error_type == "retry_exhausted":
            payload["retries"] = 3
        return json.dumps(payload, ensure_ascii=False)


def normalize_handler_result(result: Union[str, ToolResult]) -> ToolResult:
    """把 handler 返回值统一成 ToolResult。"""
    if isinstance(result, ToolResult):
        return result
    return ToolResult.success(result)


def parse_tool_result_text(text: str) -> ToolResult:
    """解析 tool_result 文本，兼容历史 error: 前缀和 JSON 错误。"""
    text = text.strip()
    if not text:
        return ToolResult.success("")
    if text.startswith("{"):
        try:
            data = json.loads(text)
            if data.get("error"):
                return ToolResult(
                    ok=False,
                    content=data.get("message", text),
                    error_type=data.get("type", "error"),
                    retryable=bool(data.get("retryable")),
                    suggestion=data.get("suggestion", ""),
                )
        except json.JSONDecodeError:
            pass
    if text.startswith("error:"):
        return ToolResult.fatal("legacy_error", text[6:].strip())
    return ToolResult.success(text)


def tool_result_is_failure(content: str) -> bool:
    return parse_tool_result_text(content).is_failure()


def format_fatal_result(
    error_type: str,
    message: str,
    suggestion: str = "",
) -> ToolResult:
    return ToolResult.fatal(error_type, message, suggestion=suggestion)


def format_retry_exhausted_result(message: str, attempts: int) -> ToolResult:
    return ToolResult.retry_exhausted(message, attempts)


def format_tool_error(err: Exception) -> ToolResult:
    """把异常格式化为统一 ToolResult。"""
    from errors import FatalError, RetryableError, ToolError

    if isinstance(err, FatalError):
        return ToolResult.fatal(err.error_type, str(err), suggestion=err.suggestion)
    if isinstance(err, RetryableError):
        return ToolResult.retry_exhausted(str(err), 1)
    if isinstance(err, ToolError):
        return ToolResult.fatal("tool_error", str(err))
    return ToolResult.fatal("internal_error", str(err), suggestion="Try a different approach")
