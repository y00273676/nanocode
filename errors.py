"""工具系统异常定义。"""

from __future__ import annotations


class ToolError(Exception):
    """工具执行失败时抛出的异常基类。"""

    def __init__(
        self, message: str, *, error_type: str = "tool_error", suggestion: str = ""
    ):
        super().__init__(message)
        self.error_type = error_type
        self.suggestion = suggestion


class RetryableError(ToolError):
    """可重试错误：网络超时、5xx、rate limit 等。"""

    def __init__(
        self,
        message: str,
        *,
        retry_after: float | None = None,
        error_type: str = "retryable",
        suggestion: str = "",
    ):
        super().__init__(message, error_type=error_type, suggestion=suggestion)
        self.retry_after = retry_after


class FatalError(ToolError):
    """不可重试错误：权限拒绝、语法错误、tool 不存在等。"""

    def __init__(
        self,
        message: str,
        *,
        error_type: str = "fatal",
        suggestion: str = "",
    ):
        super().__init__(message)
        self.error_type = error_type
        self.suggestion = suggestion
